package user

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/labstack/echo/v4"
	"github.com/labstack/echo/v4/middleware"
	"github.com/rs/xid"
	"github.com/rs/zerolog/log"
)

// Handler handles HTTP requests for user operations
type Handler struct {
	service    Service
	jwtService *JWTService
}

// statusForError maps an operation ErrorCode to an HTTP status. Client errors
// default to 400; only real system failures map to 500. 401/403 stay distinct
// because end users rely on them; 429 signals a throttled/locked account.
func statusForError(code ErrorCode) int {
	switch code {
	case ErrorCodeUnauthorized:
		return http.StatusUnauthorized
	case ErrorCodeForbidden:
		return http.StatusForbidden
	case ErrorCodeLocked:
		return http.StatusTooManyRequests
	case ErrorCodeNotFound:
		return http.StatusNotFound
	case ErrorCodeInternal:
		return http.StatusInternalServerError
	default:
		return http.StatusBadRequest
	}
}

// bindJSON binds the JSON request body into dst, tolerating curl bodies that
// got line-wrapped when pasted. A raw CR/LF is only legal in JSON as
// whitespace between tokens, so stripping it never breaks valid JSON — it only
// repairs the common wrapped-string mistake, e.g.
//
//	"full_name":"Jane\nWorkflow" → "full_name":"Jane Workflow"
func bindJSON(c echo.Context, dst any) error {
	// Reject non-JSON payloads, mirroring echo's default binder.
	if !strings.Contains(c.Request().Header.Get(echo.HeaderContentType), "application/json") {
		return fmt.Errorf("unsupported media type %q", c.Request().Header.Get(echo.HeaderContentType))
	}
	body, err := io.ReadAll(c.Request().Body)
	if err != nil {
		return err
	}
	body = bytes.ReplaceAll(body, []byte{'\r'}, nil)
	body = bytes.ReplaceAll(body, []byte{'\n'}, nil)
	return json.Unmarshal(body, dst)
}

// NewHandler creates a new user handler
func NewHandler(service Service, jwtService *JWTService) *Handler {
	return &Handler{
		service:    service,
		jwtService: jwtService,
	}
}

// RegisterRoutes registers all user routes under the provided version group.
// Example: pass e.Group("/api/v1") from main — routes become /api/v1/users/...
func (h *Handler) RegisterRoutes(g *echo.Group) {
	users := g.Group("/users")

	// Stricter rate limiting on auth endpoints: 2 req/s per IP, burst of 5
	authLimiter := middleware.RateLimiterWithConfig(middleware.RateLimiterConfig{
		Store: middleware.NewRateLimiterMemoryStoreWithConfig(
			middleware.RateLimiterMemoryStoreConfig{
				Rate:      2,
				Burst:     5,
				ExpiresIn: 5 * time.Minute,
			},
		),
		DenyHandler: func(c echo.Context, identifier string, err error) error {
			return c.JSON(http.StatusTooManyRequests, map[string]interface{}{
				"success": false,
				"message": "Too many requests, please try again later",
			})
		},
	})

	// Public routes
	public := users.Group("", authLimiter)
	public.POST("/register", h.Register)

	public.POST("/login", h.Login)
	public.POST("/refresh", h.Refresh)
	public.POST("/logout", h.Logout)
	public.POST("/forgot-password", h.ForgotPassword)
	public.POST("/reset-password", h.ResetPassword)
	public.POST("/send-verification", h.SendVerificationEmail)
	public.POST("/verify-email", h.VerifyEmail)

	// Protected routes
	protected := users.Group("")
	protected.Use(h.jwtService.JWTMiddleware())
	protected.GET("/profile", h.Profile)
	protected.PUT("/profile", h.UpdateProfile)
	protected.PUT("/profile/username", h.UpdateUsername)
	protected.PUT("/profile/password", h.UpdatePassword)
	protected.GET("/profile/avatar", h.GetAvatar)
	protected.PUT("/profile/avatar", h.UploadAvatar, middleware.BodyLimit("3M"))
	protected.GET("/roles", h.ListRoles)
	protected.GET("/permissions", h.ListPermissions)
	protected.GET("/audit/permissions", h.ListPermissionAudit)
	protected.POST("/roles/assign", h.AssignRole)
	protected.POST("/roles/unassign", h.UnassignRole)
	protected.POST("/roles/permissions/grant", h.AssignPermissionToRole)
	protected.POST("/roles/permissions/revoke", h.RemovePermissionFromRole)

	// Admin routes (super_user-gated inside the service)
	protected.GET("", h.ListUsers)
	protected.GET("/:id", h.GetUser)
	protected.GET("/:id/roles", h.GetUserRoles)
	protected.PUT("/:id/status", h.UpdateUserStatus)
	protected.DELETE("/:id", h.DeleteUser)
}

// HTTP Request/Response structs

// RegisterRequest represents the HTTP request body for user registration
type RegisterRequest struct {
	Username string `json:"username" validate:"required,min=5,max=50"`
	Email    string `json:"email" validate:"required,email"`
	FullName string `json:"full_name" validate:"required,max=100"`
	Password string `json:"password" validate:"required,min=12,max=72"`
}

// LoginRequest represents the HTTP request body for user login
type LoginRequest struct {
	Username string `json:"username" validate:"required"`
	Password string `json:"password" validate:"required"`
}

// RefreshRequest represents the HTTP request body for rotating a refresh
// token. The field is optional: when omitted the refresh cookie is used.
type RefreshRequest struct {
	RefreshToken string `json:"refresh_token"`
}

// ForgotPasswordRequest represents the HTTP request body for forgot-password.
type ForgotPasswordRequest struct {
	Email string `json:"email" validate:"required,email"`
}

// ResetPasswordRequest represents the HTTP request body for resetting a
// password using the token emailed by forgot-password.
type ResetPasswordRequest struct {
	Token       string `json:"token" validate:"required"`
	NewPassword string `json:"new_password" validate:"required,min=12,max=72"`
}

// SendVerificationRequest represents the HTTP request body for requesting a
// verification email.
type SendVerificationRequest struct {
	Email string `json:"email" validate:"required,email"`
}

// VerifyEmailRequest represents the HTTP request body for verifying an email
// using the token emailed after sign-up.
type VerifyEmailRequest struct {
	Token string `json:"token" validate:"required"`
}

// MessageResponse is a success/message envelope for actions that return no
// data (forgot-password, reset-password, email verification).
type MessageResponse struct {
	Success bool   `json:"success"`
	Message string `json:"message"`
}

// UpdateUsernameRequest represents the HTTP request body for updating username
type UpdateUsernameRequest struct {
	NewUsername string `json:"new_username" validate:"required,min=5,max=50"`
}

// UpdateProfileRequest represents the HTTP request body for updating profile fields.
type UpdateProfileRequest struct {
	FullName string `json:"full_name" validate:"required,max=100"`
}

// UpdatePasswordRequest represents the HTTP request body for updating password
type UpdatePasswordRequest struct {
	OldPassword string `json:"old_password" validate:"required"`
	NewPassword string `json:"new_password" validate:"required,min=12,max=72"`
}

