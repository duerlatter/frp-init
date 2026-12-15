package device

import (
	"context"
	"errors"
	"io"
	"math"
	"mime"
	"net"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/BurntSushi/toml"
)

const maxFRPCConfigBytes = 1024 * 1024

type watchdogProbe struct {
	endpoint string
	user     string
	password string
}

// A nil probe without an issue means the listener was intentionally left off.
func parseWatchdogProbe(data []byte) (*watchdogProbe, string) {
	var doc map[string]any
	if _, err := toml.Decode(string(data), &doc); err != nil {
		return nil, "invalid FRPC TOML"
	}
	// Reject aliases that FRPC's decoder could interpret as a second value.
	for key := range doc {
		if key != "metricsServer" && strings.EqualFold(key, "metricsServer") {
			return nil, "use the exact metricsServer key"
		}
	}
	block, present := doc["metricsServer"]
	if !present {
		return nil, ""
	}
	metrics, ok := block.(map[string]any)
	if !ok {
		return nil, "metricsServer must be a TOML table"
	}
	for key := range metrics {
		// Prefer the actual field names to guessing how the upstream decoder
		// handles duplicate aliases or future listener/auth options.
		switch key {
		case "port", "addr", "user", "password", "pprofEnable", "tls":
		default:
			return nil, "metricsServer has unsupported or noncanonical fields"
		}
	}
	rawPort, present := metrics["port"]
	if !present {
		return nil, ""
	}
	port, ok := rawPort.(int64)
	if !ok || port < 0 || port > 65535 {
		return nil, "metricsServer.port must be an integer between 0 and 65535"
	}
	if port == 0 {
		return nil, ""
	}
	if addr, set := metrics["addr"]; set && addr != "127.0.0.1" {
		return nil, "metricsServer.addr must be 127.0.0.1 or omitted"
	}
	if _, set := metrics["tls"]; set {
		return nil, "watchdog supports local HTTP only; metricsServer.tls is set"
	}
	if pprof, set := metrics["pprofEnable"]; set && pprof != false {
		return nil, "metricsServer.pprofEnable must be false or omitted"
	}
	user, userOK := watchdogCredential(metrics, "user")
	pass, passOK := watchdogCredential(metrics, "password")
	if !userOK || !passOK || (user == "") != (pass == "") || strings.Contains(user, ":") {
		return nil, "metricsServer requires both literal Basic Auth fields or neither"
	}
	return &watchdogProbe{
		endpoint: "http://127.0.0.1:" + strconv.FormatInt(port, 10) + "/metrics",
		user:     user, password: pass,
	}, ""
}

func watchdogCredential(metrics map[string]any, field string) (string, bool) {
	raw, present := metrics[field]
	if !present {
		return "", true
	}
	value, ok := raw.(string)
	return value, ok && (value == "" || strings.TrimSpace(value) != "") && !strings.Contains(value, "{{")
}

// readWatchdogProbe reads the same config FRPC uses without altering or logging it.
func (r *Runner) readWatchdogProbe() (probe *watchdogProbe, hash, issue string, err error) {
	path := r.path(FRPCConfigPath)
	info, err := os.Lstat(path)
	if genuinelyMissing(err) {
		return nil, "", "", nil
	}
	if err != nil {
		return nil, "", "", err
	}
	if !info.Mode().IsRegular() {
		return nil, "", "", errors.New("FRPC config is not a regular file")
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, "", "", err
	}
	data, err := readLimited(f, maxFRPCConfigBytes)
	if err = errors.Join(err, f.Close()); err != nil {
		return nil, "", "", err
	}
	probe, issue = parseWatchdogProbe(data)
	return probe, digest(data), issue, nil
}

type probeResult uint8

const (
	probeHealthy probeResult = iota
	probeUnresponsive
	probeMismatch
)

func newWatchdogHTTPClient() *http.Client {
	return &http.Client{
		Timeout: 3 * time.Second,
		Transport: &http.Transport{
			// No proxy or connection reuse: each probe targets only this local FRPC listener.
			DisableKeepAlives:      true,
			DisableCompression:     true,
			MaxResponseHeaderBytes: 16 * 1024,
		},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
}

func probeFRPC(ctx context.Context, client *http.Client, cfg watchdogProbe) probeResult {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, cfg.endpoint, nil)
	if err != nil {
		return probeMismatch
	}
	if cfg.user != "" {
		req.SetBasicAuth(cfg.user, cfg.password)
	}
	resp, err := client.Do(req)
	if err != nil {
		if isNetworkProbeFailure(err) || errors.Is(err, io.EOF) {
			return probeUnresponsive
		}
		return probeMismatch
	}
	if resp.StatusCode != http.StatusOK {
		_ = resp.Body.Close() // HTTP status already determines the outcome; never read its error body.
		return probeMismatch
	}
	mediaType, _, err := mime.ParseMediaType(resp.Header.Get("Content-Type"))
	if err != nil || mediaType != "text/plain" {
		_ = resp.Body.Close()
		return probeMismatch
	}
	body, err := readLimited(resp.Body, maxFRPCConfigBytes)
	closeErr := resp.Body.Close()
	if isNetworkProbeFailure(err) {
		return probeUnresponsive
	}
	if err != nil || closeErr != nil {
		return probeMismatch
	}
	if hasFRPCRuntimeSample(string(body)) {
		return probeHealthy
	}
	return probeMismatch
}

// v0.72+ exposes Go runtime metrics even when no FRPS connection is established.
func hasFRPCRuntimeSample(text string) bool {
	for text != "" {
		var line string
		line, text, _ = strings.Cut(text, "\n")
		if !strings.HasPrefix(line, "go_goroutines ") && !strings.HasPrefix(line, "go_goroutines\t") {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) != 2 {
			return false
		}
		count, err := strconv.ParseFloat(fields[1], 64)
		return err == nil && !math.IsInf(count, 0) && count >= 0 && math.Trunc(count) == count
	}
	return false
}

func isNetworkProbeFailure(err error) bool {
	var op *net.OpError
	var timeout interface{ Timeout() bool }
	return errors.Is(err, context.DeadlineExceeded) || errors.As(err, &op) ||
		(errors.As(err, &timeout) && timeout.Timeout())
}
