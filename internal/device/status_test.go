package device

import (
	"context"
	"errors"
	"os"
	"strings"
	"testing"
)

const healthyUnitProperties = "LoadState=loaded\nActiveState=active\nUnitFileState=enabled\n"
const disabledWatchdogProperties = "LoadState=loaded\nActiveState=inactive\nUnitFileState=disabled\n"

func TestStatusReportStringExactFormat(t *testing.T) {
	report := StatusReport{
		Hostname:       "zcckj-example",
		FirstRun:       "complete",
		FirstBoot:      "pending",
		RefreshPending: "none",
		FRPCService:    UnitStatus{LoadState: "loaded", ActiveState: "active", UnitFileState: "enabled"},
		RefreshTimer:   UnitStatus{LoadState: "loaded", ActiveState: "inactive", UnitFileState: "disabled"},
	}
	prefix := "hostname: zcckj-example\n" +
		"firstrun: complete\n" +
		"firstboot: pending\n" +
		"refresh_pending: none\n" +
		"frpc.service: load=loaded active=active unit_file=enabled\n" +
		"refresh_frpc_config.timer: load=loaded active=inactive unit_file=disabled\n" +
		"frpc-watchdog.service: not installed\n"
	for _, tc := range []struct {
		healthy bool
		overall string
	}{{false, "unhealthy"}, {true, "healthy"}} {
		report.Healthy = tc.healthy
		if got, want := report.String(), prefix+"overall: "+tc.overall+"\n"; got != want {
			t.Errorf("status format mismatch:\n got %q\nwant %q", got, want)
		}
	}
}

func TestStatusWatchdogStates(t *testing.T) {
	r := statusRunner(t)
	mustWrite(t, r, watchdogUnitPath, "managed")
	ctx := context.Background()
	watchdogState := disabledWatchdogProperties
	r.Command = func(_ context.Context, _ string, _ string, args ...string) (string, error) {
		if args[len(args)-1] == watchdogUnit {
			return watchdogState, nil
		}
		return healthyUnitProperties, nil
	}
	check := func(want string, healthy bool) {
		t.Helper()
		result, err := r.Status(ctx)
		if err != nil || result.Watchdog != want || result.Healthy != healthy {
			t.Fatalf("status = %+v, %v; want watchdog %q and healthy = %v", result, err, want, healthy)
		}
		if strings.Contains(result.String(), "test-credential") {
			t.Fatal("status leaked a probe credential")
		}
	}
	check("disabled", true)
	mustWrite(t, r, FRPCConfigPath, sampleProbe)
	check("abnormal", false)
	watchdogState = healthyUnitProperties
	check("running", true)
	watchdogState = "LoadState=loaded\nActiveState=failed\nUnitFileState=enabled\n"
	check("abnormal", false)
}

func statusRunner(t *testing.T) *Runner {
	t.Helper()
	r := testRunner(t)
	mustWrite(t, r, FirstRunMarker, "done")
	mustWrite(t, r, FirstBootMarker, "done")
	r.Command = func(_ context.Context, _ string, name string, args ...string) (string, error) {
		if name != "systemctl" || len(args) != 4 || args[0] != "show" || args[1] != "--all" || args[2] != "--property=LoadState,ActiveState,UnitFileState" || args[3] == "" {
			t.Errorf("unexpected status command: %s %v", name, args)
		}
		return healthyUnitProperties, nil
	}
	return r
}

func TestStatusHealthyWithoutConfigOrSideEffects(t *testing.T) {
	r := statusRunner(t)
	mustWrite(t, r, CredentialsPath, `{"userPassword":"secret-value"}`)
	status, err := r.Status(context.Background())
	if err != nil || !status.Healthy {
		t.Fatalf("expected healthy status, got %+v, %v", status, err)
	}
	output := status.String()
	for _, want := range []string{"firstrun: complete", "firstboot: complete", "refresh_pending: none", "frpc.service: load=loaded active=active unit_file=enabled", "refresh_frpc_config.timer: load=loaded active=active unit_file=enabled", "overall: healthy"} {
		if !strings.Contains(output, want) {
			t.Errorf("missing %q in status output: %s", want, output)
		}
	}
	if strings.Contains(output, "secret-value") {
		t.Fatal("status output leaked credentials")
	}
	if r.exists("/run/frp-init/lock") {
		t.Fatal("status created operation lock")
	}
	if _, err := os.Stat(r.path(CredentialsPath)); err != nil {
		t.Fatalf("status changed credentials file: %v", err)
	}
}

