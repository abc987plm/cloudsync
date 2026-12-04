// handlers_sync.go：同步盘组 handler（T-16，SDD §12.2 同步盘与对账组）。
//
// M2 落地 6 个端点（路由注册见 server.go；/syncroots 为 /sync-roots 的
// 派发别名，两者挂同一组 handler）：
//
//	GET    /sync-roots               同步盘列表
//	POST   /sync-roots               创建（body.dryRun=true 只做影响面预览；
//	                                 body.syncRootId 非空 = 切换方向预览）
//	GET    /sync-roots/{id}          单个同步盘详情（P0 十八轮补口）
//	DELETE /sync-roots/{id}          解绑（清 sync_state/conflicts/root 行）
//	GET    /sync-roots/{id}/states   条目状态列表（游标分页 + status 筛选）
//	POST   /sync-roots/{id}/confirm  执行待确认的批量删除（吃 T-15 ConfirmToken）
//
// 职责边界：绑定校验/预览在本文件（独立函数，可脱离 HTTP 单测）；
// 对账执行复用 internal/sync 的 Reconciler（首跑异步触发，报告落 settings
// KV 供验收②③与 UI 观测）；删除确认复用 T-15 的 DeleteExecutor 确认门。
//
// M2 约束（SDD §15 注记）：sync_roots.engine 固定 hydrate_on_open
// （占位文件引擎 T-19 才交付，M2 形态是"云端独有文件不落地"）。

package api

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/cloudsync/drive/internal/driver"
	"github.com/cloudsync/drive/internal/logx"
	"github.com/cloudsync/drive/internal/model"
	"github.com/cloudsync/drive/internal/service"
	"github.com/cloudsync/drive/internal/sync"
)

// ---- 路由注册辅助 ----

// registerSyncRoutes 注册同步盘组路由（prefix 不含尾部斜杠）。
// primary = "/sync-roots"（openapi 契约命名），alias = "/syncroots"（任务派发别名）。
func registerSyncRoutes(mux *http.ServeMux, prefix, base string, s *Server) {
	mux.HandleFunc("GET "+prefix+base, s.handleListSyncRoots)
	mux.HandleFunc("POST "+prefix+base, s.handleCreateSyncRoot)
	// 详情（P0 十八轮补口）：openapi 自 1.3.0 起就声明了 GET /sync-roots/{id}，
	// 但这里从未注册 → 请求落到内嵌 Web UI 的 SPA 兜底（200 + text/html），
	// 调用方"成功拿到一页 HTML"。补上后与其它 {id} 端点同口径（不存在 = 404）。
	//
	// 与下面 /{id}/states、/{id}/confirm、/{id}/reconcile 的关系：Go 1.22 的
	// ServeMux 按**具体度**排序（段数更多/字面量更多者优先），/{id} 只吃
	// "base 之后恰好一段"的路径，不会抢走子路径——handlers_sync_test.go 的
	// TestSyncRootGetByID 用真实 mux 锁死了这一点。
	mux.HandleFunc("GET "+prefix+base+"/{id}", s.handleGetSyncRoot)
	mux.HandleFunc("PATCH "+prefix+base+"/{id}", s.handleUpdateSyncRoot)
	mux.HandleFunc("DELETE "+prefix+base+"/{id}", s.handleDeleteSyncRoot)
	mux.HandleFunc("GET "+prefix+base+"/{id}/states", s.handleListSyncStates)
	mux.HandleFunc("POST "+prefix+base+"/{id}/confirm", s.handleConfirmSyncRoot)
	// 冲突裁决（P0 十一轮）：按 (relPath, resolution) 解决 open 冲突。
	// 既有 ConflictService.Resolve 已实现四类裁决，此处只是把它接出 API
	//（此前用户只能解绑重绑才能摆脱 conflict 行）。
	mux.HandleFunc("POST "+prefix+base+"/{id}/conflicts/resolve", s.handleResolveConflict)
	// 手动对账（P0 十二轮）：立即全树对账并返回影响面（排查/验证反向同步）。
	mux.HandleFunc("POST "+prefix+base+"/{id}/reconcile", s.handleReconcileNow)
	// 方向切换（P0 十九轮）：危险操作确认流（403 SYS_CONFIRM_REQUIRED 下发
	// ConfirmChallenge → 带 confirmToken 重放）。家庭云只读盘在确认流**之前**
	// 就 400 PARAM_FAMILY_RO，不签发挑战（契约明确只读空间不进确认流）。
	mux.HandleFunc("POST "+prefix+base+"/{id}/direction", s.handleSetDirection)
	// 暂停/恢复（T-41 P0 补齐）：单个盘的用户级开关（pausedBy=user）。
	// 全局开关在 /sync/pause-all、/sync/resume-all（见 routes）。
	// 生效机制：调度器每轮重读 sync_roots，state != active 直接跳过，
	// 因此落库即生效，无需额外通知。
	//
	// 已知边界（本轮刻意不改）：暂停期间 reconcile / direction 两个端点仍可用
	// （既有行为）。改成拒绝会牵动方向端点既有用例与前端交互，另立任务处理。
	mux.HandleFunc("POST "+prefix+base+"/{id}/pause", s.handlePauseSyncRoot)
	mux.HandleFunc("POST "+prefix+base+"/{id}/resume", s.handleResumeSyncRoot)
	// 对账的进度与暂停/续跑（FR-37）：与上面的"盘级暂停"是**两件事**——
	// 盘级暂停停的是"还要不要同步"，对账级暂停停的是"这一轮扫描要不要继续"。
	// 前者落 sync_roots.state=paused，后者只打断当前对账轮次、盘仍是 active。
	mux.HandleFunc("GET "+prefix+base+"/{id}/reconcile/progress", s.handleReconcileProgress)
	mux.HandleFunc("POST "+prefix+base+"/{id}/reconcile/pause", s.handlePauseReconcile)
	mux.HandleFunc("POST "+prefix+base+"/{id}/reconcile/resume", s.handleResumeReconcile)
}

// ---- 驱动适配层：sync 包窄接口 ← service 层 ----

// cloudListerAdapter 把 service.Driver 适配成 sync.CloudLister
// （对账/预览只读目录树；CloudPath.Account 是账号 ID）。
type cloudListerAdapter struct{ svc *service.Service }

// List 实现 sync.CloudLister。
func (a cloudListerAdapter) List(ctx context.Context, dir model.CloudPath,
	page model.Page) (*model.ListResult, error) {

	d, err := a.svc.Driver(ctx, dir.Account)
	if err != nil {
		return nil, err
	}
	return d.List(ctx, dir, page)
}

// cloudDeleterAdapter 把 service.Driver 适配成 sync.CloudDeleter
// （删除传播；trash 由调用方按驱动能力决定）。
type cloudDeleterAdapter struct{ svc *service.Service }

// Delete 实现 sync.CloudDeleter。
func (a cloudDeleterAdapter) Delete(ctx context.Context, p model.CloudPath, trash bool) error {
	d, err := a.svc.Driver(ctx, p.Account)
	if err != nil {
		return err
	}
	return d.Delete(ctx, p, driver.DeleteOptions{Trash: trash})
}

// cloudSupportsTrash 读取驱动探测后的回收站能力。
func cloudSupportsTrash(ctx context.Context, svc *service.Service, accountID string) bool {
	d, err := svc.Driver(ctx, accountID)
	if err != nil {
		return false
	}
	return d.Capability().SupportsTrash
}

