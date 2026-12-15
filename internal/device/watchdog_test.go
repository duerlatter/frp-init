package device

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"
)

const sampleProbe = `
[metricsServer]
addr = "127.0.0.1"
port = 7400
user = "watchdog-test"
password = "test-credential"
`

func TestWatchdogProbeConfiguration(t *testing.T) {
	for _, tc := range []struct {
		name string
		body string
		want bool
	}{
		{"local", sampleProbe, true},
		{"missing", "", false},
		{"implicit address", strings.ReplaceAll(sampleProbe, `addr = "127.0.0.1"`, ""), true},
		{"anonymous", "[metricsServer]\nport = 7400", true},
		{"dotted keys", "metricsServer.port = 7400", true},
		{"wildcard", strings.ReplaceAll(sampleProbe, "127.0.0.1", "0.0.0.0"), false},
		{"zero port", strings.ReplaceAll(sampleProbe, "7400", "0"), false},
		{"invalid port", strings.ReplaceAll(sampleProbe, "7400", "65536"), false},
		{"partial authentication", strings.ReplaceAll(sampleProbe, `"test-credential"`, `""`), false},
		{"template", strings.ReplaceAll(sampleProbe, "test-credential", "{{ .Envs.PASSWORD }}"), false},
		{"pprof", sampleProbe + "pprofEnable = true\n", false},
		{"TLS", sampleProbe + "[metricsServer.tls]\n", false},
		{"ambiguous addr", sampleProbe + "Addr = '0.0.0.0'\n", false},
		{"ambiguous metricsServer", sampleProbe + "[MetricsServer]\naddr = '0.0.0.0'\n", false},
		{"legacy webServer", strings.ReplaceAll(sampleProbe, "metricsServer", "webServer"), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg, _ := parseWatchdogProbe([]byte(tc.body))
			if got := cfg != nil; got != tc.want {
				t.Errorf("probe eligible = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestWatchdogProbeHTTP(t *testing.T) {
	for _, tc := range []struct {
		name, body string
		status     int
		want       probeResult
	}{
		{"runtime metrics", "# TYPE go_goroutines gauge\ngo_goroutines 23\n", http.StatusOK, probeHealthy},
		{"auth failure", "", http.StatusUnauthorized, probeMismatch},
		{"missing endpoint", "", http.StatusNotFound, probeMismatch},
		{"redirect", "", http.StatusFound, probeMismatch},
		{"invalid response", "<html>", http.StatusOK, probeMismatch},
		{"old admin response", `{}`, http.StatusOK, probeMismatch},
		{"not a runtime sample", "# go_goroutines 23\nother_gauge 23\n", http.StatusOK, probeMismatch},
		{"invalid sample", "go_goroutines NaN\n", http.StatusOK, probeMismatch},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("HTTP_PROXY", "http://127.0.0.1:1")
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				if req.Method != http.MethodGet || req.URL.Path != "/metrics" {
					t.Error("unexpected probe request or followed redirect")
				}
				user, pass, ok := req.BasicAuth()
				if !ok || user != "watchdog-test" || pass != "test-credential" {
					t.Error("unexpected probe authentication")
				}
				w.Header().Set("Location", "/must-not-follow")
				w.Header().Set("Content-Type", "text/plain; version=0.0.4")
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(tc.body))
			}))
			defer srv.Close()
			cfg, _ := parseWatchdogProbe([]byte(sampleProbe))
			cfg.endpoint = srv.URL + "/metrics"
			if got := probeFRPC(context.Background(), newWatchdogHTTPClient(), *cfg); got != tc.want {
				t.Fatalf("probe result = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestWatchdogProbeTimeoutAndClosedPort(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		w.Header().Set("Content-Type", "text/plain; version=0.0.4")
		w.WriteHeader(http.StatusOK)
		w.(http.Flusher).Flush()
		<-req.Context().Done()
	}))
	defer srv.Close()
	client := newWatchdogHTTPClient()
	client.Timeout = 100 * time.Millisecond
	cfg, _ := parseWatchdogProbe([]byte(sampleProbe))
	cfg.endpoint = srv.URL + "/metrics"
	if got := probeFRPC(context.Background(), client, *cfg); got != probeUnresponsive {
		t.Fatalf("read timeout = %v", got)
	}
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	cfg.endpoint = "http://" + listener.Addr().String() + "/metrics"
	if err = listener.Close(); err != nil {
		t.Fatal(err)
	}
	if got := probeFRPC(context.Background(), client, *cfg); got != probeUnresponsive {
		t.Fatalf("closed port = %v", got)
	}
}

