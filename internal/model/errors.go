package model

import (
	"errors"
	"fmt"
	"time"
)

// ErrClass 是错误的大类，决定重试策略与熔断行为（SRS §7.3 / SDD §4.3 决策 3）。
type ErrClass int

// 错误大类枚举。与 Code 前缀是一对多关系。
const (
	// ClassUnknown 未分类。
	ClassUnknown ErrClass = iota
	// ClassNetwork 超时 / 连接重置 / 5xx。
	ClassNetwork
	// ClassRateLimit 429 / 云盘业务限流码。
	ClassRateLimit
	// ClassAuth 401 / invalid_grant。
	ClassAuth
	// ClassPerm 403 永久拒绝 / 只读。
	ClassPerm
	// ClassParam 400 / 404 / 名称非法。
	ClassParam
	// ClassCloudBusiness 云端业务错误（文件被和谐、空间不足）。
	ClassCloudBusiness
	// ClassLocal 磁盘满、文件被占用。
	ClassLocal
	// ClassDriver 驱动不支持 / 协议变更 / panic。
	ClassDriver
	// ClassSystem WinFsp 缺失、端口占用、DB 损坏。
	ClassSystem
)

// String 返回大类名，便于日志与测试断言。
func (c ErrClass) String() string {
	switch c {
	case ClassNetwork:
		return "network"
	case ClassRateLimit:
		return "rate_limit"
	case ClassAuth:
		return "auth"
	case ClassPerm:
		return "perm"
	case ClassParam:
		return "param"
	case ClassCloudBusiness:
		return "cloud_business"
	case ClassLocal:
		return "local"
	case ClassDriver:
		return "driver"
	case ClassSystem:
		return "system"
	default:
		return "unknown"
	}
}

// Code 是统一错误码，与 openapi.yaml Envelope.code 一一对应（全库唯一清单）。
type Code string

