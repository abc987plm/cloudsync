// SPDX-License-Identifier: AGPL-3.0-or-later
// syncroots_update_test.go —— SyncRootStore.Update 的部分更新语义（PATCH /sync-roots/{id}）。
//
// 这里锁死四条硬约束：
//  1. 只写调用方给过的字段（其余列逐字段不变）；
//  2. 空更新是 no-op（不写库、不动 updated_at）；
//  3. 配置更新绝不覆盖运行时状态（state / error_code / error_detail）；
//  4. poll_interval 只存事实：<=0 落 0，绝不在此处回落 300。
package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"reflect"
	"testing"

	"github.com/cloudsync/drive/internal/model"
	"github.com/cloudsync/drive/internal/store"
)

// seedSyncRoot 建一个字段全部显式赋值的同步盘，便于逐字段比对"有没有被改"。
func seedSyncRootForUpdate(t *testing.T, db *DB, id string) *model.SyncRoot {
	t.Helper()
	ctx := context.Background()
	accID := seedAccount(t, db, "acc-"+id, "a-"+id)
	root := &model.SyncRoot{
		ID:             id,
		AccountID:      accID,
		CloudRelPath:   "docs/" + id,
		LocalPath:      t.TempDir(),
		Direction:      model.DirBidir,
		ConflictPolicy: model.ConflictKeepBoth,
		DeletePolicy:   model.DeleteMirror,
		ExcludeRules:   "*.tmp\n~$*",
		State:          model.SyncRootActive,
		Engine:         model.EngineCFAPI,
		CacheLimit:     1 << 30,
		PollInterval:   90,
		DebounceMs:     800,
		AutoStart:      true,
	}
	if err := db.SyncRoots().Create(ctx, root); err != nil {
		t.Fatalf("建盘失败: %v", err)
	}
	got, err := db.SyncRoots().Get(ctx, id)
	if err != nil {
		t.Fatalf("读回失败: %v", err)
	}
	return got
}

// pinUpdatedAt 把 updated_at 写到固定的过去时刻，让"没动过"可被强断言
// （否则同一毫秒内的两次写会看不出差别）。
func pinUpdatedAt(t *testing.T, db *DB, id string, at int64) {
	t.Helper()
	err := db.wr.do(context.Background(), func(ctx context.Context, tx *sql.Tx) error {
		_, execErr := tx.ExecContext(ctx,
			"UPDATE sync_roots SET updated_at = ? WHERE id = ?", at, id)
		return execErr
	})
	if err != nil {
		t.Fatalf("钉住 updated_at 失败: %v", err)
	}
}

// TestSyncRootUpdateOnlyTouchesProvidedFields 只传 ExcludeRules，其余字段逐字段不变。
func TestSyncRootUpdateOnlyTouchesProvidedFields(t *testing.T) {
	ctx := context.Background()
	db := openTestDB(t)
	before := seedSyncRootForUpdate(t, db, "root-only")

	newRules := "*.log\n/node_modules"
	got, err := db.SyncRoots().Update(ctx, "root-only", model.SyncRootUpdate{ExcludeRules: &newRules})
	if err != nil {
		t.Fatalf("部分更新失败: %v", err)
	}
	if got.ExcludeRules != newRules {
		t.Fatalf("excludeRules 应为 %q，got %q", newRules, got.ExcludeRules)
	}

	after, err := db.SyncRoots().Get(ctx, "root-only")
	if err != nil {
		t.Fatalf("读回失败: %v", err)
	}
	// 逐字段比对"没给的字段一个都不许动"（updated_at 例外，见下）。
	checks := []struct {
		name          string
		before, after any
	}{
		{"direction", before.Direction, after.Direction},
		{"conflictPolicy", before.ConflictPolicy, after.ConflictPolicy},
		{"deletePolicy", before.DeletePolicy, after.DeletePolicy},
		{"cacheLimit", before.CacheLimit, after.CacheLimit},
		{"pollInterval", before.PollInterval, after.PollInterval},
		{"debounceMs", before.DebounceMs, after.DebounceMs},
		{"autoStart", before.AutoStart, after.AutoStart},
		{"state", before.State, after.State},
		{"engine", before.Engine, after.Engine},
		{"errorCode", before.ErrorCode, after.ErrorCode},
		{"errorDetail", before.ErrorDetail, after.ErrorDetail},
		{"cloudRelPath", before.CloudRelPath, after.CloudRelPath},
		{"localPath", before.LocalPath, after.LocalPath},
		{"accountId", before.AccountID, after.AccountID},
		{"usnCursor", before.USNCursor, after.USNCursor},
		{"lastReconcileAt", before.LastReconcileAt, after.LastReconcileAt},
		{"createdAt", before.CreatedAt, after.CreatedAt},
	}
	for _, c := range checks {
		if !reflect.DeepEqual(c.before, c.after) {
			t.Fatalf("%s 不应被改动：%v → %v", c.name, c.before, c.after)
		}
	}
	if after.UpdatedAt < before.UpdatedAt {
		t.Fatalf("updated_at 不得倒退：%d → %d", before.UpdatedAt, after.UpdatedAt)
	}
}

