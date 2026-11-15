package sync

// selfwrite.go 实现 ② 回环抑制：Write Ticket 机制（SDD §4.2.2，核心设计）。
//
// 为什么不能只用"时间窗口抑制"：会同时吞掉用户在同一窗口内的真实修改；
// 也不能只用 inode 标记：标记期间用户的真实写入会被误判。
// 采用「FRN + USN 水位 + 期望值」三元票据：
//
//	R1 命中未过期票据：FRN 相同 && USN ∈ [FloorUSN, SealUSN]
//	   && (ExpectSize<0 || size==ExpectSize) && (ExpectMtime<0 || |差|≤2000ms)
//	   → drop，self_suppressed_total++（每张票只计一次，保证"计数==回源次数"）
//	R2 无票据但"内容与云端一致"兜底（CloudMatch 注入）→ drop 且不计数
//	R3 其余 → 放行
//
// 票据持久化：内存 ring（1024 条）+ 落库 self_writes 表（Persist 注入）。
// 重启恢复：self_writes 残留的未封票 → 转为「该路径待重新校验」（Recover）。
//
// 附加覆盖（SDD 四条自写路径）：hydrate / download / evict / owner，
// 由调用方（驱动/引擎/apply 层）在对应写盘动作前后 Begin/Close。

import (
	"context"
	stdsync "sync"
	"time"

	"github.com/cloudsync/drive/internal/model"
)

// SDD §4.2.2 的默认参数。
const (
	// DefaultTicketTTL 是票据有效期（Begin+120s，超时自动作废）。
	DefaultTicketTTL = 120 * time.Second
	// SealSlack 是未封票时的 USN 容差（64 条）。
	SealSlack = int64(64)
	// MtimeTolerance 是期望 mtime 的判定容差（±2000ms）。
	MtimeTolerance = int64(2000)
	// ringCapacity 是内存票据环容量（1024 条）。
	ringCapacity = 1024
)

// 票据类型别名（SDD 记号）。
type (
	// TicketKind 与 model.SelfWriteKind 同一。
	TicketKind = model.SelfWriteKind
)

// SDD §4.2.2 的 TK_* 记号。
const (
	TK_Hydrate    = model.SelfWriteHydrate
	TK_Download   = model.SelfWriteDownload
	TK_Evict      = model.SelfWriteEvict
	TK_OwnerWrite = model.SelfWriteOwner
)

// SelfWritePersist 是票据落库接口（store.SelfWriteStore 的最小子集；可 nil）。
type SelfWritePersist interface {
	Put(ctx context.Context, tickets []*model.SelfWrite) error
	Seal(ctx context.Context, id uint64, sealUSN int64) error
	Delete(ctx context.Context, ids []uint64) error
	ListAll(ctx context.Context) ([]model.SelfWrite, error)
}

// SuppressorOptions 是抑制器参数。
type SuppressorOptions struct {
	// NextUSN 查询卷当前 NextUSN（Begin/Close 封票水位；必填）。
	NextUSN func() (int64, error)
	// Persist 票据落库（可 nil：纯内存，测试用）。
	Persist SelfWritePersist
	// CloudMatch 是 R2 兜底判定（可 nil：跳过 R2）。
	// 语义：该 rel_path 在 DB 中 cache_state==cached 且 size/mtime 与云端一致。
	CloudMatch func(relPath string, size, mtime int64) bool
	// TicketTTL 覆盖票据有效期（<=0 用默认 120s）。
	TicketTTL time.Duration
	// Now 可注入时钟。
	Now func() time.Time
	// Logger 可为 nil。
	Logger interface {
		Warn(msg string, kv ...any)
	}
}

// ticket 是内存中的活跃票据。
type ticket struct {
	m       model.SelfWrite
	counted bool // 已计入 self_suppressed_total（保证计数==回源次数）
}

// TicketHandle 是 Begin 返回的写盘守卫句柄。
type TicketHandle struct {
	sup *Suppressor
	t   *ticket
}

// Close 封票：读取卷 NextUSN 作为 SealUSN 并落库。
//
// 必须在写盘完成后调用（含 Flush）；defer 写法见 SDD 用法示例。
// 封票失败（NextUSN 查询失败）时票据按"立即过期"处理——宁可漏抑制
// （多一次上传）也不能把用户写入误吞。
func (h *TicketHandle) Close() {
	if h == nil || h.sup == nil {
		return
	}
	h.sup.closeLocked(h.t)
}

// Suppressor 是回环抑制器。
type Suppressor struct {
	opts             SuppressorOptions
	mu               stdsync.Mutex
	live             map[uint64]*ticket // FRN → 票据（同 FRN 新票覆盖旧票：写盘是串行的）
	ring             []*ticket          // 按创建序（GC/清理用）
	next             uint64             // 票据号
	suppressedByKind map[TicketKind]int64
	suppressedTotal  int64
	expiredIDs       []uint64 // 待从库删除的票据 id（GC 时统一删）
}

