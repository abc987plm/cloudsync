// SPDX-License-Identifier: AGPL-3.0-or-later
// auth.go —— 扫码会话编排（T-37 M6，SDD §5.3.4 M6 行）。
//
// 编排回路（验收① 快照/录制层）：CreateSession（生成二维码）→ Poll 轮询
// （默认 2s 一次）→ confirmed 取回 Cookie 集合 → 必需字段校验 → 凭证交上层
// DPAPI 落库。轮询/超时参数全部可配；HTTP 细节经 QRTransport 注入 ——
// 生产接 open.e.189.cn 真实端点，测试用 docs/api-snapshots/189 录制响应回放。
//
// 真机 UAT-21（扫码 ≤90s）列入 docs/uat-m15-manual.md 人工清单；
// 本文件的自动化证据是 httptest 回放测试（auth_test.go）。
package alist189dual

import (
	"context"
	"net/url"
	"strings"
	"time"

	"github.com/cloudsync/drive/internal/model"
)

// QR 轮询参数（§5.3.4 M6：120s 超时、二维码刷新）。
const (
	// QRPollInterval 是轮询间隔（2s；过密会被风控盯上）。
	QRPollInterval = 2 * time.Second
	// QRSessionTimeout 是扫码会话总超时（120s；过期需刷新二维码）。
	QRSessionTimeout = 120 * time.Second
	// QRAcceptDeadline 是 UAT-21 的验收上限（用户扫码操作本身 ≤90s）。
	QRAcceptDeadline = 90 * time.Second
)

// QRStatus 是二维码轮询的状态（open.e.189.cn getQRCodeStatus.do 的 data.qrCodeStatus）。
type QRStatus string

// 状态枚举（api-snapshots/189/qrcode-status.json 的录制值域）。
const (
	// QRWaiting 二维码已生成，等待扫码。
	QRWaiting QRStatus = "1"
	// QRScanned 已扫码，等待手机端确认。
	QRScanned QRStatus = "2"
	// QRConfirmed 确认成功（响应附带登录 Cookie 集合）。
	QRConfirmed QRStatus = "3"
	// QRExpired 二维码过期（需刷新）。
	QRExpired QRStatus = "-1"
)

// QRCookieKeys 是登录成功后 Cookie 串的**会话字段候选**（按优先级排列）。
// 天翼的会话语义键名随版本变化：新版扫码/SSO 落 `SSON`，旧版 web 登录落
// `COOKIE_LOGIN_USER`（P0 三轮实测：用户扫码确认后 jar 里仅 SSON 无 COOKIE_LOGIN_USER）。
// 两者**任一**存在即视为会话已建立；都缺 = 会话不完整（后续请求必然 401，
// 宁可接入失败也不留「看起来能用其实掉线」的账号）。
// 保留为列表而非单键：天翼可能再次调整键名，命中记录（SessionCookieKey）可诊断。
var QRCookieKeys = []string{"SSON", QRCookieKey}

// QRCookieKey 是旧版 web 登录的会话键名（兼容保留；校验请用 QRCookieKeys/SessionCookieKey）。
const QRCookieKey = "COOKIE_LOGIN_USER"

// SessionCookieKey 返回命中的会话 Cookie 键名（按 QRCookieKeys 优先级）。
func SessionCookieKey(cookies map[string]string) (string, bool) {
	for _, k := range QRCookieKeys {
		if cookies[k] != "" {
			return k, true
		}
	}
	return "", false
}

// QRSession 是 CreateSession 的返回（二维码面）。
type QRSession struct {
	// Token 是轮询句柄（qrCodeToken）。
	Token string
	// ImagePNG 是二维码图片字节（前端直接 <img>）。
	ImagePNG []byte
	// Content 是二维码内容（扫码枪/无头环境兜底）。
	Content string
	// ExpiresAt 是二维码过期时刻。
	ExpiresAt time.Time
}

