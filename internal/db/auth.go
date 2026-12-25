package db

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"steam.cubus.sh/internal/models"
)

const (
	sqlGetUserSession = `
		SELECT s.token_hash, s.user_id::text, s.csrf_token, s.expires_at, s.created_at,
		       u.id::text, u.username, u.status, u.created_at, u.updated_at
		FROM user_sessions s
		JOIN users u ON u.id = s.user_id
		WHERE s.token_hash = $1 AND s.expires_at > NOW()
	`
	sqlGetActiveAccessToken = `
		SELECT t.id::text, t.family_id::text, t.access_token_hash, t.refresh_token_hash, t.client_id, t.user_id::text,
		       t.scope, t.resource, t.access_expires_at, t.refresh_expires_at, t.rotated_at, t.revoked_at, t.created_at,
		       u.id::text, u.username, u.status, u.created_at, u.updated_at
		FROM oauth_tokens t
		JOIN users u ON u.id = t.user_id
		WHERE t.access_token_hash = $1 AND t.revoked_at IS NULL AND t.access_expires_at > NOW()
	`
	sqlRotateLookupOwner = `
		SELECT user_id::text
		FROM oauth_tokens
		WHERE refresh_token_hash = $1
	`
	sqlRotateLockUser = `
		SELECT id::text, username, status, created_at, updated_at
		FROM users
		WHERE id = $1::uuid
		FOR SHARE
	`
	sqlRotateConsumeToken = `
		UPDATE oauth_tokens
		SET rotated_at = NOW(), revoked_at = NOW()
		WHERE refresh_token_hash = $1 AND client_id = $2 AND revoked_at IS NULL AND refresh_expires_at IS NOT NULL AND refresh_expires_at > NOW()
		RETURNING id::text, family_id::text, client_id, user_id::text, scope, resource
	`
)

func isUniqueViolation(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == "23505"
}

// CreateUser inserts a new user record. Returns models.ErrConflict on duplicate username.
func (d *Database) CreateUser(ctx context.Context, username, passwordHash, status string) (models.User, error) {
	var u models.User
	err := d.QueryRow(ctx, `
		INSERT INTO users (username, password_hash, status)
		VALUES ($1, $2, $3)
		RETURNING id::text, username, password_hash, status, created_at, updated_at
	`, username, passwordHash, status).Scan(&u.ID, &u.Username, &u.PasswordHash, &u.Status, &u.CreatedAt, &u.UpdatedAt)
	if isUniqueViolation(err) {
		return models.User{}, models.ErrConflict
	}
	return u, err
}

// GetUserByUsername fetches a user by normalized username.
func (d *Database) GetUserByUsername(ctx context.Context, username string) (models.User, error) {
	var u models.User
	err := d.QueryRow(ctx, `
		SELECT id::text, username, password_hash, status, created_at, updated_at
		FROM users
		WHERE username = $1
	`, username).Scan(&u.ID, &u.Username, &u.PasswordHash, &u.Status, &u.CreatedAt, &u.UpdatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return models.User{}, models.ErrNotFound
	}
	return u, err
}

// GetUserByID fetches a user by UUID.
func (d *Database) GetUserByID(ctx context.Context, id string) (models.User, error) {
	canonID, ok := models.ParseCanonicalUUID(id)
	if !ok {
		return models.User{}, models.ErrNotFound
	}
	var u models.User
	err := d.QueryRow(ctx, `
		SELECT id::text, username, password_hash, status, created_at, updated_at
		FROM users
		WHERE id = $1::uuid
	`, canonID).Scan(&u.ID, &u.Username, &u.PasswordHash, &u.Status, &u.CreatedAt, &u.UpdatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return models.User{}, models.ErrNotFound
	}
	return u, err
}

// ListUsers returns all users (optionally filtered by status), ordered by creation time.
func (d *Database) ListUsers(ctx context.Context, statusFilter string) ([]models.User, error) {
	var (
		rows pgx.Rows
		err  error
	)
	if statusFilter != "" {
		rows, err = d.Query(ctx, `
			SELECT id::text, username, status, created_at, updated_at
			FROM users
			WHERE status = $1
			ORDER BY created_at ASC
		`, statusFilter)
	} else {
		rows, err = d.Query(ctx, `
			SELECT id::text, username, status, created_at, updated_at
			FROM users
			ORDER BY created_at ASC
		`)
	}
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := make([]models.User, 0)
	for rows.Next() {
		var u models.User
		if err := rows.Scan(&u.ID, &u.Username, &u.Status, &u.CreatedAt, &u.UpdatedAt); err != nil {
			return nil, err
		}
		out = append(out, u)
	}
	return out, rows.Err()
}

