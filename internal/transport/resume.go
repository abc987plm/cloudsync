// 本文件实现断点续传的"半文件防线"：源文件指纹（T-08 resume.go）。
//
// 指纹回答一个问题："这个任务断点对应的源文件，现在还是同一个文件吗？"
// ——大小、修改时间、头尾各 64KB 的哈希，三者任一变化都判"不是"。
// 判"不是"就必须作废全部断点（位图、会话、已传字节）从头来过：
// 把 A 文件的后半段接到 B 文件上，产出的就是静默损坏的数据，
// 这比多传几百兆贵得多。

package transport

import (
	"crypto/sha256"
	"encoding/hex"
	"io"
	"os"

	"github.com/cloudsync/drive/internal/model"
)

// fingerprintWindow 是头/尾指纹窗口大小（64KB，与 model.Fingerprint 的约定一致）。
const fingerprintWindow = 64 * 1024

// fileFingerprint 计算打开中的本地文件指纹。
//
// 格式交给 model.Fingerprint（"size:head:tail:inode:mtime"）；
// M1 的 inode 恒为 0（跨平台取文件 ID 需要 windows 特定 syscall，
// size+mtime+头尾哈希已足够判定"是不是同一个文件"；T-12 引入 FRN 后可升级）。
func fileFingerprint(f *os.File, fi os.FileInfo) (string, error) {
	const inode = 0
	head, err := hashWindow(f, 0)
	if err != nil {
		return "", err
	}
	var tail string
	if fi.Size() > fingerprintWindow {
		tail, err = hashWindow(f, fi.Size()-fingerprintWindow)
		if err != nil {
			return "", err
		}
	} else {
		tail = head // 小文件头尾同窗
	}
	return model.Fingerprint(fi.Size(), head, tail, inode, fi.ModTime().UnixNano()), nil
}

// hashWindow 计算文件 [off, off+fingerprintWindow) 的短哈希（sha256 前 16 字节 hex）。
//
// 用短哈希而不是全文哈希：指纹每个任务至少算两次（入队时、断点校验时），
// 64KB×2 的成本必须远小于传输本身；16 字节碰撞概率对"防接错文件"绰绰有余。
func hashWindow(f *os.File, off int64) (string, error) {
	buf := make([]byte, fingerprintWindow)
	n, err := f.ReadAt(buf, off)
	if err != nil && err != io.EOF {
		return "", err
	}
	sum := sha256.Sum256(buf[:n])
	return hex.EncodeToString(sum[:16]), nil
}
