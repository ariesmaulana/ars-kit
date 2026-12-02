package user

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/rs/xid"
	"github.com/rs/zerolog/log"
	"golang.org/x/crypto/bcrypt"

	"github.com/ariesmaulana/ars-kit/src/app/notification/email"
	"github.com/ariesmaulana/ars-kit/src/app/permission"
	"github.com/ariesmaulana/ars-kit/src/app/workflow"
	"github.com/ariesmaulana/ars-kit/src/clock"
)

// Compile-time check to ensure service implements Service interface
var _ Service = (*service)(nil)

// LoginThrottleConfig configures the per-account login throttle and lockout.
// Zero values are invalid; use DefaultLoginThrottleConfig for sensible
// defaults.
type LoginThrottleConfig struct {
	// MaxFailedAttempts is the number of consecutive failed logins inside
	// FailedWindow that locks the account.
	MaxFailedAttempts int
	// FailedWindow is the counting window: failures older than this reset the
	// counter.
	FailedWindow time.Duration
	// LockoutDuration is how long the account stays locked once the threshold
	// is reached.
	LockoutDuration time.Duration
}

// DefaultLoginThrottleConfig returns the default policy: 5 failed attempts
// within 15 minutes lock the account for 15 minutes.
func DefaultLoginThrottleConfig() LoginThrottleConfig {
	return LoginThrottleConfig{
		MaxFailedAttempts: 5,
		FailedWindow:      15 * time.Minute,
		LockoutDuration:   15 * time.Minute,
	}
}

// service implements the Service interface
type service struct {
	storage           Storage
	permissionService permission.Service
	throttle          LoginThrottleConfig
	jwtService        *JWTService
	clockSource       clock.Source
	emailCfg          EmailConfig
	// avatarCfg holds staging dir, uploader, and local base dir for async
	// avatar upload, serving, and GDPR cleanup.
	avatarCfg AvatarConfig
}

// maxAvatarStagingBytes caps the bytes spooled to the staging dir per
// request. It must stay in sync with the avatar uploader's MaxSizeBytes
// (wired in main); the worker's uploader re-enforces the same limit.
const maxAvatarStagingBytes = 2 * 1024 * 1024

// defaultEmailTokenExpiry is used when EmailConfig.TokenExpiry is zero.
const defaultEmailTokenExpiry = 24 * time.Hour

const (
	minPasswordLength          = 12
	maxPasswordBytes           = 72
	maxUsernameLength          = 50
	maxFullNameLength          = 100
	passwordHistoryDepth       = 5
	maxListPageSize            = 100
	defaultAvatarPresignExpiry = 15 * time.Minute
	passwordPolicyErrorMsg     = "Password must be at least 12 characters long"
	passwordTooLongErrorMsg    = "Password must be at most 72 bytes long"
)

// dummyBcryptHash matches bcrypt.DefaultCost so unknown-username Login checks
// spend comparable hashing time and mitigate timing-based enumeration.
var dummyBcryptHash = []byte("$2a$10$N9qo8uLOickgx2ZMRZoMyeIjZAgcfl7p92ldGxad68LJZdL17lhWy")

// NewService creates a new user service instance. A zero LoginThrottleConfig
// falls back to DefaultLoginThrottleConfig so callers that omit the policy
// still get a sane lockout instead of locking every account after one failure.
// jwtService issues access and refresh tokens; the service persists every
// refresh token hash it hands out so rotation and revocation are enforced
// server-side. emailCfg wires the email flows (forgot-password, verification).
func NewService(storage Storage, permissionService permission.Service, throttle LoginThrottleConfig, jwtService *JWTService, emailCfg EmailConfig, avatarCfg AvatarConfig, clockSource ...clock.Source) Service {
	if throttle.MaxFailedAttempts <= 0 || throttle.FailedWindow <= 0 || throttle.LockoutDuration <= 0 {
		throttle = DefaultLoginThrottleConfig()
	}
	var cs clock.Source = clock.Real()
	if len(clockSource) > 0 && clockSource[0] != nil {
		cs = clockSource[0]
	}
	// Keep JWT timestamps consistent with the service clock so mocked sources
	// produce tokens that align with the rest of the flow.
	if jwtService != nil {
		jwtService.SetClockSource(cs)
	}
	return &service{
		storage:           storage,
		permissionService: permissionService,
		throttle:          throttle,
		jwtService:        jwtService,
		clockSource:       cs,
		emailCfg:          emailCfg,
		avatarCfg:         avatarCfg,
	}
}

// issueTokenPair mints a fresh access + refresh token pair, persists the
// refresh token hash at the given token_version, and returns both tokens. It
// must be called inside a transaction the caller commits; on error the caller
// rolls back.
func (s *service) issueTokenPair(ctx context.Context, db StorageTx, tokenVersion int, user User) (string, string, error) {
	accessToken, err := s.jwtService.GenerateToken(user.Id, user.Username, tokenVersion)
	if err != nil {
		return "", "", fmt.Errorf("generate access token: %w", err)
	}

	refreshToken, err := s.jwtService.GenerateRefreshToken()
	if err != nil {
		return "", "", fmt.Errorf("generate refresh token: %w", err)
	}

	expiresAt := s.clockSource.Now().Add(s.jwtService.RefreshExpiration())
	if err := db.InsertRefreshToken(ctx, user.Id, s.jwtService.HashRefreshToken(refreshToken), tokenVersion, expiresAt); err != nil {
		return "", "", fmt.Errorf("persist refresh token: %w", err)
	}

	return accessToken, refreshToken, nil
}

// Register creates a new user account
func (s *service) Register(ctx context.Context, input *RegisterInput) *RegisterOutput {
	resp := &RegisterOutput{TraceId: input.TraceId}

	// Normalize before validation and storage.
	input.Email = strings.ToLower(strings.TrimSpace(input.Email))
	input.Username = strings.TrimSpace(input.Username)
	input.FullName = strings.TrimSpace(input.FullName)

	if msg := validateRegisterInput(input); msg != "" {
		resp.Message = msg
		resp.ErrorCode = ErrorCodeValidation
		return resp
	}

	db, err := s.storage.BeginTx(ctx)
	if err != nil {
		log.Err(err).Str("traceId", input.TraceId).Msg("Failed to begin transaction")
		resp.Message = "Failed to register user"
		resp.ErrorCode = ErrorCodeInternal
		return resp
	}
	defer db.Rollback()

	hashedPassword, err := bcrypt.GenerateFromPassword([]byte(input.Password), bcrypt.DefaultCost)
	if err != nil {
		log.Err(err).Str("traceId", input.TraceId).Msg("failed to hash password")
		resp.Message = "Failed to register user"
		resp.ErrorCode = ErrorCodeInternal
		return resp
	}

	insertedId, errType, err := db.InsertUser(ctx, input.Username, input.Email, input.FullName, string(hashedPassword))
	if err != nil {
		if errType == ErrTypeUniqueConstraint {
			log.Err(err).Str("traceId", input.TraceId).Msg("failed to insert user")
			resp.Message = "Username or email already exists"
			resp.ErrorCode = ErrorCodeValidation
			return resp
		}
		log.Err(err).Str("traceId", input.TraceId).Msg("failed to insert user")
		resp.Message = "Failed to register user"
		resp.ErrorCode = ErrorCodeInternal
		return resp
	}

	if insertedId <= 0 {
		log.Error().Str("traceId", input.TraceId).Int("insertedId", insertedId).Msg("user insert reported success without a valid id")
		resp.Message = "Failed to register user"
		resp.ErrorCode = ErrorCodeInternal
		return resp
	}

	// Record the initial password hash so future change-password reuse checks
	// cover it. Failure is fatal: the insert is still inside the transaction,
	// so a return rolls back the user row and keeps registration atomic.
	if err := db.InsertPasswordHistory(ctx, insertedId, string(hashedPassword)); err != nil {
		log.Err(err).Str("traceId", input.TraceId).Msg("failed to record password history")
		resp.Message = "Failed to register user"
		resp.ErrorCode = ErrorCodeInternal
		return resp
	}

	data, err := db.GetUserById(ctx, insertedId)
	if err != nil {
		log.Err(err).Str("traceId", input.TraceId).Msg("failed to get user")
		resp.Message = "Failed to register user"
		resp.ErrorCode = ErrorCodeInternal
		return resp
	}

	// Create the email-verification token in the same transaction so the
	// account and its verification token commit atomically. Without this,
	// Register creates an account that can never receive its verification
	// email (login is blocked until email_verified_at is set). Tokens are NOT
	// issued here: the user must verify their email and log in first.
	verifyToken, err := s.generateAndStoreToken(ctx, db, insertedId, EmailTokenPurposeEmailVerification)
	if err != nil {
		log.Err(err).Str("traceId", input.TraceId).Msg("failed to create verification token")
		resp.Message = "Failed to register user"
		resp.ErrorCode = ErrorCodeInternal
		return resp
	}

	err = db.Commit()
	if err != nil {
		log.Err(err).Str("traceId", input.TraceId).Msg("failed to commit")
		resp.Message = "Failed to register user"
		resp.ErrorCode = ErrorCodeInternal
		return resp
	}

	// Assign the default 'member' role so self-registered users have their
	// baseline self-service permissions out of the box. Best-effort: the user
	// row is already committed so an error here is logged without failing the
	// registration.
	if s.permissionService != nil {
		roleOut := s.permissionService.AssignRole(context.WithoutCancel(ctx), &permission.AssignRoleInput{
			TraceId:  input.TraceId,
			UserID:   insertedId,
			RoleName: permission.RoleMember,
			ActorId:  0,
		})
		if roleOut == nil || !roleOut.Success {
			log.Warn().
				Str("traceId", input.TraceId).
				Int("userId", insertedId).
				Msg("failed to assign default member role on registration")
		}
	}

	// Queue the verification email for delivery by the send_email workflow
	// worker. Fire-and-forget: the account and token are already committed,
	// so a queue failure must not fail the registration (a retry would hit
	// "already exists"). The client can re-request via /send-verification.
	// Detach from the request context: the account and token are already
	// committed, so a cancelled request must not drop the verification email.
	// WithoutCancel keeps trace/values but ignores the parent's cancellation.
	if err := s.queueEmail(context.WithoutCancel(ctx), input.TraceId, email.EmailMessage{
		To:      []string{data.Email},
		Subject: "Verify your email address",
		Text: "Hi " + data.FullName + ",\n\n" +
			"Thanks for signing up. Please verify your email address by opening the link below.\n" +
			"It expires in " + fmtDuration(s.tokenExpiry()) + ":\n\n" +
			s.buildVerifyLink(verifyToken) + "\n\n" +
			"If you didn't create this account, ignore this email.\n",
	}); err != nil {
		log.Err(err).Str("traceId", input.TraceId).Int("userId", insertedId).Msg("verification email not queued; re-request via send-verification")
	}

	log.Info().
		Str("traceId", input.TraceId).
		Str("username", input.Username).
		Str("email", input.Email).
		Msg("User registered successfully")

	resp.Success = true
	resp.Message = "User registered successfully"
	resp.User = data
	return resp
}

