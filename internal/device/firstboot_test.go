// 本文件以临时 rootfs、模拟系统命令和本地 HTTPS 服务验证首启流程。
package device

import (
	"context"
	"encoding/base64"
	"encoding/pem"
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

// sampleConfig 是满足旧接口要求的最小 FRPC TOML 测试配置。
const sampleConfig = "serverAddr = \"example.com\"\nserverPort = 7000\n[[proxies]]\nname = \"ssh\"\ntype = \"tcp\"\nlocalIP = \"127.0.0.1\"\nlocalPort = 22\nremotePort = 6000\n"

type missingUserError struct{}

func (missingUserError) Error() string { return "user does not exist" }
func (missingUserError) ExitCode() int { return 1 }

// testRunner 将所有设备路径映射到临时目录，并替换外部依赖。
func testRunner(t *testing.T) *Runner {
	t.Helper()
	r := NewRunner()
	r.Root = t.TempDir()
	for _, path := range aliasStartupFiles {
		if err := r.write(path, []byte("# system startup\n"), 0644); err != nil {
			t.Fatal(err)
		}
	}
	r.MACAddress = func() (string, error) { return "aa:bb:cc:dd:ee:ff", nil }
	r.Sleep = func(context.Context, time.Duration) error { return nil }
	r.Command = func(_ context.Context, _ string, name string, args ...string) (string, error) {
		if name == "/usr/local/bin/frpc" {
			return "frpc version 0.72.0", nil
		}
		if name == "systemctl" && len(args) == 4 && args[0] == "show" && args[3] == watchdogUnit {
			return disabledWatchdogProperties, nil
		}
		return "", nil
	}
	return r
}

// mustWrite 为测试准备模拟的设备文件，写入失败时立即终止测试。
func mustWrite(t *testing.T, r *Runner, path, body string) {
	t.Helper()
	if err := r.write(path, []byte(body), 0600); err != nil {
		t.Fatal(err)
	}
}

// TestFirstRunRetriesWithoutChangingCredentials 验证系统初始化失败后重试仍复用原凭证。
func TestFirstRunRetriesWithoutChangingCredentials(t *testing.T) {
	r := testRunner(t)
	mustWrite(t, r, "/etc/hosts", "127.0.0.1 localhost\n127.0.1.1 old\n")
	mustWrite(t, r, "/usr/sbin/sshd", "binary")
	mustWrite(t, r, "/usr/bin/sudo", "binary")
	fail := true
	r.Command = func(_ context.Context, input, name string, args ...string) (string, error) {
		if name == "id" {
			return "", missingUserError{}
		}
		if name == "/usr/sbin/sshd" && len(args) == 1 && args[0] == "-T" {
			return "passwordauthentication yes\npermitrootlogin no\nclientaliveinterval 60\nclientalivecountmax 10\ntcpkeepalive yes", nil
		}
		if name == "systemctl" && strings.Join(args, " ") == "enable --now firstboot.timer" && fail {
			fail = false
			return "", errors.New("temporary systemd failure")
		}
		if name == "chpasswd" && !strings.Contains(input, ":") {
			t.Error("password input missing")
		}
		return "", nil
	}
	if err := r.FirstRun(context.Background()); err == nil {
		t.Fatal("expected first attempt to fail")
	}
	first, err := os.ReadFile(r.path(CredentialsPath))
	if err != nil {
		t.Fatal(err)
	}
	if r.exists(FirstRunMarker) {
		t.Fatal("marker created before success")
	}
	if err = r.FirstRun(context.Background()); err != nil {
		t.Fatal(err)
	}
	second, err := os.ReadFile(r.path(CredentialsPath))
	if err != nil {
		t.Fatal(err)
	}
	if string(first) != string(second) {
		t.Fatal("credentials changed across retry")
	}
	if !r.exists(FirstRunMarker) || !r.exists("/etc/systemd/system/firstboot.timer") {
		t.Fatal("first-run setup incomplete")
	}
	timer, err := os.ReadFile(r.path("/etc/systemd/system/firstboot.timer"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(timer), "OnActiveSec=30s") || strings.Contains(string(timer), "OnBootSec=") {
		t.Fatal("firstboot timer must wait after activation so firstrun marker is already written")
	}
	c, _ := r.credentials()
	hosts, _ := os.ReadFile(r.path("/etc/hosts"))
	if !strings.Contains(string(hosts), "127.0.1.1\t"+c.Hostname) || strings.Contains(string(hosts), "old") {
		t.Fatalf("hosts not updated: %s", hosts)
	}
	ssh, _ := os.ReadFile(r.path("/etc/ssh/sshd_config.d/00-frp-init.conf"))
	if !strings.Contains(string(ssh), "PermitRootLogin no") {
		t.Fatal("root SSH login was not disabled")
	}
}

// TestFirstBootRetriesAndCleansCredentials 验证 HTTP 与 TOML 错误重试、旧协议请求及成功清理。
func TestFirstBootRetriesAndCleansCredentials(t *testing.T) {
	r := testRunner(t)
	mustWrite(t, r, FirstRunMarker, "done")
	mustWrite(t, r, "/usr/local/bin/frpc", "binary")
	c, err := r.credentials()
	if err != nil {
		t.Fatal(err)
	}
	attempts := 0
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		attempts++
		if req.URL.Path != "/api/config/init" || req.URL.Query().Get("mac") != "aa:bb:cc:dd:ee:ff" || req.URL.Query().Get("hostname") != c.Hostname || req.URL.Query().Get("version") != "0.72.0" {
			t.Errorf("unexpected request: %s", req.URL)
		}
		want := "Basic " + base64.StdEncoding.EncodeToString([]byte(c.Username+":"+c.UserPassword+":"+c.RootPassword))
		if req.Header.Get("Authorization") != want {
			t.Error("incorrect authorization")
		}
		if attempts == 1 {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		if attempts == 2 {
			_, _ = w.Write([]byte("not toml"))
			return
		}
		_, _ = w.Write([]byte(sampleConfig))
	}))
	defer server.Close()
	r.HTTPClient = server.Client()
	r.Config.ServerBaseURL = server.URL
	if err = r.FirstBoot(context.Background()); err != nil {
		t.Fatal(err)
	}
	if attempts != 3 {
		t.Fatalf("wanted 3 attempts, got %d", attempts)
	}
	if !r.exists(FirstBootMarker) || r.exists(CredentialsPath) {
		t.Fatal("marker or credential cleanup incorrect")
	}
	if !r.exists(watchdogUnitPath) || r.exists("/etc/systemd/system/multi-user.target.wants/"+watchdogUnit) {
		t.Fatal("firstboot without metrics must install the watchdog without enabling it")
	}
	if r.exists("/etc/systemd/system/firstboot.timer") {
		t.Fatal("firstboot timer remains")
	}
	info, err := os.Stat(r.path(FRPCConfigPath))
	if err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS != "windows" && info.Mode().Perm() != 0600 {
		t.Fatalf("FRPC config mode: %o", info.Mode().Perm())
	}
	if err = r.FirstBoot(context.Background()); err != nil {
		t.Fatal(err)
	}
	if attempts != 3 {
		t.Fatal("completed firstboot made another HTTP request")
	}
}

