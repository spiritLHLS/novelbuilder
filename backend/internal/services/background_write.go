package services

import (
	"context"
	"time"
)

func backgroundWriteContext() (context.Context, context.CancelFunc) {
	return backgroundWriteContextFrom(nil)
}

func backgroundWriteContextFrom(parent context.Context) (context.Context, context.CancelFunc) {
	base := context.Background()
	if parent != nil {
		base = context.WithoutCancel(parent)
	}
	return context.WithTimeout(base, 5*time.Second)
}
