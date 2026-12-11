# 树莓派 FRPC 首启工具：从构建镜像到设备维护

`frp-init` 面向 **Raspberry Pi OS Lite arm64 + systemd**。Linux 宿主机先将 Go 程序和 FRPC 注入通用镜像；设备首次启动后，由 systemd 调用 Go 子命令完成账号、SSH、FRPC 配置和后续定时刷新。本项目不提供配置服务器，也不负责解析 `.img` 分区表、配置基础网络或创建预置管理账号。

**新镜像不生成、复制或执行首启/刷新/卸载 Shell 脚本。**`script/firstboot/firstrun.sh`、`firstboot.sh`、`firstboot_uninstall.sh` 仅保留作旧流程参考。Go 程序仍会写入 systemd 的 `.service`/`.timer` 声明文件；这些不是 Shell 脚本。

## 0. 部署前确认

以下安装命令针对 **Ubuntu 22.04.4 LTS 宿主机**，在 Bash 中以普通用户运行；镜像注入阶段需要 `sudo` 和可用的 loop/mount 能力。先安装本教程实际使用的工具，并检查发行版、权限和空闲 loop 设备：

```bash
set -euo pipefail
sudo apt-get update
sudo apt-get install -y build-essential ca-certificates curl coreutils file gzip mount tar util-linux xz-utils

. /etc/os-release
[[ "$ID" == ubuntu && "$VERSION_ID" == 22.04 ]]
printf '%s %s\n' "$ID" "$VERSION_ID"
sudo -v
sudo losetup -f                            # 应输出可用的 /dev/loopN
command -v curl file losetup lsblk mount mountpoint sha256sum tar xz
```

`go.mod` 的 `go 1.23.3` 是**最低工具链版本**，不要求精确安装 1.23.3。下面按宿主机的 `x86_64`/`aarch64` 架构选择 **Go 1.27.5** 官方包，校验官方 SHA256 后安装到当前用户的 `$HOME/.local/opt/go1.27.5`，不替换系统已有 Go。整块命令可重复运行：已有目标目录时只验证版本，绝不在旧目录上解压。

```bash
set -euo pipefail
GO_VERSION=1.27.5
case "$(uname -m)" in
  x86_64)
    GO_ARCH=amd64
    GO_SHA256=174b28eaedab04ef98bf14ee72d24122d14f66fcde618c76028b61d9f88fff91
    ;;
  aarch64)
    GO_ARCH=arm64
    GO_SHA256=6646f0fca41f88090aef3ebbfc2b93a80b33c329f16f8a140302809eea0ebbdb
    ;;
  *)
    echo "不支持的 Ubuntu 宿主机架构：$(uname -m)" >&2
    exit 1
    ;;
esac

GO_CACHE="$HOME/.cache/frp-init"
GO_ROOT="$HOME/.local/opt/go${GO_VERSION}"
GO_ARCHIVE="$GO_CACHE/go${GO_VERSION}.linux-${GO_ARCH}.tar.gz"
mkdir -p "$GO_CACHE" "$(dirname "$GO_ROOT")"
curl --fail --location --retry 3 --output "$GO_ARCHIVE" \
  "https://go.dev/dl/go${GO_VERSION}.linux-${GO_ARCH}.tar.gz"
printf '%s  %s\n' "$GO_SHA256" "$GO_ARCHIVE" | sha256sum -c -

if [[ ! -e "$GO_ROOT" ]]; then
  mkdir "$GO_ROOT"
  tar -C "$GO_ROOT" --strip-components=1 -xzf "$GO_ARCHIVE"
fi
"$GO_ROOT/bin/go" version | grep -F "go${GO_VERSION} linux/${GO_ARCH}"

# 当前终端立即可用；登录终端通过 ~/.profile 自动加载。
GO_PATH_LINE='export PATH="$HOME/.local/opt/go1.27.5/bin:$PATH"'
touch "$HOME/.profile"
grep -qxF "$GO_PATH_LINE" "$HOME/.profile" || printf '%s\n' "$GO_PATH_LINE" >> "$HOME/.profile"
export PATH="$GO_ROOT/bin:$PATH"
hash -r
command -v go
go version
go env GOOS GOARCH
```

