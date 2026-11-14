package logx

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// RotateConfig 是日志轮转参数。
type RotateConfig struct {
	// Dir 是日志目录，如 %LOCALAPPDATA%\CloudSyncDrive\logs。
	Dir string
	// Prefix 是文件名前缀，最终名形如 cloudsync-20261114.jsonl。
	Prefix string
	// MaxSizeBytes 是单文件上限，超过即轮转。
	MaxSizeBytes int64
	// MaxFiles 是保留的历史份数（不含当前文件）。
	MaxFiles int
	// Now 可注入时钟，便于单测。
	Now func() time.Time
}

// RotatingWriter 是按「日期分文件 + 大小轮转」滚动的 io.Writer。
//
// 自己实现而不引 lumberjack：本项目只需要"按大小 N 份 + 按天分文件"，
// 第三方库还会牵入 compress/backup 等用不到的能力（SDD §3.1 的薄依赖原则）。
type RotatingWriter struct {
	cfg RotateConfig

	mu     sync.Mutex
	file   *os.File
	size   int64
	day    string
	closed bool
}

// NewRotatingWriter 创建日志写入器并立即打开当日文件。
func NewRotatingWriter(cfg RotateConfig) (*RotatingWriter, error) {
	if cfg.Dir == "" {
		return nil, fmt.Errorf("日志目录不得为空")
	}
	if cfg.Prefix == "" {
		cfg.Prefix = "cloudsync"
	}
	if cfg.MaxSizeBytes <= 0 {
		cfg.MaxSizeBytes = 10 << 20
	}
	if cfg.MaxFiles <= 0 {
		cfg.MaxFiles = 5
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	if err := os.MkdirAll(cfg.Dir, 0o750); err != nil {
		return nil, fmt.Errorf("创建日志目录失败: %w", err)
	}
	w := &RotatingWriter{cfg: cfg}
	if err := w.openLocked(); err != nil {
		return nil, err
	}
	return w, nil
}

// Write 实现 io.Writer；写入前检查日期切换与大小轮转。
func (w *RotatingWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.closed {
		return 0, os.ErrClosed
	}
	if w.cfg.Now().Format("20060102") != w.day {
		if err := w.rotateLocked(); err != nil {
			return 0, err
		}
	}
	if w.size > 0 && w.size+int64(len(p)) > w.cfg.MaxSizeBytes {
		if err := w.rotateLocked(); err != nil {
			return 0, err
		}
	}
	n, err := w.file.Write(p)
	w.size += int64(n)
	return n, err
}

// Close 关闭当前文件。可重复调用。
func (w *RotatingWriter) Close() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.closed {
		return nil
	}
	w.closed = true
	if w.file == nil {
		return nil
	}
	err := w.file.Close()
	w.file = nil
	if err != nil {
		return fmt.Errorf("关闭日志文件失败: %w", err)
	}
	return nil
}

// CurrentFile 返回当前打开的文件路径（诊断包与单测使用）。
func (w *RotatingWriter) CurrentFile() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.file == nil {
		return ""
	}
	return w.file.Name()
}

// openLocked 以"当天"命名打开（或追加）日志文件。调用方必须持锁。
func (w *RotatingWriter) openLocked() error {
	day := w.cfg.Now().Format("20060102")
	name := filepath.Join(w.cfg.Dir, fmt.Sprintf("%s-%s.jsonl", w.cfg.Prefix, day))
	f, err := os.OpenFile(name, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o640)
	if err != nil {
		return fmt.Errorf("打开日志文件失败 %s: %w", name, err)
	}
	size := int64(0)
	if st, statErr := f.Stat(); statErr == nil {
		size = st.Size()
	}
	w.file, w.size, w.day = f, size, day
	return nil
}

// rotateLocked 把当前文件滚动为 .1（旧份依次后移），然后重开新文件。调用方必须持锁。
func (w *RotatingWriter) rotateLocked() error {
	var base string
	if w.file != nil {
		base = w.file.Name()
		_ = w.file.Close() // 关闭失败仍要继续重开，否则日志彻底断掉
		w.file = nil
	}
	if base != "" && w.size > 0 {
		w.shiftLocked(base)
	}
	return w.openLocked()
}

// shiftLocked 在同名前缀的序号文件之间做腾挪：.N-1 → .N，最后把 base 改成 .1。
func (w *RotatingWriter) shiftLocked(base string) {
	// 最旧一份（.MaxFiles）先删掉，避免腾挪时互相覆盖。
	_ = os.Remove(base + "." + strconv.Itoa(w.cfg.MaxFiles))
	for i := w.cfg.MaxFiles - 1; i >= 1; i-- {
		old := base + "." + strconv.Itoa(i)
		next := base + "." + strconv.Itoa(i+1)
		if _, err := os.Stat(old); err == nil {
			_ = os.Rename(old, next)
		}
	}
	_ = os.Rename(base, base+".1")
	// 腾挪后整体份数可能超出上限（跨天的旧文件），再兜一次。
	w.pruneLocked()
}

// pruneLocked 保证日志目录内同前缀文件不超过 MaxFiles+1 个（+1 = 当前文件）。
func (w *RotatingWriter) pruneLocked() {
	entries, err := os.ReadDir(w.cfg.Dir)
	if err != nil {
		return
	}
	pattern := w.cfg.Prefix + "-"
	type cand struct {
		name string
		mod  time.Time
	}
	keep := w.cfg.MaxFiles + 1
	cands := make([]cand, 0, len(entries))
	for _, e := range entries {
		if e.IsDir() || !strings.HasPrefix(e.Name(), pattern) {
			continue
		}
		info, infoErr := e.Info()
		if infoErr != nil {
			continue
		}
		cands = append(cands, cand{name: e.Name(), mod: info.ModTime()})
	}
	if len(cands) <= keep {
		return
	}
	sort.Slice(cands, func(i, j int) bool { return cands[i].mod.Before(cands[j].mod) })
	for i := 0; i < len(cands)-keep; i++ {
		_ = os.Remove(filepath.Join(w.cfg.Dir, cands[i].name)) // 清理失败不影响主流程
	}
}
