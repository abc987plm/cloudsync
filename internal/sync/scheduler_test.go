// SPDX-License-Identifier: AGPL-3.0-or-later
// scheduler_test.go —— 周期对账调度（P0 十轮 Bug 2）。
package sync

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/cloudsync/drive/internal/model"
	"github.com/cloudsync/drive/internal/store"
)

// schedStore 只实现 SyncRoots 的 Store 假体（其余方法不使用）。
type schedStore struct {
	store.Store
	roots []model.SyncRoot
}

func (s *schedStore) SyncRoots() store.SyncRootStore { return &schedRootStore{roots: s.roots} }

type schedRootStore struct {
	store.SyncRootStore
	roots []model.SyncRoot
}

func (s *schedRootStore) List(context.Context) ([]model.SyncRoot, error) {
	return s.roots, nil
}

// fakeRootReconciler 记录被调度的 rootID。
type fakeRootReconciler struct {
	ran  []string
	fail bool
}

func (f *fakeRootReconciler) Run(_ context.Context, rootID string, _ Mode) (*Report, error) {
	f.ran = append(f.ran, rootID)
	if f.fail {
		return nil, errors.New("reconcile boom")
	}
	return &Report{OnlyCloud: 1, TasksSubmitted: 1}, nil
}

// TestSchedulerIntervalAndState 周期调度：按 pollInterval 到期才跑；暂停盘跳过。
func TestSchedulerIntervalAndState(t *testing.T) {
	roots := []model.SyncRoot{
		{ID: "r1", State: model.SyncRootActive, PollInterval: 60},
		{ID: "r2", State: model.SyncRootPausedState, PollInterval: 60},
		{ID: "r3", State: model.SyncRootActive, PollInterval: 0}, // 用默认周期
	}
	fake := &fakeRootReconciler{}
	now := time.Unix(1700000000, 0)
	sched := NewScheduler(SchedulerOptions{
		Store: &schedStore{roots: roots},
		Factory: func(context.Context) (RootReconciler, error) {
			return fake, nil
		},
		Now: func() time.Time { return now },
	})

	// 第一次 tick：r1/r3 跑（r2 暂停跳过）。
	sched.TickOnce(context.Background())
	if len(fake.ran) != 2 || fake.ran[0] != "r1" || fake.ran[1] != "r3" {
		t.Fatalf("首轮应仅调度活跃盘: %v", fake.ran)
	}

	// 30s 后：未到期，不重复跑。
	now = now.Add(30 * time.Second)
	sched.TickOnce(context.Background())
	if len(fake.ran) != 2 {
		t.Fatalf("未到期不应重复调度: %v", fake.ran)
	}

	// 61s 后：r1 到期重跑；r3 默认 300s 仍未到期。
	now = now.Add(31 * time.Second)
	sched.TickOnce(context.Background())
	if len(fake.ran) != 3 || fake.ran[2] != "r1" {
		t.Fatalf("到期应重跑 r1: %v", fake.ran)
	}
}

// TestSchedulerFailureNotSilent 对账失败不中断调度（下轮继续；错误不外抛）。
func TestSchedulerFailureNotSilent(t *testing.T) {
	roots := []model.SyncRoot{{ID: "r1", State: model.SyncRootActive, PollInterval: 1}}
	fake := &fakeRootReconciler{fail: true}
	now := time.Unix(1700000000, 0)
	sched := NewScheduler(SchedulerOptions{
		Store:   &schedStore{roots: roots},
		Factory: func(context.Context) (RootReconciler, error) { return fake, nil },
		Now:     func() time.Time { return now },
	})
	sched.TickOnce(context.Background())
	if len(fake.ran) != 1 {
		t.Fatalf("失败也应记录一次尝试: %v", fake.ran)
	}
	// 失败后下轮继续调度（不因错误永久停摆）。
	now = now.Add(2 * time.Second)
	sched.TickOnce(context.Background())
	if len(fake.ran) != 2 {
		t.Fatalf("失败后应继续调度: %v", fake.ran)
	}
}

// TestSchedulerFactoryErrorSkips Factory 失败时跳过（不 panic、不影响其他盘）。
func TestSchedulerFactoryErrorSkips(t *testing.T) {
	roots := []model.SyncRoot{{ID: "r1", State: model.SyncRootActive, PollInterval: 1}}
	now := time.Unix(1700000000, 0)
	sched := NewScheduler(SchedulerOptions{
		Store: &schedStore{roots: roots},
		Factory: func(context.Context) (RootReconciler, error) {
			return nil, errors.New("reconciler init failed")
		},
		Now: func() time.Time { return now },
	})
	sched.TickOnce(context.Background()) // 不 panic 即通过
}

// TestSchedulerSkipsWhenRootLocked 单盘互斥：盘被占用时周期对账跳过（不阻塞、
// 不记已跑，下个 tick 重试）；释放后正常执行。P0 十一轮。
func TestSchedulerSkipsWhenRootLocked(t *testing.T) {
	roots := []model.SyncRoot{{ID: "r1", State: model.SyncRootActive, PollInterval: 1}}
	fake := &fakeRootReconciler{}
	locks := NewRootLocks()
	now := time.Unix(1700000000, 0)
	sched := NewScheduler(SchedulerOptions{
		Store:   &schedStore{roots: roots},
		Factory: func(context.Context) (RootReconciler, error) { return fake, nil },
		Now:     func() time.Time { return now },
		Locks:   locks,
	})
	// 占用 r1（模拟 watcher 正在对账）。
	if !locks.TryLock("r1") {
		t.Fatal("占锁失败")
	}
	sched.TickOnce(context.Background())
	if len(fake.ran) != 0 {
		t.Fatalf("占用期间不得并发对账: %v", fake.ran)
	}
	// 释放后仍能调度（被跳过不算"已跑"，无需等下一个 interval）。
	locks.Unlock("r1")
	sched.TickOnce(context.Background())
	if len(fake.ran) != 1 {
		t.Fatalf("释放后应立即调度: %v", fake.ran)
	}
}
