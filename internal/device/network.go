// Package device 的网络适配层负责设备标识、HTTPS 请求和 FRPC TOML 校验。
package device

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/BurntSushi/toml"
)

// HTTPDoer 抽象 HTTP 发送能力，允许测试注入本地模拟配置服务器。
type HTTPDoer interface {
	Do(*http.Request) (*http.Response, error)
}

// versionPattern 从不同版本的 frpc -v 输出中提取数字版本号。
var versionPattern = regexp.MustCompile(`\d+\.\d+(?:\.\d+)?`)

var stableFRPCVersionPattern = regexp.MustCompile(`^(?:frpc version )?v?((0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*))(?:\+[0-9A-Za-z-]+(?:\.[0-9A-Za-z-]+)*)?$`)

// client 构造默认验证证书的 HTTP 客户端，并按需附加镜像预置的私有 CA。
func (r *Runner) client() (HTTPDoer, error) {
	if r.HTTPClient != nil {
		return r.HTTPClient, nil
	}
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.TLSClientConfig = &tls.Config{MinVersion: tls.VersionTLS12}
	if r.Config.CACertFile != "" {
		pool, err := x509.SystemCertPool()
		if err != nil {
			pool = x509.NewCertPool()
		}
		pem, err := os.ReadFile(r.path(r.Config.CACertFile))
		if err != nil {
			return nil, err
		}
		if !pool.AppendCertsFromPEM(pem) {
			return nil, errors.New("CA certificate file has no valid certificates")
		}
		transport.TLSClientConfig.RootCAs = pool
	}
	// 禁止自动重定向，避免首次请求中的 Authorization 头被转发到其他地址。
	return &http.Client{Timeout: 30 * time.Second, Transport: transport, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}, nil
}

// macAddress 优先使用 eth0，缺失时选取第一个非回环、非全零的网卡 MAC。
func (r *Runner) macAddress() (string, error) {
	if r.MACAddress != nil {
		return r.MACAddress()
	}
	interfaces, err := net.Interfaces()
	if err != nil {
		return "", err
	}
	for _, preferred := range []bool{true, false} {
		for _, iface := range interfaces {
			if (iface.Name == "eth0") != preferred || iface.Flags&net.FlagLoopback != 0 || len(iface.HardwareAddr) != 6 {
				continue
			}
			allZero := true
			for _, b := range iface.HardwareAddr {
				if b != 0 {
					allZero = false
					break
				}
			}
			if !allZero {
				return iface.HardwareAddr.String(), nil
			}
		}
	}
	return "", errors.New("no usable MAC address")
}

// version 调用注入镜像的 frpc，统一提取供配置接口使用的版本参数。
func (r *Runner) version(ctx context.Context) (string, error) {
	out, err := r.command(ctx, "", "/usr/local/bin/frpc", "-v")
	if err != nil {
		return "", err
	}
	v := versionPattern.FindString(out)
	if v == "" {
		return "", fmt.Errorf("unrecognized frpc version output %q", out)
	}
	return v, nil
}

// New installations require metricsServer support. Keep the legacy version
// extraction on refresh so a previously provisioned device can still update.
func (r *Runner) requireMetricsFRPC(ctx context.Context) (string, error) {
	out, err := r.command(ctx, "", "/usr/local/bin/frpc", "-v")
	if err != nil {
		return "", fmt.Errorf("check FRPC version: %w", err)
	}
	return metricsFRPCVersion(out)
}

func metricsFRPCVersion(out string) (string, error) {
	match := stableFRPCVersionPattern.FindStringSubmatch(strings.TrimSpace(out))
	incompatible := errors.New("new images require a stable FRPC v0.72.0 or later; replace the FRPC binary and retry")
	if match == nil {
		return "", incompatible
	}
	var parts [3]uint64
	for i := range parts {
		value, err := strconv.ParseUint(match[i+2], 10, 64)
		if err != nil {
			return "", incompatible
		}
		parts[i] = value
	}
	if parts[0] == 0 && parts[1] < 72 {
		return "", incompatible
	}
	return match[1], nil
}

// validFRPCConfig 要求响应是可解析的 TOML，且至少包含一个 [[proxies]] 项。
func validFRPCConfig(data []byte) error {
	if len(data) == 0 {
		return errors.New("empty FRPC config")
	}
	var doc struct {
		Proxies []map[string]any `toml:"proxies"`
	}
	if _, err := toml.Decode(string(data), &doc); err != nil {
		// Parser diagnostics can include literals from the server's credential-bearing TOML.
		return errors.New("invalid FRPC TOML (details suppressed)")
	}
	if len(doc.Proxies) == 0 {
		return errors.New("FRPC config has no [[proxies]] entries")
	}
	return nil
}

// fetch 以旧版接口协议 POST 配置；仅首次请求携带由三段凭证构成的 Basic 头。
// 每次响应都受大小限制并经过 TOML 校验，失败时按调用方指定的次数和间隔重试。
func (r *Runner) fetch(ctx context.Context, endpoint, mac, hostname, version, authorization string, attempts int, delay time.Duration) ([]byte, error) {
	// 即使调用方绕过 LoadConfig，也不能将首次凭证发送到非 HTTPS 地址。
	if err := r.Config.Validate(); err != nil {
		return nil, fmt.Errorf("invalid config server: %w", err)
	}
	client, err := r.client()
	if err != nil {
		return nil, err
	}
	query := url.Values{"mac": {mac}, "hostname": {hostname}, "version": {version}}
	address := strings.TrimRight(r.Config.ServerBaseURL, "/") + endpoint + "?" + query.Encode()
	var lastErr error
	for i := 0; i < attempts; i++ {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if i > 0 {
			if err := r.sleep(ctx, delay); err != nil {
				return nil, err
			}
		}
		request, err := http.NewRequestWithContext(ctx, http.MethodPost, address, nil)
		if err != nil {
			return nil, err
		}
		if authorization != "" {
			request.Header.Set("Authorization", "Basic "+base64.StdEncoding.EncodeToString([]byte(authorization)))
		}
		response, err := client.Do(request)
		if err != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			lastErr = err
			slog.Warn("FRPC config request failed", "endpoint", endpoint, "attempt", i+1, "error", err)
			continue
		}
		// 不记录响应正文；即使服务端返回错误，也关闭并限制读取量。
		body, readErr := readLimited(response.Body, maxFRPCConfigBytes)
		closeErr := response.Body.Close()
		if response.StatusCode < 200 || response.StatusCode >= 300 {
			lastErr = fmt.Errorf("server returned HTTP %d", response.StatusCode)
			if response.StatusCode != http.StatusRequestTimeout && response.StatusCode != http.StatusTooManyRequests && response.StatusCode < 500 {
				return nil, fmt.Errorf("fetch %s rejected on attempt %d: %w", endpoint, i+1, lastErr)
			}
			slog.Warn("FRPC config server unavailable", "endpoint", endpoint, "attempt", i+1, "status", response.StatusCode)
			continue
		}
		if readErr != nil {
			lastErr = readErr
			continue
		}
		if closeErr != nil {
			lastErr = closeErr
			continue
		}
		if err = validFRPCConfig(body); err != nil {
			lastErr = err
			slog.Warn("FRPC config response invalid", "endpoint", endpoint, "attempt", i+1, "error", err)
			continue
		}
		return body, nil
	}
	return nil, fmt.Errorf("fetch %s failed after %d attempts: %w", endpoint, attempts, lastErr)
}