func TestWatchdogAnonymousMetricsProbe(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.Header.Get("Authorization") != "" {
			t.Error("anonymous probe sent an authorization header")
		}
		w.Header().Set("Content-Type", "text/plain; version=0.0.4")
		_, _ = w.Write([]byte("go_goroutines 12\n"))
	}))
	defer srv.Close()
	cfg, _ := parseWatchdogProbe([]byte("[metricsServer]\nport = 7400\n"))
	cfg.endpoint = srv.URL + "/metrics"
	if got := probeFRPC(context.Background(), newWatchdogHTTPClient(), *cfg); got != probeHealthy {
		t.Fatalf("anonymous probe result = %v", got)
	}
}

const watchRunning = "LoadState=loaded\nActiveState=active\nSubState=running\nUnitFileState=enabled\nMainPID=42\nInvocationID=1234567890abcdef1234567890abcdef\n"
const watchInactive = "LoadState=loaded\nActiveState=inactive\nSubState=dead\nUnitFileState=enabled\nMainPID=0\nInvocationID=\n"

func TestWatchdogRecoveryPolicy(t *testing.T) {
	for _, tc := range []struct {
		name       string
		unit       string
		newUnit    string
		probes     []probeResult
		want       string
		hasPending bool
	}{
		{name: "start", unit: watchInactive, want: "start"},
		{name: "failed", unit: strings.ReplaceAll(strings.ReplaceAll(watchInactive, "inactive", "failed"), "dead", "failed"), want: "start"},
		{name: "disabled", unit: strings.ReplaceAll(watchInactive, "enabled", "disabled")},
		{name: "masked", unit: strings.ReplaceAll(watchInactive, "enabled", "masked")},
		{name: "auto-restart", unit: strings.ReplaceAll(watchRunning, "SubState=running", "SubState=auto-restart")},
		{name: "restart", unit: watchRunning, probes: []probeResult{probeUnresponsive, probeUnresponsive, probeUnresponsive}, want: "restart"},
		{name: "healthy in between", unit: watchRunning, probes: []probeResult{probeUnresponsive, probeHealthy, probeUnresponsive}},
		{name: "auth mismatch in between", unit: watchRunning, probes: []probeResult{probeUnresponsive, probeMismatch, probeUnresponsive}},
		{name: "identity changed before action", unit: watchRunning, probes: []probeResult{probeUnresponsive, probeUnresponsive, probeUnresponsive}, newUnit: strings.ReplaceAll(watchRunning, "42", "99")},
		{name: "pending refresh", unit: watchInactive, hasPending: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := testRunner(t)
			mustWrite(t, r, FirstBootMarker, "done")
			mustWrite(t, r, FRPCConfigPath, sampleProbe)
			if tc.hasPending {
				mustWrite(t, r, RefreshPendingPath, "pending")
			}
			var now = time.Unix(0, 0)
			var calls, probes int
			var actions []string
			r.Command = func(_ context.Context, _ string, _ string, args ...string) (string, error) {
				if args[0] == "show" {
					calls++
					if tc.newUnit != "" && calls == 5 {
						return tc.newUnit, nil
					}
					return tc.unit, nil
				}
				actions = append(actions, args[0])
				return "", nil
			}
			w := newWatchdog(r)
			w.probe = func(_ context.Context, _ watchdogProbe) probeResult {
				if probes >= len(tc.probes) {
					t.Fatal("probed during startup grace or ineligible state")
				}
				result := tc.probes[probes]
				probes++
				return result
			}
			for _, delay := range []time.Duration{0, time.Minute, 75 * time.Second, 90 * time.Second} {
				mustWrite(t, r, "/proc/uptime", strconv.FormatFloat((time.Hour+delay).Seconds(), 'f', 2, 64)+" 0.00\n")
				if err := w.checkLocked(context.Background(), now.Add(delay)); err != nil {
					t.Fatal(err)
				}
			}
			if got := strings.Join(actions, ","); got != tc.want || probes != len(tc.probes) {
				t.Fatalf("actions %q, probes %d; want %q, %d", got, probes, tc.want, len(tc.probes))
			}
		})
	}
}

