// 本文件是传输失败的唯一裁决表（"错误 → 策略"）。
//
// 为什么集中在一处：一次失败要同时决定四件事——要不要重试、等多久、
// 要不要停账号、任务算不算死。散落在上传/下载两处写 20 个 if 的话，
// 必然出现"上传 429 会退避、下载 429 直接失败"这种不对称 bug。
//
// 铁律：**每个错误码恰好落到一条策略**（表驱动单测保证 Default 分支不会
// 悄悄吞掉新错误码——未登记的一律终态失败，宁可失败得早也不要盲目重试）。

package transport

import (
	"time"

	"github.com/cloudsync/drive/internal/model"
)

// Policy 是失败处理策略（四选一）。
type Policy string

// 策略枚举。
const (
	// PolicyRetry 立即重试（不等待）。
	PolicyRetry Policy = "retry"
	// PolicyBackoff 延迟重试（用 RetryAfter 或指数退避）。
	PolicyBackoff Policy = "backoff"
	// PolicyAccountStop 停账号（写账号状态），任务按 Retry 字段决定回队列还是终态失败。
	PolicyAccountStop Policy = "account_stop"
	// PolicyFail 终态失败，不再重试。
	PolicyFail Policy = "fail"
)

// Decision 是一次失败的裁决结果。
type Decision struct {
	// Policy 是策略（必填）。
	Policy Policy `json:"policy"`
	// Code 是错误码（用于落库与展示）。
	Code model.Code `json:"code"`
	// Message 是可读说明。
	Message string `json:"message,omitempty"`
	// Delay 是建议等待时长（0 表示由引擎按指数退避算）。
	Delay time.Duration `json:"-"`
	// AccountStatus 在 PolicyAccountStop 时非空。
	AccountStatus model.AccountStatus `json:"accountStatus,omitempty"`
	// Retry 在 PolicyAccountStop 时表示"账号修好后是否还能继续这个任务"。
	//
	// 例：429 限流 → true（等一会还能传）；401 凭据失效 → false（必须重新授权，
	// 老任务留着没意义，让用户看清失败原因再手动重试）。
	Retry bool `json:"retry"`
}

// Decide 把一次失败裁决成策略。
//
// attempt 从 1 开始（第几次尝试失败），仅用于日志与外部展示；
// 是否还有尝试次数由引擎按 task.MaxAttempt 判断。
func Decide(err error, attempt int) Decision {
	d := Decision{Policy: PolicyFail, Code: model.CodeSysInternal}
	if err == nil {
		return d
	}
	if ae, ok := model.AsAppError(err); ok && ae != nil {
		d.Code = ae.Code
		d.Message = ae.Msg
		if d.Message == "" {
			d.Message = ae.Error()
		}
		if ae.RetryAfter > 0 {
			d.Delay = ae.RetryAfter
		}
	} else {
		// 非 AppError：没有错误码就没法判断语义，一律终态失败（不盲目重试）。
		d.Message = err.Error()
		return d
	}

	switch d.Code {
	// ---- 网络抖动：值得再试 ----
	case model.CodeNetTimeout, model.CodeNetReset, model.CodeNetDNS:
		d.Policy = PolicyBackoff
	// 上传会话不完整（云端判定"已传分片数 < 总分片数"）：属于可续传的中间态，
	// 退避后重建会话再传即可；绝不能像兜底码那样一次判死（2026-12-10）。
	case model.CodeCloudUploadIncomplete:
		d.Policy = PolicyBackoff
	case model.CodeLocalFileLocked:
		// 本地文件被占用（杀毒/索引器）：等一会儿大概率就好。
		d.Policy = PolicyBackoff

	// ---- 本地不可恢复 ----
	case model.CodeLocalDiskFull:
		// 磁盘满：重试 1000 次也不会变出空间，直接失败并提示用户清理。
		d.Policy = PolicyFail
	case model.CodeNetTLS:
		// 证书问题不会自愈（用户得改配置/信任指纹）。
		d.Policy = PolicyFail
	case model.CodeNetCanceled:
		d.Policy = PolicyFail

	// ---- 认证：停账号 ----
	case model.CodeAuthExpired, model.CodeAuthInvalidGrant, model.CodeAuthFailed:
		d.Policy = PolicyAccountStop
		d.AccountStatus = model.AccountNeedReauth
		d.Retry = false
	case model.CodeAuthCaptchaRequired:
		d.Policy = PolicyAccountStop
		d.AccountStatus = model.AccountCaptchaRequired
		d.Retry = false

	// ---- 限流：停账号 + 可恢复 ----
	case model.CodeLimitRate429:
		d.Policy = PolicyAccountStop
		d.AccountStatus = model.AccountRestricted
		d.Retry = true
	case model.CodeLimitTempBlocked:
		d.Policy = PolicyAccountStop
		d.AccountStatus = model.AccountTempBlocked
		d.Retry = true
	case model.CodeLimitQuotaDay:
		d.Policy = PolicyAccountStop
		d.AccountStatus = model.AccountRestricted
		d.Retry = false

	// ---- 云端语义：终态失败 ----
	case model.CodeCloudNotFound, model.CodeCloudConflict, model.CodeCloudBusinessUnmapped:
		d.Policy = PolicyFail
	case model.CodeParamQuotaExceeded, model.CodeParamFileTooLarge, model.CodeParamNameInvalid,
		model.CodeParamNameReserved, model.CodeParamIllegalName, model.CodeParamPathTooLong,
		model.CodeParamInvalid, model.CodeParamOutOfRange, model.CodeParamCloudNotDir,
		// 存储不支持空文件：重试 1000 次也建不出来，直接终态并给出可操作提示。
		model.CodeParamEmptyFileUnsupported:
		d.Policy = PolicyFail
	case model.CodePermDenied, model.CodePermReadonly, model.CodePermCopyrightLimited:
		d.Policy = PolicyFail

	// ---- 系统繁忙：退避 ----
	case model.CodeSysBusy, model.CodeStoreBusy, model.CodeStoreUnavailable:
		d.Policy = PolicyBackoff

	// ---- 驱动 ----
	case model.CodeDriverPanic:
		// 驱动被隔离了一次：重试一次通常能过去（Guard 已熔断 3 次即禁用）。
		d.Policy = PolicyRetry
	case model.CodeDriverPanicDisabled, model.CodeDriverUnsupported,
		model.CodeDriverProtocolChange:
		d.Policy = PolicyFail

	// ---- 同步/状态 ----
	case model.CodeSyncNotReady, model.CodeSyncPaused:
		d.Policy = PolicyBackoff
	case model.CodeSyncStateInvalid:
		d.Policy = PolicyFail
	case model.CodeSysInvalidState:
		d.Policy = PolicyFail
	}
	return d
}

// isRetryablePolicy 判断策略是否还会重试（测试与 UI 用）。
func isRetryablePolicy(p Policy) bool {
	return p == PolicyRetry || p == PolicyBackoff || p == PolicyAccountStop
}
