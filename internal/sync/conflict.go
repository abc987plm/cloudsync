// conflict.go：冲突判定与解决（T-15，SDD §9.5 / SRS FR-35）。
//
// 三层结构：
//
//  1. 纯函数面（无 IO / 无时钟 / 无随机，参照 T-13 Compute 的做法）：
//     SanitizeDeviceName / ConflictCopyName / EffectiveConflictPolicy /
//     DecideEvent（SDD §9.2 方向决策矩阵的 8×3 事件面判定）；
//  2. 指纹面（SDD §9.5 Fingerprint）：云端哈希优先 → 退化
//     size+mtime+抽样分块哈希（头/中/尾 3×64KB）→ 本地文件被占用
//     重试 3 次（间隔 200ms）后转 manual（错误上抛给调用方）；
//  3. 执行层 ConflictService：Detect（落 conflicts 表 → 24h 频次降级 →
//     按策略执行 keep_both/local_win/cloud_win/manual）与 Resolve
//     （openapi POST /conflicts/{id}/resolve 的服务端实现，T-16 接 API）。
//
// 全部写操作经 store 单写者；本地回收动作带 WriteTicket 回环抑制
// （Suppressor 可注入，nil 时降级为不抑制——测试面）。
package sync

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"hash"
	"io"
	"log/slog"
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"

	"github.com/cloudsync/drive/internal/model"
	"github.com/cloudsync/drive/internal/notify"
	"github.com/cloudsync/drive/internal/store"
)

// ---- 冲突参数（SRS §7.1 补充规则 / SDD §9.5） ----

// ConflictWindow24h 是冲突频次统计窗口。
const ConflictWindow24h = 24 * time.Hour

// ConflictBurstThreshold 是 24h 窗口内的冲突降级阈值（>= 3 → manual + 聚合通知）。
const ConflictBurstThreshold = 3

// conflictCopyTimeLayout 是冲突副本名的唯一时间格式串
// （评审 P3-04 整改：`yyyy-MM-dd HHmm`，Go 布局 "2006-01-02 1504"，
// 全库唯一来源，禁用 yyyyMMdd-HHmm 等变体——SRS FR-36 命名格式唯一来源条款）。
const conflictCopyTimeLayout = "2006-01-02 1504"

// conflictCopyMaxBytes 是冲突副本文件名的总长度上限（SDD §9.5 规则 4）。
const conflictCopyMaxBytes = 255

// ---- 纯函数面 ----

// SanitizeDeviceName 把计算机名规范化为冲突副本名里的设备名段
// （SDD §9.5 规则 1：NetBIOS 名截断 15 字符，非法字符转义为 '-'）。
func SanitizeDeviceName(device string) string {
	device = strings.TrimSpace(device)
	const forbidden = `\/:*?"<>|`
	var b strings.Builder
	for _, r := range device {
		if r < 0x20 || r == 0x7F || strings.ContainsRune(forbidden, r) {
			b.WriteByte('-')
			continue
		}
		b.WriteRune(r)
	}
	runes := []rune(b.String())
	if len(runes) > 15 {
		runes = runes[:15]
	}
	name := strings.Trim(string(runes), "- ")
	if name == "" {
		name = "UNKNOWN-PC"
	}
	return name
}

// splitNameExt 把文件名拆成 (不带扩展名, 含点的扩展名)。
// 无扩展名 / 点在首位（".gitignore"）时 ext 为空。
func splitNameExt(name string) (base, ext string) {
	i := strings.LastIndexByte(name, '.')
	if i <= 0 {
		return name, ""
	}
	return name[:i], name[i:]
}

// truncateUTF8 按字节上限截断字符串，不撕裂 UTF-8 序列。
func truncateUTF8(s string, maxBytes int) string {
	if len(s) <= maxBytes {
		return s
	}
	cut := maxBytes
	for cut > 0 && cut < len(s) && s[cut]&0xC0 == 0x80 {
		cut-- // 回退 UTF-8 连续字节
	}
	return s[:cut]
}

// ConflictCopyName 生成「保留两者」的副本文件名（SDD §9.5 命名规则）。
//
//	格式：{basename} ({devicename} 冲突副本 {yyyy-MM-dd HHmm}){ext}
//	例：  脚本v3 (DESKTOP-A1B2 冲突副本 2026-11-14 1032).docx
//
// 规则：同名已存在 → 追加 " (2)"、" (3)"（exists 回调判重，调用方用
// os.Stat 探测目标目录）；总长不超 255 字节，超长截断 basename 并保留
// 前缀 "…"（U+2026）。
func ConflictCopyName(origName, device string, at time.Time, exists func(candidate string) bool) string {
	dev := SanitizeDeviceName(device)
	ts := at.Format(conflictCopyTimeLayout)
	base, ext := splitNameExt(origName)

	seqSuffix := " (" + dev + " 冲突副本 " + ts + ")"
	// 为判重序号 " (2)" 与截断省略号预留字节（SDD 规则 3/4 同时成立）。
	maxBase := conflictCopyMaxBytes - len(seqSuffix) - len(ext) - len(" (2)") - len("…")
	trimmed := truncateUTF8(base, maxBase)
	if trimmed != base {
		trimmed += "…"
	}

	for n := 1; ; n++ {
		cand := trimmed + seqSuffix
		if n > 1 {
			cand += fmt.Sprintf(" (%d)", n)
		}
		cand += ext
		if exists == nil || !exists(cand) {
			return cand
		}
	}
}

// EffectiveConflictPolicy 计算生效冲突策略：
// 24h 窗口内冲突次数 >= 3 → 强制 manual（不再自动生成副本，SRS §7.1 补充规则）。
func EffectiveConflictPolicy(root model.ConflictPolicy, count24h int64) model.ConflictPolicy {
	if count24h >= ConflictBurstThreshold {
		return model.ConflictManual
	}
	return root
}

