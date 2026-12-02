// SPDX-License-Identifier: AGPL-3.0-or-later
// Package mount 是 WinFsp 映射盘生命周期的平台中立内核（M3 T-22）。
//
// 分层约束：本包只依赖 store/fsapi/model，不 import 任何 cgo 包；
// 真正的 WinFsp 宿主由 hostFactory 注入（windows&&cgo = fs/winfsp.NewHost，
// 其它平台 = ErrNotBuilt）。DB 是配置唯一事实源，卸载只改 state 不删行。
package mount

import (
	"context"
	"hash"
	"hash/fnv"
	"log/slog"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/cloudsync/drive/internal/fsapi"
	"github.com/cloudsync/drive/internal/logx"
	"github.com/cloudsync/drive/internal/model"
	"github.com/cloudsync/drive/internal/store"
)

// MaxMounts 是并发挂载上限（T-22 ⑦：八个盘）。
const MaxMounts = 8

// 时间预算（契约 §5 第 11/12 行）。
const (
	unmountBudget  = 5 * time.Second
	patchUnmountMs = 1500 // PATCH 的卸载段 ≤1.5s
	patchMountMs   = 500  // PATCH 的挂载段 ≤0.5s
)

// Host 是 FUSE 宿主的最小面（生产 = *fs/winfsp.Host，测试用 fake）。
type Host interface {
	DriveLetter() string
	Unmount(ctx context.Context) error
	Wait() error
}

// fsHostOptions 是宿主的构造参数（不含平台类型；与 fs/winfsp.HostOptions 对应）。
type fsHostOptions struct {
	DriveLetter  string
	VolumeLabel  string
	CacheRoot    string
	AccountID    string
	CloudRelPath string
	ReadOnly     bool
	Threads      int
	Provider     fsapi.FsProvider
}

// hostFactory 是宿主注入点；生产由 mount_windows.go 绑定真实实现。
type hostFactory func(opt fsHostOptions) (Host, error)

// WinFspChecker 报告 WinFsp 是否安装与版本（喂 /system/info 与 424 错误面）。
type WinFspChecker interface {
	Installed() (bool, string, error)
}

// session 是一条运行态挂载。
type session struct {
	host        Host
	cancel      context.CancelFunc
	mountedAtMs int64
}

// CreateRequest 是新建映射盘的参数（对应 api.MountCreateReq）。
type CreateRequest struct {
	AccountID       string
	CloudRelPath    string
	DriveLetter     string
	VolumeLabel     string
	Mode            string
	AutoMount       bool
	FallbackLetters string
	CacheLimit      int64
}

// PatchRequest 是映射盘部分更新（nil 字段保持不变）。
//
// FallbackLetters 是**已折叠成 DB 形态**的逗号分隔串（数组↔串的转换在 app 适配器完成）：
// nil = 不改，指向 "" = 清空回退链。
type PatchRequest struct {
	DriveLetter     string
	VolumeLabel     *string
	Mode            string
	AutoMount       *bool
	CacheLimit      *int64
	FallbackLetters *string
}

// TaskState 是异步挂载/卸载的结果面。
type TaskState struct {
	TaskID   string `json:"taskId"`
	State    string `json:"state"`
	Progress int64  `json:"progress"`
	Size     int64  `json:"size"`
	Error    string `json:"error,omitempty"`
}

// DeleteResult 是删除映射盘的返回。
type DeleteResult struct {
	ReleasedLetter string `json:"releasedLetter"`
	PurgeCache     bool   `json:"purgeCache"`
}

// LetterView 是盘符占用视图；空集合必须 [] 不 nil。
type LetterView struct {
	Used      []string `json:"used"`
	Available []string `json:"available"`
}

// Manager 是挂载生命周期门面（并发安全）。
type Manager struct {
	store       store.MountStore
	factory     hostFactory
	letters     *DriveLetters
	checker     WinFspChecker
	built       bool
	cacheRoot   string
	providerFor func(m *model.Mount) fsapi.FsProvider
	purgeCache  func(ctx context.Context, m *model.Mount) error
	log         *slog.Logger
	now         func() int64

	mu            sync.Mutex
	live          map[string]*session
	unmountBudget time.Duration
}

