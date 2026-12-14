package device

import (
	"os"
	"os/exec"
	"strings"
	"syscall"
	"testing"
)

func TestGlobalAliasPreservesStartupModeAndOwner(t *testing.T) {
	r := testRunner(t)
	for _, path := range aliasStartupFiles {
		actual := r.path(path)
		if err := os.Chmod(actual, 0640); err != nil {
			t.Fatal(err)
		}
		before, err := os.Stat(actual)
		if err != nil {
			t.Fatal(err)
		}
		if err := r.ensureGlobalAlias(); err != nil {
			t.Fatal(err)
		}
		after, err := os.Stat(actual)
		if err != nil {
			t.Fatal(err)
		}
		oldOwner := before.Sys().(*syscall.Stat_t)
		newOwner := after.Sys().(*syscall.Stat_t)
		if before.Mode().Perm() != after.Mode().Perm() || oldOwner.Uid != newOwner.Uid || oldOwner.Gid != newOwner.Gid {
			t.Fatalf("%s mode or owner changed: %v %d:%d -> %v %d:%d", path, before.Mode(), oldOwner.Uid, oldOwner.Gid, after.Mode(), newOwner.Uid, newOwner.Gid)
		}
	}
	if err := r.removeGlobalAliasHooks(); err != nil {
		t.Fatal(err)
	}
	for _, path := range aliasStartupFiles {
		info, err := os.Stat(r.path(path))
		if err != nil {
			t.Fatal(err)
		}
		if info.Mode().Perm() != 0640 {
			t.Fatalf("%s mode changed on removal: %o", path, info.Mode().Perm())
		}
	}
}

func TestAliasBlockLoadsOnlyInInteractiveBash(t *testing.T) {
	if _, err := exec.LookPath("bash"); err != nil {
		t.Skip("bash is not installed in this Linux test environment")
	}
	r := testRunner(t)
	if err := r.ensureGlobalAlias(); err != nil {
		t.Fatal(err)
	}
	for _, path := range aliasStartupFiles {
		body, err := os.ReadFile(r.path(path))
		if err != nil {
			t.Fatal(err)
		}
		// Substitute only the fixture path; the tested startup content is the
		// same managed block that is installed on the device.
		body = []byte(strings.ReplaceAll(string(body), aliasFile, r.path(aliasFile)))
		fixture := r.path(path + ".fixture")
		if err := os.WriteFile(fixture, body, 0600); err != nil {
			t.Fatal(err)
		}
		if out, err := exec.Command("bash", "-n", fixture).CombinedOutput(); err != nil {
			t.Fatalf("%s has invalid Bash syntax: %v: %s", path, err, out)
		}
		interactive := exec.Command("bash", "--noprofile", "--norc", "-ic", ". \""+fixture+"\"\nalias ll")
		out, err := interactive.CombinedOutput()
		if err != nil || !strings.Contains(string(out), aliasText[:len(aliasText)-1]) {
			t.Fatalf("%s did not load alias in interactive Bash: %v: %s", path, err, out)
		}
		nonInteractive := exec.Command("bash", "--noprofile", "--norc", "-c", ". \""+fixture+"\"\nalias ll")
		out, err = nonInteractive.CombinedOutput()
		if err == nil || strings.Contains(string(out), aliasText[:len(aliasText)-1]) {
			t.Fatalf("%s loaded alias in non-interactive Bash: %v: %s", path, err, out)
		}
	}
}
