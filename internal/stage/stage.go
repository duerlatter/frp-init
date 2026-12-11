// Package stage 将通用 FRPC 启动程序和 systemd 单元注入已挂载的树莓派 rootfs。
package stage

import (
	"bytes"
	"crypto/x509"
	"debug/elf"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"frp-init/internal/firstboot"
)

// Options 指定镜像注入所需的 rootfs、arm64 程序和配置服务器参数。
type Options struct {
	// RootFS 是已挂载且可写的 Raspberry Pi OS 根文件系统目录。
	RootFS string
	// InitBinary 是预先构建的 Linux arm64 frp-init 程序。
	InitBinary string
	// FRPCBinary 是仓库提供的 Linux arm64 frpc 程序。
	FRPCBinary string
	// ServerBaseURL 是不含接口路径的 HTTPS 配置服务器地址。
	ServerBaseURL string
	// CACert 可选，用于注入私有 CA 的 PEM 文件。
	CACert string
	// Replace permits replacing differing content in an already staged image.
	Replace bool
}

// Stage 在通用镜像中安装程序、连接参数和首次启动单元，不生成逐设备凭证。
func Stage(o Options) error {
	if o.RootFS == "" {
		return errors.New("rootfs is required")
	}
	root, err := filepath.Abs(o.RootFS)
	if err != nil {
		return err
	}
	root, err = filepath.EvalSymlinks(root)
	if err != nil {
		return err
	}
	// 防止把宿主系统根目录误当作待烧录的镜像根目录。
	if root == filepath.VolumeName(root)+string(filepath.Separator) {
		return errors.New("refusing to stage into filesystem root")
	}
	if _, err = os.Stat(filepath.Join(root, "etc", "os-release")); err != nil {
		return fmt.Errorf("rootfs must contain etc/os-release: %w", err)
	}
	if err = (firstboot.Config{ServerBaseURL: o.ServerBaseURL}).Validate(); err != nil {
		return err
	}
	// 先校验所有输入，再开始写 rootfs，避免架构错误造成部分注入。
	initData, err := readARM64(o.InitBinary)
	if err != nil {
		return fmt.Errorf("frp-init: %w", err)
	}
	frpcData, err := readARM64(o.FRPCBinary)
	if err != nil {
		return fmt.Errorf("frpc: %w", err)
	}
	config := firstboot.Config{ServerBaseURL: strings.TrimRight(o.ServerBaseURL, "/")}
	var caPEM []byte
	if o.CACert != "" {
		caPEM, err = os.ReadFile(o.CACert)
		if err != nil {
			return err
		}
		if !x509.NewCertPool().AppendCertsFromPEM(caPEM) {
			return errors.New("CA file must contain a valid PEM certificate")
		}
		config.CACertFile = "/etc/frp-init/ca.pem"
	}
	b, err := json.MarshalIndent(config, "", "  ")
	if err != nil {
		return err
	}
	items := []stagedFile{
		{"usr/local/bin/frp-init", initData, 0755},
		{"usr/local/bin/frpc", frpcData, 0755},
		{"etc/frp-init/config.json", append(b, '\n'), 0600},
		{"etc/systemd/system/frp-init-firstrun.service", []byte(firstboot.FirstRunUnit), 0644},
	}
	if caPEM != nil {
		items = append(items, stagedFile{"etc/frp-init/ca.pem", caPEM, 0644})
	}
	for _, item := range items {
		if err := preflightFile(root, item, o.Replace); err != nil {
			return err
		}
	}
	if caPEM == nil {
		if err := preflightRemoval(root, "etc/frp-init/ca.pem", o.Replace); err != nil {
			return err
		}
	}
	if err := preflightLink(root, "etc/systemd/system/multi-user.target.wants/frp-init-firstrun.service", "../frp-init-firstrun.service", o.Replace); err != nil {
		return err
	}
	for _, item := range items {
		if err := write(filepath.Join(root, item.path), item.data, item.mode); err != nil {
			return err
		}
	}
	if caPEM == nil {
		if err := os.Remove(filepath.Join(root, "etc/frp-init/ca.pem")); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		if err := syncDir(filepath.Join(root, "etc/frp-init")); err != nil {
			return err
		}
	}
	wants := filepath.Join(root, "etc/systemd/system/multi-user.target.wants")
	if err = os.MkdirAll(wants, 0755); err != nil {
		return err
	}
	// 通过 multi-user.target.wants 符号链接预启用首次运行服务。
	link := filepath.Join(wants, "frp-init-firstrun.service")
	if target, err := os.Readlink(link); err == nil && target == "../frp-init-firstrun.service" {
		return nil
	}
	if err = os.Remove(link); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err := os.Symlink("../frp-init-firstrun.service", link); err != nil {
		return err
	}
	return syncDir(wants)
}