// TestSyncRootUpdateNilIsNoop 空更新不写库：返回值与库内行一致且 updated_at 不变。
func TestSyncRootUpdateNilIsNoop(t *testing.T) {
	ctx := context.Background()
	db := openTestDB(t)
	seedSyncRootForUpdate(t, db, "root-noop")

	const pinned = int64(1700000000000)
	pinUpdatedAt(t, db, "root-noop", pinned)
	stored, err := db.SyncRoots().Get(ctx, "root-noop")
	if err != nil {
		t.Fatalf("读回失败: %v", err)
	}

	got, err := db.SyncRoots().Update(ctx, "root-noop", model.SyncRootUpdate{})
	if err != nil {
		t.Fatalf("空更新不应报错: %v", err)
	}
	if got == nil {
		t.Fatal("空更新也应返回当前行")
	}
	if got.UpdatedAt != pinned {
		t.Fatalf("空更新不得触碰 updated_at：want %d, got %d", pinned, got.UpdatedAt)
	}
	if !reflect.DeepEqual(*got, *stored) {
		t.Fatalf("空更新应原样返回当前行\n got=%+v\nwant=%+v", *got, *stored)
	}

	after, err := db.SyncRoots().Get(ctx, "root-noop")
	if err != nil {
		t.Fatalf("读回失败: %v", err)
	}
	if after.UpdatedAt != pinned {
		t.Fatalf("空更新写库了（updated_at=%d, want %d）", after.UpdatedAt, pinned)
	}
}

// TestSyncRootUpdateDoesNotClobberRuntimeState 配置更新不得清掉运行时状态/错误信息。
func TestSyncRootUpdateDoesNotClobberRuntimeState(t *testing.T) {
	ctx := context.Background()
	db := openTestDB(t)
	seedSyncRootForUpdate(t, db, "root-state")

	if err := db.SyncRoots().UpdateState(ctx, "root-state",
		model.SyncRootError, model.PausedByNone, "CLOUD_AUTH_EXPIRED", "token 已过期"); err != nil {
		t.Fatalf("写入错误态失败: %v", err)
	}
	d := model.DirDownOnly
	if _, err := db.SyncRoots().Update(ctx, "root-state", model.SyncRootUpdate{Direction: &d}); err != nil {
		t.Fatalf("部分更新失败: %v", err)
	}

	got, err := db.SyncRoots().Get(ctx, "root-state")
	if err != nil {
		t.Fatalf("读回失败: %v", err)
	}
	if got.Direction != model.DirDownOnly {
		t.Fatalf("direction 应已更新为 down_only，got %s", got.Direction)
	}
	if got.State != model.SyncRootError {
		t.Fatalf("state 必须保留 error，got %s", got.State)
	}
	if got.ErrorCode != "CLOUD_AUTH_EXPIRED" {
		t.Fatalf("error_code 必须保留，got %q", got.ErrorCode)
	}
	if got.ErrorDetail != "token 已过期" {
		t.Fatalf("error_detail 必须保留，got %q", got.ErrorDetail)
	}
}

// TestSyncRootUpdatePollIntervalZeroMeansUnset 0/负数落 0，绝不回落 300（回落由上层决定）。
func TestSyncRootUpdatePollIntervalZeroMeansUnset(t *testing.T) {
	ctx := context.Background()
	db := openTestDB(t)
	seedSyncRootForUpdate(t, db, "root-poll")

	cases := []struct {
		in   int
		want int
		why  string
	}{
		{0, 0, "0 = 用户清空了覆盖，库里必须是 0"},
		{-5, 0, "负数归一为 0（未设置），不是 300"},
		{30, 30, "合法值原样落库，不得被钳制"},
	}
	for _, tc := range cases {
		in := tc.in
		got, err := db.SyncRoots().Update(ctx, "root-poll",
			model.SyncRootUpdate{PollInterval: &in})
		if err != nil {
			t.Fatalf("更新 pollInterval=%d 失败（%s）: %v", tc.in, tc.why, err)
		}
		if got.PollInterval != tc.want {
			t.Fatalf("更新返回的 pollInterval 应为 %d（%s），got %d",
				tc.want, tc.why, got.PollInterval)
		}
		stored, err := db.SyncRoots().Get(ctx, "root-poll")
		if err != nil {
			t.Fatalf("读回失败: %v", err)
		}
		if stored.PollInterval != tc.want {
			t.Fatalf("落库 pollInterval 应为 %d（%s），got %d",
				tc.want, tc.why, stored.PollInterval)
		}
		if tc.want == 0 && stored.PollInterval == model.DefaultPollIntervalSec {
			t.Fatalf("存储层不得把 0 回落成 %d（回落是调度器/API 层的职责）",
				model.DefaultPollIntervalSec)
		}
	}
}

