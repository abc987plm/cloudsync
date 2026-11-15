package sync

// statecalc_test.go：Compute 的验收测试（T-13，FR-71 / SRS §7.1）。
//
// 验收①：11 态在受控条件下全部可构造（11 个用例，表驱动）。
// 验收②：Compute 纯函数——同一批随机输入快照跑 1000 次结果逐字段一致。
// 验收④：状态优先级与 SRS §7.1 完全一致——优先级链逐行硬编码断言
//         （照抄 SRS 原文，不凭记忆）+ 可构造共存对的裁决断言。

import (
	"math/rand"
	"testing"

	"github.com/cloudsync/drive/internal/model"
)

// srsPriorityChain 是 SRS §7.1 原文的优先级链（逐字符照抄，禁止"默写"）：
// `failed > conflict > downloading > uploading > pending_download >
//
//	pending_upload > pending_delete > ignored > synced > cloud_only > local_only`
var srsPriorityChain = []model.SyncState{
	model.StateFailed,
	model.StateConflict,
	model.StateDownloading,
	model.StateUploading,
	model.StatePendingDownload,
	model.StatePendingUpload,
	model.StatePendingDelete,
	model.StateIgnored,
	model.StateSynced,
	model.StateCloudOnly,
	model.StateLocalOnly,
}

// TestAcceptance4ChainOrderMatchesSRS 验收④-a：链上每一行都严格递减优先级，
// 且与 model.statePriority（SDD 落地）逐位一致。
func TestAcceptance4ChainOrderMatchesSRS(t *testing.T) {
	if len(srsPriorityChain) != 11 {
		t.Fatalf("SRS 链应有 11 态，实际 %d", len(srsPriorityChain))
	}
	for i := 1; i < len(srsPriorityChain); i++ {
		prev, cur := srsPriorityChain[i-1], srsPriorityChain[i]
		if prev.Priority() >= cur.Priority() {
			t.Fatalf("SRS §7.1 链第 %d 行断裂: %s(%d) 应严格优先于 %s(%d)",
				i, prev, prev.Priority(), cur, cur.Priority())
		}
	}
}

// TestAcceptance4CoexistencePairs 验收④-b：多信号共存时 Compute 取链上最高档。
//
// 每行 = 一对"共存信号 → 期望裁决"；只构造语义上可能同时成立的组合
// （Task 是单值维度，running/queued 不能同时是上传与下载，这类组合
// 通过跨档位的等价构造覆盖，如 running_download vs 本地变更）。
func TestAcceptance4CoexistencePairs(t *testing.T) {
	base := func(mut func(*StateInput)) StateInput {
		in := StateInput{
			Direction:    model.DirBidir,
			DeletePolicy: model.DeleteMirror,
			LocalExists:  true,
			CloudExists:  true,
			MtimeLocal:   1000,
			MtimeCloud:   1000,
			SizeLocal:    10,
			SizeCloud:    10,
			Base:         model.BaseVersion{MtimeLocal: 1000, MtimeCloud: 1000},
		}
		if mut != nil {
			mut(&in)
		}
		return in
	}

	cases := []struct {
		name string
		in   StateInput
		want model.SyncState
	}{
		{
			// failed > conflict（链第 1 > 2 行）
			name: "failed_beats_conflict",
			in: base(func(i *StateInput) {
				i.Task = model.SubFailed
				i.ConflictOpen = true
			}),
			want: model.StateFailed,
		},
		{
			// conflict > downloading（第 2 > 3 行）
			name: "conflict_beats_downloading",
			in: base(func(i *StateInput) {
				i.ConflictOpen = true
				i.Task = model.SubRunning
				i.TaskKind = model.TransferDownload
			}),
			want: model.StateConflict,
		},
		{
			// downloading > pending_upload（第 3 > 6 行：执行中下载压过本地变更指纹）
			name: "downloading_beats_pending_upload",
			in: base(func(i *StateInput) {
				i.Task = model.SubRunning
				i.TaskKind = model.TransferDownload
				i.MtimeLocal = 2000 // 本地已变，指纹本会判 pending_upload
			}),
			want: model.StateDownloading,
		},
		{
			// uploading > pending_upload（第 4 > 6 行）
			name: "uploading_beats_pending_upload",
			in: base(func(i *StateInput) {
				i.Task = model.SubRunning
				i.TaskKind = model.TransferUpload
				i.MtimeLocal = 2000
			}),
			want: model.StateUploading,
		},
		{
			// pending_upload > pending_delete（第 6 > 7 行：排队上传压过删除场景）
			name: "pending_upload_beats_pending_delete",
			in: base(func(i *StateInput) {
				i.Task = model.SubQueued
				i.TaskKind = model.TransferUpload
				i.LocalExists = false // 本地已删，删除场景本会判 pending_delete
			}),
			want: model.StatePendingUpload,
		},
		{
			// pending_delete > ignored（第 7 > 8 行）
			name: "pending_delete_beats_ignored",
			in: base(func(i *StateInput) {
				i.LocalExists = false
				i.ExcludedBy = "builtin:/.cloudsync-trash/"
			}),
			want: model.StatePendingDelete,
		},
		{
			// ignored > synced（第 8 > 9 行：指纹一致也以已忽略为准）
			name: "ignored_beats_synced",
			in: base(func(i *StateInput) {
				i.ExcludedBy = "user:*.tmp"
			}),
			want: model.StateIgnored,
		},
	}

	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			got := Compute(tc.in)
			if got.State != tc.want {
				t.Fatalf("共存裁决错误: want=%s got=%s (reason=%s)", tc.want, got.State, got.Reason)
			}
		})
	}
}

