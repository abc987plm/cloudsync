// SPDX-License-Identifier: AGPL-3.0-or-later
// handlers_cache.go —— M3 缓存七端点（契约 1~7，设计 §5）。
//
// 分层：api 只依赖 CacheAPI 窄接口与值类型，不 import internal/cache / hydrate / winfs。
// 错误一律 WriteError/WithData，HTTP 状态从 codeTable 取（424/400/403/409 见 Q3）。
package api

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/http"
	"strings"

	"github.com/cloudsync/drive/internal/model"
)

// permanentPinExpireAtMs 是 CacheAPI 内部约定的「永久钉住」哨兵值（见 options_ext.go
// 的 Pin 注释）：-1。wire 上是 expireAt 缺省 / pinExpireAt=0，两者在 handler 层换算。
const permanentPinExpireAtMs int64 = -1

// cacheEvictReq 是 POST /cache/evict 的请求体。
type cacheEvictReq struct {
	Scope        string `json:"scope"`
	Value        string `json:"value"`
	ConfirmToken string `json:"confirmToken,omitempty"`
}

// cacheSettingsReq 是 PATCH /cache/settings 的请求体。契约字段是 limitBytes（字节）。
// Limit 是 M3 早期 wire 字段名（`limit`）的**兼容别名**，仅在 limitBytes 缺失时生效：
// 「字段改名」不能让按旧名调用的客户端静默把上限当成 0、再被 `<= 0` 判成 400
// （那等于把改名变成功能性回归）。新客户端只该发 limitBytes。
type cacheSettingsReq struct {
	Root       string             `json:"root"`
	LimitBytes int64              `json:"limitBytes"`
	Limit      int64              `json:"limit,omitempty"`
	Policy     string             `json:"policy"`
	Weights    map[string]float64 `json:"weights"`
}

// limitOf 返回生效的缓存上限：契约字段优先，缺失（<=0）才回落旧字段名。
func (r cacheSettingsReq) limitOf() int64 {
	if r.LimitBytes > 0 {
		return r.LimitBytes
	}
	return r.Limit
}

// cacheHydrateReq 是 POST /cache/hydrate 的请求体。
type cacheHydrateReq struct {
	Path string `json:"path"`
}

// cacheReleaseReq 是 POST /cache/release 的请求体。
type cacheReleaseReq struct {
	Paths []string `json:"paths"`
}

// cachePinsReq 是 POST /cache/pins 的请求体。契约字段是 expireAt（Unix 毫秒，0/缺省 = 永久）。
// ExpireAtMs 是 M3 早期 wire 字段名（`expireAtMs`，-1 = 永久）的兼容别名，
// 仅在 expireAt 缺失时生效；理由同 cacheSettingsReq.Limit。
type cachePinsReq struct {
	Paths      []string `json:"paths"`
	ExpireAt   int64    `json:"expireAt"`
	ExpireAtMs int64    `json:"expireAtMs,omitempty"`
}

// expireAtOf 返回生效的过期时刻（契约字段优先，缺失才回落旧字段名）。
func (r cachePinsReq) expireAtOf() int64 {
	if r.ExpireAt != 0 {
		return r.ExpireAt
	}
	return r.ExpireAtMs
}

// pinExpireAtBackend 把 wire 语义（<=0 = 永久）折成 CacheAPI 内部的哨兵值（-1）。
func pinExpireAtBackend(expireAt int64) int64 {
	if expireAt <= 0 {
		return permanentPinExpireAtMs
	}
	return expireAt
}

// pinExpireAtWire 把内部哨兵值折回契约语义（0 = 永久）。
func pinExpireAtWire(expireAt int64) int64 {
	if expireAt <= 0 {
		return 0
	}
	return expireAt
}

// cachePinsView 是 POST /cache/pins 的响应 data：openapi 的 BatchResult
// （succeeded[] / failed[{path,code,msg}]）外加 pinExpireAt（0 = 永久）。
//
// 为什么另开类型而不是直接返回 PinResult：PinResult 是后端接口的返回
// （`{pinned[], failed[string]}`），与契约形状不同；转换放在 handler 层，
// 后端不必为了 wire 形状改签名。
type cachePinsView struct {
	model.BatchResult
	PinExpireAt int64 `json:"pinExpireAt"`
}