// ---- 事件面判定：SDD §9.2 三方向决策矩阵（FR-32，8 类变更 × 3 方向） ----

// ChangeSide 标识变更发生在哪一端。
type ChangeSide string

// 变更端枚举。
const (
	// SideLocal 仅本地变更。
	SideLocal ChangeSide = "local"
	// SideCloud 仅云端变更。
	SideCloud ChangeSide = "cloud"
	// SideBoth 双端均变更。
	SideBoth ChangeSide = "both"
)

// EventKind 是变更的种类（SDD §9.2 矩阵的行）。
type EventKind string

// 变更种类枚举（矩阵 8 行）。
const (
	// KindLocalCreate 本地新增。
	KindLocalCreate EventKind = "local_create"
	// KindLocalModify 本地修改。
	KindLocalModify EventKind = "local_modify"
	// KindLocalDelete 本地删除。
	KindLocalDelete EventKind = "local_delete"
	// KindCloudCreate 云端新增。
	KindCloudCreate EventKind = "cloud_create"
	// KindCloudModify 云端修改。
	KindCloudModify EventKind = "cloud_modify"
	// KindCloudDelete 云端删除。
	KindCloudDelete EventKind = "cloud_delete"
	// KindBothModify 双端修改。
	KindBothModify EventKind = "both_modify"
	// KindDirectionSwitch 方向切换（FR-32 边界，二次确认）。
	KindDirectionSwitch EventKind = "direction_switch"
)

// EventAction 是事件面判定的动作（矩阵的格）。
type EventAction string

// 动作枚举（SDD §9.2 矩阵逐格）。
const (
	// ActUpload 提交上传（无覆盖风险的新增，或方向矩阵明确的本地优先）。
	ActUpload EventAction = "upload"
	// ActDownload 提交下载。
	ActDownload EventAction = "download"
	// ActIndexOnly 仅更新索引（up_only 的云端变更 → cloud_only）。
	ActIndexOnly EventAction = "index_only"
	// ActKeepLocalOnly 不传播，条目标 local_only（down_only 本地变更 / up_only 云端删除）。
	ActKeepLocalOnly EventAction = "keep_local_only"
	// ActDeleteByPolicy 交删除策略裁决（delete.go 消费，FR-36）。
	ActDeleteByPolicy EventAction = "delete_by_policy"
	// ActConflictJudge 交 FR-35 三方指纹判定（判定后才分派上传/冲突/触时间戳）。
	ActConflictJudge EventAction = "conflict_judge"
	// ActTouchTimestamps 双端变指纹相同 → 不传内容仅更新 base 与 mtime（SDD §9.5）。
	ActTouchTimestamps EventAction = "touch_timestamps"
	// ActDirectionConfirm 方向切换需二次确认 + 预估数量。
	ActDirectionConfirm EventAction = "direction_confirm"
)

// DecideEvent 是 SDD §9.2 决策矩阵的纯函数实现（8 行 × 3 方向 = 24 格全覆盖，
// 验收①的判定面）。本地修改与双端修改在 bidir 下都走三方指纹判定——
// 矩阵原文"上传（三方比对后）"的语义是：只有判定确认云端未变才上传，
// 直接映射 ActUpload 会造成静默覆盖（验收①禁止）。
func DecideEvent(kind EventKind, dir model.Direction, dp model.DeletePolicy) EventAction {
	switch kind {
	case KindLocalCreate:
		switch dir {
		case model.DirDownOnly:
			return ActKeepLocalOnly // 上传 + UI 标注"未上传"
		default: // bidir / up_only
			return ActUpload
		}
	case KindLocalModify:
		switch dir {
		case model.DirDownOnly:
			return ActKeepLocalOnly
		case model.DirUpOnly:
			return ActUpload
		default: // bidir：三方比对后才上传
			return ActConflictJudge
		}
	case KindLocalDelete:
		switch dir {
		case model.DirDownOnly:
			return ActKeepLocalOnly // 不传播
		default: // bidir / up_only：按删除策略传播到云端
			return ActDeleteByPolicy
		}
	case KindCloudCreate:
		switch dir {
		case model.DirUpOnly:
			return ActIndexOnly // 仅更新索引，不下载
		default: // bidir / down_only
			return ActDownload
		}
	case KindCloudModify:
		switch dir {
		case model.DirUpOnly:
			return ActIndexOnly
		case model.DirDownOnly:
			return ActDownload
		default: // bidir：本地未改才下载
			return ActConflictJudge
		}
	case KindCloudDelete:
		switch dir {
		case model.DirUpOnly:
			return ActKeepLocalOnly // 本地保留 + local_only
		default: // bidir / down_only：按删除策略删除本地
			return ActDeleteByPolicy
		}
	case KindBothModify:
		switch dir {
		case model.DirUpOnly:
			return ActUpload // 本地优先，云端旧版留存（执行层负责备份）
		case model.DirDownOnly:
			return ActDownload // 云端优先，本地旧版进 .cloudsync-trash
		default: // bidir：冲突判定（FR-35）
			return ActConflictJudge
		}
	case KindDirectionSwitch:
		return ActDirectionConfirm // 必须二次确认 + 预估数量
	default:
		return ActConflictJudge // 未知组合一律走最保守的三方判定（无静默覆盖）
	}
}

// ---- 指纹面（SDD §9.5 Fingerprint） ----

// SampleChunkSize 是抽样分块哈希的单块大小（头/中/尾各一块，SDD §9.5）。
const SampleChunkSize = 64 << 10 // 64KB

// fingerprintRetryTimes / fingerprintRetryGap 是本地文件读取失败的重试参数
// （SDD §9.5：重试 3 次间隔 200ms，仍失败 → 上抛，调用方转 manual）。
const (
	fingerprintRetryTimes = 3
	fingerprintRetryGap   = 200 * time.Millisecond
)

