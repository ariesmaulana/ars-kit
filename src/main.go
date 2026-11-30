package main

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/ariesmaulana/ars-kit/config"
	"github.com/ariesmaulana/ars-kit/database"
	"github.com/ariesmaulana/ars-kit/src/app/notification/email"
	"github.com/ariesmaulana/ars-kit/src/app/permission"
	"github.com/ariesmaulana/ars-kit/src/app/upload"
	"github.com/ariesmaulana/ars-kit/src/app/user"
	"github.com/ariesmaulana/ars-kit/src/app/workflow"
	appmw "github.com/ariesmaulana/ars-kit/src/middleware"
	"github.com/labstack/echo/v4"
	"github.com/labstack/echo/v4/middleware"
	"github.com/rs/zerolog/log"
)

// @title Monthly Expense API
// @version 1.0
// @description API for managing monthly expenses, todos, and user authentication
// @host localhost:8080
// @BasePath /
// @schemes http
// @securityDefinitions.apikey BearerAuth
// @in header
// @name Authorization
// @description Type "Bearer" followed by a space and JWT token.

func main() {
	conf, err := config.InitConfig()
	if err != nil {
		log.Fatal().Err(err).Msg("Failed to load config")
	}

	db, err := database.NewPostgresDB(conf)
	if err != nil {
		log.Fatal().Err(err).Msg("Failed to connect to database")
	}
	defer db.Close()

	app := buildApp(conf, db)

	if len(os.Args) < 2 {
		usage("")
		os.Exit(2)
	}

	switch os.Args[1] {
	case "serve":
		serve(conf, app)
	case "worker":
		worker(conf, app)
	default:
		usage(os.Args[1])
		os.Exit(2)
	}
}

// App holds every constructed service, shared by the serve and worker
// commands. Adding a module is one field here + one line in buildApp.
type App struct {
	WorkflowEngine *workflow.Engine

	UserService    user.Service
	UserJWTService *user.JWTService

	// Email notification (foundation) — no domain service consumes it yet.
	EmailSender email.EmailSender
	// OtherService other.Service — add app modules here as they appear
}