// ApproveUser marks a user active (approved) so they can sign in and authorize MCP clients.
func (d *Database) ApproveUser(ctx context.Context, id string) (models.User, error) {
	canonID, ok := models.ParseCanonicalUUID(id)
	if !ok {
		return models.User{}, models.ErrNotFound
	}
	var u models.User
	err := d.QueryRow(ctx, `
		UPDATE users
		SET status = 'active', updated_at = NOW()
		WHERE id = $1::uuid
		RETURNING id::text, username, status, created_at, updated_at
	`, canonID).Scan(&u.ID, &u.Username, &u.Status, &u.CreatedAt, &u.UpdatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return models.User{}, models.ErrNotFound
	}
	return u, err
}

// DenyUser marks a user denied and atomically revokes all active sessions, OAuth tokens, and unused auth codes.
func (d *Database) DenyUser(ctx context.Context, id string) (models.User, error) {
	canonID, ok := models.ParseCanonicalUUID(id)
	if !ok {
		return models.User{}, models.ErrNotFound
	}
	tx, err := d.Begin(ctx)
	if err != nil {
		return models.User{}, err
	}
	defer RollbackTx(ctx, tx)

	var u models.User
	err = tx.QueryRow(ctx, `
		UPDATE users
		SET status = 'denied', updated_at = NOW()
		WHERE id = $1::uuid
		RETURNING id::text, username, status, created_at, updated_at
	`, canonID).Scan(&u.ID, &u.Username, &u.Status, &u.CreatedAt, &u.UpdatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return models.User{}, models.ErrNotFound
	}
	if err != nil {
		return models.User{}, err
	}

	if _, err := tx.Exec(ctx, `DELETE FROM user_sessions WHERE user_id = $1::uuid`, canonID); err != nil {
		return models.User{}, err
	}
	if _, err := tx.Exec(ctx, `UPDATE oauth_tokens SET revoked_at = NOW() WHERE user_id = $1::uuid AND revoked_at IS NULL`, canonID); err != nil {
		return models.User{}, err
	}
	if _, err := tx.Exec(ctx, `DELETE FROM oauth_auth_codes WHERE user_id = $1::uuid AND used_at IS NULL`, canonID); err != nil {
		return models.User{}, err
	}

	return u, tx.Commit(ctx)
}

// CreateUserSession stores a hashed web session token after atomically verifying the user is still active.
func (d *Database) CreateUserSession(ctx context.Context, sess models.UserSession) error {
	tx, err := d.Begin(ctx)
	if err != nil {
		return err
	}
	defer RollbackTx(ctx, tx)

	var status string
	err = tx.QueryRow(ctx, `SELECT status FROM users WHERE id = $1::uuid FOR SHARE`, sess.UserID).Scan(&status)
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && status != models.UserStatusActive) {
		return models.ErrUserInactive
	}
	if err != nil {
		return err
	}

	if _, err := tx.Exec(ctx, `
		INSERT INTO user_sessions (token_hash, user_id, csrf_token, expires_at)
		VALUES ($1, $2::uuid, $3, $4)
	`, sess.TokenHash, sess.UserID, sess.CSRFToken, sess.ExpiresAt); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// GetUserSession looks up an unexpired session and its associated user.
func (d *Database) GetUserSession(ctx context.Context, tokenHash []byte) (models.UserSession, models.User, error) {
	var sess models.UserSession
	var u models.User
	err := d.QueryRow(ctx, sqlGetUserSession, tokenHash).Scan(
		&sess.TokenHash, &sess.UserID, &sess.CSRFToken, &sess.ExpiresAt, &sess.CreatedAt,
		&u.ID, &u.Username, &u.Status, &u.CreatedAt, &u.UpdatedAt,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return models.UserSession{}, models.User{}, models.ErrNotFound
	}
	return sess, u, err
}

// DeleteUserSession deletes a session by hashed token.
func (d *Database) DeleteUserSession(ctx context.Context, tokenHash []byte) error {
	_, err := d.Exec(ctx, `DELETE FROM user_sessions WHERE token_hash = $1`, tokenHash)
	return err
}

