// Package cache 内部的最小 OS 抽象：把文件系统与环境变量访问集中在少量函数里，
// 便于纯逻辑测试通过替换这些变量做注入（不引入接口，保持轻量）。
package cache

import (
	"os"
	"path/filepath"
)

var (
	getenvLocalAppData = func() string { return os.Getenv("LOCALAPPDATA") }
	getenvHome         = func() string { return os.Getenv("USERPROFILE") }
	mkdirAll           = func(p string) error { return os.MkdirAll(p, 0o755) }
	writeFileIfAbsent  = func(name string, data []byte) error {
		f, err := os.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
		if err != nil {
			if os.IsExist(err) {
				return nil
			}
			return err
		}
		defer f.Close()
		_, err = f.Write(data)
		return err
	}
	isDir = func(p string) bool {
		fi, err := os.Stat(p)
		return err == nil && fi.IsDir()
	}
	removeFile = func(p string) error {
		err := os.Remove(p)
		if err != nil && os.IsNotExist(err) {
			return nil
		}
		return err
	}
	openFileRead = os.Open
	statFile     = os.Stat
	absPath      = filepath.Abs
)