// syncReconciler 构造对账器（生产注入：真库 + 驱动列举 + 传输引擎提交 + 占位钩子）。
//
// progressRootID 为可选参数：传入时把对账器进度绑到该盘的进度登记项
// （`GET /sync-roots/{id}/reconcile/progress` 的数据源）。做成变参而不是
// 新函数，是为了让"只要状态不要进度"的既有调用点（方向预览、Estimate）
// 一个字都不用改——那些路径只需要影响面数字，进度噪声对它们没意义。
func (s *Server) syncReconciler(ctx context.Context, progressRootID ...string) (*sync.Reconciler, error) {
	opts := sync.ReconcilerOptions{
		Store:  s.svc.Store(),
		Lister: cloudListerAdapter{s.svc},
		// P0 十轮 Bug 1：经 service 提交器补全完整虚拟路径（/driveId/alias/rel）；
		// nil = 引擎未装配（只算状态不提交）。
		Transfers: s.svc.SyncTransfers(),
	}
	if len(progressRootID) > 0 && progressRootID[0] != "" {
		rid := progressRootID[0]
		opts.ProgressFn = func(p sync.ReconcileProgress) {
			s.noteReconcileProgress(rid, p)
		}
	}
	// T-19 运行时自适应：占位引擎注入（l1 稀疏 / cfapi 原生 / nil = M2 形态）。
	if s.opt.PlaceholderDecider != nil {
		if _, creator := s.opt.PlaceholderDecider(); creator != nil {
			opts.PlaceholderCreator = creator
		}
	}
	// 冲突服务（P0 十二轮）：对账检出冲突时建档并执行策略；此前没接 →
	// sync_state 标 conflict 但 conflicts 表无行（悬空、不可裁决）。
	opts.Conflicts = s.conflictService()
	// L1 阈值预下载（P0 十三轮）：设置项 sync.l1.inline_download_max_mb（默认 20MB）。
	opts.InlineDownloadMaxBytes = s.inlineDownloadMaxBytes(ctx)
	return sync.NewReconciler(opts)
}

// inlineDownloadMaxBytes 读取 L1 阈值预下载上限（MB → 字节）。
// 未设置/解析失败 → 默认 20MB；显式 0 → 关闭（恢复"一律占位"）。
func (s *Server) inlineDownloadMaxBytes(ctx context.Context) int64 {
	const scope = "global"
	raw := ""
	if st := s.svc.Store(); st != nil && st.Settings() != nil {
		if v, err := st.Settings().Get(ctx, SettingKeyInlineDownloadMaxMB, scope); err == nil {
			raw = strings.TrimSpace(v)
		}
	}
	mb := DefaultInlineDownloadMaxMB
	if raw != "" {
		if n, err := strconv.Atoi(raw); err == nil && n >= 0 {
			mb = n
		}
	}
	if mb <= 0 {
		return 0 // 关闭
	}
	return int64(mb) * 1024 * 1024
}

// conflictService 构造冲突服务（对账/引擎共用；采集失败返回 nil 表示降级）。
func (s *Server) conflictService() *sync.ConflictService {
	svc, err := sync.NewConflictService(sync.ConflictServiceOptions{
		Store:     s.svc.Store(),
		Transfers: s.svc.SyncTransfers(),
		Logger:    s.opt.Logger,
	})
	if err != nil {
		s.opt.Logger.Warn("sync.conflict_service_init_failed", "err", err.Error())
		return nil
	}
	return svc
}

// pollIntervalDefault 读取全局同步周期设置（sync.poll_interval_sec，秒）。
//
// 语义（P0 十六轮）：建盘请求未显式指定 pollInterval 时按该值落库，调度器
// 据此周期跑全树对账（云端变化收敛）。未设置 / 非整数 / 越界
// [MinPollIntervalSec, MaxPollIntervalSec] → 回落 SettingDefaultPollIntervalSec
// 并记 WARN（越界配置不阻断建盘，但必须可见）。
func (s *Server) pollIntervalDefault(ctx context.Context) int {
	const scope = "global"
	if ctx == nil {
		ctx = context.Background()
	}
	raw := ""
	if s.svc != nil {
		if st := s.svc.Store(); st != nil && st.Settings() != nil {
			if v, err := st.Settings().Get(ctx, SettingKeyPollIntervalSec, scope); err == nil {
				raw = strings.TrimSpace(v)
			}
		}
	}
	if raw == "" {
		return SettingDefaultPollIntervalSec
	}
	n, err := strconv.Atoi(raw)
	if err != nil {
		s.opt.Logger.Warn("sync.poll_interval.invalid",
			"key", SettingKeyPollIntervalSec, "value", raw, "err", err.Error(),
			"fallback", SettingDefaultPollIntervalSec)
		return SettingDefaultPollIntervalSec
	}
	if n < MinPollIntervalSec || n > MaxPollIntervalSec {
		s.opt.Logger.Warn("sync.poll_interval.out_of_range",
			"key", SettingKeyPollIntervalSec, "value", n,
			"min", MinPollIntervalSec, "max", MaxPollIntervalSec,
			"fallback", SettingDefaultPollIntervalSec)
		return SettingDefaultPollIntervalSec
	}
	return n
}

// serviceContext 返回服务级 ctx（不随任何 HTTP 请求取消）。
//
// 用于"必须在请求结束后继续运行"的组件（USN 实时监听、预热遍历）。Server
// 在 Start 时把启动 ctx 记入 baseCtx（context.WithoutCancel 化）；未启动
// （单测直接用 Handler）时回落 context.Background()，绝不返回 nil。
func (s *Server) serviceContext() context.Context {
	s.mu.Lock()
	ctx := s.baseCtx
	s.mu.Unlock()
	if ctx == nil {
		return context.Background()
	}
	return ctx
}

// startWatching 为新同步盘启动 USN 监听（未装配/非 active 时静默跳过）。
func (s *Server) startWatching(ctx context.Context, root *model.SyncRoot) {
	s.mu.Lock()
	mgr := s.watchMgr
	s.mu.Unlock()
	if mgr == nil {
		return
	}
	mgr.StartRoot(ctx, root)
}

// stopWatching 停止某同步盘监听（解绑/暂停）。
func (s *Server) stopWatching(rootID string) {
	s.mu.Lock()
	mgr := s.watchMgr
	s.mu.Unlock()
	if mgr != nil {
		mgr.StopRoot(rootID)
	}
}

// syncStateEngine 构造实时管线的状态引擎（intake 的 ChangeSink）。
// 与对账器同源装配：Store + service 提交器（完整虚拟路径补全）。
func (s *Server) syncStateEngine() sync.ChangeSink {
	if s.svc == nil || s.svc.Store() == nil {
		return nil
	}
	eng, err := sync.NewStateEngine(sync.StateEngineOptions{
		Store:     s.svc.Store(),
		Transfers: s.svc.SyncTransfers(),
		Conflicts: s.conflictService(),
		InlineDownloadMaxFn: func() int64 {
			return s.inlineDownloadMaxBytes(context.Background())
		},
		Now:    func() int64 { return time.Now().UnixMilli() },
		Logger: s.opt.Logger,
	})
	if err != nil {
		s.opt.Logger.Error("sync.state_engine_init_failed", "err", err.Error())
		return nil
	}
	return eng
}

// ---- 校验：五类非法绑定（验收①，SDD §12.2 #48 + 负向用例组） ----

// BindingProbes 抽象绑定校验的外部探测点，测试可全本地化替换。
type BindingProbes struct {
	// Existing 是同账号已有同步盘（嵌套/重复判定对象）。
	Existing []model.SyncRoot
	// StatLocal 探测本地路径：(存在, 是目录, 错误)。
	StatLocal func(abs string) (bool, bool, error)
	// ProbeWritable 探测目录可写（写入探测文件后删除）。
	ProbeWritable func(dir string) error
	// StatCloud 探测云端路径：(存在, 是目录, 错误)。
	StatCloud func(ctx context.Context, cloudRel string) (bool, bool, error)
}

