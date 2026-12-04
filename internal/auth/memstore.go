package auth

import (
	"bytes"
	"context"
	"encoding/hex"
	"slices"
	"sort"
	"sync"
	"time"

	"steam.cubus.sh/internal/models"
)

// MemoryStore is a concurrency-safe in-memory Store mirroring PostgreSQL transaction semantics for tests.
type MemoryStore struct {
	mu               sync.Mutex
	users            map[string]models.User
	sessions         map[string]models.UserSession
	clients          map[string]models.OAuthClient
	authCodes        map[string]models.OAuthAuthCode
	replayedFamilies map[string]bool
	tokens           map[string]models.OAuthToken
}

func NewMemoryStore() *MemoryStore {
	return &MemoryStore{
		users:            make(map[string]models.User),
		sessions:         make(map[string]models.UserSession),
		clients:          make(map[string]models.OAuthClient),
		authCodes:        make(map[string]models.OAuthAuthCode),
		replayedFamilies: make(map[string]bool),
		tokens:           make(map[string]models.OAuthToken),
	}
}

func (m *MemoryStore) CreateUser(_ context.Context, username, passwordHash, status string) (models.User, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, existing := range m.users {
		if existing.Username == username {
			return models.User{}, models.ErrConflict
		}
	}
	id, err := models.NewUUIDv4()
	if err != nil {
		return models.User{}, err
	}
	now := time.Now().UTC()
	u := models.User{
		ID:           id,
		Username:     username,
		PasswordHash: passwordHash,
		Status:       status,
		CreatedAt:    now,
		UpdatedAt:    now,
	}
	m.users[u.ID] = u
	return u, nil
}

func (m *MemoryStore) GetUserByUsername(_ context.Context, username string) (models.User, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, u := range m.users {
		if u.Username == username {
			return u, nil
		}
	}
	return models.User{}, models.ErrNotFound
}

func (m *MemoryStore) GetUserByID(_ context.Context, id string) (models.User, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	canon, ok := models.ParseCanonicalUUID(id)
	if !ok {
		return models.User{}, models.ErrNotFound
	}
	u, exists := m.users[canon]
	if !exists {
		return models.User{}, models.ErrNotFound
	}
	return u, nil
}

func (m *MemoryStore) ListUsers(_ context.Context, statusFilter string) ([]models.User, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]models.User, 0, len(m.users))
	for _, u := range m.users {
		if statusFilter != "" && u.Status != statusFilter {
			continue
		}
		uCopy := u
		uCopy.PasswordHash = ""
		out = append(out, uCopy)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].CreatedAt.Before(out[j].CreatedAt) })
	return out, nil
}

func (m *MemoryStore) ApproveUser(_ context.Context, id string) (models.User, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	canon, ok := models.ParseCanonicalUUID(id)
	if !ok {
		return models.User{}, models.ErrNotFound
	}
	u, exists := m.users[canon]
	if !exists {
		return models.User{}, models.ErrNotFound
	}
	u.Status = models.UserStatusActive
	u.UpdatedAt = time.Now().UTC()
	m.users[canon] = u
	uCopy := u
	uCopy.PasswordHash = ""
	return uCopy, nil
}

func (m *MemoryStore) DenyUser(_ context.Context, id string) (models.User, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	canon, ok := models.ParseCanonicalUUID(id)
	if !ok {
		return models.User{}, models.ErrNotFound
	}
	u, exists := m.users[canon]
	if !exists {
		return models.User{}, models.ErrNotFound
	}
	now := time.Now().UTC()
	u.Status = models.UserStatusDenied
	u.UpdatedAt = now
	m.users[canon] = u

	for k, s := range m.sessions {
		if s.UserID == canon {
			delete(m.sessions, k)
		}
	}
	for k, t := range m.tokens {
		if t.UserID == canon && t.RevokedAt == nil {
			rev := now
			t.RevokedAt = &rev
			m.tokens[k] = t
		}
	}
	for k, c := range m.authCodes {
		if c.UserID == canon && c.UsedAt == nil {
			delete(m.authCodes, k)
		}
	}
	uCopy := u
	uCopy.PasswordHash = ""
	return uCopy, nil
}