// 九族错误码。
//
// 前缀 ↔ HTTP 状态映射以 SDD §12.1 为唯一权威表：
// NET_→502、AUTH_→401、LIMIT_→429、PERM_→403、PARAM_→400、
// CLOUD_→404/409/透传、LOCAL_→507/500、DRIVER_→503、SYS_→500/409。
const (
	// ---- NET_（502）----
	CodeNetTimeout Code = "NET_TIMEOUT"
	CodeNetDNS     Code = "NET_DNS"
	CodeNetTLS     Code = "NET_TLS"
	CodeNetReset   Code = "NET_RESET"
	// CodeNetCanceled 表示操作被调用方主动取消（ctx.Canceled）。
	//
	// 为什么必须与 NET_TIMEOUT 分开（T-05 增补）：超时是"再试一次可能成功"，
	// 取消是"用户/引擎明确不要了"。若两者共用一个可重试错误码，
	// 用户点了"取消"之后任务会被重试策略立刻重新排队 —— 这是最典型的幽灵任务。
	// 归入 NET_ 族是为了与 SDD §12.1 的前缀↔状态映射表保持一致（502）。
	CodeNetCanceled Code = "NET_CANCELED"

	// ---- AUTH_（401）----
	CodeAuthExpired         Code = "AUTH_EXPIRED"
	CodeAuthInvalidGrant    Code = "AUTH_INVALID_GRANT"
	CodeAuthFailed          Code = "AUTH_FAILED"
	CodeAuthCaptchaRequired Code = "AUTH_CAPTCHA_REQUIRED"
	CodeAuthSSETokenInvalid Code = "AUTH_SSE_TOKEN_INVALID"

	// ---- LIMIT_（429）----
	CodeLimitRate429     Code = "LIMIT_RATE_429"
	CodeLimitTempBlocked Code = "LIMIT_TEMP_BLOCKED"
	CodeLimitQuotaDay    Code = "LIMIT_QUOTA_DAY"

	// ---- PERM_（403）----
	CodePermReadonly Code = "PERM_READONLY"
	CodePermDenied   Code = "PERM_DENIED"
	// CodePermCopyrightLimited 表示云端明确以**版权限制**拒绝提供文件内容
	// （天翼 189pc 实测：`res_code: DownloadFileMD5ErrorCode` /
	// 「由于版权限制，该文件暂时不支持下载」）。
	//
	// 为什么单列一码：此前它与「权限不足」共用 PERM_DENIED，用户看到的建议是
	// 「检查账号权限」——而这类文件重试/改权限都没用（永久业务拒绝）。归 PERM_
	// 族（403）而不是 CLOUD_ 族，是因为 CLOUD_ 族只允许 404/409/502
	// （SDD §12.1 + TestCodeTableComplete 的族表），而版权拒绝语义上就是 403。
	CodePermCopyrightLimited Code = "PERM_COPYRIGHT_LIMITED"

	// ---- PARAM_（400）----
	CodeParamInvalid          Code = "PARAM_INVALID"
	CodeParamNameInvalid      Code = "PARAM_NAME_INVALID"
	CodeParamNameReserved     Code = "PARAM_NAME_RESERVED"
	CodeParamIllegalName      Code = "PARAM_ILLEGAL_NAME"
	CodeParamPathTooLong      Code = "PARAM_PATH_TOO_LONG"
	CodeParamQuotaExceeded    Code = "PARAM_QUOTA_EXCEEDED"
	CodeParamFileTooLarge     Code = "PARAM_FILE_TOO_LARGE"
	CodeParamLocalNested      Code = "PARAM_LOCAL_NESTED"
	CodeParamCloudNested      Code = "PARAM_CLOUD_NESTED"
	CodeParamMoveIntoSelf     Code = "PARAM_MOVE_INTO_SELF"
	CodeParamOutOfRange       Code = "PARAM_OUT_OF_RANGE"
	CodeParamFamilyRO         Code = "PARAM_FAMILY_RO"
	CodeParamCaseCollision    Code = "PARAM_CASE_COLLISION"
	CodeParamCacheInsideRoot  Code = "PARAM_CACHE_INSIDE_SYNCROOT"
	CodeParamLocalSystemDir   Code = "PARAM_LOCAL_SYSTEM_DIR"
	CodeParamLocalNotWritable Code = "PARAM_LOCAL_NOT_WRITABLE"
	CodeParamLetterInUse      Code = "PARAM_LETTER_IN_USE"
	CodeParamAliasDuplicate   Code = "PARAM_ALIAS_DUPLICATE"
	CodeParamCloudNotDir      Code = "PARAM_CLOUD_NOT_DIR"
	// CodeParamEmptyFileUnsupported 表示该存储/该路径不允许创建 0 字节文件。
	//
	// 为什么必须单列：0 字节文件没有任何分片可传，走分片协议时云端只会回
	// IncompleteUpload 这类"协议层症状"，若继续落 CLOUD_BUSINESS_UNMAPPED，
	// 用户看到的是"云端返回未映射的业务错误"——既不可操作也不可诊断。
	// 这个码把"空文件建不出来"这件事说清楚（详见 internal/transport/upload.go
	// 的空文件护栏）。
	CodeParamEmptyFileUnsupported Code = "PARAM_EMPTY_FILE_UNSUPPORTED"

	// ---- CLOUD_（404 / 409 / 透传）----
	CodeCloudNotFound         Code = "CLOUD_NOT_FOUND"
	CodeCloudConflict         Code = "CLOUD_CONFLICT"
	CodeCloudBusinessUnmapped Code = "CLOUD_BUSINESS_UNMAPPED"
	// CodeCloudUploadIncomplete 表示云端判定"已传分片数 < 总分片数"，上传会话
	// 尚未完成（天翼 189pc 原文：`code: IncompleteUpload ,msg: … uploaded part
	// number less than total slice part number, please continue uploaded!`）。
	//
	// 语义是可续传的中间态，**不是**终态业务拒绝：落到 Backoff 才会重试重建
	// 会话；此前未登记规则 → 兜底 UNMAPPED → PolicyFail，任务一次即死。
	CodeCloudUploadIncomplete Code = "CLOUD_UPLOAD_INCOMPLETE"

	// ---- LOCAL_（507 / 500）----
	CodeLocalDiskFull   Code = "LOCAL_DISK_FULL"
	CodeLocalFileLocked Code = "LOCAL_FILE_LOCKED"

	// ---- DRIVER_（503）----
	CodeDriverUnsupported    Code = "DRIVER_UNSUPPORTED"
	CodeDriverProtocolChange Code = "DRIVER_PROTOCOL_CHANGED"
	CodeDriverPanic          Code = "DRIVER_PANIC"
	CodeDriverPanicDisabled  Code = "DRIVER_PANIC_DISABLED"

	// ---- SYS_（500 / 409）----
	CodeSysInternal            Code = "SYS_INTERNAL"
	CodeSysInvalidState        Code = "SYS_INVALID_STATE"
	CodeSysBusy                Code = "SYS_BUSY"
	CodeSysConflictGone        Code = "SYS_CONFLICT_GONE"
	CodeSysCSRFMismatch        Code = "SYS_CSRF_MISMATCH"
	CodeSysIndexCorrupt        Code = "SYS_INDEX_CORRUPT"
	CodeSysDBMigrationFailed   Code = "SYS_DB_MIGRATION_FAILED"
	CodeSysDBVersionTooNew     Code = "SYS_DB_VERSION_TOO_NEW"
	CodeSysUnmountStuck        Code = "SYS_UNMOUNT_STUCK"
	CodeSysWinFspMissing       Code = "SYS_WINFSP_MISSING"
	CodeSysMaxMounts           Code = "SYS_MAX_MOUNTS"
	CodeSysConfirmRequired     Code = "SYS_CONFIRM_REQUIRED"
	CodeSysConfirmStale        Code = "SYS_CONFIRM_STALE"
	CodeSysIdempotencyConflict Code = "SYS_IDEMPOTENCY_CONFLICT"
	CodeSysNotBuilt            Code = "SYS_NOT_BUILT"

	// ---- STORE_（预留族，见下方说明）----
	CodeStoreNotFound    Code = "STORE_NOT_FOUND"
	CodeStoreBusy        Code = "STORE_BUSY"
	CodeStoreIO          Code = "STORE_IO"
	CodeStoreUnavailable Code = "STORE_UNAVAILABLE"

	// ---- SYNC_（预留族，见下方说明）----
	CodeSyncNotReady     Code = "SYNC_NOT_READY"
	CodeSyncPaused       Code = "SYNC_PAUSED"
	CodeSyncStateInvalid Code = "SYNC_STATE_INVALID"
)

