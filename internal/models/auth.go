package models

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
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
// PasswordHash is intentionally omitted from JSON serialization.
type User struct {
	ID           string    `json:"id"`
	Username     string    `json:"username"`
	PasswordHash string    `json:"-"`
	Status       string    `json:"status"`
	CreatedAt    time.Time `json:"created_at"`
	UpdatedAt    time.Time `json:"updated_at"`
}

// UserSession represents a browser login session stored in user_sessions.
type UserSession struct {
	TokenHash []byte
	UserID    string
	CSRFToken string
	ExpiresAt time.Time
	CreatedAt time.Time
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
	CodeHash            []byte
	FamilyID            string
	ClientID            string
	UserID              string
	RedirectURI         string
	Scope               string
	Resource            string
	CodeChallenge       string
	CodeChallengeMethod string
	ExpiresAt           time.Time
	UsedAt              *time.Time
	ReplayedAt          *time.Time
	CreatedAt           time.Time
}

// OAuthToken represents an OAuth 2.1 access/refresh token pair belonging to a rotation family.
type OAuthToken struct {
	ID               string
	FamilyID         string
	AccessTokenHash  []byte
	RefreshTokenHash []byte
	ClientID         string
	UserID           string
	Scope            string
	Resource         string
	AccessExpiresAt  time.Time
	RefreshExpiresAt *time.Time
	RotatedAt        *time.Time
	RevokedAt        *time.Time
	CreatedAt        time.Time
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
