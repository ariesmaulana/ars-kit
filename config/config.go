package config

import (
	"bufio"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
)

// Config holds all main application configuration values.
type Config struct {
	AppName string
	AppEnv  string
	Port    string

	DBHost    string
	DBPort    string
	DBUser    string
	DBPass    string
	DBName    string
	DBSchema  string
	DBSSLMode string // PostgreSQL sslmode (default: "disable")

	// Database connection pool settings
	DBMaxConns          int32 // Maximum connections in pool (default: 25)
	DBMinConns          int32 // Minimum idle connections (default: 5)
	DBMaxConnLifetime   int   // Connection lifetime in minutes (default: 60)
	DBMaxConnIdleTime   int   // Idle connection timeout in minutes (default: 30)
	DBHealthCheckPeriod int   // Health check interval in seconds (default: 60)
	DBConnectTimeout    int   // Connection timeout in seconds (default: 5)

	// Workflow engine (PostgreSQL-backed background jobs)
	WorkflowWorkers         int // Worker goroutines (default: 3)
	WorkflowPollIntervalSec int // Idle poll delay in seconds (default: 5)
	WorkflowStaleTimeoutMin int // Claim lifetime before reclaim, in minutes (default: 5)
	WorkflowDrainTimeoutSec int // Shutdown drain wait in seconds (default: 30)
	WorkflowBatchSize       int // Jobs claimed per poll (default: 5)
	WorkflowStepTimeoutSec  int // Per-step execution timeout in seconds (default: 60)
	WorkflowRetryBackoffSec int // Base retry delay in seconds, doubled per attempt (default: 5)
	WorkflowRetryMaxSec     int // Retry delay cap in seconds (default: 300)

	JWTSecret              string
	JWTAccessExpiryMinutes int    // Access JWT lifetime in minutes (default: 15)
	JWTRefreshExpiryHours  int    // Refresh token lifetime in hours (default: 168)
	CookieDomain           string // Optional cookie domain for auth/refresh cookies
	CORSAllowOrigin        string
	TrustedProxyMode       string // Client IP extraction: "direct" (default), "xff", "real-ip"

	// Retention / table pruning settings (days)
	RetentionTokenDays    int // Days to retain expired/revoked refresh and email tokens (default: 30)
	RetentionWorkflowDays int // Days to retain terminal (done/failed) workflow jobs (default: 14)

	// Per-account login throttling / lockout. A failed login increments a
	// persisted counter; failures older than LoginFailedWindowMinutes reset it;
	// reaching LoginMaxFailedAttempts locks the account for
	// LoginLockoutMinutes. The counter resets on a successful login.
	LoginMaxFailedAttempts   int // Consecutive failures before lockout (default: 5)
	LoginFailedWindowMinutes int // Counting window in minutes (default: 15)
	LoginLockoutMinutes      int // Lock duration in minutes (default: 15)

	// Email notification (foundation module)
	EmailProvider         string // "smtp" (default), "resend", "brevo"
	AppURL                string // frontend base URL for email links (e.g. "http://localhost:3000")
	EmailTokenExpiryHours int    // hours a reset/verify token stays valid (default: 24)
	SMTPHost              string // default: smtp.gmail.com
	SMTPPort              int    // default: 587
	SMTPUsername          string // required if provider=smtp
	SMTPPassword          string // Gmail: app password, not account password
	SMTPFrom              string // required if provider=smtp
	ResendAPIKey          string // required if provider=resend
	ResendFrom            string // required if provider=resend
	BrevoAPIKey           string // required if provider=brevo
	BrevoFrom             string // required if provider=brevo

	// Avatar upload (foundation upload lib). Storage: "local" (default) or
	// "s3". Local writes to UploadLocalBaseDir; s3 uses the R2/S3 settings.
	UploadStorage           string // "local" | "s3"
	UploadLocalBaseDir      string // local avatar directory, e.g. "./storage/avatars"
	UploadStagingDir        string // local spool dir for async avatar uploads, e.g. "./storage/upload-staging" (must be shared with worker)
	UploadS3Bucket          string
	UploadS3Region          string // "auto" for R2, e.g. "ap-southeast-1" for S3
	UploadS3Endpoint        string // R2: https://<ACCOUNT_ID>.r2.cloudflarestorage.com
	UploadS3AccessKeyID     string
	UploadS3SecretAccessKey string
	UploadS3Prefix          string // optional key prefix, e.g. "avatars"
	UploadS3UsePathStyle    bool
}

