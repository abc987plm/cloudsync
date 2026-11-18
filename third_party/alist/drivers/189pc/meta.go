package _189pc

import (
	"github.com/cloudsync/drive/third_party/alist/core/driver"
	"github.com/cloudsync/drive/third_party/alist/core/op"
)

type Addition struct {
	Username   string `json:"username" required:"true"`
	Password   string `json:"password" required:"true"`
	VCode      string `json:"validate_code"`
	StripEmoji bool   `json:"strip_emoji" help:"Remove four-byte characters (e.g., emoji) before upload"`
	driver.RootID
	OrderBy        string `json:"order_by" type:"select" options:"filename,filesize,lastOpTime" default:"filename"`
	OrderDirection string `json:"order_direction" type:"select" options:"asc,desc" default:"asc"`
	Type           string `json:"type" type:"select" options:"personal,family" default:"personal"`
	FamilyID       string `json:"family_id"`
	UploadMethod   string `json:"upload_method" type:"select" options:"stream,rapid,old" default:"stream"`
	UploadThread   string `json:"upload_thread" default:"3" help:"1<=thread<=32"`
	FamilyTransfer bool   `json:"family_transfer"`
	RapidUpload    bool   `json:"rapid_upload"`
	NoUseOcr       bool   `json:"no_use_ocr"`

	// [CloudSync 本地补丁，2026-11-18，P0 六轮] 扫码接入（AuthKind QRCode）：
	// 预置 189pc 会话 token（与密码登录 getSessionForPC 的产物等价），
	// Init 时跳过密码登录。见 driver.go Init 的 tokenInfo 预置块。
	SessionKey    string `json:"session_key"`
	SessionSecret string `json:"session_secret"`
	AccessToken   string `json:"access_token"`
	RefreshToken  string `json:"refresh_token"`
	LoginName     string `json:"login_name"`
}

var config = driver.Config{
	Name:        "189CloudPC",
	DefaultRoot: "-11",
	CheckStatus: true,
}

func init() {
	op.RegisterDriver(func() driver.Driver {
		return &Cloud189PC{}
	})
}