func (m *MemoryStore) CreateUserSession(_ context.Context, sess models.UserSession) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	u, ok := m.users[sess.UserID]
	if !ok || u.Status != models.UserStatusActive {
		return models.ErrUserInactive
	}
	sess.CreatedAt = time.Now().UTC()
	sess.TokenHash = slices.Clone(sess.TokenHash)
	m.sessions[hex.EncodeToString(sess.TokenHash)] = sess
	return nil
}

func (m *MemoryStore) GetUserSession(_ context.Context, tokenHash []byte) (models.UserSession, models.User, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	sess, ok := m.sessions[hex.EncodeToString(tokenHash)]
	if !ok || !sess.ExpiresAt.After(time.Now()) {
		return models.UserSession{}, models.User{}, models.ErrNotFound
	}
	u, ok := m.users[sess.UserID]
	if !ok {
		return models.UserSession{}, models.User{}, models.ErrNotFound
	}
	return sess, u, nil
}

func (m *MemoryStore) DeleteUserSession(_ context.Context, tokenHash []byte) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.sessions, hex.EncodeToString(tokenHash))
	return nil
}

func (m *MemoryStore) CreateOAuthClient(_ context.Context, c models.OAuthClient) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	c.CreatedAt = time.Now().UTC()
	c.RedirectURIs = slices.Clone(c.RedirectURIs)
	c.GrantTypes = slices.Clone(c.GrantTypes)
	c.ResponseTypes = slices.Clone(c.ResponseTypes)
	m.clients[c.ClientID] = c
	return nil
}

func (m *MemoryStore) GetOAuthClient(_ context.Context, clientID string) (models.OAuthClient, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	c, ok := m.clients[clientID]
	if !ok {
		return models.OAuthClient{}, models.ErrNotFound
	}
	c.RedirectURIs = slices.Clone(c.RedirectURIs)
	c.GrantTypes = slices.Clone(c.GrantTypes)
	c.ResponseTypes = slices.Clone(c.ResponseTypes)
	return c, nil
}

func (m *MemoryStore) TouchOAuthClient(_ context.Context, clientID string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if c, ok := m.clients[clientID]; ok {
		now := time.Now().UTC()
		c.LastUsedAt = &now
		m.clients[clientID] = c
	}
	return nil
}

func (m *MemoryStore) CreateOAuthAuthCode(_ context.Context, code models.OAuthAuthCode) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	code.CodeHash = slices.Clone(code.CodeHash)
	if code.CodeChallengeMethod == "" {
		code.CodeChallengeMethod = "S256"
	}
	code.CreatedAt = time.Now().UTC()
	m.authCodes[hex.EncodeToString(code.CodeHash)] = code
	return nil
}

func (m *MemoryStore) ConsumeOAuthAuthCode(_ context.Context, codeHash []byte) (models.OAuthAuthCode, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	key := hex.EncodeToString(codeHash)
	c, ok := m.authCodes[key]
	if !ok {
		return models.OAuthAuthCode{}, models.ErrNotFound
	}
	now := time.Now().UTC()
	if c.UsedAt != nil {
		if c.ReplayedAt == nil {
			rep := now
			c.ReplayedAt = &rep
			m.authCodes[key] = c
		}
		m.replayedFamilies[c.FamilyID] = true
		for tk, tok := range m.tokens {
			if tok.FamilyID == c.FamilyID && tok.RevokedAt == nil {
				rev := now
				tok.RevokedAt = &rev
				m.tokens[tk] = tok
			}
		}
		return models.OAuthAuthCode{}, models.ErrCodeReplayed
	}
	if !c.ExpiresAt.After(now) {
		return models.OAuthAuthCode{}, models.ErrNotFound
	}
	used := now
	c.UsedAt = &used
	m.authCodes[key] = c
	return c, nil
}

func (m *MemoryStore) CreateOAuthToken(_ context.Context, tok models.OAuthToken) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	u, ok := m.users[tok.UserID]
	if !ok || u.Status != models.UserStatusActive {
		return models.ErrUserInactive
	}
	if m.replayedFamilies[tok.FamilyID] {
		return models.ErrCodeReplayed
	}
	id, err := models.NewUUIDv4()
	if err != nil {
		return err
	}
	tok.ID = id
	tok.CreatedAt = time.Now().UTC()
	tok.AccessTokenHash = slices.Clone(tok.AccessTokenHash)
	if len(tok.RefreshTokenHash) > 0 {
		tok.RefreshTokenHash = slices.Clone(tok.RefreshTokenHash)
	} else {
		tok.RefreshTokenHash = nil
	}
	m.tokens[tok.ID] = tok
	return nil
}