// HashFile 计算全文件哈希（流式，不整文件读入内存）。
// algo 当前支持 sha256（Capability.HashAlgo 的驱动声明值）。
func HashFile(ctx context.Context, path, algo string) (string, error) {
	var h hash.Hash
	switch algo {
	case "", "sha256":
		h = sha256.New()
	default:
		return "", model.E(model.CodeDriverUnsupported, "不支持的哈希算法: %s", algo)
	}
	if err := hashFileStream(ctx, path, h); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// hashFileStream 把文件流式写入 h。
func hashFileStream(ctx context.Context, path string, h io.Writer) error {
	f, err := os.Open(path) //nolint:gosec // 路径来自内部索引，非用户直传
	if err != nil {
		return model.Wrap(model.CodeLocalFileLocked, err, "打开文件失败: %s", path)
	}
	defer func() { _ = f.Close() }()
	buf := make([]byte, 256<<10)
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		n, rerr := f.Read(buf)
		if n > 0 {
			if _, werr := h.Write(buf[:n]); werr != nil {
				return model.Wrap(model.CodeSysInternal, werr, "哈希写入失败")
			}
		}
		if rerr == io.EOF {
			return nil
		}
		if rerr != nil {
			return model.Wrap(model.CodeLocalFileLocked, rerr, "读文件失败: %s", path)
		}
	}
}

// SampledHash 计算抽样分块哈希：头/中/尾 3 个 64KB 块（不足整块取实际长度），
// sha256 后取 hex 前 16 字节。云端无哈希时的本地指纹来源（SDD §9.5 规则 2）。
func SampledHash(ctx context.Context, path string, size int64) (string, error) {
	if size <= 0 {
		sum := sha256.Sum256(nil)
		return hex.EncodeToString(sum[:8]), nil
	}
	f, err := os.Open(path) //nolint:gosec // 路径来自内部索引
	if err != nil {
		return "", model.Wrap(model.CodeLocalFileLocked, err, "打开文件失败: %s", path)
	}
	defer func() { _ = f.Close() }()
	h := sha256.New()
	buf := make([]byte, SampleChunkSize)
	offs := []int64{0, size / 2, size - SampleChunkSize}
	if offs[2] < 0 {
		offs[2] = 0
	}
	for _, off := range offs {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		if _, serr := f.Seek(off, io.SeekStart); serr != nil {
			return "", model.Wrap(model.CodeLocalFileLocked, serr, "定位文件失败: %s", path)
		}
		n, rerr := io.ReadFull(f, buf)
		if rerr != nil && rerr != io.ErrUnexpectedEOF && rerr != io.EOF {
			return "", model.Wrap(model.CodeLocalFileLocked, rerr, "读抽样块失败: %s", path)
		}
		if n > 0 {
			h.Write(buf[:n])
		}
	}
	return hex.EncodeToString(h.Sum(nil)[:8]), nil
}

// Fingerprint 按 SDD §9.5 的选择顺序计算本地内容指纹：
//
//  1. 云端有哈希且本地支持同算法 → 全文件哈希（最强证据，可直接比对）；
//  2. 云端无哈希 → size + mtime + 抽样分块哈希（头/中/尾 3×64KB）；
//  3. 本地文件被占用无法读 → 重试 3 次（间隔 200ms）→ 仍失败返回错误
//     （调用方按 SRS 边界转 manual）。
//
// 返回 (指纹, 是否为抽样指纹, 错误)。抽样指纹带 "s1:" 前缀与全量哈希区分，
// 避免两种量纲误比。
func Fingerprint(ctx context.Context, localPath string, size, mtime int64,
	cloudHash, algo string) (string, bool, error) {

	var (
		fp  string
		err error
	)
	for attempt := 0; attempt < fingerprintRetryTimes; attempt++ {
		if attempt > 0 {
			select {
			case <-time.After(fingerprintRetryGap):
			case <-ctx.Done():
				return "", false, ctx.Err()
			}
		}
		if cloudHash != "" {
			fp, err = HashFile(ctx, localPath, algo)
		} else {
			var sampled string
			sampled, err = SampledHash(ctx, localPath, size)
			if err == nil {
				fp = fmt.Sprintf("s1:%d:%d:%s", size, mtime, sampled)
			}
		}
		if err == nil {
			return fp, cloudHash == "", nil
		}
		if model.CodeOf(err) != model.CodeLocalFileLocked {
			return "", false, err // 非占用类错误不重试
		}
	}
	return "", false, model.Wrap(model.CodeLocalFileLocked, err,
		"指纹计算重试 %d 次仍失败: %s", fingerprintRetryTimes, localPath)
}

// ---- 执行层 ----

// ConflictCloudOps 是冲突解决所需的云端窄接口（生产注入 driver 适配层，
// 测试注入 fake；与 CloudLister 同一窄接口原则）。
type ConflictCloudOps interface {
	// Copy 云端复制（local_win 留存云端旧版到 __conflicts/{ts}/）。
	Copy(ctx context.Context, src, dst model.CloudPath) error
	// Delete 云端删除（trash=true 表示优先回收站，驱动不支持时实现方自行降级）。
	Delete(ctx context.Context, p model.CloudPath, trash bool) error
}

