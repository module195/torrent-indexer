package handler

import (
	"context"
	"time"
)

// valueStore is the part of *cache.Redis that keeps plain values, so tests can
// run on an in-memory one (CI has no Redis). It is nil when there is no Redis:
// never put a nil *cache.Redis in it, which would not compare equal to nil.
type valueStore interface {
	Get(ctx context.Context, key string) ([]byte, error)
	SetWithExpiration(ctx context.Context, key string, value []byte, expiration time.Duration) error
	Exists(ctx context.Context, key string) (bool, error)
	SetNX(ctx context.Context, key string, value []byte, expiration time.Duration) (bool, error)
	Del(ctx context.Context, key string) error
}