// 说明（偏离文档之处，已在交付报告中登记）：
//
//  1. openapi 1.3.0 的 Envelope.code 清单里没有 STORE_ / SYNC_ 两族，
//     但 SRS §7.3 的"九族"表述与主理人任务书都要求这两族存在。
//     本文件按"超集"方式补齐，若架构师裁定不引入，删除这三行常量即可（无其他引用点）。
//  2. PARAM_ILLEGAL_NAME 同理：openapi 只登记了 PARAM_NAME_RESERVED，
//     本文件用 PARAM_NAME_RESERVED 表示"Windows 保留名"，PARAM_ILLEGAL_NAME 表示"含非法字符"。
//  3. SYS_NOT_BUILT 用于 !cgo 构建下"文件系统挂载能力不可用"的降级实现，
//     它永远不会出现在 HTTP 响应里（启动期能力探测即拦截）。

// codeMeta 是错误码的元数据（HTTP 状态 / 是否可重试 / 所属大类 / 默认文案）。
type codeMeta struct {
	http      int
	retryable bool
	class     ErrClass
	msg       string
	suggest   string
}

// codeTable 是错误码的唯一元数据表。新增码必须在此登记，单测会断言覆盖完整。
var codeTable = map[Code]codeMeta{
	// ---- NET_ ----
	CodeNetTimeout: {502, true, ClassNetwork, "网络请求超时", "检查网络或代理设置后重试"},
	CodeNetDNS:     {502, true, ClassNetwork, "域名解析失败", "检查 DNS 与代理设置"},
	CodeNetTLS:     {502, false, ClassNetwork, "TLS 握手失败或证书不受信任", "确认系统时间正确、证书指纹已信任"},
	CodeNetReset:   {502, true, ClassNetwork, "连接被重置", "重试；若持续出现请检查代理"},
	CodeNetCanceled: {502, false, ClassNetwork,
		"操作已被取消", "如需继续请重新发起该任务"},

	// ---- AUTH_ ----
	CodeAuthExpired:         {401, false, ClassAuth, "登录状态已过期", "重新授权该账号"},
	CodeAuthInvalidGrant:    {401, false, ClassAuth, "授权已失效（invalid_grant）", "重新授权该账号"},
	CodeAuthFailed:          {401, false, ClassAuth, "认证失败", "检查账号与凭据"},
	CodeAuthCaptchaRequired: {401, false, ClassAuth, "需要人工验证（验证码/滑块）", "在浏览器完成验证后重试"},
	CodeAuthSSETokenInvalid: {401, false, ClassAuth, "SSE 一次性令牌无效", "重新建立事件连接"},

	// ---- LIMIT_ ----
	CodeLimitRate429:     {429, true, ClassRateLimit, "请求过于频繁（429）", "按建议时间退避后重试"},
	CodeLimitTempBlocked: {429, true, ClassRateLimit, "账号被短时封禁", "等待 Retry-After 后重试"},
	CodeLimitQuotaDay:    {429, true, ClassRateLimit, "超出日传输配额", "次日再试或降低并发"},

	// ---- PERM_ ----
	CodePermReadonly: {403, false, ClassPerm, "目标为只读", "改用可写目标或取消只读标记"},
	CodePermDenied:   {403, false, ClassPerm, "权限不足", "检查账号权限"},
	CodePermCopyrightLimited: {403, false, ClassPerm,
		"该文件受版权限制不可下载", "该文件无法通过本程序下载，请在网页端/客户端手动处理"},

	// ---- PARAM_ ----
	CodeParamInvalid:          {400, false, ClassParam, "参数非法", "检查请求参数"},
	CodeParamNameInvalid:      {400, false, ClassParam, "名称非法", "修改名称后重试"},
	CodeParamNameReserved:     {400, false, ClassParam, "名称为系统保留名", "换一个名称"},
	CodeParamIllegalName:      {400, false, ClassParam, "名称含非法字符", "换一个名称"},
	CodeParamPathTooLong:      {400, false, ClassParam, "路径过长", "缩短路径或启用长路径支持"},
	CodeParamQuotaExceeded:    {400, false, ClassParam, "云端容量不足", "清理云端空间后重试"},
	CodeParamFileTooLarge:     {400, false, ClassParam, "文件超过单文件上限", "拆分文件后重试"},
	CodeParamLocalNested:      {400, false, ClassParam, "本地目录与其他同步盘嵌套", "选择不重叠的本地目录"},
	CodeParamCloudNested:      {400, false, ClassParam, "云端路径父子嵌套", "选择不重叠的云端目录"},
	CodeParamMoveIntoSelf:     {400, false, ClassParam, "不能移动/复制到自身子目录", "选择其他目标目录"},
	CodeParamOutOfRange:       {400, false, ClassParam, "偏移或长度超出文件范围", "检查 Range 参数"},
	CodeParamFamilyRO:         {400, false, ClassParam, "家庭云为只读空间，方向必须为仅下载", "把方向改为仅下载"},
	CodeParamCaseCollision:    {400, false, ClassParam, "存在仅大小写不同的同名文件，无法同步到 Windows", "重命名其中一个文件"},
	CodeParamCacheInsideRoot:  {400, false, ClassParam, "缓存目录不能位于同步盘内", "改到同步盘之外"},
	CodeParamLocalSystemDir:   {400, false, ClassParam, "本地目录不能是系统目录", "选择用户目录"},
	CodeParamLocalNotWritable: {400, false, ClassParam, "本地目录不可写", "检查目录权限"},
	CodeParamLetterInUse:      {400, false, ClassParam, "盘符已被占用", "换一个盘符"},
	CodeParamAliasDuplicate:   {400, false, ClassParam, "账号别名重复", "换一个别名"},
	CodeParamCloudNotDir:      {400, false, ClassParam, "云端目标不是目录", "选择目录"},
	CodeParamEmptyFileUnsupported: {400, false, ClassParam,
		"该存储不支持创建 0 字节文件", "在网页端/客户端创建空文件，或先在本地写入内容再同步"},

	// ---- CLOUD_ ----
	CodeCloudNotFound:         {404, false, ClassParam, "云端对象不存在（或驱动未知）", "刷新目录后重试"},
	CodeCloudConflict:         {409, false, ClassCloudBusiness, "云端已存在同名对象", "改名或选择覆盖策略"},
	CodeCloudBusinessUnmapped: {502, false, ClassCloudBusiness, "云端返回未映射的业务错误", "查看诊断与日志"},
	CodeCloudUploadIncomplete: {502, true, ClassCloudBusiness,
		"云端上传会话未完成（缺失分片）", "重试上传；若持续出现请提交诊断包"},

	// ---- LOCAL_ ----
	CodeLocalDiskFull:   {507, false, ClassLocal, "本地磁盘空间不足", "清理磁盘后重试"},
	CodeLocalFileLocked: {500, true, ClassLocal, "本地文件被其他程序占用", "关闭占用该文件的程序后重试"},

	// ---- DRIVER_ ----
	CodeDriverUnsupported:    {503, false, ClassDriver, "驱动不支持该操作", "改用其他方式或升级驱动"},
	CodeDriverProtocolChange: {503, false, ClassDriver, "云端协议已变更，驱动需更新", "升级程序后重试"},
	CodeDriverPanic:          {503, true, ClassDriver, "驱动内部异常（已隔离）", "可重试一次；持续出现请提交诊断包"},
	CodeDriverPanicDisabled:  {503, false, ClassDriver, "驱动连续异常已熔断（30 分钟）", "稍后自动恢复，或查看诊断"},

	// ---- SYS_ ----
	CodeSysInternal:          {500, false, ClassSystem, "内部错误", "提交诊断包"},
	CodeSysInvalidState:      {409, false, ClassSystem, "当前状态不允许该操作", "刷新后重试"},
	CodeSysBusy:              {409, true, ClassSystem, "系统繁忙", "稍后重试"},
	CodeSysConflictGone:      {409, false, ClassSystem, "冲突记录已不存在", "刷新后重试"},
	CodeSysCSRFMismatch:      {403, false, ClassSystem, "请求缺少 X-CSD-Request 或 Origin 不匹配", "通过托盘打开控制台访问"},
	CodeSysIndexCorrupt:      {500, false, ClassSystem, "索引库已损坏并已重建", "等待全量对账完成"},
	CodeSysDBMigrationFailed: {500, false, ClassSystem, "索引库迁移失败", "查看日志并联系支持"},
	CodeSysDBVersionTooNew:   {500, false, ClassSystem, "索引库由更新版本的程序创建", "升级程序，或从备份恢复索引"},
	CodeSysUnmountStuck:      {500, true, ClassSystem, "卸载挂载点超时", "重启程序后重试"},
	// 424/400 与 docs/openapi.yaml:4224,4229,4326 的对外契约一致；
	// WriteError 直接取本表的 HTTPStatus，不能只在 handler 层覆写（会产生第二处状态源）。
	CodeSysWinFspMissing:       {424, false, ClassSystem, "未检测到 WinFsp", "安装 WinFsp 后重试"},
	CodeSysMaxMounts:           {400, false, ClassSystem, "挂载数量已达上限", "卸载不用的挂载点"},
	CodeSysConfirmRequired:     {403, false, ClassSystem, "危险操作需要二次确认", "携带 confirmToken 重放请求"},
	CodeSysConfirmStale:        {409, false, ClassSystem, "操作影响面已变化，确认令牌失效", "重新发起并再次确认"},
	CodeSysIdempotencyConflict: {409, false, ClassSystem, "同一 Idempotency-Key 被用于不同请求", "为不同请求使用不同 key"},
	CodeSysNotBuilt:            {500, false, ClassSystem, "当前构建不含该能力", "使用含该能力的构建"},

	// ---- STORE_（预留）----
	CodeStoreNotFound:    {404, false, ClassSystem, "索引中不存在该记录", "刷新后重试"},
	CodeStoreBusy:        {503, true, ClassSystem, "索引库繁忙", "稍后重试"},
	CodeStoreIO:          {500, false, ClassSystem, "索引库读写失败", "查看日志"},
	CodeStoreUnavailable: {503, true, ClassSystem, "索引库不可用", "稍后重试或重启程序"},

	// ---- SYNC_（预留）----
	CodeSyncNotReady:     {409, false, ClassSystem, "同步引擎尚未就绪", "等待对账完成后重试"},
	CodeSyncPaused:       {409, false, ClassSystem, "同步已暂停", "恢复同步后重试"},
	CodeSyncStateInvalid: {409, false, ClassSystem, "非法状态迁移", "刷新后重试"},
}

