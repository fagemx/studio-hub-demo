package auth

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/mail"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/redis/go-redis/v9"
	"golang.org/x/crypto/bcrypt"
	"gorm.io/gorm"

	"github.com/studio-hub/studio-hub/internal/realtime"
)

var (
	ErrInvalidInput       = errors.New("invalid input")
	ErrEmailExists        = errors.New("email already registered")
	ErrInvalidCredentials = errors.New("invalid email or password")
	ErrUnauthorized       = errors.New("unauthorized")
	ErrForbidden          = errors.New("forbidden")
	ErrTokenNotFound      = errors.New("token not found")
	ErrAuthUnavailable    = errors.New("authentication service unavailable")
)

const (
	webSessionTTL          = 7 * 24 * time.Hour
	bridgeMCPTTL           = 30 * 24 * time.Hour
	tokenCacheTTL          = 60 * time.Second
	lastUsedUpdateInterval = 5 * time.Minute
)

type Service struct {
	db         *gorm.DB
	redis      *redis.Client
	bcryptCost int
}

func NewService(gdb *gorm.DB) *Service {
	return &Service{db: gdb, bcryptCost: bcrypt.DefaultCost}
}

// WithBcryptCost overrides bcrypt cost (ONLY for tests via bcrypt.MinCost to speed up
// concurrent registration fixtures; production always uses bcrypt.DefaultCost).
func (s *Service) WithBcryptCost(cost int) *Service {
	if cost >= bcrypt.MinCost && cost <= bcrypt.MaxCost {
		s.bcryptCost = cost
	}
	return s
}

// WithRedis enables short-lived Redis token caching with atomic revocation fences.
// to avoid per-request PostgreSQL reads and last_used_at write amplification.
func (s *Service) WithRedis(rdb *redis.Client) *Service {
	s.redis = rdb
	return s
}

type cachedAuthToken struct {
	UserID        uuid.UUID `json:"user_id"`
	WorkspaceID   uuid.UUID `json:"workspace_id"`
	TokenID       uuid.UUID `json:"token_id"`
	TokenKind     string    `json:"token_kind"`
	CSRFToken     string    `json:"csrf_token"`
	SpendAllowed  bool      `json:"spend_allowed"`
	DailySpendCap int64     `json:"daily_spend_cap"`
	ExpiresAt     time.Time `json:"expires_at"`
}

func tokenCacheKey(tokenHash string) string {
	return "studio:auth:tok:" + tokenHash
}

type RegisterInput struct {
	Email         string
	Password      string
	DisplayName   string
	WorkspaceName string
}

type RegisterResult struct {
	User      User      `json:"user"`
	Workspace Workspace `json:"workspace"`
}

// Register atomically creates a user, their default personal workspace, membership,
// and an initialized zero-balance wallet.
func (s *Service) Register(ctx context.Context, in RegisterInput) (RegisterResult, error) {
	email, err := normalizeEmail(in.Email)
	if err != nil {
		return RegisterResult{}, fmt.Errorf("%w: %v", ErrInvalidInput, err)
	}
	if len(in.Password) < 8 {
		return RegisterResult{}, fmt.Errorf("%w: password must be at least 8 characters", ErrInvalidInput)
	}

	displayName := strings.TrimSpace(in.DisplayName)
	if displayName == "" {
		displayName = strings.Split(email, "@")[0]
	}
	wsName := strings.TrimSpace(in.WorkspaceName)
	if wsName == "" {
		wsName = displayName + "'s Studio"
	}

	cost := s.bcryptCost
	if cost < bcrypt.MinCost {
		cost = bcrypt.DefaultCost
	}
	hashBytes, err := bcrypt.GenerateFromPassword([]byte(in.Password), cost)
	if err != nil {
		return RegisterResult{}, fmt.Errorf("hash password: %w", err)
	}

	now := time.Now().UTC()
	user := User{
		ID:           uuid.New(),
		Email:        email,
		DisplayName:  displayName,
		PasswordHash: string(hashBytes),
		CreatedAt:    now,
		UpdatedAt:    now,
	}
	ws := Workspace{
		ID:             uuid.New(),
		OwnerUserID:    user.ID,
		Name:           wsName,
		PlanTier:       "free",
		DailyFreeQuota: 5,
		CreatedAt:      now,
		UpdatedAt:      now,
	}
	member := WorkspaceMember{
		WorkspaceID: ws.ID,
		UserID:      user.ID,
		Role:        "owner",
		CreatedAt:   now,
	}

	err = s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := tx.Create(&user).Error; err != nil {
			if isUniqueViolation(err) {
				return ErrEmailExists
			}
			return err
		}
		if err := tx.Create(&ws).Error; err != nil {
			return err
		}
		if err := tx.Create(&member).Error; err != nil {
			return err
		}
		if err := tx.Exec(
			"INSERT INTO wallets (workspace_id, available_credits, frozen_credits, updated_at) VALUES (?, 0, 0, ?)",
			ws.ID, now,
		).Error; err != nil {
			return err
		}
		return nil
	})
	if err != nil {
		return RegisterResult{}, err
	}

	return RegisterResult{User: user, Workspace: ws}, nil
}

