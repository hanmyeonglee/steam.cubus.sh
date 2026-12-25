package models

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"slices"
	"strings"
	"time"
)

const (
	UserStatusPending = "pending"
	UserStatusActive  = "active"
	UserStatusDenied  = "denied"
)

var (
	ErrNotFound        = errors.New("not found")
	ErrConflict        = errors.New("conflict")
	ErrCodeReplayed    = errors.New("authorization code already used")
	ErrTokenReused     = errors.New("refresh token reuse detected")
	ErrUserInactive    = errors.New("user account is not active")
	ErrScopeEscalation = errors.New("requested scope exceeds original grant")
)

var (
	usernamePattern = regexp.MustCompile(`^[a-z0-9._-]{3,64}$`)
	uuidPattern     = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)
)

// User represents an independent steam.cubus.sh MCP/OAuth user account.
// PasswordHash is intentionally omitted from JSON serialization and logs.
type User struct {
	ID           string    `json:"id"`
	Username     string    `json:"username"`
	PasswordHash string    `json:"-"`
	Status       string    `json:"status"`
	CreatedAt    time.Time `json:"created_at"`
	UpdatedAt    time.Time `json:"updated_at"`
}

func (u User) String() string {
	return fmt.Sprintf("User{ID=%q Username=%q Status=%q PasswordHash=%s}", u.ID, u.Username, u.Status, redactString(u.PasswordHash))
}

func (u User) GoString() string { return u.String() }

func (u User) LogValue() slog.Value {
	return slog.GroupValue(
		slog.String("id", u.ID),
		slog.String("username", u.Username),
		slog.String("status", u.Status),
		slog.String("password_hash", redactString(u.PasswordHash)),
	)
}

// UserSession represents a browser login session stored in user_sessions.
type UserSession struct {
	TokenHash []byte    `json:"-"`
	UserID    string    `json:"user_id"`
	CSRFToken string    `json:"-"`
	ExpiresAt time.Time `json:"expires_at"`
	CreatedAt time.Time `json:"created_at"`
}

func (s UserSession) String() string {
	return fmt.Sprintf("UserSession{UserID=%q TokenHash=%s CSRFToken=%s ExpiresAt=%s}", s.UserID, redactBytes(s.TokenHash), redactString(s.CSRFToken), s.ExpiresAt.Format(time.RFC3339))
}

func (s UserSession) GoString() string { return s.String() }

func (s UserSession) LogValue() slog.Value {
	return slog.GroupValue(
		slog.String("user_id", s.UserID),
		slog.String("token_hash", redactBytes(s.TokenHash)),
		slog.String("csrf_token", redactString(s.CSRFToken)),
		slog.Time("expires_at", s.ExpiresAt),
	)
}

// OAuthClient represents a dynamically registered RFC 7591 OAuth 2.1 client.
type OAuthClient struct {
	ClientID                string
	ClientName              string
	RedirectURIs            []string
	GrantTypes              []string
	ResponseTypes           []string
	TokenEndpointAuthMethod string
	CreatedAt               time.Time
	LastUsedAt              *time.Time
}

// OAuthAuthCode represents a single-use PKCE authorization code.
type OAuthAuthCode struct {
	CodeHash            []byte     `json:"-"`
	FamilyID            string     `json:"family_id"`
	ClientID            string     `json:"client_id"`
	UserID              string     `json:"user_id"`
	RedirectURI         string     `json:"redirect_uri"`
	Scope               string     `json:"scope"`
	Resource            string     `json:"resource"`
	CodeChallenge       string     `json:"code_challenge"`
	CodeChallengeMethod string     `json:"code_challenge_method"`
	ExpiresAt           time.Time  `json:"expires_at"`
	UsedAt              *time.Time `json:"used_at,omitempty"`
	ReplayedAt          *time.Time `json:"replayed_at,omitempty"`
	CreatedAt           time.Time  `json:"created_at"`
}

