#!/usr/bin/env bash
# Ubuntu 宿主机：核验已注入的工作镜像，并生成可烧录的压缩包。
if [[ "${BASH_SOURCE[0]}" != "$0" ]]; then
  printf '请用 bash script/host/pack-image.sh 运行，不要 source 此脚本。\n' >&2
  return 2
fi
set -Eeuo pipefail

ROOT="$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")/../.." && pwd -P)"
BUILD="$ROOT/build"
IMAGE="$BUILD/frp-pi.img"
ARCHIVE="$BUILD/frp-pi.img.xz"
SUM_FILE="$ARCHIVE.sha256"
MARKER="$BUILD/VALIDATION_ONLY_DO_NOT_FLASH.txt"
CHECK_MNT=''
CHECK_LOOP=''
TMP_DIR=''
BACKUP_DIR=''
PUBLISHING=0

usage() {
  cat <<'EOF'
用法：bash script/host/pack-image.sh [--check|--help]
  无参数   核验镜像，生成或复用 build/frp-pi.img.xz 及 .sha256
  --check  只读核验镜像和已有压缩包，不打包、不修改文件
EOF
}

die() {
  printf '错误：%s\n下一步：%s\n' "$1" "$2" >&2
  exit 1
}

cleanup() {
  local status=$?
  trap - EXIT
  if [[ -n "$CHECK_MNT" ]] && mountpoint -q "$CHECK_MNT"; then
    if ! sudo umount "$CHECK_MNT"; then
      printf '清理失败：无法卸载 %s；保留 loop %s。下一步：运行 findmnt -T %q 和 sudo fuser -vm %q，解除占用后手工卸载、再释放本次 loop。\n' \
        "$CHECK_MNT" "$CHECK_LOOP" "$CHECK_MNT" "$CHECK_MNT" >&2
      exit 1
    fi
  fi
  if [[ -n "$CHECK_LOOP" ]]; then
    if ! sudo losetup -d "$CHECK_LOOP"; then
      printf '清理失败：无法释放 %s。下一步：用 sudo losetup -l -O NAME,BACK-FILE 核对后手工释放。\n' "$CHECK_LOOP" >&2
      status=1
    fi
  fi
  if [[ -n "$CHECK_MNT" ]] && ! rmdir -- "$CHECK_MNT"; then
    printf '清理失败：无法删除临时目录 %s；请核对是否仍挂载。\n' "$CHECK_MNT" >&2
    status=1
  fi
  if (( status != 0 && PUBLISHING )); then
    # 只清理本次发布的文件；旧文件只从本次备份目录恢复。
    [[ -n "$TMP_DIR" && -e "$TMP_DIR/frp-pi.img.xz" ]] || rm -f -- "$ARCHIVE"
    [[ -n "$TMP_DIR" && -e "$TMP_DIR/frp-pi.img.xz.sha256" ]] || rm -f -- "$SUM_FILE"
    if [[ -n "$BACKUP_DIR" ]]; then
      [[ ! -e "$BACKUP_DIR/frp-pi.img.xz" ]] || mv -- "$BACKUP_DIR/frp-pi.img.xz" "$ARCHIVE" || status=1
      [[ ! -e "$BACKUP_DIR/frp-pi.img.xz.sha256" ]] || mv -- "$BACKUP_DIR/frp-pi.img.xz.sha256" "$SUM_FILE" || status=1
    fi
    printf '发布未完成；已尝试恢复旧文件。下一步：检查 build/ 与 %s 后重试。\n' "${BACKUP_DIR:-build/}" >&2
  fi
  if [[ -n "$TMP_DIR" ]]; then rm -rf -- "$TMP_DIR"; fi
  exit "$status"
}
trap cleanup EXIT
trap 'exit 130' INT
trap 'exit 143' TERM
trap 'printf "命令失败：第 %d 行：%s。下一步：查看上方错误、挂载和 loop 状态；不要跳过校验。\n" "$LINENO" "$BASH_COMMAND" >&2' ERR

[[ $# -le 1 ]] || { usage >&2; exit 2; }
MODE="${1:-pack}"
case "$MODE" in
  pack|--check) ;;
  --help|-h) usage; exit 0 ;;
  *) usage >&2; exit 2 ;;
esac

