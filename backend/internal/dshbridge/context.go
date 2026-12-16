package dshbridge

import "context"

type userContextKey struct{}

func WithUser(ctx context.Context, user string) context.Context {
	return context.WithValue(ctx, userContextKey{}, user)
}
func UserFromContext(ctx context.Context) string {
	v, _ := ctx.Value(userContextKey{}).(string)
	return v
}