type WebLoginResult struct {
	SessionToken string    `json:"-"`
	CSRFToken    string    `json:"csrf_token"`
	ExpiresAt    time.Time `json:"expires_at"`
	User         User      `json:"user"`
	Workspace    Workspace `json:"workspace"`
}

// LoginWeb authenticates email/password and issues a web_session token with CSRF protection.
func (s *Service) LoginWeb(ctx context.Context, emailRaw, password string) (WebLoginResult, error) {
	email, err := normalizeEmail(emailRaw)
	if err != nil || password == "" {
		return WebLoginResult{}, ErrInvalidCredentials
	}

	var user User
	if err := s.db.WithContext(ctx).Where("email = ?", email).First(&user).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return WebLoginResult{}, ErrInvalidCredentials
		}
		return WebLoginResult{}, err
	}

	if err := bcrypt.CompareHashAndPassword([]byte(user.PasswordHash), []byte(password)); err != nil {
		return WebLoginResult{}, ErrInvalidCredentials
	}

	var ws Workspace
	if err := s.db.WithContext(ctx).Where("owner_user_id = ?", user.ID).Order("created_at ASC").First(&ws).Error; err != nil {
		return WebLoginResult{}, fmt.Errorf("load workspace: %w", err)
	}

	rawToken, err := generateOpaqueToken("shs_")
	if err != nil {
		return WebLoginResult{}, err
	}
	csrfToken, err := generateOpaqueToken("csrf_")
	if err != nil {
		return WebLoginResult{}, err
	}

	now := time.Now().UTC()
	exp := now.Add(webSessionTTL)
	rec := AuthToken{
		ID:            uuid.New(),
		UserID:        user.ID,
		WorkspaceID:   ws.ID,
		TokenHash:     hashToken(rawToken),
		TokenKind:     TokenKindWebSession,
		Label:         "web-browser",
		CSRFToken:     csrfToken,
		SpendAllowed:  true,
		DailySpendCap: 0,
		ExpiresAt:     exp,
		CreatedAt:     now,
	}
	if err := s.db.WithContext(ctx).Create(&rec).Error; err != nil {
		return WebLoginResult{}, err
	}

	return WebLoginResult{
		SessionToken: rawToken,
		CSRFToken:    csrfToken,
		ExpiresAt:    exp,
		User:         user,
		Workspace:    ws,
	}, nil
}

type IssuedBridgeToken struct {
	TokenID      uuid.UUID `json:"token_id"`
	BearerToken  string    `json:"bearer_token"`
	TokenKind    string    `json:"token_kind"`
	Label        string    `json:"label"`
	SpendAllowed bool      `json:"spend_allowed"`
	ExpiresAt    time.Time `json:"expires_at"`
}

// IssueBridgeMCPToken mints a non-spending bridge_mcp token for studio-bridge / Codex / Claude Desktop.
// Only an authenticated web_session caller is allowed to mint bridge tokens.
func (s *Service) IssueBridgeMCPToken(ctx context.Context, caller Principal, label string) (IssuedBridgeToken, error) {
	if caller.TokenKind != TokenKindWebSession {
		return IssuedBridgeToken{}, fmt.Errorf("%w: only web_session can issue bridge_mcp tokens", ErrForbidden)
	}
	cleanLabel := strings.TrimSpace(label)
	if cleanLabel == "" {
		cleanLabel = "studio-bridge"
	}

	rawToken, err := generateOpaqueToken("shb_")
	if err != nil {
		return IssuedBridgeToken{}, err
	}

	now := time.Now().UTC()
	exp := now.Add(bridgeMCPTTL)
	rec := AuthToken{
		ID:            uuid.New(),
		UserID:        caller.UserID,
		WorkspaceID:   caller.WorkspaceID,
		TokenHash:     hashToken(rawToken),
		TokenKind:     TokenKindBridgeMCP,
		Label:         cleanLabel,
		CSRFToken:     "",
		SpendAllowed:  false, // Hard protocol & DB invariant: bridge_mcp can NEVER approve spend.
		DailySpendCap: 0,
		ExpiresAt:     exp,
		CreatedAt:     now,
	}
	if err := s.db.WithContext(ctx).Create(&rec).Error; err != nil {
		return IssuedBridgeToken{}, err
	}

	return IssuedBridgeToken{
		TokenID:      rec.ID,
		BearerToken:  rawToken,
		TokenKind:    rec.TokenKind,
		Label:        rec.Label,
		SpendAllowed: false,
		ExpiresAt:    rec.ExpiresAt,
	}, nil
}

