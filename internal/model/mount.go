package model

// MountState 是映射盘的生命周期状态（对齐 0001_init.sql:277 的 mounts.state 列）。
type MountState string

// 映射盘状态枚举。
const (
	MountUnmounted MountState = "unmounted"
	MountMounted   MountState = "mounted"
	MountError     MountState = "error"
)

// IsValid 判断挂载状态是否已登记。
func (s MountState) IsValid() bool {
	switch s {
	case MountUnmounted, MountMounted, MountError:
		return true
	default:
		return false
	}
}

// MountMode 是映射盘的读写模式。
type MountMode string

const (
	MountModeRW MountMode = "rw"
	MountModeRO MountMode = "ro"
)

// IsValid 判断挂载模式是否合法。
func (m MountMode) IsValid() bool { return m == MountModeRW || m == MountModeRO }

// Mount 是 mounts 表的行结构（T-22 挂载配置 + 运行态；卸载只改 state 不删行）。
type Mount struct {
	ID              string     `json:"id"`
	AccountID       string     `json:"accountId"`
	CloudRelPath    string     `json:"cloudPath"`
	DriveLetter     string     `json:"driveLetter"`
	VolumeLabel     string     `json:"volumeLabel"`
	Mode            MountMode  `json:"mode"`
	AutoMount       bool       `json:"autoMount"`
	FallbackLetters string     `json:"fallbackLetters"`
	CacheLimit      int64      `json:"cacheLimit"`
	State           MountState `json:"state"`
	ErrorCode       string     `json:"errorCode,omitempty"`
	LastOnlineAtMs  int64      `json:"lastOnlineAtMs"`
	CreatedAt       int64      `json:"createdAt"`
	UpdatedAt       int64      `json:"updatedAt"`
}

// PinRecord 是 placeholder_pin 表的行结构（文件路径 ↔ 缓存键，M3 T-21）。
//
// PinExpireAt 统一 Unix 毫秒：0=未钉住（仅作占位记录）、-1=永久、>0=到期时刻，
// 禁止秒（历史缺陷 cad650d/b97cc11）。
type PinRecord struct {
	FilePath    string `json:"filePath"`
	KeyHash     string `json:"keyHash"`
	PinExpireAt int64  `json:"pinExpireAt"`
	UpdatedAt   int64  `json:"updatedAt"`
}

// Pinned 报告该行当前是否处于有效钉住状态。
func (r PinRecord) Pinned(nowMs int64) bool {
	return r.PinExpireAt == -1 || r.PinExpireAt > nowMs
}
