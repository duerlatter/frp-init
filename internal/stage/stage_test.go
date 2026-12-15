// 本文件使用临时 rootfs 验证通用镜像注入，不触碰真实系统盘。
package stage

import (
	"encoding/binary"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

var ServerBaseURL = "https://config.example.com"

func arm64Fixture() []byte {
	b := make([]byte, 121)
	copy(b, []byte{0x7f, 'E', 'L', 'F'})
	b[4], b[5], b[6] = 2, 1, 1
	binary.LittleEndian.PutUint16(b[16:], 2)   // ET_EXEC
	binary.LittleEndian.PutUint16(b[18:], 183) // EM_AARCH64
	binary.LittleEndian.PutUint32(b[20:], 1)
	binary.LittleEndian.PutUint64(b[24:], 0x400000)
	binary.LittleEndian.PutUint64(b[32:], 64)
	binary.LittleEndian.PutUint16(b[52:], 64)
	binary.LittleEndian.PutUint16(b[54:], 56)
	binary.LittleEndian.PutUint16(b[56:], 1)
	binary.LittleEndian.PutUint32(b[64:], 1) // PT_LOAD
	binary.LittleEndian.PutUint32(b[68:], 5) // read/execute
	binary.LittleEndian.PutUint64(b[72:], 120)
	binary.LittleEndian.PutUint64(b[80:], 0x400000)
	binary.LittleEndian.PutUint64(b[96:], 1)
	binary.LittleEndian.PutUint64(b[104:], 1)
	b[120] = 0xc3
	return b
}

// TestStageGenericImageIdempotently 验证重复注入的文件权限、服务器配置和启用链接。
func TestStageGenericImageIdempotently(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("systemd symlink staging requires Linux host")
	}
	base := t.TempDir()
	root := filepath.Join(base, "rootfs")
	if err := os.MkdirAll(filepath.Join(root, "etc"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "etc/os-release"), []byte("ID=debian\n"), 0644); err != nil {
		t.Fatal(err)
	}
	elf := arm64Fixture()
	init := filepath.Join(base, "frp-init")
	frpc := filepath.Join(base, "frpc")
	for _, name := range []string{init, frpc} {
		if err := os.WriteFile(name, elf, 0644); err != nil {
			t.Fatal(err)
		}
	}
	o := Options{RootFS: root, InitBinary: init, FRPCBinary: frpc, ServerBaseURL: ServerBaseURL}
	for i := 0; i < 2; i++ {
		if err := Stage(o); err != nil {
			t.Fatal(err)
		}
	}
	config, err := os.ReadFile(filepath.Join(root, "etc/frp-init/config.json"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(config), ServerBaseURL) {
		t.Fatal("server origin not staged")
	}
	info, err := os.Stat(filepath.Join(root, "usr/local/bin/frp-init"))
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0755 {
		t.Fatalf("binary mode: %o", info.Mode().Perm())
	}
	info, err = os.Stat(filepath.Join(root, "etc/frp-init/config.json"))
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0600 {
		t.Fatalf("config mode: %o", info.Mode().Perm())
	}
	target, err := os.Readlink(filepath.Join(root, "etc/systemd/system/multi-user.target.wants/frp-init-firstrun.service"))
	if err != nil || target != "../frp-init-firstrun.service" {
		t.Fatalf("incorrect systemd link %q: %v", target, err)
	}
}

// TestStageRejectsWrongArchitecture 验证非 arm64 ELF 无法进入镜像。
func TestStageRejectsWrongArchitecture(t *testing.T) {
	base := t.TempDir()
	root := filepath.Join(base, "rootfs")
	if err := os.MkdirAll(filepath.Join(root, "etc"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "etc/os-release"), []byte("ID=debian"), 0644); err != nil {
		t.Fatal(err)
	}
	bin := filepath.Join(base, "wrong")
	if err := os.WriteFile(bin, []byte("not arm64"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := Stage(Options{RootFS: root, InitBinary: bin, FRPCBinary: bin, ServerBaseURL: ServerBaseURL}); err == nil {
		t.Fatal("accepted wrong binary")
	}
}

// TestStagePreflightsBothBinaries 验证第二个程序错误时不会留下第一个程序的部分注入。
func TestStagePreflightsBothBinaries(t *testing.T) {
	base := t.TempDir()
	root := filepath.Join(base, "rootfs")
	if err := os.MkdirAll(filepath.Join(root, "etc"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "etc/os-release"), []byte("ID=debian"), 0644); err != nil {
		t.Fatal(err)
	}
	elf := arm64Fixture()
	init := filepath.Join(base, "frp-init")
	frpc := filepath.Join(base, "wrong-frpc")
	if err := os.WriteFile(init, elf, 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(frpc, []byte("wrong"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := Stage(Options{RootFS: root, InitBinary: init, FRPCBinary: frpc, ServerBaseURL: ServerBaseURL}); err == nil {
		t.Fatal("accepted wrong FRPC binary")
	}
	if _, err := os.Stat(filepath.Join(root, "usr/local/bin/frp-init")); !os.IsNotExist(err) {
		t.Fatal("partial image staging occurred")
	}
}

func TestReadARM64RejectsTruncatedELF(t *testing.T) {
	base := t.TempDir()
	for _, data := range [][]byte{make([]byte, 20), arm64Fixture()[:80]} {
		path := filepath.Join(base, "binary")
		if err := os.WriteFile(path, data, 0644); err != nil {
			t.Fatal(err)
		}
		if _, err := readARM64(path); err == nil {
			t.Fatal("accepted truncated ELF")
		}
	}
}

func TestExternalFRPCIsValidARM64(t *testing.T) {
	path, selected := os.LookupEnv("FRP_TEST_FRPC")
	if selected {
		if !filepath.IsAbs(path) {
			t.Fatal("FRP_TEST_FRPC must be an absolute file path")
		}
	} else {
		path = filepath.Join("..", "..", "assets", "frpc-linux-arm64")
		if _, err := os.Lstat(path); os.IsNotExist(err) {
			t.Skip("no FRPC binary supplied; set FRP_TEST_FRPC to verify the release input")
		} else if err != nil {
			t.Fatal(err)
		}
	}
	if _, err := readARM64(path); err != nil {
		t.Fatalf("validate FRPC %q: %v", path, err)
	}
}

func stageFixture(t *testing.T) (Options, string) {
	t.Helper()
	base := t.TempDir()
	root := filepath.Join(base, "rootfs")
	if err := os.MkdirAll(filepath.Join(root, "etc"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "etc/os-release"), []byte("ID=debian\n"), 0644); err != nil {
		t.Fatal(err)
	}
	init := filepath.Join(base, "frp-init")
	frpc := filepath.Join(base, "frpc")
	for _, path := range []string{init, frpc} {
		if err := os.WriteFile(path, arm64Fixture(), 0644); err != nil {
			t.Fatal(err)
		}
	}
	return Options{RootFS: root, InitBinary: init, FRPCBinary: frpc, ServerBaseURL: ServerBaseURL}, root
}

func TestStageRejectsDifferentManagedContentUnlessReplace(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("systemd symlink staging requires Linux host")
	}
	o, root := stageFixture(t)
	if err := Stage(o); err != nil {
		t.Fatal(err)
	}
	o.ServerBaseURL = "https://other.example.com"
	if err := Stage(o); err == nil {
		t.Fatal("overwrote differing config by default")
	}
	data, err := os.ReadFile(filepath.Join(root, "etc/frp-init/config.json"))
	if err != nil || !strings.Contains(string(data), "config.example.com") {
		t.Fatal("config changed after rejected staging")
	}
	o.Replace = true
	if err := Stage(o); err != nil {
		t.Fatal(err)
	}
	data, err = os.ReadFile(filepath.Join(root, "etc/frp-init/config.json"))
	if err != nil || !strings.Contains(string(data), "other.example.com") {
		t.Fatal("explicit replacement failed")
	}
}

func TestStageRejectsSymlinkedManagedParent(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlink staging requires Linux host")
	}
	o, root := stageFixture(t)
	outside := filepath.Join(t.TempDir(), "outside")
	if err := os.MkdirAll(outside, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, "usr", "local"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(root, "usr", "local", "bin")); err != nil {
		t.Fatal(err)
	}
	if err := Stage(o); err == nil {
		t.Fatal("accepted symlinked managed parent")
	}
	if _, err := os.Stat(filepath.Join(outside, "frp-init")); !os.IsNotExist(err) {
		t.Fatal("wrote outside rootfs")
	}
}

func TestStageRejectsManagedFileSymlinkEvenWithReplace(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlink staging requires Linux host")
	}
	o, root := stageFixture(t)
	o.Replace = true
	path := filepath.Join(root, "usr/local/bin/frp-init")
	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(t.TempDir(), "outside"), path); err != nil {
		t.Fatal(err)
	}
	if err := Stage(o); err == nil {
		t.Fatal("accepted managed file symlink")
	}
}
