package gateway

import (
	"context"
	"time"
)

type chatSessionState struct {
	Summary  string        `json:"summary,omitempty"`
	Messages []ChatMessage `json:"messages,omitempty"`
}

type sessionContextKey string

const (
	chatSessionTTL          = 24 * time.Hour
	chatSessionMaxMessages  = 8
	chatSessionKeepRecent   = 4
	chatSessionMaxRunes     = 12000
	chatSessionSummaryRunes = 4000
	chatSessionExcerptRunes = 240
	sessionIDContextKey     = sessionContextKey("ai_gateway_session_id")
	sessionDisabledKey      = sessionContextKey("ai_gateway_session_disabled")
)

func WithSessionID(ctx context.Context, sessionID string) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	resolved := normalizeSessionID(sessionID)
	if resolved == "" {
		return ctx
	}
	ctx = context.WithValue(ctx, sessionDisabledKey, false)
	return context.WithValue(ctx, sessionIDContextKey, resolved)
}

// WithoutSession explicitly disables inherited chat history for one-shot AI
// operations whose complete context is already present in the request.
func WithoutSession(ctx context.Context) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	ctx = context.WithValue(ctx, sessionDisabledKey, true)
	return context.WithValue(ctx, sessionIDContextKey, "")
}

func SessionIDFromContext(ctx context.Context) string {
	if ctx == nil {
		return ""
	}
	if disabled, _ := ctx.Value(sessionDisabledKey).(bool); disabled {
		return ""
	}
	value, ok := ctx.Value(sessionIDContextKey).(string)
	if !ok {
		return ""
	}
	return normalizeSessionID(value)
}