func (c OAuthAuthCode) String() string {
	return fmt.Sprintf("OAuthAuthCode{FamilyID=%q ClientID=%q UserID=%q CodeHash=%s}", c.FamilyID, c.ClientID, c.UserID, redactBytes(c.CodeHash))
}

func (c OAuthAuthCode) GoString() string { return c.String() }

func (c OAuthAuthCode) LogValue() slog.Value {
	return slog.GroupValue(
		slog.String("family_id", c.FamilyID),
		slog.String("client_id", c.ClientID),
		slog.String("user_id", c.UserID),
		slog.String("code_hash", redactBytes(c.CodeHash)),
	)
}

// OAuthToken represents an OAuth 2.1 access/refresh token pair belonging to a rotation family.
type OAuthToken struct {
	ID               string     `json:"id"`
	FamilyID         string     `json:"family_id"`
	AccessTokenHash  []byte     `json:"-"`
	RefreshTokenHash []byte     `json:"-"`
	ClientID         string     `json:"client_id"`
	UserID           string     `json:"user_id"`
	Scope            string     `json:"scope"`
	Resource         string     `json:"resource"`
	AccessExpiresAt  time.Time  `json:"access_expires_at"`
	RefreshExpiresAt *time.Time `json:"refresh_expires_at,omitempty"`
	RotatedAt        *time.Time `json:"rotated_at,omitempty"`
	RevokedAt        *time.Time `json:"revoked_at,omitempty"`
	CreatedAt        time.Time  `json:"created_at"`
}

func (t OAuthToken) String() string {
	return fmt.Sprintf("OAuthToken{ID=%q FamilyID=%q ClientID=%q UserID=%q AccessTokenHash=%s RefreshTokenHash=%s}", t.ID, t.FamilyID, t.ClientID, t.UserID, redactBytes(t.AccessTokenHash), redactBytes(t.RefreshTokenHash))
}

func (t OAuthToken) GoString() string { return t.String() }

func (t OAuthToken) LogValue() slog.Value {
	return slog.GroupValue(
		slog.String("id", t.ID),
		slog.String("family_id", t.FamilyID),
		slog.String("client_id", t.ClientID),
		slog.String("user_id", t.UserID),
		slog.String("access_token_hash", redactBytes(t.AccessTokenHash)),
		slog.String("refresh_token_hash", redactBytes(t.RefreshTokenHash)),
	)
}

func redactString(v string) string {
	if v == "" {
		return "<unset>"
	}
	return "[redacted]"
}

func redactBytes(v []byte) string {
	if len(v) == 0 {
		return "<unset>"
	}
	return "[redacted]"
}

// NormalizeUsername trims, lowercases, and validates an account username.
func NormalizeUsername(raw string) (string, error) {
	u := strings.ToLower(strings.TrimSpace(raw))
	if !usernamePattern.MatchString(u) {
		return "", fmt.Errorf("invalid username %q (must match ^[a-z0-9._-]{3,64}$)", raw)
	}
	return u, nil
}

// NewUUIDv4 generates a cryptographically random RFC 4122 version 4 UUID string.
func NewUUIDv4() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	var out [36]byte
	hex.Encode(out[0:8], b[0:4])
	out[8] = '-'
	hex.Encode(out[9:13], b[4:6])
	out[13] = '-'
	hex.Encode(out[14:18], b[6:8])
	out[18] = '-'
	hex.Encode(out[19:23], b[8:10])
	out[23] = '-'
	hex.Encode(out[24:36], b[10:16])
	return string(out[:]), nil
}

// ParseCanonicalUUID validates and lowercases a canonical 36-char UUID string.
func ParseCanonicalUUID(raw string) (string, bool) {
	s := strings.ToLower(strings.TrimSpace(raw))
	if !uuidPattern.MatchString(s) {
		return "", false
	}
	return s, true
}

// IsScopeSubset reports whether every space-delimited scope in requested is present in granted.
func IsScopeSubset(requested, granted string) bool {
	grantedFields := strings.Fields(granted)
	for _, s := range strings.Fields(requested) {
		if !slices.Contains(grantedFields, s) {
			return false
		}
	}
	return true
}