// InitConfig loads configuration from OS environment or .env file (if present).
// Priority: OS environment variables > .env file
func InitConfig() (*Config, error) {
	envs := loadDotEnv(".env")

	cfg := &Config{
		AppName: getEnv("APP_NAME", envs),
		AppEnv:  getEnv("APP_ENV", envs),
		Port:    getEnv("PORT", envs),

		DBHost:    getEnv("DB_HOST", envs),
		DBPort:    getEnv("DB_PORT", envs),
		DBUser:    getEnv("DB_USER", envs),
		DBPass:    getEnv("DB_PASS", envs),
		DBName:    getEnv("DB_NAME", envs),
		DBSchema:  getEnv("DB_SCHEMA", envs),
		DBSSLMode: getEnvOrDefault("DB_SSLMODE", envs, "disable"),

		JWTSecret:        getEnv("JWT_SECRET", envs),
		CookieDomain:     getEnv("COOKIE_DOMAIN", envs),
		CORSAllowOrigin:  getEnv("CORS_ALLOW_ORIGIN", envs),
		TrustedProxyMode: getEnvOrDefault("TRUSTED_PROXY_MODE", envs, "direct"),
	}

	var errs []error

	var err error

	cfg.DBMaxConns, err = parseInt32Env("DB_MAX_CONNS", envs, 25)
	if err != nil {
		errs = append(errs, err)
	}
	cfg.DBMinConns, err = parseInt32Env("DB_MIN_CONNS", envs, 5)
	if err != nil {
		errs = append(errs, err)
	}
	cfg.DBMaxConnLifetime, err = parseIntEnv("DB_MAX_CONN_LIFETIME", envs, 60)
	if err != nil {
		errs = append(errs, err)
	}
	cfg.DBMaxConnIdleTime, err = parseIntEnv("DB_MAX_CONN_IDLE_TIME", envs, 30)
	if err != nil {
		errs = append(errs, err)
	}
	cfg.DBHealthCheckPeriod, err = parseIntEnv("DB_HEALTH_CHECK_PERIOD", envs, 60)
	if err != nil {
		errs = append(errs, err)
	}
	cfg.DBConnectTimeout, err = parseIntEnv("DB_CONNECT_TIMEOUT", envs, 5)
	if err != nil {
		errs = append(errs, err)
	}

	cfg.WorkflowWorkers, err = parseIntEnv("WORKFLOW_WORKERS", envs, 3)
	if err != nil {
		errs = append(errs, err)
	}
	cfg.WorkflowPollIntervalSec, err = parseIntEnv("WORKFLOW_POLL_INTERVAL", envs, 5)
	if err != nil {
		errs = append(errs, err)
	}
	cfg.WorkflowStaleTimeoutMin, err = parseIntEnv("WORKFLOW_STALE_TIMEOUT", envs, 5)
	if err != nil {
		errs = append(errs, err)
	}
	cfg.WorkflowDrainTimeoutSec, err = parseIntEnv("WORKFLOW_DRAIN_TIMEOUT", envs, 30)
	if err != nil {
		errs = append(errs, err)
	}
	cfg.WorkflowBatchSize, err = parseIntEnv("WORKFLOW_BATCH_SIZE", envs, 5)
	if err != nil {
		errs = append(errs, err)
	}
	cfg.WorkflowStepTimeoutSec, err = parseIntEnv("WORKFLOW_STEP_TIMEOUT", envs, 60)
	if err != nil {
		errs = append(errs, err)
	}
	cfg.WorkflowRetryBackoffSec, err = parseIntEnv("WORKFLOW_RETRY_BACKOFF", envs, 5)
	if err != nil {
		errs = append(errs, err)
	}
	cfg.WorkflowRetryMaxSec, err = parseIntEnv("WORKFLOW_RETRY_BACKOFF_MAX", envs, 300)
	if err != nil {
		errs = append(errs, err)
	}

	cfg.JWTAccessExpiryMinutes, err = parseIntEnv("JWT_ACCESS_EXPIRY_MINUTES", envs, 15)
	if err != nil {
		errs = append(errs, err)
	}
	cfg.JWTRefreshExpiryHours, err = parseIntEnv("JWT_REFRESH_EXPIRY_HOURS", envs, 168)
	if err != nil {
		errs = append(errs, err)
	}

	cfg.RetentionTokenDays, err = parseIntEnv("RETENTION_TOKEN_DAYS", envs, 30)
	if err != nil {
		errs = append(errs, err)
	}
	cfg.RetentionWorkflowDays, err = parseIntEnv("RETENTION_WORKFLOW_DAYS", envs, 14)
	if err != nil {
		errs = append(errs, err)
	}

	cfg.LoginMaxFailedAttempts, err = parseIntEnv("LOGIN_MAX_FAILED_ATTEMPTS", envs, 5)
	if err != nil {
		errs = append(errs, err)
	}
	cfg.LoginFailedWindowMinutes, err = parseIntEnv("LOGIN_FAILED_WINDOW_MINUTES", envs, 15)
	if err != nil {
		errs = append(errs, err)
	}
	cfg.LoginLockoutMinutes, err = parseIntEnv("LOGIN_LOCKOUT_MINUTES", envs, 15)
	if err != nil {
		errs = append(errs, err)
	}

	// Email notification
	cfg.EmailProvider = getEnvOrDefault("EMAIL_PROVIDER", envs, "")
	cfg.AppURL = getEnvOrDefault("APP_URL", envs, "http://localhost:3000")
	cfg.EmailTokenExpiryHours, err = parseIntEnv("EMAIL_TOKEN_EXPIRY_HOURS", envs, 24)
	if err != nil {
		errs = append(errs, err)
	}
	cfg.SMTPHost = getEnvOrDefault("SMTP_HOST", envs, "smtp.gmail.com")
	cfg.SMTPPort, err = parseIntEnv("SMTP_PORT", envs, 587)
	if err != nil {
		errs = append(errs, err)
	}
	cfg.SMTPUsername = getEnv("SMTP_USERNAME", envs)
	cfg.SMTPPassword = getEnv("SMTP_PASSWORD", envs)
	cfg.SMTPFrom = getEnv("SMTP_FROM", envs)
	cfg.ResendAPIKey = getEnv("RESEND_API_KEY", envs)
	cfg.ResendFrom = getEnv("RESEND_FROM", envs)
	cfg.BrevoAPIKey = getEnv("BREVO_API_KEY", envs)
	cfg.BrevoFrom = getEnv("BREVO_FROM", envs)

	// Avatar upload
	cfg.UploadStorage = getEnvOrDefault("UPLOAD_STORAGE", envs, "local")
	cfg.UploadLocalBaseDir = getEnvOrDefault("UPLOAD_LOCAL_BASE_DIR", envs, "./storage/avatars")
	cfg.UploadStagingDir = getEnvOrDefault("UPLOAD_STAGING_DIR", envs, "./storage/upload-staging")
	cfg.UploadS3Bucket = getEnv("UPLOAD_S3_BUCKET", envs)
	cfg.UploadS3Region = getEnvOrDefault("UPLOAD_S3_REGION", envs, "auto")
	cfg.UploadS3Endpoint = getEnv("UPLOAD_S3_ENDPOINT", envs)
	cfg.UploadS3AccessKeyID = getEnv("UPLOAD_S3_ACCESS_KEY_ID", envs)
	cfg.UploadS3SecretAccessKey = getEnv("UPLOAD_S3_SECRET_ACCESS_KEY", envs)
	cfg.UploadS3Prefix = getEnv("UPLOAD_S3_PREFIX", envs)
	cfg.UploadS3UsePathStyle, err = parseBoolEnv("UPLOAD_S3_USE_PATH_STYLE", envs, true)
	if err != nil {
		errs = append(errs, err)
	}

	if len(errs) > 0 {
		return nil, errors.Join(errs...)
	}

	if err := cfg.validate(); err != nil {
		return nil, err
	}

	return cfg, nil
}

