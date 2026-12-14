// Package firstboot 实现树莓派设备端的首次初始化、FRPC 配置获取和后续维护。
package firstboot

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"strconv"
	"strings"
)

const (
	// ConfigPath 是镜像注入的设备端配置文件路径。
	ConfigPath = "/etc/frp-init/config.json"
	// CredentialsPath 保存首次运行生成的临时明文凭证，首启完成后删除。
	CredentialsPath = "/var/lib/frp-init/credentials.json"
	// FirstRunMarker 标记本地账号、SSH 和定时器初始化已完成。
	FirstRunMarker = "/var/lib/frp-init/firstrun.done"
	// FirstBootMarker 标记 FRPC 配置和服务已成功启用。
	FirstBootMarker = "/etc/frp/.firstboot_done"
	// FRPCConfigPath 是 FRPC 实际读取的配置文件路径。
	FRPCConfigPath     = "/etc/frp/frpc.toml"
	RefreshPendingPath = "/etc/frp/.refresh_pending"
)

// Config 包含通用镜像预置的服务器连接参数，不包含设备凭证。
type Config struct {
	// ServerBaseURL 只接受 HTTPS 源地址，接口路径由客户端拼接。
	ServerBaseURL string `json:"serverBaseURL"`
	// CACertFile 可选，用于信任配置服务器使用的私有 CA。
	CACertFile string `json:"caCertFile,omitempty"`
}

// Validate 只接受有效 HTTPS origin；空查询/片段分隔符也必须拒绝，避免拼接接口路径时落入错误位置。
func (c Config) Validate() error {
	u, err := url.Parse(c.ServerBaseURL)
	if err != nil || u.Scheme != "https" || u.Hostname() == "" || strings.HasSuffix(u.Host, ":") || u.User != nil || strings.ContainsAny(c.ServerBaseURL, "?#") || (u.Path != "" && u.Path != "/") {
		return errors.New("serverBaseURL must be an HTTPS origin with a hostname, without path, query or credentials")
	}
	if port := u.Port(); port != "" {
		n, err := strconv.Atoi(port)
		if err != nil || n < 1 || n > 65535 {
			return errors.New("serverBaseURL has an invalid port")
		}
	}
	return nil
}

// LoadConfig 读取并校验镜像配置，同时统一去除服务器地址末尾的斜杠。
func LoadConfig(path string) (Config, error) {
	var c Config
	b, err := os.ReadFile(path)
	if err != nil {
		return c, err
	}
	if err = json.Unmarshal(b, &c); err != nil {
		return c, err
	}
	if err = c.Validate(); err != nil {
		return c, fmt.Errorf("invalid config: %w", err)
	}
	c.ServerBaseURL = strings.TrimRight(c.ServerBaseURL, "/")
	return c, nil
}