// TestFirstBootFailureKeepsCredentialsForTimerRetry 验证服务端始终返回 JSON 时不误标记完成。
func TestFirstBootFailureKeepsCredentialsForTimerRetry(t *testing.T) {
	r := testRunner(t)
	mustWrite(t, r, FirstRunMarker, "done")
	mustWrite(t, r, "/usr/local/bin/frpc", "binary")
	_, err := r.credentials()
	if err != nil {
		t.Fatal(err)
	}
	attempts := 0
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		attempts++
		_, _ = w.Write([]byte("{\"accepted\":true}"))
	}))
	defer server.Close()
	r.HTTPClient = server.Client()
	r.Config.ServerBaseURL = server.URL
	if err := r.FirstBoot(context.Background()); err == nil {
		t.Fatal("accepted JSON instead of TOML")
	}
	if attempts != 3 || r.exists(FirstBootMarker) || !r.exists(CredentialsPath) || r.exists("/etc/systemd/system/frpc.service") {
		t.Fatal("failed firstboot must remain retryable without installing FRPC")
	}
}

func TestMetricsFRPCVersion(t *testing.T) {
	for _, tc := range []struct{ raw, want string }{
		{"0.65.0", ""}, {"0.71.99", ""}, {"0.72", ""}, {"0.72.0-rc.1", ""},
		{"frpc version 0.73.0-dev", ""}, {"unknown version", ""}, {"build 0.72.0 extra", ""},
		{"0.72.0", "0.72.0"}, {"frpc version v0.72.13", "0.72.13"}, {"0.102.1", "0.102.1"}, {"1.0.0", "1.0.0"},
		{"0.72.0+build.1", "0.72.0"}, {"0.72.0-rc.1+build.1", ""},
	} {
		got, err := metricsFRPCVersion(tc.raw)
		if got != tc.want || (err == nil) != (tc.want != "") {
			t.Errorf("metricsFRPCVersion(%q) = %q, %v; want %q", tc.raw, got, err, tc.want)
		}
	}
}