// UpdateUserStatusRequest represents the HTTP request body for setting a
// user's status. Values: "active", "disabled", "suspended".
type UpdateUserStatusRequest struct {
	Status string `json:"status" validate:"required"`
}

// UserDTO represents a user in HTTP responses (without password)
type UserDTO struct {
	Id              int        `json:"id"`
	Username        string     `json:"username"`
	Email           string     `json:"email"`
	FullName        string     `json:"full_name"`
	Status          UserStatus `json:"status,omitempty"`
	AvatarKey       *string    `json:"avatar_key,omitempty"`
	EmailVerifiedAt *time.Time `json:"email_verified_at,omitempty"`
	LastLoginAt     *time.Time `json:"last_login_at,omitempty"`
	CreatedAt       time.Time  `json:"created_at"`
	UpdatedAt       time.Time  `json:"updated_at"`
}

// PaginationResponse holds pagination metadata for list responses
type PaginationResponse struct {
	Page       int `json:"page"`
	PageSize   int `json:"page_size"`
	Total      int `json:"total"`
	TotalPages int `json:"total_pages"`
}

// AuthResponse represents the HTTP response for authentication operations
// (register, login, refresh).
//
// LockedUntil and RetryAfterSeconds are populated when the account is locked
// so clients can show when it unlocks instead of guessing from the message.
// AccessToken is a short-lived JWT; RefreshToken is an opaque token that can
// be exchanged once at POST /users/refresh.
type AuthResponse struct {
	Success           bool       `json:"success"`
	Message           string     `json:"message"`
	Token             string     `json:"token,omitempty"`
	RefreshToken      string     `json:"refresh_token,omitempty"`
	User              *UserDTO   `json:"user,omitempty"`
	LockedUntil       *time.Time `json:"locked_until,omitempty"`
	RetryAfterSeconds int        `json:"retry_after_seconds,omitempty"`
}

// UserResponse represents the HTTP response for user operations
type UserResponse struct {
	Success bool     `json:"success"`
	Message string   `json:"message"`
	Data    *UserDTO `json:"data,omitempty"`
}

func toUserDTO(user User) UserDTO {
	return UserDTO{
		Id:              user.Id,
		Username:        user.Username,
		Email:           user.Email,
		FullName:        user.FullName,
		Status:          user.Status,
		AvatarKey:       user.AvatarKey,
		EmailVerifiedAt: user.EmailVerifiedAt,
		LastLoginAt:     user.LastLoginAt,
		CreatedAt:       user.CreatedAt,
		UpdatedAt:       user.UpdatedAt,
	}
}

// Register handles POST /api/v1/users/register
// @Summary Register a new user
// @Description Create a new user account and send a verification email. Does not issue auth tokens until the email is verified.
// @Tags users
// @Accept json
// @Produce json
// @Param user body RegisterRequest true "User registration data"
// @Success 201 {object} AuthResponse
// @Failure 400 {object} AuthResponse
// @Failure 500 {object} AuthResponse
// @Router /api/v1/users/register [post]
func (h *Handler) Register(c echo.Context) error {
	traceID := xid.New().String()

	var req RegisterRequest
	if err := bindJSON(c, &req); err != nil {
		log.Err(err).Str("path", c.Path()).Msg("failed to bind JSON request body")
		return c.JSON(http.StatusBadRequest, AuthResponse{
			Success: false,
			Message: "Invalid request body",
		})
	}

	output := h.service.Register(c.Request().Context(), &RegisterInput{
		TraceId:  traceID,
		Username: req.Username,
		Email:    req.Email,
		FullName: req.FullName,
		Password: req.Password,
	})

	if !output.Success {
		return c.JSON(statusForError(output.ErrorCode), AuthResponse{
			Success: false,
			Message: output.Message,
		})
	}

	dto := toUserDTO(output.User)
	return c.JSON(http.StatusCreated, AuthResponse{
		Success: true,
		Message: "User registered successfully",
		User:    &dto,
	})
}

// Login handles POST /api/v1/users/login
// @Summary Login user
// @Description Authenticate user and return JWT token
// @Tags users
// @Accept json
// @Produce json
// @Param credentials body LoginRequest true "User credentials"
// @Success 200 {object} AuthResponse
// @Failure 400 {object} AuthResponse
// @Failure 401 {object} AuthResponse
// @Failure 500 {object} AuthResponse
// @Router /api/v1/users/login [post]
func (h *Handler) Login(c echo.Context) error {
	traceID := xid.New().String()

	var req LoginRequest
	if err := bindJSON(c, &req); err != nil {
		log.Err(err).Str("path", c.Path()).Msg("failed to bind JSON request body")
		return c.JSON(http.StatusBadRequest, AuthResponse{
			Success: false,
			Message: "Invalid request body",
		})
	}

	output := h.service.Login(c.Request().Context(), &LoginInput{
		TraceId:  traceID,
		Username: req.Username,
		Password: req.Password,
	})

	if !output.Success {
		return c.JSON(statusForError(output.ErrorCode), AuthResponse{
			Success:           false,
			Message:           output.Message,
			LockedUntil:       output.LockedUntil,
			RetryAfterSeconds: output.RetryAfterSeconds,
		})
	}

	// Set tokens in cookies (access + refresh)
	h.jwtService.SetTokenCookie(c, output.AccessToken)
	h.jwtService.SetRefreshTokenCookie(c, output.RefreshToken)

	dto := toUserDTO(output.User)
	return c.JSON(http.StatusOK, AuthResponse{
		Success:      true,
		Message:      "Login successful",
		Token:        output.AccessToken,
		RefreshToken: output.RefreshToken,
		User:         &dto,
	})
}

// Refresh handles POST /api/v1/users/refresh
// @Summary Rotate refresh token
// @Description Exchange a refresh token for a fresh access + refresh pair.
// @Description The presented refresh token is revoked server-side (rotation),
// @Description so each refresh token can be used exactly once.
// @Tags users
// @Accept json
// @Produce json
// @Param credentials body RefreshRequest true "Refresh token (optional if refresh cookie is sent)"
// @Success 200 {object} AuthResponse
// @Failure 400 {object} AuthResponse
// @Failure 401 {object} AuthResponse
// @Failure 500 {object} AuthResponse
// @Router /api/v1/users/refresh [post]
func (h *Handler) Refresh(c echo.Context) error {
	traceID := xid.New().String()

	var req RefreshRequest
	if err := bindJSON(c, &req); err != nil {
		log.Err(err).Str("path", c.Path()).Msg("failed to bind JSON request body")
		return c.JSON(http.StatusBadRequest, AuthResponse{
			Success: false,
			Message: "Invalid request body",
		})
	}

	// The body wins when present; otherwise fall back to the refresh cookie.
	refreshToken := req.RefreshToken
	if refreshToken == "" {
		refreshToken, _ = h.jwtService.ExtractRefreshToken(c)
	}

	output := h.service.Refresh(c.Request().Context(), &RefreshInput{
		TraceId:      traceID,
		RefreshToken: refreshToken,
	})

	if !output.Success {
		return c.JSON(statusForError(output.ErrorCode), AuthResponse{
			Success: false,
			Message: output.Message,
		})
	}

	// Set tokens in cookies (access + refresh)
	h.jwtService.SetTokenCookie(c, output.AccessToken)
	h.jwtService.SetRefreshTokenCookie(c, output.RefreshToken)

	dto := toUserDTO(output.User)
	return c.JSON(http.StatusOK, AuthResponse{
		Success:      true,
		Message:      "Session refreshed",
		Token:        output.AccessToken,
		RefreshToken: output.RefreshToken,
		User:         &dto,
	})
}

