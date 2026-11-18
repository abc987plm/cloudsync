package cache

import (
	"context"
	"time"

	"github.com/cloudsync/drive/internal/store"
)

// Pin 钉住缓存条目（FR-45）：expireAtMs=-1 表示永久；nil 表示解除。
// 钉住项不参与淘汰（Excluded 判定）。
func Pin(ctx context.Context, st store.CacheEntryStore, keyHash string, expireAt time.Time) error {
	var v *int64
	if !expireAt.IsZero() {
		ms := expireAt.UnixMilli()
		v = &ms
	}
	return st.SetPin(ctx, keyHash, v, time.Now().UnixMilli())
}

// Unpin 解除钉住。
func Unpin(ctx context.Context, st store.CacheEntryStore, keyHash string) error {
	return st.SetPin(ctx, keyHash, nil, time.Now().UnixMilli())
}

// PinPermanent 永久钉住（expire_at=-1）。
func PinPermanent(ctx context.Context, st store.CacheEntryStore, keyHash string) error {
	v := int64(-1)
	return st.SetPin(ctx, keyHash, &v, time.Now().UnixMilli())
}