// validateRegisterInput returns "" when the input is valid, otherwise the
// user-facing validation message. Shared by the synchronous Register and the
// async RegisterAsync so both flows enforce the same rules.
func validateRegisterInput(input *RegisterInput) string {
	if input.Username == "" {
		log.Warn().Msg("Username empty")
		return "Username is mandatory"
	}
	if len(input.Username) < 5 {
		log.Warn().Msg("Username too short")
		return "Username must be at least 5 characters long"
	}
	if len(input.Username) > maxUsernameLength {
		log.Warn().Msg("Username too long")
		return "Username must be at most 50 characters long"
	}
	if input.Email == "" {
		log.Warn().Msg("Email empty")
		return "Email is mandatory"
	}
	if err := validateEmail(input.Email); err != nil {
		log.Warn().Msg("Invalid email")
		return "Invalid email"
	}
	if input.Password == "" {
		log.Warn().Msg("Password empty")
		return "Password is mandatory"
	}
	if len(input.Password) < minPasswordLength {
		log.Warn().Msg("Password too short")
		return passwordPolicyErrorMsg
	}
	if len(input.Password) > maxPasswordBytes {
		log.Warn().Msg("Password too long")
		return passwordTooLongErrorMsg
	}
	if input.FullName == "" {
		log.Warn().Msg("FullName empty")
		return "FullName is mandatory"
	}
	if len(input.FullName) > maxFullNameLength {
		log.Warn().Msg("FullName too long")
		return "FullName must be at most 100 characters long"
	}
	return ""
}

// Login authenticates a user. Failed attempts are counted per account inside
// a configurable window; reaching the threshold locks the account for the
// configured duration. A successful login resets the counter and lock.
//
// The whole check-and-update sequence runs inside one explicit transaction
// (BeginTx ... Commit, with Rollback on every early return). The user row is
// locked (SELECT ... FOR UPDATE) before the throttle state is read or written,
// so concurrent login attempts for the same account are serialized and the
// failed-attempt counter can never under-count below the lockout threshold.
func (s *service) Login(ctx context.Context, input *LoginInput) *LoginOutput {
	resp := &LoginOutput{TraceId: input.TraceId}

	// Validate input
	if input.Username == "" {
		log.Warn().Msg("Username empty")
		resp.Message = "Username is mandatory"
		resp.ErrorCode = ErrorCodeValidation
		return resp
	}

	if input.Password == "" {
		log.Warn().Msg("Password empty")
		resp.Message = "Password is mandatory"
		resp.ErrorCode = ErrorCodeValidation
		return resp
	}

	// Begin transaction — every throttle state read/write happens inside it.
	db, err := s.storage.BeginTx(ctx)
	if err != nil {
		log.Err(err).Str("traceId", input.TraceId).Msg("Failed to begin transaction")
		resp.Message = "Failed to login"
		resp.ErrorCode = ErrorCodeInternal
		return resp
	}
	defer db.Rollback()

	// Get user by username
	user, err := db.GetUserByUsername(ctx, input.Username)
	if err != nil {
		_ = bcrypt.CompareHashAndPassword(dummyBcryptHash, []byte(input.Password))
		log.Info().
			Str("traceId", input.TraceId).
			Str("username", input.Username).
			Msg("User not found")
		resp.Message = "Invalid username or password"
		resp.ErrorCode = ErrorCodeUnauthorized
		return resp
	}

	// Lock the row for the rest of the login attempt. Serializing attempts per
	// account makes the failed-attempt counter updates atomic and prevents a
	// race where concurrent failures under-count below the threshold.
	state, errType, err := db.LockUserLoginState(ctx, user.Id)
	if err != nil {
		if errType == ErrTypeNotFound {
			log.Info().
				Str("traceId", input.TraceId).
				Str("username", input.Username).
				Msg("User disappeared between reads")
			resp.Message = "Invalid username or password"
			resp.ErrorCode = ErrorCodeUnauthorized
			return resp
		}
		log.Err(err).Str("traceId", input.TraceId).Msg("Failed to lock login state")
		resp.Message = "Failed to login"
		resp.ErrorCode = ErrorCodeInternal
		return resp
	}

	now := s.clockSource.Now().UTC()

	// Reject while locked without comparing the password or counting the
	// attempt: brute-force attempts must not burn CPU or extend the lock.
	if state.LockedUntil != nil && now.Before(*state.LockedUntil) {
		lockedUntil := *state.LockedUntil
		retryAfter := int(math.Ceil(lockedUntil.Sub(now).Seconds()))
		if retryAfter < 1 {
			retryAfter = 1
		}
		minutes := int(math.Ceil(lockedUntil.Sub(now).Minutes()))
		if minutes < 1 {
			minutes = 1
		}
		log.Info().
			Str("traceId", input.TraceId).
			Int("id", user.Id).
			Str("username", input.Username).
			Msg("Login blocked: account locked")
		resp.Message = fmt.Sprintf("Account temporarily locked. Try again in %d minute(s).", minutes)
		resp.ErrorCode = ErrorCodeLocked
		resp.LockedUntil = &lockedUntil
		resp.RetryAfterSeconds = retryAfter
		return resp
	}

	// Get stored password
	storedPassword, err := db.GetUserPassword(ctx, user.Id)
	if err != nil {
		log.Err(err).Str("traceId", input.TraceId).Msg("Failed to get user password")
		resp.Message = "Invalid username or password"
		resp.ErrorCode = ErrorCodeInternal
		return resp
	}

	// Verify password before revealing account status or email-verification state,
	// so wrong-password probes cannot enumerate disabled or unverified accounts.
	err = bcrypt.CompareHashAndPassword([]byte(storedPassword), []byte(input.Password))
	if err != nil {
		// Persist the failure (and lock the account when the threshold is hit)
		// even though the login itself fails. The update is committed so the
		// counter survives across attempts.
		newState := s.applyFailedAttempt(state, now)
		if recordErr := db.RecordFailedLogin(ctx, user.Id, newState); recordErr != nil {
			log.Err(recordErr).Str("traceId", input.TraceId).Msg("Failed to record failed login")
		} else if commitErr := db.Commit(); commitErr != nil {
			log.Err(commitErr).Str("traceId", input.TraceId).Msg("Failed to commit failed login")
		}

		if newState.LockedUntil != nil && now.Before(*newState.LockedUntil) {
			log.Warn().
				Str("traceId", input.TraceId).
				Int("id", user.Id).
				Str("username", input.Username).
				Msg("Account locked after too many failed login attempts")
		} else {
			log.Info().
				Str("traceId", input.TraceId).
				Int("id", user.Id).
				Str("username", input.Username).
				Msg("Invalid password attempt")
		}
		resp.Message = "Invalid username or password"
		resp.ErrorCode = ErrorCodeUnauthorized
		return resp
	}

	if user.Status != UserStatusActive {
		log.Info().
			Str("traceId", input.TraceId).
			Str("username", input.Username).
			Str("status", string(user.Status)).
			Msg("Login blocked: account disabled")
		resp.Message = "Account disabled"
		resp.ErrorCode = ErrorCodeUnauthorized
		return resp
	}
	if user.EmailVerifiedAt == nil {
		log.Info().
			Str("traceId", input.TraceId).
			Str("username", input.Username).
			Msg("Login blocked: email not verified")
		resp.Message = "Email not verified"
		resp.ErrorCode = ErrorCodeForbidden
		return resp
	}

	// Reset the counter and lock on success. The commit happens once, after
	// the refresh token is persisted, so the whole success path is atomic.
	if err := db.ResetLoginState(ctx, user.Id); err != nil {
		log.Err(err).Str("traceId", input.TraceId).Msg("Failed to reset login state")
		resp.Message = "Failed to login"
		resp.ErrorCode = ErrorCodeInternal
		return resp
	}

	// Stamp last login for audit/traceability. Runs in the same transaction as
	// the login so it commits atomically with the issued token.
	lastLogin := s.clockSource.Now().UTC()
	if err := db.UpdateLastLogin(ctx, user.Id, lastLogin); err != nil {
		log.Err(err).Str("traceId", input.TraceId).Msg("Failed to update last login")
		resp.Message = "Failed to login"
		resp.ErrorCode = ErrorCodeInternal
		return resp
	}

	log.Info().
		Str("traceId", input.TraceId).
		Str("username", input.Username).
		Msg("User logged in successfully")

	// Issue the access + refresh pair and persist the refresh token hash in
	// the same transaction. The refresh token is the server-side handle that
	// rotation and logout revoke.
	tokenVersion, err := db.GetUserTokenVersion(ctx, user.Id)
	if err != nil {
		log.Err(err).Str("traceId", input.TraceId).Msg("failed to get token version")
		resp.Message = "Failed to login"
		resp.ErrorCode = ErrorCodeInternal
		return resp
	}

	accessToken, refreshToken, err := s.issueTokenPair(ctx, db, tokenVersion, user)
	if err != nil {
		log.Err(err).Str("traceId", input.TraceId).Msg("failed to issue token pair")
		resp.Message = "Failed to login"
		resp.ErrorCode = ErrorCodeInternal
		return resp
	}
	resp.AccessToken = accessToken
	resp.RefreshToken = refreshToken

	if err := db.Commit(); err != nil {
		log.Err(err).Str("traceId", input.TraceId).Msg("failed to commit")
		resp.Message = "Failed to login"
		resp.ErrorCode = ErrorCodeInternal
		return resp
	}

	resp.Success = true
	resp.Message = "Login successful"
	resp.User = user
	// Reflect the just-stamped login time on the returned user so callers
	// (and tests) see it without a second lookup.
	resp.User.LastLoginAt = &lastLogin

	return resp
}