// Logout handles POST /api/v1/users/logout
// @Summary Logout user
// @Description Revoke the refresh token server-side and clear authentication
// @Description cookies. The refresh token is read from the request body or the
// @Description refresh cookie.
// @Tags users
// @Accept json
// @Produce json
// @Param credentials body RefreshRequest false "Refresh token (optional if refresh cookie is sent)"
// @Success 200 {object} UserResponse
// @Failure 400 {object} UserResponse
// @Failure 401 {object} UserResponse
// @Failure 500 {object} UserResponse
// @Router /api/v1/users/logout [post]
func (h *Handler) Logout(c echo.Context) error {
	traceID := xid.New().String()

	var req RefreshRequest
	_ = bindJSON(c, &req)

	refreshToken := req.RefreshToken
	if refreshToken == "" {
		refreshToken, _ = h.jwtService.ExtractRefreshToken(c)
	}

	// Revoke server-side when a refresh token is presented; revoking is
	// idempotent, so a missing/expired token still ends the client session.
	if refreshToken != "" {
		output := h.service.Logout(c.Request().Context(), &LogoutInput{
			TraceId:      traceID,
			RefreshToken: refreshToken,
		})
		if !output.Success {
			return c.JSON(statusForError(output.ErrorCode), UserResponse{
				Success: false,
				Message: output.Message,
			})
		}
	}

	h.jwtService.ClearTokenCookie(c)

	return c.JSON(http.StatusOK, UserResponse{
		Success: true,
		Message: "Logged out successfully",
	})
}

// ForgotPassword handles POST /api/v1/users/forgot-password
// @Summary Request password reset
// @Description Send a password-reset email. Always returns success with a
// @Description generic message, even if the email is unknown, to avoid leaking
// @Description account existence.
// @Tags users
// @Accept json
// @Produce json
// @Param request body ForgotPasswordRequest true "Email to send reset link to"
// @Success 200 {object} MessageResponse
// @Failure 400 {object} MessageResponse
// @Failure 500 {object} MessageResponse
// @Router /api/v1/users/forgot-password [post]
func (h *Handler) ForgotPassword(c echo.Context) error {
	traceID := xid.New().String()

	var req ForgotPasswordRequest
	if err := bindJSON(c, &req); err != nil {
		log.Err(err).Str("path", c.Path()).Msg("failed to bind JSON request body")
		return c.JSON(http.StatusBadRequest, MessageResponse{
			Success: false,
			Message: "Invalid request body",
		})
	}

	output := h.service.ForgotPassword(c.Request().Context(), &ForgotPasswordInput{
		TraceId: traceID,
		Email:   req.Email,
	})

	if !output.Success {
		return c.JSON(statusForError(output.ErrorCode), MessageResponse{
			Success: false,
			Message: output.Message,
		})
	}

	return c.JSON(http.StatusOK, MessageResponse{
		Success: true,
		Message: output.Message,
	})
}

// ResetPassword handles POST /api/v1/users/reset-password
// @Summary Reset password with token
// @Description Set a new password using the token emailed by forgot-password.
// @Tags users
// @Accept json
// @Produce json
// @Param request body ResetPasswordRequest true "Reset token and new password"
// @Success 200 {object} MessageResponse
// @Failure 400 {object} MessageResponse
// @Failure 500 {object} MessageResponse
// @Router /api/v1/users/reset-password [post]
func (h *Handler) ResetPassword(c echo.Context) error {
	traceID := xid.New().String()

	var req ResetPasswordRequest
	if err := bindJSON(c, &req); err != nil {
		log.Err(err).Str("path", c.Path()).Msg("failed to bind JSON request body")
		return c.JSON(http.StatusBadRequest, MessageResponse{
			Success: false,
			Message: "Invalid request body",
		})
	}

	output := h.service.ResetPassword(c.Request().Context(), &ResetPasswordInput{
		TraceId:     traceID,
		Token:       req.Token,
		NewPassword: req.NewPassword,
	})

	if !output.Success {
		return c.JSON(statusForError(output.ErrorCode), MessageResponse{
			Success: false,
			Message: output.Message,
		})
	}

	return c.JSON(http.StatusOK, MessageResponse{
		Success: true,
		Message: output.Message,
	})
}

// SendVerificationEmail handles POST /api/v1/users/send-verification
// @Summary Request verification email
// @Description Send (or re-send) an email-verification link. Does not reveal
// @Description whether the email exists or was already verified.
// @Tags users
// @Accept json
// @Produce json
// @Param request body SendVerificationRequest true "Email to verify"
// @Success 200 {object} MessageResponse
// @Failure 400 {object} MessageResponse
// @Failure 500 {object} MessageResponse
// @Router /api/v1/users/send-verification [post]
func (h *Handler) SendVerificationEmail(c echo.Context) error {
	traceID := xid.New().String()

	var req SendVerificationRequest
	if err := bindJSON(c, &req); err != nil {
		log.Err(err).Str("path", c.Path()).Msg("failed to bind JSON request body")
		return c.JSON(http.StatusBadRequest, MessageResponse{
			Success: false,
			Message: "Invalid request body",
		})
	}

	output := h.service.SendVerificationEmail(c.Request().Context(), &SendVerificationEmailInput{
		TraceId: traceID,
		Email:   req.Email,
	})

	if !output.Success {
		return c.JSON(statusForError(output.ErrorCode), MessageResponse{
			Success: false,
			Message: output.Message,
		})
	}

	return c.JSON(http.StatusOK, MessageResponse{
		Success: true,
		Message: output.Message,
	})
}

// VerifyEmail handles POST /api/v1/users/verify-email
// @Summary Verify email with token
// @Description Confirm an email address using the token emailed after sign-up
// @Description or via send-verification.
// @Tags users
// @Accept json
// @Produce json
// @Param request body VerifyEmailRequest true "Verification token"
// @Success 200 {object} MessageResponse
// @Failure 400 {object} MessageResponse
// @Failure 500 {object} MessageResponse
// @Router /api/v1/users/verify-email [post]
func (h *Handler) VerifyEmail(c echo.Context) error {
	traceID := xid.New().String()

	var req VerifyEmailRequest
	if err := bindJSON(c, &req); err != nil {
		log.Err(err).Str("path", c.Path()).Msg("failed to bind JSON request body")
		return c.JSON(http.StatusBadRequest, MessageResponse{
			Success: false,
			Message: "Invalid request body",
		})
	}

	output := h.service.VerifyEmail(c.Request().Context(), &VerifyEmailInput{
		TraceId: traceID,
		Token:   req.Token,
	})

	if !output.Success {
		return c.JSON(statusForError(output.ErrorCode), MessageResponse{
			Success: false,
			Message: output.Message,
		})
	}

	return c.JSON(http.StatusOK, MessageResponse{
		Success: true,
		Message: output.Message,
	})
}