// TestAcceptance1AllElevenStatesConstructible 验收①：11 态逐一受控构造。
func TestAcceptance1AllElevenStatesConstructible(t *testing.T) {
	cases := []struct {
		state model.SyncState
		in    StateInput
	}{
		{
			// synced：双端一致且等于基线
			state: model.StateSynced,
			in: StateInput{
				Direction: model.DirBidir, LocalExists: true, CloudExists: true,
				MtimeLocal: 100, MtimeCloud: 100, SizeLocal: 5, SizeCloud: 5,
				HashLocal: "h1", HashCloud: "h1",
				Base: model.BaseVersion{MtimeLocal: 100, MtimeCloud: 100, Hash: "h1"},
			},
		},
		{
			// cloud_only：up_only + 仅云端（仅更新索引，不下载）
			state: model.StateCloudOnly,
			in: StateInput{
				Direction: model.DirUpOnly, LocalExists: false, CloudExists: true,
				MtimeCloud: 200, SizeCloud: 7,
			},
		},
		{
			// cloud_only（已同步占位）：基线在 + 缓存已释放 → FR-44 淘汰语义
			state: model.StateCloudOnly,
			in: StateInput{
				Direction: model.DirBidir, LocalExists: false, CloudExists: true,
				MtimeCloud: 100, SizeCloud: 5,
				Base:       model.BaseVersion{MtimeLocal: 100, MtimeCloud: 100},
				CacheState: model.CacheUncached,
			},
		},
		{
			// local_only：down_only + 仅本地（不上传，UI 标注未同步）
			state: model.StateLocalOnly,
			in: StateInput{
				Direction: model.DirDownOnly, LocalExists: true, CloudExists: false,
				MtimeLocal: 300, SizeLocal: 9,
			},
		},
		{
			// pending_download：排队下载
			state: model.StatePendingDownload,
			in: StateInput{
				Direction: model.DirBidir, LocalExists: false, CloudExists: true,
				MtimeCloud: 400, SizeCloud: 3,
				Task:     model.SubQueued,
				TaskKind: model.TransferDownload,
			},
		},
		{
			// pending_upload：本地已变、云端等于基线 → 待上传
			state: model.StatePendingUpload,
			in: StateInput{
				Direction: model.DirBidir, LocalExists: true, CloudExists: true,
				MtimeLocal: 500, MtimeCloud: 100, SizeLocal: 6, SizeCloud: 5,
				Base: model.BaseVersion{MtimeLocal: 100, MtimeCloud: 100, Hash: "h1"},
			},
		},
		{
			// downloading：执行中下载
			state: model.StateDownloading,
			in: StateInput{
				Direction: model.DirBidir, LocalExists: false, CloudExists: true,
				MtimeCloud: 600, SizeCloud: 4,
				Task:     model.SubRunning,
				TaskKind: model.TransferDownload,
			},
		},
		{
			// uploading：执行中上传
			state: model.StateUploading,
			in: StateInput{
				Direction: model.DirBidir, LocalExists: true, CloudExists: true,
				MtimeLocal: 700, SizeLocal: 8,
				Task:     model.SubRunning,
				TaskKind: model.TransferUpload,
			},
		},
		{
			// conflict：双端均偏离基线且指纹不同
			state: model.StateConflict,
			in: StateInput{
				Direction: model.DirBidir, LocalExists: true, CloudExists: true,
				MtimeLocal: 800, MtimeCloud: 900, SizeLocal: 11, SizeCloud: 12,
				Base: model.BaseVersion{MtimeLocal: 100, MtimeCloud: 100},
			},
		},
		{
			// failed：任务子状态 = 重试耗尽
			state: model.StateFailed,
			in: StateInput{
				Direction: model.DirBidir, LocalExists: true, CloudExists: true,
				Task: model.SubFailed,
			},
		},
		{
			// ignored：排除规则命中
			state: model.StateIgnored,
			in: StateInput{
				Direction: model.DirBidir, LocalExists: true, CloudExists: true,
				ExcludedBy: "builtin:/.cloudsync-trash/",
			},
		},
		{
			// pending_delete：曾同步 + 本地已删 + mirror → 待删除裁决
			state: model.StatePendingDelete,
			in: StateInput{
				Direction: model.DirBidir, DeletePolicy: model.DeleteMirror,
				LocalExists: false, CloudExists: true,
				MtimeCloud: 100, SizeCloud: 5,
				Base: model.BaseVersion{MtimeLocal: 100, MtimeCloud: 100, Hash: "h1"},
			},
		},
	}

	seen := make(map[model.SyncState]bool, len(cases))
	for _, tc := range cases {
		got := Compute(tc.in)
		if got.State != tc.state {
			t.Errorf("构造 %s 失败: got=%s reason=%s", tc.state, got.State, got.Reason)
			continue
		}
		if seen[tc.state] && tc.state != model.StateCloudOnly {
			t.Errorf("状态 %s 被重复构造（用例应一一对应）", tc.state)
		}
		seen[tc.state] = true
	}
	for _, s := range srsPriorityChain {
		if !seen[s] {
			t.Errorf("11 态未全覆盖: 缺 %s", s)
		}
	}
}