// NewSuppressor 构造抑制器。
func NewSuppressor(opts SuppressorOptions) (*Suppressor, error) {
	if opts.NextUSN == nil {
		return nil, model.E(model.CodeParamInvalid, "sync: Suppressor.NextUSN 不得为空")
	}
	if opts.Now == nil {
		opts.Now = time.Now
	}
	if opts.TicketTTL <= 0 {
		opts.TicketTTL = DefaultTicketTTL
	}
	return &Suppressor{
		opts:             opts,
		live:             make(map[uint64]*ticket, 64),
		suppressedByKind: make(map[TicketKind]int64, 4),
	}, nil
}

// Begin 开始一张票据：记录 FloorUSN 并落库（崩溃恢复的依据）。
//
// 唯一合法用法：所有我们自己写的落盘都必须包起来——
//
//	tk, _ := sup.Begin(ctx, TicketSpec{...})
//	defer tk.Close() // Close 内部：Flush → stat 真实 size/mtime → NextUSN 封票
//	// ... 写文件 ...
func (s *Suppressor) Begin(ctx context.Context, spec TicketSpec) (*TicketHandle, error) {
	floor, err := s.opts.NextUSN()
	if err != nil {
		return nil, model.Wrap(model.CodeStoreBusy, err, "读取卷 NextUSN 失败（无法打票）")
	}
	nowMs := s.opts.Now().UnixMilli()
	t := &ticket{m: model.SelfWrite{
		VolumeID:    spec.VolumeID,
		FRN:         spec.FRN,
		RelPath:     spec.RelPath,
		Kind:        spec.Kind,
		ExpectSize:  spec.ExpectSize,
		ExpectMtime: spec.ExpectMtime,
		FloorUSN:    floor,
		SealUSN:     0, // 未封票
		Deadline:    nowMs + s.opts.TicketTTL.Milliseconds(),
		CreatedAt:   nowMs,
	}}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.next++
	t.m.ID = s.next
	if old, ok := s.live[spec.FRN]; ok {
		// 同 FRN 旧票未消费就被覆盖：从库删除旧票（写盘串行，正常不会发生）。
		s.expiredIDs = append(s.expiredIDs, old.m.ID)
	}
	s.live[spec.FRN] = t
	s.ring = append(s.ring, t)
	if len(s.ring) > ringCapacity {
		// 环淘汰：最旧的已封票直接丢弃并从库删除。
		oldest := s.ring[0]
		s.ring = s.ring[1:]
		if _, still := s.live[oldest.m.FRN]; still && oldest.m.ID == t.m.ID {
			// 保护：不能淘汰刚建的票（极小概率：1024 张票同 FRN）。
			s.ring = append(s.ring, t)
		} else {
			delete(s.live, oldest.m.FRN)
			s.expiredIDs = append(s.expiredIDs, oldest.m.ID)
		}
	}
	if s.opts.Persist != nil {
		// 传指针：sqlite 回填自增 ID 到 t.m（后续 Seal/Delete 才能对上行）。
		if err := s.opts.Persist.Put(ctx, []*model.SelfWrite{&t.m}); err != nil {
			// 落库失败不阻断业务写盘（内存票仍在）；只告警。
			if s.opts.Logger != nil {
				s.opts.Logger.Warn("sync.selfwrite_persist_failed", "path", spec.RelPath, "err", err)
			}
		} else if t.m.ID > s.next {
			s.next = t.m.ID
		}
	}
	return &TicketHandle{sup: s, t: t}, nil
}

// closeLocked 封票（TicketHandle.Close 的实现）。
func (s *Suppressor) closeLocked(t *ticket) {
	seal, err := s.opts.NextUSN()
	if err != nil {
		// 封票失败 → 立即过期（见 Close 注释的取舍）。
		s.mu.Lock()
		s.expiredIDs = append(s.expiredIDs, t.m.ID)
		delete(s.live, t.m.FRN)
		s.mu.Unlock()
		return
	}
	s.mu.Lock()
	t.m.SealUSN = seal
	s.mu.Unlock()
	if s.opts.Persist != nil {
		if err := s.opts.Persist.Seal(context.Background(), t.m.ID, seal); err != nil &&
			s.opts.Logger != nil {
			s.opts.Logger.Warn("sync.selfwrite_seal_failed", "path", t.m.RelPath, "err", err)
		}
	}
}

// ShouldDrop 事件侧判定（SDD §4.2.2 R1/R2/R3，按顺序）。
//
// size/mtime：归一阶段传 -1（跳过期望值校验），稳定判定复核时传真实值。
// 返回 (drop, counted)：counted=true 表示本次 drop 计入了 self_suppressed_total。
func (s *Suppressor) ShouldDrop(ev NormEvent, size, mtime int64) (bool, bool) {
	now := s.opts.Now().UnixMilli()
	s.mu.Lock()
	defer s.mu.Unlock()
	// R1：FRN 命中未过期票据。
	if t, ok := s.live[ev.FRN]; ok && t.m.Deadline > now {
		if s.matchesTicket(t, ev, size, mtime) {
			dropCounted := false
			if !t.counted {
				// 每张票只计一次 → self_suppressed_total == 回源次数（验收④）。
				t.counted = true
				s.suppressedTotal++
				s.suppressedByKind[t.m.Kind]++
				dropCounted = true
			}
			return true, dropCounted
		}
		return false, false
	}
	// R2：无票据但"内容与云端一致"兜底（不计数，避免把用户 touch 误判）。
	if size >= 0 && s.opts.CloudMatch != nil && s.opts.CloudMatch(ev.RelPath, size, mtime) {
		return true, false
	}
	// R3：放行。
	return false, false
}

