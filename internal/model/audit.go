package model

// AuditEntry 是 audit_log 表的一行（用户操作审计，SRS FR-39 的账号/设置侧）。
type AuditEntry struct {
	ID     int64  `json:"id"`
	Actor  string `json:"actor"`
	Action string `json:"action"`
	Target string `json:"target"`
	Detail string `json:"detail"`
	IP     string `json:"ip"`
	At     int64  `json:"at"`
}

// 审计动作名（DDL audit_log.action 的取值域，禁止自由字符串）。
const (
	// AuditAccountCreate 新增账号。
	AuditAccountCreate = "account.create"
	// AuditAccountDelete 删除账号。
	AuditAccountDelete = "account.delete"
	// AuditAccountReauth 重新授权。
	AuditAccountReauth = "account.reauth"
	// AuditSyncUnbind 解绑同步盘。
	AuditSyncUnbind = "sync.unbind"
	// AuditFileDelete 删除文件。
	AuditFileDelete = "file.delete"
	// AuditSettingsUpdate 修改设置。
	AuditSettingsUpdate = "settings.update"
	// AuditMountCreate 新建挂载。
	AuditMountCreate = "mount.create"
	// AuditMountDelete 删除挂载。
	AuditMountDelete = "mount.delete"
)

// DefaultAuditActor 是本地单用户场景下的固定操作者（无登录体系，SRS §7.4）。
const DefaultAuditActor = "local_user"

// SyncAction 是 sync_actions 表的一行（同步动作审计）。
type SyncAction struct {
	ID         int64  `json:"id"`
	TraceID    string `json:"traceId"`
	SyncRootID string `json:"syncRootId,omitempty"`
	AccountID  string `json:"accountId,omitempty"`
	RelPath    string `json:"relPath"`
	Action     string `json:"action"`
	Direction  string `json:"direction"`
	Trigger    string `json:"trigger"`
	Result     string `json:"result"`
	ErrorCode  string `json:"errorCode,omitempty"`
	Bytes      int64  `json:"bytes"`
	DurationMs int64  `json:"durationMs"`
	At         int64  `json:"at"`
}