// Profile handles GET /api/v1/users/profile
// @Summary Get user profile
// @Description Get the authenticated user's profile
// @Tags users
// @Accept json
// @Produce json
// @Security BearerAuth
// @Success 200 {object} UserResponse
// @Failure 400 {object} UserResponse
// @Failure 401 {object} UserResponse
// @Failure 500 {object} UserResponse
// @Router /api/v1/users/profile [get]
func (h *Handler) Profile(c echo.Context) error {
	traceID := xid.New().String()

	userID, err := GetUserIdFromContext(c)
	if err != nil {
		return c.JSON(http.StatusUnauthorized, UserResponse{
			Success: false,
			Message: "User not authenticated",
		})
	}

	output := h.service.GetProfileById(c.Request().Context(), &GetProfileByIdInput{
		TraceId: traceID,
		Id:      userID,
	})

	if !output.Success {
		return c.JSON(statusForError(output.ErrorCode), UserResponse{
			Success: false,
			Message: output.Message,
		})
	}

	dto := toUserDTO(output.User)
	return c.JSON(http.StatusOK, UserResponse{
		Success: true,
		Message: output.Message,
		Data:    &dto,
	})
}

// UpdateProfile handles PUT /api/v1/users/profile
// @Summary Update profile
// @Description Update the authenticated user's full name
// @Tags users
// @Accept json
// @Produce json
// @Security BearerAuth
// @Param profile body UpdateProfileRequest true "Profile update data"
// @Success 200 {object} UserResponse
// @Failure 400 {object} UserResponse
// @Failure 401 {object} UserResponse
// @Failure 403 {object} UserResponse
// @Failure 404 {object} UserResponse
// @Failure 500 {object} UserResponse
// @Router /api/v1/users/profile [put]
func (h *Handler) UpdateProfile(c echo.Context) error {
	traceID := xid.New().String()

	userID, err := GetUserIdFromContext(c)
	if err != nil {
		return c.JSON(http.StatusUnauthorized, UserResponse{
			Success: false,
			Message: "User not authenticated",
		})
	}

	var req UpdateProfileRequest
	if err := bindJSON(c, &req); err != nil {
		log.Err(err).Str("path", c.Path()).Msg("failed to bind JSON request body")
		return c.JSON(http.StatusBadRequest, UserResponse{
			Success: false,
			Message: "Invalid request body",
		})
	}

	output := h.service.UpdateProfile(c.Request().Context(), &UpdateProfileInput{
		TraceId:  traceID,
		Id:       userID,
		FullName: req.FullName,
	})

	if !output.Success {
		return c.JSON(statusForError(output.ErrorCode), UserResponse{
			Success: false,
			Message: output.Message,
		})
	}

	dto := toUserDTO(output.User)
	return c.JSON(http.StatusOK, UserResponse{
		Success: true,
		Message: output.Message,
		Data:    &dto,
	})
}

// UpdateUsername handles PUT /api/v1/users/profile/username
// @Summary Update username
// @Description Update the authenticated user's username
// @Tags users
// @Accept json
// @Produce json
// @Security BearerAuth
// @Param username body UpdateUsernameRequest true "New username"
// @Success 200 {object} UserResponse
// @Failure 400 {object} UserResponse
// @Failure 401 {object} UserResponse
// @Failure 403 {object} UserResponse
// @Failure 500 {object} UserResponse
// @Router /api/v1/users/profile/username [put]
func (h *Handler) UpdateUsername(c echo.Context) error {
	traceID := xid.New().String()

	userID, err := GetUserIdFromContext(c)
	if err != nil {
		return c.JSON(http.StatusUnauthorized, UserResponse{
			Success: false,
			Message: "User not authenticated",
		})
	}

	var req UpdateUsernameRequest
	if err := bindJSON(c, &req); err != nil {
		log.Err(err).Str("path", c.Path()).Msg("failed to bind JSON request body")
		return c.JSON(http.StatusBadRequest, UserResponse{
			Success: false,
			Message: "Invalid request body",
		})
	}

	output := h.service.UpdateUsername(c.Request().Context(), &UpdateUsernameInput{
		TraceId:     traceID,
		Id:          userID,
		NewUsername: req.NewUsername,
	})

	if !output.Success {
		return c.JSON(statusForError(output.ErrorCode), UserResponse{
			Success: false,
			Message: output.Message,
		})
	}

	dto := toUserDTO(output.User)
	return c.JSON(http.StatusOK, UserResponse{
		Success: true,
		Message: "Username updated successfully",
		Data:    &dto,
	})
}

// UpdatePassword handles PUT /api/v1/users/profile/password
// @Summary Update password
// @Description Update the authenticated user's password
// @Tags users
// @Accept json
// @Produce json
// @Security BearerAuth
// @Param password body UpdatePasswordRequest true "Password update data"
// @Success 200 {object} UserResponse
// @Failure 400 {object} UserResponse
// @Failure 401 {object} UserResponse
// @Failure 403 {object} UserResponse
// @Failure 500 {object} UserResponse
// @Router /api/v1/users/profile/password [put]
func (h *Handler) UpdatePassword(c echo.Context) error {
	traceID := xid.New().String()

	userID, err := GetUserIdFromContext(c)
	if err != nil {
		return c.JSON(http.StatusUnauthorized, UserResponse{
			Success: false,
			Message: "User not authenticated",
		})
	}

	var req UpdatePasswordRequest
	if err := bindJSON(c, &req); err != nil {
		log.Err(err).Str("path", c.Path()).Msg("failed to bind JSON request body")
		return c.JSON(http.StatusBadRequest, UserResponse{
			Success: false,
			Message: "Invalid request body",
		})
	}

	output := h.service.UpdatePassword(c.Request().Context(), &UpdatePasswordInput{
		TraceId:     traceID,
		Id:          userID,
		OldPassword: req.OldPassword,
		NewPassword: req.NewPassword,
	})

	if !output.Success {
		return c.JSON(statusForError(output.ErrorCode), UserResponse{
			Success: false,
			Message: output.Message,
		})
	}

	return c.JSON(http.StatusOK, UserResponse{
		Success: true,
		Message: "Password updated successfully",
	})
}

// AvatarUploadResponse represents the HTTP response for avatar upload.
// The upload runs async in the avatar_upload workflow, so the endpoint
// answers 202 with an acceptance only; the client re-fetches the profile
// to see the new avatar once the worker finishes.
type AvatarUploadResponse struct {
	Success bool   `json:"success"`
	Message string `json:"message"`
}