// ManagerOptions 是构造参数。
type ManagerOptions struct {
	Store       store.MountStore
	Factory     hostFactory
	Checker     WinFspChecker
	Built       bool
	CacheRoot   string
	ProviderFor func(m *model.Mount) fsapi.FsProvider
	PurgeCache  func(ctx context.Context, m *model.Mount) error
	Logger      *slog.Logger
	Now         func() int64
}

// NewManager 构造管理器；Store/Factory/Checker 必填。
func NewManager(o ManagerOptions) (*Manager, error) {
	if o.Store == nil || o.Factory == nil || o.Checker == nil {
		return nil, model.E(model.CodeParamInvalid, "mount.Manager 需要 store / factory / checker")
	}
	if o.Now == nil {
		o.Now = func() int64 { return time.Now().UnixMilli() }
	}
	return &Manager{
		store: o.Store, factory: o.Factory, checker: o.Checker,
		built: o.Built, cacheRoot: o.CacheRoot, providerFor: o.ProviderFor,
		purgeCache: o.PurgeCache, log: o.Logger, now: o.Now,
		letters: NewDriveLetters(nil), live: make(map[string]*session),
		unmountBudget: unmountBudget,
	}, nil
}

// List 返回全部配置并合并运行态（空表返回 []）。
func (m *Manager) List(ctx context.Context) ([]model.Mount, error) {
	rows, err := m.store.List(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]model.Mount, 0, len(rows))
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, row := range rows {
		if _, ok := m.live[row.ID]; ok {
			row.State = model.MountMounted
		}
		out = append(out, row)
	}
	return out, nil
}

// Create 校验 WinFsp/盘符/数量上限后落库一条 unmounted 配置（不自动挂载）。
func (m *Manager) Create(ctx context.Context, req CreateRequest) (*model.Mount, error) {
	if err := m.ensureBuilt(); err != nil {
		return nil, err
	}
	installed, _, err := m.checker.Installed()
	if err != nil {
		return nil, err
	}
	if !installed {
		return nil, model.E(model.CodeSysWinFspMissing, "未检测到 WinFsp，无法创建映射盘")
	}
	if req.AccountID == "" {
		return nil, model.E(model.CodeParamInvalid, "accountId 不得为空")
	}
	mode := model.MountMode(req.Mode)
	if mode == "" {
		mode = model.MountModeRW
	}
	if !mode.IsValid() {
		return nil, model.E(model.CodeParamInvalid, "非法挂载模式: %s", req.Mode)
	}
	rows, err := m.store.List(ctx)
	if err != nil {
		return nil, err
	}
	mounted := 0
	used := make(map[string]bool)
	for _, row := range rows {
		if row.State == model.MountMounted {
			mounted++
			used[row.DriveLetter] = true
		}
	}
	if mounted >= MaxMounts {
		return nil, model.E(model.CodeSysMaxMounts, "最多同时配置 %d 个映射盘", MaxMounts)
	}
	letter, err := m.chooseLetter(req.DriveLetter, req.FallbackLetters, used)
	if err != nil {
		return nil, err
	}
	now := m.now()
	row := &model.Mount{
		ID:        newMountID(now, req.AccountID, req.CloudRelPath, letter),
		AccountID: req.AccountID, CloudRelPath: req.CloudRelPath,
		DriveLetter: letter, VolumeLabel: req.VolumeLabel,
		Mode: mode, AutoMount: req.AutoMount,
		FallbackLetters: req.FallbackLetters, CacheLimit: req.CacheLimit,
		State: model.MountUnmounted, CreatedAt: now, UpdatedAt: now,
	}
	if err := m.store.Upsert(ctx, row); err != nil {
		return nil, err
	}
	return row, nil
}

// chooseLetter 按主盘符 → fallback 顺序选择未占用盘符。
func (m *Manager) chooseLetter(primary, fallbacks string, used map[string]bool) (string, error) {
	candidates := make([]string, 0, 2)
	if primary != "" {
		candidates = append(candidates, primary)
	}
	if fallbacks != "" {
		for _, ch := range splitLetters(fallbacks) {
			candidates = append(candidates, ch)
		}
	}
	if len(candidates) == 0 {
		picked, err := m.letters.Pick(used)
		if err != nil {
			return "", err
		}
		return picked, nil
	}
	for _, ch := range candidates {
		letter := normalizeLetter(ch)
		if letter == "" {
			continue
		}
		if err := m.letters.Validate(letter, used); err != nil {
			continue // 主盘符占用则尝试 fallback；全占用才报错
		}
		return letter, nil
	}
	return "", model.E(model.CodeParamLetterInUse, "盘符 %s 已被占用", primary)
}

