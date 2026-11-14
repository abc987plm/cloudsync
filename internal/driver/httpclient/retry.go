package httpclient

import (
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/cloudsync/drive/internal/model"
)

// RetryPolicy 是重试策略（SDD §4.3 决策 3 / §11.4）。
type RetryPolicy struct {
	// MaxAttempts 是总尝试次数（含首次）。
	MaxAttempts int
	// BaseDelay 是首次退避基数。
	BaseDelay time.Duration
	// Factor 是退避倍数。
	Factor float64
	// MaxDelay 是单次退避上限（同时是 Retry-After 的上限）。
	MaxDelay time.Duration
	// JitterPct 是抖动百分比（0–30），避免同账号多连接同时重试造成尖峰。
	JitterPct int
	// HonorRetryAfter 为 true 时优先使用服务端给出的 Retry-After。
	HonorRetryAfter bool
}

// DefaultRetryPolicy 是元数据请求的默认策略（SDD §17.3：幂等请求重试 2 次，仅 NET_）。
func DefaultRetryPolicy() RetryPolicy {
	return RetryPolicy{
		MaxAttempts:     3, // 首次 + 2 次重试
		BaseDelay:       500 * time.Millisecond,
		Factor:          2.0,
		MaxDelay:        30 * time.Second,
		JitterPct:       20,
		HonorRetryAfter: true,
	}
}

// Backoff 计算第 attempt 次（1 基）重试前的等待时长。
//
// 抖动用确定性公式（按 attempt 与基数取模），不依赖随机源：
// 这样单测可断言具体值，且多进程/多连接之间的相位自然错开。
func (p RetryPolicy) Backoff(attempt int) time.Duration {
	if attempt < 1 {
		attempt = 1
	}
	base := p.BaseDelay
	if base <= 0 {
		base = 500 * time.Millisecond
	}
	factor := p.Factor
	if factor < 1 {
		factor = 1
	}
	d := float64(base)
	for i := 1; i < attempt; i++ {
		d *= factor
		if p.MaxDelay > 0 && time.Duration(d) > p.MaxDelay {
			d = float64(p.MaxDelay)
			break
		}
	}
	if p.JitterPct > 0 {
		jitter := int64(d) * int64(p.JitterPct) / 100
		if jitter > 0 {
			// 以 attempt 的奇偶决定加减，范围 ±JitterPct%，结果可预测。
			if attempt%2 == 0 {
				d += float64(jitter)
			} else {
				d -= float64(jitter)
			}
		}
	}
	if d < 0 {
		d = 0
	}
	if p.MaxDelay > 0 && time.Duration(d) > p.MaxDelay {
		d = float64(p.MaxDelay)
	}
	return time.Duration(d)
}

// IsIdempotent 判断 HTTP 方法是否幂等（决定能否自动重试）。
func IsIdempotent(method string) bool {
	switch strings.ToUpper(method) {
	case http.MethodGet, http.MethodHead, http.MethodPut, http.MethodDelete, http.MethodOptions, "PROPFIND":
		return true
	default:
		// POST/PATCH 不幂等：重试可能造成重复创建（例如重复建目录、重复删除）。
		return false
	}
}

// shouldRetryStatus 判断状态码是否值得重试。
func shouldRetryStatus(code int) bool {
	switch code {
	case http.StatusTooManyRequests, // 429
		http.StatusInternalServerError, // 500
		http.StatusBadGateway,          // 502
		http.StatusServiceUnavailable,  // 503
		http.StatusGatewayTimeout:      // 504
		return true
	default:
		return false
	}
}

// CanRetryError 判断错误是否可重试（仅网络类与限流类）。
func CanRetryError(err error) bool {
	if err == nil {
		return false
	}
	appErr, ok := model.AsAppError(err)
	if !ok {
		return false
	}
	return appErr.Retryable
}

// ParseRetryAfter 解析 Retry-After 头（支持"秒数"与"HTTP 日期"两种格式，RFC 7231 §7.1.3）。
//
// 返回 0 表示头部缺失或无法解析；小于等于当前时刻的日期返回 0。
// 上限截断到 1 小时：见过某些服务返回 86400 秒，直接照做会让账号"假死"一天。
func ParseRetryAfter(header string, now time.Time) time.Duration {
	const maxWait = time.Hour
	h := strings.TrimSpace(header)
	if h == "" {
		return 0
	}
	if secs, err := strconv.ParseInt(h, 10, 64); err == nil {
		if secs <= 0 {
			return 0
		}
		d := time.Duration(secs) * time.Second
		if d > maxWait {
			return maxWait
		}
		return d
	}
	if t, err := http.ParseTime(h); err == nil {
		d := t.Sub(now)
		if d <= 0 {
			return 0
		}
		if d > maxWait {
			return maxWait
		}
		return d
	}
	// 少数服务端把 GMT 写成 "UTC"（非 RFC 7231 但实际存在），补一条宽松解析。
	if t, err := time.Parse(time.RFC1123, h); err == nil {
		d := t.Sub(now)
		if d <= 0 {
			return 0
		}
		if d > maxWait {
			return maxWait
		}
		return d
	}
	return 0
}