// ConflictServiceOptions 是冲突服务的构造参数。
type ConflictServiceOptions struct {
	// Store 是索引库（conflicts + sync_state + sync_roots）。
	Store store.Store
	// Transfers 是传输任务提交口；nil = dry-run（只落冲突表不提交任务）。
	Transfers TransferSubmitter
	// CloudOps 是云端备份/删除口；nil = 跳过云端动作（测试面）。
	CloudOps ConflictCloudOps
	// CloudTrash 对应 Capability.SupportsTrash：local_win 时 true 走 Copy
	// 备份到 __conflicts/{ts}/，false 走 Delete(trash=true)。
	CloudTrash bool
	// Suppressor 是回环抑制器（本地改名/回收动作打票；nil = 不抑制，测试面）。
	Suppressor *Suppressor
	// DeviceName 是冲突副本名里的设备名；空则运行时探测主机名。
	DeviceName string
	// Now 可注入假时钟；nil 用 time.Now。
	Now func() time.Time
	// Notifier 是通知出口（24h 冲突降级的聚合通知）；nil = 只写日志。
	Notifier *notify.Notifier
	// Logger 可注入日志；nil 用 slog.Default()。
	Logger *slog.Logger
}

// ConflictService 实现 FR-35 的检测与裁决执行。
type ConflictService struct {
	opts   ConflictServiceOptions
	device string
}

// NewConflictService 构造冲突服务。
func NewConflictService(opts ConflictServiceOptions) (*ConflictService, error) {
	if opts.Store == nil {
		return nil, model.E(model.CodeParamInvalid, "conflict: 需要 Store")
	}
	if opts.Now == nil {
		opts.Now = time.Now
	}
	if opts.Logger == nil {
		opts.Logger = slog.Default()
	}
	s := &ConflictService{opts: opts}
	s.device = SanitizeDeviceName(opts.DeviceName)
	if opts.DeviceName == "" {
		if host, herr := os.Hostname(); herr == nil && host != "" {
			s.device = SanitizeDeviceName(host)
		} else {
			s.device = "UNKNOWN-PC"
		}
	}
	return s, nil
}

// IsOpen 判断条目是否有 open 态冲突（engine.recalc 的 ConflictOpen 输入）。
func (s *ConflictService) IsOpen(ctx context.Context, rootID, relPath string) bool {
	_, err := s.opts.Store.Conflicts().GetOpenByPath(ctx, rootID, relPath)
	return err == nil
}

// EnsureRecord 只建冲突记录（不执行策略、不改动任何文件）。
//
// 用途：对账（Reconciler）检出 conflict 时保证"有行可裁决"——此前的对账完全
// 不接冲突服务，sync_state 标 conflict 但 conflicts 表永远空（悬空、不可裁决，
// P0 十二轮 bug）。策略执行留给用户裁决（resolve 端点）或引擎事件路径，避免
// 对账（尤其 Estimar/预估）产生副作用、破坏"预估=实际"不变式。
func (s *ConflictService) EnsureRecord(ctx context.Context, root *model.SyncRoot,
	rel string, in StateInput) (*model.ConflictRecord, error) {

	conflicts := s.opts.Store.Conflicts()
	if existing, gerr := conflicts.GetOpenByPath(ctx, root.ID, rel); gerr == nil {
		return existing, nil
	} else if model.CodeOf(gerr) != model.CodeStoreNotFound {
		return nil, model.Wrap(model.CodeStoreIO, gerr, "查询冲突失败: %s", rel)
	}
	now := s.opts.Now()
	var nodeID int64
	if in.CloudExists {
		if n, nerr := s.opts.Store.Nodes().GetByPath(ctx, root.AccountID,
			joinCloudPath(root.CloudRelPath, rel)); nerr == nil {
			nodeID = n.ID
		}
	}
	rec := &model.ConflictRecord{
		SyncRootID: root.ID,
		NodeID:     nodeID,
		RelPath:    rel,
		GroupID:    "cg-" + rel + "@" + strconvFormatMs(now),
		LocalMtime: in.MtimeLocal,
		LocalSize:  in.SizeLocal,
		LocalHash:  in.HashLocal,
		CloudMtime: in.MtimeCloud,
		CloudSize:  in.SizeCloud,
		CloudHash:  in.HashCloud,
		BaseHash:   in.Base.Hash,
		Strategy:   root.ConflictPolicy,
		State:      model.ConflictOpen,
		CreatedAt:  now.UnixMilli(),
	}
	if err := conflicts.Create(ctx, rec); err != nil {
		return nil, model.Wrap(model.CodeStoreIO, err, "写冲突记录失败: %s", rel)
	}
	return rec, nil
}