// Mount 挂载一条配置；成功只改 state，不删配置。
func (m *Manager) Mount(ctx context.Context, id string) (*TaskState, error) {
	if err := m.ensureBuilt(); err != nil {
		return nil, err
	}
	installed, _, err := m.checker.Installed()
	if err != nil {
		return nil, err
	}
	if !installed {
		return nil, model.E(model.CodeSysWinFspMissing, "未检测到 WinFsp，无法挂载")
	}
	row, err := m.store.Get(ctx, id)
	if err != nil {
		return nil, err
	}
	m.mu.Lock()
	if _, ok := m.live[id]; ok {
		m.mu.Unlock()
		return &TaskState{TaskID: id, State: "mounted"}, nil
	}
	if len(m.live) >= MaxMounts {
		m.mu.Unlock()
		return nil, model.E(model.CodeSysMaxMounts, "最多同时挂载 %d 个盘", MaxMounts)
	}
	m.mu.Unlock()

	opt := m.hostOptions(row)
	host, err := m.factory(opt)
	if err != nil {
		return nil, err
	}
	_, cancel := context.WithCancel(context.Background())
	s := &session{host: host, cancel: cancel, mountedAtMs: m.now()}
	m.mu.Lock()
	m.live[id] = s
	m.mu.Unlock()
	go logx.Guard("mount_wait", m.log, func() {
		waitErr := host.Wait()
		if waitErr == nil {
			return
		}
		now := m.now()
		_ = m.store.UpdateState(context.Background(), id, model.MountError,
			string(model.CodeOf(waitErr)), row.LastOnlineAt, now)
		m.mu.Lock()
		if m.live[id] == s {
			delete(m.live, id)
		}
		m.mu.Unlock()
	})
	if err := m.store.UpdateState(ctx, id, model.MountMounted, "", m.now(), m.now()); err != nil {
		cancel()
		m.mu.Lock()
		delete(m.live, id)
		m.mu.Unlock()
		return nil, err
	}
	return &TaskState{TaskID: id, State: "mounted"}, nil
}

// Unmount 卸载但保留配置；5s 预算超时上抛 SYS_UNMOUNT_STUCK（500）。
func (m *Manager) Unmount(ctx context.Context, id string) (*TaskState, error) {
	row, err := m.store.Get(ctx, id)
	if err != nil {
		return nil, err
	}
	m.mu.Lock()
	s := m.live[id]
	m.mu.Unlock()
	if s != nil {
		budgetCtx, cancel := context.WithTimeout(ctx, m.unmountBudget)
		defer cancel()
		done := make(chan error, 1)
		go func() { done <- s.host.Unmount(budgetCtx) }()
		select {
		case uErr := <-done:
			if uErr != nil {
				return nil, model.Wrap(model.CodeSysUnmountStuck, uErr, "卸载映射盘失败: %s", id)
			}
		case <-budgetCtx.Done():
			return nil, model.E(model.CodeSysUnmountStuck, "卸载映射盘超时（%s）: %s", m.unmountBudget, id)
		}
		s.cancel()
		m.mu.Lock()
		delete(m.live, id)
		m.mu.Unlock()
	}
	if err := m.store.UpdateState(ctx, id, model.MountUnmounted, "", row.LastOnlineAt, m.now()); err != nil {
		return nil, err
	}
	return &TaskState{TaskID: id, State: "unmounted"}, nil
}

