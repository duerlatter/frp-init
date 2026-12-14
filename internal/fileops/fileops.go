// Package fileops 提供设备端和镜像注入共用的持久化文件操作。
package fileops

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
)

// WriteTempAndRename 在目标目录内写入并同步临时文件，然后执行调用方指定的重命名。
// 调用方负责目标文件预检和重命名后的目录同步。
func WriteTempAndRename(path string, data []byte, mode os.FileMode, tempPattern string, rename func(string, string) error) (err error) {
	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		return err
	}
	f, err := os.CreateTemp(filepath.Dir(path), tempPattern)
	if err != nil {
		return err
	}
	defer func() {
		if removeErr := os.Remove(f.Name()); removeErr != nil && !errors.Is(removeErr, os.ErrNotExist) {
			err = errors.Join(err, fmt.Errorf("remove temporary file %s: %w", f.Name(), removeErr))
		}
	}()
	// 权限须在写入前设置，避免敏感内容短暂暴露。
	if err = f.Chmod(mode); err != nil {
		return errors.Join(err, f.Close())
	}
	if _, err = f.Write(data); err != nil {
		return errors.Join(err, f.Close())
	}
	if err = f.Sync(); err != nil {
		return errors.Join(err, f.Close())
	}
	if err = f.Close(); err != nil {
		return err
	}
	return rename(f.Name(), path)
}

// SyncDir 同步目录元数据，并同时保留同步与关闭错误。
func SyncDir(path string) (err error) {
	d, err := os.Open(path)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, d.Close()) }()
	return d.Sync()
}
