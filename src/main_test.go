package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/labstack/echo/v4"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestRegisterHealthRoutes(t *testing.T) {
	rows := []struct {
		name       string
		path       string
		ping       func(ctx context.Context) error
		wantCode   int
		wantStatus string
	}{
		{
			name:       "live returns 200 even when DB ping fails",
			path:       "/live",
			ping:       func(context.Context) error { return errors.New("db down") },
			wantCode:   http.StatusOK,
			wantStatus: "alive",
		},
		{
			name:       "ready returns 200 when DB ping succeeds",
			path:       "/ready",
			ping:       func(context.Context) error { return nil },
			wantCode:   http.StatusOK,
			wantStatus: "ready",
		},
		{
			name:       "ready returns 503 when DB ping fails",
			path:       "/ready",
			ping:       func(context.Context) error { return errors.New("connection refused") },
			wantCode:   http.StatusServiceUnavailable,
			wantStatus: "unavailable",
		},
		{
			name:       "health returns 200 when DB ping succeeds",
			path:       "/health",
			ping:       func(context.Context) error { return nil },
			wantCode:   http.StatusOK,
			wantStatus: "ok",
		},
		{
			name:       "health returns 503 when DB ping fails",
			path:       "/health",
			ping:       func(context.Context) error { return errors.New("connection refused") },
			wantCode:   http.StatusServiceUnavailable,
			wantStatus: "unavailable",
		},
		{
			name:       "health returns 503 when ping function is nil",
			path:       "/health",
			ping:       nil,
			wantCode:   http.StatusServiceUnavailable,
			wantStatus: "unavailable",
		},
	}

	for _, r := range rows {
		t.Run(r.name, func(t *testing.T) {
			e := echo.New()
			registerHealthRoutes(e, r.ping)

			req := httptest.NewRequest(http.MethodGet, r.path, nil)
			rec := httptest.NewRecorder()
			e.ServeHTTP(rec, req)

			assert.Equal(t, r.wantCode, rec.Code)
			var body map[string]string
			require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &body))
			assert.Equal(t, r.wantStatus, body["status"])
		})
	}
}

func TestConfigureIPExtractor(t *testing.T) {
	rows := []struct {
		name       string
		mode       string
		remoteAddr string
		xff        string
		xRealIP    string
		wantIP     string
	}{
		{
			name:       "direct ignores forwarded headers",
			mode:       "direct",
			remoteAddr: "10.0.0.1:1234",
			xff:        "203.0.113.5",
			xRealIP:    "203.0.113.6",
			wantIP:     "10.0.0.1",
		},
		{
			name:       "xff extracts client IP from X-Forwarded-For",
			mode:       "xff",
			remoteAddr: "10.0.0.1:1234",
			xff:        "203.0.113.5",
			xRealIP:    "203.0.113.6",
			wantIP:     "203.0.113.5",
		},
		{
			name:       "real-ip extracts client IP from X-Real-IP",
			mode:       "real-ip",
			remoteAddr: "10.0.0.1:1234",
			xff:        "203.0.113.5",
			xRealIP:    "203.0.113.6",
			wantIP:     "203.0.113.6",
		},
	}

	for _, r := range rows {
		t.Run(r.name, func(t *testing.T) {
			e := echo.New()
			configureIPExtractor(e, r.mode)

			var gotIP string
			e.GET("/ip", func(c echo.Context) error {
				gotIP = c.RealIP()
				return c.NoContent(http.StatusOK)
			})

			req := httptest.NewRequest(http.MethodGet, "/ip", nil)
			req.RemoteAddr = r.remoteAddr
			if r.xff != "" {
				req.Header.Set(echo.HeaderXForwardedFor, r.xff)
			}
			if r.xRealIP != "" {
				req.Header.Set(echo.HeaderXRealIP, r.xRealIP)
			}
			rec := httptest.NewRecorder()
			e.ServeHTTP(rec, req)

			assert.Equal(t, http.StatusOK, rec.Code)
			assert.Equal(t, r.wantIP, gotIP)
		})
	}
}
