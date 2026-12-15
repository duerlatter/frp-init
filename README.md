# 树莓派 FRPC 首启工具：从构建镜像到设备维护

`frp-init` 面向 **Raspberry Pi OS Lite arm64 + systemd**。Linux 宿主机先将 Go 程序和 FRPC 注入通用镜像；设备首次启动后，由 systemd 调用 Go 子命令完成账号、SSH、FRPC 配置和后续定时刷新。本项目不提供配置服务器，也不负责解析 `.img` 分区表、配置基础网络或创建预置管理账号。

**新镜像不生成、复制或执行首启/刷新/卸载 Shell 脚本。**`script/firstboot/firstrun.sh`、`firstboot.sh`、`firstboot_uninstall.sh` 仅保留作旧流程参考。Go 程序仍会写入 systemd 的 `.service`/`.timer` 声明文件；这些不是 Shell 脚本。

## 项目目录

`cmd/frp-init/` 与 `cmd/stage-image/` 分别是设备端和镜像注入端入口；`internal/device/` 实现设备生命周期，`internal/stage/` 负责 rootfs 注入。两端共用 `internal/config/` 的镜像配置格式、`internal/units/` 的 systemd 模板及 `internal/fileops/` 的原子文件操作。`script/host/` 是宿主机操作脚本，`script/firstboot/` 仅保留旧流程参考。源码包名及目录调整不改变设备端安装路径、配置协议或已有状态文件。

## 0. 部署前确认

以下安装命令针对 **Ubuntu 22.04.4 LTS 宿主机**，在 Bash 中以普通用户运行；镜像注入阶段需要 `sudo` 和可用的 loop/mount 能力。先安装本教程实际使用的工具，并检查发行版、权限和空闲 loop 设备：

```bash
set -euo pipefail
sudo apt-get update
sudo apt-get install -y build-essential ca-certificates coreutils curl file findutils grep gzip mawk mount psmisc python3 tar udev util-linux xz-utils

. /etc/os-release
[[ "$ID" == ubuntu && "$VERSION_ID" == 22.04 ]]
printf '%s %s\n' "$ID" "$VERSION_ID"
sudo -v
sudo losetup -f                            # 应输出可用的 /dev/loopN
command -v awk blockdev curl file flock fuser losetup lsblk mount mountpoint python3 readlink sha256sum tar udevadm xargs xz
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

校验值与安装方式以 [Go 官方下载页](https://go.dev/dl/)和[安装说明](https://go.dev/doc/install)为准；Ubuntu 工具包可在 [Jammy 软件包目录](https://packages.ubuntu.com/jammy/util-linux)、[mount 包页面](https://packages.ubuntu.com/jammy/mount)与 [psmisc 包页面](https://packages.ubuntu.com/jammy/psmisc)核对。若目标目录已存在但版本检查失败，请先检查该目录，**不要**在其上重复解压。后续第 1 节命令继续在项目根目录执行。Windows 可以用于开发和交叉编译，但不能直接运行镜像注入步骤。

此外还需确认以下部署材料和服务：

1. 准备 Raspberry Pi OS Lite **64 位 arm64** 镜像、microSD 卡，以及解压后的 **Linux arm64 FRPC 二进制**。向导会询问完整文件路径，不限定文件名或目录，也不会自动下载 FRPC。
2. 按所选 Raspberry Pi OS 镜像支持的预配置方式，**另行准备一个已知密码或 SSH 公钥的管理账号，并配置设备网络**。本程序生成的随机账号密码不会打印，首次配置成功后临时凭证会删除；不要以它作为唯一登录入口。首次启动需要能访问配置服务器；如果 SSH/sudo 尚未安装，还需要可用的软件源。
3. 准备设备可访问的、返回 **FRPC TOML** 的 HTTPS 配置服务。`-server-base` 只填源地址，例如 `https://config.example.com`（可含端口），不要填接口路径、查询参数或账号信息。私有 CA 可另备 PEM 文件，通过 `-ca-cert` 注入；客户端始终校验服务器证书。

> **接口兼容性：**相邻项目 `frp-hub` 当前的 `/api/config/init`、`/api/config/update` 接收 JSON 设备报告并返回 JSON 确认，不返回本客户端要求的 FRPC TOML，因此不能直接作为这里的配置服务。下文地址只是占位值，注入前必须换成已验证兼容的真实 HTTPS 源地址。

## 1. 测试并构建两个程序