[[ -f "$ROOT/go.mod" && -d "$BUILD" && ! -L "$BUILD" ]] || die '找不到有效的项目构建目录，或 build 是符号链接。' '先按 README 第 1、2 节准备镜像和构建产物。'
[[ -f "$IMAGE" && ! -L "$IMAGE" && -s "$IMAGE" ]] || die "工作镜像不存在、为空或是符号链接：$IMAGE" '按 README 第 2 节复制源镜像并完成注入；不要直接用源镜像烧录。'
[[ ! -e "$MARKER" && ! -L "$MARKER" ]] || die '存在验证专用镜像标记，禁止打包。' '按 README 第 2 节使用已确认兼容的真实 HTTPS 地址重新注入；验收配置和程序后，人工归档或移除该标记。不能仅删除标记来绕过检查。'
for command in sudo losetup udevadm lsblk mount mountpoint umount sha256sum xz python3 cmp flock awk; do
  command -v "$command" >/dev/null || die "缺少命令：$command" '按 README 第 0 节安装 Ubuntu 依赖后重试。'
done
sudo -v || die '当前账号没有可用的 sudo 权限。' '先确认 sudo 配置；不要使用失败的镜像继续打包。'

exec 9<"$IMAGE"
flock -n 9 || die '另一个打包或烧录进程正在运行。' '等待其结束；不要同时操作同一工作镜像。'
[[ ! -L "$BUILD/mnt" ]] || die 'build/mnt 是符号链接。' '检查路径来源，改为普通挂载目录后重试。'
if mountpoint -q "$BUILD/mnt"; then
  die 'build/mnt 仍挂载。' '先用 findmnt -T build/mnt 核对，再 sudo umount build/mnt；确认释放对应 loop 后重试。'
fi
ACTIVE_LOOPS="$(sudo losetup -j "$IMAGE")" || die '无法查询镜像 loop 状态。' '检查 losetup 和 sudo 权限。'
[[ -z "$ACTIVE_LOOPS" ]] || die "镜像仍有 loop 映射：$ACTIVE_LOOPS" '先核对挂载与占用，只释放属于本镜像的 loop，然后重试。'
LOOP_BACKINGS="$(sudo losetup -l -n -O BACK-FILE)" || die '无法查询 loop backing file。' '检查 losetup 和 sudo 权限。'
if grep -Fq -- "$IMAGE (deleted)" <<< "$LOOP_BACKINGS"; then
  die '发现指向已删除工作镜像的残留 loop。' '执行 sudo losetup -l -O NAME,BACK-FILE，核对并清理该映射后重试。'
fi

for binary in "$BUILD/frp-init-linux-arm64" "$ROOT/assets/frpc-linux-arm64"; do
  [[ -f "$binary" && -s "$binary" && ! -L "$binary" ]] || die "缺少构建产物：$binary" '按 README 第 1 节重新构建并检查二进制。'
done