// UploadAvatar handles PUT /api/v1/users/profile/avatar
// @Summary Upload profile avatar
// @Description Upload a profile photo. Accepts multipart form field "avatar";
// @Description only jpeg/png/webp up to 2MB. The file is staged and uploaded
// @Description asynchronously by the avatar_upload workflow: a 202 means the
// @Description upload was accepted, not stored. Re-fetch the profile to see it.
// @Tags users
// @Accept multipart/form-data
// @Produce json
// @Security BearerAuth
// @Param avatar formData file true "Avatar image file"
// @Success 202 {object} AvatarUploadResponse
// @Failure 400 {object} AvatarUploadResponse
// @Failure 401 {object} AvatarUploadResponse
// @Failure 403 {object} AvatarUploadResponse
// @Failure 500 {object} AvatarUploadResponse
// @Router /api/v1/users/profile/avatar [put]
func (h *Handler) UploadAvatar(c echo.Context) error {
	traceID := xid.New().String()

	userID, err := GetUserIdFromContext(c)
	if err != nil {
		return c.JSON(http.StatusUnauthorized, AvatarUploadResponse{
			Success: false,
			Message: "User not authenticated",
		})
	}

	fh, err := c.FormFile("avatar")
	if err != nil {
		return c.JSON(http.StatusBadRequest, AvatarUploadResponse{
			Success: false,
			Message: "avatar file is required",
		})
	}
	f, err := fh.Open()
	if err != nil {
		log.Err(err).Str("path", c.Path()).Msg("failed to open uploaded avatar file")
		return c.JSON(http.StatusInternalServerError, AvatarUploadResponse{
			Success: false,
			Message: "cannot open file",
		})
	}
	defer f.Close()

	output := h.service.UploadAvatar(c.Request().Context(), &UploadAvatarInput{
		TraceId:  traceID,
		Id:       userID,
		Reader:   f,
		Filename: fh.Filename,
		SizeHint: fh.Size,
	})

	if !output.Success {
		return c.JSON(statusForError(output.ErrorCode), AvatarUploadResponse{
			Success: false,
			Message: output.Message,
		})
	}

	return c.JSON(http.StatusAccepted, AvatarUploadResponse{
		Success: true,
		Message: output.Message,
	})
}

// GetAvatar handles GET /api/v1/users/profile/avatar
// @Summary Get profile avatar
// @Description Fetch the authenticated user's profile photo. Serves the local
// @Description file directly when local storage is configured, or redirects to
// @Description a short-lived presigned URL when S3/R2 storage is configured.
// @Tags users
// @Produce octet-stream
// @Security BearerAuth
// @Success 200 {file} file
// @Success 307 {string} string "Temporary redirect to presigned avatar URL"
// @Failure 400 {object} AvatarUploadResponse
// @Failure 401 {object} AvatarUploadResponse
// @Failure 404 {object} AvatarUploadResponse
// @Failure 500 {object} AvatarUploadResponse
// @Router /api/v1/users/profile/avatar [get]
func (h *Handler) GetAvatar(c echo.Context) error {
	traceID := xid.New().String()

	userID, err := GetUserIdFromContext(c)
	if err != nil {
		return c.JSON(http.StatusUnauthorized, AvatarUploadResponse{
			Success: false,
			Message: "User not authenticated",
		})
	}

	output := h.service.GetAvatar(c.Request().Context(), &GetAvatarInput{
		TraceId: traceID,
		Id:      userID,
	})

	if !output.Success {
		return c.JSON(statusForError(output.ErrorCode), AvatarUploadResponse{
			Success: false,
			Message: output.Message,
		})
	}

	if output.URL != "" {
		return c.Redirect(http.StatusTemporaryRedirect, output.URL)
	}
	if output.LocalPath != "" {
		return c.File(output.LocalPath)
	}

	return c.JSON(http.StatusInternalServerError, AvatarUploadResponse{
		Success: false,
		Message: "Avatar storage is not configured",
	})
}

// ManageRoleRequest represents the HTTP request body for assigning/unassigning a role
type ManageRoleRequest struct {
	TargetUserId int    `json:"user_id" validate:"required"`
	RoleName     string `json:"role" validate:"required"`
}

// ManageRoleResponse represents the HTTP response for assigning/unassigning a role
type ManageRoleResponse struct {
	Success bool   `json:"success"`
	Message string `json:"message"`
}

// AssignRole handles POST /api/v1/users/roles/assign
// @Summary Assign role
// @Description Assign a role to a target user. Only super user may do this.
// @Description Bootstrap-only roles (super_user) are refused.
// @Tags users
// @Accept json
// @Produce json
// @Security BearerAuth
// @Param role body ManageRoleRequest true "Role assignment data"
// @Success 200 {object} ManageRoleResponse
// @Failure 400 {object} ManageRoleResponse
// @Failure 401 {object} ManageRoleResponse
// @Failure 403 {object} ManageRoleResponse
// @Failure 500 {object} ManageRoleResponse
// @Router /api/v1/users/roles/assign [post]
func (h *Handler) AssignRole(c echo.Context) error {
	traceID := xid.New().String()

	actorID, err := GetUserIdFromContext(c)
	if err != nil {
		return c.JSON(http.StatusUnauthorized, ManageRoleResponse{
			Success: false,
			Message: "User not authenticated",
		})
	}

	var req ManageRoleRequest
	if err := bindJSON(c, &req); err != nil {
		log.Err(err).Str("path", c.Path()).Msg("failed to bind JSON request body")
		return c.JSON(http.StatusBadRequest, ManageRoleResponse{
			Success: false,
			Message: "Invalid request body",
		})
	}

	output := h.service.AssignRole(c.Request().Context(), &AssignRoleInput{
		TraceId:      traceID,
		ActorId:      actorID,
		TargetUserId: req.TargetUserId,
		RoleName:     req.RoleName,
	})

	if !output.Success {
		return c.JSON(statusForError(output.ErrorCode), ManageRoleResponse{
			Success: false,
			Message: output.Message,
		})
	}

	return c.JSON(http.StatusOK, ManageRoleResponse{
		Success: true,
		Message: output.Message,
	})
}

// UnassignRole handles POST /api/v1/users/roles/unassign
// @Summary Unassign role
// @Description Remove a role from a target user. Only super user may do this.
// @Tags users
// @Accept json
// @Produce json
// @Security BearerAuth
// @Param role body ManageRoleRequest true "Role removal data"
// @Success 200 {object} ManageRoleResponse
// @Failure 400 {object} ManageRoleResponse
// @Failure 401 {object} ManageRoleResponse
// @Failure 403 {object} ManageRoleResponse
// @Failure 500 {object} ManageRoleResponse
// @Router /api/v1/users/roles/unassign [post]
func (h *Handler) UnassignRole(c echo.Context) error {
	traceID := xid.New().String()

	actorID, err := GetUserIdFromContext(c)
	if err != nil {
		return c.JSON(http.StatusUnauthorized, ManageRoleResponse{
			Success: false,
			Message: "User not authenticated",
		})
	}

	var req ManageRoleRequest
	if err := bindJSON(c, &req); err != nil {
		log.Err(err).Str("path", c.Path()).Msg("failed to bind JSON request body")
		return c.JSON(http.StatusBadRequest, ManageRoleResponse{
			Success: false,
			Message: "Invalid request body",
		})
	}

	output := h.service.UnassignRole(c.Request().Context(), &UnassignRoleInput{
		TraceId:      traceID,
		ActorId:      actorID,
		TargetUserId: req.TargetUserId,
		RoleName:     req.RoleName,
	})

	if !output.Success {
		return c.JSON(statusForError(output.ErrorCode), ManageRoleResponse{
			Success: false,
			Message: output.Message,
		})
	}

	return c.JSON(http.StatusOK, ManageRoleResponse{
		Success: true,
		Message: output.Message,
	})
}