// buildApp wires foundation and app modules. Shared by serve and worker so the
// wiring is written once.
func buildApp(conf *config.Config, db *database.PostgresDB) *App {
	// foundation module, this section for all module that work "globally" or need to be deps for other modules, such as permissions, notifications, worker, etc.
	permissionStorage := permission.NewStorage(db.Pool)
	permissionService := permission.NewService(permissionStorage)

	// Email notification — pluggable SMTP/Resend/Brevo sender, selected by config.
	emailSender, eerr := email.NewEmailSender(email.Config{
		Provider: email.Provider(conf.EmailProvider),
		SMTP: email.SMTPConfig{
			Host:     conf.SMTPHost,
			Port:     conf.SMTPPort,
			Username: conf.SMTPUsername,
			Password: conf.SMTPPassword,
			From:     conf.SMTPFrom,
		},
		Resend: email.ResendConfig{
			APIKey: conf.ResendAPIKey,
			From:   conf.ResendFrom,
		},
		Brevo: email.BrevoConfig{
			APIKey: conf.BrevoAPIKey,
			From:   conf.BrevoFrom,
		},
	})
	if eerr != nil {
		log.Fatal().Err(eerr).Msg("Failed to create email sender")
	}

	// Workflow engine — PostgreSQL-backed multi-step background jobs. Business
	// code enqueues jobs through the package-level workflow.Register; the
	// worker command executes them.
	workflowEngine := workflow.NewEngine(workflow.NewStore(db.Pool), workflow.Config{
		Workers:         conf.WorkflowWorkers,
		PollInterval:    time.Duration(conf.WorkflowPollIntervalSec) * time.Second,
		StaleTimeout:    time.Duration(conf.WorkflowStaleTimeoutMin) * time.Minute,
		BatchSize:       conf.WorkflowBatchSize,
		StepTimeout:     time.Duration(conf.WorkflowStepTimeoutSec) * time.Second,
		RetryBackoff:    time.Duration(conf.WorkflowRetryBackoffSec) * time.Second,
		RetryBackoffMax: time.Duration(conf.WorkflowRetryMaxSec) * time.Second,
	})

	// end of foundation module

	// App Modules
	userStorage := user.NewStorage(db.Pool)

	// Avatar uploader — per-domain upload foundation instance. Storage
	// backend chosen by config: local dir for dev, S3/R2 for production.
	avatarUploader, uerr := upload.NewUploader(upload.Config{
		AllowedMIMEs: []string{"image/jpeg", "image/png", "image/webp"},
		MaxSizeBytes: 2 * 1024 * 1024, // 2 MB
		Storage:      upload.StorageKind(conf.UploadStorage),
		Local:        upload.LocalConfig{BaseDir: conf.UploadLocalBaseDir},
		S3: upload.S3Config{
			Bucket:          conf.UploadS3Bucket,
			Region:          conf.UploadS3Region,
			Endpoint:        conf.UploadS3Endpoint,
			AccessKeyID:     conf.UploadS3AccessKeyID,
			SecretAccessKey: conf.UploadS3SecretAccessKey,
			Prefix:          conf.UploadS3Prefix,
			UsePathStyle:    conf.UploadS3UsePathStyle,
		},
	})
	if uerr != nil {
		log.Fatal().Err(uerr).Msg("Failed to create avatar uploader")
	}

	// JWT service: shared by the user service (issues token pairs at
	// login/register/refresh) and the HTTP handler (middleware + cookies).
	// The middleware token-version loader rejects access tokens minted before
	// a password change, which bumps users.token_version.
	jwtService := user.NewJWTService(user.JWTConfig{
		SecretKey:       conf.JWTSecret,
		ExpirationHours: 24,
		CookieName:      "auth_token",
		CookieDomain:    "",
		CookieSecure:    conf.AppEnv == "production", // Secure cookies in production (HTTPS only)
		CookieHTTPOnly:  true,
	})
	jwtService.SetTokenVersionLoader(userStorage.GetUserTokenVersion)

	userService := user.NewService(userStorage, permissionService, user.LoginThrottleConfig{
		MaxFailedAttempts: conf.LoginMaxFailedAttempts,
		FailedWindow:      time.Duration(conf.LoginFailedWindowMinutes) * time.Minute,
		LockoutDuration:   time.Duration(conf.LoginLockoutMinutes) * time.Minute,
	}, jwtService, user.EmailConfig{
		AppURL:      conf.AppURL,
		TokenExpiry: time.Duration(conf.EmailTokenExpiryHours) * time.Hour,
	}, conf.UploadStagingDir)

	// Register workflow definitions that depend on app modules, then install
	// the engine for the package-level workflow.Register.
	workflowEngine.Register(
		workflow.SendEmailWorkflow(emailSender),
		workflow.AvatarUploadWorkflow(avatarUploader, user.NewAvatarKeyUpdater(userStorage)),
	)
	workflow.SetDefault(workflowEngine)

	return &App{
		WorkflowEngine: workflowEngine,
		UserService:    userService,
		UserJWTService: jwtService,
		EmailSender:    emailSender,
	}
}