func TestWatchdogStandbyAndPersistentCooldown(t *testing.T) {
	r := testRunner(t)
	mustWrite(t, r, FRPCConfigPath, "serverAddr = 'example.invalid'\n")
	var starts int
	r.Command = func(_ context.Context, _ string, _ string, args ...string) (string, error) {
		if args[0] == "show" {
			return watchInactive, nil
		}
		starts++
		return "", errors.New("job failed")
	}
	ctx := context.Background()
	w := newWatchdog(r)
	mustWrite(t, r, "/proc/uptime", "1000.00 0.00\n")
	check := func(expectError bool) {
		t.Helper()
		if err := w.checkLocked(ctx, time.Now()); (err != nil) != expectError {
			t.Fatalf("unexpected check error: %v", err)
		}
	}
	check(false) // no firstboot marker
	mustWrite(t, r, FirstBootMarker, "done")
	check(false) // no approved local probe
	mustWrite(t, r, FRPCConfigPath, sampleProbe)
	check(true)
	w = newWatchdog(r) // even a failed job and a watchdog restart must retain the cooldown
	mustWrite(t, r, "/proc/uptime", "1299.99 0.00\n")
	check(false)
	mustWrite(t, r, "/proc/uptime", "1300.01 0.00\n")
	check(true)
	if starts != 2 {
		t.Fatalf("start attempts = %d, want 2", starts)
	}
}

func TestWatchdogNewFirstBootInstallCanRetry(t *testing.T) {
	r := testRunner(t)
	mustWrite(t, r, FirstRunMarker, "done")
	mustWrite(t, r, "/usr/local/bin/frpc", "binary")
	if _, err := r.credentials(); err != nil {
		t.Fatal(err)
	}
	original := sampleConfig + sampleProbe
	s := configServer(t, r, &original)
	defer s.Close()
	var tries int
	properties := disabledWatchdogProperties
	r.Command = func(_ context.Context, _ string, name string, args ...string) (string, error) {
		if name == "/usr/local/bin/frpc" {
			return "0.72.0", nil
		}
		if args[0] == "show" && args[len(args)-1] == watchdogUnit {
			return properties, nil
		}
		if strings.Join(args, " ") == "enable --now "+watchdogUnit {
			tries++
			if !r.exists(watchdogUnitPath) || r.exists(FirstBootMarker) {
				t.Fatal("must install and enable the watchdog before recording completion")
			}
			if tries == 1 {
				return "", errors.New("transient systemd failure")
			}
			properties = healthyUnitProperties
		}
		return "", nil
	}
	ctx := context.Background()
	if err := r.FirstBoot(ctx); err == nil || r.exists(FirstBootMarker) || !r.exists(CredentialsPath) {
		t.Fatal("failed watchdog setup must remain retryable with original credentials")
	}
	if err := r.FirstBoot(ctx); err != nil {
		t.Fatal(err)
	}
	config, err := os.ReadFile(r.path(FRPCConfigPath))
	if err != nil || string(config) != original || !r.exists(FirstBootMarker) || r.exists(CredentialsPath) {
		t.Fatal("firstboot did not preserve original FRPC TOML and complete cleanup")
	}
}