func (c *Config) validate() error {
	requiredFields := map[string]string{
		"APP_NAME":          c.AppName,
		"DB_HOST":           c.DBHost,
		"DB_USER":           c.DBUser,
		"DB_NAME":           c.DBName,
		"JWT_SECRET":        c.JWTSecret,
		"CORS_ALLOW_ORIGIN": c.CORSAllowOrigin,
	}

	for field, value := range requiredFields {
		if value == "" {
			return errors.New("missing required config: " + field)
		}
	}

	if c.LoginMaxFailedAttempts <= 0 {
		return errors.New("invalid config: LOGIN_MAX_FAILED_ATTEMPTS must be positive")
	}
	if c.LoginFailedWindowMinutes <= 0 {
		return errors.New("invalid config: LOGIN_FAILED_WINDOW_MINUTES must be positive")
	}
	if c.LoginLockoutMinutes <= 0 {
		return errors.New("invalid config: LOGIN_LOCKOUT_MINUTES must be positive")
	}

	switch c.DBSSLMode {
	case "disable", "allow", "prefer", "require", "verify-ca", "verify-full":
	default:
		return fmt.Errorf("invalid config: DB_SSLMODE %q not in [disable, allow, prefer, require, verify-ca, verify-full]", c.DBSSLMode)
	}
	if c.JWTAccessExpiryMinutes <= 0 {
		return errors.New("invalid config: JWT_ACCESS_EXPIRY_MINUTES must be positive")
	}
	if c.JWTRefreshExpiryHours <= 0 {
		return errors.New("invalid config: JWT_REFRESH_EXPIRY_HOURS must be positive")
	}
	if c.RetentionTokenDays <= 0 {
		return errors.New("invalid config: RETENTION_TOKEN_DAYS must be positive")
	}
	if c.RetentionWorkflowDays <= 0 {
		return errors.New("invalid config: RETENTION_WORKFLOW_DAYS must be positive")
	}

	origins := c.CORSAllowOrigins()
	if len(origins) == 0 {
		return errors.New("missing required config: CORS_ALLOW_ORIGIN")
	}
	for _, origin := range origins {
		if origin == "*" {
			return errors.New("invalid config: CORS_ALLOW_ORIGIN must not contain wildcard '*'")
		}
	}

	switch c.TrustedProxyMode {
	case "direct", "xff", "real-ip":
	default:
		return fmt.Errorf("invalid config: TRUSTED_PROXY_MODE %q not in [direct, xff, real-ip]", c.TrustedProxyMode)
	}

	if c.WorkflowWorkers <= 0 {
		return errors.New("invalid config: WORKFLOW_WORKERS must be positive")
	}
	if c.WorkflowBatchSize <= 0 {
		return errors.New("invalid config: WORKFLOW_BATCH_SIZE must be positive")
	}
	if c.WorkflowStepTimeoutSec <= 0 {
		return errors.New("invalid config: WORKFLOW_STEP_TIMEOUT must be positive")
	}
	// A claim must outlive the slowest step it protects. The worker renews the
	// claim right before a step starts, so the batch drain does not count here.
	if c.WorkflowStaleTimeoutMin*60 <= c.WorkflowStepTimeoutSec {
		return errors.New("invalid config: WORKFLOW_STALE_TIMEOUT (minutes) must exceed WORKFLOW_STEP_TIMEOUT (seconds)")
	}
	if c.WorkflowRetryBackoffSec <= 0 {
		return errors.New("invalid config: WORKFLOW_RETRY_BACKOFF must be positive")
	}
	if c.WorkflowRetryMaxSec < c.WorkflowRetryBackoffSec {
		return errors.New("invalid config: WORKFLOW_RETRY_BACKOFF_MAX must be >= WORKFLOW_RETRY_BACKOFF")
	}

	// Email notification: validate required fields per configured provider.
	// Empty EMAIL_PROVIDER disables email — no credentials required.
	switch c.EmailProvider {
	case "":
		// disabled
	case "smtp":
		if c.SMTPUsername == "" {
			return errors.New("missing required config: SMTP_USERNAME")
		}
		if c.SMTPPassword == "" {
			return errors.New("missing required config: SMTP_PASSWORD")
		}
		if c.SMTPFrom == "" {
			return errors.New("missing required config: SMTP_FROM")
		}
	case "resend":
		if c.ResendAPIKey == "" {
			return errors.New("missing required config: RESEND_API_KEY")
		}
		if c.ResendFrom == "" {
			return errors.New("missing required config: RESEND_FROM")
		}
	case "brevo":
		if c.BrevoAPIKey == "" {
			return errors.New("missing required config: BREVO_API_KEY")
		}
		if c.BrevoFrom == "" {
			return errors.New("missing required config: BREVO_FROM")
		}
	default:
		return fmt.Errorf("invalid config: EMAIL_PROVIDER %q not in [smtp, resend, brevo]", c.EmailProvider)
	}

	return nil
}