// QRPollResult 是一次轮询的结论。
type QRPollResult struct {
	Status QRStatus
	// Cookies 是 confirmed 时的 Cookie 集合（键 = Cookie 名）。
	// 这是 Init 唯一消费的凭证形态：alist 189 用 Cookie 自己换 sessionKey。
	Cookies map[string]string
	// Tokens 是 confirmed 时 getSessionForPC 返回的附加凭证（sessionKey/
	// accessToken/refreshToken 等，驼峰归一）。当前 alist 189/189pc 的 Addition
	// 不直接消费这些字段（189 用 cookie、189pc 用 user/pass），故只保留不覆盖
	// Cookie；供未来 token 面与诊断使用。快照/回放传输可留空（向后兼容）。
	Tokens map[string]string
	// Nickname 是云端昵称（授权成功后回填账号昵称）。
	Nickname string
}

// QRTransport 是扫码编排的 HTTP 面（生产/测试注入不同实现）。
type QRTransport interface {
	// CreateSession 生成一个扫码会话（对应 qrcodeGenerated.do）。
	CreateSession(ctx context.Context) (*QRSession, error)
	// Poll 轮询一次状态（对应 getQRCodeStatus.do）。
	Poll(ctx context.Context, token string) (*QRPollResult, error)
}

// QRAuthResult 是完整扫码编排的产物（凭证面，交给上层 DPAPI 加密落库）。
type QRAuthResult struct {
	// Cookies 是登录 Cookie 集合（已过必需字段校验）。
	Cookies map[string]string
	// Nickname 是云端昵称。
	Nickname string
	// Elapsed 是从会话建立到确认成功的耗时（UAT-21 断言 ≤90s 的观测量）。
	Elapsed time.Duration
	// RefreshedCount 是二维码刷新次数（0 = 一次扫码成功）。
	RefreshedCount int
}

// RunQRSession 编排一次完整扫码授权。
//
// 参数：pollInterval 轮询间隔（0 = QRPollInterval）、maxDur 会话总超时
// （0 = QRSessionTimeout）。二维码过期（QRExpired）时自动刷新一次并继续
// （RefreshedCount 计数）；ctx 取消立即返回（探测循环/HTTP 请求都可中断）。
func RunQRSession(ctx context.Context, tr QRTransport, pollInterval, maxDur time.Duration, now func() time.Time) (*QRAuthResult, error) {
	if tr == nil {
		return nil, model.E(model.CodeParamInvalid, "QRTransport 未注入")
	}
	if pollInterval <= 0 {
		pollInterval = QRPollInterval
	}
	if maxDur <= 0 {
		maxDur = QRSessionTimeout
	}
	if now == nil {
		now = time.Now
	}
	start := now()

	sess, err := tr.CreateSession(ctx)
	if err != nil {
		// P0：err 是 error 不是 HTTP 响应体——直接归一透传（保留 code+message），
		// 不得再对 err.Error() 做 ExtractBizCode（必失败 → 空业务码 → NET_RESET）。
		return nil, NormalizeAuthError("qr_create", err)
	}
	refreshed := 0
	ticker := time.NewTicker(pollInterval)
	defer ticker.Stop()

	for {
		if now().Sub(start) > maxDur {
			return nil, model.E(model.CodeAuthExpired,
				"扫码会话超时（%s），请重新发起授权", maxDur)
		}
		select {
		case <-ctx.Done():
			return nil, model.Wrap(model.CodeNetCanceled, ctx.Err(), "扫码授权被取消")
		case <-ticker.C:
		}
		res, perr := tr.Poll(ctx, sess.Token)
		if perr != nil {
			// 单次轮询失败不终止会话（网络抖动容错），累计超时兜底。
			continue
		}
		switch res.Status {
		case QRConfirmed:
			if rerr := validateQRCookies(res.Cookies); rerr != nil {
				return nil, rerr
			}
			return &QRAuthResult{
				Cookies:        res.Cookies,
				Nickname:       res.Nickname,
				Elapsed:        now().Sub(start),
				RefreshedCount: refreshed,
			}, nil
		case QRExpired:
			// 二维码过期 → 刷新一次（§5.3.4 M6「二维码刷新」）。
			ns, cerr := tr.CreateSession(ctx)
			if cerr != nil {
				return nil, WrapBizError("qr_refresh", "", 0, cerr)
			}
			sess = ns
			refreshed++
		case QRWaiting, QRScanned:
			// 继续轮询。
		default:
			return nil, WrapBizError("qr_status", string(res.Status), 0, nil)
		}
	}
}