func TestWatchdogNotInstalledOnCompletedDevices(t *testing.T) {
	r, _, closeServer := refreshFixture(t)
	defer closeServer()
	if err := r.FirstBoot(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := r.Refresh(context.Background()); err != nil {
		t.Fatal(err)
	}
	if r.exists(watchdogUnitPath) {
		t.Fatal("completed firstboot or refresh installed the watchdog on an old device")
	}
}

func TestWatchdogBeginsProbingAfterRefresh(t *testing.T) {
	r := testRunner(t)
	mustWrite(t, r, FirstBootMarker, "done")
	mustWrite(t, r, FRPCConfigPath, sampleConfig)
	mustWrite(t, r, watchdogUnitPath, "managed")
	updated := sampleConfig + sampleProbe
	s := configServer(t, r, &updated)
	defer s.Close()
	enabled := false
	r.Command = func(_ context.Context, _ string, name string, args ...string) (string, error) {
		if name == "/usr/local/bin/frpc" {
			return "0.72.0", nil
		}
		if args[0] == "show" {
			if args[len(args)-1] == watchdogUnit {
				if enabled {
					return healthyUnitProperties, nil
				}
				return disabledWatchdogProperties, nil
			}
			return watchRunning, nil
		}
		if strings.Join(args, " ") == "enable --now "+watchdogUnit {
			if r.exists(RefreshPendingPath) {
				t.Fatal("watchdog was enabled before refresh committed")
			}
			enabled = true
		}
		return "", nil
	}
	w := newWatchdog(r)
	probes := 0
	w.probe = func(_ context.Context, cfg watchdogProbe) probeResult {
		if cfg.endpoint != "http://127.0.0.1:7400/metrics" {
			t.Fatal("watchdog did not use the refreshed probe settings")
		}
		probes++
		return probeHealthy
	}
	ctx := context.Background()
	now := time.Now()
	if err := w.checkLocked(ctx, now); err != nil || probes != 0 {
		t.Fatalf("expected standby before refresh: %v", err)
	}
	if err := r.Refresh(ctx); err != nil {
		t.Fatal(err)
	}
	if !enabled {
		t.Fatal("watchdog was not enabled by refresh")
	}
	for _, delay := range []time.Duration{time.Second, 60 * time.Second} {
		if err := w.checkLocked(ctx, now.Add(delay)); err != nil || probes != 0 {
			t.Fatalf("expected grace after refresh: %v", err)
		}
	}
	if err := w.checkLocked(ctx, now.Add(61*time.Second)); err != nil || probes != 1 {
		t.Fatalf("expected one probe after refresh and grace: %v", err)
	}
}

func TestWatchdogRefreshDisableCanRetryWithoutRestartingFRPC(t *testing.T) {
	for _, tc := range []struct{ name, next string }{
		{"removed", sampleConfig},
		{"zero port", sampleConfig + strings.ReplaceAll(sampleProbe, "7400", "0")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := testRunner(t)
			mustWrite(t, r, FirstBootMarker, "done")
			mustWrite(t, r, FRPCConfigPath, sampleConfig+sampleProbe)
			mustWrite(t, r, watchdogUnitPath, "managed")
			s := configServer(t, r, &tc.next)
			defer s.Close()
			properties := healthyUnitProperties
			var restarts, disables int
			r.Command = func(_ context.Context, _ string, name string, args ...string) (string, error) {
				if name == "/usr/local/bin/frpc" {
					return "0.72.0", nil
				}
				switch strings.Join(args, " ") {
				case "show --all --property=LoadState,ActiveState,UnitFileState " + watchdogUnit:
					return properties, nil
				case "restart frpc.service":
					restarts++
				case "disable --now " + watchdogUnit:
					disables++
					if r.exists(RefreshPendingPath) {
						t.Fatal("disable attempted against an uncommitted refresh")
					}
					if disables == 1 {
						return "", errors.New("temporary systemd failure")
					}
					properties = disabledWatchdogProperties
				}
				return "", nil
			}
			ctx := context.Background()
			if err := r.Refresh(ctx); err == nil || !strings.Contains(err.Error(), "disable FRPC watchdog") {
				t.Fatalf("expected retryable watchdog failure: %v", err)
			}
			data, err := os.ReadFile(r.path(FRPCConfigPath))
			if err != nil || string(data) != tc.next || r.exists(RefreshPendingPath) {
				t.Fatal("watchdog failure rolled back or left FRPC in a pending transaction")
			}
			for i := 0; i < 2; i++ {
				if err := r.Refresh(ctx); err != nil {
					t.Fatal(err)
				}
			}
			if restarts != 1 || disables != 2 || properties != disabledWatchdogProperties {
				t.Fatalf("restart attempts=%d, disable attempts=%d", restarts, disables)
			}
		})
	}
}

