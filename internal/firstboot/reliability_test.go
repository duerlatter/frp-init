package firstboot

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func configServer(t *testing.T, r *Runner, body *string) *httptest.Server {
	t.Helper()
	s := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(*body)) }))
	r.HTTPClient, r.Config.ServerBaseURL = s.Client(), s.URL
	return s
}

func TestFirstBootRejectsMissingOrInvalidCredentials(t *testing.T) {
	for _, content := range []string{"", `{"username":"root","userPassword":"password","rootPassword":"password","hostname":"pi"}`} {
		r := testRunner(t)
		mustWrite(t, r, FirstRunMarker, "done")
		mustWrite(t, r, "/usr/local/bin/frpc", "binary")
		if content != "" {
			mustWrite(t, r, CredentialsPath, content)
		}
		if err := r.FirstBoot(context.Background()); err == nil {
			t.Fatalf("accepted credentials %q", content)
		}
		if r.exists(FirstBootMarker) {
			t.Fatal("completed with invalid credentials")
		}
	}
}

func TestFirstRunReconcilesMissingTimer(t *testing.T) {
	r := testRunner(t)
	if _, err := r.credentials(); err != nil {
		t.Fatal(err)
	}
	mustWrite(t, r, FirstRunMarker, "done")
	enabled := false
	r.Command = func(_ context.Context, _ string, name string, args ...string) (string, error) {
		if name == "systemctl" && strings.Join(args, " ") == "enable --now firstboot.timer" {
			enabled = true
		}
		return "", nil
	}
	if err := r.FirstRun(context.Background()); err != nil {
		t.Fatal(err)
	}
	if !enabled || !r.exists("/etc/systemd/system/firstboot.timer") {
		t.Fatal("timer not restored")
	}
}

func TestFirstRunDoesNotCreateUserWhenLookupFailsUnexpectedly(t *testing.T) {
	r := testRunner(t)
	mustWrite(t, r, "/usr/sbin/sshd", "binary")
	mustWrite(t, r, "/usr/bin/sudo", "binary")
	created := false
	r.Command = func(_ context.Context, _ string, name string, args ...string) (string, error) {
		if name == "id" {
			return "", errors.New("lookup I/O error")
		}
		if name == "useradd" {
			created = true
		}
		if name == "/usr/sbin/sshd" && len(args) == 1 && args[0] == "-T" {
			return "passwordauthentication yes\npermitrootlogin no\nclientaliveinterval 60\nclientalivecountmax 10\ntcpkeepalive yes", nil
		}
		return "", nil
	}
	if err := r.FirstRun(context.Background()); err == nil {
		t.Fatal("ignored lookup error")
	}
	if created {
		t.Fatal("created user after unexpected lookup error")
	}
}

func TestMarkerSymlinkIsNotCompletion(t *testing.T) {
	r := testRunner(t)
	if err := os.MkdirAll(filepath.Dir(r.path(FirstBootMarker)), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(r.path("/elsewhere"), r.path(FirstBootMarker)); err != nil {
		t.Skip(err)
	}
	if err := r.Refresh(context.Background()); err == nil {
		t.Fatal("symlink marker accepted")
	}
}

func TestInvalidMarkerIsNotCompletion(t *testing.T) {
	r := testRunner(t)
	mustWrite(t, r, FirstBootMarker, "not-done")
	if err := r.Refresh(context.Background()); err == nil {
		t.Fatal("invalid marker accepted")
	}
}

func TestMarkerIOErrorIsNotAbsence(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows maps ENOTDIR to path-not-found; target is Linux")
	}
	r := testRunner(t)
	if err := os.MkdirAll(filepath.Dir(r.path(FirstBootMarker)), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Dir(r.path(FirstBootMarker))); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Dir(r.path(FirstBootMarker)), []byte("not a directory"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := r.Refresh(context.Background()); err == nil {
		t.Fatal("marker I/O error treated as absence")
	}
}

func TestFetchRetryClassification(t *testing.T) {
	for _, tc := range []struct{ status, attempts int }{{400, 1}, {401, 1}, {404, 1}, {408, 3}, {429, 3}, {500, 3}, {503, 3}} {
		t.Run(http.StatusText(tc.status), func(t *testing.T) {
			r := testRunner(t)
			count := 0
			s := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { count++; w.WriteHeader(tc.status) }))
			defer s.Close()
			r.HTTPClient, r.Config.ServerBaseURL = s.Client(), s.URL
			if _, err := r.fetch(context.Background(), "/api/config/update", "mac", "host", "v", "", 3, time.Second); err == nil {
				t.Fatal("accepted failure")
			}
			if count != tc.attempts {
				t.Fatalf("got %d requests, want %d", count, tc.attempts)
			}
		})
	}
}