// ValidateSyncRootBinding 是创建同步盘的独立校验函数。
//
// 五类非法绑定（拦截率 100%，顺序即判定顺序）：
//  1. 云端嵌套/重复 —— 同账号内已有同步盘的云端路径与本路径互为父子
//     （或相同）→ PARAM_CLOUD_NESTED；跨账号嵌套允许（SDD 负向用例 6）。
//  2. 本地嵌套 —— 已有同步盘的本地路径互为父子（Windows 大小写不敏感）
//     → PARAM_LOCAL_NESTED。
//  3. 系统目录 —— 卷根 / Windows / Program Files / ProgramData /
//     $Recycle.Bin / System Volume Information / AppData →
//     PARAM_LOCAL_SYSTEM_DIR。
//  4. 不可写 —— 目录写探测失败 → PARAM_LOCAL_NOT_WRITABLE。
//  5. 云端为文件 —— 云端路径已存在且不是目录 → PARAM_CLOUD_NOT_DIR。
func ValidateSyncRootBinding(ctx context.Context, accountID, cloudRel, localPath string,
	probes BindingProbes) error {

	if accountID == "" {
		return model.E(model.CodeParamInvalid, "缺少 accountId")
	}
	if localPath == "" {
		return model.E(model.CodeParamInvalid, "缺少 localPath")
	}

	// 本地必须存在且是目录。
	exists, isDir, err := probes.StatLocal(localPath)
	if err != nil {
		return model.Wrap(model.CodeParamInvalid, err, "探测本地路径失败: %s", localPath)
	}
	if !exists || !isDir {
		return model.E(model.CodeParamInvalid, "本地路径不存在或不是目录: %s", localPath)
	}

	// 类别 3：系统目录。
	if isSystemLocalDir(localPath) {
		return model.E(model.CodeParamLocalSystemDir,
			"本地路径是系统目录，禁止作为同步盘: %s", localPath)
	}

	// 类别 4：不可写。
	if probes.ProbeWritable != nil {
		if werr := probes.ProbeWritable(localPath); werr != nil {
			return model.Wrap(model.CodeParamLocalNotWritable, werr,
				"本地目录不可写: %s", localPath)
		}
	}

	// 类别 1+2：与同账号已有同步盘的嵌套/重复关系（按账号过滤——跨账号
	// 云端嵌套允许，SDD 负向用例 6；函数自身兜底，不依赖调用方传对切片）。
	for i := range probes.Existing {
		e := &probes.Existing[i]
		if e.AccountID != "" && e.AccountID != accountID {
			continue
		}
		if isCloudAncestorOrSelf(e.CloudRelPath, cloudRel) {
			return model.E(model.CodeParamCloudNested,
				"云端路径 %s 与已有同步盘 %s 的云端路径 %s 互为父子（或相同），"+
					"同一云目录不能被两条同步链路管理", cloudRel, e.ID, e.CloudRelPath)
		}
		if isLocalAncestorOrSelf(e.LocalPath, localPath) {
			return model.E(model.CodeParamLocalNested,
				"本地路径 %s 与已有同步盘 %s 的本地路径 %s 互为父子，"+
					"同一本地目录树不能被两个同步盘管理", localPath, e.ID, e.LocalPath)
		}
	}

	// 类别 5：云端为文件。
	if probes.StatCloud != nil {
		cExists, cIsDir, cerr := probes.StatCloud(ctx, cloudRel)
		if cerr != nil {
			return model.Wrap(model.CodeParamInvalid, cerr, "探测云端路径失败: %s", cloudRel)
		}
		if cExists && !cIsDir {
			return model.E(model.CodeParamCloudNotDir, "云端路径已是文件: %s", cloudRel)
		}
	}
	return nil
}

// isCloudAncestorOrSelf 判断 a、b 是否互为祖先/后代或相同（云端路径，区分
// 大小写，均须先经 normalizeCloudRelPath 规范化；账号根 "" 是一切路径的祖先）。
func isCloudAncestorOrSelf(a, b string) bool {
	if a == b {
		return true
	}
	if a == "" || b == "" {
		return true
	}
	return strings.HasPrefix(b, a+"/") || strings.HasPrefix(a, b+"/")
}

// isLocalAncestorOrSelf 判断 a、b 是否互为祖先/后代或相同（本地路径，
// Windows 文件系统大小写不敏感）。
func isLocalAncestorOrSelf(a, b string) bool {
	la := model.LowerASCII(filepath.Clean(a))
	lb := model.LowerASCII(filepath.Clean(b))
	if la == lb {
		return true
	}
	sep := string(filepath.Separator)
	return strings.HasPrefix(lb, la+sep) || strings.HasPrefix(la, lb+sep)
}

// systemDirSegments 是禁止绑定的系统目录段（大小写不敏感，卷根下的
// 首段命中即拒；AppData 单独按用户主目录前缀判定，见 isSystemLocalDir）。
var systemDirSegments = map[string]bool{
	"windows": true, "program files": true, "program files (x86)": true,
	"programdata": true, "$recycle.bin": true, "system volume information": true,
}