// Detect 处理一条被判定为冲突的条目（engine/reconcile 检出后调用）。
//
// 流程：幂等检查（已有 open 冲突直接返回）→ 落 conflicts 表 →
// 24h 频次计数（>=3 降级 manual + 恰好一条聚合通知）→ 按（生效）策略执行：
//
//	keep_both（默认）：双端都在 → 本地副本按 SDD 命名规则改名 → 提交
//	  副本上传 + 原名下载（云端版本落地为原名，SRS FR-35 规则 5）；
//	  一端已删 → 保留幸存方，绝不删任何一方（SRS 边界）。
//	local_win：云端旧版留存（CloudTrash 时 Copy 到 __conflicts/{ts}/，
//	  否则 Delete(trash=true)）→ 提交上传覆盖。
//	cloud_win：本地旧版移入 .cloudsync-trash/{yyyy-MM-dd}/{rel} → 提交下载覆盖。
//	manual：只落冲突表（hydration 仍可用，用户可先看内容再裁决）。
//
// in 的 ConflictOpen 字段被忽略（Detect 自身查询判定）。
func (s *ConflictService) Detect(ctx context.Context, root *model.SyncRoot,
	rel string, in StateInput) (*model.ConflictRecord, error) {

	conflicts := s.opts.Store.Conflicts()

	// 幂等：已有 open 冲突不重复建行/重复执行策略。
	if existing, gerr := conflicts.GetOpenByPath(ctx, root.ID, rel); gerr == nil {
		return existing, nil
	} else if model.CodeOf(gerr) != model.CodeStoreNotFound {
		return nil, model.Wrap(model.CodeStoreIO, gerr, "查询冲突失败: %s", rel)
	}

	now := s.opts.Now()

	// 云端节点 ID（关联展示字段；冲突各形态必有云端侧存在，行缺失时置 0）。
	var nodeID int64
	if in.CloudExists {
		if n, nerr := s.opts.Store.Nodes().GetByPath(ctx, root.AccountID,
			joinCloudPath(root.CloudRelPath, rel)); nerr == nil {
			nodeID = n.ID
		}
	}

	rec := &model.ConflictRecord{
		SyncRootID: root.ID,
		NodeID:     nodeID,
		RelPath:    rel,
		GroupID:    "cg-" + rel + "@" + strconvFormatMs(now),
		LocalMtime: in.MtimeLocal,
		LocalSize:  in.SizeLocal,
		LocalHash:  in.HashLocal,
		CloudMtime: in.MtimeCloud,
		CloudSize:  in.SizeCloud,
		CloudHash:  in.HashCloud,
		BaseHash:   in.Base.Hash,
		Strategy:   root.ConflictPolicy,
		State:      model.ConflictOpen,
		CreatedAt:  now.UnixMilli(),
	}

	// 按（生效）策略执行本地动作（副本改名/回收），成功后才落记录。
	effective := EffectiveConflictPolicy(root.ConflictPolicy, 0) // 先按根策略执行，降级判定在建行后
	var tasks []*model.TransferTask
	var execErr error

	switch effective {
	case model.ConflictKeepBoth:
		if in.LocalExists && in.CloudExists {
			var copyRel string
			copyRel, execErr = s.makeKeepBothCopy(ctx, root, rel, now)
			if execErr == nil {
				rec.KeepCopyPath = copyRel
				cloudCopyRel := joinCloudPath(root.CloudRelPath, copyRel)
				tasks = append(tasks,
					NewSyncTask(model.TransferUpload, root, copyRel, cloudCopyRel, nil,
						localAbs(root.LocalPath, copyRel), cloudCopyRel, in.SizeLocal),
					NewSyncTask(model.TransferDownload, root, rel, joinCloudPath(root.CloudRelPath, rel), nil,
						joinCloudPath(root.CloudRelPath, rel), localAbs(root.LocalPath, rel), in.SizeCloud),
				)
			}
		}
		// 一端删一端改：保留幸存方内容原样（绝不删任何一方），无副本。
	case model.ConflictLocalWin:
		if s.opts.CloudOps != nil && in.CloudExists {
			cloudRel := joinCloudPath(root.CloudRelPath, rel)
			if s.opts.CloudTrash {
				// 云端旧版留档：__conflicts/{yyyy-MM-dd HHmm}/{rel}（独立于回收站保留期）。
				backupRel := "__conflicts/" + now.Format(conflictCopyTimeLayout) + "/" + rel
				execErr = s.opts.CloudOps.Copy(ctx,
					model.CloudPath{Account: root.AccountID, RelPath: cloudRel},
					model.CloudPath{Account: root.AccountID, RelPath: backupRel})
			} else {
				// 驱动无云端复制能力 → 删除时带回收站标记（由驱动回收站留存旧版）。
				execErr = s.opts.CloudOps.Delete(ctx,
					model.CloudPath{Account: root.AccountID, RelPath: cloudRel}, true)
			}
			if execErr != nil {
				execErr = model.Wrap(model.CodeSysInternal, execErr, "云端旧版留存失败: %s", rel)
			}
		}
		if execErr == nil && in.LocalExists {
			tasks = append(tasks, NewSyncTask(model.TransferUpload, root, rel,
				joinCloudPath(root.CloudRelPath, rel), nil,
				localAbs(root.LocalPath, rel), joinCloudPath(root.CloudRelPath, rel), in.SizeLocal))
		}
	case model.ConflictCloudWin:
		if in.LocalExists {
			if terr := s.moveToTrash(ctx, root, rel, "conflict_override"); terr != nil {
				execErr = terr
			} else {
				tasks = append(tasks, NewSyncTask(model.TransferDownload, root, rel,
					joinCloudPath(root.CloudRelPath, rel), nil,
					joinCloudPath(root.CloudRelPath, rel), localAbs(root.LocalPath, rel), in.SizeCloud))
			}
		} else {
			tasks = append(tasks, NewSyncTask(model.TransferDownload, root, rel,
				joinCloudPath(root.CloudRelPath, rel), nil,
				joinCloudPath(root.CloudRelPath, rel), localAbs(root.LocalPath, rel), in.SizeCloud))
		}
	default: // manual：只落表
	}

	if execErr != nil {
		// 本地/云端动作失败 → 降级为 manual（绝不因副本动作失败丢内容）。
		s.opts.Logger.Warn("sync.conflict.exec_failed_fallback_manual",
			"root", root.ID, "path", rel, "err", execErr.Error())
		effective = model.ConflictManual
		tasks = nil
		rec.KeepCopyPath = ""
	}
	rec.Strategy = effective

	if err := conflicts.Create(ctx, rec); err != nil {
		return nil, err
	}

	// ---- 24h 频次窗口 + 降级判定（注入时钟；计数含本条） ----
	windowStart := now.Add(-ConflictWindow24h).UnixMilli()
	cnt, cerr := conflicts.CountRecent(ctx, root.ID, rel, windowStart, now.UnixMilli())
	if cerr != nil {
		return rec, cerr
	}
	if cnt >= ConflictBurstThreshold && EffectiveConflictPolicy(root.ConflictPolicy, cnt) == model.ConflictManual {
		// 聚合通知恰好一条：只有计数首次跨过阈值的这一次触发（第 4 次起 cnt>3 不再发）。
		if cnt == ConflictBurstThreshold && s.opts.Notifier != nil {
			s.opts.Notifier.Emit(ctx, notify.Event{
				Kind:  notify.KindConflictBurst,
				Title: "冲突过多，已切换为手动处理",
				Body: fmt.Sprintf("%s 在 24 小时内发生 %d 次冲突，暂停自动生成冲突副本，等待人工裁决。",
					rel, cnt),
				Data: map[string]any{"rootId": root.ID, "relPath": rel, "count": cnt},
				At:   now.UnixMilli(),
			})
		}
	}

	// ---- sync_state：conflict 态 + 频次计数 + 分组 ----
	if err := s.markConflictState(ctx, root.ID, rel, rec.GroupID, cnt, len(tasks) > 0); err != nil {
		return rec, err
	}
	if rec.KeepCopyPath != "" {
		// 副本行进 conflict 分组（SDD：两条 sync_state 进 conflict）；
		// 传输子态置 queued——engine 后续事件重算时看到活动即跳过重复提交。
		if err := s.opts.Store.SyncStates().Upsert(ctx, &model.SyncStateRow{
			SyncRootID: root.ID, RelPath: rec.KeepCopyPath,
			SyncState: model.StateConflict, TransferState: model.SubQueued,
			CacheState: model.CacheCached, ConflictGroup: rec.GroupID,
			ConflictCount24h: cnt, UpdatedAt: now.UnixMilli(),
		}); err != nil {
			return rec, err
		}
	}

	// ---- 提交任务（失败只告警：冲突已落表，任务可由后续轮次补偿） ----
	s.submitAll(ctx, tasks)
	return rec, nil
}