func TestWatchdogRefreshUsesOnlyConfirmedConfig(t *testing.T) {
	for _, tc := range []struct {
		name           string
		rollbackFails  bool
		removeFails    bool
		wantProperties string
	}{
		{"reconciles restored config", false, false, healthyUnitProperties},
		{"does not reconcile failed rollback", true, false, disabledWatchdogProperties},
		{"does not reconcile unconfirmed commit", false, true, disabledWatchdogProperties},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := testRunner(t)
			mustWrite(t, r, FirstBootMarker, "done")
			mustWrite(t, r, FRPCConfigPath, sampleConfig+sampleProbe)
			mustWrite(t, r, watchdogUnitPath, "managed")
			next := sampleConfig
			s := configServer(t, r, &next)
			defer s.Close()
			properties := disabledWatchdogProperties
			var restarts int
			r.Command = func(_ context.Context, _ string, name string, args ...string) (string, error) {
				if name == "/usr/local/bin/frpc" {
					return "0.72.0", nil
				}
				switch strings.Join(args, " ") {
				case "show --all --property=LoadState,ActiveState,UnitFileState " + watchdogUnit:
					if tc.wantProperties == disabledWatchdogProperties {
						t.Fatal("watchdog state checked without a confirmed configuration")
					}
					return properties, nil
				case "restart frpc.service":
					restarts++
					if !tc.removeFails && (restarts == 1 || tc.rollbackFails) {
						return "", errors.New("FRPC failed to restart")
					}
				case "enable --now " + watchdogUnit:
					if r.exists(RefreshPendingPath) {
						t.Fatal("watchdog was enabled while refresh remained pending")
					}
					properties = healthyUnitProperties
				}
				return "", nil
			}
			if tc.removeFails {
				r.RemoveFile = func(path string) error {
					if err := os.Remove(path); err != nil {
						return err
					}
					return errors.New("cannot confirm directory sync")
				}
			}
			if err := r.Refresh(context.Background()); err == nil || properties != tc.wantProperties {
				t.Fatalf("refresh=%v; unexpected watchdog state %s", err, properties)
			}
		})
	}
}

func TestUninstallStopsWatchdogBeforeFRPC(t *testing.T) {
	r := testRunner(t)
	mustWrite(t, r, watchdogUnitPath, "managed")
	mustWrite(t, r, watchdogLastRecovery, "10s")
	mustWrite(t, r, "/usr/local/bin/frp-init", "binary")
	running := true
	var stops []string
	r.Command = func(_ context.Context, _ string, _ string, args ...string) (string, error) {
		switch args[0] {
		case "disable":
			stops = append(stops, args[len(args)-1])
		case "show":
			if args[len(args)-1] == watchdogUnit && running {
				return "active", nil
			}
			return "inactive", nil
		}
		return "", nil
	}
	ctx := context.Background()
	if err := r.Uninstall(ctx); err == nil || strings.Join(stops, ",") != watchdogUnit ||
		!r.exists(watchdogUnitPath) || !r.exists("/usr/local/bin/frp-init") {
		t.Fatal("uninstall must not proceed when the watchdog remains running")
	}
	running = false
	stops = nil
	if err := r.Uninstall(ctx); err != nil {
		t.Fatal(err)
	}
	if len(stops) == 0 || stops[0] != watchdogUnit || r.exists(watchdogUnitPath) || r.exists(watchdogLastRecovery) {
		t.Fatal("uninstall must stop the watchdog first and remove its files after confirmation")
	}
}