func TestFetchCancellationStopsRetries(t *testing.T) {
	r := testRunner(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	count := 0
	s := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { count++; w.WriteHeader(503); cancel() }))
	defer s.Close()
	r.HTTPClient, r.Config.ServerBaseURL = s.Client(), s.URL
	if _, err := r.fetch(ctx, "/api/config/update", "mac", "host", "v", "", 5, time.Second); !errors.Is(err, context.Canceled) {
		t.Fatalf("want canceled, got %v", err)
	}
	if count != 1 {
		t.Fatalf("requests after cancellation: %d", count)
	}
}

func refreshFixture(t *testing.T) (*Runner, *string, func()) {
	t.Helper()
	r := testRunner(t)
	mustWrite(t, r, FirstBootMarker, "done")
	mustWrite(t, r, FRPCConfigPath, sampleConfig)
	updated := strings.Replace(sampleConfig, "remotePort = 6000", "remotePort = 6001", 1)
	s := configServer(t, r, &updated)
	return r, &updated, s.Close
}

func TestRefreshRecoversCrashBeforeRestart(t *testing.T) {
	r, updated, closeServer := refreshFixture(t)
	defer closeServer()
	crash := true
	r.Command = func(_ context.Context, _ string, name string, args ...string) (string, error) {
		if name == "/usr/local/bin/frpc" {
			return "0.65.0", nil
		}
		if name == "systemctl" && len(args) > 0 && args[0] == "restart" && crash {
			crash = false
			panic("simulated power loss")
		}
		return "", nil
	}
	func() {
		defer func() {
			if recover() == nil {
				t.Error("expected simulated crash")
			}
		}()
		_ = r.Refresh(context.Background())
	}()
	if !r.exists(RefreshPendingPath) {
		t.Fatal("pending marker missing after crash")
	}
	requests := 0
	s := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests++
		current, _ := os.ReadFile(r.path(FRPCConfigPath))
		if string(current) != sampleConfig || r.exists(RefreshPendingPath) {
			t.Error("network request preceded recovery")
		}
		_, _ = w.Write([]byte(*updated))
	}))
	defer s.Close()
	r.HTTPClient, r.Config.ServerBaseURL = s.Client(), s.URL
	if err := r.Refresh(context.Background()); err != nil {
		t.Fatal(err)
	}
	if requests != 1 || r.exists(RefreshPendingPath) {
		t.Fatal("recovery did not finalize")
	}
}

func TestRefreshWriteRenameAndCleanupFailuresRemainRecoverable(t *testing.T) {
	for _, phase := range []string{"write", "rename", "remove"} {
		t.Run(phase, func(t *testing.T) {
			r, _, closeServer := refreshFixture(t)
			defer closeServer()
			injected := false
			switch phase {
			case "write":
				r.WriteFile = func(path string, data []byte, mode os.FileMode) error {
					if path == r.path(FRPCConfigPath) && !injected {
						injected = true
						return errors.New("write failure")
					}
					return writeAtomic(path, data, mode)
				}
			case "rename":
				r.RenameFile = func(from, to string) error {
					if to == r.path(FRPCConfigPath) && !injected {
						injected = true
						return errors.New("rename failure")
					}
					return os.Rename(from, to)
				}
			case "remove":
				r.RemoveFile = func(path string) error {
					if path == r.path(RefreshPendingPath) && !injected {
						injected = true
						return errors.New("remove failure")
					}
					err := os.Remove(path)
					if errors.Is(err, os.ErrNotExist) {
						return nil
					}
					return err
				}
			}
			if err := r.Refresh(context.Background()); err == nil || !injected {
				t.Fatal("fault was not observed")
			}
			if !r.exists(RefreshPendingPath) {
				t.Fatal("recovery marker lost")
			}
			if err := r.Refresh(context.Background()); err != nil {
				t.Fatal(err)
			}
			if r.exists(RefreshPendingPath) {
				t.Fatal("recovery marker remains")
			}
		})
	}
}

