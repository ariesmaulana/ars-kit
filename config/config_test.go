package config_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ariesmaulana/ars-kit/config"
)

// setRequiredEnv sets the env vars InitConfig validates as required, so tests
// can focus on the login-throttle keys. t.Setenv forbids parallel tests, and
// these do not use t.Parallel.
func setRequiredEnv(t *testing.T) {
	t.Helper()
	for k, v := range map[string]string{
		"APP_NAME":          "ars-kit",
		"DB_HOST":           "localhost",
		"DB_USER":           "postgres",
		"DB_NAME":           "ars_kit_test",
		"JWT_SECRET":        "test-secret",
		"CORS_ALLOW_ORIGIN": "http://localhost:3000",
	} {
		t.Setenv(k, v)
	}
}

func TestInitConfigLoginThrottleDefaults(t *testing.T) {
	setRequiredEnv(t)

	cfg, err := config.InitConfig()
	if err != nil {
		t.Fatalf("InitConfig() error = %v", err)
	}

	if cfg.LoginMaxFailedAttempts != 5 {
		t.Errorf("LoginMaxFailedAttempts = %d, want default 5", cfg.LoginMaxFailedAttempts)
	}
	if cfg.LoginFailedWindowMinutes != 15 {
		t.Errorf("LoginFailedWindowMinutes = %d, want default 15", cfg.LoginFailedWindowMinutes)
	}
	if cfg.LoginLockoutMinutes != 15 {
		t.Errorf("LoginLockoutMinutes = %d, want default 15", cfg.LoginLockoutMinutes)
	}
}

func TestInitConfigLoginThrottleCustom(t *testing.T) {
	setRequiredEnv(t)
	t.Setenv("LOGIN_MAX_FAILED_ATTEMPTS", "7")
	t.Setenv("LOGIN_FAILED_WINDOW_MINUTES", "30")
	t.Setenv("LOGIN_LOCKOUT_MINUTES", "60")

	cfg, err := config.InitConfig()
	if err != nil {
		t.Fatalf("InitConfig() error = %v", err)
	}

	if cfg.LoginMaxFailedAttempts != 7 {
		t.Errorf("LoginMaxFailedAttempts = %d, want 7", cfg.LoginMaxFailedAttempts)
	}
	if cfg.LoginFailedWindowMinutes != 30 {
		t.Errorf("LoginFailedWindowMinutes = %d, want 30", cfg.LoginFailedWindowMinutes)
	}
	if cfg.LoginLockoutMinutes != 60 {
		t.Errorf("LoginLockoutMinutes = %d, want 60", cfg.LoginLockoutMinutes)
	}
}

func TestInitConfigWorkflowStepTimeoutDefault(t *testing.T) {
	setRequiredEnv(t)

	cfg, err := config.InitConfig()
	if err != nil {
		t.Fatalf("InitConfig() error = %v", err)
	}

	if cfg.WorkflowStepTimeoutSec != 60 {
		t.Errorf("WorkflowStepTimeoutSec = %d, want default 60", cfg.WorkflowStepTimeoutSec)
	}
}

func TestInitConfigWorkflowStepTimeoutCustom(t *testing.T) {
	setRequiredEnv(t)
	t.Setenv("WORKFLOW_STEP_TIMEOUT", "15")

	cfg, err := config.InitConfig()
	if err != nil {
		t.Fatalf("InitConfig() error = %v", err)
	}

	if cfg.WorkflowStepTimeoutSec != 15 {
		t.Errorf("WorkflowStepTimeoutSec = %d, want 15", cfg.WorkflowStepTimeoutSec)
	}
}

func TestInitConfigWorkflowStepTimeoutInvalid(t *testing.T) {
	setRequiredEnv(t)
	t.Setenv("WORKFLOW_STEP_TIMEOUT", "soon")

	if _, err := config.InitConfig(); err == nil {
		t.Fatal("InitConfig() error = nil, want an error for non-numeric WORKFLOW_STEP_TIMEOUT")
	}
}

func TestInitConfigEmailDisabledByDefault(t *testing.T) {
	setRequiredEnv(t)

	cfg, err := config.InitConfig()
	if err != nil {
		t.Fatalf("InitConfig() error = %v", err)
	}

	if cfg.EmailProvider != "" {
		t.Errorf("EmailProvider = %q, want empty (disabled)", cfg.EmailProvider)
	}
	// SMTP host/port still loaded from env (or defaults) even when disabled.
	if cfg.SMTPHost != "smtp.gmail.com" {
		t.Errorf("SMTPHost = %q, want default smtp.gmail.com", cfg.SMTPHost)
	}
	if cfg.SMTPPort != 587 {
		t.Errorf("SMTPPort = %d, want default 587", cfg.SMTPPort)
	}
}

