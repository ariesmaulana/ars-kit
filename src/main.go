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
	case "prune":
		prune(conf, app)
	default:
		usage(os.Args[1])
		os.Exit(2)
	}
}

// App holds every constructed service, shared by the serve, worker, and prune
// commands. Adding a module is one field here + one line in buildApp.
type App struct {
	DB             *database.PostgresDB
	WorkflowEngine *workflow.Engine
	WorkflowStore  workflow.Store

	UserStorage    user.Storage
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
	workflowStore := workflow.NewStore(db.Pool)
	workflowEngine := workflow.NewEngine(workflowStore, workflow.Config{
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
		SecretKey:              conf.JWTSecret,
		ExpirationMinutes:      conf.JWTAccessExpiryMinutes,
		RefreshExpirationHours: conf.JWTRefreshExpiryHours,
		CookieName:             "auth_token",
		CookieDomain:           conf.CookieDomain,
		CookieSecure:           conf.AppEnv == "production", // Secure cookies in production (HTTPS only)
		CookieHTTPOnly:         true,
	})
	jwtService.SetTokenVersionLoader(userStorage.GetUserTokenVersion)

	localAvatarDir := ""
	if upload.StorageKind(conf.UploadStorage) == upload.StorageLocal {
		localAvatarDir = conf.UploadLocalBaseDir
	}

	userService := user.NewService(userStorage, permissionService, user.LoginThrottleConfig{
		MaxFailedAttempts: conf.LoginMaxFailedAttempts,
		FailedWindow:      time.Duration(conf.LoginFailedWindowMinutes) * time.Minute,
		LockoutDuration:   time.Duration(conf.LoginLockoutMinutes) * time.Minute,
	}, jwtService, user.EmailConfig{
		AppURL:      conf.AppURL,
		TokenExpiry: time.Duration(conf.EmailTokenExpiryHours) * time.Hour,
	}, user.AvatarConfig{
		StagingDir:   conf.UploadStagingDir,
		Uploader:     avatarUploader,
		LocalBaseDir: localAvatarDir,
	})

	// Register workflow definitions that depend on app modules, then install
	// the engine for the package-level workflow.Register.
	workflowEngine.Register(
		workflow.SendEmailWorkflow(emailSender),
		workflow.AvatarUploadWorkflow(avatarUploader, user.NewAvatarKeyUpdater(userStorage)),
	)
	workflow.SetDefault(workflowEngine)

	return &App{
		DB:             db,
		WorkflowEngine: workflowEngine,
		WorkflowStore:  workflowStore,
		UserStorage:    userStorage,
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
	configureIPExtractor(e, conf.TrustedProxyMode)

	// Middleware
	e.Use(middleware.Logger())
	e.Use(middleware.Recover())

	// Security headers
	e.Use(appmw.SecurityHeaders())

	// Limit request body size to 1MB to prevent resource exhaustion (skip avatar
	// upload route, which enforces its own 3M multipart limit).
	e.Use(middleware.BodyLimitWithConfig(middleware.BodyLimitConfig{
		Limit: "1M",
		Skipper: func(c echo.Context) bool {
			return c.Request().Method == http.MethodPut && c.Request().URL.Path == "/api/v1/users/profile/avatar"
		},
	}))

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
		AllowOrigins:     conf.CORSAllowOrigins(),
		AllowMethods:     []string{http.MethodGet, http.MethodPost, http.MethodPut, http.MethodDelete},
		AllowHeaders:     []string{echo.HeaderOrigin, echo.HeaderContentType, echo.HeaderAccept, echo.HeaderAuthorization},
		AllowCredentials: true,
		MaxAge:           300,
	}))

	// Liveness and readiness routes
	var ping func(ctx context.Context) error
	if app.DB != nil {
		ping = app.DB.Ping
	}
	registerHealthRoutes(e, ping)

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