// AppError 是本项目的统一错误类型（SRS §7.3 落地）。
//
// 约定：任何跨模块返回的错误要么是 *AppError，要么用 fmt.Errorf("...: %w", err)
// 包装且链上保留 *AppError；API 层统一用 AsAppError 归一。
type AppError struct {
	// Code 是九族错误码。
	Code Code
	// Msg 是脱敏后的可读文案（≤200 字）。
	Msg string
	// HTTPStatus 是映射到的 HTTP 状态码。
	HTTPStatus int
	// Retryable 表示是否可自动重试。
	Retryable bool
	// RetryAfter 是服务端给出的建议等待时长；0 表示未知。
	RetryAfter time.Duration
	// Class 是错误大类。
	Class ErrClass
	// BizCode 是云盘业务码（如百度的 "31034"）。
	BizCode string
	// Suggest 是给用户的建议动作。
	Suggest string
	// Cause 是底层原因；不序列化、不打日志原文（可能含凭证）。
	Cause error
}

// Error 实现 error 接口。输出包含 code 与 msg，不包含 Cause 的内容（可能含凭证）。
func (e *AppError) Error() string {
	if e == nil {
		return "<nil>"
	}
	if e.Msg != "" {
		return string(e.Code) + ": " + e.Msg
	}
	if e.Cause != nil {
		return string(e.Code) + ": " + e.Cause.Error()
	}
	return string(e.Code)
}