// applyFailedAttempt applies the counting-window policy to a failed login and
// returns the state to persist. A lock that has already expired gives the
// account a fresh window; a failure older than the configured window resets
// the counter; once the counter reaches MaxFailedAttempts the account locks
// for LockoutDuration.
func (s *service) applyFailedAttempt(state LoginState, now time.Time) LoginState {
	// An expired lock unlocks the account and restarts counting.
	if state.LockedUntil != nil {
		if now.Before(*state.LockedUntil) {
			// Still locked: the caller rejects locked accounts before calling,
			// so treat this as a no-op rather than extending the lock.
			return state
		}
		state.LockedUntil = nil
		state.FailedAttempts = 0
	}

	// Failures older than the window reset the counter.
	if state.LastFailedLoginAt != nil && now.Sub(*state.LastFailedLoginAt) > s.throttle.FailedWindow {
		state.FailedAttempts = 0
	}

	state.FailedAttempts++
	state.LastFailedLoginAt = &now
	if state.FailedAttempts >= s.throttle.MaxFailedAttempts {
		lockedUntil := now.Add(s.throttle.LockoutDuration)
		state.LockedUntil = &lockedUntil
	}
	return state
}

// Refresh rotates a refresh token: it revokes the presented token and issues a
// fresh access + refresh pair, so each refresh token can be used exactly once.
// The presented token is rejected when it is unknown, already revoked, expired,
// or was issued before the user's current token_version (password change).
func (s *service) Refresh(ctx context.Context, input *RefreshInput) *RefreshOutput {
	resp := &RefreshOutput{TraceId: input.TraceId}

	if input.RefreshToken == "" {
		log.Warn().Str("traceId", input.TraceId).Msg("Refresh token empty")
		resp.Message = "Invalid or expired refresh token"
		resp.ErrorCode = ErrorCodeUnauthorized
		return resp
	}

	db, err := s.storage.BeginTx(ctx)
	if err != nil {
		log.Err(err).Str("traceId", input.TraceId).Msg("Failed to begin transaction")
		resp.Message = "Failed to refresh session"
		resp.ErrorCode = ErrorCodeInternal
		return resp
	}
	defer db.Rollback()

	// Look the token up by hash with a FOR UPDATE row lock so two concurrent
	// refreshes with the same token cannot both rotate it.
	tokenHash := s.jwtService.HashRefreshToken(input.RefreshToken)
	rt, err := db.GetRefreshToken(ctx, tokenHash)
	if err != nil {
		log.Info().
			Str("traceId", input.TraceId).
			Msg("Refresh token not found")
		resp.Message = "Invalid or expired refresh token"
		resp.ErrorCode = ErrorCodeUnauthorized
		return resp
	}

	if rt.RevokedAt != nil {
		// Presenting an already-revoked token signals suspected token theft or
		// replay. Invalidate the entire user session family immediately.
		if _, _, lockErr := db.LockUserById(ctx, rt.UserId); lockErr != nil {
			log.Err(lockErr).Str("traceId", input.TraceId).Int("userId", rt.UserId).Msg("Failed to lock user on refresh token reuse")
		} else if bumpErr := db.BumpUserTokenVersion(ctx, rt.UserId); bumpErr != nil {
			log.Err(bumpErr).Str("traceId", input.TraceId).Int("userId", rt.UserId).Msg("Failed to bump token version on refresh token reuse")
		} else if revokeErr := db.RevokeAllUserRefreshTokens(ctx, rt.UserId); revokeErr != nil {
			log.Err(revokeErr).Str("traceId", input.TraceId).Int("userId", rt.UserId).Msg("Failed to revoke all refresh tokens on reuse")
		} else if commitErr := db.Commit(); commitErr != nil {
			log.Err(commitErr).Str("traceId", input.TraceId).Int("userId", rt.UserId).Msg("Failed to commit session revocation on refresh token reuse")
		}

		log.Warn().
			Str("traceId", input.TraceId).
			Int("userId", rt.UserId).
			Int("refreshTokenId", rt.Id).
			Msg("Refresh token reuse detected; revoked all user sessions")
		resp.Message = "Invalid or expired refresh token"
		resp.ErrorCode = ErrorCodeUnauthorized
		return resp
	}

	if s.clockSource.Now().After(rt.ExpiresAt) {
		log.Info().
			Str("traceId", input.TraceId).
			Int("refreshTokenId", rt.Id).
			Msg("Refresh token expired")
		resp.Message = "Invalid or expired refresh token"
		resp.ErrorCode = ErrorCodeUnauthorized
		return resp
	}

	user, err := db.GetUserById(ctx, rt.UserId)
	if err != nil {
		log.Err(err).
			Str("traceId", input.TraceId).
			Int("userId", rt.UserId).
			Msg("Failed to get refresh token owner")
		resp.Message = "Invalid or expired refresh token"
		resp.ErrorCode = ErrorCodeUnauthorized
		return resp
	}

	// Mirror the Login gates: a disabled account or an unverified email must
	// not be able to keep refreshing an existing session. Without these checks
	// a fresh Register issues a refresh pair that outlives the email-verification
	// gate — Login blocks unverified accounts, but Refresh never did.
	if user.Status != UserStatusActive {
		log.Info().
			Str("traceId", input.TraceId).
			Int("userId", user.Id).
			Str("status", string(user.Status)).
			Msg("Refresh blocked: account disabled")
		resp.Message = "Account disabled"
		resp.ErrorCode = ErrorCodeUnauthorized
		return resp
	}
	if user.EmailVerifiedAt == nil {
		log.Info().
			Str("traceId", input.TraceId).
			Int("userId", user.Id).
			Msg("Refresh blocked: email not verified")
		resp.Message = "Email not verified"
		resp.ErrorCode = ErrorCodeForbidden
		return resp
	}

	currentVersion, err := db.GetUserTokenVersion(ctx, rt.UserId)
	if err != nil {
		log.Err(err).
			Str("traceId", input.TraceId).
			Int("userId", rt.UserId).
			Msg("Failed to get user token version")
		resp.Message = "Failed to refresh session"
		resp.ErrorCode = ErrorCodeInternal
		return resp
	}
	if currentVersion != rt.TokenVersion {
		// The token predates a security event (e.g. password change) that
		// invalidated every earlier session.
		log.Info().
			Str("traceId", input.TraceId).
			Int("userId", rt.UserId).
			Int("tokenVersion", rt.TokenVersion).
			Int("currentVersion", currentVersion).
			Msg("Refresh token issued at stale token version")
		resp.Message = "Invalid or expired refresh token"
		resp.ErrorCode = ErrorCodeUnauthorized
		return resp
	}

	// Revoke the presented token first, then issue the rotated pair, so a
	// replayed token can never be used again.
	if err := db.RevokeRefreshToken(ctx, rt.Id); err != nil {
		log.Err(err).
			Str("traceId", input.TraceId).
			Int("refreshTokenId", rt.Id).
			Msg("Failed to revoke refresh token")
		resp.Message = "Failed to refresh session"
		resp.ErrorCode = ErrorCodeInternal
		return resp
	}

	accessToken, refreshToken, err := s.issueTokenPair(ctx, db, currentVersion, user)
	if err != nil {
		log.Err(err).Str("traceId", input.TraceId).Msg("failed to issue rotated token pair")
		resp.Message = "Failed to refresh session"
		resp.ErrorCode = ErrorCodeInternal
		return resp
	}

	if err := db.Commit(); err != nil {
		log.Err(err).Str("traceId", input.TraceId).Msg("failed to commit")
		resp.Message = "Failed to refresh session"
		resp.ErrorCode = ErrorCodeInternal
		return resp
	}

	log.Info().
		Str("traceId", input.TraceId).
		Int("userId", rt.UserId).
		Msg("Session refreshed")

	resp.Success = true
	resp.Message = "Session refreshed"
	resp.User = user
	resp.AccessToken = accessToken
	resp.RefreshToken = refreshToken
	return resp
}

// Logout revokes the presented refresh token server-side so it cannot be
// replayed. It is idempotent: an unknown, expired, or already-revoked token
// still reports success, since the client clears its cookies either way.
func (s *service) Logout(ctx context.Context, input *LogoutInput) *LogoutOutput {
	resp := &LogoutOutput{TraceId: input.TraceId}

	if input.RefreshToken == "" {
		resp.Success = true
		resp.Message = "Logged out successfully"
		return resp
	}

	db, err := s.storage.BeginTx(ctx)
	if err != nil {
		log.Err(err).Str("traceId", input.TraceId).Msg("Failed to begin transaction")
		resp.Message = "Failed to logout"
		resp.ErrorCode = ErrorCodeInternal
		return resp
	}
	defer db.Rollback()

	tokenHash := s.jwtService.HashRefreshToken(input.RefreshToken)
	rt, err := db.GetRefreshToken(ctx, tokenHash)
	if err != nil {
		// Unknown token: nothing to revoke, still end the session.
		log.Info().
			Str("traceId", input.TraceId).
			Msg("Logout with unknown refresh token")
		resp.Success = true
		resp.Message = "Logged out successfully"
		return resp
	}

	// Revoking an already-revoked row is a no-op on the outcome, so the
	// operation stays idempotent.
	if err := db.RevokeRefreshToken(ctx, rt.Id); err != nil {
		log.Err(err).
			Str("traceId", input.TraceId).
			Int("refreshTokenId", rt.Id).
			Msg("Failed to revoke refresh token")
		resp.Message = "Failed to logout"
		resp.ErrorCode = ErrorCodeInternal
		return resp
	}

	if err := db.Commit(); err != nil {
		log.Err(err).Str("traceId", input.TraceId).Msg("failed to commit")
		resp.Message = "Failed to logout"
		resp.ErrorCode = ErrorCodeInternal
		return resp
	}

	log.Info().
		Str("traceId", input.TraceId).
		Msg("Logged out successfully")

	resp.Success = true
	resp.Message = "Logged out successfully"
	return resp
}

// hasPermission reports whether the acting user holds the permission.
// Resolution is role-based: one of the user's roles carries the permission,
// or the user holds the super_user role (wildcard). Returns false on any
// error, never panics.
func (s *service) hasPermission(ctx context.Context, traceId string, userID int, perm string) bool {
	if s.permissionService == nil {
		log.Warn().Str("traceId", traceId).Int("userId", userID).Str("permission", perm).Msg("Permission service not wired")
		return false
	}

	output := s.permissionService.CheckPermission(ctx, &permission.CheckPermissionInput{
		TraceId:    traceId,
		UserID:     userID,
		Permission: perm,
	})
	if !output.Success {
		log.Warn().
			Str("traceId", traceId).
			Int("userId", userID).
			Str("permission", perm).
			Msg("Permission check failed")
		return false
	}
	return output.HasPermission
}