func TestFirstBootRejectsOldFRPCBeforeRequest(t *testing.T) {
	r := testRunner(t)
	mustWrite(t, r, FirstRunMarker, "done")
	mustWrite(t, r, "/usr/local/bin/frpc", "old binary")
	if _, err := r.credentials(); err != nil {
		t.Fatal(err)
	}
	r.Command = func(_ context.Context, _ string, name string, args ...string) (string, error) {
		if name != "/usr/local/bin/frpc" || strings.Join(args, " ") != "-v" {
			t.Fatalf("unexpected command: %s %v", name, args)
		}
		return "0.71.99", nil
	}
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		t.Error("old FRPC reached the configuration server")
		w.WriteHeader(http.StatusForbidden)
	}))
	defer server.Close()
	r.Config.ServerBaseURL, r.HTTPClient = server.URL, server.Client()
	err := r.FirstBoot(context.Background())
	if err == nil || !strings.Contains(err.Error(), "v0.72.0") || !r.exists(CredentialsPath) ||
		r.exists(FirstBootMarker) || r.exists(FRPCConfigPath) || r.exists(watchdogUnitPath) {
		t.Fatalf("unexpected firstboot result for old FRPC: %v", err)
	}
}

// TestRefreshUnchangedAndRollback 验证配置未变化不重启，变更失败回滚后可再次更新。
func TestRefreshUnchangedAndRollback(t *testing.T) {
	r := testRunner(t)
	mustWrite(t, r, FirstBootMarker, "done")
	mustWrite(t, r, FRPCConfigPath, sampleConfig)
	updated := strings.Replace(sampleConfig, "remotePort = 6000", "remotePort = 6001", 1)
	body := sampleConfig
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.URL.Path != "/api/config/update" || req.Header.Get("Authorization") != "" {
			t.Error("incorrect update request")
		}
		_, _ = w.Write([]byte(body))
	}))
	defer server.Close()
	r.HTTPClient = server.Client()
	r.Config.ServerBaseURL = server.URL
	restarts := 0
	failRestart := true
	r.Command = func(_ context.Context, _ string, name string, args ...string) (string, error) {
		if name == "/usr/local/bin/frpc" {
			return "0.65.0", nil
		}
		if name == "systemctl" && len(args) > 0 && args[0] == "restart" {
			restarts++
			if failRestart {
				failRestart = false
				return "", errors.New("bad config")
			}
		}
		return "", nil
	}
	if err := r.Refresh(context.Background()); err != nil {
		t.Fatal(err)
	}
	if restarts != 0 {
		t.Fatal("unchanged config restarted FRPC")
	}
	body = updated
	if err := r.Refresh(context.Background()); err == nil {
		t.Fatal("expected failed new config")
	}
	stored, _ := os.ReadFile(r.path(FRPCConfigPath))
	if string(stored) != sampleConfig || restarts != 2 {
		t.Fatalf("rollback failed; restarts=%d", restarts)
	}
	if err := r.Refresh(context.Background()); err != nil {
		t.Fatal(err)
	}
	stored, _ = os.ReadFile(r.path(FRPCConfigPath))
	if string(stored) != updated || restarts != 3 {
		t.Fatal("updated config not installed")
	}
	backup, _ := os.ReadFile(r.path(FRPCConfigPath + ".bak"))
	if string(backup) != sampleConfig {
		t.Fatal("old config backup missing")
	}
}

