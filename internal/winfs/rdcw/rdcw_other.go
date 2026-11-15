//go:build !windows

// rdcw_other.go：非 Windows 存根。
package rdcw

import "fmt"

// Trigger 是存根类型。
type Trigger struct {
	Dir  string
	Path string
	Kind string
}

// Watcher 是存根类型。
type Watcher struct{}

// NewWatcher 存根。
func NewWatcher(dir string) (*Watcher, error) {
	return nil, fmt.Errorf("rdcw: NewWatcher 仅支持 Windows")
}

// Triggers 存根。
func (w *Watcher) Triggers() <-chan Trigger { return nil }

// Stop 存根。
func (w *Watcher) Stop() {}