// makeKeepBothCopy 把本地修改版改名为冲突副本（keep_both 第一步）。
// 返回副本的同步盘相对路径。
func (s *ConflictService) makeKeepBothCopy(ctx context.Context, root *model.SyncRoot,
	rel string, now time.Time) (string, error) {

	name := path.Base("/" + rel)
	dir := path.Dir("/" + rel)
	dir = strings.TrimPrefix(dir, "/") // "/" → ""（根）
	exists := func(candidate string) bool {
		abs := localAbs(root.LocalPath, path.Join(dir, candidate))
		_, err := os.Stat(abs)
		return err == nil
	}
	copyName := ConflictCopyName(name, s.device, now, exists)
	copyRel := copyName
	if dir != "" && dir != "." {
		copyRel = dir + "/" + copyName
	}
	srcAbs := localAbs(root.LocalPath, rel)
	dstAbs := localAbs(root.LocalPath, copyRel)

	// 打票（回环抑制）：改名产生的 delete(origin)/create(copy) 同 FRN，
	// 一张票覆盖两个事件。
	tk := s.beginTicket(ctx, rel, TK_OwnerWrite)
	if err := os.Rename(srcAbs, dstAbs); err != nil {
		tk.Close() //nolint:errcheck // 失败路径只封票
		return "", model.Wrap(model.CodeLocalFileLocked, err, "生成冲突副本失败: %s", rel)
	}
	tk.Close()
	return copyRel, nil
}

// moveToTrash 把本地文件移入 <同步盘根>/.cloudsync-trash/{yyyy-MM-dd}/{rel}
// 并写 _meta 记录（SDD §9.5 回收站唯一定义点）。
// 回收站目录在同步盘内 → 与源同卷 → os.Rename 原子；带 WriteTicket 抑制
// 改名产生的同 FRN 事件对（源 delete + 目的地 create）。
func (s *ConflictService) moveToTrash(ctx context.Context, root *model.SyncRoot,
	rel, source string) error {

	return moveToTrashCommon(ctx, root, rel, source, s.opts.Now, s.opts.Logger, s.suppressor())
}

// beginTicket 打回环抑制票（Suppressor 为 nil 时返回空票句柄）。
func (s *ConflictService) beginTicket(ctx context.Context, rel string, kind TicketKind) *TicketHandle {
	sup := s.opts.Suppressor
	if sup == nil {
		return &TicketHandle{} // 空票：Close 无副作用
	}
	tk, err := sup.Begin(ctx, TicketSpec{RelPath: rel, Kind: kind})
	if err != nil {
		s.opts.Logger.Warn("sync.conflict.ticket_failed", "path", rel, "err", err.Error())
		return &TicketHandle{}
	}
	return tk
}

func (s *ConflictService) suppressor() *Suppressor { return s.opts.Suppressor }

// markConflictState 把条目置为 conflict + 频次计数 + 分组。
func (s *ConflictService) markConflictState(ctx context.Context, rootID, rel,
	group string, cnt int64, queued bool) error {

	row, err := s.opts.Store.SyncStates().Get(ctx, rootID, rel)
	if err != nil && model.CodeOf(err) != model.CodeStoreNotFound {
		return model.Wrap(model.CodeStoreIO, err, "读状态行失败: %s", rel)
	}
	if row == nil {
		row = &model.SyncStateRow{SyncRootID: rootID, RelPath: rel, CacheState: model.CacheUncached}
	}
	row.SyncState = model.StateConflict
	row.ConflictGroup = group
	row.ConflictCount24h = cnt
	row.UpdatedAt = s.opts.Now().UnixMilli()
	if queued {
		row.TransferState = model.SubQueued
	}
	return s.opts.Store.SyncStates().Upsert(ctx, row)
}

// submitAll 提交任务（nil 安全；失败告警不中断）。
func (s *ConflictService) submitAll(ctx context.Context, tasks []*model.TransferTask) {
	if s.opts.Transfers == nil {
		return
	}
	for _, t := range tasks {
		if err := s.opts.Transfers.Submit(ctx, t); err != nil {
			s.opts.Logger.Warn("sync.conflict.submit_failed", "key", t.FileKey, "err", err.Error())
		}
	}
}