func (m *MemoryStore) GetActiveAccessToken(_ context.Context, accessTokenHash []byte) (models.OAuthToken, models.User, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	now := time.Now()
	for _, tok := range m.tokens {
		if bytes.Equal(tok.AccessTokenHash, accessTokenHash) && tok.RevokedAt == nil && tok.AccessExpiresAt.After(now) {
			u, ok := m.users[tok.UserID]
			if !ok {
				return models.OAuthToken{}, models.User{}, models.ErrNotFound
			}
			return tok, u, nil
		}
	}
	return models.OAuthToken{}, models.User{}, models.ErrNotFound
}

func (m *MemoryStore) RotateRefreshToken(_ context.Context, refreshHash []byte, clientID string, next models.OAuthToken) (models.OAuthToken, models.User, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	now := time.Now().UTC()
	var (
		foundKey string
		old      models.OAuthToken
		found    bool
	)
	for k, tok := range m.tokens {
		if len(tok.RefreshTokenHash) > 0 && bytes.Equal(tok.RefreshTokenHash, refreshHash) {
			foundKey = k
			old = tok
			found = true
			break
		}
	}
	if !found {
		return models.OAuthToken{}, models.User{}, models.ErrNotFound
	}
	if old.RotatedAt != nil {
		for k, tok := range m.tokens {
			if tok.FamilyID == old.FamilyID && tok.RevokedAt == nil {
				rev := now
				tok.RevokedAt = &rev
				m.tokens[k] = tok
			}
		}
		return models.OAuthToken{}, models.User{}, models.ErrTokenReused
	}
	if old.ClientID != clientID || old.RevokedAt != nil || old.RefreshExpiresAt == nil || !old.RefreshExpiresAt.After(now) {
		return models.OAuthToken{}, models.User{}, models.ErrNotFound
	}
	u, ok := m.users[old.UserID]
	if !ok || u.Status != models.UserStatusActive {
		return models.OAuthToken{}, models.User{}, models.ErrUserInactive
	}
	next.FamilyID = old.FamilyID
	next.ClientID = old.ClientID
	next.UserID = old.UserID
	if next.Scope == "" {
		next.Scope = old.Scope
	} else if !models.IsScopeSubset(next.Scope, old.Scope) {
		return models.OAuthToken{}, models.User{}, models.ErrScopeEscalation
	}
	if next.Resource == "" {
		next.Resource = old.Resource
	} else if next.Resource != old.Resource {
		return models.OAuthToken{}, models.User{}, models.ErrConflict
	}

	rot := now
	rev := now
	old.RotatedAt = &rot
	old.RevokedAt = &rev
	m.tokens[foundKey] = old

	id, err := models.NewUUIDv4()
	if err != nil {
		return models.OAuthToken{}, models.User{}, err
	}
	next.ID = id
	next.CreatedAt = now
	next.AccessTokenHash = slices.Clone(next.AccessTokenHash)
	next.RefreshTokenHash = slices.Clone(next.RefreshTokenHash)
	m.tokens[next.ID] = next
	return next, u, nil
}

func (m *MemoryStore) RevokeOAuthToken(_ context.Context, tokenHash []byte, clientID string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	now := time.Now().UTC()
	for k, tok := range m.tokens {
		if tok.ClientID == clientID && tok.RevokedAt == nil &&
			(bytes.Equal(tok.AccessTokenHash, tokenHash) || (len(tok.RefreshTokenHash) > 0 && bytes.Equal(tok.RefreshTokenHash, tokenHash))) {
			rev := now
			tok.RevokedAt = &rev
			m.tokens[k] = tok
		}
	}
	return nil
}

func (m *MemoryStore) ReapExpiredAuth(_ context.Context) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	now := time.Now()
	for k, s := range m.sessions {
		if s.ExpiresAt.Before(now) {
			delete(m.sessions, k)
		}
	}
	for k, c := range m.authCodes {
		if c.ExpiresAt.Before(now.Add(-time.Hour)) {
			delete(m.authCodes, k)
		}
	}
	for k, t := range m.tokens {
		if (t.RefreshExpiresAt != nil && t.RefreshExpiresAt.Before(now)) || (t.RefreshExpiresAt == nil && t.AccessExpiresAt.Before(now)) {
			delete(m.tokens, k)
		}
	}
	return nil
}
