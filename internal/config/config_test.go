package config

import (
	"os"
	"path/filepath"
	"testing"
)

func TestLoadConfigKeepsExistingJSONFormat(t *testing.T) {
	if Path != "/etc/frp-init/config.json" {
		t.Fatalf("config path changed: %q", Path)
	}
	path := filepath.Join(t.TempDir(), "config.json")
	if err := os.WriteFile(path, []byte("{\"serverBaseURL\":\"https://config.example.com/\",\"caCertFile\":\"/etc/frp-init/ca.pem\"}"), 0600); err != nil {
		t.Fatal(err)
	}
	got, err := LoadConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	if got.ServerBaseURL != "https://config.example.com" || got.CACertFile != "/etc/frp-init/ca.pem" {
		t.Fatalf("loaded config changed: %+v", got)
	}
}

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