**常规打包可由[第 3.1 节向导](#31-分阶段打包向导与只读预检)完成。** 向导会校验已有构建产物及 SHA256 清单，也可选择先跑完整测试再重新构建。下方保留手工命令；把 `FRP_TEST_FRPC` 改为实际待注入的 FRPC 文件绝对路径。

以下命令在 **Ubuntu 22.04.4 LTS 的 Bash** 中以普通用户运行，**不使用 `sudo`**。先将 `PROJECT_DIR` 改为本机项目根目录的绝对路径；第 0 节安装的 Go 位于当前用户目录。整个代码块使用 `set -e`，任一步失败就停止，不应跳过失败的测试直接构建或烧录。

```bash
set -euo pipefail
PROJECT_DIR=/opt/frp-init  # 修改为本机项目根目录
export FRP_TEST_FRPC='/opt/downloads/frp-linux-arm64/frpc'  # 改为实际 FRPC 文件绝对路径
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
[[ "$FRP_TEST_FRPC" == /* && -f "$FRP_TEST_FRPC" && -r "$FRP_TEST_FRPC" && -s "$FRP_TEST_FRPC" ]]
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

# 两个新建程序必须非空且可执行；FRPC 是单独提供的二进制。
test -s build/frp-init-linux-arm64 && test -x build/frp-init-linux-arm64
test -s build/stage-image && test -x build/stage-image
file build/frp-init-linux-arm64 "$FRP_TEST_FRPC" build/stage-image
sha256sum build/frp-init-linux-arm64 build/stage-image \
  > build/build-artifacts.sha256
sha256sum -c build/build-artifacts.sha256
cat build/build-artifacts.sha256
```

`go mod download` 下载 `go.mod` 声明的依赖，`go mod verify` 校验已下载模块；普通测试验证功能，`-race` 测试检查并发数据竞争，`go vet` 执行静态检查。`-race` 需要 C 编译器，因此第 0 节已安装 `build-essential`；出现依赖下载、测试、竞争检测或静态检查错误时应先排查，不要继续使用旧的 `build/` 产物。

`file` 的前两个结果应为 **Linux AArch64/arm64 ELF**，`build/stage-image` 应为当前 Ubuntu 宿主机架构的 Linux ELF。`sha256sum -c` 的两个结果都应为 `OK`。`build/build-artifacts.sha256` 只记录 Go 产物；FRPC 不是本节编译的第三个程序。Go 测试会检查 `FRP_TEST_FRPC` 指定的二进制，注入工具会在镜像内将它设为可执行。非 arm64 宿主机不能直接运行设备端 `frp-init`，`stage-image` 本身也不会进入镜像。宿主机测试通过不等于真实树莓派验收。

### 发布门槛：验证待注入的 FRPC 版本

新镜像必须使用 **FRPC v0.72.0 或以上正式版**的 Linux arm64 二进制（[官方版本与配置说明](https://gofrp.org/en/docs/reference/client-configures/)）。在打包或发布前，先到 **Linux arm64** 环境验证实际要注入的、来源已确认的同一份可执行文件并记录 SHA256：

```bash
bash <<'FRPC_RELEASE_CHECK'
set -euo pipefail
FRPC_FILE='/opt/downloads/frp-linux-arm64/frpc'  # 改为实际待注入文件的绝对路径
[[ "$(uname -m)" == aarch64 ]] || { echo '请在 Linux arm64 验证 FRPC 版本' >&2; exit 1; }
[[ -f "$FRPC_FILE" && -x "$FRPC_FILE" ]] || { echo 'FRPC 文件不存在或不可执行' >&2; exit 1; }
version="$("$FRPC_FILE" -v)"
version="${version#frpc version }"
version="${version#v}"
stable='^((0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*))(\+[0-9A-Za-z-]+(\.[0-9A-Za-z-]+)*)?$'
[[ "$version" =~ $stable ]] || { echo '无法识别 FRPC 正式版本，或文件是预发布版' >&2; exit 1; }
dpkg --compare-versions "${BASH_REMATCH[1]}" ge 0.72.0 || { echo 'FRPC 版本低于 v0.72.0' >&2; exit 1; }
printf 'FRPC 版本已核验：%s\n' "$version"
sha256sum -- "$FRPC_FILE"
FRPC_RELEASE_CHECK
```

仅发布上述检查成功的产物。在打包宿主机对实际选中的 FRPC 再执行 `sha256sum` 并与记录比对；摘要不符或没有验证记录时不发布。amd64 宿主机无需安装 QEMU；现有 ELF 检查只能确认架构，不能替代版本核验。树莓派首启会在请求配置前重新检查版本，失败时保留原首启凭证。

## 2. 复制镜像、确认分区并注入

**常规打包可跳过本节的手工命令。** 完成第 0 节并准备好 FRPC 后，运行[第 3.1 节向导](#31-分阶段打包向导与只读预检)即可构建、导入和注入。下方命令用于人工检查分区、排故，或需手工使用 `-replace` 时操作。

本节处理的是**本机 `.img` 文件与 `/dev/loopN` 虚拟磁盘**，不需要插入待烧录的 U 盘或 microSD 读卡器；物理目标盘留到第 3 节识别。先将 `SOURCE_IMAGE` 改为实际下载文件的绝对路径，支持 `.img.xz` 或 `.img`。命令会检查源文件，展示压缩包的解压后大小及可用空间，然后只创建工作副本 `build/frp-pi.img`；若该文件已存在，立即停止而不覆盖。请确保 `build/` 可用空间至少覆盖解压后的镜像及后续压缩所需空间。

```bash
if bash <(cat <<'FRP_COPY_BASH'
set -euo pipefail
SOURCE_IMAGE='/opt/tools/2026-12-10-raspios-trixie-arm64-lite.img'
# 如果下载的是 .img.xz，将上行改为 SOURCE_IMAGE='/absolute/path/to/raspios-lite-arm64.img.xz'
(
  set -euo pipefail
  [[ -s "$SOURCE_IMAGE" ]] || { echo "源镜像不存在或为空：$SOURCE_IMAGE" >&2; exit 1; }
  mkdir -p build
  case "$SOURCE_IMAGE" in
    *.img.xz) xz -t -- "$SOURCE_IMAGE"; xz -l -- "$SOURCE_IMAGE" ;;
    *.img) file -- "$SOURCE_IMAGE"; stat -c '%s bytes' -- "$SOURCE_IMAGE" ;;
    *) echo '源文件必须是 .img 或 .img.xz' >&2; exit 1 ;;
  esac
  df -h -- build
  if [[ -e build/frp-pi.img || -L build/frp-pi.img ]]; then
    echo 'build/frp-pi.img 已存在；先检查或另行备份，不自动覆盖' >&2
    exit 1
  fi
  TMP_IMAGE="$(mktemp "$PWD/build/.frp-pi.img.XXXXXX")"
  trap 'rm -f -- "$TMP_IMAGE"' EXIT
  case "$SOURCE_IMAGE" in
    *.img.xz) xz -dc -- "$SOURCE_IMAGE" > "$TMP_IMAGE" ;;
    *.img) cp -- "$SOURCE_IMAGE" "$TMP_IMAGE"; cmp -s -- "$SOURCE_IMAGE" "$TMP_IMAGE" ;;
  esac
  test -s "$TMP_IMAGE"
  ln -- "$TMP_IMAGE" "$PWD/build/frp-pi.img"  # 目标已存在时失败
  sha256sum build/frp-pi.img
)
mkdir -p build/mnt
FRP_COPY_BASH
); then
  echo '工作镜像已准备：build/frp-pi.img'
else
  echo '工作镜像创建失败；SSH 会话仍在，请根据上方错误处理' >&2
fi
```

下面整块命令仍在项目根目录的 **Bash** 中执行。外层通过独立的 `bash` 运行，避免将 `set -euo pipefail` 施加到当前 SSH 登录 Shell：即使某项检查、输入或注入失败，也只退出子进程并保留 SSH 会话。失败时会显示出错的子脚本行号和命令，不能仅凭最后的“退出码 1”判断原因。`losetup` 把工作镜像映射成 `/dev/loopN`，`udevadm settle` 等待分区设备就绪；随后 `lsblk` 列出该镜像的设备路径、分区、文件系统、标签和大小。人工选择属于**本次 loop** 的 rootfs 分区（Raspberry Pi OS Lite 通常为 ext4），先只读挂载并检查 `/etc/os-release`，再以读写方式挂载进行注入。`/dev/loopN` **不是 U 盘**，不得在第 3 节用作烧录目标。失败退出时先卸载 rootfs，再释放 loop；卸载失败则保留 loop 并报错。

```bash
if bash <(cat <<'FRP_STAGE_BASH'
set -euo pipefail
(
  set -Eeuo pipefail
  trap 'rc=$?; printf "注入失败：子脚本第 %d 行，命令：%s（退出码 %d）\n" "$LINENO" "$BASH_COMMAND" "$rc" >&2' ERR
  ROOTFS="$PWD/build/mnt"
  IMAGE="$PWD/build/frp-pi.img"
  SERVER_BASE='https://config.example.com'  # 改为已验证兼容的实际 HTTPS 源地址
  FRPC_SOURCE='/opt/downloads/frp-linux-arm64/frpc'  # 改为实际 FRPC 文件绝对路径
  LOOP=""

  [[ -s "$IMAGE" ]] || {
    echo "工作镜像不存在或为空：$IMAGE；请先在项目根目录执行本节的镜像复制步骤" >&2
    exit 1
  }
  test -x build/stage-image
  test -s build/frp-init-linux-arm64
  [[ "$FRPC_SOURCE" == /* && -f "$FRPC_SOURCE" && -r "$FRPC_SOURCE" && -s "$FRPC_SOURCE" ]]
  [[ ! -L "$ROOTFS" ]] || { echo "挂载点不能是符号链接：$ROOTFS" >&2; exit 1; }
  if mountpoint -q "$ROOTFS"; then
    echo "挂载点已被占用：$ROOTFS" >&2
    exit 1
  fi
  if [[ -n "$(sudo losetup -j "$IMAGE")" ]]; then
    echo "镜像已有 loop 映射，请先检查并清理：$IMAGE" >&2
    exit 1
  fi
  if sudo losetup -l -n -O BACK-FILE | grep -Fq -- "$IMAGE (deleted)"; then
    echo "发现映射到已删除工作镜像的残留 loop：$IMAGE" >&2
    sudo losetup -l -O NAME,BACK-FILE
    exit 1
  fi
  cleanup() {
    local status=$?
    trap - EXIT
    if mountpoint -q "$ROOTFS"; then
      sudo umount "$ROOTFS" || {
        echo "卸载失败；保留 loop 设备，请先检查占用进程" >&2
        exit 1
      }
    fi
    if [[ -n "$LOOP" ]]; then
      sudo losetup -d "$LOOP" || { echo "释放 loop 设备失败：$LOOP" >&2; exit 1; }
    fi
    exit "$status"
  }
  trap cleanup EXIT

  LOOP="$(sudo losetup --find --show --partscan "$IMAGE")"
  sudo udevadm settle
  lsblk -o PATH,TYPE,SIZE,FSTYPE,LABEL,PARTLABEL,MOUNTPOINTS "$LOOP"
  read -r -p "输入已确认的 rootfs 分区路径（例如 ${LOOP}p2）：" ROOT_PART </dev/tty
  ROOT_PART="$(readlink -f -- "$ROOT_PART")"
  [[ -b "$ROOT_PART" ]] || { echo "不是块设备：$ROOT_PART" >&2; exit 1; }
  lsblk -nrpo PATH "$LOOP" | grep -Fxq -- "$ROOT_PART" || {
    echo "所选分区不属于当前镜像：$ROOT_PART" >&2; exit 1;
  }
  [[ "$(lsblk -dn -o TYPE "$ROOT_PART")" == part ]] || { echo '所选设备不是分区' >&2; exit 1; }
  [[ "$(lsblk -dn -o FSTYPE "$ROOT_PART")" == ext4 ]] || { echo '所选分区不是预期的 ext4 rootfs' >&2; exit 1; }
  sudo mount -o ro "$ROOT_PART" "$ROOTFS"
  sudo test -f "$ROOTFS/etc/os-release"
  sudo test -d "$ROOTFS/etc/systemd/system"
  sudo cat "$ROOTFS/etc/os-release"
  findmnt -T "$ROOTFS" -o SOURCE,TARGET,FSTYPE,OPTIONS
  sudo umount "$ROOTFS"
  sudo mount -o rw "$ROOT_PART" "$ROOTFS"

  sudo ./build/stage-image \
    -rootfs "$ROOTFS" \
    -frp-init "$PWD/build/frp-init-linux-arm64" \
    -frpc "$FRPC_SOURCE" \
    -server-base "$SERVER_BASE"

  sudo test -x "$ROOTFS/usr/local/bin/frp-init"
  sudo test -x "$ROOTFS/usr/local/bin/frpc"
  sudo cmp -s -- build/frp-init-linux-arm64 "$ROOTFS/usr/local/bin/frp-init"
  sudo cmp -s -- "$FRPC_SOURCE" "$ROOTFS/usr/local/bin/frpc"
  sudo test -L "$ROOTFS/etc/systemd/system/multi-user.target.wants/frp-init-firstrun.service"
  [[ "$(sudo readlink "$ROOTFS/etc/systemd/system/multi-user.target.wants/frp-init-firstrun.service")" == '../frp-init-firstrun.service' ]]
  [[ "$(sudo stat -c '%a' "$ROOTFS/etc/frp-init/config.json")" == 600 ]]
  sudo grep -F -- "$SERVER_BASE" "$ROOTFS/etc/frp-init/config.json"
  sync
)
if mountpoint -q build/mnt; then echo 'rootfs 仍挂载，停止后续操作' >&2; exit 1; fi
if [[ -n "$(sudo losetup -j "$PWD/build/frp-pi.img")" ]]; then
  echo '镜像仍有 loop 映射，停止后续操作' >&2
  exit 1
fi
if sudo losetup -l -n -O BACK-FILE | grep -Fq -- "$PWD/build/frp-pi.img (deleted)"; then
  echo '仍有映射到已删除工作镜像的 loop，停止后续操作' >&2
  exit 1
fi
FRP_STAGE_BASH
); then
  echo '镜像注入与清理检查完成'
else
  status=$?
  printf '镜像注入失败（退出码 %d）；SSH 会话仍在，请查看上方错误并核对挂载和 loop 状态。\n' "$status" >&2
fi
```

**执行前**将示例服务器地址换成兼容服务的实际地址。若使用私有 CA，在 `stage-image` 命令末尾追加 `-ca-cert /path/to/ca.pem`。注入成功后，镜像中应有 `/usr/local/bin/frp-init`、`/usr/local/bin/frpc`、`/etc/frp-init/config.json`（`0600`）、可选的 `/etc/frp-init/ca.pem`，以及预启用的 `frp-init-firstrun.service`；此时**尚无设备身份或密码**。同一 rootfs 的**相同内容**可重复注入；已有托管内容不同时默认拒绝覆盖，升级既有镜像须显式追加 `-replace`。旧镜像不会自动迁移；注入工具拒绝托管路径上的符号链接及其父目录符号链接。不要把宿主机 `/` 传给 `-rootfs`。

升级**尚未启动**的旧镜像时，仍须执行上方**完整的 `FRP_STAGE_BASH` 命令块**，而不是在命令块结束后单独调用 `stage-image`：完整命令块会绑定 loop、挂载 rootfs，并在结束时自动卸载。先把块内 `SERVER_BASE` 改为已确认兼容的实际 HTTPS 源地址，再给块内 `sudo ./build/stage-image` 调用追加 `-replace`；该命令的 `-rootfs "$ROOTFS"` 参数必须指向当时**已挂载**的 rootfs，不能传空变量或未挂载的 `build/mnt`。运行中的设备不适合通过离线注入升级，应单独安排停机、备份和设备端发布。注入中途发生 I/O 错误时可能留下部分新文件；保留镜像副本，排障后带 `-replace` 重试并重新验收，不要烧录未检查的镜像。原镜像使用私有 CA 时仍须追加 `-ca-cert /path/to/ca.pem`；省略它会在 `-replace` 模式下移除旧 CA。

如果命令被强制终止，`EXIT` 清理可能没有执行。**已删除的镜像文件仍可能被 loop 占用，此时 `losetup -j 文件路径` 不会列出它。**可在项目根目录运行以下命令：先卸载挂载点，再查看完整 loop 映射；只对其 backing file 为本工作镜像（或其 `(deleted)` 状态）的 loop 手动解除映射。没有残留映射时直接回车跳过。不要对仍挂载或仍有 loop 映射的镜像打包。

```bash
if bash <(cat <<'FRP_CLEANUP_BASH'
set -euo pipefail
if mountpoint -q build/mnt; then sudo umount build/mnt; fi
sudo losetup -j "$PWD/build/frp-pi.img"
sudo losetup -l -O NAME,BACK-FILE
read -r -p '如有本镜像的残留映射，输入其完整 /dev/loopN 路径；没有则直接回车：' LOOP_CLEANUP </dev/tty
if [[ -n "$LOOP_CLEANUP" ]]; then
  [[ "$LOOP_CLEANUP" =~ ^/dev/loop[0-9]+$ ]]
  LOOP_BACKING="$(sudo cat "/sys/block/${LOOP_CLEANUP##*/}/loop/backing_file")"
  [[ "$LOOP_BACKING" == "$PWD/build/frp-pi.img" || "$LOOP_BACKING" == "$PWD/build/frp-pi.img (deleted)" ]] || {
    echo "所选 loop 不属于本工作镜像：$LOOP_BACKING" >&2
    exit 1
  }
  lsblk -p -o PATH,TYPE,MOUNTPOINTS "$LOOP_CLEANUP"
  [[ -z "$(lsblk -nrpo MOUNTPOINTS "$LOOP_CLEANUP" | grep '[^[:space:]]' || true)" ]] || {
    echo '仍有已挂载分区；先核对并卸载，暂不释放 loop' >&2
    exit 1
  }
  mapfile -t LOOP_DEVICES < <(lsblk -nrpo PATH "$LOOP_CLEANUP")
  (( ${#LOOP_DEVICES[@]} > 0 ))
  if sudo fuser "${LOOP_DEVICES[@]}" >/dev/null 2>&1; then
    echo 'loop 或其分区仍被进程占用，暂不释放' >&2
    exit 1
  fi
  sudo losetup -d "$LOOP_CLEANUP"
fi
! mountpoint -q build/mnt
[[ -z "$(sudo losetup -j "$PWD/build/frp-pi.img")" ]]
if sudo losetup -l -n -O BACK-FILE | grep -Fq -- "$PWD/build/frp-pi.img (deleted)"; then
  echo '仍有已删除工作镜像的残留 loop' >&2
  exit 1
fi
FRP_CLEANUP_BASH
); then
  echo '挂载和 loop 清理检查完成'
else
  echo '清理未完成；SSH 会话仍在，请根据上方信息处理' >&2
fi
```

## 3. 打包、校验并烧录

本节仅在 **Ubuntu 22.04.4 LTS 宿主机**运行。先完成第 0 节并准备好预置的 FRPC 文件，不必手工执行第 1、2 节。宿主机脚本不会被复制到树莓派镜像，也与 `script/firstboot/` 中的旧设备端脚本无关。打包向导在宿主机调用 Go 工具 `stage-image`；烧录脚本只检查并写入介质。

### 3.1 分阶段打包向导与只读预检

```bash
cd /opt/frp-init  # 改为本机项目目录
if ! ./script/host/pack-image.sh; then
  echo '向导已退出；如需继续，请按上方阶段提示处理。' >&2
fi
```

按屏幕菜单操作：`1` 复用当前可用产物，`2` 执行本阶段的新建或重做，`0` 取消。菜单未列出的选项不可用；输错时会在当前阶段重问。回车选提示中的默认值，也可按 `Ctrl+C` 取消。进度消息形如 `[信息][2/5 项目构建]`；「已核验」不等于「已发布」，「复用」表示没有重建该产物。失败或取消时查看「已发布」及「当前阶段／批次」；已完成的发布不会因后续取消而撤销。

| 阶段 | 操作 |
| --- | --- |
| **1. 选择 FRPC** | 首次输入解压后的 Linux arm64 FRPC 完整文件路径，例如 `/opt/downloads/frp-linux-arm64/frpc`。不加引号，支持空格，不接受目录或压缩包。已有通过 SHA256 校验的 FRPC 缓存时，回车复用，输入 `2` 重新选择。 |
| **2. 项目构建** | 校验两个 Go 程序的架构、权限和 SHA256，通过后默认复用。首次构建、清单不符或选择重建时，先运行依赖校验、普通测试、`-race` 和 `go vet`，再编译。构建测试使用本次选定的 FRPC；只换 FRPC 无需重编译已核验的 Go 程序。 |
| **3. 工作镜像** | 已有 `build/frp-pi.img` 时，可继续使用或重新拷贝。新拷贝时请输入 `.img` 或 `.img.xz` 的完整文件路径，例如 `/opt/images/raspios-arm64-lite.img.xz`，不加引号，支持空格。新副本未验收前，不删除旧镜像。 |
| **4. 注入配置** | 校验通过的镜像可复用，也可在副本上重新注入。如果新 FRPC 与镜像内程序不同，必须重新注入。需替换托管内容时，须显式选 `2`。已有有效 HTTPS 地址可回车沿用，否则填写已联调的非占位地址。私有 CA 可回车保留，输入新 PEM 路径替换，或输入 `NONE` 移除；没有旧 CA 时可回车跳过。 |
| **5. 压缩校验** | 压缩包与工作镜像一致时，可复用或重新压缩；不一致时不可复用。新包通过完整性及解压摘要校验后才发布，旧包和摘要归档到 `build/.archive-时间-随机值/`。 |

脚本只向临时副本的**唯一标签为 `rootfs` 的 ext4 分区**写入，不修改源镜像。先核验注入结果、卸载、确认 loop 已释放，才发布或替换工作镜像；请在 `build/` 所在文件系统留出完整副本和新压缩包所需空间。若只在压缩阶段取消或失败，已核验的工作镜像会保留，但与它不匹配的旧压缩包无法通过烧录检查。交付文件为 `build/frp-pi.img.xz` 和 `build/frp-pi.img.xz.sha256`。打包会拒绝验证专用标记及占位地址；通过打包检查不等于配置服务联调通过。

只有在工作镜像通过检查后，才在 `build/` 发布 `frpc-linux-arm64` 和 `frpc-linux-arm64.sha256`；在此之前取消或注入失败，保留原工作镜像和原 FRPC。手工注入后，运行向导并选择同一个 FRPC 文件，让缓存与镜像匹配。

仅检查已生成文件；不询问、不构建、不导入、不注入，也不依赖当初输入的源路径。历史镜像在新版缓存尚不存在时仍可使用原 `assets/frpc-linux-arm64` 核验；如果缓存已存在但损坏，预检会失败，不会回退。

```bash
if ! ./script/host/pack-image.sh --check; then
  echo '请按上方只读核验提示处理。' >&2
fi
```

### 3.2 可选：安装 Raspberry Pi Imager

默认烧录方式为 `dd`，**无需安装 Imager**。如需选择 Imager，先在 x86_64 Ubuntu 宿主机运行以下命令；脚本不会自动安装软件，也不会覆盖已有 AppImage。下载地址和 CLI 用法见 [Raspberry Pi 官方软件页](https://www.raspberrypi.com/software/)及[Imager 文档](https://www.raspberrypi.com/documentation/computers/imager.html)。

```bash
if bash <(cat <<'FRP_IMAGER_INSTALL_BASH'
set -euo pipefail
[[ "$(uname -m)" == x86_64 ]] || { echo '此 AppImage 安装示例仅适用 x86_64' >&2; exit 1; }
sudo apt-get update
sudo apt-get install -y libfuse2
mkdir -p "$HOME/.local/opt"
IMAGER="$HOME/.local/opt/rpi-imager.AppImage"
if [[ ! -e "$IMAGER" && ! -L "$IMAGER" ]]; then
  TMP_IMAGER="$(mktemp "$HOME/.local/opt/.rpi-imager.XXXXXX.AppImage")"
  trap 'rm -f -- "$TMP_IMAGER"' EXIT
  curl --fail --location --retry 3 --output "$TMP_IMAGER" \
    'https://downloads.raspberrypi.com/imager/imager_latest_amd64.AppImage'
  chmod 0755 "$TMP_IMAGER"
  "$TMP_IMAGER" --version
  ln -- "$TMP_IMAGER" "$IMAGER"
fi
"$IMAGER" --version
FRP_IMAGER_INSTALL_BASH
); then
  echo 'Imager 可用'
else
  echo 'Imager 安装失败；可排查后重试，或使用默认 dd' >&2
fi
```

### 3.3 选择 USB 整盘并烧录

将目标 U 盘或 microSD 读卡器插入宿主机。脚本会列出带 `/dev/disk/by-id/usb-*` 稳定链接的 **USB 整盘**、容量、型号及序列号；按编号选择。**分区、`/dev/loopN`、宿主系统盘和无 by-id 链接的设备不可作为目标。**如果目标盘或其分区已挂载，请人工核对后卸载；烧录脚本不会挂载或自动卸载 USB 目标。

除第 0 节的依赖外，FAT32 快速格式化和核验需要 `dosfstools`。脚本不读取旧文件系统的内容，不需要为烧录安装 `ntfs-3g` 或 `e2fsprogs`。

```bash
sudo apt-get install -y dosfstools
```

```bash
if ! ./script/host/burn-image.sh; then
  echo '烧录向导已退出；请查看上方“影响”和“下一步”。' >&2
fi
```

1. **选择方式和目标盘。** 回车选 `dd`，选 `2` 用已安装的 Imager。设备编号输错时可重输；没有设备时，连接后按回车重扫。有挂载或写保护时，处理后输入 `r` 刷新。
2. **核对目标。** 脚本检查设备身份、容量、写保护、系统盘、挂载状态和分区布局。不会在格式化前全盘读取，也不会挂载旧文件系统或检查是否有文件。
3. **确认格式化。** 无论介质是否为空，都必须输入 `FORMAT <屏幕显示的整盘路径>`。复核通过后才会清除旧签名、快速格式化整盘为 FAT32，并核验结果。不确认就不格式化，也不烧录。脚本不备份；快速格式化不是安全擦除。若格式化后取消烧录，介质会保持已格式化状态。[Ubuntu FAT 格式化手册](https://manpages.ubuntu.com/manpages/jammy/man8/mkfs.vfat.8.html)
4. **再次确认烧录。** 格式化核验通过后，输入屏幕显示的完整整盘路径（不加 `FORMAT`）。设备身份或分区布局发生变化时，确认作废。整盘镜像会覆盖临时 FAT32；`dd` 刷新缓存后读回与镜像等长的字节并比对 SHA256，Imager 使用 `--cli --sha256` 及其默认写后校验。[GNU dd 手册](https://man7.org/linux/man-pages/man1/dd.1.html)

任一确认输错时可重输，也可输入 `r` 返回列表，按 `Ctrl+C` 取消。无法确认系统盘或挂载状态，或镜像、格式化、写入与写后校验中任一步失败，脚本都会停止，不自动重试破坏性操作。

以脚本显示的阶段和「影响」为准：`未向当前目标介质写入数据` 表示未修改当前盘；`目标介质可能已被部分修改` 表示格式化未完成；`目标介质已格式化，未烧录镜像` 表示不能用作启动盘；`镜像写入已结束，但写后校验未通过` 表示不得使用介质。Imager 报错时无法确认写入或校验是否完成，同样不得使用。只有显示 `[信息][5/5 写后校验] 烧录完成` 才进入安全移除与真机验收。

只做镜像与压缩包预检、**不选择或写入 USB**：

```bash
./script/host/burn-image.sh --check
```

### 3.4 常见失败与下一步

| 输出或现象 | 处理方法 |
| --- | --- |
| `找不到可用于核验镜像的 FRPC 缓存`、`FRPC 缓存或 SHA256 校验失败` | 运行打包向导，输入正确的 Linux arm64 FRPC 完整路径；如果缓存路径异常（例如符号链接），先人工核对并移走异常路径。 |
| `工作镜像不存在` | 退出只读预检后，运行第 3.1 节的打包命令，输入源 `.img` 或 `.img.xz` 的完整路径。 |
| `副本注入失败`、`源镜像解压失败` | 检查输出中的具体原因：构建产物、配置服务地址、CA、源文件完整性或磁盘空间。修复后重新运行第 3.1 节。 |
| `发布未完成，将尝试回滚`、`回滚操作未全部完成` | 核对提示的恢复目录及产物摘要。回滚失败时不能假定原产物已恢复；不要用这批文件烧录。 |
| `rootfs 仍挂载`、`残留 loop`、`清理失败` | 使用 `findmnt -T build/mnt`、`sudo losetup -l -O NAME,BACK-FILE` 核对；只对本镜像映射先卸载、后释放 loop。不要解除其他镜像或系统 loop。 |
| `验证专用镜像标记`、`占位地址` | 按第 2 节用真实且已验证兼容的 HTTPS 地址**完整挂载并重新注入**；已有托管内容不同时加 `-replace`。验收镜像配置后，人工归档验证标记，再重新打包。不要只删除标记。 |
| `现有压缩产物不完整或与当前镜像不一致` | 核对镜像是否刚更新；在步骤 5 选 `2` 重建，旧文件在新包通过校验后归档。 |
| `未发现可选的 USB 整盘` | 用 `lsblk -p -o PATH,TYPE,TRAN,SIZE,MODEL,SERIAL,MOUNTPOINTS` 和 `ls -l /dev/disk/by-id/usb-*` 核对读卡器、连接线和稳定链接；重新连接后按回车重扫。 |
| `lsblk: unknown column: START` | 宿主机运行的是依赖 `START` 列的旧版烧录脚本。更新 `script/host/burn-image.sh` 后重试；新版从内核 sysfs 读取起始扇区，不需要升级 `util-linux` 或先格式化 U 盘。选择设备时只输入当次列表的编号。 |
| `无法确认分区 … 的起始扇区` | 先用 `lsblk -bnrpo PATH,TYPE,MAJ:MIN,SIZE` 核对目标，再检查对应的 `/sys/dev/block/<MAJ:MIN>/start`；如果设备重新枚举或该值不可读，重新连接设备。不要跳过布局校验继续烧录。 |
| `目标盘或其分区仍处于挂载状态` | 根据脚本列出的实际挂载点，人工核对后在另一个终端执行 `sudo umount <挂载点>`，回到脚本输入 `r` 刷新后重选。 |
| `目标容量不足`、`写保护`、`目标盘状态或布局未通过复核` | 更换或重新插入介质。如果仍在选择菜单，输入 `r` 刷新；如果脚本已退出，重新运行。从列表选择并重新确认，不复用之前的设备路径。 |
| `格式化确认失效`、`烧录确认失效` | 目标身份或分区布局未通过复核。请重新连接并从当前列表选择，不要复用旧确认。 |
| `快速格式化失败`、`格式化结果未通过校验` | 不会烧录；介质可能已被部分修改。检查 `dosfstools`、设备占用和 I/O，必要时更换介质。 |
| `镜像解压或 dd 写入失败`、`写后 SHA256 不匹配` | 不使用该介质；检查 `dmesg`、读卡器及 USB 连接，必要时更换介质并重新完整烧录。 |

验证标记仅在**重新注入、核对镜像内真实地址和构建产物、确认服务接口兼容**后才可归档。归档命令不会覆盖旧备份；归档后重新执行 3.1 打包：

```bash
MARKER=build/VALIDATION_ONLY_DO_NOT_FLASH.txt
BACKUP="build/VALIDATION_ONLY_DO_NOT_FLASH.checked.$(date -u +%Y%m%dT%H%M%SZ).txt"
if [[ -e "$MARKER" || -L "$MARKER" ]]; then
  if [[ -e "$BACKUP" || -L "$BACKUP" ]]; then
    echo "备份路径已存在，未归档：$BACKUP" >&2
  elif mv -- "$MARKER" "$BACKUP"; then
    echo "验证标记已归档：$BACKUP"
  else
    echo "归档失败；检查 build/ 权限和空间，标记仍需核对" >&2
  fi
fi
```
任何脚本失败都只退出其 Bash 子进程，不会主动关闭 SSH；若登录 Shell 自己启用了 `set -e`，请使用上面的 `if bash ...; then ...; else ...; fi` 包装方式，不要 `source` 脚本。压缩包及宿主机读回校验不能替代真实树莓派启动、网络和 HTTPS 配置服务联调验收。
## 4. 设备首次启动的完整状态流程

设备端程序路径为 `/usr/local/bin/frp-init`。`firstrun`、`firstboot`、`refresh`、`uninstall` 四个变更子命令均须由 root 运行，并使用 `/run/frp-init/lock` 串行执行，避免人工命令与定时任务同时修改配置。锁文件留到重启，进程退出时释放文件锁。只读的 `status` 同样要求 root，但不获取操作锁。

| 阶段与触发器 | Go 实际操作 | 成功状态 / 失败重试 |
| --- | --- | --- |
| `frp-init-firstrun.service` → `frp-init firstrun` | 生成一次 `zcckj-` 加 24 位标识的主机名、`user_...` sudo 用户及两组密码；设置主机名、`Asia/Shanghai`、SSH 密码登录和禁止 root SSH 登录、keepalive、`ll` 别名；必要时安装 SSH/sudo；写入并启用 `firstboot.timer`。 | 写 `/var/lib/frp-init/firstrun.done`，禁用自身服务。失败时 systemd 间隔约 1 分钟重试，复用已保存的凭证；重入时可修复缺失的首启 timer。单次服务超时 30 分钟。 |
| `firstboot.timer` → `firstboot.service` → `frp-init firstboot` | 定时器启用 **30 秒后**首次触发，之后按上次服务**结束**时间约每 1 分钟重试；先检查 FRPC 版本，再向 `/api/config/init` 拉取 TOML，写 `/etc/frp/frpc.toml`（`0600`），安装并检查 FRPC、刷新定时器和守护单元。 | FRPC 活跃、刷新定时器已启用、守护状态与配置一致后写 `/etc/frp/.firstboot_done`，然后清理临时凭证和首启单元。单次 HTTP 最多 3 次、间隔 3 秒；版本不符或凭证缺失直接报错，不生成新身份。单次服务超时 10 分钟。 |
| `frpc-watchdog.service` → `frp-init watchdog` | 有合规 `metricsServer` 时启用并启动，每 15 秒检查本机 `/metrics`；缺失、关闭或不合规时，守护不运行、不开机启动。配置刷新提交后自动启停。 | 不依赖外网或业务代理；恢复尝试至少间隔 5 分钟。在配置替换或回滚未确认时不干预。 |
| `refresh_frpc_config.timer` → `.service` → `frp-init refresh` | 开机后和每日触发，最多随机延迟 1 小时；向 `/api/config/update` 拉取 TOML。内容不变则不重启；变更前写 `.bak` 与 `.refresh_pending`，再原子替换、重启并检查 FRPC。 | 失败时回滚旧配置；未完成的事务在下次请求前先恢复并检查服务。单次 HTTP 最多 5 次、间隔 10 秒；服务失败后每 15 分钟重试，成功后仍按开机/每日计划运行。单次服务超时 10 分钟。 |
| 管理员执行 `frp-init uninstall` | 停用相关 systemd 单元，删除本工具安装的程序、FRPC 配置、连接参数、临时凭证、完成标记与别名文件，并移除系统 Shell 启动文件中本工具的加载段。 | 重复卸载允许文件已不存在；若无法确认仍存在的单元已停止，或无法安全移除加载段，则报错并保留程序文件，待修复后重试。 |

`firstrun` 在 `/etc/profile.d/frp-init-aliases.sh` 定义 `ll='ls -l --color=auto'`，并在 `/etc/profile` 与 `/etc/bash.bashrc` 加入可回滚的加载段，使所有用户（包括 root）的**新登录与新启动的交互式 Bash**可用。已有终端需重新登录或启动新的 Bash；非交互命令、其他 Shell 不在此保证范围内，用户自己的启动文件仍可覆盖系统别名。升级已完成首启的设备后，可运行 `sudo /usr/local/bin/frp-init firstrun` 补齐加载段；该命令不会重新生成凭证。卸载仅移除本工具标记的加载段，保留管理员的其他 Shell 配置。

新主机名将 6 字节 MAC、Unix 毫秒时间戳和 10 字节密码学随机数混合，经 SHA-256 后取前 18 字节，使用无填充 URL-safe Base64 编码并转为小写；不符合 DNS 主机名字符规则时重新取随机数。此规则使碰撞概率极低，但离线生成不能保证绝对零碰撞。没有可用 MAC 时首次生成凭证会失败并等待重试；已保存的旧版 `zcckj-xxxx` 主机名保持不变。

`/var/lib/frp-init/credentials.json`（`0600`）只在首启成功前保存临时明文凭证。失败重试会复用它；首次配置成功后即删除，程序**没有找回随机密码的命令**。不要在首启失败时手动删除此文件，也不要将内容写入日志或工单。已设置到系统的账号和密码不会因删除此文件而撤销。

HTTP 连接失败、408/429/5xx 以及无效 TOML 会在单次服务执行内按上表次数重试；其他 4xx 立即报错，等待期间收到停止信号会取消后续请求。`/etc/frp/.refresh_pending`（`0600`）表示配置替换尚未确认完成：程序保留 `.bak`，下次运行**先验证旧/新文件摘要、恢复旧配置并确认 FRPC 活跃**，才继续请求新配置。回滚或服务检查仍失败时会保留恢复材料并继续报错，不能将内容相同视为成功。不要手动删除 pending 或覆盖 `.bak`；先查看 journal 和文件状态，再修复系统故障并重试。

## 5. 在设备上验收

用预先准备的管理账号登录设备，运行：

```bash
sudo /usr/local/bin/frp-init status
sudo test -f /var/lib/frp-init/firstrun.done && echo '本地初始化完成'
sudo test -f /etc/frp/.firstboot_done && echo 'FRPC 首启完成'
sudo test -s /etc/frp/frpc.toml && echo 'FRPC 配置已写入'
sudo test ! -e /var/lib/frp-init/credentials.json && echo '临时凭证已清理'
sudo systemctl is-active frpc.service
sudo systemctl is-enabled frpc.service refresh_frpc_config.timer
sudo systemctl show frpc-watchdog.service -p ActiveState -p UnitFileState
sudo systemctl list-timers --all refresh_frpc_config.timer
sudo test ! -e /etc/frp/.refresh_pending && echo '无待恢复刷新事务'
sudo systemd-analyze verify /etc/systemd/system/frpc.service \
  /etc/systemd/system/frpc-watchdog.service \
  /etc/systemd/system/refresh_frpc_config.service \
  /etc/systemd/system/refresh_frpc_config.timer
sudo journalctl -u frp-init-firstrun.service -u firstboot.service \
  -u frpc.service -u frpc-watchdog.service -u refresh_frpc_config.service -b --no-pager
```

全部完成后应看到两个完成标记、非空 FRPC 配置、`frpc.service` 为 `active`，FRPC 和刷新定时器为 `enabled`，且临时凭证已不存在。守护在有合规指标配置时应为 `active/enabled`，未启用指标时应为 `inactive/disabled`。`frp-init-firstrun.service` 成功后会被禁用；`firstboot.service` 和 `.timer` 成功后会被删除，此时查询它们显示未加载是正常现象。首次启动期间可以用 `sudo systemctl list-timers --all firstboot.timer` 观察首启重试。

`frp-init status` 不访问网络，也不等待首启或刷新任务；它读取本地标记、探针配置和 systemd 状态，不输出凭证。守护显示 `not installed`（旧设备未安装）、`disabled`（未运行且未启用）、`running`（守护运行且配置合规）或 `abnormal`（实际状态与预期不符或检查失败）。未启用守护不阻碍 FRPC。首启未完成、服务异常、存在待恢复事务或读取失败时，`overall: unhealthy` 并返回 `1`，否则返回 `0`。最近一次探测与恢复结果以 journal 为准。

### 5.1 FRPC 守护实机验收

使用**新烧录的专用测试树莓派和本地键盘、屏幕**。不要通过 SSH 或 FRP 隧道执行断网、假死测试。仅修改现有测试配置服务对**本台设备**下发的 TOML，先保存 `/api/config/init` 和 `/api/config/update` 的原配置。测试使用可直连的 IPv4/TCP FRPS 和本机无认证的 `127.0.0.1:7501`，不要直接编辑树莓派的 `/etc/frp/frpc.toml`，不要改动其他设备的配置。

#### 1. 首启时关闭指标

**第一次启动前**，让服务端的首启和刷新响应都省略 `metricsServer`，保留其他有效配置。树莓派启动并完成首启后，在**同一个本地 Bash 会话**里逐段执行。先确认 `command -v curl` 有输出；未安装时，在断网测试前运行 `sudo apt-get update && sudo apt-get install -y curl`。

先定义后续命令共用的检查函数。此块只定义函数，不启动或停止服务；没有输出是正常的。

```bash
METRICS_URL=http://127.0.0.1:7501/metrics
REFRESH_TIMER=refresh_frpc_config.timer
REFRESH_SERVICE=refresh_frpc_config.service

fail() { printf '未通过：%s\n' "$*" >&2; exit 1; }

unit_identity() {
  local props pid invocation
  props=$(systemctl show "$1" -p MainPID -p InvocationID) || return 1
  pid=$(sed -n 's/^MainPID=//p' <<< "$props")
  invocation=$(sed -n 's/^InvocationID=//p' <<< "$props")
  [[ "$pid" =~ ^[1-9][0-9]*$ && "$invocation" =~ ^[0-9a-f]{32}$ &&
     "$invocation" != 00000000000000000000000000000000 ]] || return 1
  printf '%s %s\n' "$pid" "$invocation"
}

expect_watchdog() {
  local props
  props=$(systemctl show frpc-watchdog.service -p LoadState -p ActiveState -p UnitFileState) || return 1
  printf '%s\n' "$props"
  grep -Fxq 'LoadState=loaded' <<< "$props" &&
    grep -Fxq "ActiveState=$1" <<< "$props" &&
    grep -Fxq "UnitFileState=$2" <<< "$props"
}

metrics_ok() {
  local body
  body=$(curl --noproxy '*' -fsS --connect-timeout 2 --max-time 3 \
    -w '\nHTTP %{http_code}' "$METRICS_URL") || return 1
  [[ "${body##*$'\n'}" == 'HTTP 200' ]] &&
    grep -Eq '^go_goroutines[[:blank:]]+[0-9]' <<< "$body"
}

metrics_transport_is() {
  local code rc=0
  code=$(curl --noproxy '*' -s --connect-timeout 2 --max-time 3 \
    -o /dev/null -w '%{http_code}' "$METRICS_URL") || rc=$?
  printf '/metrics: curl exit=%s HTTP=%s\n' "$rc" "$code"
  [[ "$rc" == "$1" && "$code" == 000 ]]
}

journal_cursor() {
  sudo -n journalctl -b -n 1 -o cat --show-cursor --no-pager |
    sed -n 's/^-- cursor: //p'
}

watchdog_since() {
  sudo -n journalctl -b -u frpc-watchdog.service -o cat --no-pager --after-cursor="$1"
}

wait_for_recovery_cooldown() {
  local marker=/run/frp-init/watchdog-last-recovery before after
  before=$(sudo -n sh -c 'if [ -e "$1" ]; then cat -- "$1"; fi' sh "$marker") || return 1
  [[ -n "$before" ]] || return 0
  echo '本次启动有过恢复记录，保守等待 305 秒，不删除冷却记录。'
  sleep 305
  after=$(sudo -n sh -c 'if [ -e "$1" ]; then cat -- "$1"; fi' sh "$marker") || return 1
  [[ "$before" == "$after" ]]
}
```

记录刷新定时器的原状态并暂停它，后续仅手动触发刷新。故障测试命令在子 Shell 中执行；出现 `未通过` 时不要进入下一步。

```bash
# 重试时不要用已经暂停后的状态覆盖最初记录。
if [[ -z "${TIMER_BEFORE:-}" ]]; then
  TIMER_BEFORE=$(systemctl show "$REFRESH_TIMER" -p ActiveState --value) || TIMER_BEFORE=
fi
(
  set -euo pipefail
  command -v curl >/dev/null || fail '请先安装 curl'
  sudo -v
  sudo -n test -f /etc/frp/.firstboot_done || fail '首启未完成；查看 firstboot.service 日志'
  [[ "$TIMER_BEFORE" == active || "$TIMER_BEFORE" == inactive ]] ||
    fail '无法确认刷新定时器的原状态'
  printf '刷新定时器原运行状态：%s（请记录，用于收尾）\n' "$TIMER_BEFORE"
  sudo -n systemctl stop "$REFRESH_TIMER"
  [[ "$(systemctl show "$REFRESH_TIMER" -p ActiveState --value)" == inactive ]] ||
    fail '刷新定时器没有停止'
  [[ "$(systemctl show "$REFRESH_SERVICE" -p ActiveState --value)" == inactive ]] &&
    sudo -n test ! -e /etc/frp/.refresh_pending ||
    fail '有刷新未完成；先查看刷新日志，不要中断事务或删除恢复文件'
  systemctl is-active --quiet frpc.service || fail 'FRPC 未运行'
  expect_watchdog inactive disabled || fail '检查首启是否安装了守护，且服务端尚未开启指标'
  metrics_transport_is 7 || fail '预期连接被拒绝；检查是否有其他服务占用 7501 端口'
  echo '通过：首启没有启用守护，FRPC 正常运行'
)
```

预期：守护为 `LoadState=loaded`、`ActiveState=inactive`、`UnitFileState=disabled`；探针为 `curl exit=7 HTTP=000`。若单元是 `not-found`，这是未安装守护，不能算通过；核对镜像版本及首启日志。

#### 2. 刷新开启指标，守护自动启动

在服务端给该设备的 **`/api/config/update`** 响应加入以下 TOML 表，其他配置保持不变。发布该设备的新配置后再执行命令，不要手动启动守护。

```toml
[metricsServer]
addr = "127.0.0.1"
port = 7501
pprofEnable = false
```

```bash
(
  set -euo pipefail
  sudo -v
  cursor=$(journal_cursor) && [[ -n "$cursor" ]] || fail '无法记录 journal 游标'
  sudo -n systemctl start "$REFRESH_SERVICE" || fail '刷新失败；查看 refresh_frpc_config.service 日志'
  sudo -n test ! -e /etc/frp/.refresh_pending || fail '刷新尚未提交'
  expect_watchdog active enabled || fail '守护没有随配置刷新自动启动'
  status_rc=0
  status=$(sudo -n /usr/local/bin/frp-init status) || status_rc=$?
  printf '%s\n' "$status"
  [[ "$status_rc" == 0 || "$status_rc" == 1 ]] &&
    grep -Fxq 'frpc-watchdog.service: running' <<< "$status" ||
    fail '守护状态不是 running'
  # 守护对新进程有至少 60 秒宽限；等待本轮首次成功探测。
  for ((i=0; i<20; i++)); do
    logs=$(watchdog_since "$cursor") || fail '无法读取本轮守护日志'
    if grep -Fq 'FRPC watchdog probe is responding' <<< "$logs" && metrics_ok; then
      echo '通过：刷新自动启用了守护，/metrics 返回 HTTP 200 和 go_goroutines'
      exit 0
    fi
    sleep 5
  done
  fail '没有观察到正常探测；核对服务端 TOML、监听地址、端口和认证设置'
)
```

预期：守护为 `active/enabled`，状态行显示 `running`，本轮 journal 出现 `FRPC watchdog probe is responding`。测试中刷新定时器被有意暂停，`frp-init status` 可因定时器不活跃而返回 `overall: unhealthy`（退出码 1）；不要为使整体状态变绿而恢复定时器。如果本轮探针没有成功，先看 `frpc-watchdog.service` 和 `frpc.service` 的 journal，修正配置后重试。

#### 3. 断网不误重启

确认已通过上一步。此例使用 FRPC 实际连接的**测试 FRPS 的 IPv4 地址及 TCP 端口**作为断网对照。测试开始后物理拔掉树莓派的网线，并断开 Wi-Fi、移动热点等备用出口；保持本机回环接口不变。断网期间不触发配置刷新。

```bash
(
  set -euo pipefail
  sudo -v
  read -r -p '请输入实际测试 FRPS 的 IPv4 地址：' frps_ip </dev/tty || fail '未输入 FRPS 地址'
  read -r -p '请输入实际测试 FRPS 的 TCP 端口：' frps_port </dev/tty || fail '未输入 FRPS 端口'
  [[ "$frps_ip" =~ ^([0-9]{1,3}\.){3}[0-9]{1,3}$ && "$frps_ip" != 127.* &&
     "$frps_port" =~ ^[1-9][0-9]{0,4}$ && "$frps_port" -le 65535 ]] ||
    fail '请使用非回环的 FRPS IPv4 地址及有效端口'
  frps_reachable() {
    timeout 3 bash -c 'exec 3<>"/dev/tcp/$1/$2"' _ "$frps_ip" "$frps_port" 2>/dev/null
  }
  wait_for_recovery_cooldown || fail '等待中又发生恢复，请先排查并重新建立基线'
  sudo -v
  expect_watchdog active enabled && metrics_ok && frps_reachable ||
    fail '基线未通过；先确认 FRPS 在线且本机指标正常'
  original=$(unit_identity frpc.service) || fail '无法记录 FRPC 的 MainPID 和 InvocationID'
  watcher=$(unit_identity frpc-watchdog.service) || fail '无法记录守护进程身份'
  cursor=$(journal_cursor) && [[ -n "$cursor" ]] || fail '无法记录 journal 游标'
  printf '断网前 FRPC MainPID / InvocationID：%s\n' "$original"
  read -r -p '拔掉网线并断开所有备用出口后按回车：' _ </dev/tty || fail '断网测试已取消'
  ip -br link
  for ((i=0; i<=12; i++)); do
    if frps_reachable; then fail 'FRPS 仍可达；核对是否还有其他出口'; fi
    metrics_ok || fail '断网期间本机 /metrics 未正常响应'
    [[ "$(unit_identity frpc.service)" == "$original" &&
       "$(unit_identity frpc-watchdog.service)" == "$watcher" ]] ||
      fail '断网期间 FRPC 或守护进程身份发生变化'
    if (( i < 12 )); then sleep 10; fi
  done
  logs=$(watchdog_since "$cursor") || fail '无法读取本轮守护日志'
  if grep -Fq 'FRPC watchdog requested recovery' <<< "$logs"; then
    fail '守护在断网期间发起了恢复；请保存本轮日志'
  fi
  echo '通过：断网至少 120 秒，指标正常，FRPC 和守护进程均未更换'
  read -r -p '重新接好网络，待网络恢复后按回车：' _ </dev/tty || fail '请手动恢复网络'
  frps_reachable || fail 'FRPS 尚不可达；恢复链路后再进入假死测试'
)
```

预期：断网期间测试 FRPS 不可达，`/metrics` 每次均正常，主进程身份不变且本轮没有恢复请求。如失败或取消，先**接回网络**，确认 FRPS 可达，再查看 `sudo journalctl -b -u frpc.service -u frpc-watchdog.service --no-pager`。若是 FRPC 自行退出并被 systemd 拉起，和守护发起重启是不同故障，本轮仍不能判为通过。

#### 4. 假死后由守护恢复

网络已恢复且 FRPC 正常后再执行。本块只暂停 `frpc.service` 的主进程，不停服务、不重启设备。失败或取消时，只有仍匹配原 `MainPID` 和 `InvocationID` 才自动发送 `SIGCONT`。

```bash
(
  set -euo pipefail
  sudo -v
  wait_for_recovery_cooldown || fail '等待中又发生恢复，请先排查'
  sudo -v
  expect_watchdog active enabled && metrics_ok || fail '假死测试前守护与指标必须正常'
  original=$(unit_identity frpc.service) || fail '无法确认 FRPC 主进程'
  cursor=$(journal_cursor) && [[ -n "$cursor" ]] || fail '无法记录 journal 游标'
  resume_original() {
    local rc=$? current
    trap - EXIT INT TERM
    if current=$(unit_identity frpc.service) && [[ "$current" == "$original" ]]; then
      if sudo -n /bin/kill -CONT "${original%% *}"; then
        echo '清理：已恢复仍匹配原身份的 FRPC 主进程。' >&2
      else
        echo '清理失败：请在本地核对原进程身份后恢复，不要继续验收。' >&2
        rc=1
      fi
    fi
    exit "$rc"
  }
  trap resume_original EXIT
  trap 'exit 130' INT
  trap 'exit 143' TERM
  [[ "$(unit_identity frpc.service)" == "$original" ]] || fail 'FRPC 已更换，未发送暂停信号'
  sudo -n systemctl kill --kill-whom=main --signal=SIGSTOP frpc.service ||
    fail '无法暂停 FRPC 主进程'
  metrics_transport_is 28 && [[ "$(unit_identity frpc.service)" == "$original" ]] ||
    fail '没有同时观察到原进程仍在和 /metrics 超时'
  printf '已暂停 FRPC MainPID / InvocationID：%s\n' "$original"

  deadline=$((SECONDS + 120))
  while (( SECONDS < deadline )); do
    if current=$(unit_identity frpc.service) &&
       [[ "${current%% *}" != "${original%% *}" && "${current#* }" != "${original#* }" ]] &&
       systemctl is-active --quiet frpc.service && metrics_ok; then
      logs=$(watchdog_since "$cursor") || fail '无法读取本轮守护日志'
      printf '%s\n' "$logs"
      for n in 1 2 3; do
        grep -Eq "FRPC watchdog did not receive a local response.*consecutive_failures=$n([[:space:]]|$)" <<< "$logs" ||
          fail '日志未记录本轮连续 3 次探测失败'
      done
      grep -Eq 'FRPC watchdog requested recovery.*action=restart([[:space:]]|$)' <<< "$logs" ||
        fail '未能证明是守护发起重启'
      trap - EXIT INT TERM
      printf '通过：守护恢复了 FRPC，新 MainPID / InvocationID：%s；/metrics 正常\n' "$current"
      exit 0
    fi
    sleep 4
  done
  watchdog_since "$cursor" >&2 || true
  fail '120 秒内未观察到守护恢复；检查宽限期、冷却记录和守护日志'
)
```

预期：暂停后为 `curl exit=28 HTTP=000`，并且 FRPC 的身份未变；随后日志记录连续失败 1、2、3 次和 `action=restart`，新 FRPC 的身份变化，指标恢复。如果清理失败，先在本地运行 `systemctl show frpc.service -p MainPID -p InvocationID`，仅在仍与暂停前记录一致时执行 `sudo systemctl kill --kill-whom=main --signal=SIGCONT frpc.service`。手工恢复只用于排障，不算本轮通过。[systemctl 信号选项](https://www.freedesktop.org/software/systemd/man/latest/systemctl.html#--kill-whom=) · [journal 游标选项](https://www.freedesktop.org/software/systemd/man/latest/journalctl.html#--after-cursor=)

#### 5. 刷新关闭指标，守护自动停止并禁用

把该设备 `/api/config/update` 返回的现有 `[metricsServer]` 表替换为以下内容（不要追加第二个同名表）。发布后执行：

```toml
[metricsServer]
addr = "127.0.0.1"
port = 0
pprofEnable = false
```

```bash
(
  set -euo pipefail
  sudo -v
  sudo -n systemctl start "$REFRESH_SERVICE" || fail '刷新失败；查看刷新日志'
  sudo -n test ! -e /etc/frp/.refresh_pending || fail '刷新尚未提交'
  systemctl is-active --quiet frpc.service || fail 'FRPC 未保持运行'
  expect_watchdog inactive disabled || fail '守护未随配置自动停止并禁用'
  metrics_transport_is 7 || fail '指标端口仍可达；检查实际生效配置和端口占用'
  echo '通过：关闭指标后守护自动停止并禁用，FRPC 正常运行'
)
```

预期：FRPC 仍为 `active`，守护回到 `inactive/disabled`，指标连接被拒绝。失败时查看 `refresh_frpc_config.service` 和 `frpc-watchdog.service` 的 journal，不要手动停用守护来代替验收。

**收尾（成功、失败或中途取消均需执行）**：确认网络已恢复、没有被暂停的原 FRPC 进程；先在服务端恢复该测试设备的原始首启与刷新配置，再执行下面的命令。若当前正在处理刷新恢复事务，先完成故障处理。

```bash
(
  set -euo pipefail
  sudo -v
  case "${TIMER_BEFORE:-}" in
    active|inactive) ;;
    *) fail '未记录原定时器状态，请先人工确认，不要猜测' ;;
  esac
  sudo -n systemctl start "$REFRESH_SERVICE" || fail '恢复原配置失败；修复后重试收尾'
  if [[ "$TIMER_BEFORE" == active ]]; then
    sudo -n systemctl start "$REFRESH_TIMER"
  else
    sudo -n systemctl stop "$REFRESH_TIMER"
  fi
  [[ "$(systemctl show "$REFRESH_TIMER" -p ActiveState --value)" == "$TIMER_BEFORE" ]] ||
    fail '定时器未恢复到原状态'
  systemctl show "$REFRESH_TIMER" -p ActiveState -p UnitFileState
  echo '收尾完成：已刷新回原配置，定时器已恢复原运行状态'
)
```

预期：恢复原始 FRPC 配置，刷新定时器的运行状态与测试前一致，开机启用设置未改动。若刷新失败，先核对网络、服务端原配置和回滚状态，再重试收尾。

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
sudo /usr/local/bin/frp-init status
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

### FRPC 守护：服务端配置与维护

仅新版镜像首启会安装守护单元；没有该单元的旧设备执行刷新时不会自动安装。要启用守护，让配置服务在 `/api/config/init` 或 `/api/config/update` 的 TOML 中下发 [`metricsServer`](https://github.com/fatedier/frp/blob/v0.72.0/conf/frpc_full_example.toml)。新旧设备并存时，按请求里的 `version` 参数区分，仅向支持该字段的客户端下发。设备不会改写下发的 TOML：

```toml
[metricsServer]
addr = "127.0.0.1"
port = 7501
# 可选：以下两项必须同时配置，或同时省略。正式部署应给每台设备使用独立口令。
# user = "frpc-watchdog"
# password = "REPLACE_WITH_A_UNIQUE_DEVICE_SECRET"
pprofEnable = false
```

守护只接受 `127.0.0.1`（地址可省略）、端口 `1–65535`、本机 HTTP，以及无认证或成对配置的用户名和口令；不启用 TLS 或 pprof。缺少该表、端口为 `0` 或配置不合规时，守护停止并禁用，FRPC 不受守护状态影响。刷新成功启用指标后会自动启动守护，无需重启树莓派。不要把指标端口暴露到局域网，也不要将其映射成 FRP 代理。

探测使用本机 `GET /metrics`，要求返回 HTTP 200 和有效的 Go 运行时指标，如 [`go_goroutines`](https://github.com/fatedier/frp/blob/v0.72.0/pkg/metrics/text/runtime.go)；不检查 FRPS 在线或代理是否可用。启动或换进程后至少等 60 秒；每次探测最多 3 秒，连续 3 次连接失败或超时才重启。认证、路径和响应格式异常只告警。守护每次恢复尝试至少间隔 5 分钟；FRPC 退出仍由 systemd 原有策略处理。

```bash
sudo /usr/local/bin/frp-init status
sudo journalctl -u frpc-watchdog.service -u frpc.service -b -n 100 --no-pager
```

如果守护未启用或报告探针异常，先核对服务端 TOML、端口、认证和 FRPC 版本；修正后运行 `sudo systemctl start refresh_frpc_config.service` 或等待自动刷新。维护时先停止刷新定时器和刷新服务，再停守护，避免刷新重新启动守护。通过 FRPC 隧道管理时，请改用本地终端或独立管理链路执行。

```bash
# 暂停
sudo systemctl stop refresh_frpc_config.timer
sudo systemctl stop refresh_frpc_config.service
sudo systemctl stop frpc-watchdog.service
sudo systemctl stop frpc.service

# 恢复
sudo systemctl start frpc.service
sudo systemctl start refresh_frpc_config.timer
sudo systemctl start refresh_frpc_config.service  # 按生效配置恢复守护，不强行启动
```

## 8. 卸载与遗留系统设置

```bash
sudo /usr/local/bin/frp-init uninstall
```

命令会**先确认相关单元已停止、清理其他托管文件并成功执行 `daemon-reload`，最后才删除自身二进制**；中途失败时仍可修复后重试。成功后若需再次调用，须从备份重新提供程序。它会清理 Go 版拥有的 systemd 单元、FRPC 程序和配置、刷新恢复材料、服务器连接配置、完成标记及临时凭证，但**不会**删除已创建的系统用户，也不会恢复主机名、时区、root/普通用户密码、SSH 策略或 sudo 权限；`/etc/ssh/sshd_config.d/00-frp-init.conf` 和 `/etc/sudoers.d/<随机用户名>` 也不会自动移除。旧脚本遗留文件不属于本命令的清理范围。若要恢复基础系统设置，请按设备管理流程单独处理。

## 验证范围

仓库自动化测试通过临时 rootfs、模拟系统命令和本机 HTTP(S) 服务验证注入、首启重试、配置校验、刷新回滚、卸载与守护；Linux 上还验证操作锁。宿主机测试不能替代[第 5.1 节的守护实机验收](#51-frpc-守护实机验收)。

2026-12-14 在 Ubuntu 22.04.4 x86_64 宿主机上，以 Raspberry Pi OS Lite arm64 镜像的**未压缩 `.img` 输入分支**完成了一次离线演练：源文件校验与无覆盖复制、loop 分区识别、只读检查 rootfs、注入及相同参数重复注入、文件权限和 systemd 链接核对、先卸载再释放 loop、`xz` 压缩及 SHA256／解压内容校验均通过。还验证了工作镜像或压缩包已存在时会拒绝覆盖，以及第 3 节的验证标记和镜像内占位配置均能阻断烧录。演练使用 `https://config.example.com` 占位地址，产物**不可直接烧录部署**；`.img.xz` 输入分支、`dd`／Imager 实际写盘与写后读回、真实树莓派首启和配置服务器联调未在这次演练中验证。