// CreateOAuthClient persists a dynamically registered OAuth 2.1 client.
func (d *Database) CreateOAuthClient(ctx context.Context, c models.OAuthClient) error {
	redirectsJSON, err := json.Marshal(c.RedirectURIs)
	if err != nil {
		return err
	}
	grantsJSON, err := json.Marshal(c.GrantTypes)
	if err != nil {
		return err
	}
	respTypes := c.ResponseTypes
	if len(respTypes) == 0 {
		respTypes = []string{"code"}
	}
	respTypesJSON, err := json.Marshal(respTypes)
	if err != nil {
		return err
	}
	_, err = d.Exec(ctx, `
		INSERT INTO oauth_clients (client_id, client_name, redirect_uris, grant_types, response_types, token_endpoint_auth_method)
		VALUES ($1, $2, $3::jsonb, $4::jsonb, $5::jsonb, $6)
	`, c.ClientID, c.ClientName, string(redirectsJSON), string(grantsJSON), string(respTypesJSON), c.TokenEndpointAuthMethod)
	return err
}

// GetOAuthClient loads an OAuth 2.1 client by client_id.
func (d *Database) GetOAuthClient(ctx context.Context, clientID string) (models.OAuthClient, error) {
	var c models.OAuthClient
	var redirectsRaw, grantsRaw, respTypesRaw []byte
	err := d.QueryRow(ctx, `
		SELECT client_id, client_name, redirect_uris, grant_types, response_types, token_endpoint_auth_method, created_at, last_used_at
		FROM oauth_clients
		WHERE client_id = $1
	`, clientID).Scan(
		&c.ClientID, &c.ClientName, &redirectsRaw, &grantsRaw, &respTypesRaw,
		&c.TokenEndpointAuthMethod, &c.CreatedAt, &c.LastUsedAt,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return models.OAuthClient{}, models.ErrNotFound
	}
	if err != nil {
		return models.OAuthClient{}, err
	}
	if err := json.Unmarshal(redirectsRaw, &c.RedirectURIs); err != nil {
		return models.OAuthClient{}, err
	}
	if err := json.Unmarshal(grantsRaw, &c.GrantTypes); err != nil {
		return models.OAuthClient{}, err
	}
	if err := json.Unmarshal(respTypesRaw, &c.ResponseTypes); err != nil {
		return models.OAuthClient{}, err
	}
	return c, nil
}

// TouchOAuthClient updates last_used_at on an OAuth client.
func (d *Database) TouchOAuthClient(ctx context.Context, clientID string) error {
	_, err := d.Exec(ctx, `UPDATE oauth_clients SET last_used_at = NOW() WHERE client_id = $1`, clientID)
	return err
}

// CreateOAuthAuthCode stores a hashed single-use PKCE authorization code.
func (d *Database) CreateOAuthAuthCode(ctx context.Context, code models.OAuthAuthCode) error {
	method := code.CodeChallengeMethod
	if method == "" {
		method = "S256"
	}
	_, err := d.Exec(ctx, `
		INSERT INTO oauth_auth_codes (code_hash, family_id, client_id, user_id, redirect_uri, scope, resource, code_challenge, code_challenge_method, expires_at)
		VALUES ($1, $2::uuid, $3, $4::uuid, $5, $6, $7, $8, $9, $10)
	`, code.CodeHash, code.FamilyID, code.ClientID, code.UserID, code.RedirectURI, code.Scope, code.Resource, code.CodeChallenge, method, code.ExpiresAt)
	return err
}

// ConsumeOAuthAuthCode atomically marks an authorization code as used.
// If the code was already used, it marks the family compromised and revokes all tokens in that family.
func (d *Database) ConsumeOAuthAuthCode(ctx context.Context, codeHash []byte) (models.OAuthAuthCode, error) {
	tx, err := d.Begin(ctx)
	if err != nil {
		return models.OAuthAuthCode{}, err
	}
	defer RollbackTx(ctx, tx)

	var code models.OAuthAuthCode
	err = tx.QueryRow(ctx, `
		UPDATE oauth_auth_codes
		SET used_at = NOW()
		WHERE code_hash = $1 AND used_at IS NULL AND expires_at > NOW()
		RETURNING code_hash, family_id::text, client_id, user_id::text, redirect_uri, scope, resource, code_challenge, code_challenge_method, expires_at, used_at, created_at
	`, codeHash).Scan(
		&code.CodeHash, &code.FamilyID, &code.ClientID, &code.UserID, &code.RedirectURI,
		&code.Scope, &code.Resource, &code.CodeChallenge, &code.CodeChallengeMethod,
		&code.ExpiresAt, &code.UsedAt, &code.CreatedAt,
	)
	if err == nil {
		return code, tx.Commit(ctx)
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return models.OAuthAuthCode{}, err
	}

	// Detect replay of an already-used authorization code -> revoke entire token family (RFC 6749 §4.1.2 / OAuth 2.1).
	var familyID string
	err2 := tx.QueryRow(ctx, `
		UPDATE oauth_auth_codes
		SET replayed_at = COALESCE(replayed_at, NOW())
		WHERE code_hash = $1 AND used_at IS NOT NULL
		RETURNING family_id::text
	`, codeHash).Scan(&familyID)
	if err2 == nil {
		if _, rerr := tx.Exec(ctx, `UPDATE oauth_tokens SET revoked_at = NOW() WHERE family_id = $1::uuid AND revoked_at IS NULL`, familyID); rerr != nil {
			return models.OAuthAuthCode{}, rerr
		}
		if cerr := tx.Commit(ctx); cerr != nil {
			return models.OAuthAuthCode{}, cerr
		}
		return models.OAuthAuthCode{}, models.ErrCodeReplayed
	}
	if !errors.Is(err2, pgx.ErrNoRows) {
		return models.OAuthAuthCode{}, err2
	}
	return models.OAuthAuthCode{}, models.ErrNotFound
}