// cacheAPI 返回注入后端；未装配时返回 SYS_NOT_BUILT（可判定的业务状态）。
func (s *Server) cacheAPI() (CacheAPI, error) {
	if s == nil || s.opt.CacheAPI == nil {
		return nil, model.ErrNotBuilt.WithMsg("缓存后端未装配")
	}
	return s.opt.CacheAPI, nil
}

// handleCacheStatus 实现 GET /cache/status（契约 7）。
func (s *Server) handleCacheStatus(w http.ResponseWriter, r *http.Request) {
	api, err := s.cacheAPI()
	if err == nil {
		var view *CacheStatus
		view, err = api.Status(r.Context())
		if err == nil {
			WriteOK(w, r, view)
			return
		}
	}
	WriteError(w, r, err)
}

// handlePatchCacheSettings 实现 PATCH /cache/settings（契约 6）。
func (s *Server) handlePatchCacheSettings(w http.ResponseWriter, r *http.Request) {
	api, err := s.cacheAPI()
	if err != nil {
		WriteError(w, r, err)
		return
	}
	var req cacheSettingsReq
	if err := decodeJSON(w, r, &req); err != nil {
		WriteError(w, r, err)
		return
	}
	limit := req.limitOf()
	if limit <= 0 {
		WriteError(w, r, model.E(model.CodeParamOutOfRange, "缓存上限 limitBytes 必须为正数"))
		return
	}
	view, err := api.UpdateSettings(r.Context(), req.Root, limit, req.Policy, req.Weights)
	if err != nil {
		WriteError(w, r, err)
		return
	}
	WriteOK(w, r, view)
}

// handleCacheEvict 实现 POST /cache/evict（契约 1）。
//
// 首次调用无令牌 → 403 + 影响面挑战；重放时先核验令牌（STALE 单次有效），
// 再执行淘汰。DehydrateHook 在后端 Evict 中执行，脱水失败会跳过该条。
func (s *Server) handleCacheEvict(w http.ResponseWriter, r *http.Request) {
	api, err := s.cacheAPI()
	if err != nil {
		WriteError(w, r, err)
		return
	}
	var req cacheEvictReq
	if err := decodeJSON(w, r, &req); err != nil {
		WriteError(w, r, err)
		return
	}
	if req.Scope == "" {
		req.Scope = "all"
	}
	preview, err := api.EvictPreview(r.Context(), req.Scope, req.Value)
	if err != nil {
		WriteError(w, r, err)
		return
	}
	scope := scopePrefixCacheEvict + req.Scope + ":" + req.Value
	token := cacheEvictTokenOf(req.Scope, req.Value, preview)
	impact := confirmImpact{
		Files: preview.Candidates, Bytes: preview.Bytes,
		Sample: make([]string, 0, len(preview.Paths)),
	}
	for _, p := range preview.Paths {
		if len(impact.Sample) >= challengeSampleLimit {
			break
		}
		impact.Sample = append(impact.Sample, p)
	}
	if req.ConfirmToken == "" {
		ch := s.issueScopedChallenge(scope, token, impact,
			"即将淘汰选中的缓存内容并脱水对应占位文件", nil)
		WriteErrorWithData(w, r, model.E(model.CodeSysConfirmRequired), ch)
		return
	}
	if err := s.consumeScopedChallenge(scope, req.ConfirmToken, token); err != nil {
		WriteError(w, r, err)
		return
	}
	result, err := api.Evict(r.Context(), req.Scope, req.Value, req.ConfirmToken)
	if err != nil {
		WriteError(w, r, err)
		return
	}
	WriteOK(w, r, result)
}

// cacheEvictTokenOf 计算影响面摘要（scope/value/候选数/字节/样例全进摘要）。
// 摘要变化 → 旧令牌 STALE，防止"确认 A 集合却淘汰 B 集合"。
func cacheEvictTokenOf(scope, value string, preview *EvictPreview) string {
	h := sha256.New()
	_, _ = fmt.Fprintf(h, "%s|%s|%d|%d|", scope, value, preview.Candidates, preview.Bytes)
	for _, p := range preview.Paths {
		_, _ = fmt.Fprintf(h, "%s|", p)
	}
	return hex.EncodeToString(h.Sum(nil))[:32]
}

// handleCacheHydrate 实现 POST /cache/hydrate（契约 2）。
func (s *Server) handleCacheHydrate(w http.ResponseWriter, r *http.Request) {
	api, err := s.cacheAPI()
	if err != nil {
		WriteError(w, r, err)
		return
	}
	var req cacheHydrateReq
	if err := decodeJSON(w, r, &req); err != nil {
		WriteError(w, r, err)
		return
	}
	if strings.TrimSpace(req.Path) == "" {
		WriteError(w, r, model.E(model.CodeParamInvalid, "path 不得为空"))
		return
	}
	task, err := api.Hydrate(r.Context(), req.Path)
	if err != nil {
		WriteError(w, r, err)
		return
	}
	WriteOK(w, r, task)
}

