package middleware

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/novelbuilder/backend/internal/dshbridge"
	"github.com/novelbuilder/backend/internal/models"
	"github.com/novelbuilder/backend/internal/sessions"
)

type SessionValidator func(context.Context, models.UserSession) (models.UserSession, error)

// RequireAuth validates the Bearer token and, when configured, its account.
// Returns 401 when the token is missing, invalid, or expired.
func RequireAuth(store sessions.Store, sessionTTL time.Duration, validators ...SessionValidator) gin.HandlerFunc {
	return func(c *gin.Context) {
		var token string
		header := c.GetHeader("Authorization")
		if strings.HasPrefix(header, "Bearer ") {
			token = strings.TrimPrefix(header, "Bearer ")
		}
		if token == "" {
			c.AbortWithStatusJSON(401, gin.H{"error": "unauthorized"})
			return
		}

		ctx := c.Request.Context()
		session, err := store.Get(ctx, token)
		if err != nil {
			if errors.Is(err, sessions.ErrNotFound) {
				c.AbortWithStatusJSON(401, gin.H{"error": "unauthorized"})
			} else {
				c.AbortWithStatusJSON(503, gin.H{"error": "authentication service unavailable"})
			}
			return
		}
		if strings.TrimSpace(session.UserID) == "" || strings.TrimSpace(session.Username) == "" {
			c.AbortWithStatusJSON(401, gin.H{"error": "unauthorized"})
			return
		}
		for _, validate := range validators {
			session, err = validate(ctx, session)
			if errors.Is(err, sessions.ErrNotFound) {
				_ = store.Delete(ctx, token)
				c.AbortWithStatusJSON(401, gin.H{"error": "unauthorized"})
				return
			}
			if err != nil {
				// Do not discard a valid session on a temporary database failure.
				c.AbortWithStatusJSON(503, gin.H{"error": "authentication service unavailable"})
				return
			}
		}
		if session.Role == "" {
			session.Role = models.UserRoleUser
		}

		// Slide the expiry window on every successful request.
		_ = store.Extend(ctx, token, sessionTTL)

		c.Set("user_id", session.UserID)
		c.Set("username", session.Username)
		c.Set("user_role", session.Role)
		c.Request = c.Request.WithContext(dshbridge.WithUser(c.Request.Context(), session.UserID))
		c.Next()
	}
}