// RevokeToken revokes an owned token and fences all stale Redis cache fills. Repeating
// an owned revocation is safe, including after an earlier Redis operation failed.
func (s *Service) RevokeToken(ctx context.Context, caller Principal, tokenID uuid.UUID) error {
	var rec AuthToken
	err := s.db.WithContext(ctx).
		Where("id = ? AND workspace_id = ?", tokenID, caller.WorkspaceID).
		First(&rec).Error
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return ErrTokenNotFound
		}
		return err
	}

	if rec.RevokedAt == nil {
		now := time.Now().UTC()
		res := s.db.WithContext(ctx).
			Model(&AuthToken{}).
			Where("id = ? AND workspace_id = ? AND revoked_at IS NULL", tokenID, caller.WorkspaceID).
			Update("revoked_at", now)
		if res.Error != nil {
			return res.Error
		}
	}
	publishErr := realtime.PublishTokenRevoked(ctx, s.redis, rec.ID)
	fenceErr := s.fenceRevokedToken(ctx, rec)
	if publishErr != nil {
		return errors.Join(fenceErr, fmt.Errorf("%w: %v", ErrAuthUnavailable, publishErr))
	}
	return fenceErr
}

// ValidatePrincipal bypasses cached auth after a streaming revocation listener
// has been registered, closing the authenticate-before-subscribe race.
func (s *Service) ValidatePrincipal(ctx context.Context, p Principal) error {
	if p.TokenID == uuid.Nil || p.WorkspaceID == uuid.Nil || p.UserID == uuid.Nil || p.ExpiresAt.IsZero() || !time.Now().Before(p.ExpiresAt) {
		return ErrUnauthorized
	}
	var token AuthToken
	err := s.db.WithContext(ctx).Select("id", "expires_at").
		Where("id = ? AND workspace_id = ? AND user_id = ? AND token_kind = ? AND revoked_at IS NULL AND expires_at > ?",
			p.TokenID, p.WorkspaceID, p.UserID, p.TokenKind, time.Now().UTC()).First(&token).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return ErrUnauthorized
	}
	if err != nil {
		return fmt.Errorf("%w: validate session: %v", ErrAuthUnavailable, err)
	}
	if p.ExpiresAt.After(token.ExpiresAt) {
		return ErrUnauthorized
	}
	return nil
}

// AuthenticateWebCookie resolves ONLY web_session tokens sent via cookie.
func (s *Service) AuthenticateWebCookie(ctx context.Context, rawToken string) (Principal, error) {
	return s.authenticate(ctx, rawToken, []string{TokenKindWebSession})
}

// AuthenticateBearer resolves ONLY bridge_mcp or api_key tokens sent via Authorization Bearer.
func (s *Service) AuthenticateBearer(ctx context.Context, rawToken string) (Principal, error) {
	return s.authenticate(ctx, rawToken, []string{TokenKindBridgeMCP, TokenKindAPIKey})
}

