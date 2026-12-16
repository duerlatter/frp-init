# 镜像构建与手工注入手册

[返回 README](../README.md) · [部署准备](../README.md#0-部署前确认) · [打包向导](../README.md#2-打包与镜像注入) · [预检与烧录](../README.md#3-预检与烧录)

常规部署使用打包向导。仅在需要安装 Go、核验发布版本、单独构建、排查分区/挂载或手工重注入时使用本手册。除 FRPC 版本验收另有说明外，命令在 Ubuntu 宿主机的项目根目录执行。

## 安装 Go

`go.mod` 的 `go 1.23.3` 是**最低工具链版本**，不要求精确安装 1.23.3。下面按宿主机的 `x86_64`/`aarch64` 架构选择 **Go 1.27.5** 官方包，校验官方 SHA256 后安装到当前用户的 `$HOME/.local/opt/go1.27.5`，不替换系统已有 Go；已经安装了符合要求的工具链时不必重装。整块命令可在当前 Bash 中复制执行：已有目标目录时只验证版本，绝不在旧目录上解压。

```bash
if bash <<'FRP_GO_INSTALL'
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

# 持久保存 PATH；子进程成功退出后同时更新当前会话。
GO_PATH_LINE='export PATH="$HOME/.local/opt/go1.27.5/bin:$PATH"'
touch "$HOME/.profile"
grep -qxF "$GO_PATH_LINE" "$HOME/.profile" || printf '%s\n' "$GO_PATH_LINE" >> "$HOME/.profile"
FRP_GO_INSTALL
then
  export PATH="$HOME/.local/opt/go1.27.5/bin:$PATH"
  hash -r
  command -v go
  go version
  go env GOHOSTOS GOHOSTARCH
else
  echo 'Go 安装或校验失败；修复后再构建。' >&2
fi
```

校验值与安装方式以 [Go 官方下载页](https://go.dev/dl/)和[安装说明](https://go.dev/doc/install)为准；Ubuntu 工具包可在 [Jammy 软件包目录](https://packages.ubuntu.com/jammy/util-linux)、[mount 包页面](https://packages.ubuntu.com/jammy/mount)与 [psmisc 包页面](https://packages.ubuntu.com/jammy/psmisc)核对。若目标目录已存在但版本检查失败，请先检查该目录，**不要**在其上重复解压。后续手工构建命令在项目根目录执行。Windows 可以用于开发和交叉编译，但不能直接运行镜像注入步骤。

## 核验 FRPC 版本和摘要

新镜像必须使用 **FRPC v0.72.0 或以上正式版**的 Linux arm64 二进制（[官方版本与配置说明](https://gofrp.org/en/docs/reference/client-configures/)）。在打包或发布前，先到 **Linux arm64** 环境验证实际要注入的、来源已确认的同一份可执行文件并记录 SHA256：

```bash
bash <<'FRPC_RELEASE_CHECK'
set -euo pipefail
FRPC_FILE='/opt/downloads/frp-linux-arm64/frpc'  # 改为实际待注入文件的绝对路径
[[ "$(uname -s)" == Linux && "$(uname -m)" == aarch64 ]] || { echo '请在 Linux arm64 验证 FRPC 版本' >&2; exit 1; }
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

## 手工构建

**常规打包可由[README 第 2 节的打包向导](../README.md#2-打包与镜像注入)完成。** 向导会校验已有构建产物及 SHA256 清单，也可选择先跑完整测试再重新构建。下方保留手工命令；把 `FRP_TEST_FRPC` 改为实际待注入的 FRPC 文件绝对路径。

以下命令在 **Ubuntu 22.04.4 LTS 的 Bash** 中以普通用户运行，**不使用 `sudo`**。先将 `PROJECT_DIR` 改为本机项目根目录的绝对路径；确认当前 PATH 已包含符合要求的 Go。以下命令在独立 Bash 中使用 `set -e`，任一步失败就停止，不应跳过失败的测试直接构建或烧录。

```bash
bash <<'FRP_MANUAL_BUILD'
set -euo pipefail
PROJECT_DIR=/opt/frp-init  # 修改为本机项目根目录
export FRP_TEST_FRPC='/opt/downloads/frp-linux-arm64/frpc'  # 改为实际 FRPC 文件绝对路径
cd "$PROJECT_DIR"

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
FRP_MANUAL_BUILD
```

`go mod download` 下载 `go.mod` 声明的依赖，`go mod verify` 校验已下载模块；普通测试验证功能，`-race` 测试检查并发数据竞争，`go vet` 执行静态检查。`-race` 需要 C 编译器，请按 [README 的宿主机准备](../README.md#0-部署前确认)安装 `build-essential`；出现依赖下载、测试、竞争检测或静态检查错误时应先排查，不要继续使用旧的 `build/` 产物。

`file` 的前两个结果应为 **Linux AArch64/arm64 ELF**，`build/stage-image` 应为当前 Ubuntu 宿主机架构的 Linux ELF。`sha256sum -c` 的两个结果都应为 `OK`。`build/build-artifacts.sha256` 只记录 Go 产物；FRPC 不是本节编译的第三个程序。Go 测试会检查 `FRP_TEST_FRPC` 指定的二进制，注入工具会在镜像内将它设为可执行。非 arm64 宿主机不能直接运行设备端 `frp-init`，`stage-image` 本身也不会进入镜像。宿主机测试通过不等于真实树莓派验收。

## 手工复制、分区与注入

**常规打包可跳过本节的手工命令。** 完成 [README 的宿主机准备](../README.md#0-部署前确认)并核验 FRPC 后，运行 [打包向导](../README.md#2-打包与镜像注入)即可构建、导入和注入。下方命令用于人工检查分区、排故，或需手工使用 `-replace` 时操作。

本节处理的是**本机 `.img` 文件与 `/dev/loopN` 虚拟磁盘**，不需要插入待烧录的 U 盘或 microSD 读卡器；物理目标盘留到 [README 第 3 节](../README.md#3-预检与烧录)识别。先将 `SOURCE_IMAGE` 改为实际下载文件的绝对路径，支持 `.img.xz` 或 `.img`。命令会检查源文件，展示压缩包的解压后大小及可用空间，然后只创建工作副本 `build/frp-pi.img`；若该文件已存在，立即停止而不覆盖。请确保 `build/` 可用空间至少覆盖解压后的镜像及后续压缩所需空间。

```bash
if bash <(cat <<'FRP_COPY_BASH'
set -euo pipefail
SOURCE_IMAGE='/opt/images/raspios-lite-arm64.img'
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

下面整块命令仍在项目根目录的 **Bash** 中执行。外层通过独立的 `bash` 运行，避免将 `set -euo pipefail` 施加到当前 SSH 登录 Shell：即使某项检查、输入或注入失败，也只退出子进程并保留 SSH 会话。失败时会显示出错的子脚本行号和命令，不能仅凭最后的“退出码 1”判断原因。`losetup` 把工作镜像映射成 `/dev/loopN`，`udevadm settle` 等待分区设备就绪；随后 `lsblk` 列出该镜像的设备路径、分区、文件系统、标签和大小。人工选择属于**本次 loop** 的 rootfs 分区（Raspberry Pi OS Lite 通常为 ext4），先只读挂载并检查 `/etc/os-release`，再以读写方式挂载进行注入。`/dev/loopN` **不是 U 盘**，不得用作烧录目标。失败退出时先卸载 rootfs，再释放 loop；卸载失败则保留 loop 并报错。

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
  sudo mount -o ro,noload "$ROOT_PART" "$ROOTFS"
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

## 清理残留挂载和 loop

如果命令被强制终止，`EXIT` 清理可能没有执行。**已删除的镜像文件仍可能被 loop 占用，此时 `losetup -j 文件路径` 不会列出它。**可在项目根目录运行以下命令：确认挂载来自本工作镜像后再卸载；只解除 backing file 为本工作镜像（或其 `(deleted)` 状态）的 loop。没有残留映射时直接回车跳过。不要对仍挂载或仍有 loop 映射的镜像打包。

```bash
if bash <(cat <<'FRP_CLEANUP_BASH'
set -euo pipefail
IMAGE="$PWD/build/frp-pi.img"
MNT="$PWD/build/mnt"
[[ ! -L "$MNT" ]] || { echo "挂载点是符号链接，停止：$MNT" >&2; exit 1; }
check_backing() {
  local backing
  backing="$(sudo cat "/sys/block/$1/loop/backing_file")" || return 1
  [[ "$backing" == "$IMAGE" || "$backing" == "$IMAGE (deleted)" ]] || {
    echo "所选 loop 不属于本工作镜像：$backing" >&2
    return 1
  }
}
if mountpoint -q "$MNT"; then
  SOURCE="$(findmnt -nr -o SOURCE --mountpoint "$MNT")"
  [[ "$SOURCE" =~ ^/dev/(loop[0-9]+)p[0-9]+$ ]] || {
    echo "挂载源不是本手册创建的 loop 分区，未卸载：$SOURCE" >&2
    exit 1
  }
  check_backing "${BASH_REMATCH[1]}"
  sudo umount -- "$MNT"
fi
sudo losetup -j "$IMAGE"
sudo losetup -l -O NAME,BACK-FILE
read -r -p '如有本镜像的残留映射，输入其完整 /dev/loopN 路径；没有则直接回车：' LOOP_CLEANUP </dev/tty
if [[ -n "$LOOP_CLEANUP" ]]; then
  [[ "$LOOP_CLEANUP" =~ ^/dev/loop[0-9]+$ ]]
  check_backing "${LOOP_CLEANUP##*/}"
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
! mountpoint -q "$MNT"
[[ -z "$(sudo losetup -j "$IMAGE")" ]]
if sudo losetup -l -n -O BACK-FILE | grep -Fq -- "$IMAGE (deleted)"; then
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

## 归档验证专用标记

验证标记仅在**重新注入、核对镜像内真实地址和构建产物、确认服务接口兼容**后才可归档。归档命令不会覆盖旧备份；归档后重新执行 [README 的打包向导](../README.md#2-打包与镜像注入)：

```bash
MARKER=build/VALIDATION_ONLY_DO_NOT_FLASH.txt
BACKUP="build/VALIDATION_ONLY_DO_NOT_FLASH.checked.$(date -u +%Y%m%dT%H%M%SZ).txt"
if [[ -e "$MARKER" || -L "$MARKER" ]]; then
  if [[ -e "$BACKUP" || -L "$BACKUP" ]]; then
    echo "备份路径已存在，未归档：$BACKUP" >&2
  elif mv -nT -- "$MARKER" "$BACKUP" && [[ ! -e "$MARKER" && ! -L "$MARKER" ]]; then
    echo "验证标记已归档：$BACKUP"
  else
    echo "归档失败；检查 build/ 权限和空间，标记仍需核对" >&2
  fi
fi
```

## 历史离线验证记录

2026-12-14，在 Ubuntu 22.04.4 x86_64 上使用未压缩的 Raspberry Pi OS Lite arm64 `.img` 完成离线演练，覆盖无覆盖复制、loop 分区和挂载、重复注入、权限与链接核对、挂载清理、`xz` 压缩和 SHA256 校验，也确认了验证标记和占位配置会阻断烧录。演练使用占位地址，产物不可部署；该记录不是物理介质写入、树莓派首启或配置服务联调的验收结果。