// ManageRolePermissionRequest represents the HTTP request body for
// granting/revoking a permission on a role.
type ManageRolePermissionRequest struct {
	RoleName   string `json:"role" validate:"required"`
	Permission string `json:"permission" validate:"required"`
}

// AssignPermissionToRole handles POST /api/v1/users/roles/permissions/grant
// @Summary Grant a permission to a role
// @Description Add a catalog-registered permission to a role. Only super user
// @Description may do this; the super_user role cannot be modified.
// @Tags users
// @Accept json
// @Produce json
// @Security BearerAuth
// @Param body body ManageRolePermissionRequest true "Role permission grant data"
// @Success 200 {object} ManageRoleResponse
// @Failure 400 {object} ManageRoleResponse
// @Failure 401 {object} ManageRoleResponse
// @Failure 403 {object} ManageRoleResponse
// @Failure 500 {object} ManageRoleResponse
// @Router /api/v1/users/roles/permissions/grant [post]
func (h *Handler) AssignPermissionToRole(c echo.Context) error {
	traceID := xid.New().String()

	actorID, err := GetUserIdFromContext(c)
	if err != nil {
		return c.JSON(http.StatusUnauthorized, ManageRoleResponse{
			Success: false,
			Message: "User not authenticated",
		})
	}

	var req ManageRolePermissionRequest
	if err := bindJSON(c, &req); err != nil {
		log.Err(err).Str("path", c.Path()).Msg("failed to bind JSON request body")
		return c.JSON(http.StatusBadRequest, ManageRoleResponse{
			Success: false,
			Message: "Invalid request body",
		})
	}

	output := h.service.AssignPermissionToRole(c.Request().Context(), &AssignPermissionToRoleInput{
		TraceId:    traceID,
		ActorId:    actorID,
		RoleName:   req.RoleName,
		Permission: req.Permission,
	})

	if !output.Success {
		return c.JSON(statusForError(output.ErrorCode), ManageRoleResponse{
			Success: false,
			Message: output.Message,
		})
	}

	return c.JSON(http.StatusOK, ManageRoleResponse{
		Success: true,
		Message: output.Message,
	})
}

// RemovePermissionFromRole handles POST /api/v1/users/roles/permissions/revoke
// @Summary Revoke a permission from a role
// @Description Remove a permission from a role. Only super user may do this;
// @Description the super_user role cannot be modified.
// @Tags users
// @Accept json
// @Produce json
// @Security BearerAuth
// @Param body body ManageRolePermissionRequest true "Role permission revoke data"
// @Success 200 {object} ManageRoleResponse
// @Failure 400 {object} ManageRoleResponse
// @Failure 401 {object} ManageRoleResponse
// @Failure 403 {object} ManageRoleResponse
// @Failure 500 {object} ManageRoleResponse
// @Router /api/v1/users/roles/permissions/revoke [post]
func (h *Handler) RemovePermissionFromRole(c echo.Context) error {
	traceID := xid.New().String()

	actorID, err := GetUserIdFromContext(c)
	if err != nil {
		return c.JSON(http.StatusUnauthorized, ManageRoleResponse{
			Success: false,
			Message: "User not authenticated",
		})
	}

	var req ManageRolePermissionRequest
	if err := bindJSON(c, &req); err != nil {
		log.Err(err).Str("path", c.Path()).Msg("failed to bind JSON request body")
		return c.JSON(http.StatusBadRequest, ManageRoleResponse{
			Success: false,
			Message: "Invalid request body",
		})
	}

	output := h.service.RemovePermissionFromRole(c.Request().Context(), &RemovePermissionFromRoleInput{
		TraceId:    traceID,
		ActorId:    actorID,
		RoleName:   req.RoleName,
		Permission: req.Permission,
	})

	if !output.Success {
		return c.JSON(statusForError(output.ErrorCode), ManageRoleResponse{
			Success: false,
			Message: output.Message,
		})
	}

	return c.JSON(http.StatusOK, ManageRoleResponse{
		Success: true,
		Message: output.Message,
	})
}

// UserListResponse is the HTTP response for listing users.
type UserListResponse struct {
	Success    bool               `json:"success"`
	Message    string             `json:"message"`
	Data       []UserDTO          `json:"data,omitempty"`
	Pagination PaginationResponse `json:"pagination,omitempty"`
}

// UpdateUserStatus handles PUT /api/v1/users/:id/status
// @Summary Update a user's status
// @Description Set a user's status to active, disabled, or suspended. Requires
// @Description the super_user permission. Disabling or suspending also bumps
// @Description token_version and revokes all active refresh tokens so existing
// @Description sessions die immediately.
// @Tags users
// @Accept json
// @Produce json
// @Security BearerAuth
// @Param id path int true "User ID"
// @Param body body UpdateUserStatusRequest true "New status"
// @Success 200 {object} UserResponse
// @Failure 400 {object} UserResponse
// @Failure 401 {object} UserResponse
// @Failure 403 {object} UserResponse
// @Failure 404 {object} UserResponse
// @Failure 500 {object} UserResponse
// @Router /api/v1/users/{id}/status [put]
func (h *Handler) UpdateUserStatus(c echo.Context) error {
	traceID := xid.New().String()

	actorID, err := GetUserIdFromContext(c)
	if err != nil {
		return c.JSON(http.StatusUnauthorized, UserResponse{
			Success: false,
			Message: "User not authenticated",
		})
	}

	id, err := strconv.Atoi(c.Param("id"))
	if err != nil {
		return c.JSON(http.StatusBadRequest, UserResponse{
			Success: false,
			Message: "Invalid user id",
		})
	}

	req := new(UpdateUserStatusRequest)
	if err := bindJSON(c, req); err != nil {
		log.Err(err).Str("path", c.Path()).Msg("failed to bind JSON request body")
		return c.JSON(http.StatusBadRequest, UserResponse{
			Success: false,
			Message: "Invalid request body",
		})
	}
	if req.Status == "" {
		return c.JSON(http.StatusBadRequest, UserResponse{
			Success: false,
			Message: "Status is mandatory",
		})
	}

	output := h.service.UpdateUserStatus(c.Request().Context(), &UpdateUserStatusInput{
		TraceId:      traceID,
		ActorId:      actorID,
		TargetUserId: id,
		Status:       UserStatus(req.Status),
	})

	if !output.Success {
		return c.JSON(statusForError(output.ErrorCode), UserResponse{
			Success: false,
			Message: output.Message,
		})
	}

	return c.JSON(http.StatusOK, UserResponse{
		Success: true,
		Message: output.Message,
	})
}

