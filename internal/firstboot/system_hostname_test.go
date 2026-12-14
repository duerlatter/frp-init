package firstboot

import (
	"errors"
	"net"
	"os"
	"regexp"
	"testing"
)

func TestNewCredentialsHostname(t *testing.T) {
	c, err := newCredentials("aa:bb:cc:dd:ee:ff")
	if err != nil {
		t.Fatal(err)
	}
	if err := c.Validate(); err != nil {
		t.Fatal(err)
	}
	if !regexp.MustCompile(`^zcckj-[a-z0-9][a-z0-9-]{22}[a-z0-9]$`).MatchString(c.Hostname) {
		t.Fatalf("invalid hostname %q", c.Hostname)
	}
}

func TestHostnameIncludesMACAndTimestamp(t *testing.T) {
	macA, _ := net.ParseMAC("aa:bb:cc:dd:ee:ff")
	macB, _ := net.ParseMAC("aa:bb:cc:dd:ee:fe")
	var nonce [10]byte
	host := hostnameFromParts(macA, 1797200000000, nonce)
	if host == hostnameFromParts(macB, 1797200000000, nonce) {
		t.Fatal("MAC did not affect hostname")
	}
	if host == hostnameFromParts(macA, 1797200000001, nonce) {
		t.Fatal("timestamp did not affect hostname")
	}
	nonce[0] = 1
	if host == hostnameFromParts(macA, 1797200000000, nonce) {
		t.Fatal("random value did not affect hostname")
	}
}

func TestCredentialsRequireMACOnlyWhenNew(t *testing.T) {
	r := testRunner(t)
	r.MACAddress = func() (string, error) { return "", errors.New("no network interface") }
	if _, err := r.credentials(); err == nil {
		t.Fatal("new credentials created without MAC")
	}
	if r.exists(CredentialsPath) {
		t.Fatal("credentials file written without MAC")
	}

	legacy := `{"username":"user_abcde","userPassword":"abcdefghijkl","rootPassword":"mnopqrstuvwx","hostname":"zcckj-ab12"}`
	mustWrite(t, r, CredentialsPath, legacy)
	c, err := r.credentials()
	if err != nil {
		t.Fatal(err)
	}
	if c.Hostname != "zcckj-ab12" {
		t.Fatalf("legacy hostname changed to %q", c.Hostname)
	}
	if _, err := os.Stat(r.path(CredentialsPath)); err != nil {
		t.Fatal(err)
	}
}

func TestNewCredentialsRejectsInvalidMAC(t *testing.T) {
	for _, mac := range []string{"", "invalid", "aa:bb:cc:dd:ee:ff:00:11", "00:00:00:00:00:00"} {
		if _, err := newCredentials(mac); err == nil {
			t.Errorf("accepted invalid MAC %q", mac)
		}
	}
}