// TestAcceptance2ComputeIsPureFunction 验收②：同输入 1000 次同输出。
//
// rand 仅在测试侧造输入（固定种子）；Compute 本身不接触任何随机源。
func TestAcceptance2ComputeIsPureFunction(t *testing.T) {
	rng := rand.New(rand.NewSource(42)) //nolint:gosec // 固定种子保证可复现

	dirs := []model.Direction{model.DirBidir, model.DirUpOnly, model.DirDownOnly}
	policies := []model.DeletePolicy{model.DeleteMirror, model.DeleteSafe, model.DeleteNever}
	subs := []model.TransferSubState{
		model.SubIdle, model.SubQueued, model.SubRunning, model.SubDone, model.SubFailed, model.SubCanceled,
	}
	kinds := []model.TransferKind{model.TransferUpload, model.TransferDownload}
	caches := []model.CacheState{model.CacheUncached, model.CachePartial, model.CacheCached}
	states := srsPriorityChain

	// 造 1000 份受约束的随机输入（状态组合有语义的子空间）。
	inputs := make([]StateInput, 0, 1000)
	for len(inputs) < 1000 {
		st := states[rng.Intn(len(states))]
		in := StateInput{
			Direction:    dirs[rng.Intn(len(dirs))],
			DeletePolicy: policies[rng.Intn(len(policies))],
			LocalExists:  rng.Intn(2) == 0,
			CloudExists:  rng.Intn(2) == 0,
			MtimeLocal:   int64(rng.Intn(3)) * 100,
			MtimeCloud:   int64(rng.Intn(3)) * 100,
			SizeLocal:    int64(rng.Intn(3)),
			SizeCloud:    int64(rng.Intn(3)),
			Task:         subs[rng.Intn(len(subs))],
			TaskKind:     kinds[rng.Intn(len(kinds))],
			CacheState:   caches[rng.Intn(len(caches))],
			// Base 用 mtime 维度（100/0/…），让"哪侧变了"有可判定的锚点。
			Base: model.BaseVersion{
				MtimeLocal: int64(rng.Intn(2)) * 100,
				MtimeCloud: int64(rng.Intn(2)) * 100,
			},
		}
		// 按目标态定向约束（构造该态的典型前件，其余字段保持随机）。
		switch st {
		case model.StateFailed:
			in.Task = model.SubFailed
		case model.StateConflict:
			in.ConflictOpen = true
		case model.StateDownloading:
			in.Task, in.TaskKind = model.SubRunning, model.TransferDownload
		case model.StateUploading:
			in.Task, in.TaskKind = model.SubRunning, model.TransferUpload
		case model.StatePendingDownload:
			in.Task, in.TaskKind = model.SubQueued, model.TransferDownload
		case model.StatePendingUpload:
			in.Task, in.TaskKind = model.SubQueued, model.TransferUpload
		case model.StateIgnored:
			in.ExcludedBy = "user:*"
		}
		inputs = append(inputs, in)
	}

	// 首轮快照。
	snapshot := make([]StateResult, len(inputs))
	for i, in := range inputs {
		snapshot[i] = Compute(in)
	}

	// 复跑 999 轮：结果必须逐字段一致（确定性函数）。
	for round := 1; round < 1000; round++ {
		for i, in := range inputs {
			got := Compute(in)
			if got != snapshot[i] {
				t.Fatalf("第 %d 轮输入 #%d 结果漂移: want=%+v got=%+v",
					round, i, snapshot[i], got)
			}
		}
	}
	t.Logf("1000 输入 × 1000 轮确定性校验通过")
}