// TestSyncRootUpdateAllFields 一次给全字段：每个字段都按入参落库。
func TestSyncRootUpdateAllFields(t *testing.T) {
	ctx := context.Background()
	db := openTestDB(t)
	seedSyncRootForUpdate(t, db, "root-all")

	dir := model.DirUpOnly
	conflict := model.ConflictCloudWin
	del := model.DeleteNever
	rules := "*.bak"
	cache := int64(4 << 30)
	auto := false
	poll := 45
	deb := 1500
	upd := model.SyncRootUpdate{
		Direction:      &dir,
		ConflictPolicy: &conflict,
		DeletePolicy:   &del,
		ExcludeRules:   &rules,
		CacheLimit:     &cache,
		AutoStart:      &auto,
		PollInterval:   &poll,
		DebounceMs:     &deb,
	}
	got, err := db.SyncRoots().Update(ctx, "root-all", upd)
	if err != nil {
		t.Fatalf("全字段更新失败: %v", err)
	}
	if got.Direction != dir || got.ConflictPolicy != conflict || got.DeletePolicy != del {
		t.Fatalf("枚举未按入参落库: %+v", got)
	}
	if got.ExcludeRules != rules || got.CacheLimit != cache {
		t.Fatalf("excludeRules/cacheLimit 未落库: %q / %d", got.ExcludeRules, got.CacheLimit)
	}
	if got.AutoStart != auto {
		t.Fatalf("autoStart 未落库（false 必须能写入），got %v", got.AutoStart)
	}
	if got.PollInterval != poll || got.DebounceMs != deb {
		t.Fatalf("interval 未落库: poll=%d debounce=%d", got.PollInterval, got.DebounceMs)
	}
}

// TestSyncRootUpdateRejectsInvalidValue 存储层自身也拦非法值（不能只靠 API 层）。
func TestSyncRootUpdateRejectsInvalidValue(t *testing.T) {
	ctx := context.Background()
	db := openTestDB(t)
	seedSyncRootForUpdate(t, db, "root-bad")

	bad := 5
	_, err := db.SyncRoots().Update(ctx, "root-bad", model.SyncRootUpdate{PollInterval: &bad})
	if err == nil {
		t.Fatal("pollInterval=5 应被拒绝（不静默钳制）")
	}
	if code := model.CodeOf(err); code != model.CodeParamOutOfRange {
		t.Fatalf("错误码应为 %s，got %s", model.CodeParamOutOfRange, code)
	}
	// 值没被写进去。
	stored, getErr := db.SyncRoots().Get(ctx, "root-bad")
	if getErr != nil {
		t.Fatalf("读回失败: %v", getErr)
	}
	if stored.PollInterval == bad {
		t.Fatal("非法值不应落库")
	}
}

// TestSyncRootUpdateNotFound 不存在的 id：errors.Is(err, store.ErrNodeNotFound) 且码为 404 语义。
func TestSyncRootUpdateNotFound(t *testing.T) {
	ctx := context.Background()
	db := openTestDB(t)
	rules := "*.tmp"

	_, err := db.SyncRoots().Update(ctx, "no-such-root", model.SyncRootUpdate{ExcludeRules: &rules})
	if err == nil {
		t.Fatal("不存在的同步盘应报错")
	}
	if !errors.Is(err, store.ErrNodeNotFound) {
		t.Fatalf("错误应可被 errors.Is(err, store.ErrNodeNotFound) 识别，got %v", err)
	}
	if code := model.CodeOf(err); code != model.CodeStoreNotFound {
		t.Fatalf("错误码应为 %s（API 层据此 404），got %s", model.CodeStoreNotFound, code)
	}
}

// TestSyncRootUpdateNotFoundEmptyBody 空 body + 不存在的 id 也必须返回同一类 not-found
// （否则 API 层对"空更新"和"有字段更新"要写两套 404 判定）。
func TestSyncRootUpdateNotFoundEmptyBody(t *testing.T) {
	db := openTestDB(t)
	_, err := db.SyncRoots().Update(context.Background(), "no-such-root", model.SyncRootUpdate{})
	if err == nil {
		t.Fatal("空更新 + 不存在的同步盘应报错")
	}
	if !errors.Is(err, store.ErrNodeNotFound) {
		t.Fatalf("错误应可被 errors.Is(err, store.ErrNodeNotFound) 识别，got %v", err)
	}
	if code := model.CodeOf(err); code != model.CodeStoreNotFound {
		t.Fatalf("错误码应为 %s，got %s", model.CodeStoreNotFound, code)
	}
}

// TestSyncRootUpdateEmptyID 空 ID 属于参数错误（不是"没找到"）。
func TestSyncRootUpdateEmptyID(t *testing.T) {
	db := openTestDB(t)
	rules := "*.tmp"
	_, err := db.SyncRoots().Update(context.Background(), "", model.SyncRootUpdate{ExcludeRules: &rules})
	if err == nil {
		t.Fatal("空 ID 应报错")
	}
	if code := model.CodeOf(err); code != model.CodeParamInvalid {
		t.Fatalf("错误码应为 %s，got %s", model.CodeParamInvalid, code)
	}
}
