// params.go：handler 的公共参数解析与响应辅助（T-09）。
//
// 规则：参数错误一律 400 + PARAM_*；解析层绝不 panic（有 recover 兜底但别依赖它）。

package api

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"strconv"
	"strings"

	"github.com/cloudsync/drive/internal/model"
)

// maxBodyBytes 是 JSON 请求体的上限（账号配置等都是小对象；上传走 raw 流不经这里）。
const maxBodyBytes = 1 << 20 // 1MB

// decodeJSON 解析请求体到 v（空体 → 400；超限 → 413）。
func decodeJSON(w http.ResponseWriter, r *http.Request, v any) error {
	if r.Body == nil || r.ContentLength == 0 {
		return model.E(model.CodeParamInvalid, "请求体为空")
	}
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxBodyBytes))
	if err := dec.Decode(v); err != nil {
		return model.Wrap(model.CodeParamInvalid, err, "请求体不是合法 JSON")
	}
	return nil
}

// decodeOptionalJSON 解析「可选请求体」到 v，返回是否真的带了 body。
//
// 为什么需要它：decodeJSON 把空体判成 400（对 required 请求体是对的），但契约里
// 有些端点的 requestBody **不是 required**（如 POST /cache/verify，缺省 mode=quick）。
// 在那里照抄 decodeJSON 会把「按契约不带 body」判成参数非法。
//
// 判空口径是「去空白后长度为 0」，不是 ContentLength==0——chunked 请求的
// ContentLength 是 -1，只认 ContentLength 会把带 body 的 chunked 请求当成没带、
// 静默用默认值（用户发 mode=full 却跑了 quick）。
func decodeOptionalJSON(w http.ResponseWriter, r *http.Request, v any) (bool, error) {
	if r.Body == nil {
		return false, nil
	}
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxBodyBytes))
	if err != nil {
		return false, model.Wrap(model.CodeParamInvalid, err, "读取请求体失败")
	}
	if len(bytes.TrimSpace(raw)) == 0 {
		return false, nil
	}
	if err := json.Unmarshal(raw, v); err != nil {
		return true, model.Wrap(model.CodeParamInvalid, err, "请求体不是合法 JSON")
	}
	return true, nil
}

// pathParam 取 URL 路径参数（Go 1.22 风格 {id}）。
func pathParam(r *http.Request, name string) string { return r.PathValue(name) }

// pathInt64 取 int64 型路径参数（如 /sync-entries/{nodeId}/retry 的 nodeId）。
//
// 非法/越界一律 PARAM_INVALID（400），不静默当 0：nodeId=0 在库里表示
// "对账尚未建立关联"，静默降级会让"参数打错"看起来像"这条记录没关联"。
func pathInt64(r *http.Request, name string) (int64, error) {
	raw := strings.TrimSpace(pathParam(r, name))
	if raw == "" {
		return 0, model.E(model.CodeParamInvalid, "缺少路径参数 %s", name)
	}
	n, err := strconv.ParseInt(raw, 10, 64)
	if err != nil {
		return 0, model.Wrap(model.CodeParamInvalid, err, "路径参数 %s 不是整数: %s", name, raw)
	}
	if n <= 0 {
		return 0, model.E(model.CodeParamInvalid, "路径参数 %s 必须为正整数: %s", name, raw)
	}
	return n, nil
}

// queryParam 取查询参数（去空白）。
func queryParam(r *http.Request, name string) string {
	return strings.TrimSpace(r.URL.Query().Get(name))
}

// queryInt 取整型查询参数（缺省/非法 → def）。
func queryInt(r *http.Request, name string, def, max int) int {
	raw := queryParam(r, name)
	if raw == "" {
		return def
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n < 1 {
		return def
	}
	if n > max {
		return max
	}
	return n
}

// requirePath 校验必填的 path 查询参数。
func requirePath(r *http.Request) (string, error) {
	p := queryParam(r, "path")
	if p == "" {
		return "", model.E(model.CodeParamInvalid, "缺少 path 参数")
	}
	return p, nil
}

// writeMsg 写一条纯文本消息的响应（诊断/测试端点用）。
func writeMsg(w http.ResponseWriter, r *http.Request, msg string) {
	WriteOK(w, r, map[string]string{"message": msg})
}