// UpdateUsername updates a user's username
func (s *service) UpdateUsername(ctx context.Context, input *UpdateUsernameInput) *UpdateUsernameOutput {
	resp := &UpdateUsernameOutput{TraceId: input.TraceId}

	input.NewUsername = strings.TrimSpace(input.NewUsername)

	// Validate input
	if input.NewUsername == "" {
		log.Warn().Msg("New username empty")
		resp.Message = "New username is mandatory"
		resp.ErrorCode = ErrorCodeValidation
		return resp
	}

	if len(input.NewUsername) < 5 {
		log.Warn().Msg("New username too short")
		resp.Message = "Username must be at least 5 characters long"
		resp.ErrorCode = ErrorCodeValidation
		return resp
	}

	if len(input.NewUsername) > maxUsernameLength {
		log.Warn().Msg("New username too long")
		resp.Message = "Username must be at most 50 characters long"
		resp.ErrorCode = ErrorCodeValidation
		return resp
	}

	if !s.hasPermission(ctx, input.TraceId, input.Id, PermissionUpdateProfile) {
		resp.Message = "Unauthorized: you do not have permission to update profile"
		resp.ErrorCode = ErrorCodeForbidden
		return resp
	}

	// Begin transaction
	db, err := s.storage.BeginTx(ctx)
	if err != nil {
		log.Err(err).Str("traceId", input.TraceId).Msg("Failed to begin transaction")
		resp.Message = "Failed to update username"
		resp.ErrorCode = ErrorCodeInternal
		return resp
	}
	defer db.Rollback()

	// Lock user row for update (pessimistic lock)
	_, errType, err := db.LockUserById(ctx, input.Id)
	if err != nil {
		if errType == ErrTypeNotFound {
			log.Err(err).Str("traceId", input.TraceId).Msg("User not found")
			resp.Message = "No Username Found"
			resp.ErrorCode = ErrorCodeValidation
			return resp
		}
		log.Err(err).Str("traceId", input.TraceId).Msg("Failed to lock user")
		resp.Message = "Failed to update username"
		resp.ErrorCode = ErrorCodeInternal
		return resp
	}

	// Update username
	err = db.UpdateUsername(ctx, input.Id, input.NewUsername)
	if err != nil {
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) && pgErr.Code == "23505" {
			log.Warn().Str("traceId", input.TraceId).Str("newUsername", input.NewUsername).Msg("Username already taken")
			resp.Message = "Username already exists"
			resp.ErrorCode = ErrorCodeValidation
			return resp
		}
		if strings.Contains(err.Error(), "duplicate key") {
			log.Warn().Str("traceId", input.TraceId).Str("newUsername", input.NewUsername).Msg("Username already taken")
			resp.Message = "Username already exists"
			resp.ErrorCode = ErrorCodeValidation
			return resp
		}
		log.Err(err).Str("traceId", input.TraceId).Msg("Failed to update username")
		resp.Message = "Failed to update username"
		resp.ErrorCode = ErrorCodeInternal
		return resp
	}

	// Get updated user
	data, err := db.GetUserById(ctx, input.Id)
	if err != nil {
		log.Err(err).Str("traceId", input.TraceId).Msg("Failed to get user")
		resp.Message = "No Username Found"
		resp.ErrorCode = ErrorCodeValidation
		return resp
	}

	// Commit transaction
	err = db.Commit()
	if err != nil {
		log.Err(err).Str("traceId", input.TraceId).Msg("Failed to commit")
		resp.Message = "Failed to update username"
		resp.ErrorCode = ErrorCodeInternal
		return resp
	}

	log.Info().
		Str("traceId", input.TraceId).
		Int("id", input.Id).
		Str("newUsername", input.NewUsername).
		Msg("Username updated successfully")

	resp.Success = true
	resp.Message = "Username updated successfully"
	resp.User = data

	return resp
}

// UpdateProfile updates the authenticated user's profile fields (full name).
func (s *service) UpdateProfile(ctx context.Context, input *UpdateProfileInput) *UpdateProfileOutput {
	resp := &UpdateProfileOutput{TraceId: input.TraceId}

	if input.TraceId == "" {
		log.Warn().Msg("TraceId empty")
		resp.Message = "TraceId is mandatory"
		resp.ErrorCode = ErrorCodeValidation
		return resp
	}
	if input.Id == 0 {
		log.Warn().Msg("User ID empty")
		resp.Message = "User ID is mandatory"
		resp.ErrorCode = ErrorCodeValidation
		return resp
	}

	input.FullName = strings.TrimSpace(input.FullName)
	if input.FullName == "" {
		log.Warn().Msg("FullName empty")
		resp.Message = "FullName is mandatory"
		resp.ErrorCode = ErrorCodeValidation
		return resp
	}
	if len(input.FullName) > maxFullNameLength {
		log.Warn().Msg("FullName too long")
		resp.Message = "FullName must be at most 100 characters long"
		resp.ErrorCode = ErrorCodeValidation
		return resp
	}

	if !s.hasPermission(ctx, input.TraceId, input.Id, PermissionUpdateProfile) {
		resp.Message = "Unauthorized: you do not have permission to update profile"
		resp.ErrorCode = ErrorCodeForbidden
		return resp
	}

	db, err := s.storage.BeginTx(ctx)
	if err != nil {
		log.Err(err).Str("traceId", input.TraceId).Msg("Failed to begin transaction")
		resp.Message = "Failed to update profile"
		resp.ErrorCode = ErrorCodeInternal
		return resp
	}
	defer db.Rollback()

	_, errType, err := db.LockUserById(ctx, input.Id)
	if err != nil {
		if errType == ErrTypeNotFound {
			log.Info().Str("traceId", input.TraceId).Int("id", input.Id).Msg("User not found")
			resp.Message = "User not found"
			resp.ErrorCode = ErrorCodeNotFound
			return resp
		}
		log.Err(err).Str("traceId", input.TraceId).Msg("Failed to lock user")
		resp.Message = "Failed to update profile"
		resp.ErrorCode = ErrorCodeInternal
		return resp
	}

	if err := db.UpdateFullName(ctx, input.Id, input.FullName); err != nil {
		log.Err(err).Str("traceId", input.TraceId).Msg("Failed to update profile")
		resp.Message = "Failed to update profile"
		resp.ErrorCode = ErrorCodeInternal
		return resp
	}

	data, err := db.GetUserById(ctx, input.Id)
	if err != nil {
		log.Err(err).Str("traceId", input.TraceId).Msg("Failed to get updated user")
		resp.Message = "Failed to update profile"
		resp.ErrorCode = ErrorCodeInternal
		return resp
	}

	if err := db.Commit(); err != nil {
		log.Err(err).Str("traceId", input.TraceId).Msg("Failed to commit")
		resp.Message = "Failed to update profile"
		resp.ErrorCode = ErrorCodeInternal
		return resp
	}

	log.Info().Str("traceId", input.TraceId).Int("id", input.Id).Msg("Profile updated successfully")

	resp.Success = true
	resp.Message = "Profile updated successfully"
	resp.User = data
	return resp
}

// UpdatePassword updates a user's password
// rotatePassword hashes the new password, persists it, records it in
// password history, bumps the user's token version, and revokes all refresh
// tokens. Shared by UpdatePassword and ResetPassword; both callers already ran
// password-history reuse checks.
func (s *service) rotatePassword(ctx context.Context, db StorageTx, userID int, newPassword string) error {
	hashed, err := bcrypt.GenerateFromPassword([]byte(newPassword), bcrypt.DefaultCost)
	if err != nil {
		return fmt.Errorf("hash new password: %w", err)
	}
	if err := db.UpdatePassword(ctx, userID, string(hashed)); err != nil {
		return fmt.Errorf("update password: %w", err)
	}
	if err := db.InsertPasswordHistory(ctx, userID, string(hashed)); err != nil {
		return fmt.Errorf("insert password history: %w", err)
	}
	if err := db.BumpUserTokenVersion(ctx, userID); err != nil {
		return fmt.Errorf("bump token version: %w", err)
	}
	if err := db.RevokeAllUserRefreshTokens(ctx, userID); err != nil {
		return fmt.Errorf("revoke refresh tokens: %w", err)
	}
	return nil
}