// CORSAllowOrigins parses comma-separated CORS_ALLOW_ORIGIN entries into a
// trimmed slice of non-empty origin strings.
func (c *Config) CORSAllowOrigins() []string {
	parts := strings.Split(c.CORSAllowOrigin, ",")
	origins := make([]string, 0, len(parts))
	for _, p := range parts {
		if trimmed := strings.TrimSpace(p); trimmed != "" {
			origins = append(origins, trimmed)
		}
	}
	return origins
}

func getEnv(key string, dotEnvMap map[string]string) string {
	// Priority 1: OS environment variables (12-factor: runtime env overrides .env)
	if val, ok := os.LookupEnv(key); ok {
		return val
	}
	// Priority 2: .env file fallback
	if val, ok := dotEnvMap[key]; ok {
		return val
	}
	return ""
}

// loadDotEnv loads a .env file into a map[string]string.
func loadDotEnv(filename string) map[string]string {
	envMap := make(map[string]string)
	file, err := os.Open(filename)
	if err != nil {
		return envMap
	}
	defer file.Close()

	scanner := bufio.NewScanner(file)
	for scanner.Scan() {
		line := scanner.Text()
		if strings.HasPrefix(line, "#") || !strings.Contains(line, "=") {
			continue
		}
		parts := strings.SplitN(line, "=", 2)
		key := strings.TrimSpace(parts[0])
		value := strings.TrimSpace(parts[1])
		envMap[key] = value
	}
	return envMap
}

