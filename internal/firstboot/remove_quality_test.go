package firstboot

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestWriteAtomicCleansTempAfterRenameFailure(t *testing.T) {
	dir := t.TempDir()
	primary := errors.New("rename failed")
	err := writeAtomicWithRename(filepath.Join(dir, "managed"), []byte("data"), 0600, func(string, string) error {
		return primary
	})
	if !errors.Is(err, primary) {
		t.Fatalf("rename error lost: %v", err)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Fatalf("temporary file remains after rename failure: %v", entries)
	}
}

func TestWriteAtomicPreservesTempCleanupError(t *testing.T) {
	dir := t.TempDir()
	primary := errors.New("rename failed")
	err := writeAtomicWithRename(filepath.Join(dir, "managed"), []byte("data"), 0600, func(from, _ string) error {
		if err := os.Remove(from); err != nil {
			t.Fatal(err)
		}
		if err := os.Mkdir(from, 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(from, "child"), []byte("keep"), 0600); err != nil {
			t.Fatal(err)
		}
		return primary
	})
	if !errors.Is(err, primary) {
		t.Fatalf("rename error lost: %v", err)
	}
	joined, ok := err.(interface{ Unwrap() []error })
	if !ok || len(joined.Unwrap()) != 2 {
		t.Fatalf("cleanup error not joined with rename error: %v", err)
	}
}

func TestUninstallKeepsNonEmptyManagedDirectory(t *testing.T) {
	r := testRunner(t)
	r.Command = func(_ context.Context, _ string, name string, args ...string) (string, error) {
		if name == "systemctl" && len(args) > 0 && args[0] == "show" {
			return "inactive", nil
		}
		return "", nil
	}
	mustWrite(t, r, "/etc/frp/operator.conf", "operator-owned")
	mustWrite(t, r, "/usr/local/bin/frp-init", "binary")
	if err := r.Uninstall(context.Background()); err != nil {
		t.Fatal(err)
	}
	if !r.exists("/etc/frp/operator.conf") || r.exists("/usr/local/bin/frp-init") {
		t.Fatal("uninstall did not preserve operator file or remove its own binary")
	}
}

func TestUninstallKeepsSelfOnDirectoryRemovalError(t *testing.T) {
	r := testRunner(t)
	r.Command = func(_ context.Context, _ string, name string, args ...string) (string, error) {
		if name == "systemctl" && len(args) > 0 && args[0] == "show" {
			return "inactive", nil
		}
		return "", nil
	}
	mustWrite(t, r, "/etc/frp/frpc.toml", "managed")
	mustWrite(t, r, "/usr/local/bin/frp-init", "binary")
	primary := errors.New("cannot remove managed directory")
	r.RemoveFile = func(path string) error {
		if path == r.path("/etc/frp") {
			return primary
		}
		err := os.Remove(path)
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	if err := r.Uninstall(context.Background()); !errors.Is(err, primary) {
		t.Fatalf("directory removal error lost: %v", err)
	}
	if !r.exists("/usr/local/bin/frp-init") {
		t.Fatal("uninstall removed itself before directory cleanup succeeded")
	}
}
