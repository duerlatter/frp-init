package firstboot

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

func TestConfigRejectsInvalidOrigins(t *testing.T) {
	for _, address := range []string{"https://:443", "https://:65536", "https://example.com:65536", "https://example.com:0", "https://example.com:", "https://example.com?", "https://example.com#"} {
		if err := (Config{ServerBaseURL: address}).Validate(); err == nil {
			t.Errorf("accepted invalid server origin: %q", address)
		}
	}
}

func TestConfigAcceptsHTTPSOrigins(t *testing.T) {
	for _, address := range []string{"https://config.example.com", "https://config.example.com/", "https://[::1]:8443"} {
		if err := (Config{ServerBaseURL: address}).Validate(); err != nil {
			t.Errorf("rejected valid server origin %q: %v", address, err)
		}
	}
}

func TestFetchNeverSendsCredentialsOverHTTP(t *testing.T) {
	r := testRunner(t)
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests.Add(1)
		_, _ = w.Write([]byte(sampleConfig))
	}))
	defer server.Close()
	r.HTTPClient, r.Config.ServerBaseURL = server.Client(), server.URL
	if _, err := r.fetch(context.Background(), "/api/config/init", "mac", "host", "version", "user:password:root", 1, 0); err == nil {
		t.Fatal("accepted HTTP config server")
	}
	if requests.Load() != 0 {
		t.Fatal("credentials were sent before validating HTTPS origin")
	}
}

func TestFirstRunDoesNotExposePasswordOnChpasswdError(t *testing.T) {
	for _, tc := range []struct {
		name       string
		failedCall int
	}{{"user", 1}, {"root", 2}} {
		t.Run(tc.name, func(t *testing.T) {
			r := testRunner(t)
			mustWrite(t, r, "/etc/hosts", "127.0.0.1 localhost\n")
			mustWrite(t, r, "/usr/sbin/sshd", "binary")
			mustWrite(t, r, "/usr/bin/sudo", "binary")
			c, err := r.credentials()
			if err != nil {
				t.Fatal(err)
			}
			secret := c.UserPassword
			if tc.failedCall == 2 {
				secret = c.RootPassword
			}
			calls := 0
			r.Command = func(_ context.Context, _ string, name string, args ...string) (string, error) {
				if name == "chpasswd" {
					calls++
					if calls == tc.failedCall {
						return "", errors.New("failed with input " + secret)
					}
				}
				return "", nil
			}
			err = r.FirstRun(context.Background())
			if err == nil || calls != tc.failedCall {
				t.Fatalf("expected password update failure on call %d, got %v", tc.failedCall, err)
			}
			if strings.Contains(err.Error(), secret) {
				t.Fatalf("password leaked through error: %v", err)
			}
		})
	}
}

func TestSecretCommandPreservesCancellation(t *testing.T) {
	r := testRunner(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	r.Command = func(context.Context, string, string, ...string) (string, error) {
		return "", errors.New("secret error")
	}
	if err := r.secretCommand(ctx, "secret input", "chpasswd"); !errors.Is(err, context.Canceled) {
		t.Fatalf("wanted context cancellation, got %v", err)
	}
}

func TestFirstRunRetriesFailedSelfDisable(t *testing.T) {
	r := testRunner(t)
	mustWrite(t, r, FirstRunMarker, "done")
	if _, err := r.credentials(); err != nil {
		t.Fatal(err)
	}
	mustWrite(t, r, "/etc/systemd/system/frp-init-firstrun.service", "unit")
	r.Command = func(_ context.Context, _ string, name string, args ...string) (string, error) {
		if name == "systemctl" && strings.Join(args, " ") == "disable frp-init-firstrun.service" {
			return "", errors.New("disable failed")
		}
		return "", nil
	}
	if err := r.FirstRun(context.Background()); err == nil {
		t.Fatal("ignored failure to disable first-run service")
	}
}