// TestComputeDirectionMatrix 覆盖 SDD §9.2 方向矩阵的边界格（down_only/up_only 删除语义）。
func TestComputeDirectionMatrix(t *testing.T) {
	base := model.BaseVersion{MtimeLocal: 100, MtimeCloud: 100, Hash: "h1"}

	cases := []struct {
		name string
		in   StateInput
		want model.SyncState
	}{
		{
			// down_only 本地删除 → 不传播，标 local_only（§9.2 第 3 行第 4 列）
			name: "down_only_local_delete_keeps_local_only",
			in: StateInput{
				Direction: model.DirDownOnly, DeletePolicy: model.DeleteMirror,
				LocalExists: false, CloudExists: true, MtimeCloud: 100, SizeCloud: 5, Base: base,
			},
			want: model.StateLocalOnly,
		},
		{
			// up_only 云端删除 → 本地保留，标 local_only（§9.2 第 6 行第 3 列）
			name: "up_only_cloud_delete_keeps_local",
			in: StateInput{
				Direction: model.DirUpOnly, DeletePolicy: model.DeleteMirror,
				LocalExists: true, CloudExists: false, MtimeLocal: 100, SizeLocal: 5, Base: base,
			},
			want: model.StateLocalOnly,
		},
		{
			// up_only 云端修改 → 仅更新索引 cloud_only（§9.2 第 5 行第 3 列）
			name: "up_only_cloud_change_stays_cloud_only",
			in: StateInput{
				Direction: model.DirUpOnly, LocalExists: true, CloudExists: true,
				MtimeLocal: 100, MtimeCloud: 200, SizeLocal: 5, SizeCloud: 6, Base: base,
			},
			want: model.StateCloudOnly,
		},
		{
			// no_delete 本地删除 → 云端保留 → cloud_only
			name: "no_delete_local_delete_keeps_cloud",
			in: StateInput{
				Direction: model.DirBidir, DeletePolicy: model.DeleteNever,
				LocalExists: false, CloudExists: true, MtimeCloud: 100, SizeCloud: 5, Base: base,
			},
			want: model.StateCloudOnly,
		},
		{
			// 首同步双端非空且指纹不同 → 冲突判定（Q11，不静默覆盖）
			name: "no_base_both_exist_diff_fingerprint_conflict",
			in: StateInput{
				Direction: model.DirBidir, LocalExists: true, CloudExists: true,
				MtimeLocal: 100, MtimeCloud: 200, SizeLocal: 5, SizeCloud: 6,
			},
			want: model.StateConflict,
		},
		{
			// down_only 本地修改 → 保持 local_only（§9.2 第 2 行第 4 列）
			name: "down_only_local_change_stays_local_only",
			in: StateInput{
				Direction: model.DirDownOnly, LocalExists: true, CloudExists: true,
				MtimeLocal: 300, MtimeCloud: 100, SizeLocal: 5, SizeCloud: 5, Base: base,
			},
			want: model.StateLocalOnly,
		},
	}

	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			if got := Compute(tc.in); got.State != tc.want {
				t.Fatalf("want=%s got=%s reason=%s", tc.want, got.State, got.Reason)
			}
		})
	}
}