func (s *service) UpdatePassword(ctx context.Context, input *UpdatePasswordInput) *UpdatePasswordOutput {
	resp := &UpdatePasswordOutput{TraceId: input.TraceId}

	// Validate input
	if input.OldPassword == "" {
		log.Warn().Msg("Old password empty")
		resp.Message = "Old password is mandatory"
		resp.ErrorCode = ErrorCodeValidation
		return resp
	}

	if input.NewPassword == "" {
		log.Warn().Msg("New password empty")
		resp.Message = "New password is mandatory"
		resp.ErrorCode = ErrorCodeValidation
		return resp
	}

	if len(input.NewPassword) < minPasswordLength {
		log.Warn().Msg("New password too short")
		resp.Message = passwordPolicyErrorMsg
		resp.ErrorCode = ErrorCodeValidation
		return resp
	}
	if len(input.NewPassword) > maxPasswordBytes {
		log.Warn().Msg("New password too long")
		resp.Message = passwordTooLongErrorMsg
		resp.ErrorCode = ErrorCodeValidation
		return resp
	}

	if !s.hasPermission(ctx, input.TraceId, input.Id, PermissionUpdatePassword) {
		resp.Message = "Unauthorized: you do not have permission to update password"
		resp.ErrorCode = ErrorCodeForbidden
		return resp
	}

	// Begin transaction
	db, err := s.storage.BeginTx(ctx)
	if err != nil {
		log.Err(err).Str("traceId", input.TraceId).Msg("Failed to begin transaction")
		resp.Message = "Failed to update password"
		resp.ErrorCode = ErrorCodeInternal
		return resp
	}
	defer db.Rollback()

	// Lock user row for update (pessimistic lock)
	_, errType, err := db.LockUserById(ctx, input.Id)
	if err != nil {
		if errType == ErrTypeNotFound {
			log.Err(err).Str("traceId", input.TraceId).Msg("User not found")
			resp.Message = "User not found"
			resp.ErrorCode = ErrorCodeValidation
			return resp
		}
		log.Err(err).Str("traceId", input.TraceId).Msg("Failed to lock user")
		resp.Message = "Failed to update password"
		resp.ErrorCode = ErrorCodeInternal
		return resp
	}

	// Get stored password
	storedPassword, err := db.GetUserPassword(ctx, input.Id)
	if err != nil {
		log.Err(err).Str("traceId", input.TraceId).Msg("Failed to get user password")
		resp.Message = "User not found"
		resp.ErrorCode = ErrorCodeValidation
		return resp
	}

	// Verify old password
	err = bcrypt.CompareHashAndPassword([]byte(storedPassword), []byte(input.OldPassword))
	if err != nil {
		log.Info().
			Str("traceId", input.TraceId).
			Int("id", input.Id).
			Msg("Invalid old password attempt")
		resp.Message = "Invalid old password"
		resp.ErrorCode = ErrorCodeUnauthorized
		return resp
	}
	recentHashes, err := db.GetRecentPasswordHashes(ctx, input.Id, passwordHistoryDepth)
	if err != nil {
		log.Err(err).Str("traceId", input.TraceId).Msg("Failed to fetch password history")
		resp.Message = "Failed to update password"
		resp.ErrorCode = ErrorCodeInternal
		return resp
	}
	for _, oldHash := range recentHashes {
		if bcrypt.CompareHashAndPassword([]byte(oldHash), []byte(input.NewPassword)) == nil {
			resp.Message = "New password must be different from recent passwords"
			resp.ErrorCode = ErrorCodeValidation
			return resp
		}
	}

	// Hash + persist the new password, record it, bump token_version, and
	// revoke every active session.
	if err := s.rotatePassword(ctx, db, input.Id, input.NewPassword); err != nil {
		log.Err(err).Str("traceId", input.TraceId).Msg("Failed to rotate password")
		resp.Message = "Failed to update password"
		resp.ErrorCode = ErrorCodeInternal
		return resp
	}

	// Commit transaction
	err = db.Commit()
	if err != nil {
		log.Err(err).Str("traceId", input.TraceId).Msg("Failed to commit")
		resp.Message = "Failed to update password"
		resp.ErrorCode = ErrorCodeInternal
		return resp
	}

	log.Info().
		Str("traceId", input.TraceId).
		Int("id", input.Id).
		Msg("Password updated successfully")

	resp.Success = true
	resp.Message = "Password updated successfully"

	return resp
}

// GetProfileById retrieves a user profile by ID
func (s *service) GetProfileById(ctx context.Context, input *GetProfileByIdInput) *GetProfileByIdOutput {
	resp := &GetProfileByIdOutput{TraceId: input.TraceId}

	// Begin transaction
	db, err := s.storage.BeginTx(ctx)
	if err != nil {
		log.Err(err).Str("traceId", input.TraceId).Msg("Failed to begin transaction")
		resp.Message = "Failed to fetch profile"
		resp.ErrorCode = ErrorCodeInternal
		return resp
	}
	defer db.Rollback()

	// Get user by ID
	user, err := db.GetUserById(ctx, input.Id)
	if err != nil {
		log.Err(err).
			Str("traceId", input.TraceId).
			Int("id", input.Id).
			Msg("User not found")
		resp.Message = "User not found"
		resp.ErrorCode = ErrorCodeValidation
		return resp
	}

	log.Info().
		Str("traceId", input.TraceId).
		Int("id", input.Id).
		Msg("Profile retrieved successfully")

	resp.Success = true
	resp.Message = "Profile retrieved successfully"
	resp.User = user

	return resp
}

var allowedAvatarExtMIME = map[string]string{
	".jpg":  "image/jpeg",
	".jpeg": "image/jpeg",
	".png":  "image/png",
	".webp": "image/webp",
}