// Unwrap 实现 errors.Unwrap，使 errors.Is/As 能穿透到 Cause。
func (e *AppError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Cause
}

// Is 让 errors.Is 可以按 Code 匹配：
//
//	errors.Is(err, model.ErrNotFound) // err 的 Code == CLOUD_NOT_FOUND 时为 true
func (e *AppError) Is(target error) bool {
	if e == nil || target == nil {
		return false
	}
	var t *AppError
	if !errors.As(target, &t) || t == nil {
		return false
	}
	return e.Code == t.Code
}

// Semantics 返回 (HTTP 状态, 是否可重试, 大类) 三元组，供表驱动测试断言。
func (e *AppError) Semantics() (int, bool, ErrClass) {
	if e == nil {
		return 500, false, ClassUnknown
	}
	return e.HTTPStatus, e.Retryable, e.Class
}

// WithCause 返回带底层原因的副本（保持不可变风格，避免共享指针被改写）。
func (e *AppError) WithCause(cause error) *AppError {
	if e == nil {
		return nil
	}
	cp := *e
	cp.Cause = cause
	return &cp
}

// WithMsg 返回替换文案的副本。
func (e *AppError) WithMsg(msg string) *AppError {
	if e == nil {
		return nil
	}
	cp := *e
	cp.Msg = msg
	return &cp
}