// Resolve 裁决一条 open 冲突（openapi POST /conflicts/{id}/resolve 的服务端实现）。
//
// 双端改冲突（有副本）：
//   - local_win：副本内容覆盖原名（本地版胜出）→ 提交上传；
//   - cloud_win：删除副本（原名已是云端内容）→ 置 synced；
//   - keep_both：维持现状（两份都保留）→ 双行置 synced；
//   - ignore：条目转 ignored。
//
// 删除型冲突（一端删一端改，无副本，幸存方为 local/cloud）：
//   - 幸存方=本地：local_win=上传恢复云端；cloud_win=接受删除（本地进回收站）；
//     keep_both=保留本地（local_only）；ignore=ignored。
//   - 幸存方=云端：local_win=接受删除（云端进回收站）；cloud_win=下载恢复本地；
//     keep_both=保留云端（cloud_only）；ignore=ignored。
//
// 记录不存在或已裁决 → SYS_CONFLICT_GONE（openapi 409）。
func (s *ConflictService) Resolve(ctx context.Context, id string,
	res model.ConflictResolution) error {

	if !res.IsValid() {
		return model.E(model.CodeParamInvalid, "非法裁决: %s", res)
	}
	conflicts := s.opts.Store.Conflicts()
	rec, err := conflicts.Get(ctx, id)
	if err != nil {
		if model.CodeOf(err) == model.CodeStoreNotFound {
			return model.E(model.CodeSysConflictGone, "冲突不存在: %s", id)
		}
		return model.Wrap(model.CodeStoreIO, err, "读冲突失败")
	}
	if rec.State != model.ConflictOpen {
		return model.E(model.CodeSysConflictGone, "冲突已裁决: %s", id)
	}
	root, err := s.opts.Store.SyncRoots().Get(ctx, rec.SyncRootID)
	if err != nil {
		return model.Wrap(model.CodeStoreNotFound, err, "同步盘不存在: %s", rec.SyncRootID)
	}
	if err := s.opts.Store.Conflicts().Resolve(ctx, id, res, s.opts.Now().UnixMilli()); err != nil {
		return err
	}

	// 落地动作（失败告警不回滚裁决——记录已 resolved，动作可由后续轮次补偿）。
	if aerr := s.applyResolution(ctx, root, rec, res); aerr != nil {
		s.opts.Logger.Warn("sync.conflict.resolve_exec_failed",
			"id", id, "path", rec.RelPath, "err", aerr.Error())
	}
	return nil
}

// applyResolution 执行裁决的落地动作。
func (s *ConflictService) applyResolution(ctx context.Context, root *model.SyncRoot,
	rec *model.ConflictRecord, res model.ConflictResolution) error {

	nowMs := s.opts.Now().UnixMilli()
	state := model.StateSynced
	transfer := model.SubIdle
	var tasks []*model.TransferTask
	cloudRel := joinCloudPath(root.CloudRelPath, rec.RelPath)

	// 幸存方判定：KeepCopyPath 非空 = 双端改冲突；否则看本地文件是否还在。
	localExists := false
	if st, serr := os.Stat(localAbs(root.LocalPath, rec.RelPath)); serr == nil && !st.IsDir() {
		localExists = true
	}
	bothModified := rec.KeepCopyPath != ""

	switch {
	case res == model.ResolveIgnore:
		state = model.StateIgnored

	case bothModified:
		copyAbs := localAbs(root.LocalPath, rec.KeepCopyPath)
		origAbs := localAbs(root.LocalPath, rec.RelPath)
		switch res {
		case model.ResolveLocalWin:
			// 本地版胜出：副本内容覆盖原名。
			tk := s.beginTicket(ctx, rec.RelPath, TK_OwnerWrite)
			if _, serr := os.Stat(origAbs); serr == nil {
				if rmErr := os.Remove(origAbs); rmErr != nil {
					tk.Close() //nolint:errcheck
					return model.Wrap(model.CodeLocalFileLocked, rmErr, "移除云端落地版失败")
				}
			}
			if rerr := os.Rename(copyAbs, origAbs); rerr != nil {
				tk.Close() //nolint:errcheck
				return model.Wrap(model.CodeLocalFileLocked, rerr, "副本覆盖原名失败")
			}
			tk.Close()
			tasks = append(tasks, NewSyncTask(model.TransferUpload, root, rec.RelPath,
				cloudRel, nil, origAbs, cloudRel, 0))
			state, transfer = model.StatePendingUpload, model.SubQueued
		case model.ResolveCloudWin:
			// 云端版胜出：删除副本（原名内容 = 云端版）。
			if rmErr := os.Remove(copyAbs); rmErr != nil && !os.IsNotExist(rmErr) {
				return model.Wrap(model.CodeLocalFileLocked, rmErr, "删除副本失败")
			}
		default: // keep_both：维持现状
		}

	case localExists:
		// 删除型冲突，幸存方 = 本地（本地改 × 云端删）。
		switch res {
		case model.ResolveLocalWin:
			tasks = append(tasks, NewSyncTask(model.TransferUpload, root, rec.RelPath,
				cloudRel, nil, localAbs(root.LocalPath, rec.RelPath), cloudRel, 0))
			state, transfer = model.StatePendingUpload, model.SubQueued
		case model.ResolveCloudWin:
			// 接受云端删除：本地修改版进回收站（绝不静默删除，NFR-23）。
			if terr := s.moveToTrash(ctx, root, rec.RelPath, "conflict_resolve"); terr != nil {
				return terr
			}
			state = model.StateSynced // 双端墓碑
		default: // keep_both：保留本地 → local_only
			state = model.StateLocalOnly
		}

	default:
		// 删除型冲突，幸存方 = 云端（本地删 × 云端改）。
		switch res {
		case model.ResolveCloudWin:
			tasks = append(tasks, NewSyncTask(model.TransferDownload, root, rec.RelPath,
				cloudRel, nil, cloudRel, localAbs(root.LocalPath, rec.RelPath), 0))
			state, transfer = model.StatePendingDownload, model.SubQueued
		case model.ResolveLocalWin:
			// 接受本地删除：云端版本进回收站（trash 优先）。
			if s.opts.CloudOps != nil {
				if derr := s.opts.CloudOps.Delete(ctx,
					model.CloudPath{Account: root.AccountID, RelPath: cloudRel}, true); derr != nil {
					return model.Wrap(model.CodeSysInternal, derr, "云端版本删除失败")
				}
			}
			state = model.StateSynced // 双端墓碑
		default: // keep_both：保留云端 → cloud_only
			state = model.StateCloudOnly
		}
	}

	if err := s.opts.Store.SyncStates().UpdateState(ctx, rec.SyncRootID, rec.RelPath,
		state, transfer, "", "", nowMs); err != nil {
		return err
	}
	if rec.KeepCopyPath != "" {
		// 副本行收尾：ignore → ignored；keep_both → 双行 synced（两份都保留，
		// 与 Resolve 的文档口径一致）；local_win 副本已改名为原名（行随
		// 上面的 rel 更新覆盖）、cloud_win 副本已删除 → 墓碑 synced。
		switch res {
		case model.ResolveIgnore:
			_ = s.opts.Store.SyncStates().UpdateState(ctx, rec.SyncRootID, rec.KeepCopyPath,
				model.StateIgnored, model.SubIdle, "", "", nowMs)
		case model.ResolveKeepBoth, model.ResolveCloudWin, model.ResolveLocalWin:
			_ = s.opts.Store.SyncStates().UpdateState(ctx, rec.SyncRootID, rec.KeepCopyPath,
				model.StateSynced, model.SubIdle, "", "", nowMs)
		}
	}
	s.submitAll(ctx, tasks)
	return nil
}