// parseIntEnv parses an integer environment variable with a default value.
// Returns error if the env var is set but not a valid integer.
func parseIntEnv(key string, dotEnvMap map[string]string, defaultValue int) (int, error) {
	valStr := getEnv(key, dotEnvMap)
	if valStr == "" {
		return defaultValue, nil
	}
	val, err := strconv.Atoi(valStr)
	if err != nil {
		return defaultValue, fmt.Errorf("invalid %s value %q: %w", key, valStr, err)
	}
	return val, nil
}

// parseInt32Env parses an int32 environment variable with a default value.
// Returns error if the env var is set but not a valid integer.
func parseInt32Env(key string, dotEnvMap map[string]string, defaultValue int32) (int32, error) {
	valStr := getEnv(key, dotEnvMap)
	if valStr == "" {
		return defaultValue, nil
	}
	val, err := strconv.ParseInt(valStr, 10, 32)
	if err != nil {
		return defaultValue, fmt.Errorf("invalid %s value %q: %w", key, valStr, err)
	}
	return int32(val), nil
}

// getEnvOrDefault returns the value of key from dotEnvMap or OS env,
// falling back to defaultValue when the key is absent or empty.
func getEnvOrDefault(key string, dotEnvMap map[string]string, defaultValue string) string {
	if val := getEnv(key, dotEnvMap); val != "" {
		return val
	}
	return defaultValue
}

// parseBoolEnv parses a boolean environment variable with a default value.
// Returns error if the env var is set but not a valid boolean.
func parseBoolEnv(key string, dotEnvMap map[string]string, defaultValue bool) (bool, error) {
	valStr := getEnv(key, dotEnvMap)
	if valStr == "" {
		return defaultValue, nil
	}
	val, err := strconv.ParseBool(valStr)
	if err != nil {
		return defaultValue, fmt.Errorf("invalid %s value %q: %w", key, valStr, err)
	}
	return val, nil
}