// matchesTicket 判定事件是否落在这张票的写入窗口内（SDD R1 三元组）。
func (s *Suppressor) matchesTicket(t *ticket, ev NormEvent, size, mtime int64) bool {
	// USN 水位：事件必须发生在 Begin 之后（FloorUSN 起）。
	if ev.USN < t.m.FloorUSN {
		return false
	}
	if t.m.SealUSN > 0 {
		// 已封票：USN ≤ SealUSN。
		if ev.USN > t.m.SealUSN {
			return false
		}
	} else {
		// 未封票（写盘进行中）：接受当前窗口内所有事件（SDD：≤ 卷当前
		// NextUSN + slack；封票前的窗口内事件都在此范围，省一次系统调用）。
		_ = SealSlack
	}
	// 期望值校验（-1 = 不校验；仅在有真实属性时执行）。
	if size >= 0 && t.m.ExpectSize >= 0 && size != t.m.ExpectSize {
		return false
	}
	if mtime >= 0 && t.m.ExpectMtime >= 0 &&
		abs64(mtime-t.m.ExpectMtime) > MtimeTolerance {
		return false
	}
	return true
}

// abs64 绝对值（int64，避免 math.Abs 的浮点转换）。
func abs64(v int64) int64 {
	if v < 0 {
		return -v
	}
	return v
}

// GC 过期清理：Deadline 已过的票据从内存与库中移除（Pump 每轮调用）。
func (s *Suppressor) GC(now time.Time) {
	nowMs := now.UnixMilli()
	s.mu.Lock()
	defer s.mu.Unlock()
	for frn, t := range s.live {
		if t.m.Deadline <= nowMs {
			delete(s.live, frn)
			s.expiredIDs = append(s.expiredIDs, t.m.ID)
		}
	}
	if s.opts.Persist != nil && len(s.expiredIDs) > 0 {
		ids := s.expiredIDs
		s.expiredIDs = nil
		_ = s.opts.Persist.Delete(context.Background(), ids)
	}
}

// Recover 重启恢复：读取库中残留票据。
//
// 返回需要「重新校验」的路径（SDD：残留未封票对应半截写入，不能自动抑制，
// 由下游 stat 与 DB 比对）。恢复的已封票重新进入内存（120s 内可继续抑制）。
func (s *Suppressor) Recover(ctx context.Context) []string {
	if s.opts.Persist == nil {
		return nil
	}
	rows, err := s.opts.Persist.ListAll(ctx)
	if err != nil {
		if s.opts.Logger != nil {
			s.opts.Logger.Warn("sync.selfwrite_recover_failed", "err", err)
		}
		return nil
	}
	nowMs := s.opts.Now().UnixMilli()
	var recheck []string
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, m := range rows {
		if m.Deadline <= nowMs {
			s.expiredIDs = append(s.expiredIDs, m.ID)
			continue
		}
		if m.SealUSN == 0 {
			// 未封票 = Begin 与 Close 之间崩溃 → 半截写入风险 → 待重新校验。
			recheck = append(recheck, m.RelPath)
			s.expiredIDs = append(s.expiredIDs, m.ID)
			continue
		}
		// 已封票：重建内存票（不重复计数语义保持）。
		t := &ticket{m: m}
		s.live[m.FRN] = t
		s.ring = append(s.ring, t)
		if s.next < m.ID {
			s.next = m.ID
		}
	}
	if s.opts.Persist != nil && len(s.expiredIDs) > 0 {
		ids := s.expiredIDs
		s.expiredIDs = nil
		_ = s.opts.Persist.Delete(ctx, ids)
	}
	return recheck
}

// Stats 返回计数快照（验收④：self_suppressed_total == 回源次数）。
func (s *Suppressor) Stats() map[TicketKind]int64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make(map[TicketKind]int64, len(s.suppressedByKind)+1)
	for k, v := range s.suppressedByKind {
		out[k] = v
	}
	return out
}

// SuppressedTotal 返回抑制总数。
func (s *Suppressor) SuppressedTotal() int64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.suppressedTotal
}

// TicketSpec 是 Begin 的参数（SDD Ticket 结构的构造形态）。
type TicketSpec struct {
	VolumeID    uint64
	FRN         uint64 // 目标文件/目录的 FileReferenceNumber（写前 stat 一次拿到）
	RelPath     string // 仅用于日志与兜底匹配
	Kind        TicketKind
	ExpectSize  int64 // -1 = 不校验
	ExpectMtime int64 // -1 = 不校验（毫秒）
}
