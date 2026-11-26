// SPDX-License-Identifier: AGPL-3.0-or-later
// syncroots_pollinterval_test.go —— 落库路径不得改写轮询周期（P0 十七轮）。
//
// 背景：SyncRoots().Create 内部调用 model.NormalizeIntervals()。模型下限此前是
// 60，导致 API 接受的 10~59 被"偷偷改写"成 300（用户设 30s 实得 5min）。
// 本用例锁死修复后的语义：合法值原样落库，0/负回落 300，>3600 钳到 3600。
package sqlite

import (
	"context"
	"testing"

	"github.com/cloudsync/drive/internal/model"
)

// TestSyncRootCreateKeepsPollInterval 建盘落库后读回，周期必须与入参一致。
func TestSyncRootCreateKeepsPollInterval(t *testing.T) {
	ctx := context.Background()
	db := openTestDB(t)
	accID := seedAccount(t, db, "acc-poll", "ap")

	cases := []struct {
		id   string
		in   int
		want int
		why  string
	}{
		{"r30", 30, 30, "10~59 现在是合法值（旧下限 60 时代会被钳成 300）"},
		{"r10", 10, 10, "下限本身合法"},
		{"r59", 59, 59, "紧邻旧下限仍合法"},
		{"r90", 90, 90, "设置项默认值合法"},
		{"r0", 0, model.DefaultPollIntervalSec, "0 = 未设置 → 300"},
		{"rneg", -3, model.DefaultPollIntervalSec, "负数 → 300"},
		{"rbig", 99999, model.MaxPollIntervalSec, "超上限 → 3600"},
	}
	for _, tc := range cases {
		root := &model.SyncRoot{
			ID: tc.id, AccountID: accID,
			// CloudRelPath 每例唯一（idx_sync_roots_cloud: account_id+cloud_rel_path）。
			CloudRelPath: tc.id,
			LocalPath:    t.TempDir(),
			Direction:    model.DirBidir, DeletePolicy: model.DeleteMirror,
			State: model.SyncRootActive, PollInterval: tc.in,
		}
		if err := db.SyncRoots().Create(ctx, root); err != nil {
			t.Fatalf("建盘失败（%s）: %v", tc.why, err)
		}
		got, err := db.SyncRoots().Get(ctx, tc.id)
		if err != nil {
			t.Fatalf("读回失败（%s）: %v", tc.why, err)
		}
		if got.PollInterval != tc.want {
			t.Fatalf("PollInterval=%d 落库后应为 %d（%s），got %d",
				tc.in, tc.want, tc.why, got.PollInterval)
		}
	}
}
