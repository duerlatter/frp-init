package fileops

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestWriteTempAndRename(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "nested", "managed")
	renames := 0
	if err := WriteTempAndRename(path, []byte("content"), 0600, ".shared-*", func(from, to string) error {
		renames++
		return os.Rename(from, to)
	}); err != nil {
		t.Fatal(err)
	}
	if renames != 1 {
		t.Fatalf("wanted one rename, got %d", renames)
	}
	content, err := os.ReadFile(path)
	if err != nil || string(content) != "content" {
		t.Fatalf("wrong content %q: %v", content, err)
	}
	if runtime.GOOS != "windows" {
		info, err := os.Stat(path)
		if err != nil || info.Mode().Perm() != 0600 {
			t.Fatalf("wrong mode: %v, %v", info, err)
		}
	}
	entries, err := os.ReadDir(filepath.Dir(path))
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), ".shared-") {
			t.Fatalf("temporary file remains: %s", entry.Name())
		}
	}
}

func TestWriteTempAndRenameCleansFailure(t *testing.T) {
	dir := t.TempDir()
	primary := errors.New("rename failed")
	err := WriteTempAndRename(filepath.Join(dir, "managed"), []byte("content"), 0600, ".shared-*", func(string, string) error {
		return primary
	})
	if !errors.Is(err, primary) {
		t.Fatalf("rename error lost: %v", err)
	}
	entries, err := os.ReadDir(dir)
	if err != nil || len(entries) != 0 {
		t.Fatalf("temporary file remains: %v, %v", entries, err)
	}
}

func TestWriteTempAndRenameJoinsCleanupFailure(t *testing.T) {
	dir := t.TempDir()
	primary := errors.New("rename failed")
	err := WriteTempAndRename(filepath.Join(dir, "managed"), []byte("content"), 0600, ".shared-*", func(from, _ string) error {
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
		t.Fatalf("cleanup error not joined: %v", err)
	}
}

func TestSyncDir(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("directory sync requires Linux")
	}
	if err := SyncDir(t.TempDir()); err != nil {
		t.Fatal(err)
	}
}