// handleCacheRelease 实现 POST /cache/release（契约 5）。
func (s *Server) handleCacheRelease(w http.ResponseWriter, r *http.Request) {
	api, err := s.cacheAPI()
	if err != nil {
		WriteError(w, r, err)
		return
	}
	var req cacheReleaseReq
	if err := decodeJSON(w, r, &req); err != nil {
		WriteError(w, r, err)
		return
	}
	if len(req.Paths) == 0 {
		WriteError(w, r, model.E(model.CodeParamInvalid, "paths 不得为空"))
		return
	}
	res, err := api.Release(r.Context(), req.Paths)
	if err != nil {
		WriteError(w, r, err)
		return
	}
	WriteOK(w, r, res)
}

// handleCachePins 实现 POST /cache/pins（契约 3）。
// 到期时刻早于当前时刻由后端校验并返回 PARAM_OUT_OF_RANGE（400）。
// 响应 data 是契约的 BatchResult + pinExpireAt（0 = 永久）；succeeded/failed
// 为空时必须是 [] 而不是 null。
func (s *Server) handleCachePins(w http.ResponseWriter, r *http.Request) {
	api, err := s.cacheAPI()
	if err != nil {
		WriteError(w, r, err)
		return
	}
	var req cachePinsReq
	if err := decodeJSON(w, r, &req); err != nil {
		WriteError(w, r, err)
		return
	}
	if len(req.Paths) == 0 {
		WriteError(w, r, model.E(model.CodeParamInvalid, "paths 不得为空"))
		return
	}
	expireAt := req.expireAtOf()
	res, err := api.Pin(r.Context(), req.Paths, pinExpireAtBackend(expireAt))
	if err != nil {
		WriteError(w, r, err)
		return
	}
	WriteOK(w, r, newCachePinsView(res, expireAt))
}

// newCachePinsView 把后端返回（pinned / failed[string]）转成契约形状。
//
// 失败项只带 path 是后端接口的粒度（CacheAPI.Pin 只回失败路径，不带错误详情）；
// 为了不谎报细节，逐条 code 统一给 SYS_INTERNAL、msg 说明是钉住失败，
// 而不是编造 CLOUD_NOT_FOUND 之类后端根本没判定的码。
func newCachePinsView(res *PinResult, expireAt int64) *cachePinsView {
	batch := model.EmptyBatchResult()
	if res != nil {
		if len(res.Pinned) > 0 {
			batch.Succeeded = append(batch.Succeeded, res.Pinned...)
		}
		for _, p := range res.Failed {
			batch.Failed = append(batch.Failed, model.BatchItemError{
				Path: p,
				Code: string(model.CodeSysInternal),
				Msg:  "钉住失败（回源或落库未成功）",
			})
		}
	}
	return &cachePinsView{BatchResult: *batch, PinExpireAt: pinExpireAtWire(expireAt)}
}

// handleCacheUnpin 实现 DELETE /cache/pins/{path}（契约 4）。
//
// path 是整体 percent-encoded 的虚拟路径。Go 1.22 的 r.PathValue **已按 RFC 3986
// 解码**（模式匹配跑在转义形式上，取出的值已还原），因此这里绝不能再解一次：
// 再解一遍会把 `100%25.txt` 解成 `100%.txt` 后又对 `%` 报 invalid URL escape → 400，
// 并把 `a%2520b.txt` 解成 `a b.txt`（解到了错误的路径）。也绝不用 QueryUnescape（`+` 不是空格）。
// 响应 data 是契约的 {"removed": <整数>}：真删掉 1，未删（本来没缓存）0。
func (s *Server) handleCacheUnpin(w http.ResponseWriter, r *http.Request) {
	api, err := s.cacheAPI()
	if err != nil {
		WriteError(w, r, err)
		return
	}
	path := strings.TrimSpace(pathParam(r, "path"))
	if path == "" {
		WriteError(w, r, model.E(model.CodeParamInvalid, "缺少 path 路径参数"))
		return
	}
	freed, err := api.Unpin(r.Context(), path)
	if err != nil {
		WriteError(w, r, err)
		return
	}
	removed := int64(0)
	if freed > 0 {
		removed = 1
	}
	WriteOK(w, r, map[string]int64{"removed": removed})
}

