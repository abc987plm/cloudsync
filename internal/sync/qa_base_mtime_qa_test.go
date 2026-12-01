// qa_base_mtime_qa_test.go：基线 MtimeCloud 单位口径的**因果链取证**（V5b / V2）。
//
// 为什么需要这一组：commit cad650d 去掉 `e.Mtime * 1000` 的理由是"若乘 1000，
// statecalc.matchesBase 的精确相等比较会让 cloudSameBase 恒假"。这句话是**可证伪**
// 的——本文件就是用 Compute（纯函数，无 IO、不读时钟）把"改前必假、改后为真"
// 逐条摆出来，而不是只依赖"某个用例变绿了"。
//
// 同时覆盖 V2 的另一面：云端时间未知（0）时，只要基线也是 0，就不会被判成
// "云端已变更"从而反复传输 —— 这正是 msOrZero 把零值归一为 0 而不留负数哨兵的
// 前提条件（0 是唯一能被两端一致写出的"未知"值）。
package sync

import (
	"testing"

	"github.com/cloudsync/drive/internal/model"
)

// qaBaseIn 构造一个"双端都在、无传输活动、已完整缓存"的输入。
//
// 刻意**不给哈希**：matchesBase 的规则是"哈希双方都非空时以哈希为准，否则退化为
// mtime 相等"。cad650d 的缺陷只在 mtime 兜底路径上发作（alist/部分云盘不下发哈希、
// 本地未哈希时就会走到这里），哈希在的时候乘 1000 根本不影响判定 —— 这一点必须
// 在推演里说清，否则"恒真恒假"的说法会被夸大成"所有驱动都坏"。
func qaBaseIn(mtimeLocal, mtimeCloud, baseLocal, baseCloud int64) StateInput {
	return StateInput{
		Direction:    model.DirBidir,
		DeletePolicy: model.DeleteMirror,
		LocalExists:  true,
		CloudExists:  true,
		MtimeLocal:   mtimeLocal,
		MtimeCloud:   mtimeCloud,
		SizeLocal:    10,
		SizeCloud:    10,
		CacheState:   model.CacheCached,
		Base: model.BaseVersion{
			MtimeLocal: baseLocal,
			MtimeCloud: baseCloud,
		},
	}
}

// TestQABaseCloudMtimeTimesThousandAlwaysSeesCloudChanged 是 cad650d 的核心推演。
//
// 三组对照（同一时刻 T，双端 mtime 完全相同）：
//   - 基线单位正确（= T）            → synced（cloudSameBase 为真）
//   - 基线写成 T*1000（缺陷形态）    → pending_download（cloudSameBase 恒假）
//   - 基线写成 T*1000 且哈希齐备     → synced（哈希路径短路，mtime 不参与）
//
// 第三组是必要的诚实性：它说明缺陷的**影响面**是"哈希缺失的 mtime 兜底路径"，
// 不是"所有场景"。修复仍然必要——alist 系驱动与未哈希条目正是这条路径的常客。
func TestQABaseCloudMtimeTimesThousandAlwaysSeesCloudChanged(t *testing.T) {
	const T = int64(1700000000000) // 毫秒（= 2023-11-14T22:13:20Z）

	// ① 单位正确：双端等于基线 → synced。
	if got := Compute(qaBaseIn(T, T, T, T)); got.State != model.StateSynced {
		t.Fatalf("基线单位正确时状态 = %s（reason=%s），期望 synced", got.State, got.Reason)
	}

	// ② 缺陷形态（Base.MtimeCloud = T*1000）：云端 mtime 与基线永不相等 → 判"云端已变"。
	in := qaBaseIn(T, T, T, T*1000)
	got := Compute(in)
	if got.State != model.StatePendingDownload {
		t.Fatalf("基线乘 1000 后状态 = %s（reason=%s），期望 pending_download"+
			"（这说明缺陷确实会让每次对账都重新排队下载）", got.State, got.Reason)
	}
	if got.Reason != reasonCloudChanged {
		t.Fatalf("基线乘 1000 后 reason = %q，期望 %q", got.Reason, reasonCloudChanged)
	}

	// ③ 哈希齐备时走哈希路径 → mtime 不参与，乘 1000 不影响（影响面限定）。
	inHash := qaBaseIn(T, T, T, T*1000)
	inHash.HashLocal, inHash.HashCloud, inHash.Base.Hash = "h1", "h1", "h1"
	if got := Compute(inHash); got.State != model.StateSynced {
		t.Fatalf("哈希齐备时状态 = %s（reason=%s），期望 synced —— "+
			"哈希优先规则应让 mtime 不参与判定", got.State, got.Reason)
	}
}