func TestInitConfigEmailSMTPWithCreds(t *testing.T) {
	setRequiredEnv(t)
	t.Setenv("EMAIL_PROVIDER", "smtp")
	t.Setenv("SMTP_USERNAME", "user@test.com")
	t.Setenv("SMTP_PASSWORD", "pass")
	t.Setenv("SMTP_FROM", "from@test.com")

	cfg, err := config.InitConfig()
	if err != nil {
		t.Fatalf("InitConfig() error = %v", err)
	}
	if cfg.EmailProvider != "smtp" {
		t.Errorf("EmailProvider = %q, want smtp", cfg.EmailProvider)
	}
}

func TestInitConfigEmailSMTPMissingCreds(t *testing.T) {
	setRequiredEnv(t)
	t.Setenv("EMAIL_PROVIDER", "smtp")

	_, err := config.InitConfig()
	if err == nil {
		t.Fatal("InitConfig() error = nil, want error for missing SMTP_USERNAME")
	}
}

func TestInitConfigEmailProviderValidation(t *testing.T) {
	for _, tc := range []struct {
		name string
		env  map[string]string
		want string // error substring, empty = success
	}{
		{
			name: "resend ok",
			env:  map[string]string{"EMAIL_PROVIDER": "resend", "RESEND_API_KEY": "k", "RESEND_FROM": "f@e.com"},
		},
		{
			name: "resend missing key",
			env:  map[string]string{"EMAIL_PROVIDER": "resend", "RESEND_FROM": "f@e.com"},
			want: "RESEND_API_KEY",
		},
		{
			name: "brevo ok",
			env:  map[string]string{"EMAIL_PROVIDER": "brevo", "BREVO_API_KEY": "k", "BREVO_FROM": "f@e.com"},
		},
		{
			name: "brevo missing from",
			env:  map[string]string{"EMAIL_PROVIDER": "brevo", "BREVO_API_KEY": "k"},
			want: "BREVO_FROM",
		},
		{
			name: "unknown provider",
			env:  map[string]string{"EMAIL_PROVIDER": "ses"},
			want: "EMAIL_PROVIDER",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			setRequiredEnv(t)
			// Strip default smtp creds so only the provider under test matters.
			t.Setenv("SMTP_USERNAME", "")
			t.Setenv("SMTP_PASSWORD", "")
			t.Setenv("SMTP_FROM", "")
			for k, v := range tc.env {
				t.Setenv(k, v)
			}

			_, err := config.InitConfig()
			if tc.want == "" {
				if err != nil {
					t.Fatalf("InitConfig() error = %v, want nil", err)
				}
				return
			}
			if err == nil {
				t.Fatalf("InitConfig() error = nil, want error containing %q", tc.want)
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Errorf("InitConfig() error = %v, want it to contain %q", err, tc.want)
			}
		})
	}
}

func TestInitConfigLoginThrottleInvalid(t *testing.T) {
	for _, tc := range []struct {
		name string
		env  map[string]string
	}{
		{
			name: "zero max failed attempts",
			env:  map[string]string{"LOGIN_MAX_FAILED_ATTEMPTS": "0"},
		},
		{
			name: "zero failed window",
			env:  map[string]string{"LOGIN_FAILED_WINDOW_MINUTES": "0"},
		},
		{
			name: "zero lockout duration",
			env:  map[string]string{"LOGIN_LOCKOUT_MINUTES": "0"},
		},
		{
			name: "non-numeric value",
			env:  map[string]string{"LOGIN_MAX_FAILED_ATTEMPTS": "many"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			setRequiredEnv(t)
			for k, v := range tc.env {
				t.Setenv(k, v)
			}

			_, err := config.InitConfig()
			if err == nil {
				t.Fatalf("InitConfig() error = nil, want an error for %s", tc.name)
			}
		})
	}
}