// CreateOAuthToken persists a newly minted access/refresh token pair after atomically verifying
// both that the user is still active and that the auth-code family has not been replayed.
func (d *Database) CreateOAuthToken(ctx context.Context, tok models.OAuthToken) error {
	tx, err := d.Begin(ctx)
	if err != nil {
		return err
	}
	defer RollbackTx(ctx, tx)

	var status string
	err = tx.QueryRow(ctx, `SELECT status FROM users WHERE id = $1::uuid FOR SHARE`, tok.UserID).Scan(&status)
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && status != models.UserStatusActive) {
		return models.ErrUserInactive
	}
	if err != nil {
		return err
	}

	var replayedAt *time.Time
	err = tx.QueryRow(ctx, `
		SELECT replayed_at
		FROM oauth_auth_codes
		WHERE family_id = $1::uuid
		FOR UPDATE
	`, tok.FamilyID).Scan(&replayedAt)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return err
	}
	if replayedAt != nil {
		return models.ErrCodeReplayed
	}

	var refreshHash []byte
	if len(tok.RefreshTokenHash) > 0 {
		refreshHash = tok.RefreshTokenHash
	}

	if _, err := tx.Exec(ctx, `
		INSERT INTO oauth_tokens (family_id, access_token_hash, refresh_token_hash, client_id, user_id, scope, resource, access_expires_at, refresh_expires_at)
		VALUES ($1::uuid, $2, $3, $4, $5::uuid, $6, $7, $8, $9)
	`, tok.FamilyID, tok.AccessTokenHash, refreshHash, tok.ClientID, tok.UserID, tok.Scope, tok.Resource, tok.AccessExpiresAt, tok.RefreshExpiresAt); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// GetActiveAccessToken returns an unrevoked, unexpired access token and its owner.
func (d *Database) GetActiveAccessToken(ctx context.Context, accessTokenHash []byte) (models.OAuthToken, models.User, error) {
	var tok models.OAuthToken
	var u models.User
	err := d.QueryRow(ctx, sqlGetActiveAccessToken, accessTokenHash).Scan(
		&tok.ID, &tok.FamilyID, &tok.AccessTokenHash, &tok.RefreshTokenHash, &tok.ClientID, &tok.UserID,
		&tok.Scope, &tok.Resource, &tok.AccessExpiresAt, &tok.RefreshExpiresAt, &tok.RotatedAt, &tok.RevokedAt, &tok.CreatedAt,
		&u.ID, &u.Username, &u.Status, &u.CreatedAt, &u.UpdatedAt,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return models.OAuthToken{}, models.User{}, models.ErrNotFound
	}
	return tok, u, err
}

