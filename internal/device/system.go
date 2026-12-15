// Package device 的系统适配层封装文件、外部命令和可替换的测试依赖。
package device

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"syscall"
	"time"

	"frp-init/internal/config"
	"frp-init/internal/fileops"
)

// CommandFunc 执行外部命令；第二个参数是标准输入，返回命令输出或执行错误。
type CommandFunc func(context.Context, string, string, ...string) (string, error)

// Runner 汇集设备端命令所需的配置和系统依赖；可替换字段用于隔离测试环境。
type Runner struct {
	// Config 指定配置服务器及可选 CA。
	Config config.Config
	// Root 将设备绝对路径映射到临时 rootfs；正式运行时为根目录。
	Root string
	// Command 可替换系统命令执行器，留空时调用真实程序。
	Command CommandFunc
	// HTTPClient 可替换 HTTP 客户端，留空时按 Config 建立校验证书的客户端。
	HTTPClient HTTPDoer
	// MACAddress 可替换网卡地址发现逻辑。
	MACAddress func() (string, error)
	// Sleep 可替换重试等待，便于快速验证失败路径。
	Sleep func(context.Context, time.Duration) error
	// WriteFile/RemoveFile allow fault injection at durable state transitions.
	WriteFile  func(string, []byte, os.FileMode) error
	RemoveFile func(string) error
	RenameFile func(string, string) error
}

// NewRunner 创建使用真实系统根目录的设备端运行器。
func NewRunner() *Runner { return &Runner{Root: "/"} }

// path 将固定的设备路径转换为当前 Runner 对应的实际路径。
func (r *Runner) path(name string) string {
	root := r.Root
	if root == "" {
		root = "/"
	}
	return filepath.Join(root, strings.TrimPrefix(name, "/"))
}

// command 在真实运行时执行系统程序，并在错误中保留命令输出以便排障。
func (r *Runner) command(ctx context.Context, input, name string, args ...string) (string, error) {
	if r.Command != nil {
		return r.Command(ctx, input, name, args...)
	}
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Stdin = strings.NewReader(input)
	out, err := cmd.CombinedOutput()
	if err != nil {
		return "", fmt.Errorf("%s failed: %w: %s", name, err, strings.TrimSpace(string(out)))
	}
	return strings.TrimSpace(string(out)), nil
}

// secretCommand 不向调用方传播命令输出或原始错误，避免密码出现在日志中。
func (r *Runner) secretCommand(ctx context.Context, input, name string, args ...string) error {
	if _, err := r.command(ctx, input, name, args...); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		var status interface{ ExitCode() int }
		if errors.As(err, &status) {
			return fmt.Errorf("%s failed with exit code %d (output suppressed)", name, status.ExitCode())
		}
		return fmt.Errorf("%s failed (output suppressed)", name)
	}
	return nil
}

// systemctl 统一调用 systemd 控制命令，避免各流程重复拼装参数。
func (r *Runner) systemctl(ctx context.Context, args ...string) error {
	_, err := r.command(ctx, "", "systemctl", args...)
	return err
}

