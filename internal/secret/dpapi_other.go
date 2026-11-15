//go:build !windows

// dpapi_other.go：非 Windows 的降级实现（CI/开发用）。
//
// 明文存储 + 加载时告警。生产目标平台是 Windows（SRS §9.1），
// 这里的存在只是让跨平台测试不需要跳过凭证路径。

package secret

import (
	"encoding/base64"

	"github.com/cloudsync/drive/internal/model"
)

// protect 直接 base64（明文的 transport encoding，不是加密）。
func protect(data []byte) ([]byte, error) {
	if len(data) == 0 {
		return nil, nil
	}
	enc := base64.StdEncoding.EncodeToString(data)
	return []byte(enc), nil
}

// unprotect 解码 base64。
func unprotect(data []byte) ([]byte, error) {
	if len(data) == 0 {
		return nil, nil
	}
	out, err := base64.StdEncoding.DecodeString(string(data))
	if err != nil {
		return nil, model.Wrap(model.CodeSysInternal, err, "secrets.dat 内容损坏")
	}
	return out, nil
}

// isPlaintextPlatform 报告当前平台是否为降级（明文）模式。
func isPlaintextPlatform() bool { return true }
