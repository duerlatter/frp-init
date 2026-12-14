package device

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestGlobalAliasInstallPreservesStartupFiles(t *testing.T) {
	r := testRunner(t)
	originals := map[string]string{
		"/etc/profile":     "# login profile without a final newline",
		"/etc/bash.bashrc": "# interactive bash\nexport HISTSIZE=500\n",
	}
	for path, original := range originals {
		if err := r.write(path, []byte(original), 0644); err != nil {
			t.Fatal(err)
		}
	}
	for i := 0; i < 2; i++ {
		if err := r.ensureGlobalAlias(); err != nil {
			t.Fatal(err)
		}
	}
	for path, original := range originals {
		got, err := os.ReadFile(r.path(path))
		if err != nil {
			t.Fatal(err)
		}
		if string(got) != original+aliasBlock {
			t.Fatalf("%s changed outside the single managed block: %q", path, got)
		}
	}
	alias, err := os.ReadFile(r.path(aliasFile))
	if err != nil {
		t.Fatal(err)
	}
	if string(alias) != aliasText {
		t.Fatalf("unexpected alias file: %q", alias)
	}
	if runtime.GOOS != "windows" {
		info, err := os.Stat(r.path(aliasFile))
		if err != nil {
			t.Fatal(err)
		}
		if info.Mode().Perm() != 0644 {
			t.Fatalf("alias permissions = %o", info.Mode().Perm())
		}
	}
}

func TestCompletedFirstRunRepairsGlobalAliasWithoutCredentials(t *testing.T) {
	r := testRunner(t)
	mustWrite(t, r, FirstRunMarker, "done\n")
	mustWrite(t, r, FirstBootMarker, "done\n")
	r.MACAddress = func() (string, error) { t.Fatal("generated new credentials"); return "", nil }
	if err := r.FirstRun(context.Background()); err != nil {
		t.Fatal(err)
	}
	if r.exists(CredentialsPath) {
		t.Fatal("completed first run recreated credentials")
	}
	for _, path := range aliasStartupFiles {
		body, err := os.ReadFile(r.path(path))
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Contains(body, []byte(aliasBlock)) {
			t.Fatalf("%s was not repaired", path)
		}
	}
}

