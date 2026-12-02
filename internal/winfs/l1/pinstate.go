// SPDX-License-Identifier: AGPL-3.0-or-later
// pinstate.go —— L1 路径的 pin 后端（M3 T-21）。
//
// L1 没有 CfAPI：pin 状态**只落 DB**（cache_entries.pin_expire_at +
// placeholder_pin 映射表），绝不做任何 syscall。DB 是唯一事实源。
package l1

import (
	"context"
	"time"

	"github.com/cloudsync/drive/internal/cache"
	"github.com/cloudsync/drive/internal/model"
	"github.com/cloudsync/drive/internal/store"
	"github.com/cloudsync/drive/internal/winfs/pinstate"
)

// L1PinBackend 是 pinstate.Backend 的 DB-only 实现。
type L1PinBackend struct {
	Store store.Store
}

// Get 从 placeholder_pin 读 pin 状态。
func (b L1PinBackend) Get(ctx context.Context, ref pinstate.PathRef) (pinstate.State, error) {
	if b.Store == nil {
		return pinstate.State{}, model.E(model.CodeSysInvalidState, "L1 pin 后端缺少 store")
	}
	rec, err := b.Store.PinRecords().Get(ctx, ref.AbsPath)
	if err != nil {
		return pinstate.State{}, err
	}
	return pinstate.FromRecord(*rec, time.Now().UnixMilli()), nil
}

// Set 同时写缓存账目（永久/定时）与路径映射表。
func (b L1PinBackend) Set(ctx context.Context, ref pinstate.PathRef, s pinstate.State) error {
	if b.Store == nil || ref.KeyHash == "" {
		return model.E(model.CodeParamInvalid, "L1 pin 写入缺少 store 或 key_hash")
	}
	now := time.Now().UnixMilli()
	switch {
	case !s.Pinned:
		if err := cache.Unpin(ctx, b.Store.CacheEntries(), ref.KeyHash); err != nil {
			return err
		}
	case s.Permanent || s.ExpireAtMs == -1:
		if err := cache.PinPermanent(ctx, b.Store.CacheEntries(), ref.KeyHash); err != nil {
			return err
		}
	default:
		if s.ExpireAtMs <= now {
			return model.E(model.CodeParamOutOfRange, "pin 到期时刻必须晚于当前时刻")
		}
		if err := cache.Pin(ctx, b.Store.CacheEntries(), ref.KeyHash,
			time.UnixMilli(s.ExpireAtMs)); err != nil {
			return err
		}
	}
	rec := pinstate.ToRecord(ref, s, now)
	return b.Store.PinRecords().Upsert(ctx, &rec)
}

// Clear 解除 pin：清缓存账目 + 删路径映射。
func (b L1PinBackend) Clear(ctx context.Context, ref pinstate.PathRef) error {
	if b.Store == nil {
		return model.E(model.CodeSysInvalidState, "L1 pin 后端缺少 store")
	}
	if ref.KeyHash != "" {
		if err := cache.Unpin(ctx, b.Store.CacheEntries(), ref.KeyHash); err != nil {
			return err
		}
	}
	return b.Store.PinRecords().Delete(ctx, ref.AbsPath)
}

var _ pinstate.Backend = L1PinBackend{}