// sleep 等待重试间隔；上下文取消时立即返回。
func (r *Runner) sleep(ctx context.Context, d time.Duration) error {
	if r.Sleep != nil {
		return r.Sleep(ctx, d)
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// writeAtomic 在同一目录写临时文件后重命名，避免配置文件被写到一半。
func writeAtomic(path string, data []byte, mode os.FileMode) error {
	return writeAtomicWithRename(path, data, mode, os.Rename)
}

func writeAtomicWithRename(path string, data []byte, mode os.FileMode, rename func(string, string) error) error {
	// 内容未变化时仍修正权限，但不扰动正在使用的文件。
	if info, err := os.Lstat(path); err == nil {
		if !info.Mode().IsRegular() {
			return fmt.Errorf("refusing non-regular file %s", path)
		}
		if current, readErr := os.ReadFile(path); readErr == nil && bytes.Equal(current, data) {
			return os.Chmod(path, mode)
		} else if readErr != nil {
			return readErr
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err := fileops.WriteTempAndRename(path, data, mode, ".frp-init-*", rename); err != nil {
		return err
	}
	return syncDir(filepath.Dir(path))
}

func syncDir(path string) error {
	if runtime.GOOS == "windows" {
		return nil
	}
	return fileops.SyncDir(path)
}

// write 使用 rootfs 路径映射进行原子写入。
func (r *Runner) write(path string, data []byte, mode os.FileMode) error {
	if r.WriteFile != nil {
		return r.WriteFile(r.path(path), data, mode)
	}
	if r.RenameFile != nil {
		return writeAtomicWithRename(r.path(path), data, mode, r.RenameFile)
	}
	return writeAtomic(r.path(path), data, mode)
}

func (r *Runner) remove(path string) error {
	if r.RemoveFile != nil {
		return r.RemoveFile(r.path(path))
	}
	err := os.Remove(r.path(path))
	if genuinelyMissing(err) {
		return nil
	}
	if err != nil {
		return err
	}
	return syncDir(filepath.Dir(r.path(path)))
}

func (r *Runner) present(path string) (bool, error) {
	_, err := os.Lstat(r.path(path))
	if err == nil {
		return true, nil
	}
	if genuinelyMissing(err) {
		return false, nil
	}
	return false, err
}

func genuinelyMissing(err error) bool {
	// On Linux ENOTDIR can be wrapped as os.ErrNotExist; unlike ENOENT it
	// indicates a corrupt path component and must not be treated as absence.
	if runtime.GOOS == "windows" {
		return errors.Is(err, os.ErrNotExist)
	}
	return errors.Is(err, syscall.ENOENT)
}

func (r *Runner) marker(path string) (bool, error) {
	info, err := os.Lstat(r.path(path))
	if genuinelyMissing(err) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if !info.Mode().IsRegular() {
		return false, fmt.Errorf("completion marker %s is not a regular file", path)
	}
	content, err := os.ReadFile(r.path(path))
	if err != nil {
		return false, err
	}
	if strings.TrimSpace(string(content)) != "done" {
		return false, fmt.Errorf("completion marker %s is invalid", path)
	}
	return true, nil
}

// exists 检查设备路径是否存在，主要用于一次性流程的完成标记。
func (r *Runner) exists(path string) bool {
	present, _ := r.present(path)
	return present
}

// Run 按子命令分派首启、刷新和卸载流程。
func (r *Runner) Run(ctx context.Context, mode string) (err error) {
	if mode == "watchdog" {
		return r.watchFRPC(ctx)
	}
	// systemd 定时任务和人工命令可能同时运行；所有状态变更必须串行。
	release, err := r.acquireLock(ctx)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, release()) }()
	switch mode {
	case "firstrun":
		return r.FirstRun(ctx)
	case "firstboot":
		return r.FirstBoot(ctx)
	case "refresh":
		return r.Refresh(ctx)
	case "uninstall":
		return r.Uninstall(ctx)
	default:
		return fmt.Errorf("unknown mode %q", mode)
	}
}

// Credentials 是首次运行生成并临时保存在本机的账号和主机名。
type Credentials struct {
	// Username 是可使用 sudo 的普通 SSH 用户名。
	Username string `json:"username"`
	// UserPassword 是普通用户密码，仅在首次配置请求中发送。
	UserPassword string `json:"userPassword"`
	// RootPassword 是 root 密码，但不允许通过 SSH 直接登录 root。
	RootPassword string `json:"rootPassword"`
	// Hostname 在设备重启和首启请求重试期间保持不变。
	Hostname string `json:"hostname"`
}

var credentialUserPattern = regexp.MustCompile(`^user_[a-z0-9]{5,10}$`)
var credentialPasswordPattern = regexp.MustCompile(`^[a-z0-9]{12,20}$`)
var credentialHostPattern = regexp.MustCompile(`^zcckj-([a-z0-9]{4}|[a-z0-9][a-z0-9-]{22}[a-z0-9])$`)

func (c Credentials) Validate() error {
	if !credentialUserPattern.MatchString(c.Username) || !credentialPasswordPattern.MatchString(c.UserPassword) || !credentialPasswordPattern.MatchString(c.RootPassword) || !credentialHostPattern.MatchString(c.Hostname) {
		return errors.New("invalid or incomplete credentials")
	}
	return nil
}

// randomChars 使用密码学安全随机源生成不含冒号的字符，兼容旧接口的凭证拼接格式。
func randomChars(n int) (string, error) {
	const alphabet = "abcdefghijklmnopqrstuvwxyz0123456789"
	b := make([]byte, n)
	for i := range b {
		x, err := rand.Int(rand.Reader, big.NewInt(int64(len(alphabet))))
		if err != nil {
			return "", err
		}
		b[i] = alphabet[x.Int64()]
	}
	return string(b), nil
}

// randomLength 在闭区间内随机选择账号后缀或密码长度。
func randomLength(min, max int) (int, error) {
	x, err := rand.Int(rand.Reader, big.NewInt(int64(max-min+1)))
	if err != nil {
		return 0, err
	}
	return min + int(x.Int64()), nil
}

// hostnameFromParts 将设备 MAC、毫秒时间戳及随机数混合为固定长度的主机名。
func hostnameFromParts(mac net.HardwareAddr, timestamp uint64, nonce [10]byte) string {
	var parts [24]byte
	copy(parts[:6], mac)
	binary.BigEndian.PutUint64(parts[6:14], timestamp)
	copy(parts[14:], nonce[:])
	digest := sha256.Sum256(parts[:])
	return "zcckj-" + strings.ToLower(base64.RawURLEncoding.EncodeToString(digest[:18]))
}

// newCredentials 生成随机用户、两组密码和带固定前缀的主机名。
func newCredentials(macAddress string) (Credentials, error) {
	var c Credentials
	mac, err := net.ParseMAC(macAddress)
	if err != nil || len(mac) != 6 || bytes.Equal(mac, []byte{0, 0, 0, 0, 0, 0}) {
		return c, fmt.Errorf("invalid 6-byte MAC address %q", macAddress)
	}
	userLen, err := randomLength(5, 10)
	if err != nil {
		return c, err
	}
	suffix, err := randomChars(userLen)
	if err != nil {
		return c, err
	}
	c.Username = "user_" + suffix
	for _, target := range []*string{&c.UserPassword, &c.RootPassword} {
		n, err := randomLength(12, 20)
		if err != nil {
			return c, err
		}
		*target, err = randomChars(n)
		if err != nil {
			return c, err
		}
	}
	timestamp := uint64(time.Now().UnixMilli())
	for {
		var nonce [10]byte
		if _, err := rand.Read(nonce[:]); err != nil {
			return c, err
		}
		host := hostnameFromParts(mac, timestamp, nonce)
		// DNS 主机名不允许下划线，标签首尾也不能是连字符。
		if !strings.Contains(host, "_") && host[6] != '-' && host[len(host)-1] != '-' {
			c.Hostname = host
			break
		}
	}
	return c, nil
}

// credentials 优先读取已有凭证，保证首次运行失败后的重试不会更换账号或密码。
func (r *Runner) credentials() (Credentials, error) {
	var c Credentials
	if info, err := os.Lstat(r.path(CredentialsPath)); err == nil {
		if !info.Mode().IsRegular() {
			return c, errors.New("credentials file is not regular")
		}
	} else if !genuinelyMissing(err) {
		return c, err
	}
	b, err := os.ReadFile(r.path(CredentialsPath))
	if err == nil {
		decoder := json.NewDecoder(bytes.NewReader(b))
		decoder.DisallowUnknownFields()
		if err = decoder.Decode(&c); err != nil {
			return c, err
		}
		var extra any
		if err = decoder.Decode(&extra); !errors.Is(err, io.EOF) {
			return c, errors.New("credentials contain trailing JSON data")
		}
		if err = c.Validate(); err != nil {
			return c, err
		}
		if err = os.Chmod(r.path(CredentialsPath), 0600); err != nil {
			return c, err
		}
		if err = os.Chmod(filepath.Dir(r.path(CredentialsPath)), 0700); err != nil {
			return c, err
		}
		return c, nil
	}
	if !genuinelyMissing(err) {
		return c, err
	}
	// 只有文件确实不存在时才生成新凭证；损坏文件必须显式报错。
	mac, err := r.macAddress()
	if err != nil {
		return c, err
	}
	c, err = newCredentials(mac)
	if err != nil {
		return c, err
	}
	b, err = json.Marshal(c)
	if err != nil {
		return c, err
	}
	if err = os.MkdirAll(filepath.Dir(r.path(CredentialsPath)), 0700); err != nil {
		return c, err
	}
	if err = os.Chmod(filepath.Dir(r.path(CredentialsPath)), 0700); err != nil {
		return c, err
	}
	if err = r.write(CredentialsPath, b, 0600); err != nil {
		return c, err
	}
	return c, nil
}

// readLimited 限制服务器响应体大小，避免异常响应耗尽设备内存。
func readLimited(reader io.Reader, max int64) ([]byte, error) {
	b, err := io.ReadAll(io.LimitReader(reader, max+1))
	if err != nil {
		return nil, err
	}
	if int64(len(b)) > max {
		return nil, errors.New("response too large")
	}
	return b, nil
}
