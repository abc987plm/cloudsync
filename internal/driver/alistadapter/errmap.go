// SPDX-License-Identifier: AGPL-3.0-or-later
// 本文件承载 alist 错误 → 九族错误码的三层映射（SDD §7.3 / T-36 验收）。
//
// 三层语义（按优先级）：
//  1. 上下文与哨兵：ctx 取消、alist errs 的 ObjectNotFound/StorageNotFound/
//     NotSupport/NotImplement —— 语义明确，直接映射；
//  2. 业务错误串：alist 驱动把云盘业务码拼进 error 文本（天翼的
//     InvalidSessionKey / 验证码 / 登录失败…），按子串表匹配；
//     网络类症状词（连接超时/连接被重置/域名解析失败/no such host 等）也在这一层
//     显式登记——它们同样只能从文本里看出来（189pc 的 S3 直传超时由服务端
//     S3 客户端转述）。中文侧只用带限定词的短语，与「会话超时」（凭证过期）
//     严格分开：同样两个字，一边要重新授权，一边只要退避重试。
//  3. 兜底：未识别一律 CLOUD_BUSINESS_UNMAPPED（原文保留），禁止静默降级。
//
// 注意兜底的实际裁决：transport.Decide 把 CLOUD_BUSINESS_UNMAPPED 判为
// PolicyFail（终态失败、不重试，见 internal/transport/errors.go）。
// 因此「宁可让上层保守重试」并不成立——可自愈的网络故障必须在第 2 层显式
// 映射成 NET_*，否则一次存储节点超时就会让任务永久失败（P0 缺陷根因）。
package alistadapter

import (
	"context"
	"errors"
	"strings"

	"github.com/cloudsync/drive/internal/model"
	alisterrs "github.com/cloudsync/drive/third_party/alist/core/errs"
)

// bizRule 是一条"错误串子串 → 九族错误码"的匹配规则。
type bizRule struct {
	// substr 是大小写不敏感的匹配串（云端文案，中英混排）。
	substr string
	// code 是映射目标。
	code model.Code
}