func TestStatusUnhealthyStates(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*testing.T, *Runner)
	}{
		{"firstrun pending", func(t *testing.T, r *Runner) {
			if err := os.Remove(r.path(FirstRunMarker)); err != nil {
				t.Fatal(err)
			}
		}},
		{"firstboot pending", func(t *testing.T, r *Runner) {
			if err := os.Remove(r.path(FirstBootMarker)); err != nil {
				t.Fatal(err)
			}
		}},
		{"refresh pending", func(t *testing.T, r *Runner) { t.Helper(); mustWrite(t, r, RefreshPendingPath, "pending") }},
		{"frpc inactive", func(t *testing.T, r *Runner) {
			r.Command = func(_ context.Context, _ string, _ string, args ...string) (string, error) {
				if args[len(args)-1] == "frpc.service" {
					return "LoadState=loaded\nActiveState=inactive\nUnitFileState=enabled\n", nil
				}
				return healthyUnitProperties, nil
			}
		}},
		{"frpc not found", func(t *testing.T, r *Runner) {
			r.Command = func(_ context.Context, _ string, _ string, args ...string) (string, error) {
				if args[len(args)-1] == "frpc.service" {
					return "LoadState=not-found\nActiveState=inactive\nUnitFileState=\n", nil
				}
				return healthyUnitProperties, nil
			}
		}},
		{"timer disabled", func(t *testing.T, r *Runner) {
			r.Command = func(_ context.Context, _ string, _ string, args ...string) (string, error) {
				if args[len(args)-1] == "refresh_frpc_config.timer" {
					return "LoadState=loaded\nActiveState=active\nUnitFileState=disabled\n", nil
				}
				return healthyUnitProperties, nil
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := statusRunner(t)
			tc.change(t, r)
			status, err := r.Status(context.Background())
			if err != nil || status.Healthy || !strings.Contains(status.String(), "overall: unhealthy") {
				t.Fatalf("expected reported unhealthy state, got %+v, %v", status, err)
			}
		})
	}
}

func TestStatusContinuesAfterInspectionErrors(t *testing.T) {
	r := statusRunner(t)
	mustWrite(t, r, FirstRunMarker, "broken")
	r.Command = func(_ context.Context, _ string, _ string, args ...string) (string, error) {
		if args[len(args)-1] == "frpc.service" {
			return "", errors.New("systemd unavailable")
		}
		return healthyUnitProperties, nil
	}
	status, err := r.Status(context.Background())
	if err == nil || status.Healthy {
		t.Fatalf("expected inspection errors, got %+v, %v", status, err)
	}
	output := status.String()
	for _, want := range []string{"firstrun: unknown", "firstboot: complete", "frpc.service: load=unknown", "refresh_frpc_config.timer: load=loaded", "overall: unhealthy"} {
		if !strings.Contains(output, want) {
			t.Errorf("missing %q in status output: %s", want, output)
		}
	}
}

func TestStatusRejectsIncompleteSystemdProperties(t *testing.T) {
	r := statusRunner(t)
	r.Command = func(_ context.Context, _ string, _ string, args ...string) (string, error) {
		if args[len(args)-1] == "frpc.service" {
			return "LoadState=loaded\n", nil
		}
		return healthyUnitProperties, nil
	}
	status, err := r.Status(context.Background())
	if err == nil || status.Healthy || status.RefreshTimer.ActiveState != "active" {
		t.Fatalf("incomplete properties were accepted or stopped further inspection: %+v, %v", status, err)
	}
}
