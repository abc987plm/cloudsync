// SPDX-License-Identifier: AGPL-3.0-or-later
// watchmanager_test.go —— USN 监听装配（P0 十一轮）。
package sync

import (
	"context"
	"errors"
	"io"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cloudsync/drive/internal/model"
	"github.com/cloudsync/drive/internal/store"
	"github.com/cloudsync/drive/internal/winapi"
	"github.com/cloudsync/drive/internal/winfs/usn"
)

// fakeRecordSource 是 RecordSource 假实现：Ensure 恒稳定，ReadBatch 恒空。
type fakeRecordSource struct{ closed atomic.Bool }

func (f *fakeRecordSource) Ensure() (winapi.JournalInfo, error) {
	return winapi.JournalInfo{JournalID: 7, NextUsn: 100}, nil
}

func (f *fakeRecordSource) ReadBatch(int64) (usn.Batch, error) {
	time.Sleep(5 * time.Millisecond) // 模拟轮询空转（防忙等）
	return usn.Batch{}, nil
}

func (f *fakeRecordSource) Close() error { f.closed.Store(true); return nil }

// wmStore 只实现 SyncRoots 的 Store 假体。
type wmStore struct {
	store.Store
	roots []model.SyncRoot
}

func (s *wmStore) SyncRoots() store.SyncRootStore { return &wmRootStore{roots: s.roots} }

type wmRootStore struct {
	store.SyncRootStore
	roots []model.SyncRoot
}

func (s *wmRootStore) List(context.Context) ([]model.SyncRoot, error) { return s.roots, nil }

// wmUSNIndex 是 USNIndexStore 空实现（intake 构造需要）。
type wmUSNIndex struct{ store.USNIndexStore }

func (wmUSNIndex) Upsert(context.Context, []model.USNFrnEntry) error { return nil }
func (wmUSNIndex) LookupByFRN(context.Context, uint64, uint64) (*model.USNFrnEntry, error) {
	return nil, errors.New("not found")
}
func (wmUSNIndex) LookupChildren(context.Context, uint64, uint64) ([]model.USNFrnEntry, error) {
	return nil, nil
}
func (wmUSNIndex) DeleteByVolume(context.Context, uint64) (int64, error) { return 0, nil }
func (wmUSNIndex) Count(context.Context) (int64, error)                  { return 0, nil }

func (s *wmStore) USNIndex() store.USNIndexStore { return wmUSNIndex{} }

// nopSink 是 ChangeSink 空实现。
type nopSink struct{}

func (nopSink) Submit(context.Context, ChangeSet) error { return nil }

// TestWatchManagerStartStop 起停：active 盘被监听、Stop 后可重起、非 active 跳过。
func TestWatchManagerStartStop(t *testing.T) {
	var created, closed atomic.Int32
	mgr := NewWatchManager(WatchManagerOptions{
		Store: &wmStore{},
		Sink:  nopSink{},
		NewReader: func(string) (RecordSource, io.Closer, error) {
			created.Add(1)
			return &fakeRecordSource{}, nopCloser{&closed}, nil
		},
	})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	active := &model.SyncRoot{ID: "r1", State: model.SyncRootActive, LocalPath: t.TempDir()}
	mgr.StartRoot(ctx, active)
	if mgr.Watching() != 1 {
		t.Fatalf("active 盘应被监听: %d", mgr.Watching())
	}
	// 幂等：重复 StartRoot 不重复创建。
	mgr.StartRoot(ctx, active)
	if created.Load() != 1 {
		t.Fatalf("重复 StartRoot 不应重建 reader: %d", created.Load())
	}
	// 非 active 跳过。
	mgr.StartRoot(ctx, &model.SyncRoot{ID: "r2", State: model.SyncRootPausedState, LocalPath: t.TempDir()})
	if mgr.Watching() != 1 {
		t.Fatalf("暂停盘不应监听: %d", mgr.Watching())
	}

	mgr.StopRoot("r1")
	if mgr.Watching() != 0 {
		t.Fatal("StopRoot 后应无监听")
	}
	deadline := time.Now().Add(time.Second)
	for closed.Load() == 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if closed.Load() == 0 {
		t.Fatal("StopRoot 应关闭卷句柄")
	}
	// 再起（绑定→解绑→重绑定场景）。
	mgr.StartRoot(ctx, active)
	if mgr.Watching() != 1 {
		t.Fatal("解绑后重绑应可重新监听")
	}
	mgr.StopAll()
	if mgr.Watching() != 0 {
		t.Fatal("StopAll 应清空监听")
	}
}

// TestWatchManagerUnavailableDegrades USN 打不开 → 不监听、不 panic（周期对账兜底）。
func TestWatchManagerUnavailableDegrades(t *testing.T) {
	mgr := NewWatchManager(WatchManagerOptions{
		Store: &wmStore{},
		Sink:  nopSink{},
		NewReader: func(string) (RecordSource, io.Closer, error) {
			return nil, nil, errors.New("not NTFS / access denied")
		},
	})
	mgr.StartRoot(context.Background(), &model.SyncRoot{
		ID: "r1", State: model.SyncRootActive, LocalPath: t.TempDir(),
	})
	if mgr.Watching() != 0 {
		t.Fatal("reader 失败不应产生监听（应降级）")
	}
}

// TestRootLocksMutualExclusion 单盘互斥：占住后 TryLock=false，Unlock 可重占。
func TestRootLocksMutualExclusion(t *testing.T) {
	l := NewRootLocks()
	if !l.TryLock("r1") {
		t.Fatal("首次应占用成功")
	}
	if l.TryLock("r1") {
		t.Fatal("同盘不得并发占用（周期对账 vs watcher）")
	}
	if !l.TryLock("r2") {
		t.Fatal("不同盘互不影响")
	}
	l.Unlock("r1")
	if !l.TryLock("r1") {
		t.Fatal("Unlock 后应可重占")
	}
}

type nopCloser struct{ done *atomic.Int32 }

func (n nopCloser) Close() error { n.done.Add(1); return nil }