// bizRules 是业务错误串匹配表（第 2 层）。
//
// 只收录"语义无歧义"的高频业务码；拿不准的一律落到兜底，
// 避免把"参数错"映射成"凭证过期"触发错误的重新授权流程。
var bizRules = []bizRule{
	// ---- 天翼（189/189pc）会话与登录 ----
	// IP 绑定必须排在 invalidSessionKey 之前：天翼把「会话与登录 IP 不一致」
	// 也包成 InvalidSessionKey，但重授权才是解法（会话本身没过期）。
	{substr: "check ip error", code: model.CodeAuthInvalidGrant},
	{substr: "与登录 ip 绑定", code: model.CodeAuthInvalidGrant},
	{substr: "invalidsessionkey", code: model.CodeAuthExpired},
	{substr: "sessionkey已失效", code: model.CodeAuthExpired},
	{substr: "session过期", code: model.CodeAuthExpired},
	{substr: "用户名或密码", code: model.CodeAuthFailed},
	{substr: "username or password", code: model.CodeAuthFailed},
	{substr: "login failed", code: model.CodeAuthFailed},
	// 中文「超时」必须按语义分两侧：会话/登录超时 = 凭证过期（停账号重新授权），
	// 连接/网络超时 = 可退避重试。这两条必须排在下面的**中文网络规则之前**，
	// 否则「会话超时」会被当成网络抖动无限退避，把「该重新授权」拖成「一直在试」
	// （QA 复验 P1）。注意也不能写成裸「超时」，那会把两条的区分彻底抹掉。
	{substr: "会话超时", code: model.CodeAuthExpired},
	{substr: "登录超时", code: model.CodeAuthExpired},
	{substr: "验证码", code: model.CodeAuthCaptchaRequired},
	{substr: "verify code", code: model.CodeAuthCaptchaRequired},
	{substr: "captcha", code: model.CodeAuthCaptchaRequired},
	// ---- 天翼上传会话未完成（2026-12-10 P0：0 字节文件 + 会话丢分片）----
	// 原文：`code: IncompleteUpload ,msg: sessionKey=<uuid>, uploaded part number
	// less than total slice part number, please continue uploaded!`
	// 语义是「分片没收全，可以继续传」，属可续传的中间态：必须落到
	// CLOUD_UPLOAD_INCOMPLETE → PolicyBackoff（重试重建会话）。
	// 此前无规则 → 兜底 UNMAPPED → PolicyFail，attempt=1 就判死、永不重试。
	//
	// 位置：**业务码段最前**（先于「版权限制」等一切规则）。逐条核对过：这里的
	// 文本与既有规则（invalidsessionkey / 会话超时 / 找不到 / 超时…）互不包含，
	// 不会互相抢匹配；而它是窄业务码，必须让位给它的只有更窄的码，不存在。
	//
	// 注意 "sessionkey=" 是**账号级**会话键（同一账号的所有文件都相同），
	// 不要用它做"同一上传会话"的判据（线上曾据此误判为"多文件共用上传会话"）。
	{substr: "incompleteupload", code: model.CodeCloudUploadIncomplete},
	{substr: "uploaded part number less than total slice", code: model.CodeCloudUploadIncomplete},
	// ---- 天翼（189pc）云端拒发下载链接（P0 十三轮实测：小王子.txt）----
	// "由于版权限制，该文件暂时无法下载"：云端明确拒绝，属永久性（重试无益）。
	// 2026-12-10 起改用专属码（此前与"权限不足"共用 PERM_DENIED，建议文案
	// 误导用户去"检查账号权限"）。仍必须排在**中文网络规则之前**：混合文案
	// `版权限制 (timeout)` 里 timeout 只是顺带出现，真正的裁决依据是版权。
	{substr: "版权限制", code: model.CodePermCopyrightLimited},
	{substr: "downloadfilemd5errorcode", code: model.CodePermCopyrightLimited},
	// ---- 限流与配额 ----
	{substr: "too many requests", code: model.CodeLimitRate429},
	{substr: "请求过于频繁", code: model.CodeLimitRate429},
	{substr: "空间不足", code: model.CodeParamQuotaExceeded},
	{substr: "storage is full", code: model.CodeParamQuotaExceeded},
	{substr: "exceed quota", code: model.CodeParamQuotaExceeded},
	// ---- 资源 ----
	// DNS 症状里只有「找不到主机 / 找不到域名 / 找不到云端主机」这类**明确指向
	// 解析目标**的短语才可判 NET_DNS，且**必须先于宽泛的「找不到」**命中
	// （实证 `找不到云端主机: no such host` 曾落 CLOUD_NOT_FOUND 终态失败）。
	// 既有的「找不到」保持不变，仍覆盖「找不到文件」这类真正的"云端无此条目"。
	//
	// 为什么**不收**「找不到服务器 / 找不到网络」：QA 第二轮实证
	// `找不到服务器上的文件: qa.pdf`、`找不到网络位置的该项目` 是真·文件不存在，
	// 被它们判成 NET_DNS 后要多耗 7.5s 退避才报错，且错误码是错的。
	// 子串匹配不做词法切分，这两个宽短语会吃掉所有「找不到网络位置/服务器上的…」；
	// 同理也**不收**「找不到网络位置」——实证原文正是「找不到**网络位置的该项目**」，
	// 加这条等于把刚修掉的误判原样装回去。要覆盖网络不可达，只收**限定词完整、
	// 且不会与"某路径下的文件不存在"混读**的短语：`找不到网络路径`（Windows
	// ERROR_BAD_NETPATH 的原话，指向共享路径本身不可达）。
	//
	// 顺序不变式：本段的「找不到 X 主机/域名」之所以仍排在宽泛的「找不到」之前，
	// 是因为**宽泛规则必须让位给指向解析目标的窄规则**——这与「业务码先于症状词」
	// 并不矛盾：后者约束的是"宽业务词 vs 窄症状词"，前者是"宽症状词 vs 窄症状词"，
	// 两者各自成立。而不含「找不到」的 `无法连接服务器 / 服务器无响应` 属**症状词**，
	// 已下移到中文症状词段（须排在业务码「已存在」之后），以免混合文案
	// `文件已存在；服务器无响应` 被抢判成 NET_DNS。
	{substr: "找不到主机", code: model.CodeNetDNS},
	{substr: "找不到域名", code: model.CodeNetDNS},
	// 实证原文的用词是「找不到**云端**主机: no such host」，中间夹了两个字，
	// 上面两条子串都命中不了，故单列一条（子串匹配不做词法切分）。
	{substr: "找不到云端主机", code: model.CodeNetDNS},
	// 网络路径本身不可达（有"路径"限定，不与"路径下的文件"混读）。
	{substr: "找不到网络路径", code: model.CodeNetDNS},
	{substr: "已存在", code: model.CodeCloudConflict},
	{substr: "already exists", code: model.CodeCloudConflict},
	{substr: "找不到", code: model.CodeCloudNotFound},
	{substr: "not exist", code: model.CodeCloudNotFound},
	// ---- 网络抖动：中文症状词（QA 复验 P1：中文文案此前无规则 → unmapped 终态失败）----
	//
	// 位置：资源段之后、英文症状词段之前（顺序自检见
	// TestChineseNetRulesOrdering）。**禁止使用裸「超时」**——「会话超时/登录超时」
	// 已在前面的认证段捕获，裸词只会让两类语义互相抢；这里只用带限定词的中文短语，
	// 每个短语都自证"这是传输层症状"。
	{substr: "连接超时", code: model.CodeNetTimeout},
	{substr: "操作超时", code: model.CodeNetTimeout},
	{substr: "请求超时", code: model.CodeNetTimeout},
	{substr: "网络超时", code: model.CodeNetTimeout},
	{substr: "响应超时", code: model.CodeNetTimeout},
	{substr: "连接被重置", code: model.CodeNetReset},
	{substr: "连接已重置", code: model.CodeNetReset},
	{substr: "连接被拒绝", code: model.CodeNetReset},
	{substr: "域名解析失败", code: model.CodeNetDNS},
	{substr: "无法解析域名", code: model.CodeNetDNS},
	// 服务器不可达的**不含「找不到」**的表述：不会与"文件不存在"混淆。
	// 但它是**症状词**，必须排在业务码（已存在 / 找不到 / not exist）之后，
	// 否则混合文案 `文件已存在；服务器无响应` 会被抢判成 NET_DNS（退避重试），
	// 而非 CLOUD_CONFLICT（终态失败）。故这两条位于本段（宽业务词之后）。
	{substr: "无法连接服务器", code: model.CodeNetDNS},
	{substr: "服务器无响应", code: model.CodeNetDNS},
	// ---- 网络抖动：传输层症状（P0：天翼 189pc 的 S3 直传超时被当成 unmapped）----
	//
	// 依据：189pc 的直传由**服务端** S3 客户端发起，客户端侧只能看到它转述的
	// Go net/http 文案（types.go RespErr.Error() → "code: S3ClientException ,msg:
	// …Connect to <存储节点>:80 timed out"）。语义等同「存储节点暂不可达」，属
	// 可自愈的网络抖动：映射成 NET_* 才能落到 Decide 的 PolicyBackoff（退避 +
	// 最多 MaxAttempt 次），而不是终态失败。
	//
	// 位置：**放在业务码之后、兜底之前**。业务码（身份/权限/冲突/未找到）比通用
	// 症状词更具体、也更可操作，让它先命中；同时已逐条核对与本节文本的包含关系：
	// "no such host / no such file" 与 "not exist" 互不为子串，"timed out" 不出现在
	// 任何既有规则文本里（回归断言见 TestNetRulesDoNotStealBusinessRules）。
	//
	{substr: "timed out", code: model.CodeNetTimeout},
	{substr: "i/o timeout", code: model.CodeNetTimeout},
	{substr: "tls handshake timeout", code: model.CodeNetTimeout},
	{substr: "timeout", code: model.CodeNetTimeout},
	{substr: "connection reset", code: model.CodeNetReset},
	{substr: "connection refused", code: model.CodeNetReset},
	{substr: "broken pipe", code: model.CodeNetReset},
	{substr: "unexpected eof", code: model.CodeNetReset},
	{substr: "no such host", code: model.CodeNetDNS},
	// 2026-12-10 补 "unable to execute http request"：这是 189pc 把**服务端 S3
	// 客户端**的传输失败转述过来时的固定前缀（`Unable to execute HTTP request:
	// Connect to <节点>:80 timed out`）。收益：原文只有该前缀、没有 "timed out"
	// 等具体症状时仍能判成网络抖动，不至于落 unmapped 终态失败。
	//
	// 位置：**症状词段最末**。它只是前缀、不表示故障方向——"Unable to execute
	// HTTP request: … connection reset by peer" 若排在 reset 之前会被吸成
	// NET_TIMEOUT（同为 Backoff，但诊断文案指错方向）。故所有具体症状词
	// （timed out / i/o timeout / connection reset / no such host …）都必须先命中；
	// 只有"带前缀但无任何具体症状词"时才由本条兜成 NET_TIMEOUT。
	{substr: "unable to execute http request", code: model.CodeNetTimeout},
}