// cacheVerifyReq 是 POST /cache/verify 的请求体。
//
// 契约里 `mode` 有 enum [quick, full] + default quick，且 **requestBody 不是 required**：
// 不带 body 必须等价于 quick，不能因为空体判 400（见 decodeOptionalJSON 的注释）。
// 大小写不做兼容：`Full` 一律 400，避免"看起来生效其实跑的是默认值"。
type cacheVerifyReq struct {
	Mode string `json:"mode"`
}

// 校验模式 token（与 openapi `mode` 枚举同字面量）。
const (
	verifyModeQuick = "quick"
	verifyModeFull  = "full"
)

// normalizeVerifyMode 做 wire 层枚举校验并把缺省值补成 quick。
//
// 为什么在 handler 也校验一次（后端 cache.Verifier 里还有一份）：这一层负责的是
// **契约违约的拒绝**（客户端发了枚举外的值 → 400，且请求不会触及任何存储），
// 后端那一份是防"有人绕过 HTTP 直接调 Verifier"。两处都不许删。
func normalizeVerifyMode(mode string) (string, error) {
	switch mode {
	case "":
		return verifyModeQuick, nil
	case verifyModeQuick, verifyModeFull:
		return mode, nil
	default:
		return "", model.E(model.CodeParamInvalid, "mode 只能是 quick 或 full，收到 %q", mode)
	}
}

// handleCacheVerifyStart 实现 POST /cache/verify（FR-47 校验作业受理）。
//
// 返回 **202** 而不是 200：校验是异步长跑作业，202 才是"已受理、结果稍后取"的
// 语义（客户端据此去轮询 GET）。错误面：400 mode 非法 / 409 SYS_BUSY 已有作业。
func (s *Server) handleCacheVerifyStart(w http.ResponseWriter, r *http.Request) {
	api, err := s.cacheAPI()
	if err != nil {
		WriteError(w, r, err)
		return
	}
	var req cacheVerifyReq
	if _, err := decodeOptionalJSON(w, r, &req); err != nil {
		WriteError(w, r, err)
		return
	}
	mode, err := normalizeVerifyMode(req.Mode)
	if err != nil {
		WriteError(w, r, err)
		return
	}
	view, err := api.VerifyStart(r.Context(), mode)
	if err != nil {
		WriteError(w, r, err)
		return
	}
	writeJSONStatus(w, r, http.StatusAccepted, view)
}

// handleCacheVerifyProgress 实现 GET /cache/verify/{jobId}（轮询进度）。
//
// jobId 不做任何解码：它是服务端生成的 `vf-<毫秒>-<序号>`，没有需要还原的转义。
// 未知 jobId → 404（契约错误列写的是 CLOUD_NOT_FOUND，客户端按码分支）。
func (s *Server) handleCacheVerifyProgress(w http.ResponseWriter, r *http.Request) {
	api, err := s.cacheAPI()
	if err != nil {
		WriteError(w, r, err)
		return
	}
	jobID := strings.TrimSpace(pathParam(r, "jobId"))
	if jobID == "" {
		WriteError(w, r, model.E(model.CodeParamInvalid, "缺少 jobId 路径参数"))
		return
	}
	view, err := api.VerifyProgress(r.Context(), jobID)
	if err != nil {
		WriteError(w, r, err)
		return
	}
	WriteOK(w, r, view)
}

// handleCacheVerifyCancel 实现 DELETE /cache/verify/{jobId}（FR-47「校验可取消」）。
//
// 已结束的作业不能取消（409 SYS_INVALID_STATE）——"取消一个跑完的作业"如果返回 200，
// UI 会把 done 显示成 canceled，用户就再也看不到"查完了、发现 3 个坏条"这个结论了。
func (s *Server) handleCacheVerifyCancel(w http.ResponseWriter, r *http.Request) {
	api, err := s.cacheAPI()
	if err != nil {
		WriteError(w, r, err)
		return
	}
	jobID := strings.TrimSpace(pathParam(r, "jobId"))
	if jobID == "" {
		WriteError(w, r, model.E(model.CodeParamInvalid, "缺少 jobId 路径参数"))
		return
	}
	view, err := api.VerifyCancel(r.Context(), jobID)
	if err != nil {
		WriteError(w, r, err)
		return
	}
	WriteOK(w, r, view)
}