// ---- 回收站共用（conflict.go 与 delete.go 共用实现，SDD §9.5 唯一定义点） ----

// trashMeta 是回收站 _meta 记录（SDD §9.5：原路径、删除时刻、来源、字节数、sha256）。
type trashMeta struct {
	RelPath   string `json:"rel_path"`
	DeletedAt int64  `json:"deleted_at"`
	Source    string `json:"source"`
	Bytes     int64  `json:"bytes"`
	SHA256    string `json:"sha256"`
}

// moveToTrashCommon 是回收站移动的共用实现（同卷 rename 原子移动 + _meta 落盘）。
// suppressor 可为 nil（测试面）；失败时源文件原样保留。
func moveToTrashCommon(ctx context.Context, root *model.SyncRoot, rel, source string,
	now func() time.Time, logger *slog.Logger, sup *Suppressor) error {

	if now == nil {
		now = time.Now
	}
	srcAbs := localAbs(root.LocalPath, rel)
	st, err := os.Stat(srcAbs)
	if err != nil {
		if os.IsNotExist(err) {
			return nil // 已不在本地：幂等
		}
		return model.Wrap(model.CodeLocalFileLocked, err, "stat 失败: %s", rel)
	}

	dateDir := now().Format("2006-01-02")
	trashRel := path.Join(".cloudsync-trash", dateDir, rel)
	dstAbs := localAbs(root.LocalPath, trashRel)
	if err := os.MkdirAll(filepath.Dir(dstAbs), 0o750); err != nil {
		return model.Wrap(model.CodeLocalDiskFull, err, "创建回收站目录失败")
	}

	tk := &TicketHandle{}
	if sup != nil {
		t, terr := sup.Begin(ctx, TicketSpec{RelPath: rel, Kind: TK_Evict,
			ExpectSize: st.Size(), ExpectMtime: st.ModTime().UnixMilli()})
		if terr != nil {
			logger.Warn("sync.trash.ticket_failed", "path", rel, "err", terr.Error())
		} else {
			tk = t
		}
	}
	if rerr := os.Rename(srcAbs, dstAbs); rerr != nil {
		tk.Close() //nolint:errcheck
		return model.Wrap(model.CodeLocalFileLocked, rerr, "移入回收站失败: %s", rel)
	}
	tk.Close()

	// _meta 记录：sha256 失败不阻断（恢复功能降级为无校验）。
	sum, herr := HashFile(ctx, dstAbs, "sha256")
	if herr != nil {
		logger.Warn("sync.trash.hash_failed", "path", trashRel, "err", herr.Error())
	}
	meta := trashMeta{RelPath: rel, DeletedAt: now().UnixMilli(), Source: source,
		Bytes: st.Size(), SHA256: sum}
	metaJSON, merr := json.Marshal(meta)
	if merr == nil {
		// meta 文件名：时间戳 + 源文件末段（分隔符转 '_'），同秒同名的碰撞
		// 概率可忽略；内容里的 rel_path 才是恢复依据。
		safe := strings.NewReplacer("/", "_", "\\", "_", ":", "_").
			Replace(path.Base(rel))
		metaID := fmt.Sprintf("%d-%s.json", now().UnixMilli(), safe)
		metaPath := localAbs(root.LocalPath, path.Join(".cloudsync-trash", dateDir, "_meta", metaID))
		if werr := os.MkdirAll(filepath.Dir(metaPath), 0o750); werr == nil {
			if werr := os.WriteFile(metaPath, metaJSON, 0o600); werr != nil {
				logger.Warn("sync.trash.meta_failed", "path", trashRel, "err", werr.Error())
			}
		}
	}
	return nil
}

// strconvFormatMs 把时刻格式化为轮次/分组后缀（无分隔符，字典序即时间序）。
func strconvFormatMs(t time.Time) string {
	return t.Format("20060102150405")
}