func TestAliasUnsafeStartupFilesAreRejected(t *testing.T) {
	for _, tc := range []struct {
		name  string
		path  string
		setup func(*testing.T, *Runner, string)
	}{
		{"missing", "/etc/profile", func(t *testing.T, r *Runner, path string) {
			t.Helper()
			if err := os.Remove(r.path(path)); err != nil {
				t.Fatal(err)
			}
		}},
		{"symlink", "/etc/profile", func(t *testing.T, r *Runner, path string) {
			t.Helper()
			if err := os.Remove(r.path(path)); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(r.path("/etc/bash.bashrc"), r.path(path)); err != nil {
				t.Skipf("cannot create symlink: %v", err)
			}
		}},
		{"partial block", "/etc/profile", func(t *testing.T, r *Runner, path string) {
			t.Helper()
			if err := r.write(path, []byte("# original\n"+aliasBegin+"\n"), 0644); err != nil {
				t.Fatal(err)
			}
		}},
		{"duplicate block", "/etc/bash.bashrc", func(t *testing.T, r *Runner, path string) {
			t.Helper()
			if err := r.write(path, []byte("# original\n"+aliasBlock+aliasBlock), 0644); err != nil {
				t.Fatal(err)
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := testRunner(t)
			tc.setup(t, r, tc.path)
			if err := r.ensureGlobalAlias(); err == nil {
				t.Fatal("unsafe startup file accepted")
			}
			if r.exists(aliasFile) {
				t.Fatal("alias file changed before startup preflight finished")
			}
		})
	}
}

func TestFirstRunAliasFailureLeavesMarkerUnset(t *testing.T) {
	r := testRunner(t)
	if err := os.Remove(r.path("/etc/profile")); err != nil {
		t.Fatal(err)
	}
	if err := r.FirstRun(context.Background()); err == nil {
		t.Fatal("expected missing global startup file to fail")
	}
	if r.exists(FirstRunMarker) {
		t.Fatal("firstrun marked complete without the global alias")
	}
}

func TestGlobalAliasRetriesPartialStartupUpdate(t *testing.T) {
	r := testRunner(t)
	primary := errors.New("second startup file rename failed")
	failed := false
	r.RenameFile = func(from, to string) error {
		if to == r.path("/etc/bash.bashrc") && !failed {
			failed = true
			return primary
		}
		return os.Rename(from, to)
	}
	if err := r.ensureGlobalAlias(); !errors.Is(err, primary) || !failed {
		t.Fatalf("expected interrupted alias install, got %v", err)
	}
	r.RenameFile = nil
	if err := r.ensureGlobalAlias(); err != nil {
		t.Fatal(err)
	}
	for _, path := range aliasStartupFiles {
		body, err := os.ReadFile(r.path(path))
		if err != nil {
			t.Fatal(err)
		}
		if strings.Count(string(body), aliasBegin) != 1 {
			t.Fatalf("%s has a missing or duplicate block after retry", path)
		}
	}
}

func TestUninstallRemovesOnlyManagedAliasBlocks(t *testing.T) {
	r := testRunner(t)
	if err := r.ensureGlobalAlias(); err != nil {
		t.Fatal(err)
	}
	for _, path := range aliasStartupFiles {
		body, err := os.ReadFile(r.path(path))
		if err != nil {
			t.Fatal(err)
		}
		if err := r.write(path, append(body, []byte("# administrator setting\n")...), 0644); err != nil {
			t.Fatal(err)
		}
	}
	mustWrite(t, r, "/usr/local/bin/frp-init", "binary")
	r.Command = func(_ context.Context, _ string, name string, args ...string) (string, error) {
		if name == "systemctl" && len(args) > 0 && args[0] == "show" {
			return "inactive", nil
		}
		return "", nil
	}
	for i := 0; i < 2; i++ {
		if err := r.Uninstall(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	if r.exists(aliasFile) || r.exists("/usr/local/bin/frp-init") {
		t.Fatal("managed alias file or executable remains")
	}
	for _, path := range aliasStartupFiles {
		body, err := os.ReadFile(r.path(path))
		if err != nil {
			t.Fatal(err)
		}
		if string(body) != "# system startup\n# administrator setting\n" {
			t.Fatalf("%s lost administrator content: %q", path, body)
		}
	}
}

func TestUninstallAliasFailureKeepsExecutableForRetry(t *testing.T) {
	r := testRunner(t)
	if err := r.ensureGlobalAlias(); err != nil {
		t.Fatal(err)
	}
	mustWrite(t, r, "/usr/local/bin/frp-init", "binary")
	r.Command = func(_ context.Context, _ string, name string, args ...string) (string, error) {
		if name == "systemctl" && len(args) > 0 && args[0] == "show" {
			return "inactive", nil
		}
		return "", nil
	}
	primary := errors.New("cannot replace global profile")
	r.RenameFile = func(from, to string) error {
		if to == r.path("/etc/profile") {
			return primary
		}
		return os.Rename(from, to)
	}
	if err := r.Uninstall(context.Background()); !errors.Is(err, primary) {
		t.Fatalf("alias cleanup error lost: %v", err)
	}
	if !r.exists("/usr/local/bin/frp-init") || !r.exists(aliasFile) {
		t.Fatal("failed cleanup removed executable or alias file")
	}
	r.RenameFile = nil
	if err := r.Uninstall(context.Background()); err != nil {
		t.Fatal(err)
	}
}

func TestUninstallRejectsModifiedAliasBlock(t *testing.T) {
	r := testRunner(t)
	if err := r.ensureGlobalAlias(); err != nil {
		t.Fatal(err)
	}
	profile := r.path("/etc/profile")
	before, err := os.ReadFile(profile)
	if err != nil {
		t.Fatal(err)
	}
	modified := strings.Replace(string(before), aliasEnd, "# administrator changed this block\n"+aliasEnd, 1)
	if err := r.write("/etc/profile", []byte(modified), 0644); err != nil {
		t.Fatal(err)
	}
	mustWrite(t, r, "/usr/local/bin/frp-init", "binary")
	r.Command = func(_ context.Context, _ string, name string, args ...string) (string, error) {
		if name == "systemctl" && len(args) > 0 && args[0] == "show" {
			return "inactive", nil
		}
		return "", nil
	}
	if err := r.Uninstall(context.Background()); err == nil {
		t.Fatal("modified startup block was silently removed")
	}
	after, err := os.ReadFile(profile)
	if err != nil {
		t.Fatal(err)
	}
	if string(after) != modified || !r.exists("/usr/local/bin/frp-init") || !r.exists(aliasFile) {
		t.Fatal("failed uninstall altered administrator changes or deleted retry files")
	}
}

func TestAliasBlockRequiresInteractiveShell(t *testing.T) {
	if !strings.Contains(aliasBlock, "case $- in\n  *i*)") {
		t.Fatal("alias block is not restricted to interactive shells")
	}
	if !strings.Contains(aliasBlock, ". "+aliasFile) {
		t.Fatal("alias block does not source the owned alias file")
	}
	if filepath.Base(aliasFile) != "frp-init-aliases.sh" {
		t.Fatal("unexpected alias file name")
	}
}
