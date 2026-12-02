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
	"net/url"
	"strings"

	"github.com/cloudsync/drive/internal/model"
)

// cacheEvictReq 是 POST /cache/evict 的请求体。
type cacheEvictReq struct {
	Scope        string `json:"scope"`
	Value        string `json:"value"`
	ConfirmToken string `json:"confirmToken,omitempty"`
}

// cacheSettingsReq 是 PATCH /cache/settings 的请求体。
type cacheSettingsReq struct {
	Root    string             `json:"root"`
	Limit   int64              `json:"limit"`
	Policy  string             `json:"policy"`
	Weights map[string]float64 `json:"weights"`
}

// cacheHydrateReq 是 POST /cache/hydrate 的请求体。
type cacheHydrateReq struct {
	Path string `json:"path"`
}

// cacheReleaseReq 是 POST /cache/release 的请求体。
type cacheReleaseReq struct {
	Paths []string `json:"paths"`
}

// cachePinsReq 是 POST /cache/pins 的请求体（expireAtMs=-1 永久）。
type cachePinsReq struct {
	Paths      []string `json:"paths"`
	ExpireAtMs int64    `json:"expireAtMs"`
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
	if req.Limit <= 0 {
		WriteError(w, r, model.E(model.CodeParamOutOfRange, "缓存上限必须为正数"))
		return
	}
	view, err := api.UpdateSettings(r.Context(), req.Root, req.Limit, req.Policy, req.Weights)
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
	res, err := api.Pin(r.Context(), req.Paths, req.ExpireAtMs)
	if err != nil {
		WriteError(w, r, err)
		return
	}
	WriteOK(w, r, res)
}

// handleCacheUnpin 实现 DELETE /cache/pins/{path}（契约 4）。
// 唯一带 path 参数的端点：按 RFC 3986 解 %XX，绝不用 QueryUnescape（+ 不是空格）。
func (s *Server) handleCacheUnpin(w http.ResponseWriter, r *http.Request) {
	api, err := s.cacheAPI()
	if err != nil {
		WriteError(w, r, err)
		return
	}
	raw := pathParam(r, "path")
	if strings.TrimSpace(raw) == "" {
		WriteError(w, r, model.E(model.CodeParamInvalid, "缺少 path 路径参数"))
		return
	}
	decoded, uErr := url.PathUnescape(raw)
	if uErr != nil {
		WriteError(w, r, model.Wrap(model.CodeParamInvalid, uErr, "路径 %XX 解码失败"))
		return
	}
	freed, err := api.Unpin(r.Context(), decoded)
	if err != nil {
		WriteError(w, r, err)
		return
	}
	WriteOK(w, r, map[string]int64{"freedBytes": freed})
}
