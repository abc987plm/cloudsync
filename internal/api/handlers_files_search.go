// handlers_files_search.go：索引搜索（GET /files/search，M3）。
//
// 默认仅索引搜索（`deep=0`）。`deep=1` 需要"服务端搜索或递归扫描驱动"，
// 本期**不实现也不静默降级**——静默按索引返回会让前端在"深层文件搜不到"时
// 以为"没有这个文件"。做法是复用既有的 `unsupportedTo501`（同包
// handlers_account_ops.go）：错误码仍是 `DRIVER_UNSUPPORTED`（不新造码，
// 否则 `model/errors_test.go` 的码表约束与既有 501 口径都会破），状态改 501。
package api

import (
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/cloudsync/drive/internal/model"
	"github.com/cloudsync/drive/internal/store"
)

// handleSearchFiles 实现 GET /files/search?q=&scope=&path=&deep=。
//
// 状态码：
//   - 200：`{items, truncated, maxResults}`
//   - 400：q 为空 / scope 非法 / scope 需要 path 但未给（PARAM_INVALID）
//   - 501：deep=1（能力未实现，不是参数错误）
func (s *Server) handleSearchFiles(w http.ResponseWriter, r *http.Request) {
	q := queryParam(r, "q")
	if q == "" {
		WriteError(w, r, model.E(model.CodeParamInvalid, "缺少搜索关键词 q"))
		return
	}
	if err := requireDeepSupported(r); err != nil {
		WriteError(w, r, unsupportedTo501(err,
			"deep=1 需要对驱动做递归扫描，M5 随 FTS5 一并提供；当前仅索引搜索"))
		return
	}
	scope, err := parseSearchScope(queryParam(r, "scope"))
	if err != nil {
		WriteError(w, r, err)
		return
	}
	start := time.Now()
	res, err := s.svc.SearchFiles(r.Context(), q, scope, queryParam(r, "path"))
	if err != nil {
		WriteError(w, r, err)
		return
	}
	// 不记关键词原文：那会把用户的文件名/关键词写进日志（索引文件名属敏感信息）。
	s.opt.Logger.InfoContext(r.Context(), "files.search.done",
		"scope", string(scope), "q_len", len(q), "hits", len(res.Items),
		"truncated", res.Truncated, "dur_ms", time.Since(start).Milliseconds())
	WriteOK(w, r, res)
}

// parseSearchScope 解析 scope（缺省 account；非法值 400，**不静默回落**）。
//
// 静默回落的后果：前端把 scope=dir 拼错成 scope=dri 时，用户会拿到"整个账号
// 的结果"却以为那是"这个目录的结果"——错误的方向比错误本身更难排查。
func parseSearchScope(raw string) (store.SearchScope, error) {
	switch store.SearchScope(raw) {
	case "":
		return store.SearchScopeAccount, nil
	case store.SearchScopeDir, store.SearchScopeAccount, store.SearchScopeAll:
		return store.SearchScope(raw), nil
	default:
		return "", model.E(model.CodeParamInvalid,
			"非法搜索范围: %s（仅支持 dir/account/all）", raw)
	}
}

// requireDeepSupported 校验 deep 参数；deep=1 返回 DRIVER_UNSUPPORTED（由调用方重映射 501）。
func requireDeepSupported(r *http.Request) error {
	raw := queryParam(r, "deep")
	if raw == "" {
		return nil
	}
	deep, err := strconv.Atoi(strings.TrimSpace(raw))
	if err != nil {
		return model.E(model.CodeParamInvalid, "deep 必须是 0 或 1，实际 %q", raw)
	}
	switch deep {
	case 0:
		return nil
	case 1:
		return model.ErrUnsupported
	default:
		return model.E(model.CodeParamInvalid, "deep 必须是 0 或 1，实际 %d", deep)
	}
}
