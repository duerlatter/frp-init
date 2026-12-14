package stage

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestWriteLeavesNoTemporaryFile(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("directory sync is supported on the Linux staging host")
	}
	dir := t.TempDir()
	path := filepath.Join(dir, "managed")
	for i := 0; i < 2; i++ {
		if err := write(path, []byte("content"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), ".stage-") {
			t.Fatalf("temporary file remains after write: %s", entry.Name())
		}
	}
}

func TestWriteRejectsSymlinkAfterPreflight(t *testing.T) {
	base := t.TempDir()
	target := filepath.Join(base, "outside")
	if err := os.WriteFile(target, []byte("same content"), 0644); err != nil {
		t.Fatal(err)
	}
	managed := filepath.Join(base, "managed")
	if err := os.Symlink(target, managed); err != nil {
		t.Skipf("symlink unavailable: %v", err)
	}
	if err := write(managed, []byte("same content"), 0600); err == nil {
		t.Fatal("write accepted a symlink swapped in after preflight")
	}
}