// Patch 卸载（≤1.5s）+ 改配置 + 挂载（≤0.5s），合计 ≤2s。
func (m *Manager) Patch(ctx context.Context, id string, req PatchRequest) (*model.Mount, error) {
	row, err := m.store.Get(ctx, id)
	if err != nil {
		return nil, err
	}
	wasLive := false
	m.mu.Lock()
	_, wasLive = m.live[id]
	m.mu.Unlock()
	if wasLive {
		old := m.unmountBudget
		m.unmountBudget = patchUnmountMs * time.Millisecond
		_, err = m.Unmount(ctx, id)
		m.unmountBudget = old
		if err != nil {
			return nil, err
		}
	}
	if req.DriveLetter != "" {
		row.DriveLetter = normalizeLetter(req.DriveLetter)
	}
	if req.VolumeLabel != nil {
		row.VolumeLabel = *req.VolumeLabel
	}
	if req.Mode != "" {
		mode := model.MountMode(req.Mode)
		if !mode.IsValid() {
			return nil, model.E(model.CodeParamInvalid, "非法挂载模式: %s", req.Mode)
		}
		row.Mode = mode
	}
	if req.AutoMount != nil {
		row.AutoMount = *req.AutoMount
	}
	if req.CacheLimit != nil {
		row.CacheLimit = *req.CacheLimit
	}
	if req.FallbackLetters != nil {
		row.FallbackLetters = *req.FallbackLetters
	}
	row.UpdatedAt = m.now()
	if err := m.store.Upsert(ctx, row); err != nil {
		return nil, err
	}
	if wasLive {
		mountCtx, cancel := context.WithTimeout(ctx, patchMountMs*time.Millisecond)
		defer cancel()
		if _, err := m.Mount(mountCtx, id); err != nil {
			return nil, err
		}
	}
	return row, nil
}

// Delete 先卸载（若有），再删配置行；purgeCache 由注入钩子执行。
func (m *Manager) Delete(ctx context.Context, id string, purgeCache bool) (*DeleteResult, error) {
	row, err := m.store.Get(ctx, id)
	if err != nil {
		return nil, err
	}
	m.mu.Lock()
	_, live := m.live[id]
	m.mu.Unlock()
	if live {
		if _, err := m.Unmount(ctx, id); err != nil {
			return nil, err
		}
	}
	if purgeCache && m.purgeCache != nil {
		if err := m.purgeCache(ctx, row); err != nil {
			return nil, err
		}
	}
	if err := m.store.Delete(ctx, id); err != nil {
		return nil, err
	}
	return &DeleteResult{ReleasedLetter: row.DriveLetter, PurgeCache: purgeCache && m.purgeCache != nil}, nil
}

// Letters 枚举可用盘符（系统占用 + 已挂载配置过滤）；无 4xx 错误面。
func (m *Manager) Letters(ctx context.Context) (*LetterView, error) {
	rows, err := m.store.List(ctx)
	if err != nil {
		return nil, err
	}
	used := make(map[string]bool)
	for _, row := range rows {
		if row.State == model.MountMounted {
			used[normalizeLetter(row.DriveLetter)] = true
		}
	}
	view := m.letters.View(used)
	return view, nil
}

// Close 在应用退出前卸载全部会话（预算 5s/盘，失败记日志不阻断）。
func (m *Manager) Close(ctx context.Context) error {
	m.mu.Lock()
	ids := make([]string, 0, len(m.live))
	for id := range m.live {
		ids = append(ids, id)
	}
	m.mu.Unlock()
	for _, id := range ids {
		if _, err := m.Unmount(ctx, id); err != nil && m.log != nil {
			m.log.WarnContext(ctx, "mount.close_unmount_failed", "id", id, "err", err.Error())
		}
	}
	return nil
}

// ensureBuilt 区分"构建不含能力（500）"与"机器没装 WinFsp（424）"。
func (m *Manager) ensureBuilt() error {
	if !m.built {
		return model.ErrNotBuilt.WithMsg("当前构建不含 WinFsp 挂载能力（CGO_ENABLED=0）")
	}
	return nil
}

// hostOptions 从配置行生成宿主参数。
func (m *Manager) hostOptions(row *model.Mount) fsHostOptions {
	opt := fsHostOptions{
		DriveLetter: row.DriveLetter, VolumeLabel: row.VolumeLabel,
		CacheRoot: m.cacheRoot, AccountID: row.AccountID,
		CloudRelPath: row.CloudRelPath, ReadOnly: row.Mode == model.MountModeRO,
		Threads: 12,
	}
	if m.providerFor != nil {
		opt.Provider = m.providerFor(row)
	}
	return opt
}

// newMountID 生成稳定 ID（时间戳 + 账号 + 云端路径 + 盘符的短摘要）。
func newMountID(atMs int64, accountID, rel, letter string) string {
	h := fnvNew()
	h.Write([]byte(accountID))
	h.Write([]byte{'|'})
	h.Write([]byte(rel))
	h.Write([]byte{'|'})
	h.Write([]byte(letter))
	h.Write([]byte{'|'})
	h.Write([]byte(int64ToBytes(atMs)))
	return "mnt-" + hex32(h.Sum32())
}