// WithRetryAfter 返回设置 Retry-After 的副本，同时把 Retryable 置为 true。
func (e *AppError) WithRetryAfter(d time.Duration) *AppError {
	if e == nil {
		return nil
	}
	cp := *e
	cp.RetryAfter = d
	if d > 0 {
		cp.Retryable = true
	}
	return &cp
}

// WithBizCode 返回带云盘业务码的副本。
func (e *AppError) WithBizCode(biz string) *AppError {
	if e == nil {
		return nil
	}
	cp := *e
	cp.BizCode = biz
	return &cp
}

// E 按错误码构造 *AppError。
//
// 参数 args 用于格式化默认文案（如 E(CodeNetTimeout, "https://x") ）；
// 不传 args 时使用 codeTable 里的默认文案。
func E(code Code, args ...any) *AppError {
	meta, ok := codeTable[code]
	if !ok {
		// 未登记的码：保守当作系统内部错误，绝不让"未登记"静默变成 200。
		meta = codeTable[CodeSysInternal]
	}
	msg := meta.msg
	if len(args) > 0 {
		if format, isStr := args[0].(string); isStr && len(args) > 1 {
			msg = fmt.Sprintf(format, args[1:]...)
		} else if len(args) == 1 {
			msg = fmt.Sprint(args[0])
		}
	}
	return &AppError{
		Code:       code,
		Msg:        msg,
		HTTPStatus: meta.http,
		Retryable:  meta.retryable,
		Class:      meta.class,
		Suggest:    meta.suggest,
	}
}

// Wrap 用指定错误码包装底层错误，保留 Code 语义与 Cause 链。
func Wrap(code Code, err error, args ...any) *AppError {
	return E(code, args...).WithCause(err)
}