// TestQABaseCloudMtimeTimesThousandMasksRealCloudChange 是同一缺陷的**第二症状**：
// 不是"多传一次"，而是"真的变了也看不出来"。
//
// 云端 mtime 已经从 T 变成 T+5000（真的改了），若基线被写成 T*1000，
// cloudSameBase 仍是假 —— 结果**碰巧**还是会下载。所以缺陷的危险在于
// "判定逻辑与真实情况完全脱钩"：它恒判已变更，既无法区分"变了"和"没变"，
// 也让删除传播侧（cloudChangedSinceBase）把"云端没改"误判成"云端改了"。
func TestQABaseCloudMtimeTimesThousandMasksRealCloudChange(t *testing.T) {
	const T = int64(1700000000000)

	// 云端真变了 + 基线正确 → pending_download（正确行为）。
	real := qaBaseIn(T, T+5000, T, T)
	if got := Compute(real); got.State != model.StatePendingDownload {
		t.Fatalf("云端真变更（基线正确）状态 = %s，期望 pending_download", got.State)
	}
	// 云端真变了 + 基线乘 1000 → 仍 pending_download，但 reason 与"没变"时相同，
	// 即判定已丧失区分能力。
	broken := qaBaseIn(T, T+5000, T, T*1000)
	if got := Compute(broken); got.State != model.StatePendingDownload {
		t.Fatalf("云端真变更（基线乘 1000）状态 = %s，期望 pending_download", got.State)
	}
	// 云端没变 + 基线乘 1000 → 同样 pending_download（无法区分）。这就是"恒已变更"。
	unchanged := qaBaseIn(T, T, T, T*1000)
	if Compute(unchanged).State != Compute(broken).State {
		t.Fatal("基线乘 1000 时，'云端变了'与'云端没变'的判定结果应完全相同（恒已变更）")
	}
}

// TestQABaseCloudMtimeTimesThousandPoisonsDeletePropagation 覆盖 cloudChangedSinceBase
// 这条消费链（删除传播的冲突判定）。
//
// 场景：本地删除 + 云端其实没改。基线正确 → 应走"传播删除"（pending_delete）；
// 基线乘 1000 → cloudChangedSinceBase 恒真 → 误判成"删除 vs 修改"冲突。
// 这是"误判冲突"这个症状的具体落点，比"重复传输"更难被发现（会多出冲突记录）。
func TestQABaseCloudMtimeTimesThousandPoisonsDeletePropagation(t *testing.T) {
	const T = int64(1700000000000)

	del := qaBaseIn(T, T, T, T)
	del.LocalExists = false // 本地已删，云端还在且未改

	if got := Compute(del); got.State != model.StatePendingDelete {
		t.Fatalf("本地删除 + 云端未改（基线正确）状态 = %s（reason=%s），期望 pending_delete",
			got.State, got.Reason)
	}

	delBroken := del
	delBroken.Base.MtimeCloud = T * 1000
	if got := Compute(delBroken); got.State != model.StateConflict {
		t.Fatalf("基线乘 1000 时状态 = %s（reason=%s），期望 conflict —— "+
			"cloudChangedSinceBase 恒真会把'云端没改'误判成'删除 vs 修改'",
			got.State, got.Reason)
	}
}

// TestQAZeroCloudMtimeConvergesInsteadOfLooping 覆盖 V2 的收敛性：
// 云端时间未知（0）且基线也是 0 时，状态必须是 synced，不能反复待下载。
//
// 为什么这条对 msOrZero 的零值归一化是关键护栏：只有当驱动**稳定**输出 0，
// 基线才会被写成 0，下一轮 0 == 0 才收敛。若驱动输出 -6795364578871（零值
// UnixMilli）这类哨兵，虽然自身也"稳定"，但 0 在 reconcile 里是"未知"的
// 唯一表示（reconcile.go:1511 `it.dirMtime != 0`），两套语义混用会让
// 目录跳过与文件判定对同一份数据给出不同结论。
func TestQAZeroCloudMtimeConvergesInsteadOfLooping(t *testing.T) {
	const T = int64(1700000000000)

	// 云端时间未知（0），基线也写成 0（上一轮成功传输后的落库形态）。
	in := qaBaseIn(T, 0, T, 0)
	if got := Compute(in); got.State != model.StateSynced {
		t.Fatalf("云端时间未知且基线为 0 时状态 = %s（reason=%s），期望 synced"+
			"（否则每轮都会重传）", got.State, got.Reason)
	}

	// 反例说明为什么不能用负数哨兵：基线若被写成零值 UnixMilli（缺陷形态），
	// 与 truth 值 0 不等 → 恒判云端已变更。这一条锁住"零值必须归一为 0"。
	const zeroValueUnixMilli = int64(-6795364578871)
	if got := Compute(qaBaseIn(T, 0, T, zeroValueUnixMilli)); got.State != model.StatePendingDownload {
		t.Fatalf("基线为 -6795364578871 时状态 = %s，期望 pending_download"+
			"（证明负数哨兵确实会打破收敛）", got.State)
	}
}