// 编译期断言：Manager 满足设计中的生命周期面（方法集自检）。
var _ interface {
	List(context.Context) ([]model.Mount, error)
	Mount(context.Context, string) (*TaskState, error)
	Unmount(context.Context, string) (*TaskState, error)
} = (*Manager)(nil)

// ---- 盘符工具（平台中立） ----

// DriveLetters 枚举系统占用盘符并叠加已挂载配置；reserved 是保留盘（A/B/C）。
type DriveLetters struct {
	reserved  map[string]bool
	enumerate func() (uint32, error)
}

// NewDriveLetters 构造枚举器；enumerate 为 nil 时用平台实现。
func NewDriveLetters(enumerate func() (uint32, error)) *DriveLetters {
	if enumerate == nil {
		enumerate = logicalDrives
	}
	return &DriveLetters{
		reserved:  map[string]bool{"A": true, "B": true, "C": true},
		enumerate: enumerate,
	}
}

// systemUsed 返回系统当前占用的盘符集合。
func (d *DriveLetters) systemUsed() (map[string]bool, error) {
	mask, err := d.enumerate()
	if err != nil {
		return nil, model.Wrap(model.CodeSysInternal, err, "枚举逻辑盘失败")
	}
	out := make(map[string]bool)
	for i := 0; i < 26; i++ {
		if mask&(1<<uint(i)) != 0 {
			out[letterOf(i)] = true
		}
	}
	return out, nil
}

// Validate 检查盘符是否可用（保留盘/系统占用/已被本程序挂载都拒绝）。
func (d *DriveLetters) Validate(letter string, used map[string]bool) error {
	sys, err := d.systemUsed()
	if err != nil {
		return err
	}
	if d.reserved[letter] || sys[letter] || used[letter] {
		return model.E(model.CodeParamLetterInUse, "盘符 %s: 已被占用或保留", letter)
	}
	return nil
}

// Pick 按 D→Z 顺序自动挑一个空闲盘符。
func (d *DriveLetters) Pick(used map[string]bool) (string, error) {
	sys, err := d.systemUsed()
	if err != nil {
		return "", err
	}
	for i := 3; i < 26; i++ {
		letter := letterOf(i)
		if !d.reserved[letter] && !sys[letter] && !used[letter] {
			return letter, nil
		}
	}
	return "", model.E(model.CodeSysMaxMounts, "没有可用的映射盘盘符")
}

// View 返回 used/available 两个视图（空集合 [] 不 nil）。
func (d *DriveLetters) View(used map[string]bool) *LetterView {
	sys, _ := d.systemUsed() // 枚举失败时只按已挂载配置给出视图，不阻断 GET
	view := &LetterView{Used: make([]string, 0), Available: make([]string, 0)}
	for i := 0; i < 26; i++ {
		letter := letterOf(i)
		if sys[letter] || used[letter] {
			view.Used = append(view.Used, letter)
		} else {
			view.Available = append(view.Available, letter)
		}
	}
	return view
}

// letterOf 把 0..25 转成 A..Z。
func letterOf(i int) string { return string(rune('A' + i)) }

// normalizeLetter 规范化 "y" / "Y:" / "Y:////" 为 "Y"；非法输入返回空串。
func normalizeLetter(s string) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return ""
	}
	ch := s[0]
	if ch >= 'a' && ch <= 'z' {
		ch -= 'a' - 'A'
	}
	if ch < 'A' || ch > 'Z' {
		return ""
	}
	return string(ch)
}

// splitLetters 解析 fallbackLetters（逗号/分号/空格分隔的盘符列表）。
func splitLetters(s string) []string {
	return strings.FieldsFunc(s, func(r rune) bool {
		return r == ',' || r == ';' || r == ' ' || r == '|'
	})
}

// fnvNew / hex32 / int64ToBytes 用于稳定短 ID（不引入随机源）。
func fnvNew() hash.Hash32 { return fnv.New32a() }

func hex32(v uint32) string { return strconv.FormatUint(uint64(v), 16) }

func int64ToBytes(v int64) []byte { return []byte(strconv.FormatInt(v, 10)) }