校验值与安装方式以 [Go 官方下载页](https://go.dev/dl/)和[安装说明](https://go.dev/doc/install)为准；Ubuntu 工具包可在 [Jammy 软件包目录](https://packages.ubuntu.com/jammy/util-linux)与 [mount 包页面](https://packages.ubuntu.com/jammy/mount)核对。若目标目录已存在但版本检查失败，请先检查该目录，**不要**在其上重复解压。后续第 1 节命令继续在项目根目录执行。Windows 可以用于开发和交叉编译，但不能直接运行镜像注入步骤。

此外还需确认以下部署材料和服务：

1. 准备 Raspberry Pi OS Lite **64 位 arm64** 镜像、microSD 卡，以及仓库中的 `assets/frpc-linux-arm64`。如替换 FRPC，必须仍是 Linux arm64 ELF。
2. 按所选 Raspberry Pi OS 镜像支持的预配置方式，**另行准备一个已知密码或 SSH 公钥的管理账号，并配置设备网络**。本程序生成的随机账号密码不会打印，首次配置成功后临时凭证会删除；不要以它作为唯一登录入口。首次启动需要能访问配置服务器；如果 SSH/sudo 尚未安装，还需要可用的软件源。
3. 准备设备可访问的、返回 **FRPC TOML** 的 HTTPS 配置服务。`-server-base` 只填源地址，例如 `https://config.example.com`（可含端口），不要填接口路径、查询参数或账号信息。私有 CA 可另备 PEM 文件，通过 `-ca-cert` 注入；客户端始终校验服务器证书。

> **接口兼容性：**相邻项目 `frp-hub` 当前的 `/api/config/init`、`/api/config/update` 接收 JSON 设备报告并返回 JSON 确认，不返回本客户端要求的 FRPC TOML，因此不能直接作为这里的配置服务。下文地址只是占位值，注入前必须换成已验证兼容的真实 HTTPS 源地址。

## 1. 测试并构建两个程序

以下命令在 **Ubuntu 22.04.4 LTS 的 Bash** 中以普通用户运行，**不使用 `sudo`**。先将 `PROJECT_DIR` 改为本机项目根目录的绝对路径；第 0 节安装的 Go 位于当前用户目录。整个代码块使用 `set -e`，任一步失败就停止，不应跳过失败的测试直接构建或烧录。

```bash
set -euo pipefail
PROJECT_DIR=/absolute/path/to/frp-init  # 修改为本机项目根目录
cd "$PROJECT_DIR"
test -x "$HOME/.local/opt/go1.27.5/bin/go"
export PATH="$HOME/.local/opt/go1.27.5/bin:$PATH"
hash -r

# 确认目录、工具链、C 编译器及预置的 FRPC 文件。
pwd
command -v go gcc file sha256sum
test -f go.mod
test -f go.sum
test -f cmd/frp-init/main.go
test -f cmd/stage-image/main.go
test -s assets/frpc-linux-arm64
go version
go env GOHOSTOS GOHOSTARCH GOOS GOARCH
[[ "$(go env GOHOSTOS)" == linux ]]
HOST_ARCH="$(go env GOHOSTARCH)"
case "$HOST_ARCH" in amd64|arm64) ;; *) echo "不支持的宿主机架构：$HOST_ARCH" >&2; exit 1 ;; esac
go version | grep -F "go1.27.5 linux/$HOST_ARCH"

# 在宿主机原生平台测试，不沿用终端里可能设置的交叉编译目标。
unset GOOS GOARCH
go mod download
go mod verify
go test -count=1 ./...
CGO_ENABLED=1 go test -race -count=1 ./...
go vet ./...
mkdir -p build

# 设备端：始终构建 Linux arm64，由树莓派运行。
CGO_ENABLED=0 GOOS=linux GOARCH=arm64 \
  go build -trimpath -o build/frp-init-linux-arm64 ./cmd/frp-init

# 注入工具：构建为当前 Ubuntu 宿主机的 amd64 或 arm64 架构。
CGO_ENABLED=0 GOOS=linux GOARCH="$HOST_ARCH" \
  go build -trimpath -o build/stage-image ./cmd/stage-image

# 两个新建程序必须非空且可执行；预置 FRPC 只要求源文件非空。
test -s build/frp-init-linux-arm64 && test -x build/frp-init-linux-arm64
test -s build/stage-image && test -x build/stage-image
test -s assets/frpc-linux-arm64
file build/frp-init-linux-arm64 assets/frpc-linux-arm64 build/stage-image
sha256sum build/frp-init-linux-arm64 assets/frpc-linux-arm64 build/stage-image \
  > build/build-artifacts.sha256
sha256sum -c build/build-artifacts.sha256
cat build/build-artifacts.sha256
```

`go mod download` 下载 `go.mod` 声明的依赖，`go mod verify` 校验已下载模块；普通测试验证功能，`-race` 测试检查并发数据竞争，`go vet` 执行静态检查。`-race` 需要 C 编译器，因此第 0 节已安装 `build-essential`；出现依赖下载、测试、竞争检测或静态检查错误时应先排查，不要继续使用旧的 `build/` 产物。

`file` 的前两个结果应为 **Linux AArch64/arm64 ELF**，`build/stage-image` 应为当前 Ubuntu 宿主机架构的 Linux ELF。`sha256sum -c` 的三个结果都应为 `OK`，摘要清单保存在 `build/build-artifacts.sha256`。`assets/frpc-linux-arm64` 是仓库预置的 FRPC 程序，**不是**本节构建的第三个程序；注入工具会在镜像中将其设为可执行。非 arm64 宿主机不能直接运行设备端 `frp-init`，宿主机版 `stage-image` 也不能注入镜像。第 2 节将直接使用这两个构建产物及预置 FRPC；宿主机测试通过不等于真实树莓派验收。

## 2. 复制镜像、确认分区并注入

如果下载的是 `.img.xz`，先执行 `xz -dk /path/to/raspios-lite-arm64.img.xz`，取得 `.img`。保留原始镜像，只操作副本：

```bash
cp -- /path/to/raspios-lite-arm64.img build/frp-pi.img
mkdir -p build/mnt
```

下面整块命令在项目根目录的 **Bash** 中执行。它会列出镜像分区，要求人工输入已确认的 **rootfs 分区路径**；常见的第 2 分区只是示例，不要盲选。无论注入成功还是失败，退出时都会先卸载 rootfs，再释放 loop 设备；若卸载失败，则不会继续释放 loop 设备，需按错误信息人工处理。

```bash
(
  set -euo pipefail
  ROOTFS="$PWD/build/mnt"
  LOOP=""

  if mountpoint -q "$ROOTFS"; then
    echo "挂载点已被占用：$ROOTFS" >&2
    exit 1
  fi
  cleanup() {
    if mountpoint -q "$ROOTFS"; then
      sudo umount "$ROOTFS" || {
        echo "卸载失败；保留 loop 设备，请先检查占用进程" >&2
        return 1
      }
    fi
    if [[ -n "$LOOP" ]]; then sudo losetup -d "$LOOP"; fi
  }
  trap cleanup EXIT

  LOOP="$(sudo losetup --find --show --partscan "$PWD/build/frp-pi.img")"
  lsblk -f "$LOOP"
  read -r -p "输入已确认的 rootfs 分区路径（例如 ${LOOP}p2）：" ROOT_PART
  case "$ROOT_PART" in
    "${LOOP}"p[0-9]*) ;;
    *) echo "所选分区不属于当前镜像：$ROOT_PART" >&2; exit 1 ;;
  esac
  [[ -b "$ROOT_PART" ]] || { echo "不是块设备：$ROOT_PART" >&2; exit 1; }
  sudo mount "$ROOT_PART" "$ROOTFS"
  sudo test -f "$ROOTFS/etc/os-release"

  sudo ./build/stage-image \
    -rootfs "$ROOTFS" \
    -frp-init "$PWD/build/frp-init-linux-arm64" \
    -frpc "$PWD/assets/frpc-linux-arm64" \
    -server-base 'https://config.example.com'

  sudo test -x "$ROOTFS/usr/local/bin/frp-init"
  sudo test -x "$ROOTFS/usr/local/bin/frpc"
  sudo test -L "$ROOTFS/etc/systemd/system/multi-user.target.wants/frp-init-firstrun.service"
  [[ "$(sudo stat -c '%a' "$ROOTFS/etc/frp-init/config.json")" == 600 ]]
  sync
)
```

**执行前**将示例服务器地址换成兼容服务的实际地址。若使用私有 CA，在 `stage-image` 命令末尾追加 `-ca-cert /path/to/ca.pem`。注入成功后，镜像中应有 `/usr/local/bin/frp-init`、`/usr/local/bin/frpc`、`/etc/frp-init/config.json`（`0600`）、可选的 `/etc/frp-init/ca.pem`，以及预启用的 `frp-init-firstrun.service`；此时**尚无设备身份或密码**。同一 rootfs 的**相同内容**可重复注入；已有托管内容不同时默认拒绝覆盖，升级既有镜像须显式追加 `-replace`。旧镜像不会自动迁移；注入工具拒绝托管路径上的符号链接及其父目录符号链接。不要把宿主机 `/` 传给 `-rootfs`。

升级**尚未启动**的旧镜像：先复制原 `.img` 并按本节挂载，核对当前配置和二进制，按第 1 节重新构建，再以 `-replace` 重新注入，完成上述检查并卸载。运行中的设备不适合通过离线注入升级，应单独安排停机、备份和设备端发布。注入中途发生 I/O 错误时可能留下部分新文件；保留镜像副本，排障后带 `-replace` 重试并重新验收，不要烧录未检查的镜像。

```bash
# 仅在已确认 rootfs 挂载于 build/mnt 时执行；地址换成兼容服务的实际 HTTPS 源。
sudo ./build/stage-image \
  -rootfs "$PWD/build/mnt" \
  -frp-init "$PWD/build/frp-init-linux-arm64" \
  -frpc "$PWD/assets/frpc-linux-arm64" \
  -server-base 'https://config.example.com' \
  -replace
```

原镜像使用私有 CA 时，升级命令仍须追加 `-ca-cert /path/to/ca.pem`；省略它会在 `-replace` 模式下移除旧 CA。执行完毕继续检查权限、启用链接并安全卸载。

如果命令中断，先用 `mountpoint build/mnt` 和 `sudo losetup -j "$PWD/build/frp-pi.img"` 检查是否仍有挂载或 loop 映射；确认卸载并释放后再压缩或烧录。不要对仍挂载的镜像打包。

## 3. 打包、校验并烧录

确认 rootfs 已卸载且镜像没有残留 loop 映射后，在项目根目录运行：

```bash
(
  set -euo pipefail
  if mountpoint -q build/mnt; then echo 'rootfs 仍挂载，停止打包' >&2; exit 1; fi
  if [[ -n "$(sudo losetup -j "$PWD/build/frp-pi.img")" ]]; then
    echo '镜像仍有 loop 映射，停止打包' >&2
    exit 1
  fi
  xz -T0 -k build/frp-pi.img
  sha256sum build/frp-pi.img.xz > build/frp-pi.img.xz.sha256
  sha256sum -c build/frp-pi.img.xz.sha256
)
```

交付 `build/frp-pi.img.xz` 及其 `.sha256` 文件。**Ubuntu 22.04.4 无桌面宿主机**可使用第 0 节已通过 `coreutils` 安装的 `dd`，不依赖图形界面。先用 `lsblk` 人工确认 **整张 microSD 所对应的目标磁盘**，再运行下面的交互式示例。把 `/dev/sdX` 换成实际设备；示例不会自动选择磁盘，且目标磁盘上的原有内容会被覆盖。

```bash
lsblk -o NAME,SIZE,MODEL,TRAN,MOUNTPOINTS
(
  set -euo pipefail
  TARGET_DISK=/dev/sdX  # 换成上面确认的整盘路径，不是分区路径
  [[ -b "$TARGET_DISK" && "$(lsblk -dno TYPE "$TARGET_DISK")" == disk ]]
  if lsblk -nr -o MOUNTPOINT "$TARGET_DISK" | grep -q '[^[:space:]]'; then
    echo '目标磁盘或其分区仍被挂载，停止烧录' >&2
    exit 1
  fi
  read -r -p "再次输入目标磁盘完整路径以确认覆盖（$TARGET_DISK）：" CONFIRM
  [[ "$CONFIRM" == "$TARGET_DISK" ]]
  xz -dc build/frp-pi.img.xz | sudo dd of="$TARGET_DISK" bs=4M status=progress conv=fsync
  sync
)
```

另一种选择是安装官方 **Raspberry Pi Imager AppImage**，在无桌面的 x86_64 Ubuntu 上使用其 `--cli` 模式。官方说明它写入后会校验，但命令行模式**不会在覆盖设备前再次询问**。先执行版本检查；如果最新版 AppImage 与 Ubuntu 22.04.4 的本机依赖不兼容，改用上面的 `dd` 流程。下载链接见[官方软件页](https://www.raspberrypi.com/software/)，参数和校验行为见[官方 Imager 文档](https://www.raspberrypi.com/documentation/computers/imager.html)。

```bash
(
set -euo pipefail
[[ "$(uname -m)" == x86_64 ]]
sudo apt-get update
sudo apt-get install -y libfuse2  # Ubuntu 22.04 AppImage 所需的 FUSE 2 兼容库
mkdir -p "$HOME/.local/opt"
curl --fail --location --retry 3 \
  --output "$HOME/.local/opt/rpi-imager.AppImage" \
  'https://downloads.raspberrypi.com/imager/imager_latest_amd64.AppImage'
chmod 0755 "$HOME/.local/opt/rpi-imager.AppImage"
"$HOME/.local/opt/rpi-imager.AppImage" --version

# 烧录前再次确认；只传整盘，不传 /dev/sdX1 等分区。
lsblk -o NAME,SIZE,MODEL,TRAN,MOUNTPOINTS
(
  set -euo pipefail
  TARGET_DISK=/dev/sdX  # 换成实际整盘路径
  [[ -b "$TARGET_DISK" && "$(lsblk -dno TYPE "$TARGET_DISK")" == disk ]]
  if lsblk -nr -o MOUNTPOINT "$TARGET_DISK" | grep -q '[^[:space:]]'; then
    echo '目标磁盘或其分区仍被挂载，停止烧录' >&2
    exit 1
  fi
  read -r -p "再次输入目标磁盘完整路径以确认覆盖（$TARGET_DISK）：" CONFIRM
  [[ "$CONFIRM" == "$TARGET_DISK" ]]
  sudo "$HOME/.local/opt/rpi-imager.AppImage" --cli build/frp-pi.img.xz "$TARGET_DISK"
)
)
```

`/dev/sdX` 必须换成确认过的实际整盘路径。**只选择 `dd` 或 Imager 一种写入方式**。不要使用 Imager 的 `--first-run-script` 选项；本项目首启由 Go 与 systemd 完成。校验完成后安全移除 microSD。

插入树莓派后，按基础系统预配置接入网络并启动；本工具不会自动设置 Wi-Fi、以太网、管理账号或 SSH 公钥。

## 4. 设备首次启动的完整状态流程

设备端程序路径为 `/usr/local/bin/frp-init`，四个子命令均须由 root 运行，并使用 `/run/frp-init/lock` 串行执行，避免人工命令与定时任务同时修改配置。锁文件留到重启，进程退出时释放文件锁。

| 阶段与触发器 | Go 实际操作 | 成功状态 / 失败重试 |
| --- | --- | --- |
| `frp-init-firstrun.service` → `frp-init firstrun` | 生成一次随机 `zcckj-xxxx` 主机名、`user_...` sudo 用户及两组密码；设置主机名、`Asia/Shanghai`、SSH 密码登录和禁止 root SSH 登录、keepalive、`ll` 别名；必要时安装 SSH/sudo；写入并启用 `firstboot.timer`。 | 写 `/var/lib/frp-init/firstrun.done`，禁用自身服务。失败时 systemd 间隔约 1 分钟重试，复用已保存的凭证；重入时可修复缺失的首启 timer。单次服务超时 30 分钟。 |
| `firstboot.timer` → `firstboot.service` → `frp-init firstboot` | 定时器启用 **30 秒后**首次触发，之后按上次服务**结束**时间约每 1 分钟重试；向 `/api/config/init` 拉取 TOML，写 `/etc/frp/frpc.toml`（`0600`），安装并检查 `frpc.service`，再启用刷新定时器。 | FRPC 活跃且刷新定时器启用后写 `/etc/frp/.firstboot_done`，清理临时凭证与首启单元。单次 HTTP 最多 3 次、间隔 3 秒；缺少原凭证时直接报错，不生成新身份。单次服务超时 10 分钟。 |
| `refresh_frpc_config.timer` → `.service` → `frp-init refresh` | 开机后和每日触发，最多随机延迟 1 小时；向 `/api/config/update` 拉取 TOML。内容不变则不重启；变更前写 `.bak` 与 `.refresh_pending`，再原子替换、重启并检查 FRPC。 | 失败时回滚旧配置；未完成的事务在下次请求前先恢复并检查服务。单次 HTTP 最多 5 次、间隔 10 秒；服务失败后每 15 分钟重试，成功后仍按开机/每日计划运行。单次服务超时 10 分钟。 |
| 管理员执行 `frp-init uninstall` | 停用相关 systemd 单元，删除本工具安装的程序、FRPC 配置、连接参数、临时凭证、完成标记和部分别名文件。 | 重复卸载允许文件已不存在；若无法确认仍存在的单元已停止，则报错并保留程序文件，待修复后重试。 |

`/var/lib/frp-init/credentials.json`（`0600`）只在首启成功前保存临时明文凭证。失败重试会复用它；首次配置成功后即删除，程序**没有找回随机密码的命令**。不要在首启失败时手动删除此文件，也不要将内容写入日志或工单。已设置到系统的账号和密码不会因删除此文件而撤销。

HTTP 连接失败、408/429/5xx 以及无效 TOML 会在单次服务执行内按上表次数重试；其他 4xx 立即报错，等待期间收到停止信号会取消后续请求。`/etc/frp/.refresh_pending`（`0600`）表示配置替换尚未确认完成：程序保留 `.bak`，下次运行**先验证旧/新文件摘要、恢复旧配置并确认 FRPC 活跃**，才继续请求新配置。回滚或服务检查仍失败时会保留恢复材料并继续报错，不能将内容相同视为成功。不要手动删除 pending 或覆盖 `.bak`；先查看 journal 和文件状态，再修复系统故障并重试。

## 5. 在设备上验收

用预先准备的管理账号登录设备，运行：

```bash
sudo test -f /var/lib/frp-init/firstrun.done && echo '本地初始化完成'
sudo test -f /etc/frp/.firstboot_done && echo 'FRPC 首启完成'
sudo test -s /etc/frp/frpc.toml && echo 'FRPC 配置已写入'
sudo test ! -e /var/lib/frp-init/credentials.json && echo '临时凭证已清理'
sudo systemctl is-active frpc.service
sudo systemctl is-enabled frpc.service refresh_frpc_config.timer
sudo systemctl list-timers --all refresh_frpc_config.timer
sudo test ! -e /etc/frp/.refresh_pending && echo '无待恢复刷新事务'
sudo systemd-analyze verify /etc/systemd/system/frpc.service \
  /etc/systemd/system/refresh_frpc_config.service \
  /etc/systemd/system/refresh_frpc_config.timer
sudo journalctl -u frp-init-firstrun.service -u firstboot.service \
  -u frpc.service -u refresh_frpc_config.service -b --no-pager
```

全部完成后应看到两个完成标记、非空 FRPC 配置、`frpc.service` 为 `active`，FRPC 和刷新定时器为 `enabled`，且临时凭证已不存在。`frp-init-firstrun.service` 成功后会被禁用；`firstboot.service` 和 `.timer` 成功后会被删除，此时查询它们显示未加载是正常现象。首次启动期间可以用 `sudo systemctl list-timers --all firstboot.timer` 观察首启重试。

## 6. 配置服务协议

客户端使用 HTTPS `POST`，通过 `mac`、`hostname`、`version` **查询参数**传递设备标识。响应正文必须是可解析的 FRPC TOML，不超过 **1 MiB**，并至少包含一个 `[[proxies]]`；JSON 确认响应不兼容。

| 路径 | 认证与请求体 | 用途 |
| --- | --- | --- |
| `/api/config/init` | `Authorization: Basic <base64(username:userPassword:rootPassword)>`；无 JSON 请求体 | 首次获取配置；只有配置和 FRPC 服务都成功才完成首启。 |
| `/api/config/update` | 不发送上述凭证；无 JSON 请求体 | 定期刷新配置；相同内容不重启，变更失败回滚。 |

客户端验证 TLS 证书；如使用私有 CA，必须在注入时配置 `-ca-cert`。`frp-hub` 当前同名接口的请求体、认证和响应格式均与此旧协议不同，不能只改服务器地址就接通。

## 7. 日常操作与故障恢复

首启完成后查看状态或立即刷新一次：

```bash
sudo systemctl status frpc.service refresh_frpc_config.timer --no-pager
sudo journalctl -u frpc.service -u refresh_frpc_config.service -n 100 --no-pager
sudo systemctl start refresh_frpc_config.service
# 等效的人工触发：sudo /usr/local/bin/frp-init refresh
```

| 现象 | 检查与处理 |
| --- | --- |
| 没有 `firstrun.done` | `sudo journalctl -u frp-init-firstrun.service -b --no-pager`；检查软件源、`hostnamectl`、`timedatectl`、SSH 安装与有效配置。修复后等待约 1 分钟重试，或执行 `sudo systemctl restart frp-init-firstrun.service`。 |
| 有 `firstrun.done`，没有 `.firstboot_done` | `sudo journalctl -u firstboot.service -b --no-pager`；检查网络、HTTPS 证书、服务端是否返回 TOML、`/usr/local/bin/frpc -v`。定时器会继续重试；若 timer 文件或启用状态缺失，且原临时凭证仍在，可执行 `sudo /usr/local/bin/frp-init firstrun` 修复；也可执行 `sudo systemctl start firstboot.service`。保留临时凭证文件。 |
| 刷新失败或 FRPC 不活跃 | 查看 `refresh_frpc_config.service` 与 `frpc.service` 的 journal，检查 `/etc/frp/.refresh_pending`、`frpc.toml` 和 `.bak`。不要先删除恢复材料；排除磁盘、权限或服务故障后，等待 15 分钟 systemd 重试或手动启动刷新服务。 |
| 首启提示凭证缺失或无效 | 有 `firstrun.done` 时不得重新生成账号。检查镜像/设备备份和首启日志，恢复与已创建账号对应的原凭证；无法恢复时须经管理员安排重新初始化，不能直接删除标记后盲目重试。 |

日志使用 systemd journal，不打印密码、Authorization 头或完整配置响应。若配置服务持续返回 JSON，首启不会完成，必须先提供兼容 TOML 服务或另行改造接口协议。

## 8. 卸载与遗留系统设置

```bash
sudo /usr/local/bin/frp-init uninstall
```

命令会**先确认相关单元已停止、清理其他托管文件并成功执行 `daemon-reload`，最后才删除自身二进制**；中途失败时仍可修复后重试。成功后若需再次调用，须从备份重新提供程序。它会清理 Go 版拥有的 systemd 单元、FRPC 程序和配置、刷新恢复材料、服务器连接配置、完成标记及临时凭证，但**不会**删除已创建的系统用户，也不会恢复主机名、时区、root/普通用户密码、SSH 策略或 sudo 权限；`/etc/ssh/sshd_config.d/00-frp-init.conf` 和 `/etc/sudoers.d/<随机用户名>` 也不会自动移除。旧脚本遗留文件不属于本命令的清理范围。若要恢复基础系统设置，请按设备管理流程单独处理。

## 验证范围

仓库自动化测试通过临时 rootfs、模拟系统命令和模拟 HTTPS 服务验证注入、首启重试、配置校验、刷新回滚、卸载与 systemd 单元调用 Go；Linux 上还验证操作锁。`go test ./...`、`go vet ./...` 和交叉构建只能证明代码与构建流程，**不能替代**在目标 Raspberry Pi OS 镜像及真实设备上对首次启动、断网恢复、定时刷新和配置服务器联通的验收。