// TestUninstallIsIdempotentAndLeavesUser 验证重复卸载只清理项目文件，不删除用户数据。
func TestUninstallIsIdempotentAndLeavesUser(t *testing.T) {
	r := testRunner(t)
	r.Command = func(_ context.Context, _ string, name string, args ...string) (string, error) {
		if name == "systemctl" && len(args) > 0 && args[0] == "show" {
			return "inactive", nil
		}
		return "", nil
	}
	mustWrite(t, r, FRPCConfigPath, sampleConfig)
	mustWrite(t, r, "/usr/local/bin/frp-init", "binary")
	mustWrite(t, r, "/etc/systemd/system/timers.target.wants/firstboot.timer", "link placeholder")
	mustWrite(t, r, "/etc/profile.d/frp-init-aliases.sh", "alias")
	mustWrite(t, r, "/home/user_example/keep", "user data")
	for i := 0; i < 2; i++ {
		if err := r.Uninstall(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	if r.exists(FRPCConfigPath) || r.exists("/usr/local/bin/frp-init") {
		t.Fatal("project files remain")
	}
	if r.exists("/etc/systemd/system/timers.target.wants/firstboot.timer") || r.exists("/etc/profile.d/frp-init-aliases.sh") {
		t.Fatal("project startup files remain")
	}
	if _, err := os.Stat(filepath.Join(r.Root, "home/user_example/keep")); err != nil {
		t.Fatal("user data removed")
	}
}

func TestUninstallDoesNotDeleteRunningBinary(t *testing.T) {
	r := testRunner(t)
	mustWrite(t, r, "/usr/local/bin/frpc", "binary")
	r.Command = func(_ context.Context, _ string, name string, args ...string) (string, error) {
		if name == "systemctl" && len(args) > 0 && args[0] == "show" {
			if strings.HasSuffix(strings.Join(args, " "), "frpc.service") {
				return "active", nil
			}
			return "inactive", nil
		}
		return "", errors.New("unit unavailable")
	}
	if err := r.Uninstall(context.Background()); err == nil {
		t.Fatal("expected error while FRPC remains active")
	}
	if !r.exists("/usr/local/bin/frpc") {
		t.Fatal("running FRPC binary removed")
	}
}

func TestUninstallKeepsFilesWhenSystemdCannotConfirmStop(t *testing.T) {
	r := testRunner(t)
	mustWrite(t, r, "/etc/systemd/system/frpc.service", "unit")
	mustWrite(t, r, "/usr/local/bin/frpc", "binary")
	r.Command = func(context.Context, string, string, ...string) (string, error) {
		return "", errors.New("systemd unavailable")
	}
	if err := r.Uninstall(context.Background()); err == nil {
		t.Fatal("expected systemd failure")
	}
	if !r.exists("/usr/local/bin/frpc") {
		t.Fatal("FRPC binary removed before stop could be confirmed")
	}
}

// TestFRPCConfigValidation 验证空响应、非 TOML 和缺少代理项均被拒绝。
func TestFRPCConfigValidation(t *testing.T) {
	for _, invalid := range []string{"", "hello", "[common]\nserverAddr = \"x\"", "[[proxies]]\ninvalid = "} {
		if validFRPCConfig([]byte(invalid)) == nil {
			t.Fatalf("accepted invalid config %q", invalid)
		}
	}
	if err := validFRPCConfig([]byte(sampleConfig)); err != nil {
		t.Fatal(err)
	}
}

// TestFetchVerifiesTLSAndAcceptsExplicitCA 验证默认拒绝不可信证书，显式配置 CA 后通过。
func TestFetchVerifiesTLSAndAcceptsExplicitCA(t *testing.T) {
	r := testRunner(t)
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(sampleConfig)) }))
	defer server.Close()
	r.HTTPClient = nil
	r.Config.ServerBaseURL = server.URL
	if _, err := r.fetch(context.Background(), "/api/config/update", "aa:bb:cc:dd:ee:ff", "pi", "0.65.0", "", 1, 0); err == nil {
		t.Fatal("accepted untrusted TLS certificate")
	}
	ca := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw})
	if err := r.write("/etc/frp-init/ca.pem", ca, 0644); err != nil {
		t.Fatal(err)
	}
	r.Config.CACertFile = "/etc/frp-init/ca.pem"
	if _, err := r.fetch(context.Background(), "/api/config/update", "aa:bb:cc:dd:ee:ff", "pi", "0.65.0", "", 1, 0); err != nil {
		t.Fatal(err)
	}
}