// RotateRefreshToken atomically rotates a refresh token and revokes the entire token family on reuse detection.
// Lock order strictly matches DenyUser (users FOR SHARE -> oauth_tokens) to eliminate TOCTOU and deadlocks.
func (d *Database) RotateRefreshToken(ctx context.Context, refreshHash []byte, clientID string, next models.OAuthToken) (models.OAuthToken, models.User, error) {
	tx, err := d.Begin(ctx)
	if err != nil {
		return models.OAuthToken{}, models.User{}, err
	}
	defer RollbackTx(ctx, tx)

	// Step 1: Unlocked read to resolve owner user_id without acquiring oauth_tokens locks first.
	var ownerUserID string
	err = tx.QueryRow(ctx, sqlRotateLookupOwner, refreshHash).Scan(&ownerUserID)
	if errors.Is(err, pgx.ErrNoRows) {
		return models.OAuthToken{}, models.User{}, models.ErrNotFound
	}
	if err != nil {
		return models.OAuthToken{}, models.User{}, err
	}

	// Step 2: Lock users row FOR SHARE before touching oauth_tokens (matches DenyUser lock order).
	var u models.User
	err = tx.QueryRow(ctx, sqlRotateLockUser, ownerUserID).Scan(&u.ID, &u.Username, &u.Status, &u.CreatedAt, &u.UpdatedAt)
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && u.Status != models.UserStatusActive) {
		return models.OAuthToken{}, models.User{}, models.ErrUserInactive
	}
	if err != nil {
		return models.OAuthToken{}, models.User{}, err
	}

	// Step 3: Atomically consume refresh token and insert rotated successor.
	var old models.OAuthToken
	err = tx.QueryRow(ctx, sqlRotateConsumeToken, refreshHash, clientID).Scan(&old.ID, &old.FamilyID, &old.ClientID, &old.UserID, &old.Scope, &old.Resource)
	if errors.Is(err, pgx.ErrNoRows) {
		var familyID string
		var rotatedAt *time.Time
		qerr := tx.QueryRow(ctx, `SELECT family_id::text, rotated_at FROM oauth_tokens WHERE refresh_token_hash = $1`, refreshHash).Scan(&familyID, &rotatedAt)
		if qerr != nil && !errors.Is(qerr, pgx.ErrNoRows) {
			return models.OAuthToken{}, models.User{}, qerr
		}
		if qerr == nil && rotatedAt != nil {
			if _, rerr := tx.Exec(ctx, `UPDATE oauth_tokens SET revoked_at = NOW() WHERE family_id = $1::uuid AND revoked_at IS NULL`, familyID); rerr != nil {
				return models.OAuthToken{}, models.User{}, rerr
			}
			if cerr := tx.Commit(ctx); cerr != nil {
				return models.OAuthToken{}, models.User{}, cerr
			}
			return models.OAuthToken{}, models.User{}, models.ErrTokenReused
		}
		return models.OAuthToken{}, models.User{}, models.ErrNotFound
	}
	if err != nil {
		return models.OAuthToken{}, models.User{}, err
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

	err = tx.QueryRow(ctx, `
		INSERT INTO oauth_tokens (family_id, access_token_hash, refresh_token_hash, client_id, user_id, scope, resource, access_expires_at, refresh_expires_at)
		VALUES ($1::uuid, $2, $3, $4, $5::uuid, $6, $7, $8, $9)
		RETURNING id::text, created_at
	`, next.FamilyID, next.AccessTokenHash, next.RefreshTokenHash, next.ClientID, next.UserID, next.Scope, next.Resource, next.AccessExpiresAt, next.RefreshExpiresAt).Scan(&next.ID, &next.CreatedAt)
	if err != nil {
		return models.OAuthToken{}, models.User{}, err
	}

	return next, u, tx.Commit(ctx)
}

// RevokeOAuthToken revokes an access or refresh token belonging to clientID.
func (d *Database) RevokeOAuthToken(ctx context.Context, tokenHash []byte, clientID string) error {
	_, err := d.Exec(ctx, `
		UPDATE oauth_tokens
		SET revoked_at = NOW()
		WHERE client_id = $1 AND revoked_at IS NULL AND (access_token_hash = $2 OR refresh_token_hash = $2)
	`, clientID, tokenHash)
	return err
}

// ReapExpiredAuth removes expired sessions, auth codes, tokens, and stale unused clients.
func (d *Database) ReapExpiredAuth(ctx context.Context) error {
	stmts := []string{
		`DELETE FROM user_sessions WHERE expires_at < NOW()`,
		`DELETE FROM oauth_auth_codes WHERE expires_at < NOW() - INTERVAL '1 hour'`,
		`DELETE FROM oauth_tokens WHERE (refresh_expires_at IS NOT NULL AND refresh_expires_at < NOW()) OR (refresh_expires_at IS NULL AND access_expires_at < NOW())`,
		`DELETE FROM oauth_clients c
		 WHERE (c.last_used_at IS NULL AND c.created_at < NOW() - INTERVAL '24 hours' AND NOT EXISTS (SELECT 1 FROM oauth_tokens t WHERE t.client_id = c.client_id))
		    OR (c.last_used_at < NOW() - INTERVAL '90 days' AND NOT EXISTS (SELECT 1 FROM oauth_tokens t WHERE t.client_id = c.client_id AND t.revoked_at IS NULL))`,
	}
	for _, stmt := range stmts {
		if _, err := d.Exec(ctx, stmt); err != nil {
			return err
		}
	}
	return nil
}