// mapError 把底层错误映射为 *model.AppError（nil 透传 nil；AppError 透传）。
//
// op 是操作名（"Init"/"List"/"Put"…），仅用于诊断文案，不参与判定。
func mapError(op string, err error) error {
	if err == nil {
		return nil
	}
	// 已是本项目的 AppError（上层或驱动复用了我们的错误构造）→ 透传。
	if ae, ok := model.AsAppError(err); ok && ae != nil {
		return ae
	}
	// 第 1 层：上下文取消（引擎据此区分"用户取消"与"网络故障"）。
	if errors.Is(err, context.Canceled) {
		return model.E(model.CodeNetCanceled, "%s", errorMessage(op, err))
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return model.E(model.CodeNetTimeout, "%s", errorMessage(op, err))
	}
	// 第 1 层：alist 哨兵错误（经 errs.NewErr 包装后 Cause 仍可判定）。
	switch {
	case alisterrs.IsObjectNotFound(err):
		return model.E(model.CodeCloudNotFound, "%s", errorMessage(op, err))
	case errors.Is(err, alisterrs.StorageNotFound):
		// 存储实例丢失说明适配层的内存合成出了问题，归系统内部错误。
		return model.E(model.CodeSysInternal, "%s", errorMessage(op, err))
	case alisterrs.IsNotSupportError(err):
		return model.E(model.CodeDriverUnsupported, "%s", errorMessage(op, err))
	case alisterrs.IsNotImplement(err):
		return model.E(model.CodeDriverUnsupported, "%s", errorMessage(op, err))
	}
	// 第 2 层：业务错误串匹配。
	msg := strings.ToLower(err.Error())
	for _, r := range bizRules {
		if strings.Contains(msg, r.substr) {
			return model.E(r.code, "%s", errorMessage(op, err))
		}
	}
	// 第 3 层：兜底 —— 未识别一律 unmapped，原文保留供诊断。
	return model.E(model.CodeCloudBusinessUnmapped, "%s", errorMessage(op, err))
}

// errorMessage 拼「操作名 + 底层错误」的诊断文案，并做**前缀去重**。
//
// 为什么需要：189pc 的 RespErr.Error() 自己就以 "Upload: code: S3ClientException…"
// 开头（third_party/alist/drivers/189pc/types.go:53），而调用点已经传了 op="Upload"，
// 于是线上 error_detail 成了 "Upload: Upload: code: S3ClientException…"（用户可见的
// 重复前缀，且首个 Upload 之外的上下文信息为零）。这里只在文本已以 "op:" 开头时
// 不再叠加，其余情形保持原有 "<op>: <err>" 形态（不改变任何调用点的文案契约）。
func errorMessage(op string, err error) string {
	s := err.Error()
	if op != "" && len(s) > len(op) && strings.EqualFold(s[:len(op)], op) && s[len(op)] == ':' {
		return s
	}
	if op == "" {
		return s
	}
	return op + ": " + s
}

// isUnsupported 判断错误是否"驱动不支持"（上层据此走降级路径）。
func isUnsupported(err error) bool {
	if errors.Is(err, model.ErrUnsupported) {
		return true
	}
	ae, ok := model.AsAppError(err)
	return ok && ae != nil && ae.Code == model.CodeDriverUnsupported
}