func registerHealthRoutes(e *echo.Echo, ping func(ctx context.Context) error) {
	e.GET("/live", func(c echo.Context) error {
		return c.JSON(http.StatusOK, map[string]string{"status": "alive"})
	})

	readiness := func(okStatus string) echo.HandlerFunc {
		return func(c echo.Context) error {
			if ping == nil {
				return c.JSON(http.StatusServiceUnavailable, map[string]string{"status": "unavailable"})
			}
			ctx, cancel := context.WithTimeout(c.Request().Context(), 3*time.Second)
			defer cancel()
			if err := ping(ctx); err != nil {
				return c.JSON(http.StatusServiceUnavailable, map[string]string{"status": "unavailable"})
			}
			return c.JSON(http.StatusOK, map[string]string{"status": okStatus})
		}
	}

	e.GET("/ready", readiness("ready"))
	e.GET("/health", readiness("ok"))
}

// PruneResult holds the row counts removed by one retention sweep.
type PruneResult struct {
	RefreshTokensDeleted int64
	EmailTokensDeleted   int64
	WorkflowJobsDeleted  int64
}

func runPrune(ctx context.Context, now time.Time, tokenRetention, workflowRetention time.Duration, userStorage user.Storage, wfStore workflow.Store) (PruneResult, error) {
	var res PruneResult
	tokenCutoff := now.Add(-tokenRetention)
	workflowCutoff := now.Add(-workflowRetention)

	tx, err := userStorage.BeginTx(ctx)
	if err != nil {
		return res, fmt.Errorf("begin prune tx: %w", err)
	}
	defer tx.Rollback()

	res.RefreshTokensDeleted, err = tx.PruneRefreshTokens(ctx, tokenCutoff)
	if err != nil {
		return res, fmt.Errorf("prune refresh tokens: %w", err)
	}
	res.EmailTokensDeleted, err = tx.PruneEmailTokens(ctx, tokenCutoff)
	if err != nil {
		return res, fmt.Errorf("prune email tokens: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return res, fmt.Errorf("commit token prune tx: %w", err)
	}

	res.WorkflowJobsDeleted, err = wfStore.PruneTerminalJobs(ctx, workflowCutoff)
	if err != nil {
		return res, fmt.Errorf("prune workflow jobs: %w", err)
	}

	return res, nil
}

func prune(conf *config.Config, app *App) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()

	tokenRetention := time.Duration(conf.RetentionTokenDays) * 24 * time.Hour
	workflowRetention := time.Duration(conf.RetentionWorkflowDays) * 24 * time.Hour

	res, err := runPrune(ctx, time.Now().UTC(), tokenRetention, workflowRetention, app.UserStorage, app.WorkflowStore)
	if err != nil {
		log.Fatal().Err(err).Msg("Retention prune failed")
	}

	log.Info().
		Int64("refreshTokensDeleted", res.RefreshTokensDeleted).
		Int64("emailTokensDeleted", res.EmailTokensDeleted).
		Int64("workflowJobsDeleted", res.WorkflowJobsDeleted).
		Msg("Retention prune completed")
}

func configureIPExtractor(e *echo.Echo, mode string) {
	switch mode {
	case "xff":
		e.IPExtractor = echo.ExtractIPFromXFFHeader()
	case "real-ip":
		e.IPExtractor = echo.ExtractIPFromRealIPHeader()
	default:
		e.IPExtractor = echo.ExtractIPDirect()
	}
}

func usage(cmd string) {
	if cmd != "" {
		fmt.Fprintf(os.Stderr, "ars-kit: unknown command %q\n", cmd)
	}
	fmt.Fprintln(os.Stderr, "usage: ars-kit <serve|worker|prune>")
	fmt.Fprintln(os.Stderr, "  serve   run the HTTP server (enqueues workflow jobs)")
	fmt.Fprintln(os.Stderr, "  worker  run the workflow engine workers")
	fmt.Fprintln(os.Stderr, "  prune   prune expired tokens and old terminal workflow jobs")
}