type stagedFile struct {
	path string
	data []byte
	mode os.FileMode
}

// preflightParents rejects all symlinked path components, including in-root
// links, so a malicious image cannot redirect host writes outside the mount.
func preflightParents(root, relative string) error {
	part := root
	for _, component := range strings.Split(filepath.Dir(relative), string(filepath.Separator)) {
		if component == "." {
			continue
		}
		part = filepath.Join(part, component)
		info, err := os.Lstat(part)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return err
		}
		if !info.IsDir() {
			return fmt.Errorf("managed path parent %s is not a real directory", part)
		}
	}
	return nil
}

func preflightFile(root string, item stagedFile, replace bool) error {
	if err := preflightParents(root, item.path); err != nil {
		return err
	}
	path := filepath.Join(root, item.path)
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("managed file %s is not a regular file", path)
	}
	current, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	if !bytes.Equal(current, item.data) && !replace {
		return fmt.Errorf("managed file %s differs; use -replace to upgrade", path)
	}
	return nil
}

func preflightRemoval(root, relative string, replace bool) error {
	if err := preflightParents(root, relative); err != nil {
		return err
	}
	info, err := os.Lstat(filepath.Join(root, relative))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("managed CA %s is not regular", relative)
	}
	if !replace {
		return fmt.Errorf("managed CA %s would be removed; use -replace", relative)
	}
	return nil
}

func preflightLink(root, relative, target string, replace bool) error {
	if err := preflightParents(root, relative); err != nil {
		return err
	}
	path := filepath.Join(root, relative)
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if info.Mode()&os.ModeSymlink == 0 {
		return fmt.Errorf("managed link %s is not a symlink", path)
	}
	old, err := os.Readlink(path)
	if err != nil {
		return err
	}
	if old != target && !replace {
		return fmt.Errorf("managed link %s differs; use -replace", path)
	}
	return nil
}

// readARM64 读取并检查 ELF 类别、字节序和 AArch64 机器号，防止烧入错误架构。
func readARM64(source string) ([]byte, error) {
	data, err := os.ReadFile(source)
	if err != nil {
		return nil, err
	}
	f, err := elf.NewFile(bytes.NewReader(data))
	if err != nil || f.Class != elf.ELFCLASS64 || f.Data != elf.ELFDATA2LSB || f.Machine != elf.EM_AARCH64 || f.Version != elf.EV_CURRENT || (f.OSABI != elf.ELFOSABI_NONE && f.OSABI != elf.ELFOSABI_LINUX) || (f.Type != elf.ET_EXEC && f.Type != elf.ET_DYN) {
		return nil, errors.New("binary must be Linux arm64 ELF")
	}
	loadable := false
	entryCovered := false
	for _, prog := range f.Progs {
		if prog.Type != elf.PT_LOAD {
			continue
		}
		if prog.Filesz == 0 || prog.Memsz < prog.Filesz || prog.Off > uint64(len(data)) || prog.Filesz > uint64(len(data))-prog.Off {
			return nil, errors.New("ELF has truncated load segment")
		}
		loadable = true
		if prog.Flags&elf.PF_X != 0 && f.Entry >= prog.Vaddr && f.Entry-prog.Vaddr < prog.Memsz {
			entryCovered = true
		}
	}
	if !loadable || !entryCovered {
		return nil, errors.New("ELF has no executable entry segment")
	}
	return data, nil
}

// write 在目标目录内准备临时文件并重命名，重复注入时保留相同内容。
func write(path string, data []byte, mode os.FileMode) error {
	if current, err := os.ReadFile(path); err == nil && bytes.Equal(current, data) {
		return os.Chmod(path, mode)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		return err
	}
	f, err := os.CreateTemp(filepath.Dir(path), ".stage-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	if err = f.Chmod(mode); err != nil {
		f.Close()
		return err
	}
	if _, err = f.Write(data); err != nil {
		f.Close()
		return err
	}
	if err = f.Sync(); err != nil {
		f.Close()
		return err
	}
	if err = f.Close(); err != nil {
		return err
	}
	if err := os.Rename(f.Name(), path); err != nil {
		return err
	}
	return syncDir(filepath.Dir(path))
}

func syncDir(path string) error {
	d, err := os.Open(path)
	if err != nil {
		return err
	}
	defer d.Close()
	return d.Sync()
}