func validateAvatarFilename(name string) error {
	if strings.ContainsRune(name, 0) || strings.Contains(name, "..") || strings.Contains(name, "/") || strings.Contains(name, `\`) {
		return fmt.Errorf("invalid avatar filename")
	}
	return nil
}

func validateAvatarKey(key string) error {
	if key == "" || strings.ContainsRune(key, 0) || strings.HasPrefix(key, "/") || strings.Contains(key, "..") || strings.Contains(key, `\`) {
		return fmt.Errorf("Invalid avatar key")
	}
	return nil
}

// UploadAvatar accepts a profile photo for the authenticated user and hands
// it to the avatar_upload workflow. The request path only validates the
// input (including permission, filename, size, and MIME sniff), spools the
// bytes to a local staging file, and enqueues the job — the slow object-store
// PUT, the users.avatar_key write, and the old-avatar cleanup all happen in the
// worker (UploadFile → Cleanup steps). The caller gets 202 semantics: success
// here means "accepted", not "stored".
func (s *service) UploadAvatar(ctx context.Context, input *UploadAvatarInput) *UploadAvatarOutput {
	resp := &UploadAvatarOutput{TraceId: input.TraceId}

	if input.TraceId == "" {
		log.Warn().Msg("TraceId empty")
		resp.Message = "TraceId is mandatory"
		resp.ErrorCode = ErrorCodeValidation
		return resp
	}
	if input.Id == 0 {
		log.Warn().Msg("User ID empty")
		resp.Message = "User ID is mandatory"
		resp.ErrorCode = ErrorCodeValidation
		return resp
	}
	if input.Reader == nil {
		log.Warn().Msg("Reader is nil")
		resp.Message = "avatar file is required"
		resp.ErrorCode = ErrorCodeValidation
		return resp
	}
	if strings.TrimSpace(input.Filename) == "" {
		log.Warn().Msg("Filename empty")
		resp.Message = "avatar filename is required"
		resp.ErrorCode = ErrorCodeValidation
		return resp
	}
	if !s.hasPermission(ctx, input.TraceId, input.Id, PermissionUpdateProfile) {
		resp.Message = "Unauthorized: you do not have permission to update profile"
		resp.ErrorCode = ErrorCodeForbidden
		return resp
	}
	if err := validateAvatarFilename(input.Filename); err != nil {
		resp.Message = err.Error()
		resp.ErrorCode = ErrorCodeValidation
		return resp
	}
	if input.SizeHint > maxAvatarStagingBytes {
		resp.Message = "avatar must be ≤ 2MB"
		resp.ErrorCode = ErrorCodeValidation
		return resp
	}

	// Mint the storage key up front so request-time reads (old key) and the
	// worker share one stable key across retries.
	ext := strings.ToLower(filepath.Ext(input.Filename))
	key := xid.New().String() + ext

	// Read the previous avatar key under a row lock so concurrent uploads
	// serialize and the worker cleans up the right file. Read-only: the
	// avatar_key write itself happens in the workflow's UploadFile step.
	db, err := s.storage.BeginTx(ctx)
	if err != nil {
		log.Err(err).Str("traceId", input.TraceId).Msg("Failed to begin transaction")
		resp.Message = "Failed to accept avatar upload"
		resp.ErrorCode = ErrorCodeInternal
		return resp
	}
	user, errType, err := db.LockUserById(ctx, input.Id)
	if err != nil {
		_ = db.Rollback()
		if errType == ErrTypeNotFound {
			log.Err(err).Str("traceId", input.TraceId).Msg("User not found")
			resp.Message = "User not found"
			resp.ErrorCode = ErrorCodeValidation
			return resp
		}
		log.Err(err).Str("traceId", input.TraceId).Msg("Failed to lock user")
		resp.Message = "Failed to accept avatar upload"
		resp.ErrorCode = ErrorCodeInternal
		return resp
	}
	oldKey := ""
	if user.AvatarKey != nil {
		oldKey = *user.AvatarKey
	}
	if err := db.Rollback(); err != nil {
		log.Err(err).Str("traceId", input.TraceId).Msg("Failed to rollback avatar read tx")
		resp.Message = "Failed to accept avatar upload"
		resp.ErrorCode = ErrorCodeInternal
		return resp
	}

	// Spool the multipart bytes to a staging file. Local disk is fast;
	// the size cap and MIME sniff reject invalid bodies before they reach the queue.
	stagedPath, err := s.stageAvatar(input.TraceId, key, ext, input.Reader)
	if err != nil {
		log.Err(err).Str("traceId", input.TraceId).Msg("Failed to stage avatar file")
		resp.Message = err.Error()
		resp.ErrorCode = ErrorCodeValidation
		return resp
	}

	_, regErr := workflow.Register(ctx, workflow.NewAvatarUploadJob(input.TraceId, workflow.AvatarUploadPayload{
		UserID:     input.Id,
		Key:        key,
		StagedPath: stagedPath,
		Filename:   input.Filename,
		SizeHint:   input.SizeHint,
		OldKey:     oldKey,
	}))
	if regErr != nil {
		log.Err(regErr).Str("traceId", input.TraceId).Msg("Failed to queue avatar upload")
		// Best-effort: don't leave a staged file no worker will consume.
		if rerr := os.RemoveAll(filepath.Dir(stagedPath)); rerr != nil && !os.IsNotExist(rerr) {
			log.Err(rerr).Str("traceId", input.TraceId).Str("staged_path", stagedPath).Msg("Failed to remove orphan staged avatar")
		}
		resp.Message = "Failed to accept avatar upload"
		resp.ErrorCode = ErrorCodeInternal
		return resp
	}

	resp.Success = true
	resp.Message = "Avatar upload accepted"
	return resp
}

// stageAvatar copies the request body to stagingDir/<traceId>/<key>,
// enforcing the avatar size cap and strict MIME/extension match before
// writing to disk. On failure the trace dir is removed.
func (s *service) stageAvatar(traceId, key, ext string, r io.Reader) (string, error) {
	if strings.TrimSpace(s.avatarCfg.StagingDir) == "" {
		return "", fmt.Errorf("avatar staging is not configured")
	}

	limited := io.LimitReader(r, maxAvatarStagingBytes+1)
	data, err := io.ReadAll(limited)
	if err != nil {
		return "", fmt.Errorf("failed to stage avatar file")
	}
	if int64(len(data)) > maxAvatarStagingBytes {
		return "", fmt.Errorf("avatar must be ≤ 2MB")
	}
	if len(data) == 0 {
		return "", fmt.Errorf("avatar file is empty")
	}

	expectedMIME, knownExt := allowedAvatarExtMIME[ext]
	sniffLen := len(data)
	if sniffLen > 512 {
		sniffLen = 512
	}
	sniffed := strings.ToLower(strings.TrimSpace(strings.SplitN(http.DetectContentType(data[:sniffLen]), ";", 2)[0]))
	if !knownExt || sniffed != expectedMIME {
		return "", fmt.Errorf("unsupported image type — use jpeg/png/webp")
	}

	dir := filepath.Join(s.avatarCfg.StagingDir, traceId)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", fmt.Errorf("failed to stage avatar file")
	}
	stagedPath := filepath.Join(dir, key)
	if err := os.WriteFile(stagedPath, data, 0o644); err != nil {
		_ = os.RemoveAll(dir)
		return "", fmt.Errorf("failed to stage avatar file")
	}
	return stagedPath, nil
}

// GetAvatar resolves the authenticated user's profile avatar to either a local
// file path or a presigned object-storage URL.
func (s *service) GetAvatar(ctx context.Context, input *GetAvatarInput) *GetAvatarOutput {
	resp := &GetAvatarOutput{TraceId: input.TraceId}

	if input.TraceId == "" {
		resp.Message = "TraceId is mandatory"
		resp.ErrorCode = ErrorCodeValidation
		return resp
	}
	if input.Id == 0 {
		resp.Message = "User ID is mandatory"
		resp.ErrorCode = ErrorCodeValidation
		return resp
	}

	db, err := s.storage.BeginTx(ctx)
	if err != nil {
		log.Err(err).Str("traceId", input.TraceId).Msg("Failed to begin transaction")
		resp.Message = "Failed to fetch avatar"
		resp.ErrorCode = ErrorCodeInternal
		return resp
	}
	defer db.Rollback()

	u, err := db.GetUserById(ctx, input.Id)
	if err != nil {
		log.Info().Str("traceId", input.TraceId).Int("id", input.Id).Msg("User not found")
		resp.Message = "User not found"
		resp.ErrorCode = ErrorCodeNotFound
		return resp
	}
	if u.AvatarKey == nil || strings.TrimSpace(*u.AvatarKey) == "" {
		resp.Message = "Avatar not found"
		resp.ErrorCode = ErrorCodeNotFound
		return resp
	}
	key := strings.TrimSpace(*u.AvatarKey)
	if err := validateAvatarKey(key); err != nil {
		resp.Message = err.Error()
		resp.ErrorCode = ErrorCodeValidation
		return resp
	}

	if s.avatarCfg.LocalBaseDir != "" {
		absBase, err := filepath.Abs(s.avatarCfg.LocalBaseDir)
		if err != nil {
			log.Err(err).Str("traceId", input.TraceId).Msg("Failed to resolve local avatar dir")
			resp.Message = "Failed to fetch avatar"
			resp.ErrorCode = ErrorCodeInternal
			return resp
		}
		absBase = filepath.Clean(absBase)
		fullPath := filepath.Join(absBase, filepath.FromSlash(key))
		if !strings.HasPrefix(fullPath, absBase+string(filepath.Separator)) {
			resp.Message = "Invalid avatar key"
			resp.ErrorCode = ErrorCodeValidation
			return resp
		}
		if _, err := os.Stat(fullPath); err != nil {
			if os.IsNotExist(err) {
				resp.Message = "Avatar file not found"
				resp.ErrorCode = ErrorCodeNotFound
				return resp
			}
			log.Err(err).Str("traceId", input.TraceId).Msg("Failed to stat local avatar file")
			resp.Message = "Failed to fetch avatar"
			resp.ErrorCode = ErrorCodeInternal
			return resp
		}
		resp.Success = true
		resp.Message = "Avatar retrieved successfully"
		resp.AvatarKey = key
		resp.LocalPath = fullPath
		return resp
	}

	if s.avatarCfg.Uploader != nil {
		expiry := s.avatarCfg.PresignExpiry
		if expiry <= 0 {
			expiry = defaultAvatarPresignExpiry
		}
		url, err := s.avatarCfg.Uploader.PresignedURL(ctx, key, expiry)
		if err != nil {
			log.Err(err).Str("traceId", input.TraceId).Str("key", key).Msg("Failed to generate avatar presigned URL")
			resp.Message = "Failed to generate avatar URL"
			resp.ErrorCode = ErrorCodeInternal
			return resp
		}
		resp.Success = true
		resp.Message = "Avatar retrieved successfully"
		resp.AvatarKey = key
		resp.URL = url
		return resp
	}

	resp.Message = "Avatar storage is not configured"
	resp.ErrorCode = ErrorCodeInternal
	return resp
}

// ListUsers lists users for an admin. The actor must hold the super_user
// permission; without it the call is rejected before any query runs.
func (s *service) ListUsers(ctx context.Context, input *ListUsersInput) *ListUsersOutput {
	resp := &ListUsersOutput{TraceId: input.TraceId}

	if input.TraceId == "" {
		log.Warn().Msg("TraceId empty")
		resp.Message = "TraceId is mandatory"
		resp.ErrorCode = ErrorCodeValidation
		return resp
	}
	if input.ActorId == 0 {
		log.Warn().Msg("Actor ID empty")
		resp.Message = "Actor ID is mandatory"
		resp.ErrorCode = ErrorCodeValidation
		return resp
	}
	if !s.hasPermission(ctx, input.TraceId, input.ActorId, PermissionSuperUser) {
		resp.Message = "Unauthorized: only super user can list users"
		resp.ErrorCode = ErrorCodeForbidden
		return resp
	}

	page, size := input.Page, input.Size
	if page < 1 {
		page = 1
	}
	if size < 1 {
		size = 10
	}
	if size > maxListPageSize {
		size = maxListPageSize
	}
	switch input.Status {
	case "", UserStatusActive, UserStatusDisabled, UserStatusSuspended:
		// known filter value (or no filter)
	default:
		log.Warn().Str("status", string(input.Status)).Msg("Unknown status filter")
		resp.Message = "Invalid status filter"
		resp.ErrorCode = ErrorCodeValidation
		return resp
	}

	db, err := s.storage.BeginTx(ctx)
	if err != nil {
		log.Err(err).Str("traceId", input.TraceId).Msg("Failed to begin transaction")
		resp.Message = "Failed to list users"
		resp.ErrorCode = ErrorCodeInternal
		return resp
	}
	defer db.Rollback()

	users, total, err := db.ListUsers(ctx, page, size, input.Filter, string(input.Status))
	if err != nil {
		log.Err(err).Str("traceId", input.TraceId).Msg("Failed to list users")
		resp.Message = "Failed to list users"
		resp.ErrorCode = ErrorCodeInternal
		return resp
	}

	resp.Success = true
	resp.Message = "Users retrieved successfully"
	resp.Users = users
	resp.Total = total
	resp.Page = page
	resp.Size = size
	return resp
}

// GetUser fetches any user by id for an admin. The actor must hold the
// super_user permission.
func (s *service) GetUser(ctx context.Context, input *GetUserInput) *GetUserOutput {
	resp := &GetUserOutput{TraceId: input.TraceId}

	if input.TraceId == "" {
		log.Warn().Msg("TraceId empty")
		resp.Message = "TraceId is mandatory"
		resp.ErrorCode = ErrorCodeValidation
		return resp
	}
	if input.ActorId == 0 {
		log.Warn().Msg("Actor ID empty")
		resp.Message = "Actor ID is mandatory"
		resp.ErrorCode = ErrorCodeValidation
		return resp
	}
	if input.Id == 0 {
		log.Warn().Msg("User ID empty")
		resp.Message = "User ID is mandatory"
		resp.ErrorCode = ErrorCodeValidation
		return resp
	}
	if !s.hasPermission(ctx, input.TraceId, input.ActorId, PermissionSuperUser) {
		resp.Message = "Unauthorized: only super user can view users"
		resp.ErrorCode = ErrorCodeForbidden
		return resp
	}

	db, err := s.storage.BeginTx(ctx)
	if err != nil {
		log.Err(err).Str("traceId", input.TraceId).Msg("Failed to begin transaction")
		resp.Message = "Failed to fetch user"
		resp.ErrorCode = ErrorCodeInternal
		return resp
	}
	defer db.Rollback()

	user, err := db.GetUserById(ctx, input.Id)
	if err != nil {
		log.Err(err).Str("traceId", input.TraceId).Int("id", input.Id).Msg("User not found")
		resp.Message = "User not found"
		resp.ErrorCode = ErrorCodeNotFound
		return resp
	}

	resp.Success = true
	resp.Message = "User retrieved successfully"
	resp.User = user
	return resp
}

// DeleteUser hard-deletes a user for an admin (GDPR erasure). The actor must
// hold the super_user permission. Refresh tokens cascade via the foreign key.
func (s *service) DeleteUser(ctx context.Context, input *DeleteUserInput) *DeleteUserOutput {
	resp := &DeleteUserOutput{TraceId: input.TraceId}

	if input.TraceId == "" {
		log.Warn().Msg("TraceId empty")
		resp.Message = "TraceId is mandatory"
		resp.ErrorCode = ErrorCodeValidation
		return resp
	}
	if input.ActorId == 0 {
		log.Warn().Msg("Actor ID empty")
		resp.Message = "Actor ID is mandatory"
		resp.ErrorCode = ErrorCodeValidation
		return resp
	}
	if input.Id == 0 {
		log.Warn().Msg("User ID empty")
		resp.Message = "User ID is mandatory"
		resp.ErrorCode = ErrorCodeValidation
		return resp
	}
	if !s.hasPermission(ctx, input.TraceId, input.ActorId, PermissionSuperUser) {
		resp.Message = "Unauthorized: only super user can delete users"
		resp.ErrorCode = ErrorCodeForbidden
		return resp
	}

	db, err := s.storage.BeginTx(ctx)
	if err != nil {
		log.Err(err).Str("traceId", input.TraceId).Msg("Failed to begin transaction")
		resp.Message = "Failed to delete user"
		resp.ErrorCode = ErrorCodeInternal
		return resp
	}
	defer db.Rollback()

	lockedUser, errType, err := db.LockUserById(ctx, input.Id)
	if errType == ErrTypeNotFound {
		log.Info().Str("traceId", input.TraceId).Int("id", input.Id).Msg("User not found; treating delete as successful no-op")
		resp.Success = true
		resp.Message = "User deleted successfully"
		return resp
	}
	if err != nil {
		log.Err(err).Str("traceId", input.TraceId).Msg("Failed to lock user")
		resp.Message = "Failed to delete user"
		resp.ErrorCode = ErrorCodeInternal
		return resp
	}

	avatarKey := ""
	if lockedUser.AvatarKey != nil {
		avatarKey = strings.TrimSpace(*lockedUser.AvatarKey)
	}

	if err := db.DeleteUser(ctx, input.Id); err != nil {
		log.Err(err).Str("traceId", input.TraceId).Msg("Failed to delete user")
		resp.Message = "Failed to delete user"
		resp.ErrorCode = ErrorCodeInternal
		return resp
	}

	if err := db.Commit(); err != nil {
		log.Err(err).Str("traceId", input.TraceId).Msg("Failed to commit")
		resp.Message = "Failed to delete user"
		resp.ErrorCode = ErrorCodeInternal
		return resp
	}

	// Cross-domain and object-storage cleanup happen best-effort after the
	// user row is deleted (no cross-domain FK by design).
	detachCtx := context.WithoutCancel(ctx)
	if s.permissionService != nil {
		roleOut := s.permissionService.RemoveAllUserRoles(detachCtx, &permission.RemoveAllUserRolesInput{
			TraceId: input.TraceId,
			UserID:  input.Id,
			ActorId: input.ActorId,
		})
		if roleOut == nil || !roleOut.Success {
			log.Warn().
				Str("traceId", input.TraceId).
				Int("userId", input.Id).
				Msg("failed to clean up user roles after user deletion")
		}
	}
	if avatarKey != "" && s.avatarCfg.Uploader != nil {
		if err := s.avatarCfg.Uploader.Delete(detachCtx, avatarKey); err != nil {
			log.Err(err).
				Str("traceId", input.TraceId).
				Int("userId", input.Id).
				Str("avatarKey", avatarKey).
				Msg("failed to delete avatar object after user deletion")
		}
	}

	log.Info().Str("traceId", input.TraceId).Int("id", input.Id).Msg("User deleted successfully")

	resp.Success = true
	resp.Message = "User deleted successfully"
	return resp
}

// AssignRole assigns a role to a target user.
// Only an actor holding super_user may do this. Bootstrap-only roles
// (super_user itself) are refused by the permission service (P0-13).
func (s *service) AssignRole(ctx context.Context, input *AssignRoleInput) *AssignRoleOutput {
	resp := &AssignRoleOutput{TraceId: input.TraceId}

	if input.TraceId == "" {
		log.Warn().Msg("TraceId empty")
		resp.Message = "TraceId is mandatory"
		resp.ErrorCode = ErrorCodeValidation
		return resp
	}
	if input.ActorId == 0 {
		log.Warn().Msg("Actor ID empty")
		resp.Message = "Actor ID is mandatory"
		resp.ErrorCode = ErrorCodeValidation
		return resp
	}
	if input.TargetUserId == 0 {
		log.Warn().Msg("Target user ID empty")
		resp.Message = "Target user ID is mandatory"
		resp.ErrorCode = ErrorCodeValidation
		return resp
	}
	if input.RoleName == "" {
		log.Warn().Msg("Role name empty")
		resp.Message = "Role name is mandatory"
		resp.ErrorCode = ErrorCodeValidation
		return resp
	}

	if !s.hasPermission(ctx, input.TraceId, input.ActorId, PermissionSuperUser) {
		resp.Message = "Unauthorized: only super user can grant permissions"
		resp.ErrorCode = ErrorCodeForbidden
		return resp
	}

	output := s.permissionService.AssignRole(ctx, &permission.AssignRoleInput{
		TraceId:  input.TraceId,
		UserID:   input.TargetUserId,
		RoleName: input.RoleName,
		ActorId:  input.ActorId,
	})
	if !output.Success {
		resp.Message = output.Message
		if output.ErrorCode == permission.ErrorCodeInternal {
			resp.ErrorCode = ErrorCodeInternal
		} else {
			resp.ErrorCode = ErrorCodeValidation
		}
		return resp
	}

	resp.Success = true
	resp.Message = "Role assigned successfully"
	return resp
}

// UnassignRole removes a role from a target user.
// Only an actor holding super_user may do this.
func (s *service) UnassignRole(ctx context.Context, input *UnassignRoleInput) *UnassignRoleOutput {
	resp := &UnassignRoleOutput{TraceId: input.TraceId}

	if input.TraceId == "" {
		log.Warn().Msg("TraceId empty")
		resp.Message = "TraceId is mandatory"
		resp.ErrorCode = ErrorCodeValidation
		return resp
	}
	if input.ActorId == 0 {
		log.Warn().Msg("Actor ID empty")
		resp.Message = "Actor ID is mandatory"
		resp.ErrorCode = ErrorCodeValidation
		return resp
	}
	if input.TargetUserId == 0 {
		log.Warn().Msg("Target user ID empty")
		resp.Message = "Target user ID is mandatory"
		resp.ErrorCode = ErrorCodeValidation
		return resp
	}
	if input.RoleName == "" {
		log.Warn().Msg("Role name empty")
		resp.Message = "Role name is mandatory"
		resp.ErrorCode = ErrorCodeValidation
		return resp
	}

	if !s.hasPermission(ctx, input.TraceId, input.ActorId, PermissionSuperUser) {
		resp.Message = "Unauthorized: only super user can revoke permissions"
		resp.ErrorCode = ErrorCodeForbidden
		return resp
	}

	output := s.permissionService.UnassignRole(ctx, &permission.UnassignRoleInput{
		TraceId:  input.TraceId,
		UserID:   input.TargetUserId,
		RoleName: input.RoleName,
		ActorId:  input.ActorId,
	})
	if !output.Success {
		resp.Message = output.Message
		if output.ErrorCode == permission.ErrorCodeInternal {
			resp.ErrorCode = ErrorCodeInternal
		} else {
			resp.ErrorCode = ErrorCodeValidation
		}
		return resp
	}

	resp.Success = true
	resp.Message = "Role unassigned successfully"
	return resp
}

// UpdateUserStatus sets a target user's status (admin). Only an actor holding
// the "<actorId>:super_user" permission may do this. Disabling or suspending
// the target also revokes all their active refresh tokens in the same
// transaction, so existing sessions die immediately. An actor cannot disable
// or suspend their own account.
func (s *service) UpdateUserStatus(ctx context.Context, input *UpdateUserStatusInput) *UpdateUserStatusOutput {
	resp := &UpdateUserStatusOutput{TraceId: input.TraceId}

	if input.TraceId == "" {
		log.Warn().Msg("TraceId empty")
		resp.Message = "TraceId is mandatory"
		resp.ErrorCode = ErrorCodeValidation
		return resp
	}
	if input.ActorId == 0 {
		log.Warn().Msg("Actor ID empty")
		resp.Message = "Actor ID is mandatory"
		resp.ErrorCode = ErrorCodeValidation
		return resp
	}
	if input.TargetUserId == 0 {
		log.Warn().Msg("Target user ID empty")
		resp.Message = "Target user ID is mandatory"
		resp.ErrorCode = ErrorCodeValidation
		return resp
	}
	if input.Status == "" {
		log.Warn().Msg("Status empty")
		resp.Message = "Status is mandatory"
		resp.ErrorCode = ErrorCodeValidation
		return resp
	}
	switch input.Status {
	case UserStatusActive, UserStatusDisabled, UserStatusSuspended:
		// known status
	default:
		log.Warn().Str("status", string(input.Status)).Msg("Unknown user status")
		resp.Message = "Invalid status"
		resp.ErrorCode = ErrorCodeValidation
		return resp
	}
	if input.ActorId == input.TargetUserId && input.Status != UserStatusActive {
		log.Warn().Int("actorId", input.ActorId).Msg("Actor attempted to disable own account")
		resp.Message = "Cannot disable your own account"
		resp.ErrorCode = ErrorCodeValidation
		return resp
	}

	if !s.hasPermission(ctx, input.TraceId, input.ActorId, PermissionSuperUser) {
		resp.Message = "Unauthorized: only super user can update user status"
		resp.ErrorCode = ErrorCodeForbidden
		return resp
	}

	db, err := s.storage.BeginTx(ctx)
	if err != nil {
		log.Err(err).Str("traceId", input.TraceId).Msg("Failed to begin transaction")
		resp.Message = "Failed to update user status"
		resp.ErrorCode = ErrorCodeInternal
		return resp
	}
	defer db.Rollback()

	_, errType, err := db.LockUserById(ctx, input.TargetUserId)
	if errType == ErrTypeNotFound {
		log.Info().Str("traceId", input.TraceId).Int("id", input.TargetUserId).Msg("User not found")
		resp.Message = "User not found"
		resp.ErrorCode = ErrorCodeNotFound
		return resp
	}
	if err != nil {
		log.Err(err).Str("traceId", input.TraceId).Msg("Failed to lock user")
		resp.Message = "Failed to update user status"
		resp.ErrorCode = ErrorCodeInternal
		return resp
	}

	if err := db.UpdateUserStatus(ctx, input.TargetUserId, input.Status); err != nil {
		log.Err(err).Str("traceId", input.TraceId).Msg("Failed to update user status")
		resp.Message = "Failed to update user status"
		resp.ErrorCode = ErrorCodeInternal
		return resp
	}

	// A non-active status must kill existing sessions immediately: revoke all
	// refresh tokens AND bump token_version so active access JWTs are rejected.
	if input.Status != UserStatusActive {
		if err := db.BumpUserTokenVersion(ctx, input.TargetUserId); err != nil {
			log.Err(err).Str("traceId", input.TraceId).Msg("Failed to bump user token version")
			resp.Message = "Failed to update user status"
			resp.ErrorCode = ErrorCodeInternal
			return resp
		}
		if err := db.RevokeAllUserRefreshTokens(ctx, input.TargetUserId); err != nil {
			log.Err(err).Str("traceId", input.TraceId).Msg("Failed to revoke refresh tokens")
			resp.Message = "Failed to update user status"
			resp.ErrorCode = ErrorCodeInternal
			return resp
		}
	}

	if err := db.Commit(); err != nil {
		log.Err(err).Str("traceId", input.TraceId).Msg("Failed to commit")
		resp.Message = "Failed to update user status"
		resp.ErrorCode = ErrorCodeInternal
		return resp
	}

	log.Info().
		Str("traceId", input.TraceId).
		Int("targetUserId", input.TargetUserId).
		Str("status", string(input.Status)).
		Msg("User status updated successfully")

	resp.Success = true
	resp.Message = "User status updated successfully"
	return resp
}

// AssignPermissionToRole adds a permission to a role's meaning. Only an
// actor holding super_user may do this; the permission module enforces the
// catalog and refuses to touch the super_user role.
func (s *service) AssignPermissionToRole(ctx context.Context, input *AssignPermissionToRoleInput) *AssignPermissionToRoleOutput {
	resp := &AssignPermissionToRoleOutput{TraceId: input.TraceId}

	if msg := s.validateRolePermissionInput(input.TraceId, input.ActorId, input.RoleName, input.Permission); msg != "" {
		log.Warn().Msg(msg)
		resp.Message = msg
		resp.ErrorCode = ErrorCodeValidation
		return resp
	}

	if !s.hasPermission(ctx, input.TraceId, input.ActorId, PermissionSuperUser) {
		resp.Message = "Unauthorized: only super user can manage role permissions"
		resp.ErrorCode = ErrorCodeForbidden
		return resp
	}

	output := s.permissionService.AssignPermissionToRole(ctx, &permission.AssignPermissionToRoleInput{
		TraceId:    input.TraceId,
		RoleName:   input.RoleName,
		Permission: input.Permission,
		ActorId:    input.ActorId,
	})
	if !output.Success {
		resp.Message = output.Message
		if output.ErrorCode == permission.ErrorCodeInternal {
			resp.ErrorCode = ErrorCodeInternal
		} else {
			resp.ErrorCode = ErrorCodeValidation
		}
		return resp
	}

	resp.Success = true
	resp.Message = output.Message
	return resp
}

// RemovePermissionFromRole removes a permission from a role's meaning.
// Same gating and rules as AssignPermissionToRole.
func (s *service) RemovePermissionFromRole(ctx context.Context, input *RemovePermissionFromRoleInput) *RemovePermissionFromRoleOutput {
	resp := &RemovePermissionFromRoleOutput{TraceId: input.TraceId}

	if msg := s.validateRolePermissionInput(input.TraceId, input.ActorId, input.RoleName, input.Permission); msg != "" {
		log.Warn().Msg(msg)
		resp.Message = msg
		resp.ErrorCode = ErrorCodeValidation
		return resp
	}

	if !s.hasPermission(ctx, input.TraceId, input.ActorId, PermissionSuperUser) {
		resp.Message = "Unauthorized: only super user can manage role permissions"
		resp.ErrorCode = ErrorCodeForbidden
		return resp
	}

	output := s.permissionService.RemovePermissionFromRole(ctx, &permission.RemovePermissionFromRoleInput{
		TraceId:    input.TraceId,
		RoleName:   input.RoleName,
		Permission: input.Permission,
		ActorId:    input.ActorId,
	})
	if !output.Success {
		resp.Message = output.Message
		if output.ErrorCode == permission.ErrorCodeInternal {
			resp.ErrorCode = ErrorCodeInternal
		} else {
			resp.ErrorCode = ErrorCodeValidation
		}
		return resp
	}

	resp.Success = true
	resp.Message = output.Message
	return resp
}

// validateRolePermissionInput returns the first validation error message for
// the role-permission management inputs, or "" when the input is valid.
func (s *service) validateRolePermissionInput(traceId string, actorId int, roleName string, perm string) string {
	if traceId == "" {
		return "TraceId is mandatory"
	}
	if actorId == 0 {
		return "Actor ID is mandatory"
	}
	if roleName == "" {
		return "Role name is mandatory"
	}
	if perm == "" {
		return "Permission is mandatory"
	}
	return ""
}

func mapPermissionErrorCode(code string) ErrorCode {
	if code == permission.ErrorCodeInternal {
		return ErrorCodeInternal
	}
	return ErrorCodeValidation
}

// ListRoles lists all RBAC roles and their assigned permissions (admin).
func (s *service) ListRoles(ctx context.Context, input *ListRolesInput) *ListRolesOutput {
	resp := &ListRolesOutput{TraceId: input.TraceId}
	if input.TraceId == "" {
		resp.Message = "TraceId is mandatory"
		resp.ErrorCode = ErrorCodeValidation
		return resp
	}
	if input.ActorId == 0 {
		resp.Message = "Actor ID is mandatory"
		resp.ErrorCode = ErrorCodeValidation
		return resp
	}
	if !s.hasPermission(ctx, input.TraceId, input.ActorId, PermissionSuperUser) {
		resp.Message = "Unauthorized: only super user can list roles"
		resp.ErrorCode = ErrorCodeForbidden
		return resp
	}
	if s.permissionService == nil {
		resp.Message = "Permission service is not configured"
		resp.ErrorCode = ErrorCodeInternal
		return resp
	}

	out := s.permissionService.ListRoles(ctx, &permission.ListRolesInput{TraceId: input.TraceId})
	if !out.Success {
		resp.Message = out.Message
		resp.ErrorCode = mapPermissionErrorCode(out.ErrorCode)
		return resp
	}

	resp.Success = true
	resp.Message = out.Message
	resp.Roles = out.Roles
	return resp
}

// ListPermissions lists all catalog-registered permissions (admin).
func (s *service) ListPermissions(ctx context.Context, input *ListPermissionsInput) *ListPermissionsOutput {
	resp := &ListPermissionsOutput{TraceId: input.TraceId}
	if input.TraceId == "" {
		resp.Message = "TraceId is mandatory"
		resp.ErrorCode = ErrorCodeValidation
		return resp
	}
	if input.ActorId == 0 {
		resp.Message = "Actor ID is mandatory"
		resp.ErrorCode = ErrorCodeValidation
		return resp
	}
	if !s.hasPermission(ctx, input.TraceId, input.ActorId, PermissionSuperUser) {
		resp.Message = "Unauthorized: only super user can list permissions"
		resp.ErrorCode = ErrorCodeForbidden
		return resp
	}
	if s.permissionService == nil {
		resp.Message = "Permission service is not configured"
		resp.ErrorCode = ErrorCodeInternal
		return resp
	}

	out := s.permissionService.ListPermissions(ctx, &permission.ListPermissionsInput{TraceId: input.TraceId})
	if !out.Success {
		resp.Message = out.Message
		resp.ErrorCode = mapPermissionErrorCode(out.ErrorCode)
		return resp
	}

	resp.Success = true
	resp.Message = out.Message
	resp.Permissions = out.Permissions
	return resp
}

// GetUserRoles returns the roles assigned to a target user (admin).
func (s *service) GetUserRoles(ctx context.Context, input *GetUserRolesInput) *GetUserRolesOutput {
	resp := &GetUserRolesOutput{TraceId: input.TraceId}
	if input.TraceId == "" {
		resp.Message = "TraceId is mandatory"
		resp.ErrorCode = ErrorCodeValidation
		return resp
	}
	if input.ActorId == 0 {
		resp.Message = "Actor ID is mandatory"
		resp.ErrorCode = ErrorCodeValidation
		return resp
	}
	if input.TargetUserId == 0 {
		resp.Message = "Target user ID is mandatory"
		resp.ErrorCode = ErrorCodeValidation
		return resp
	}
	if !s.hasPermission(ctx, input.TraceId, input.ActorId, PermissionSuperUser) {
		resp.Message = "Unauthorized: only super user can view user roles"
		resp.ErrorCode = ErrorCodeForbidden
		return resp
	}
	if s.permissionService == nil {
		resp.Message = "Permission service is not configured"
		resp.ErrorCode = ErrorCodeInternal
		return resp
	}

	db, err := s.storage.BeginTx(ctx)
	if err != nil {
		log.Err(err).Str("traceId", input.TraceId).Msg("Failed to begin transaction")
		resp.Message = "Failed to get user roles"
		resp.ErrorCode = ErrorCodeInternal
		return resp
	}
	defer db.Rollback()

	if _, err := db.GetUserById(ctx, input.TargetUserId); err != nil {
		log.Info().Str("traceId", input.TraceId).Int("targetUserId", input.TargetUserId).Msg("User not found")
		resp.Message = "User not found"
		resp.ErrorCode = ErrorCodeNotFound
		return resp
	}
	_ = db.Rollback()

	out := s.permissionService.GetUserRoles(ctx, &permission.GetUserRolesInput{
		TraceId: input.TraceId,
		UserID:  input.TargetUserId,
	})
	if !out.Success {
		resp.Message = out.Message
		resp.ErrorCode = mapPermissionErrorCode(out.ErrorCode)
		return resp
	}

	resp.Success = true
	resp.Message = out.Message
	resp.Roles = out.Roles
	return resp
}

// ListPermissionAudit lists paginated permission audit log entries (admin).
func (s *service) ListPermissionAudit(ctx context.Context, input *ListPermissionAuditInput) *ListPermissionAuditOutput {
	resp := &ListPermissionAuditOutput{TraceId: input.TraceId}
	if input.TraceId == "" {
		resp.Message = "TraceId is mandatory"
		resp.ErrorCode = ErrorCodeValidation
		return resp
	}
	if input.ActorId == 0 {
		resp.Message = "Actor ID is mandatory"
		resp.ErrorCode = ErrorCodeValidation
		return resp
	}
	if !s.hasPermission(ctx, input.TraceId, input.ActorId, PermissionSuperUser) {
		resp.Message = "Unauthorized: only super user can view permission audit"
		resp.ErrorCode = ErrorCodeForbidden
		return resp
	}
	if s.permissionService == nil {
		resp.Message = "Permission service is not configured"
		resp.ErrorCode = ErrorCodeInternal
		return resp
	}

	page, size := input.Page, input.Size
	if page < 1 {
		page = 1
	}
	if size < 1 {
		size = 20
	}
	if size > maxListPageSize {
		size = maxListPageSize
	}

	out := s.permissionService.ListPermissionAudit(ctx, &permission.ListPermissionAuditInput{
		TraceId:  input.TraceId,
		Page:     page,
		Size:     size,
		TargetId: input.TargetId,
		ActorId:  input.ActorRef,
	})
	if !out.Success {
		resp.Message = out.Message
		resp.ErrorCode = mapPermissionErrorCode(out.ErrorCode)
		return resp
	}

	resp.Success = true
	resp.Message = out.Message
	resp.Entries = out.Entries
	resp.Total = out.Total
	resp.Page = out.Page
	resp.Size = out.Size
	return resp
}