func TestInitConfigEnvPriority(t *testing.T) {
	dotEnvContent := strings.Join([]string{
		"APP_NAME=dotenv-app",
		"DB_HOST=dotenv-host",
		"DB_USER=dotenv-user",
		"DB_NAME=dotenv-db",
		"JWT_SECRET=dotenv-secret",
		"CORS_ALLOW_ORIGIN=http://dotenv.example.com",
		"EMAIL_PROVIDER=smtp",
		"SMTP_USERNAME=u",
		"SMTP_PASSWORD=p",
		"SMTP_FROM=f@example.com",
	}, "\n")

	for _, tc := range []struct {
		name              string
		osEnv             map[string]string
		wantAppName       string
		wantEmailProvider string
	}{
		{
			name:              "uses .env when OS env is unset",
			osEnv:             map[string]string{},
			wantAppName:       "dotenv-app",
			wantEmailProvider: "smtp",
		},
		{
			name: "OS env overrides .env",
			osEnv: map[string]string{
				"APP_NAME": "os-app",
			},
			wantAppName:       "os-app",
			wantEmailProvider: "smtp",
		},
		{
			name: "explicit empty OS env overrides .env",
			osEnv: map[string]string{
				"APP_NAME":       "os-app",
				"EMAIL_PROVIDER": "",
			},
			wantAppName:       "os-app",
			wantEmailProvider: "",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			if err := os.WriteFile(filepath.Join(dir, ".env"), []byte(dotEnvContent), 0o644); err != nil {
				t.Fatalf("WriteFile(.env) error = %v", err)
			}
			t.Chdir(dir)

			// Ensure clean OS env baseline for keys defined in .env.
			for _, k := range []string{"APP_NAME", "EMAIL_PROVIDER"} {
				_ = os.Unsetenv(k)
			}
			for k, v := range tc.osEnv {
				t.Setenv(k, v)
			}

			cfg, err := config.InitConfig()
			if err != nil {
				t.Fatalf("InitConfig() error = %v", err)
			}
			if cfg.AppName != tc.wantAppName {
				t.Errorf("AppName = %q, want %q", cfg.AppName, tc.wantAppName)
			}
			if cfg.EmailProvider != tc.wantEmailProvider {
				t.Errorf("EmailProvider = %q, want %q", cfg.EmailProvider, tc.wantEmailProvider)
			}
		})
	}
}

func TestInitConfigDBSSLModeAndJWT(t *testing.T) {
	t.Run("defaults", func(t *testing.T) {
		setRequiredEnv(t)
		cfg, err := config.InitConfig()
		if err != nil {
			t.Fatalf("InitConfig() error = %v", err)
		}
		if cfg.DBSSLMode != "disable" {
			t.Errorf("DBSSLMode = %q, want disable", cfg.DBSSLMode)
		}
		if cfg.JWTAccessExpiryMinutes != 15 {
			t.Errorf("JWTAccessExpiryMinutes = %d, want 15", cfg.JWTAccessExpiryMinutes)
		}
		if cfg.JWTRefreshExpiryHours != 168 {
			t.Errorf("JWTRefreshExpiryHours = %d, want 168", cfg.JWTRefreshExpiryHours)
		}
		if cfg.CookieDomain != "" {
			t.Errorf("CookieDomain = %q, want empty", cfg.CookieDomain)
		}
	})

	t.Run("custom valid values", func(t *testing.T) {
		setRequiredEnv(t)
		t.Setenv("DB_SSLMODE", "require")
		t.Setenv("JWT_ACCESS_EXPIRY_MINUTES", "30")
		t.Setenv("JWT_REFRESH_EXPIRY_HOURS", "72")
		t.Setenv("COOKIE_DOMAIN", "example.com")

		cfg, err := config.InitConfig()
		if err != nil {
			t.Fatalf("InitConfig() error = %v", err)
		}
		if cfg.DBSSLMode != "require" {
			t.Errorf("DBSSLMode = %q, want require", cfg.DBSSLMode)
		}
		if cfg.JWTAccessExpiryMinutes != 30 {
			t.Errorf("JWTAccessExpiryMinutes = %d, want 30", cfg.JWTAccessExpiryMinutes)
		}
		if cfg.JWTRefreshExpiryHours != 72 {
			t.Errorf("JWTRefreshExpiryHours = %d, want 72", cfg.JWTRefreshExpiryHours)
		}
		if cfg.CookieDomain != "example.com" {
			t.Errorf("CookieDomain = %q, want example.com", cfg.CookieDomain)
		}
	})

	for _, tc := range []struct {
		name string
		env  map[string]string
		want string
	}{
		{
			name: "invalid DB_SSLMODE",
			env:  map[string]string{"DB_SSLMODE": "bogus"},
			want: "DB_SSLMODE",
		},
		{
			name: "zero JWT_ACCESS_EXPIRY_MINUTES",
			env:  map[string]string{"JWT_ACCESS_EXPIRY_MINUTES": "0"},
			want: "JWT_ACCESS_EXPIRY_MINUTES",
		},
		{
			name: "negative JWT_REFRESH_EXPIRY_HOURS",
			env:  map[string]string{"JWT_REFRESH_EXPIRY_HOURS": "-1"},
			want: "JWT_REFRESH_EXPIRY_HOURS",
		},
		{
			name: "non-numeric JWT_ACCESS_EXPIRY_MINUTES",
			env:  map[string]string{"JWT_ACCESS_EXPIRY_MINUTES": "abc"},
			want: "JWT_ACCESS_EXPIRY_MINUTES",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			setRequiredEnv(t)
			for k, v := range tc.env {
				t.Setenv(k, v)
			}
			_, err := config.InitConfig()
			if err == nil {
				t.Fatalf("InitConfig() error = nil, want error containing %q", tc.want)
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Errorf("InitConfig() error = %v, want substring %q", err, tc.want)
			}
		})
	}
}

