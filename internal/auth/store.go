package auth

import (
	"context"

	"steam.cubus.sh/internal/models"
)

// Store abstracts user, session, and OAuth 2.1 persistence (implemented by *db.Database and *MemoryStore).
type Store interface {
	CreateUser(ctx context.Context, username, passwordHash, status string) (models.User, error)
	GetUserByUsername(ctx context.Context, username string) (models.User, error)
	GetUserByID(ctx context.Context, id string) (models.User, error)
	ListUsers(ctx context.Context, statusFilter string) ([]models.User, error)
	ApproveUser(ctx context.Context, id string) (models.User, error)
	DenyUser(ctx context.Context, id string) (models.User, error)

	CreateUserSession(ctx context.Context, sess models.UserSession) error
	GetUserSession(ctx context.Context, tokenHash []byte) (models.UserSession, models.User, error)
	DeleteUserSession(ctx context.Context, tokenHash []byte) error

	CreateOAuthClient(ctx context.Context, client models.OAuthClient) error
	GetOAuthClient(ctx context.Context, clientID string) (models.OAuthClient, error)
	TouchOAuthClient(ctx context.Context, clientID string) error

	CreateOAuthAuthCode(ctx context.Context, code models.OAuthAuthCode) error
	ConsumeOAuthAuthCode(ctx context.Context, codeHash []byte) (models.OAuthAuthCode, error)

	CreateOAuthToken(ctx context.Context, tok models.OAuthToken) error
	GetActiveAccessToken(ctx context.Context, accessTokenHash []byte) (models.OAuthToken, models.User, error)
	RotateRefreshToken(ctx context.Context, refreshHash []byte, clientID string, next models.OAuthToken) (models.OAuthToken, models.User, error)
	RevokeOAuthToken(ctx context.Context, tokenHash []byte, clientID string) error

	ReapExpiredAuth(ctx context.Context) error
}