// ListUsers handles GET /api/v1/users
// @Summary List users
// @Description List users with pagination and optional username/email filter
// @Description and account-status filter. Requires the super_user permission.
// @Tags users
// @Accept json
// @Produce json
// @Security BearerAuth
// @Param page query int false "Page (1-based, default 1)"
// @Param size query int false "Page size (default 10)"
// @Param q query string false "Filter by username or email substring"
// @Param status query string false "Filter by status: active, disabled, suspended"
// @Success 200 {object} UserListResponse
// @Failure 401 {object} UserListResponse
// @Failure 403 {object} UserListResponse
// @Failure 500 {object} UserListResponse
// @Router /api/v1/users [get]
func (h *Handler) ListUsers(c echo.Context) error {
	traceID := xid.New().String()

	actorID, err := GetUserIdFromContext(c)
	if err != nil {
		return c.JSON(http.StatusUnauthorized, UserListResponse{
			Success: false,
			Message: "User not authenticated",
		})
	}

	page, _ := strconv.Atoi(c.QueryParam("page"))
	size, _ := strconv.Atoi(c.QueryParam("size"))
	filter := c.QueryParam("q")
	status := c.QueryParam("status")

	output := h.service.ListUsers(c.Request().Context(), &ListUsersInput{
		TraceId: traceID,
		ActorId: actorID,
		Page:    page,
		Size:    size,
		Filter:  filter,
		Status:  UserStatus(status),
	})

	if !output.Success {
		return c.JSON(statusForError(output.ErrorCode), UserListResponse{
			Success: false,
			Message: output.Message,
		})
	}

	users := make([]UserDTO, 0, len(output.Users))
	for _, u := range output.Users {
		users = append(users, toUserDTO(u))
	}

	totalPages := 0
	if output.Size > 0 && output.Total > 0 {
		totalPages = (output.Total + output.Size - 1) / output.Size
	}

	return c.JSON(http.StatusOK, UserListResponse{
		Success:    true,
		Message:    output.Message,
		Data:       users,
		Pagination: PaginationResponse{Page: output.Page, PageSize: output.Size, Total: output.Total, TotalPages: totalPages},
	})
}

// GetUser handles GET /api/v1/users/:id
// @Summary Get a user by id
// @Description Fetch any user by id. Requires the super_user permission.
// @Tags users
// @Accept json
// @Produce json
// @Security BearerAuth
// @Param id path int true "User ID"
// @Success 200 {object} UserResponse
// @Failure 400 {object} UserResponse
// @Failure 401 {object} UserResponse
// @Failure 403 {object} UserResponse
// @Failure 404 {object} UserResponse
// @Failure 500 {object} UserResponse
// @Router /api/v1/users/{id} [get]
func (h *Handler) GetUser(c echo.Context) error {
	traceID := xid.New().String()

	actorID, err := GetUserIdFromContext(c)
	if err != nil {
		return c.JSON(http.StatusUnauthorized, UserResponse{
			Success: false,
			Message: "User not authenticated",
		})
	}

	id, err := strconv.Atoi(c.Param("id"))
	if err != nil {
		return c.JSON(http.StatusBadRequest, UserResponse{
			Success: false,
			Message: "Invalid user id",
		})
	}

	output := h.service.GetUser(c.Request().Context(), &GetUserInput{
		TraceId: traceID,
		ActorId: actorID,
		Id:      id,
	})

	if !output.Success {
		return c.JSON(statusForError(output.ErrorCode), UserResponse{
			Success: false,
			Message: output.Message,
		})
	}

	dto := toUserDTO(output.User)
	return c.JSON(http.StatusOK, UserResponse{
		Success: true,
		Message: output.Message,
		Data:    &dto,
	})
}

// DeleteUser handles DELETE /api/v1/users/:id
// @Summary Delete a user
// @Description Hard-delete a user (GDPR erasure). Requires the super_user
// @Description permission.
// @Tags users
// @Accept json
// @Produce json
// @Security BearerAuth
// @Param id path int true "User ID"
// @Success 200 {object} UserResponse
// @Failure 400 {object} UserResponse
// @Failure 401 {object} UserResponse
// @Failure 403 {object} UserResponse
// @Failure 500 {object} UserResponse
// @Router /api/v1/users/{id} [delete]
func (h *Handler) DeleteUser(c echo.Context) error {
	traceID := xid.New().String()

	actorID, err := GetUserIdFromContext(c)
	if err != nil {
		return c.JSON(http.StatusUnauthorized, UserResponse{
			Success: false,
			Message: "User not authenticated",
		})
	}

	id, err := strconv.Atoi(c.Param("id"))
	if err != nil {
		return c.JSON(http.StatusBadRequest, UserResponse{
			Success: false,
			Message: "Invalid user id",
		})
	}

	output := h.service.DeleteUser(c.Request().Context(), &DeleteUserInput{
		TraceId: traceID,
		ActorId: actorID,
		Id:      id,
	})

	if !output.Success {
		return c.JSON(statusForError(output.ErrorCode), UserResponse{
			Success: false,
			Message: output.Message,
		})
	}

	return c.JSON(http.StatusOK, UserResponse{
		Success: true,
		Message: output.Message,
	})
}

// RoleDTO represents one RBAC role and its assigned permissions.
type RoleDTO struct {
	Id          int       `json:"id"`
	Name        string    `json:"name"`
	Permissions []string  `json:"permissions"`
	CreatedAt   time.Time `json:"created_at"`
}

// RoleListResponse is the HTTP response for listing RBAC roles.
type RoleListResponse struct {
	Success bool      `json:"success"`
	Message string    `json:"message"`
	Data    []RoleDTO `json:"data,omitempty"`
}

// PermissionListResponse is the HTTP response for listing catalog permissions.
type PermissionListResponse struct {
	Success bool     `json:"success"`
	Message string   `json:"message"`
	Data    []string `json:"data,omitempty"`
}

// UserRolesResponse is the HTTP response for fetching roles assigned to a user.
type UserRolesResponse struct {
	Success bool     `json:"success"`
	Message string   `json:"message"`
	Data    []string `json:"data,omitempty"`
}

// PermissionAuditDTO represents one permission audit log entry.
type PermissionAuditDTO struct {
	Id         int       `json:"id"`
	ActorId    *int      `json:"actor_id,omitempty"`
	TargetId   int       `json:"target_id"`
	Permission string    `json:"permission"`
	Action     string    `json:"action"`
	CreatedAt  time.Time `json:"created_at"`
}

// PermissionAuditListResponse is the HTTP response for listing permission audit rows.
type PermissionAuditListResponse struct {
	Success    bool                 `json:"success"`
	Message    string               `json:"message"`
	Data       []PermissionAuditDTO `json:"data,omitempty"`
	Pagination PaginationResponse   `json:"pagination,omitempty"`
}