// validateQRCookies 校验 Cookie 串的会话字段（M6「Cookie 串必需字段校验」）。
// 放宽口径（P0 三轮）：SSON / COOKIE_LOGIN_USER 任一存在即通过；都缺时报错点名两者。
func validateQRCookies(cookies map[string]string) error {
	if len(cookies) == 0 {
		return model.E(model.CodeAuthInvalidGrant, "扫码成功但未取得登录 Cookie")
	}
	if _, ok := SessionCookieKey(cookies); !ok {
		return model.E(model.CodeAuthInvalidGrant,
			"登录 Cookie 缺少会话字段（需要 %s 之一；会话不完整，拒绝接入）",
			strings.Join(QRCookieKeys, " 或 "))
	}
	return nil
}

// ValidateCookieString 是「粘贴 Cookie 串」接入方式的同一校验入口
// （AuthKindCookieString；键值以分号分隔的 Cookie 串）。
func ValidateCookieString(raw string) (map[string]string, error) {
	cookies := ParseCookieString(raw)
	if err := validateQRCookies(cookies); err != nil {
		return nil, err
	}
	return cookies, nil
}

// ParseCookieString 解析 Cookie 串（"k1=v1; k2=v2" → map；宽松容错）。
//
// 与 SerializeCookieString 严格配对：值是 url.QueryEscape 编码态，此处解码；
// 解码失败保留原文（兼容历史存量未编码串与裸值）。
func ParseCookieString(raw string) map[string]string {
	out := map[string]string{}
	for _, part := range splitAndTrim(raw, ';') {
		k, v, ok := cut2(part, '=')
		if !ok || k == "" {
			continue
		}
		if uv, uerr := url.QueryUnescape(v); uerr == nil {
			v = uv
		}
		out[k] = v
	}
	return out
}

// SerializeCookieString 把 Cookie 集合序列化回 Cookie 串（落库前统一形态）。
//
// 值中的 ';' / ',' / 空格 / 引号 / '%' 等一律 url.QueryEscape —— SSON 等会话值
// 是长 base64/JWT 形态，裸拼会被 Cookie 串自身的 '; ' 分隔符破坏（P0 四轮）。
// 键名按键排序，序列化结果确定（日志/测试可比对）。往返无损由属性测试保证。
func SerializeCookieString(cookies map[string]string) string {
	keys := sortedKeys(cookies)
	parts := make([]string, 0, len(keys))
	for _, k := range keys {
		parts = append(parts, k+"="+url.QueryEscape(cookies[k]))
	}
	return strings.Join(parts, "; ")
}

// ---- 小工具（避免为 3 个函数拉 strings 大表）----

func splitAndTrim(s string, sep byte) []string {
	var out []string
	start := 0
	for i := 0; i <= len(s); i++ {
		if i == len(s) || s[i] == sep {
			part := trimSpaceASCII(s[start:i])
			if part != "" {
				out = append(out, part)
			}
			start = i + 1
		}
	}
	return out
}

func cut2(s string, sep byte) (before, after string, found bool) {
	for i := 0; i < len(s); i++ {
		if s[i] == sep {
			return trimSpaceASCII(s[:i]), trimSpaceASCII(s[i+1:]), true
		}
	}
	return s, "", false
}

func trimSpaceASCII(s string) string {
	start, end := 0, len(s)
	for start < end && isSpaceASCII(s[start]) {
		start++
	}
	for end > start && isSpaceASCII(s[end-1]) {
		end--
	}
	return s[start:end]
}

func isSpaceASCII(c byte) bool {
	return c == ' ' || c == '\t' || c == '\r' || c == '\n'
}

// errText 返回错误文本（P0：绝不用 errors.Unwrap——对未包装 error 返回 nil → "<nil>"，
// 会把真实原因伪装成空串/空指针文本，双重吞错的另一半）。
func errText(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}