// serve runs the HTTP server. Business services enqueue workflow jobs here;
// the worker command executes them.
func serve(conf *config.Config, app *App) {
	// Initialize Echo
	e := echo.New()
	e.HideBanner = true

	// Middleware
	e.Use(middleware.Logger())
	e.Use(middleware.Recover())

	// Security headers
	e.Use(appmw.SecurityHeaders())

	// Limit request body size to 1MB to prevent resource exhaustion
	e.Use(middleware.BodyLimit("1M"))

	// Global rate limiting: 20 req/s per IP with burst of 40
	e.Use(middleware.RateLimiterWithConfig(middleware.RateLimiterConfig{
		Store: middleware.NewRateLimiterMemoryStoreWithConfig(
			middleware.RateLimiterMemoryStoreConfig{
				Rate:      20,
				Burst:     40,
				ExpiresIn: 3 * time.Minute,
			},
		),
		DenyHandler: func(c echo.Context, identifier string, err error) error {
			return c.JSON(http.StatusTooManyRequests, map[string]interface{}{
				"success": false,
				"message": "Too many requests, please try again later",
			})
		},
	}))

	// CORS configuration - security-focused
	e.Use(middleware.CORSWithConfig(middleware.CORSConfig{
		AllowOrigins:     []string{conf.CORSAllowOrigin},
		AllowMethods:     []string{http.MethodGet, http.MethodPost, http.MethodPut, http.MethodDelete},
		AllowHeaders:     []string{echo.HeaderOrigin, echo.HeaderContentType, echo.HeaderAccept, echo.HeaderAuthorization},
		AllowCredentials: true,
		MaxAge:           300,
	}))

	// Health check route
	e.GET("/health", func(c echo.Context) error {
		return c.String(http.StatusOK, "alive")
	})

	jwtService := app.UserJWTService
	userHandler := user.NewHandler(app.UserService, jwtService)

	// API v1 group — pass to each domain handler for clean versioning
	v1 := e.Group("/api/v1")
	userHandler.RegisterRoutes(v1)

	// Configure server with timeouts to prevent slow clients from consuming resources
	server := &http.Server{
		Addr:         ":" + conf.Port,
		ReadTimeout:  15 * time.Second, // Time to read request headers and body
		WriteTimeout: 15 * time.Second, // Time to write response
		IdleTimeout:  60 * time.Second, // Keep-alive timeout for idle connections
	}

	if conf.Port == "" {
		server.Addr = ":8080"
	}

	// Start server in a goroutine
	go func() {
		log.Info().Str("address", server.Addr).Msg("Starting server")
		if err := e.StartServer(server); err != nil && err != http.ErrServerClosed {
			log.Fatal().Err(err).Msg("Server failed to start")
		}
	}()

	// Wait for an interrupt or SIGTERM to gracefully shut down the server
	quit := make(chan os.Signal, 1)
	signal.Notify(quit, os.Interrupt, syscall.SIGTERM)
	<-quit

	log.Info().Msg("Shutting down server...")

	// Graceful shutdown with 10 second timeout
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	if err := e.Shutdown(ctx); err != nil {
		log.Fatal().Err(err).Msg("Server forced to shutdown")
	}

	log.Info().Msg("Server exited properly")
}

// worker runs the workflow engine workers. Jobs enqueued by the serve process
// (or any other process) are executed here.
func worker(conf *config.Config, app *App) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// Fail loudly at startup when the queue table is missing. Without this a
	// worker with no migrations just logs acquire errors forever and looks idle.
	if err := app.WorkflowEngine.Health(ctx); err != nil {
		log.Fatal().Err(err).Msg("Workflow queue is not reachable — apply migrations before starting the worker")
	}

	done := make(chan struct{})
	go func() {
		app.WorkflowEngine.Run(ctx)
		close(done)
	}()

	log.Info().Int("workers", conf.WorkflowWorkers).Msg("Workflow engine started")

	// Wait for an interrupt or SIGTERM to shut down the engine
	quit := make(chan os.Signal, 1)
	signal.Notify(quit, os.Interrupt, syscall.SIGTERM)
	<-quit

	log.Info().Msg("Shutting down workflow engine...")

	// Workers stop acquiring new jobs, and the in-flight step is allowed to
	// finish (bounded by DrainTimeout). Anything still 'processing' is
	// reclaimed by the next deployment's stale logic.
	cancel()
	select {
	case <-done:
		log.Info().Msg("Workflow engine drained")
	case <-time.After(time.Duration(conf.WorkflowDrainTimeoutSec) * time.Second):
		log.Warn().Msg("Workflow engine drain timed out; leaving processing jobs to stale reclaim")
	}

	log.Info().Msg("Worker exited properly")
}

func usage(cmd string) {
	if cmd != "" {
		fmt.Fprintf(os.Stderr, "ars-kit: unknown command %q\n", cmd)
	}
	fmt.Fprintln(os.Stderr, "usage: ars-kit <serve|worker>")
	fmt.Fprintln(os.Stderr, "  serve   run the HTTP server (enqueues workflow jobs)")
	fmt.Fprintln(os.Stderr, "  worker  run the workflow engine workers")
}