func TestRefreshRollbackFailurePreservesTransaction(t *testing.T) {
	r, _, closeServer := refreshFixture(t)
	defer closeServer()
	fails := 2
	r.Command = func(_ context.Context, _ string, name string, args ...string) (string, error) {
		if name == "/usr/local/bin/frpc" {
			return "0.65.0", nil
		}
		if name == "systemctl" && len(args) > 0 && args[0] == "restart" && fails > 0 {
			fails--
			return "", errors.New("restart failed")
		}
		return "", nil
	}
	if err := r.Refresh(context.Background()); err == nil {
		t.Fatal("expected failure")
	}
	if !r.exists(RefreshPendingPath) {
		t.Fatal("transaction lost after failed rollback")
	}
	if err := r.Refresh(context.Background()); err != nil {
		t.Fatal(err)
	}
}

func TestRefreshRejectsUnverifiablePendingState(t *testing.T) {
	r, _, closeServer := refreshFixture(t)
	defer closeServer()
	old := []byte(sampleConfig)
	state := []byte(`{"oldSHA256":"` + digest(old) + `","newSHA256":"` + digest([]byte("new")) + `"}`)
	if err := r.write(RefreshPendingPath, state, 0600); err != nil {
		t.Fatal(err)
	}
	if err := r.write(FRPCConfigPath+".bak", []byte("corrupt backup"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := r.Refresh(context.Background()); err == nil {
		t.Fatal("accepted corrupt backup")
	}
	if !r.exists(RefreshPendingPath) {
		t.Fatal("discarded recovery state")
	}
}

func TestUninstallRetainsSelfOnReloadFailure(t *testing.T) {
	r := testRunner(t)
	mustWrite(t, r, "/usr/local/bin/frp-init", "binary")
	r.Command = func(_ context.Context, _ string, name string, args ...string) (string, error) {
		if name == "systemctl" && len(args) > 0 {
			if args[0] == "show" {
				return "inactive", nil
			}
			if args[0] == "daemon-reload" {
				return "", errors.New("reload failed")
			}
		}
		return "", nil
	}
	if err := r.Uninstall(context.Background()); err == nil {
		t.Fatal("expected reload failure")
	}
	if !r.exists("/usr/local/bin/frp-init") {
		t.Fatal("self binary removed before reload")
	}
}

func TestUninstallRetainsSelfOnCleanupFailure(t *testing.T) {
	r := testRunner(t)
	mustWrite(t, r, "/usr/local/bin/frp-init", "binary")
	mustWrite(t, r, FRPCConfigPath, sampleConfig)
	r.Command = func(_ context.Context, _ string, name string, args ...string) (string, error) {
		if name == "systemctl" && len(args) > 0 && args[0] == "show" {
			return "inactive", nil
		}
		return "", nil
	}
	failed := false
	r.RemoveFile = func(path string) error {
		if path == r.path(FRPCConfigPath) && !failed {
			failed = true
			return errors.New("remove failed")
		}
		err := os.Remove(path)
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	if err := r.Uninstall(context.Background()); err == nil || !failed {
		t.Fatal("cleanup error was lost")
	}
	if !r.exists("/usr/local/bin/frp-init") {
		t.Fatal("self binary removed before cleanup")
	}
	if err := r.Uninstall(context.Background()); err != nil {
		t.Fatal(err)
	}
}
