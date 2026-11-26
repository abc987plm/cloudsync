// SPDX-License-Identifier: AGPL-3.0-or-later
// watchmanager_test.go —— USN 监听装配（P0 十一轮）。
package sync

import (
	"context"
	"errors"
	"io"
	stdsync "sync"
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

// ---- P0 十六轮：监听生命周期不得挂在调用方 ctx 上 ----

// wmMemIndex 是可写 USN 索引假体：Resolve 上溯必须读到 Feed 写入的祖先行，
// 而 wmUSNIndex（恒 not found）无法支撑真实上溯链路。
type wmMemIndex struct {
	store.USNIndexStore
	mu    stdsync.Mutex
	byFRN map[uint64]model.USNFrnEntry
}

// newWMMemIndex 构造空索引。
func newWMMemIndex() *wmMemIndex {
	return &wmMemIndex{byFRN: make(map[uint64]model.USNFrnEntry, 8)}
}

func (i *wmMemIndex) Upsert(_ context.Context, entries []model.USNFrnEntry) error {
	i.mu.Lock()
	defer i.mu.Unlock()
	for _, e := range entries {
		i.byFRN[e.FRN] = e
	}
	return nil
}

func (i *wmMemIndex) LookupByFRN(_ context.Context, _ uint64, frn uint64) (
	*model.USNFrnEntry, error) {
	i.mu.Lock()
	defer i.mu.Unlock()
	e, ok := i.byFRN[frn]
	if !ok {
		return nil, errors.New("not found")
	}
	return &e, nil
}

func (i *wmMemIndex) LookupChildren(context.Context, uint64, uint64) ([]model.USNFrnEntry, error) {
	return nil, nil
}

func (i *wmMemIndex) DeleteByVolume(context.Context, uint64) (int64, error) { return 0, nil }

func (i *wmMemIndex) Count(context.Context) (int64, error) { return 0, nil }

// wmStoreWithIndex 在 wmStore 基础上把 USNIndex 换成可写内存假体。
type wmStoreWithIndex struct {
	*wmStore
	idx *wmMemIndex
}

func (s *wmStoreWithIndex) USNIndex() store.USNIndexStore { return s.idx }

// wmScriptedSource 按脚本投递一批 USN 记录，投递后恒返回空批（模拟静默轮询）。
type wmScriptedSource struct {
	mu      stdsync.Mutex
	records []usn.Record
	nextUsn int64
	closed  atomic.Bool
}

func (s *wmScriptedSource) Ensure() (winapi.JournalInfo, error) {
	return winapi.JournalInfo{JournalID: 4242, NextUsn: 100}, nil
}

func (s *wmScriptedSource) ReadBatch(int64) (usn.Batch, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.records) == 0 {
		time.Sleep(5 * time.Millisecond) // 模拟轮询空转（防忙等）
		return usn.Batch{NextUsn: s.nextUsn}, nil
	}
	recs := s.records
	s.records = nil
	s.nextUsn += int64(len(recs))
	return usn.Batch{Records: recs, NextUsn: s.nextUsn}, nil
}

func (s *wmScriptedSource) Close() error { s.closed.Store(true); return nil }

// TestWatcherSurvivesCallerContextCancel 是 P0 十六轮的回归锚点：
//
// 症状：解绑 → 重绑后往本地目录放文件，很久都不同步到云端。根因是建盘
// handler 把 HTTP 请求 ctx 传给 StartRoot，POST 返回 ctx 即取消 → intake 与
// watcher 在第一毫秒静默退出（日志只有 sync.watch.started，永远等不到事件）。
//
// 断言：① 调用方 ctx 取消后 watcher 仍消费 USN 并提交到 Sink；② 运行态仍在
// Watching 表里；③ 主动 StopAll 后再启动（ctx 已取消）仍能建起监听。
func TestWatcherSurvivesCallerContextCancel(t *testing.T) {
	const (
		rootID  = "r-cancel"
		volID   = 7
		rootFRN = 42
		fileFRN = 500
	)
	sink := &captureSink{}
	idx := newWMMemIndex()
	st := &wmStoreWithIndex{wmStore: &wmStore{}, idx: idx}
	// 一条 delete 记录：delete 不做稳定采样，Feed 内即同步提交（无 800ms 去抖）。
	src := &wmScriptedSource{records: []usn.Record{{
		FRN: fileFRN, ParentFRN: rootFRN, Usn: 101,
		Reason: usn.ReasonFileDelete, Name: "a.txt",
	}}}
	mgr := NewWatchManager(WatchManagerOptions{
		Store: st,
		Sink:  sink,
		NewReader: func(string) (RecordSource, io.Closer, error) {
			return src, src, nil
		},
	})
	root := &model.SyncRoot{
		ID: rootID, State: model.SyncRootActive, LocalPath: t.TempDir(),
		VolumeID: volID, RootFRN: rootFRN,
	}

	// 模拟生产路径：StartRoot 在 HTTP 请求里被调用，请求立即返回（ctx 取消）。
	ctx, cancel := context.WithCancel(context.Background())
	mgr.StartRoot(ctx, root)
	cancel()

	// ① 变更必须进 Sink（ctx 取消不影响运行期）。
	deadline := time.Now().Add(5 * time.Second)
	for {
		sink.mu.Lock()
		n := len(sink.sets)
		sink.mu.Unlock()
		if n > 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("调用方 ctx 取消后监听已死：5s 内未收到任何变更（Watching=%d）",
				mgr.Watching())
		}
		time.Sleep(10 * time.Millisecond)
	}

	sink.mu.Lock()
	sets := append([]ChangeSet(nil), sink.sets...)
	sink.mu.Unlock()
	if sets[0].SyncRootID != rootID || len(sets[0].Changes) == 0 {
		t.Fatalf("变更集归属错误: %+v", sets[0])
	}
	if ch := sets[0].Changes[0]; ch.Kind != ChangeDelete || ch.RelPath != "a.txt" {
		t.Fatalf("变更内容不符: kind=%s rel=%s", ch.Kind, ch.RelPath)
	}

	// ② 运行态仍在（原实现会在 ctx 取消后静默摘除，用户侧表现为"不同步"）。
	if mgr.Watching() != 1 {
		t.Fatalf("ctx 取消后不应丢失运行态: Watching=%d", mgr.Watching())
	}

	// ③ 主动停止 → 可再启动（解绑重绑场景，即便调用方 ctx 已取消）。
	mgr.StopAll()
	if mgr.Watching() != 0 {
		t.Fatal("StopAll 应清空监听")
	}
	mgr.StartRoot(ctx, root) // ctx 已取消：应照常启动（仅告警留痕）
	if mgr.Watching() != 1 {
		t.Fatal("解绑后重绑应可重新监听（不因调用方 ctx 已取消而拒绝启动）")
	}
	mgr.StopAll()
}