func (s *Service) authenticate(ctx context.Context, rawToken string, allowedKinds []string) (Principal, error) {
	rawToken = strings.TrimSpace(rawToken)
	if rawToken == "" {
		return Principal{}, ErrUnauthorized
	}

	tokHash := hashToken(rawToken)
	now := time.Now().UTC()

	// Fast path: Redis short-lived token cache (still enforces strict allowedKinds channel check).
	if s.redis != nil {
		rawJSON, err := s.readTokenCache(ctx, tokHash)
		if err != nil {
			return Principal{}, err
		}
		if len(rawJSON) > 0 {
			var cached cachedAuthToken
			if json.Unmarshal(rawJSON, &cached) == nil && time.Now().Before(cached.ExpiresAt) {
				if !kindAllowed(cached.TokenKind, allowedKinds) {
					return Principal{}, ErrUnauthorized
				}
				return Principal{
					UserID:        cached.UserID,
					WorkspaceID:   cached.WorkspaceID,
					TokenID:       cached.TokenID,
					TokenKind:     cached.TokenKind,
					CSRFToken:     cached.CSRFToken,
					SpendAllowed:  cached.SpendAllowed && cached.TokenKind != TokenKindBridgeMCP,
					DailySpendCap: cached.DailySpendCap,
					ExpiresAt:     cached.ExpiresAt,
				}, nil
			}
		}
	}

	var rec AuthToken
	err := s.db.WithContext(ctx).
		Where("token_hash = ? AND token_kind IN ? AND revoked_at IS NULL AND expires_at > ?", tokHash, allowedKinds, now).
		First(&rec).Error
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return Principal{}, ErrUnauthorized
		}
		return Principal{}, fmt.Errorf("%w: load session: %v", ErrAuthUnavailable, err)
	}
	if !time.Now().Before(rec.ExpiresAt) {
		return Principal{}, ErrUnauthorized
	}

	// Throttled last_used_at update (at most once every 5 minutes) to prevent PostgreSQL MVCC write amplification.
	if rec.LastUsedAt == nil || now.Sub(*rec.LastUsedAt) >= lastUsedUpdateInterval {
		_ = s.db.WithContext(ctx).Model(&AuthToken{}).Where("id = ?", rec.ID).Update("last_used_at", now).Error
	}

	if err := s.fillTokenCache(ctx, rec); err != nil {
		return Principal{}, err
	}

	return Principal{
		UserID:        rec.UserID,
		WorkspaceID:   rec.WorkspaceID,
		TokenID:       rec.ID,
		TokenKind:     rec.TokenKind,
		CSRFToken:     rec.CSRFToken,
		SpendAllowed:  rec.SpendAllowed && rec.TokenKind != TokenKindBridgeMCP,
		DailySpendCap: rec.DailySpendCap,
		ExpiresAt:     rec.ExpiresAt,
	}, nil
}

func kindAllowed(kind string, allowed []string) bool {
	for _, a := range allowed {
		if kind == a {
			return true
		}
	}
	return false
}

type AuditInput struct {
	WorkspaceID *uuid.UUID
	UserID      *uuid.UUID
	TokenID     *uuid.UUID
	TokenKind   string
	Action      string
	Outcome     string
	HTTPStatus  int
	RemoteIP    string
	Detail      map[string]any
}

// RecordAudit writes an immutable security/governance audit record.
func (s *Service) RecordAudit(ctx context.Context, in AuditInput) error {
	detailBytes := []byte("{}")
	if in.Detail != nil {
		if b, err := json.Marshal(in.Detail); err == nil {
			detailBytes = b
		}
	}
	ev := AuditEvent{
		ID:          uuid.New(),
		WorkspaceID: in.WorkspaceID,
		UserID:      in.UserID,
		TokenID:     in.TokenID,
		TokenKind:   in.TokenKind,
		Action:      in.Action,
		Outcome:     in.Outcome,
		HTTPStatus:  in.HTTPStatus,
		RemoteIP:    in.RemoteIP,
		DetailJSON:  string(detailBytes),
		CreatedAt:   time.Now().UTC(),
	}
	return s.db.WithContext(ctx).Create(&ev).Error
}

func normalizeEmail(raw string) (string, error) {
	trimmed := strings.ToLower(strings.TrimSpace(raw))
	if trimmed == "" {
		return "", errors.New("email is required")
	}
	addr, err := mail.ParseAddress(trimmed)
	if err != nil || strings.ToLower(addr.Address) != trimmed {
		return "", errors.New("invalid email format")
	}
	return trimmed, nil
}

func generateOpaqueToken(prefix string) (string, error) {
	buf := make([]byte, 32)
	if _, err := rand.Read(buf); err != nil {
		return "", fmt.Errorf("generate random token: %w", err)
	}
	return prefix + base64.RawURLEncoding.EncodeToString(buf), nil
}

func hashToken(raw string) string {
	sum := sha256.Sum256([]byte(raw))
	return hex.EncodeToString(sum[:])
}

func isUniqueViolation(err error) bool {
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		return pgErr.Code == "23505"
	}
	return strings.Contains(err.Error(), "duplicate key value")
}