CHECK_MNT="$(mktemp -d "$BUILD/.pack-check.XXXXXX")"
CHECK_LOOP="$(sudo losetup --find --show --read-only --partscan "$IMAGE")" || die '无法分配只读 loop。' '用 sudo losetup -f 检查空闲 loop；确认没有残留映射后重试。'
sudo udevadm settle || die 'udev 设备信息同步失败。' '检查 udev 服务和 loop 分区，再重试。'
PARTITIONS="$(lsblk -nrpo PATH,TYPE,FSTYPE,LABEL "$CHECK_LOOP")" || die '无法读取 loop 分区信息。' '检查 udev、losetup 和 lsblk 后重试。'
mapfile -t ROOT_PARTS < <(awk '$2 == "part" && $3 == "ext4" && $4 == "rootfs" { print $1 }' <<< "$PARTITIONS")
(( ${#ROOT_PARTS[@]} == 1 )) || die "未找到唯一的 ext4 rootfs 分区（找到 ${#ROOT_PARTS[@]} 个）。" "运行 lsblk -o PATH,TYPE,FSTYPE,LABEL $CHECK_LOOP 核对镜像分区；不要猜测 /dev/sdX。"
ROOT_PART="${ROOT_PARTS[0]}"
[[ -b "$ROOT_PART" ]] || die "rootfs 分区不是块设备：$ROOT_PART" '检查 loop 分区扫描和 udev 状态。'
sudo mount -o ro,noload "$ROOT_PART" "$CHECK_MNT" || die '无法只读挂载 rootfs。' '检查文件系统与 dmesg；不要改用读写挂载来绕过检查。'

sudo test -f "$CHECK_MNT/etc/os-release" || die '镜像缺少 /etc/os-release。' '核对选择的是 Raspberry Pi OS Lite arm64 的 rootfs。'
for path in \
  etc etc/frp-init etc/frp-init/config.json \
  etc/systemd etc/systemd/system etc/systemd/system/multi-user.target.wants \
  usr usr/local usr/local/bin usr/local/bin/frp-init usr/local/bin/frpc; do
  sudo test ! -L "$CHECK_MNT/$path" || die "托管路径是符号链接：/$path" '检查镜像内容，重新从可信源镜像注入。'
done
CONFIG="$CHECK_MNT/etc/frp-init/config.json"
sudo test -s "$CONFIG" || die '镜像缺少非空的 /etc/frp-init/config.json。' '按 README 第 2 节运行完整注入命令。'
[[ "$(sudo stat -c '%a' "$CONFIG")" == 600 ]] || die 'config.json 权限不是 0600。' '重新注入并核验配置文件权限。'
SERVER_BASE="$(sudo cat "$CONFIG" | python3 -c '
import json
import sys
from urllib.parse import urlsplit

try:
    value = json.load(sys.stdin)["serverBaseURL"]
    if not isinstance(value, str):
        raise ValueError("serverBaseURL must be a string")
    url = urlsplit(value)
    port = url.port
    valid = (
        value == value.strip()
        and url.scheme == "https"
        and url.hostname
        and url.hostname.rstrip(".") != "config.example.com"
        and not url.username
        and not url.password
        and not url.path.rstrip("/")
        and not url.query
        and not url.fragment
        and (port is None or 1 <= port <= 65535)
    )
except (KeyError, TypeError, ValueError, json.JSONDecodeError):
    valid = False
if not valid:
    sys.exit(1)
print(value)
')" || die '镜像配置不是有效的真实 HTTPS 源地址，或仍为占位地址。' '按 README 第 2 节将 SERVER_BASE 改为兼容服务的实际地址，完整挂载并使用 stage-image -replace 重新注入。'
for name in frp-init frpc; do
  sudo test -x "$CHECK_MNT/usr/local/bin/$name" || die "镜像缺少可执行的 $name。" '按 README 第 2 节重新注入镜像。'
done
sudo cmp -s -- "$BUILD/frp-init-linux-arm64" "$CHECK_MNT/usr/local/bin/frp-init" || die '镜像中的 frp-init 与当前构建产物不一致。' '确认版本后，按 README 第 2 节使用 -replace 重新注入。'
sudo cmp -s -- "$ROOT/assets/frpc-linux-arm64" "$CHECK_MNT/usr/local/bin/frpc" || die '镜像中的 frpc 与当前预置产物不一致。' '确认版本后，按 README 第 2 节使用 -replace 重新注入。'
UNIT_LINK="$CHECK_MNT/etc/systemd/system/multi-user.target.wants/frp-init-firstrun.service"
sudo test -L "$UNIT_LINK" || die '镜像未启用 frp-init-firstrun.service。' '按 README 第 2 节重新注入并检查 systemd 链接。'
[[ "$(sudo readlink "$UNIT_LINK")" == '../frp-init-firstrun.service' ]] || die 'firstrun systemd 链接目标不正确。' '按 README 第 2 节重新注入。'
printf '镜像配置已核验：%s\n' "$SERVER_BASE"

# 校验完成后必须先卸载、再释放 loop，压缩阶段不再持有映射。
sudo umount "$CHECK_MNT" || die '只读检查挂载点卸载失败。' "用 sudo fuser -vm '$CHECK_MNT' 查找占用；清理函数会保留 loop 供核对。"
sudo losetup -d "$CHECK_LOOP" || die '只读检查 loop 释放失败。' '用 sudo losetup -l -O NAME,BACK-FILE 核对后手工释放。'
CHECK_LOOP=''
rmdir -- "$CHECK_MNT"
CHECK_MNT=''

IMAGE_SHA="$(sha256sum "$IMAGE")"; IMAGE_SHA="${IMAGE_SHA%% *}"
IMAGE_BYTES="$(stat -c '%s' "$IMAGE")"
archive_matches() {
  [[ -f "$ARCHIVE" && -f "$SUM_FILE" && ! -L "$ARCHIVE" && ! -L "$SUM_FILE" ]] || return 1
  mapfile -t sum_lines < "$SUM_FILE"
  (( ${#sum_lines[@]} == 1 )) || return 1
  local archive_sha unpacked_sha
  archive_sha="$(sha256sum "$ARCHIVE")"; archive_sha="${archive_sha%% *}"
  [[ "${sum_lines[0]}" == "$archive_sha  frp-pi.img.xz" ]] || return 1
  unpacked_sha="$(xz -dc -- "$ARCHIVE" | sha256sum)" || return 1
  unpacked_sha="${unpacked_sha%% *}"
  [[ "$unpacked_sha" == "$IMAGE_SHA" ]]
}

if archive_matches; then
  printf '已有压缩包与工作镜像一致，直接复用：%s（%s bytes，SHA256 %s）\n' "$ARCHIVE" "$IMAGE_BYTES" "$IMAGE_SHA"
  exit 0
fi
if [[ "$MODE" == --check ]]; then
  die '压缩包缺失、校验文件异常或解压内容与工作镜像不一致。' '运行 bash script/host/pack-image.sh；确认后脚本会归档旧文件并重建。'
fi
for path in "$ARCHIVE" "$SUM_FILE"; do
  [[ ! -L "$path" && ! -d "$path" ]] || die "压缩产物路径是符号链接或目录：$path" '人工检查并移走异常路径后重试。'
done
if [[ -e "$ARCHIVE" || -e "$SUM_FILE" ]]; then
  printf '已有压缩产物与当前镜像不一致，将归档旧文件后重建。\n旧文件：%s %s\n' "$ARCHIVE" "$SUM_FILE"
  [[ -t 0 ]] || die '需要人工确认归档，但当前不是交互终端。' '在交互式 SSH 终端运行；脚本不会自动覆盖旧文件。'
  read -r -p '输入 REBUILD 确认归档并重建：' answer </dev/tty || die '未收到确认输入。' '在交互式终端重试。'
  [[ "$answer" == REBUILD ]] || die '未确认重建，旧文件保持不变。' '核对镜像后重新运行打包脚本。'
fi

TMP_DIR="$(mktemp -d "$BUILD/.pack.XXXXXX")"
printf '压缩中，请等待：%s\n' "$IMAGE"
xz -T0 -c -- "$IMAGE" > "$TMP_DIR/frp-pi.img.xz" || die 'xz 压缩失败。' '检查 build/ 空间、内存和镜像 I/O；旧压缩包尚未替换。'
xz -t -- "$TMP_DIR/frp-pi.img.xz" || die '新压缩包完整性检查失败。' '检查磁盘/内存后重试；旧压缩包尚未替换。'
NEW_SHA="$(xz -dc -- "$TMP_DIR/frp-pi.img.xz" | sha256sum)" || die '新压缩包解压校验失败。' '检查磁盘/内存后重试。'
NEW_SHA="${NEW_SHA%% *}"
[[ "$NEW_SHA" == "$IMAGE_SHA" ]] || die '新压缩包内容与压缩前镜像不一致。' '检查镜像是否被并发修改，然后重试。'
CURRENT_SHA="$(sha256sum "$IMAGE")"; CURRENT_SHA="${CURRENT_SHA%% *}"
[[ "$CURRENT_SHA" == "$IMAGE_SHA" && "$(stat -c '%s' "$IMAGE")" == "$IMAGE_BYTES" ]] || die '压缩期间工作镜像发生变化。' '停止其他注入进程，重新核验并打包。'
COMPRESSED_SHA="$(sha256sum "$TMP_DIR/frp-pi.img.xz")"; COMPRESSED_SHA="${COMPRESSED_SHA%% *}"
printf '%s  frp-pi.img.xz\n' "$COMPRESSED_SHA" > "$TMP_DIR/frp-pi.img.xz.sha256"

if [[ -e "$ARCHIVE" || -e "$SUM_FILE" ]]; then
  BACKUP_DIR="$(mktemp -d "$BUILD/.archive-$(date -u +%Y%m%dT%H%M%SZ)-XXXXXX")"
fi
PUBLISHING=1
[[ ! -e "$ARCHIVE" ]] || mv -- "$ARCHIVE" "$BACKUP_DIR/frp-pi.img.xz"
[[ ! -e "$SUM_FILE" ]] || mv -- "$SUM_FILE" "$BACKUP_DIR/frp-pi.img.xz.sha256"
mv -- "$TMP_DIR/frp-pi.img.xz" "$ARCHIVE"
mv -- "$TMP_DIR/frp-pi.img.xz.sha256" "$SUM_FILE"
PUBLISHING=0
printf '打包完成：%s\nSHA256：%s\n' "$ARCHIVE" "$COMPRESSED_SHA"
[[ -z "$BACKUP_DIR" ]] || printf '旧压缩产物已归档：%s\n' "$BACKUP_DIR"