// ListRoles handles GET /api/v1/users/roles
// @Summary List RBAC roles
// @Description List all roles along with their assigned permissions. Requires the super_user permission.
// @Tags users
// @Produce json
// @Security BearerAuth
// @Success 200 {object} RoleListResponse
// @Failure 401 {object} RoleListResponse
// @Failure 403 {object} RoleListResponse
// @Failure 500 {object} RoleListResponse
// @Router /api/v1/users/roles [get]
func (h *Handler) ListRoles(c echo.Context) error {
	traceID := xid.New().String()

	actorID, err := GetUserIdFromContext(c)
	if err != nil {
		return c.JSON(http.StatusUnauthorized, RoleListResponse{
			Success: false,
			Message: "User not authenticated",
		})
	}

	output := h.service.ListRoles(c.Request().Context(), &ListRolesInput{
		TraceId: traceID,
		ActorId: actorID,
	})
	if !output.Success {
		return c.JSON(statusForError(output.ErrorCode), RoleListResponse{
			Success: false,
			Message: output.Message,
		})
	}

	roles := make([]RoleDTO, 0, len(output.Roles))
	for _, r := range output.Roles {
		roles = append(roles, RoleDTO{
			Id:          r.Id,
			Name:        r.Name,
			Permissions: r.Permissions,
			CreatedAt:   r.CreatedAt,
		})
	}

	return c.JSON(http.StatusOK, RoleListResponse{
		Success: true,
		Message: output.Message,
		Data:    roles,
	})
}

// ListPermissions handles GET /api/v1/users/permissions
// @Summary List catalog permissions
// @Description List all catalog-registered permissions. Requires the super_user permission.
// @Tags users
// @Produce json
// @Security BearerAuth
// @Success 200 {object} PermissionListResponse
// @Failure 401 {object} PermissionListResponse
// @Failure 403 {object} PermissionListResponse
// @Failure 500 {object} PermissionListResponse
// @Router /api/v1/users/permissions [get]
func (h *Handler) ListPermissions(c echo.Context) error {
	traceID := xid.New().String()

	actorID, err := GetUserIdFromContext(c)
	if err != nil {
		return c.JSON(http.StatusUnauthorized, PermissionListResponse{
			Success: false,
			Message: "User not authenticated",
		})
	}

	output := h.service.ListPermissions(c.Request().Context(), &ListPermissionsInput{
		TraceId: traceID,
		ActorId: actorID,
	})
	if !output.Success {
		return c.JSON(statusForError(output.ErrorCode), PermissionListResponse{
			Success: false,
			Message: output.Message,
		})
	}

	return c.JSON(http.StatusOK, PermissionListResponse{
		Success: true,
		Message: output.Message,
		Data:    output.Permissions,
	})
}

// GetUserRoles handles GET /api/v1/users/:id/roles
// @Summary Get user roles
// @Description List the role names assigned to a user. Requires the super_user permission.
// @Tags users
// @Produce json
// @Security BearerAuth
// @Param id path int true "User ID"
// @Success 200 {object} UserRolesResponse
// @Failure 400 {object} UserRolesResponse
// @Failure 401 {object} UserRolesResponse
// @Failure 403 {object} UserRolesResponse
// @Failure 404 {object} UserRolesResponse
// @Failure 500 {object} UserRolesResponse
// @Router /api/v1/users/{id}/roles [get]
func (h *Handler) GetUserRoles(c echo.Context) error {
	traceID := xid.New().String()

	actorID, err := GetUserIdFromContext(c)
	if err != nil {
		return c.JSON(http.StatusUnauthorized, UserRolesResponse{
			Success: false,
			Message: "User not authenticated",
		})
	}

	id, err := strconv.Atoi(c.Param("id"))
	if err != nil {
		return c.JSON(http.StatusBadRequest, UserRolesResponse{
			Success: false,
			Message: "Invalid user id",
		})
	}

	output := h.service.GetUserRoles(c.Request().Context(), &GetUserRolesInput{
		TraceId:      traceID,
		ActorId:      actorID,
		TargetUserId: id,
	})
	if !output.Success {
		return c.JSON(statusForError(output.ErrorCode), UserRolesResponse{
			Success: false,
			Message: output.Message,
		})
	}

	return c.JSON(http.StatusOK, UserRolesResponse{
		Success: true,
		Message: output.Message,
		Data:    output.Roles,
	})
}

// ListPermissionAudit handles GET /api/v1/users/audit/permissions
// @Summary List permission audit log
// @Description List paginated permission grant/revoke audit entries with optional target_id and actor_id filters. Requires the super_user permission.
// @Tags users
// @Produce json
// @Security BearerAuth
// @Param page query int false "Page (1-based, default 1)"
// @Param size query int false "Page size (default 20, max 100)"
// @Param target_id query int false "Filter by target user ID"
// @Param actor_id query int false "Filter by actor user ID"
// @Success 200 {object} PermissionAuditListResponse
// @Failure 400 {object} PermissionAuditListResponse
// @Failure 401 {object} PermissionAuditListResponse
// @Failure 403 {object} PermissionAuditListResponse
// @Failure 500 {object} PermissionAuditListResponse
// @Router /api/v1/users/audit/permissions [get]
func (h *Handler) ListPermissionAudit(c echo.Context) error {
	traceID := xid.New().String()

	actorID, err := GetUserIdFromContext(c)
	if err != nil {
		return c.JSON(http.StatusUnauthorized, PermissionAuditListResponse{
			Success: false,
			Message: "User not authenticated",
		})
	}

	page, _ := strconv.Atoi(c.QueryParam("page"))
	size, _ := strconv.Atoi(c.QueryParam("size"))

	var targetFilter *int
	if raw := strings.TrimSpace(c.QueryParam("target_id")); raw != "" {
		v, err := strconv.Atoi(raw)
		if err != nil {
			return c.JSON(http.StatusBadRequest, PermissionAuditListResponse{
				Success: false,
				Message: "Invalid target_id",
			})
		}
		targetFilter = &v
	}

	var actorFilter *int
	if raw := strings.TrimSpace(c.QueryParam("actor_id")); raw != "" {
		v, err := strconv.Atoi(raw)
		if err != nil {
			return c.JSON(http.StatusBadRequest, PermissionAuditListResponse{
				Success: false,
				Message: "Invalid actor_id",
			})
		}
		actorFilter = &v
	}

	output := h.service.ListPermissionAudit(c.Request().Context(), &ListPermissionAuditInput{
		TraceId:  traceID,
		ActorId:  actorID,
		Page:     page,
		Size:     size,
		TargetId: targetFilter,
		ActorRef: actorFilter,
	})
	if !output.Success {
		return c.JSON(statusForError(output.ErrorCode), PermissionAuditListResponse{
			Success: false,
			Message: output.Message,
		})
	}

	entries := make([]PermissionAuditDTO, 0, len(output.Entries))
	for _, entry := range output.Entries {
		entries = append(entries, PermissionAuditDTO{
			Id:         entry.Id,
			ActorId:    entry.ActorId,
			TargetId:   entry.TargetId,
			Permission: entry.Permission,
			Action:     entry.Action,
			CreatedAt:  entry.CreatedAt,
		})
	}

	totalPages := 0
	if output.Size > 0 && output.Total > 0 {
		totalPages = (output.Total + output.Size - 1) / output.Size
	}

	return c.JSON(http.StatusOK, PermissionAuditListResponse{
		Success:    true,
		Message:    output.Message,
		Data:       entries,
		Pagination: PaginationResponse{Page: output.Page, PageSize: output.Size, Total: output.Total, TotalPages: totalPages},
	})
}