// AsAppError 把任意错误归一为 *AppError。
//
// 非 *AppError（也没有包装 *AppError）的错误一律归一为 SYS_INTERNAL，
// 并把原错误挂在 Cause 上，保证"错误不许裸抛到 API 层"这条约束可机械执行。
func AsAppError(err error) (*AppError, bool) {
	if err == nil {
		return nil, false
	}
	var appErr *AppError
	if errors.As(err, &appErr) && appErr != nil {
		return appErr, true
	}
	return E(CodeSysInternal).WithCause(err), false
}

// CodeOf 返回错误链上的错误码；无法识别时返回 SYS_INTERNAL。
func CodeOf(err error) Code {
	if appErr, ok := AsAppError(err); ok {
		return appErr.Code
	}
	if err == nil {
		return ""
	}
	return CodeSysInternal
}

// RetryableOf 返回错误是否可自动重试。
func RetryableOf(err error) bool {
	if err == nil {
		return false
	}
	appErr, ok := AsAppError(err)
	if !ok {
		return false
	}
	return appErr.Retryable
}

// HTTPStatusOf 返回错误应映射到的 HTTP 状态码；nil 错误返回 200。
func HTTPStatusOf(err error) int {
	if err == nil {
		return 200
	}
	appErr, _ := AsAppError(err)
	return appErr.HTTPStatus
}

// AllCodes 返回全部已登记的错误码（单测断言覆盖完整使用）。
func AllCodes() []Code {
	out := make([]Code, 0, len(codeTable))
	for c := range codeTable {
		out = append(out, c)
	}
	return out
}

// MetaOf 返回错误码的元数据，未登记时返回 false。
func MetaOf(code Code) (http int, retryable bool, class ErrClass, ok bool) {
	meta, found := codeTable[code]
	if !found {
		return 0, false, ClassUnknown, false
	}
	return meta.http, meta.retryable, meta.class, true
}

// IsPermanentCloudReject 判断错误码是否属于「云端永久拒绝」（重试无益）。
//
// 用途：同步/对账层遇到这类失败时必须落 failed 终态，而不是把条目继续留在
// pending_download 反复撞同一堵墙（P0 十四轮的原始缺陷）。
//
// 为什么集中成一个判定：2026-12-10 起「版权限制」从 PERM_DENIED 拆出独立码
// PERM_COPYRIGHT_LIMITED，而判定点散落在 sync/engine.go 与 sync/reconcile.go
// 两处 —— 继续各写 `== CodePermDenied` 就会漏掉新码，表现为"版权限制文件
// 无限重排"。新增同类码时只需改这里。
//
// 生效边界（2026-12-10 QA 定调）：同步层用它做兜底口径，但实际拦截点是
// Compute 的 LastError 判定（statecalc.go:107，LastError!="" 直接 failed）；
// 两处调用点在当前链路上恒假，保留为防御，勿据此认为判定在此生效。
func IsPermanentCloudReject(code Code) bool {
	switch code {
	case CodePermDenied, CodePermReadonly, CodePermCopyrightLimited:
		return true
	}
	return false
}

// 预定义哨兵错误。驱动实现直接返回它们，上层用 errors.Is 判定。
var (
	// ErrUnsupported 表示驱动不支持该操作（上层可降级）。
	ErrUnsupported = E(CodeDriverUnsupported)
	// ErrNotFound 表示云端对象不存在。
	ErrNotFound = E(CodeCloudNotFound)
	// ErrReadOnly 表示目标只读。
	ErrReadOnly = E(CodePermReadonly)
	// ErrFileTooLarge 表示文件超出单文件上限或分片容量不足。
	ErrFileTooLarge = E(CodeParamFileTooLarge)
	// ErrSizeUnknown 表示文件大小未知（size == -1），需先 Stat。
	ErrSizeUnknown = E(CodeParamInvalid, "文件大小未知（-1），请先 Stat 再规划分片")
	// ErrCapabilityContradiction 表示能力声明自相矛盾，分片规划无解。
	ErrCapabilityContradiction = E(CodeSysInvalidState, "能力声明自相矛盾，分片规划无解")
	// ErrNotBuilt 表示当前构建不含该能力（!cgo 构建下的文件系统层）。
	ErrNotBuilt = E(CodeSysNotBuilt)
)
