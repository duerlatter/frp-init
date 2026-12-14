package units

import (
	"strings"
	"testing"
)

func TestSystemdUnitsInvokeGoWithoutShellScripts(t *testing.T) {
	for _, unit := range []string{FirstRunUnit, FirstBootUnit, FRPCUnit, RefreshUnit} {
		for _, line := range strings.Split(unit, "\n") {
			if strings.HasPrefix(line, "ExecStart=") && (strings.Contains(line, "/bin/sh") || strings.Contains(line, ".sh")) {
				t.Fatalf("unit still depends on shell script: %s", line)
			}
		}
	}
	for _, command := range []string{"ExecStart=/usr/local/bin/frp-init firstrun", "ExecStart=/usr/local/bin/frp-init firstboot", "ExecStart=/usr/local/bin/frp-init refresh"} {
		if !strings.Contains(FirstRunUnit+FirstBootUnit+RefreshUnit, command) {
			t.Fatalf("missing Go command %s", command)
		}
	}
}

func TestSystemdRetryAndTimeoutContracts(t *testing.T) {
	for _, tc := range []struct {
		unit string
		want []string
	}{
		{FirstRunUnit, []string{"Restart=on-failure", "RestartSec=1min", "TimeoutStartSec=30min"}},
		{FirstBootUnit, []string{"TimeoutStartSec=10min"}},
		{FirstBootTimer, []string{"OnActiveSec=30s", "OnUnitInactiveSec=1min", "Unit=firstboot.service"}},
		{RefreshUnit, []string{"Restart=on-failure", "RestartSec=15min", "StartLimitIntervalSec=0", "TimeoutStartSec=10min"}},
	} {
		for _, want := range tc.want {
			if !strings.Contains(tc.unit, want) {
				t.Errorf("unit missing %s", want)
			}
		}
	}
}