func TestInitConfigCORSProxyAndRetention(t *testing.T) {
	t.Run("defaults", func(t *testing.T) {
		setRequiredEnv(t)
		cfg, err := config.InitConfig()
		if err != nil {
			t.Fatalf("InitConfig() error = %v", err)
		}
		if cfg.TrustedProxyMode != "direct" {
			t.Errorf("TrustedProxyMode = %q, want direct", cfg.TrustedProxyMode)
		}
		if cfg.RetentionTokenDays != 30 {
			t.Errorf("RetentionTokenDays = %d, want 30", cfg.RetentionTokenDays)
		}
		if cfg.RetentionWorkflowDays != 14 {
			t.Errorf("RetentionWorkflowDays = %d, want 14", cfg.RetentionWorkflowDays)
		}
		gotOrigins := cfg.CORSAllowOrigins()
		if len(gotOrigins) != 1 || gotOrigins[0] != "http://localhost:3000" {
			t.Errorf("CORSAllowOrigins() = %v, want [http://localhost:3000]", gotOrigins)
		}
	})

	t.Run("multi-origin CORS, custom proxy mode, and custom retention", func(t *testing.T) {
		setRequiredEnv(t)
		t.Setenv("CORS_ALLOW_ORIGIN", " https://app.example.com , , https://admin.example.com ")
		t.Setenv("TRUSTED_PROXY_MODE", "xff")
		t.Setenv("RETENTION_TOKEN_DAYS", "45")
		t.Setenv("RETENTION_WORKFLOW_DAYS", "7")

		cfg, err := config.InitConfig()
		if err != nil {
			t.Fatalf("InitConfig() error = %v", err)
		}
		wantOrigins := []string{"https://app.example.com", "https://admin.example.com"}
		gotOrigins := cfg.CORSAllowOrigins()
		if len(gotOrigins) != len(wantOrigins) || gotOrigins[0] != wantOrigins[0] || gotOrigins[1] != wantOrigins[1] {
			t.Errorf("CORSAllowOrigins() = %v, want %v", gotOrigins, wantOrigins)
		}
		if cfg.TrustedProxyMode != "xff" {
			t.Errorf("TrustedProxyMode = %q, want xff", cfg.TrustedProxyMode)
		}
		if cfg.RetentionTokenDays != 45 || cfg.RetentionWorkflowDays != 7 {
			t.Errorf("retention = (%d, %d), want (45, 7)", cfg.RetentionTokenDays, cfg.RetentionWorkflowDays)
		}
	})

	for _, tc := range []struct {
		name string
		env  map[string]string
		want string
	}{
		{
			name: "wildcard CORS rejected",
			env:  map[string]string{"CORS_ALLOW_ORIGIN": "*"},
			want: "CORS_ALLOW_ORIGIN",
		},
		{
			name: "multi-origin with wildcard rejected",
			env:  map[string]string{"CORS_ALLOW_ORIGIN": "https://a.com, *"},
			want: "CORS_ALLOW_ORIGIN",
		},
		{
			name: "comma-only CORS rejected",
			env:  map[string]string{"CORS_ALLOW_ORIGIN": " , , "},
			want: "CORS_ALLOW_ORIGIN",
		},
		{
			name: "invalid TRUSTED_PROXY_MODE",
			env:  map[string]string{"TRUSTED_PROXY_MODE": "forwarded"},
			want: "TRUSTED_PROXY_MODE",
		},
		{
			name: "zero RETENTION_TOKEN_DAYS",
			env:  map[string]string{"RETENTION_TOKEN_DAYS": "0"},
			want: "RETENTION_TOKEN_DAYS",
		},
		{
			name: "negative RETENTION_WORKFLOW_DAYS",
			env:  map[string]string{"RETENTION_WORKFLOW_DAYS": "-5"},
			want: "RETENTION_WORKFLOW_DAYS",
		},
		{
			name: "non-numeric RETENTION_TOKEN_DAYS",
			env:  map[string]string{"RETENTION_TOKEN_DAYS": "abc"},
			want: "RETENTION_TOKEN_DAYS",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			setRequiredEnv(t)
			for k, v := range tc.env {
				t.Setenv(k, v)
			}
			_, err := config.InitConfig()
			if err == nil {
				t.Fatalf("InitConfig() error = nil, want error containing %q", tc.want)
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Errorf("InitConfig() error = %v, want substring %q", err, tc.want)
			}
		})
	}
}