// isSystemLocalDir 判断本地路径是否为系统目录（卷根 / 系统首段 /
// 用户主目录下的 AppData）。
//
// 两个刻意放行：
//   - os.TempDir() 之下不判系统段——自动化测试与临时工具目录都在
//     %TEMP%（通常位于 AppData\Local\Temp），那里没有需要保护的资产，
//     放行才能让测试与脚本以临时目录构造同步盘；
//   - 用户主目录本身不拦（用户可能想同步 Documents 等真实目录）。
func isSystemLocalDir(path string) bool {
	clean := filepath.Clean(path)
	if tmp := os.TempDir(); tmp != "" {
		if model.LowerASCII(clean) == model.LowerASCII(filepath.Clean(tmp)) ||
			strings.HasPrefix(model.LowerASCII(clean)+string(filepath.Separator),
				model.LowerASCII(filepath.Clean(tmp))+string(filepath.Separator)) {
			return false
		}
	}
	rest := strings.TrimPrefix(clean, filepath.VolumeName(clean))
	rest = strings.Trim(rest, `/\`)
	if rest == "" {
		return true // 卷根（C:\）
	}
	segs := strings.FieldsFunc(rest, func(r rune) bool {
		return r == '/' || r == '\\'
	})
	if systemDirSegments[strings.ToLower(segs[0])] {
		return true
	}
	// AppData：仅拦用户主目录下的（避免误伤别处恰好叫 appdata 的业务目录）。
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		appData := model.LowerASCII(filepath.Join(home, "AppData"))
		if strings.HasPrefix(model.LowerASCII(clean)+string(filepath.Separator),
			appData+string(filepath.Separator)) {
			return true
		}
	}
	return false
}

// normalizeCloudRelPath 规范化云端相对路径（SDD 负向用例 5：合并重复 /、
// 去首尾 /，"//a" 与 "/a/" 归一为 "a" 再参与比较）。
func normalizeCloudRelPath(p string) string {
	p = strings.Trim(p, "/")
	for strings.Contains(p, "//") {
		p = strings.ReplaceAll(p, "//", "/")
	}
	return p
}

// ---- 影响面预览（验收③④） ----

// impactPreview 是影响面预览的响应体（openapi SyncRootCreate.impact 扩展版）。
type impactPreview struct {
	OnlyLocal      int64 `json:"onlyLocal"`
	OnlyCloud      int64 `json:"onlyCloud"`
	BothDiffer     int64 `json:"bothDiffer"`
	BothSame       int64 `json:"bothSame"`
	PendingDelete  int64 `json:"pendingDelete"`
	Conflict       int64 `json:"conflict"`
	Skipped        int64 `json:"skipped"`
	Errors         int64 `json:"errors"`
	ListRequests   int64 `json:"listRequests"`
	TasksSubmitted int64 `json:"tasksSubmitted"`
}

// toPreview 从 sync.Report 提取预览视图。
func toPreview(rep *sync.Report) impactPreview {
	return impactPreview{
		OnlyLocal: rep.OnlyLocal, OnlyCloud: rep.OnlyCloud,
		BothDiffer: rep.BothDiffer, BothSame: rep.BothSame,
		PendingDelete: rep.PendingDelete, Conflict: rep.Conflict,
		Skipped: rep.Skipped, Errors: rep.Errors,
		ListRequests: rep.ListRequests, TasksSubmitted: rep.TasksSubmitted,
	}
}

// ---- handler：列表 / 创建（含预览）/ 解绑 / 状态 / 确认 ----

// syncRootCreateBody 是 POST /sync-roots 的请求体。
type syncRootCreateBody struct {
	// SyncRootID 非空 = 对既有同步盘做切换预览（只允许 dryRun）。
	SyncRootID     string               `json:"syncRootId"`
	AccountID      string               `json:"accountId"`
	CloudPath      string               `json:"cloudPath"`
	LocalPath      string               `json:"localPath"`
	Direction      model.Direction      `json:"direction"`
	ConflictPolicy model.ConflictPolicy `json:"conflictPolicy"`
	DeletePolicy   model.DeletePolicy   `json:"deletePolicy"`
	// DryRun true = 只做校验 + 影响面预览，不落库不触发对账。
	DryRun bool `json:"dryRun"`
	// PollInterval 是周期对账秒数（0 = 取全局设置 sync.poll_interval_sec，默认 90；
	// 可传 60 便于验证反向同步）。
	PollInterval int `json:"pollInterval"`
}

// handleListSyncRoots 实现 GET /sync-roots。
func (s *Server) handleListSyncRoots(w http.ResponseWriter, r *http.Request) {
	roots, err := s.svc.Store().SyncRoots().List(r.Context())
	if err != nil {
		WriteError(w, r, err)
		return
	}
	WriteOK(w, r, roots)
}

// handleGetSyncRoot 实现 GET /sync-roots/{id}（P0 十八轮补口）。
//
// 响应体是**单个** SyncRoot 对象（data 直出，与列表项同形：pollInterval、
// lastReconcileAt、state 等字段一字不改），前端详情/切换预览都靠它取值。
// 不存在时透传 store 的错误（model.CodeStoreNotFound → 404 统一错误壳），
// 与 DELETE/{id}、GET/{id}/states 完全同一口径，不另造错误码。
func (s *Server) handleGetSyncRoot(w http.ResponseWriter, r *http.Request) {
	root, err := s.svc.Store().SyncRoots().Get(r.Context(), pathParam(r, "id"))
	if err != nil {
		WriteError(w, r, err)
		return
	}
	WriteOK(w, r, root)
}

// handleCreateSyncRoot 实现 POST /sync-roots（dryRun 预览 / 创建+首跑）。
func (s *Server) handleCreateSyncRoot(w http.ResponseWriter, r *http.Request) {
	var body syncRootCreateBody
	if err := decodeJSON(w, r, &body); err != nil {
		WriteError(w, r, err)
		return
	}

	// 切换预览分支：对既有同步盘覆盖方向后只读预估（验收④）。
	if body.SyncRootID != "" {
		s.handleDirectionPreview(w, r, &body)
		return
	}

	// 参数预校验（绑定校验与 Estimate 之前 fail fast）。
	if body.AccountID == "" {
		WriteError(w, r, model.E(model.CodeParamInvalid, "缺少 accountId"))
		return
	}
	if _, aerr := s.svc.Store().Accounts().Get(r.Context(), body.AccountID); aerr != nil {
		WriteError(w, r, aerr)
		return
	}
	cloudRel := normalizeCloudRelPath(body.CloudPath)
	if err := model.ValidateCloudRelPath(cloudRel); err != nil {
		WriteError(w, r, err)
		return
	}
	if body.LocalPath == "" {
		WriteError(w, r, model.E(model.CodeParamInvalid, "缺少 localPath"))
		return
	}
	if body.Direction == "" {
		body.Direction = model.DirBidir
	}
	if !body.Direction.IsValid() {
		WriteError(w, r, model.E(model.CodeParamInvalid, "非法同步方向: %s", body.Direction))
		return
	}
	if body.ConflictPolicy != "" && !body.ConflictPolicy.IsValid() {
		WriteError(w, r, model.E(model.CodeParamInvalid, "非法冲突策略: %s", body.ConflictPolicy))
		return
	}
	if body.DeletePolicy != "" && !body.DeletePolicy.IsValid() {
		WriteError(w, r, model.E(model.CodeParamInvalid, "非法删除策略: %s", body.DeletePolicy))
		return
	}

	// 强制点④（T-40）：只读空间拒绝 bidir/up_only 方向（PARAM_FAMILY_RO）。
	// down_only 放行（家庭云下载合法）；空间解析失败时透传错误，
	// 空间面未知则放行（写路径 GuardWrite 兜底，保证不误伤可用驱动）。
	if derr := s.svc.ValidateDirectionForCloudPath(r.Context(), body.AccountID, cloudRel, body.Direction); derr != nil {
		if model.CodeOf(derr) != model.CodeCloudNotFound {
			WriteError(w, r, derr)
			return
		}
	}

	if body.PollInterval != 0 &&
		(body.PollInterval < MinPollIntervalSec || body.PollInterval > MaxPollIntervalSec) {
		WriteError(w, r, model.E(model.CodeParamInvalid,
			"pollInterval 需在 %d~%d 秒之间: %d",
			MinPollIntervalSec, MaxPollIntervalSec, body.PollInterval))
		return
	}

	// 未显式指定周期 → 取全局设置（P0 十六/十七轮：sync.poll_interval_sec，默认 90）。
	pollInterval := body.PollInterval
	if pollInterval == 0 {
		pollInterval = s.pollIntervalDefault(r.Context())
	}

	// 草稿 root（M2 约束：engine 固定 hydrate_on_open）。
	draft := &model.SyncRoot{
		ID:             uuid.NewString(),
		AccountID:      body.AccountID,
		CloudRelPath:   cloudRel,
		LocalPath:      filepath.Clean(body.LocalPath),
		Direction:      body.Direction,
		ConflictPolicy: body.ConflictPolicy,
		DeletePolicy:   body.DeletePolicy,
		State:          model.SyncRootActive,
		Engine:         model.EngineHydrateOnOpen,
		PollInterval:   pollInterval, // 落库即固化（0 已按全局设置解析）
	}

	// 五类非法绑定校验（验收①）。
	existing, err := s.svc.Store().SyncRoots().ListByAccount(r.Context(), body.AccountID)
	if err != nil {
		WriteError(w, r, err)
		return
	}
	if err := s.validateBinding(r.Context(), body.AccountID, cloudRel, draft.LocalPath,
		existing); err != nil {
		WriteError(w, r, err)
		return
	}

	// 影响面预览（验收③：与实际对账同一判定管线）。
	rc, err := s.syncReconciler(r.Context())
	if err != nil {
		WriteError(w, r, err)
		return
	}
	rep, err := rc.Estimate(r.Context(), draft)
	if err != nil {
		WriteError(w, r, err)
		return
	}
	preview := toPreview(rep)

	if body.DryRun {
		WriteOK(w, r, map[string]any{"dryRun": true, "impact": preview})
		return
	}

	if err := s.svc.Store().SyncRoots().Create(r.Context(), draft); err != nil {
		WriteError(w, r, err)
		return
	}

	// 回收站快照恢复（P0 十七轮）：**同步**执行在首次对账与实时监听之前——
	// 恢复出来的文件会被随后的全量对账当作"仅本地"正常上传。仅在重绑到
	// **同一云盘路径且同一账号**时恢复（service 层按快照清单比对，防数据污染）。
	localRestore := s.restoreTrashOnRebind(draft)

	// 首次对账异步触发（验收②：创建到对账开始 ≤3s——本进程内起 goroutine
	// 无调度延迟；报告落 settings KV 供观测）。
	// 虽是"单次任务"而非循环，但它在后台跑全树对账（最容易踩驱动返回异常
	// 结构的地方），panic 无人 recover 同样带走整个进程 → 必须兜住。
	go logx.Guard("first_reconcile", s.opt.Logger, func() { s.runFirstReconcile(draft.ID) })
	// USN 实时监听（P0 十一轮）：新盘立即开始监听本地变更（失败降级 WARN，
	// 周期对账兜底）。必须传**服务级** ctx —— P0 十六轮根因：此处原本传
	// r.Context()，POST 返回即取消，监听从第一毫秒就是死的（解绑重绑后
	// 本地放文件很久都不同步，只能等周期对账）。
	s.startWatching(s.serviceContext(), draft)

	// openapi：localRestore 与解绑的 localCleanup 平级（P0 十七轮增量字段）。
	writeJSONStatus(w, r, http.StatusCreated, map[string]any{
		"root": draft, "impact": preview, "localRestore": localRestore,
	})
}

// restoreTrashOnRebind 执行重绑恢复并留日志（失败不影响建盘：降级为 WARN）。
//
// 返回恒非 nil（响应体直接回显 6 字段），异常路径由 report.Skipped/Reason 表达。
func (s *Server) restoreTrashOnRebind(root *model.SyncRoot) *service.RestoreReport {
	rep, err := s.svc.RestoreTrashSnapshot(s.serviceContext(), root)
	if err != nil {
		s.opt.Logger.Warn("sync.rebind.restore_failed",
			"root", root.ID, "err", err.Error())
		return &service.RestoreReport{Failed: []string{}, Skipped: true, Reason: "error"}
	}
	s.opt.Logger.Info("sync.rebind.restore_done",
		"root", root.ID,
		"restored", rep.Restored,
		"skippedSame", rep.SkippedSame,
		"renamed", rep.Renamed,
		"failed", len(rep.Failed),
		"skipped", rep.Skipped,
		"reason", rep.Reason)
	return rep
}

// handleDirectionPreview 处理 syncRootId 分支：切换方向预览（只读）。
func (s *Server) handleDirectionPreview(w http.ResponseWriter, r *http.Request, body *syncRootCreateBody) {
	if !body.DryRun {
		WriteError(w, r, model.E(model.CodeParamInvalid,
			"携带 syncRootId 时仅支持 dryRun 预览（正式切换请走解绑重建或方向端点）"))
		return
	}
	root, err := s.svc.Store().SyncRoots().Get(r.Context(), body.SyncRootID)
	if err != nil {
		WriteError(w, r, err)
		return
	}
	if body.Direction != "" {
		if !body.Direction.IsValid() {
			WriteError(w, r, model.E(model.CodeParamInvalid, "非法同步方向: %s", body.Direction))
			return
		}
		root.Direction = body.Direction
	}
	if body.ConflictPolicy != "" && body.ConflictPolicy.IsValid() {
		root.ConflictPolicy = body.ConflictPolicy
	}
	if body.DeletePolicy != "" && body.DeletePolicy.IsValid() {
		root.DeletePolicy = body.DeletePolicy
	}
	// 强制点④（T-40）：切换预览同样校验只读空间的方向相容性。
	if body.Direction != "" {
		if perr := s.svc.ValidateDirectionForCloudPath(r.Context(), root.AccountID, root.CloudRelPath, root.Direction); perr != nil {
			if model.CodeOf(perr) != model.CodeCloudNotFound {
				WriteError(w, r, perr)
				return
			}
		}
	}
	rc, err := s.syncReconciler(r.Context())
	if err != nil {
		WriteError(w, r, err)
		return
	}
	rep, err := rc.Estimate(r.Context(), root)
	if err != nil {
		WriteError(w, r, err)
		return
	}
	WriteOK(w, r, map[string]any{"dryRun": true, "impact": toPreview(rep)})
}

// ---- 方向切换：危险操作确认流（P0 十九轮）----

// localOnlyStrategy 是"切到仅下载后，本地独有文件怎么处理"的策略
// （openapi POST /sync-roots/{id}/direction 的内联枚举）。
type localOnlyStrategy string

// 三个策略取值（与 openapi 枚举逐字一致，新增值必须同步契约）。
const (
	// strategyUpload：先在**旧方向**下跑一次全量对账，把本地独有文件传上去
	// （用户意图：这些文件我要留在云端）。
	strategyUpload localOnlyStrategy = "upload"
	// strategyDiscard：把本地独有条目置 ignored（**绝不删本地文件**）。
	strategyDiscard localOnlyStrategy = "discard"
	// strategyKeepBoth：什么都不做，状态行原样保留（切回 bidir 可续传）。
	strategyKeepBoth localOnlyStrategy = "keep_both"
)

// directionDiscardBatch 是 discard 策略单次扫描的行数上限。
//
// SDD 长事务禁令：逐行 UpdateState、每类状态一次 ≤500 行的批，绝不
// "一个事务全表 UPDATE"（大同步盘会锁库数秒，UI 与对账全卡住）。
const directionDiscardBatch = 500

// discardMaxPages 是 discard 分页扫描的页数上限（500 × 200 = 10 万行）。
//
// 不是业务上限，而是**防呆阀**：每轮都会把命中行改成 ignored，因此下一轮
// 必不返回同一批（有进展）；设上限只为在 store 出现异常时不死循环——
// 触顶时说明远超任何合理同步盘规模，只 WARN 不静默。
const discardMaxPages = 200

// setDirectionBody 是 POST /sync-roots/{id}/direction 的请求体。
type setDirectionBody struct {
	// Direction 是目标方向（bidir/up_only/down_only，必填）。
	Direction model.Direction `json:"direction"`
	// LocalOnlyStrategy 是本地独有文件处理策略；切到 down_only 时必填。
	LocalOnlyStrategy localOnlyStrategy `json:"localOnlyStrategy"`
	// ConfirmToken 取自 403 响应里的 ConfirmChallenge.confirmToken；
	// 首次调用不带（服务端签发挑战）。
	ConfirmToken string `json:"confirmToken"`
}

// handleSetDirection 实现 POST /sync-roots/{id}/direction（P0 十九轮）。
//
// 两段式（openapi `ConfirmChallenge`）：
//  1. 不带 confirmToken → 算影响面 + 签发挑战，返回 **403 SYS_CONFIRM_REQUIRED**
//     且 data = ConfirmChallenge；
//  2. 带 confirmToken → 校验（未知/过期/影响面变化一律 **409 SYS_CONFIRM_STALE**）
//     → 执行本地独有文件策略 → 落库 → 200 `{estimatedChanged}`。
//
// 只读空间（家庭云）在 ①之前就 400 PARAM_FAMILY_RO：其可用方向只有 down_only，
// 切成别的方向语义不成立，"确认"也就无从谈起（契约明确不进确认流）。
//
// 并发：RootLock 包住 Estimate 与落库（与手动对账/周期对账同一把锁）。否则两次
// Estimate 之间方向被周期对账改掉，签发的 token 就失去"绑定影响面"的意义。
func (s *Server) handleSetDirection(w http.ResponseWriter, r *http.Request) {
	var body setDirectionBody
	if err := decodeJSON(w, r, &body); err != nil {
		WriteError(w, r, err)
		return
	}
	ctx := r.Context()
	id := pathParam(r, "id")
	root, err := s.svc.Store().SyncRoots().Get(ctx, id)
	if err != nil {
		WriteError(w, r, err)
		return
	}
	if !body.Direction.IsValid() {
		WriteError(w, r, model.E(model.CodeParamInvalid, "非法同步方向: %s", body.Direction))
		return
	}
	// 强制点④：只读空间直接 400，且**不签发挑战**。
	// 空间面未知（CLOUD_NOT_FOUND）时放行——与 handleDirectionPreview 同款，
	// 避免探测失败误伤可用驱动（真写入会由驱动层 GuardWrite 兜底）。
	if derr := s.svc.ValidateDirectionForCloudPath(ctx, root.AccountID,
		root.CloudRelPath, body.Direction); derr != nil {
		if model.CodeOf(derr) != model.CodeCloudNotFound {
			WriteError(w, r, derr)
			return
		}
	}
	strategy, serr := resolveLocalOnlyStrategy(root.Direction, body.Direction, body.LocalOnlyStrategy)
	if serr != nil {
		WriteError(w, r, serr)
		return
	}
	// 单盘互斥（同 handleReconcileNow）。
	s.mu.Lock()
	locks := s.syncLocks
	s.mu.Unlock()
	if locks != nil {
		if !locks.TryLock(id) {
			WriteError(w, r, model.E(model.CodeSysBusy, "该同步盘正在对账，请稍后重试"))
			return
		}
		defer locks.Unlock(id)
	}
	// 对账挂服务级 ctx：请求断开只影响响应，不该半途放弃已开始的估算/上传
	//（P0 十六轮同源根因：把长任务绑在请求 ctx 上会被"响应写完"杀死）。
	sctx := s.serviceContext()
	rc, rerr := s.syncReconciler(sctx)
	if rerr != nil {
		WriteError(w, r, rerr)
		return
	}
	newRoot := *root
	newRoot.Direction = body.Direction
	rep, eerr := rc.Estimate(sctx, &newRoot)
	if eerr != nil {
		WriteError(w, r, eerr)
		return
	}
	impact := s.directionImpact(sctx, id, rep)
	token := directionTokenOf(id, body.Direction, strategy, rep)

	if strings.TrimSpace(body.ConfirmToken) == "" {
		ch := s.issueChallenge(id, token, impact,
			directionConfirmReason(body.Direction, strategy, impact.Files))
		WriteErrorWithData(w, r, model.E(model.CodeSysConfirmRequired,
			"切换同步方向会改变 %d 个本地独有文件的处理方式，请确认后重放", impact.Files), ch)
		return
	}
	if cerr := s.consumeChallenge(id, strings.TrimSpace(body.ConfirmToken), token); cerr != nil {
		WriteError(w, r, cerr)
		return
	}
	ignored := s.applyLocalOnlyStrategy(sctx, root, strategy, rc)
	if uerr := s.svc.Store().SyncRoots().UpdateDirection(sctx, id, body.Direction); uerr != nil {
		WriteError(w, r, uerr)
		return
	}
	s.opt.Logger.Info("sync.direction.changed",
		"root", id, "from", string(root.Direction), "to", string(body.Direction),
		"strategy", string(strategy), "files", rep.OnlyLocal, "ignored", ignored)
	WriteOK(w, r, map[string]any{"estimatedChanged": rep.OnlyLocal})
}

// resolveLocalOnlyStrategy 决定本地独有文件的处理策略。
//
// 只有"能上传 → 不能上传"（切到 down_only）这一个迁移需要用户明示：其它迁移
// 不会让本地独有文件失去上传机会，缺失时默认 keep_both（零副作用、可续传），
// 这样老客户端只传 direction 也仍然可用。
func resolveLocalOnlyStrategy(from, to model.Direction, raw localOnlyStrategy) (localOnlyStrategy, error) {
	needChoice := from.AllowsUpload() && !to.AllowsUpload()
	switch raw {
	case "":
		if needChoice {
			return "", model.E(model.CodeParamInvalid,
				"切换到仅下载（down_only）时 localOnlyStrategy 必填：upload/discard/keep_both")
		}
		return strategyKeepBoth, nil
	case strategyUpload, strategyDiscard, strategyKeepBoth:
		return raw, nil
	default:
		return "", model.E(model.CodeParamInvalid,
			"非法 localOnlyStrategy: %s（仅支持 upload/discard/keep_both）", string(raw))
	}
}

// directionImpact 组装影响面（`ConfirmImpact`）。
//
// 文件数与样本都取自**同一轮预估**（`rep.OnlyLocal` / `rep.OnlyLocalSample`）：
// 预估值与实际执行 discard 的范围同口径，且不受状态表是否已有行影响。
//
// 为什么不直接查 sync_state：本地独有条目在表里可能是 `local_only`、
// `pending_upload`，甚至**还没有行**（文件刚落地、本轮对账未跑）。早期实现
// 只查 `local_only`，实测"影响面 3 个文件、样本 0 条"——用户被迫盲签，
// 而这恰恰是确认流存在的意义。DB 查询保留为兜底（旧调用方只给 rep 的计数时）。
//
// bytes 恒 0 见 confirm.go 的说明（M3 补真实聚合）。
func (s *Server) directionImpact(ctx context.Context, rootID string, rep *sync.Report) confirmImpact {
	imp := confirmImpact{Files: rep.OnlyLocal, Bytes: 0, Sample: []string{}}
	if n := len(rep.OnlyLocalSample); n > 0 {
		limit := n
		if limit > challengeSampleLimit {
			limit = challengeSampleLimit
		}
		imp.Sample = append(imp.Sample, rep.OnlyLocalSample[:limit]...)
		return imp
	}
	// 兜底：预估未给样本时按状态表抽样。`local_only` 与 `pending_upload` 都属
	// "仅本地"口径（与 sync 包 classify 的 OnlyLocal 定义一致），单查前者会漏。
	for _, st := range []model.SyncState{model.StateLocalOnly, model.StatePendingUpload} {
		if len(imp.Sample) >= challengeSampleLimit {
			break
		}
		rows, err := s.svc.Store().SyncStates().ListByState(ctx, rootID, st,
			challengeSampleLimit-len(imp.Sample))
		if err != nil {
			// 抽样只是 UI 展示用，失败不影响签发挑战（数还是准的）。
			s.opt.Logger.Warn("sync.direction.sample_failed", "root", rootID,
				"state", string(st), "err", err.Error())
			continue
		}
		for _, row := range rows {
			if len(imp.Sample) >= challengeSampleLimit {
				break
			}
			imp.Sample = append(imp.Sample, row.RelPath)
		}
	}
	return imp
}

// applyLocalOnlyStrategy 执行"切到仅下载前"的本地独有文件处置，返回置 ignored 的行数。
//
//   - upload：**在旧方向下**（库里 direction 尚未改）跑一次全量对账，把本地独有
//     文件传上去；失败只 WARN——方向切换本身不该被上传失败阻塞（用户仍可切，
//     失败的文件下一轮对账重试/或按失败原因排查）。
//   - discard：local_only + pending_upload 行置 ignored。**绝不删本地文件**，
//     每类状态一次 ≤500 行、逐行 UpdateState。
//   - keep_both：什么都不做。
func (s *Server) applyLocalOnlyStrategy(ctx context.Context, root *model.SyncRoot,
	strategy localOnlyStrategy, rc *sync.Reconciler) int64 {

	switch strategy {
	case strategyUpload:
		if rc == nil {
			return 0
		}
		if _, err := rc.Run(ctx, root.ID, sync.ModeFull); err != nil {
			s.opt.Logger.Warn("sync.direction.preupload_failed",
				"root", root.ID, "err", err.Error())
		}
		return 0
	case strategyDiscard:
		var ignored int64
		for _, from := range []model.SyncState{model.StateLocalOnly, model.StatePendingUpload} {
			// 分页直到取尽：单批 ≤500 行是**每批**的上限（SDD 长事务禁令），
			// 不是总量上限。只跑一批会让 >500 条的盘静默漏改——那些行留在
			// pending_upload 里，而新方向已不允许上传，UI 会永远显示"待上传"。
			capped := true
			for page := 0; page < discardMaxPages; page++ {
				rows, err := s.svc.Store().SyncStates().ListByState(ctx, root.ID, from, directionDiscardBatch)
				if err != nil {
					s.opt.Logger.Warn("sync.direction.discard_list_failed",
						"root", root.ID, "state", string(from), "err", err.Error())
					capped = false
					break
				}
				if len(rows) == 0 {
					capped = false
					break
				}
				now := time.Now().UnixMilli()
				for i := range rows {
					if uerr := s.svc.Store().SyncStates().UpdateState(ctx, root.ID, rows[i].RelPath,
						model.StateIgnored, model.SubIdle, "", "", now); uerr != nil {
						s.opt.Logger.Warn("sync.direction.discard_row_failed",
							"root", root.ID, "path", rows[i].RelPath, "err", uerr.Error())
						continue
					}
					ignored++
				}
				// 状态已改成 ignored 的行不会再被 ListByState(from) 返回，
				// 因此本轮必有进展；不足一批即说明取尽。
				if len(rows) < directionDiscardBatch {
					capped = false
					break
				}
			}
			if capped {
				// 触顶不是正常态：要么同步盘规模远超预期，要么 store 的
				// ListByState 没把已改行排除（那是 bug，不能被静默掩盖）。
				s.opt.Logger.Warn("sync.direction.discard_capped",
					"root", root.ID, "state", string(from),
					"pages", discardMaxPages, "batch", directionDiscardBatch, "ignored", ignored)
			}
		}
		return ignored
	default: // strategyKeepBoth
		return 0
	}
}

// directionConfirmReason 生成确认框副标题（前端原样展示，禁止自造文案）。
func directionConfirmReason(d model.Direction, strategy localOnlyStrategy, files int64) string {
	dirLabel := "双向同步"
	switch d {
	case model.DirUpOnly:
		dirLabel = "仅上传"
	case model.DirDownOnly:
		dirLabel = "仅下载"
	}
	var tail string
	switch strategy {
	case strategyUpload:
		tail = "本地独有文件会先上传到云端再切换"
	case strategyDiscard:
		tail = "本地独有文件将不再参与同步（仅改状态为 ignored，不删除本地文件）"
	default:
		tail = "本地独有文件保持原状，切回双向同步后可继续上传"
	}
	return fmt.Sprintf("切换到「%s」后，%d 个本地独有文件：%s", dirLabel, files, tail)
}

// validateBinding 组装生产探测点并调用 ValidateSyncRootBinding。
func (s *Server) validateBinding(ctx context.Context, accountID, cloudRel, localPath string,
	existing []model.SyncRoot) error {

	return ValidateSyncRootBinding(ctx, accountID, cloudRel, localPath, BindingProbes{
		Existing: existing,
		StatLocal: func(abs string) (bool, bool, error) {
			st, err := os.Stat(abs)
			if err != nil {
				if os.IsNotExist(err) {
					return false, false, nil
				}
				return false, false, err
			}
			return true, st.IsDir(), nil
		},
		ProbeWritable: func(dir string) error {
			f, err := os.CreateTemp(dir, ".csd-probe-*")
			if err != nil {
				return err
			}
			name := f.Name()
			if cerr := f.Close(); cerr != nil {
				return cerr
			}
			return os.Remove(name)
		},
		StatCloud: func(c context.Context, rel string) (bool, bool, error) {
			d, derr := s.svc.Driver(c, accountID)
			if derr != nil {
				return false, false, derr
			}
			e, serr := d.Stat(c, model.CloudPath{Account: accountID, RelPath: rel})
			if serr != nil {
				if model.CodeOf(serr) == model.CodeCloudNotFound {
					return false, false, nil
				}
				return false, false, serr
			}
			return true, e.IsDir, nil
		},
	})
}

// reconcileReportKey 是对账报告在 settings KV 的键前缀（scope = rootID）。
func reconcileReportKey(rootID string) string { return "reconcile_report:" + rootID }

// runFirstReconcile 异步执行首次全量对账并把报告落 settings KV。
// 失败不重试（后续增量对账与手动 reconcile 兜底），只记日志。
func (s *Server) runFirstReconcile(rootID string) {
	// 服务级 ctx：首次对账是建盘后异步跑的，与任何 HTTP 请求无关
	// （与 handleReconcileNow 同口径，P0 十九轮）。
	ctx := s.serviceContext()
	started := time.Now().UnixMilli()
	// 带进度登记：建盘后的首轮对账正是用户最想看到进度的那一次
	// （盘刚绑上、几万个文件要扫），不登记的话进度接口会一直回 idle。
	rep, _, err := s.trackedReconcile(ctx, rootID, sync.ModeFull)
	if err != nil {
		s.opt.Logger.Error("sync.first_reconcile_failed", "root", rootID, "err", err.Error())
		_ = s.svc.Store().SyncRoots().UpdateState(ctx, rootID,
			model.SyncRootError, model.PausedByNone, string(model.CodeOf(err)), err.Error())
		return
	}
	body, _ := json.Marshal(map[string]any{
		"startedAtMs": started, "finishedAtMs": time.Now().UnixMilli(),
		"onlyLocal": rep.OnlyLocal, "onlyCloud": rep.OnlyCloud,
		"bothDiffer": rep.BothDiffer, "bothSame": rep.BothSame,
		"pendingDelete": rep.PendingDelete, "conflict": rep.Conflict,
		"skipped": rep.Skipped, "errors": rep.Errors,
		"listRequests": rep.ListRequests, "tasksSubmitted": rep.TasksSubmitted,
	})
	if err := s.svc.Store().Settings().Set(ctx, reconcileReportKey(rootID), rootID, string(body)); err != nil {
		s.opt.Logger.Warn("sync.first_reconcile_report_save_failed", "root", rootID, "err", err.Error())
	}
}

// handleDeleteSyncRoot 实现 DELETE /sync-roots/{id}：解绑并清空该盘的状态面。
func (s *Server) handleDeleteSyncRoot(w http.ResponseWriter, r *http.Request) {
	id := pathParam(r, "id")
	ctx := r.Context()
	if _, err := s.svc.Store().SyncRoots().Get(ctx, id); err != nil {
		WriteError(w, r, err)
		return
	}
	// 先停 USN 监听（P0 十一轮）：清理期间不再产生事件/任务。
	s.stopWatching(id)
	// 解绑编排（P0 十五轮，service 层）：收集清单 → 删库 → 按开关清理本地。
	// 本地清理**只在**此路径发生；账号删除级联、认证失效等绝不触发。
	cl, err := s.svc.UnbindSyncRoot(ctx, id)
	if err != nil {
		WriteError(w, r, err)
		return
	}
	s.auditWrite(r, model.AuditSyncUnbind, id, fmt.Sprintf("localCleanup=%v", cl))
	// openapi 契约：200 + removed + localCleanup（P0 十五轮增量字段）。
	WriteOK(w, r, map[string]any{"removed": true, "localCleanup": cl})
}

// handleListSyncStates 实现 GET /sync-roots/{id}/states
// （游标分页 + status 筛选，验收⑤的查询面）。
func (s *Server) handleListSyncStates(w http.ResponseWriter, r *http.Request) {
	id := pathParam(r, "id")
	ctx := r.Context()
	if _, err := s.svc.Store().SyncRoots().Get(ctx, id); err != nil {
		WriteError(w, r, err)
		return
	}
	status := queryParam(r, "status")
	if status != "" && !model.SyncState(status).IsValid() {
		WriteError(w, r, model.E(model.CodeParamInvalid, "非法状态筛选: %s", status))
		return
	}
	root, rerr := s.svc.Store().SyncRoots().Get(ctx, id)
	if rerr != nil {
		WriteError(w, r, rerr)
		return
	}
	rows, next, err := s.svc.Store().SyncStates().ListPage(ctx, id, status,
		queryParam(r, "cursor"), queryInt(r, "limit", 100, 1000))
	if err != nil {
		WriteError(w, r, err)
		return
	}
	// L1 显式下载入口（P0 十三轮）：cloud_only（占位、内容未落地）条目附带
	// needsDownload + 提示 + 目标绝对路径，UI 据此显示"未下载（XX）+ [下载]"
	// 并调 POST /transfers {kind:download, path, dstPath}。
	entries := make([]syncStateEntry, 0, len(rows))
	for i := range rows {
		e := syncStateEntry{SyncStateRow: rows[i]}
		if rows[i].SyncState == model.StateCloudOnly {
			e.NeedsDownload = true
			e.DownloadHint = "未下载（点击下载）"
			e.DownloadDstPath = localAbsOf(root.LocalPath, rows[i].RelPath)
		}
		entries = append(entries, e)
	}
	WriteOK(w, r, map[string]any{
		"entries": entries, "nextCursor": next, "hasMore": next != "",
	})
}

// syncStateEntry 是同步盘状态条目（在状态行之上附加"待下载"展示字段）。
type syncStateEntry struct {
	model.SyncStateRow
	// NeedsDownload 表示本地是稀疏占位、内容未落地（用户需显式下载）。
	NeedsDownload bool `json:"needsDownload"`
	// DownloadHint 是 UI 文案："未下载（点击下载）"。
	DownloadHint string `json:"downloadHint,omitempty"`
	// DownloadDstPath 是建议的本地落地路径（可直接用于 POST /transfers）。
	DownloadDstPath string `json:"downloadDstPath,omitempty"`
}

// localAbsOf 拼接本地绝对路径（rel 用 / 分隔）。
func localAbsOf(localRoot, rel string) string {
	if rel == "" {
		return localRoot
	}
	return filepath.Join(localRoot, filepath.FromSlash(rel))
}

// syncRootConfirmBody 是 POST /sync-roots/{id}/confirm 的请求体。
type syncRootConfirmBody struct {
	// Token 是 T-15 PlanBatch 产出的 ConfirmToken（影响面确定性摘要）；
	// 空 token 在待确认影响面存在时返回 SYS_CONFIRM_REQUIRED。
	Token string `json:"token"`
}

// handleConfirmSyncRoot 实现 POST /sync-roots/{id}/confirm：
// 消费 T-15 的 ConfirmToken，执行该同步盘的待裁决批量删除。
func (s *Server) handleConfirmSyncRoot(w http.ResponseWriter, r *http.Request) {
	var body syncRootConfirmBody
	if err := decodeJSON(w, r, &body); err != nil {
		WriteError(w, r, err)
		return
	}
	id := pathParam(r, "id")
	ctx := r.Context()
	root, err := s.svc.Store().SyncRoots().Get(ctx, id)
	if err != nil {
		WriteError(w, r, err)
		return
	}
	ex, err := sync.NewDeleteExecutor(sync.DeleteExecutorOptions{
		Store:      s.svc.Store(),
		Cloud:      cloudDeleterAdapter{s.svc},
		CloudTrash: cloudSupportsTrash(ctx, s.svc, root.AccountID),
		Logger:     s.opt.Logger,
	})
	if err != nil {
		WriteError(w, r, err)
		return
	}
	if err := ex.ProcessPendingDeletes(ctx, root, body.Token); err != nil {
		WriteError(w, r, err)
		return
	}
	WriteOK(w, r, map[string]any{"status": "done"})
}

// conflictResolveBody 是 POST /sync-roots/{id}/conflicts/resolve 的请求体。
type conflictResolveBody struct {
	// RelPath 是冲突条目的相对路径（与 states 列表的 relPath 一致）。
	RelPath string `json:"relPath"`
	// Resolution：local_win（保留本地）/ cloud_win（保留云端）/ keep_both（双保留）/ ignore。
	Resolution model.ConflictResolution `json:"resolution"`
}

// handleResolveConflict 实现 POST /sync-roots/{id}/conflicts/resolve。
//
// 语义复用 sync.ConflictService.Resolve（含副本生成/上传/下载任务落地）。
// 未找到 open 冲突 → 409 SYS_CONFLICT_GONE；非法裁决 → 400。
func (s *Server) handleResolveConflict(w http.ResponseWriter, r *http.Request) {
	var body conflictResolveBody
	if err := decodeJSON(w, r, &body); err != nil {
		WriteError(w, r, err)
		return
	}
	id := pathParam(r, "id")
	ctx := r.Context()
	if body.RelPath == "" {
		WriteError(w, r, model.E(model.CodeParamInvalid, "缺少 relPath"))
		return
	}
	root, err := s.svc.Store().SyncRoots().Get(ctx, id)
	if err != nil {
		WriteError(w, r, err)
		return
	}
	rec, cerr := s.svc.Store().Conflicts().GetOpenByPath(ctx, id, body.RelPath)
	if cerr != nil || rec == nil {
		// 悬空 conflict 自愈（P0 十二轮）：sync_state 标 conflict 但 conflicts
		// 表无 open 行（历史数据：对账当时未接冲突服务）——不再报 CONFLICT_GONE，
		// 直接按本次裁决把状态行推进到对应 pending 态，下一轮对账/引擎立即执行。
		if herr := s.healDanglingConflict(ctx, root, body.RelPath, body.Resolution); herr != nil {
			WriteError(w, r, herr)
			return
		}
		WriteOK(w, r, map[string]any{"resolved": true, "relPath": body.RelPath,
			"resolution": body.Resolution, "selfHealed": true})
		return
	}
	svc, serr := sync.NewConflictService(sync.ConflictServiceOptions{
		Store:      s.svc.Store(),
		Transfers:  s.svc.SyncTransfers(),
		CloudTrash: cloudSupportsTrash(ctx, s.svc, root.AccountID),
		Logger:     s.opt.Logger,
	})
	if serr != nil {
		WriteError(w, r, serr)
		return
	}
	if rerr := svc.Resolve(ctx, rec.ID, body.Resolution); rerr != nil {
		WriteError(w, r, rerr)
		return
	}
	WriteOK(w, r, map[string]any{"resolved": true, "relPath": body.RelPath,
		"resolution": body.Resolution})
}

// healDanglingConflict 处理"状态行 conflict、冲突表无行"的悬空态（P0 十二轮）。
//
// 语义：local_win → pending_upload（本地覆盖云端）；cloud_win → pending_download
// （云端覆盖本地）；keep_both 无行可挂靠 → 400 指引。Base 清空避免旧基线干扰。
func (s *Server) healDanglingConflict(ctx context.Context, root *model.SyncRoot,
	relPath string, res model.ConflictResolution) error {

	row, gerr := s.svc.Store().SyncStates().Get(ctx, root.ID, relPath)
	if gerr != nil || row == nil || row.SyncState != model.StateConflict {
		return model.E(model.CodeSysConflictGone, "未找到 open 冲突: %s", relPath)
	}
	var target model.SyncState
	switch res {
	case model.ResolveLocalWin:
		target = model.StatePendingUpload
	case model.ResolveCloudWin:
		target = model.StatePendingDownload
	default:
		return model.E(model.CodeParamInvalid,
			"该条目为历史遗留冲突（无冲突记录）：仅支持 local_win / cloud_win")
	}
	row.SyncState = target
	row.TransferState = model.SubIdle
	row.Progress = 0
	row.Base = model.BaseVersion{} // 清基线：按用户裁决强制单向覆盖
	row.UpdatedAt = time.Now().UnixMilli()
	if uerr := s.svc.Store().SyncStates().Upsert(ctx, row); uerr != nil {
		return uerr
	}
	s.opt.Logger.Info("sync.conflict.dangling_healed",
		"root", root.ID, "path", relPath, "resolution", res, "state", target)
	return nil
}

// handleReconcileNow 实现 POST /sync-roots/{id}/reconcile（P0 十二轮）：
// 立即触发一次该盘全树对账并返回影响面（排查/验证反向同步用）。
// 单盘互斥：与周期对账、USN 溢出自愈共锁；被占用返回 409 BUSY。
//
// 对账本身挂在**服务级 ctx**（s.serviceContext）上：请求取消只该影响这次响应，
// 不该把已经开始的整树对账半途掐死（P0 十九轮修正，同 P0 十六轮同源根因）。
// 之前用 r.Context() 的后果是"客户端一断开就停"，配合 `defer locks.Unlock`
// 还要靠对账及时返回才放锁，语义上很难自洽。
func (s *Server) handleReconcileNow(w http.ResponseWriter, r *http.Request) {
	id := pathParam(r, "id")
	if _, err := s.svc.Store().SyncRoots().Get(r.Context(), id); err != nil {
		WriteError(w, r, err)
		return
	}
	s.mu.Lock()
	locks := s.syncLocks
	s.mu.Unlock()
	if locks != nil {
		if !locks.TryLock(id) {
			WriteError(w, r, model.E(model.CodeSysBusy, "该同步盘正在对账，请稍后重试"))
			return
		}
		defer locks.Unlock(id)
	}
	sctx := s.serviceContext()
	// 走带进度登记的入口：本次对账的进度可被
	// GET /sync-roots/{id}/reconcile/progress 看到，也能被 pause 打断
	// （此前直接 new 对账器跑，暂停端点根本无从找到"正在跑的那次"）。
	rep, track, rerr := s.trackedReconcile(sctx, id, sync.ModeFull)
	if rerr != nil {
		WriteError(w, r, rerr)
		return
	}
	paused := false
	if track != nil {
		track.mu.Lock()
		paused = track.paused
		track.mu.Unlock()
	}
	WriteOK(w, r, map[string]any{
		"mode":   "full",
		"paused": paused,
		"impact": map[string]any{
			"onlyLocal": rep.OnlyLocal, "onlyCloud": rep.OnlyCloud,
			"bothDiffer": rep.BothDiffer, "bothSame": rep.BothSame,
			"pendingDelete": rep.PendingDelete, "conflict": rep.Conflict,
			"tasksSubmitted": rep.TasksSubmitted, "errors": rep.Errors,
		},
	})
}
