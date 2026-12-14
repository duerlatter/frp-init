#!/usr/bin/env bash
# Ubuntu 宿主机：交互选择 USB 整盘，并写入经核验的压缩镜像。
if [[ "${BASH_SOURCE[0]}" != "$0" ]]; then
  printf '请用 bash script/host/burn-image.sh 运行，不要 source 此脚本。\n' >&2
  return 2
fi
set -Eeuo pipefail

ROOT="$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")/../.." && pwd -P)"
BUILD="$ROOT/build"
IMAGE="$BUILD/frp-pi.img"
ARCHIVE="$BUILD/frp-pi.img.xz"
SUM_FILE="$ARCHIVE.sha256"
IMAGER="$HOME/.local/opt/rpi-imager.AppImage"
TARGET_ID=''
TARGET_DISK=''
EXPECTED_MODEL=''
EXPECTED_SERIAL=''
EXPECTED_BYTES=''
IMAGE_BYTES=''
IMAGE_SHA=''

usage() {
  cat <<'EOF'
用法：bash script/host/burn-image.sh [--check|--help]
  无参数   校验镜像，选择 USB 整盘和 dd/Imager，然后写入并验证
  --check  只读校验工作镜像与压缩包；不选择设备、不写盘
EOF
}

die() {
  printf '错误：%s\n下一步：%s\n' "$1" "$2" >&2
  exit 1
}
trap 'exit 130' INT
trap 'exit 143' TERM
trap 'printf "命令失败：第 %d 行：%s。下一步：检查上方错误；若写入已开始，请勿使用该介质，排障后重新烧录并校验。\n" "$LINENO" "$BASH_COMMAND" >&2' ERR

[[ $# -le 1 ]] || { usage >&2; exit 2; }
case "${1:-burn}" in
  --help|-h) usage; exit 0 ;;
  burn|--check) ;;
  *) usage >&2; exit 2 ;;
esac
MODE="${1:-burn}"

# 同一套镜像检查与打包脚本共用；--check 不会改动镜像或压缩包。
PRECHECK_IMAGE_SHA="$(sha256sum "$IMAGE" 2>/dev/null || true)"
PRECHECK_ARCHIVE_SHA="$(sha256sum "$ARCHIVE" 2>/dev/null || true)"
PRECHECK_IMAGE_SHA="${PRECHECK_IMAGE_SHA%% *}"
PRECHECK_ARCHIVE_SHA="${PRECHECK_ARCHIVE_SHA%% *}"
bash "$ROOT/script/host/pack-image.sh" --check || die '镜像或压缩包预检未通过。' '按上方具体原因修复，再运行 bash script/host/pack-image.sh 重建压缩包。'
if [[ "$MODE" == --check ]]; then
  printf '只读预检通过；未选择设备、未写盘。\n'
  exit 0
fi
for command in sudo lsblk readlink blockdev sha256sum xz dd findmnt flock udevadm xargs; do
  command -v "$command" >/dev/null || die "缺少命令：$command" '按 README 第 0 节安装 Ubuntu 依赖后重试。'
done
[[ -t 0 ]] || die '烧录需要交互式终端。' '请直接在 SSH 终端运行，不要通过管道、后台任务或 source 执行。'

exec 9<"$IMAGE"
flock -n 9 || die '另一个打包或烧录进程正在运行。' '等待其结束后重新运行烧录脚本。'

IMAGE_BYTES="$(stat -c '%s' "$IMAGE")"
IMAGE_SHA="$(sha256sum "$IMAGE")"; IMAGE_SHA="${IMAGE_SHA%% *}"
ARCHIVE_SHA="$(sha256sum "$ARCHIVE")"; ARCHIVE_SHA="${ARCHIVE_SHA%% *}"
[[ "$PRECHECK_IMAGE_SHA" == "$IMAGE_SHA" && "$PRECHECK_ARCHIVE_SHA" == "$ARCHIVE_SHA" ]] || die '只读预检后镜像或压缩包发生变化。' '停止并发注入或打包进程，再从头运行。'
mapfile -t SUM_LINES < "$SUM_FILE"
(( ${#SUM_LINES[@]} == 1 )) && [[ "${SUM_LINES[0]}" == "$ARCHIVE_SHA  frp-pi.img.xz" ]] || die '压缩包校验文件已变化。' '重新运行打包脚本，确认压缩包与工作镜像一致。'
UNPACKED_SHA="$(xz -dc -- "$ARCHIVE" | sha256sum)" || die '无法重新解压压缩包。' '检查压缩包 I/O，重新打包。'
[[ "${UNPACKED_SHA%% *}" == "$IMAGE_SHA" ]] || die '压缩包与工作镜像不一致。' '重新打包，不要写入目标盘。'

printf '\n烧录方式：\n  1) dd（默认，写后按镜像长度读回 SHA256）\n  2) Raspberry Pi Imager（需预先安装 AppImage）\n'
read -r -p '选择方式 [1]：' METHOD_CHOICE </dev/tty || die '未收到烧录方式选择。' '在交互式 SSH 终端重新运行。'
case "${METHOD_CHOICE:-1}" in
  1) METHOD=dd ;;
  2)
    METHOD=imager
    [[ "$(uname -m)" == x86_64 && -x "$IMAGER" ]] || die 'Imager AppImage 未安装或宿主机不是 x86_64。' '按 README 第 3 节安装并检查官方 Imager AppImage，或重新运行选择 dd。'
    ;;
  *) die '烧录方式只能输入 1 或 2。' '重新运行脚本并选择。' ;;
esac

sudo udevadm settle || die 'udev 设备信息同步失败。' '检查读卡器连接及 udev 服务后重试。'
declare -a USB_IDS=()
declare -A SEEN_DISKS=()
printf '\n可选 USB 整盘（不显示分区和 loop）：\n'
for link in /dev/disk/by-id/usb-*; do
  [[ -L "$link" && ! "$link" =~ -part[0-9]+$ ]] || continue
  disk="$(readlink -f -- "$link")" || continue
  [[ -b "$disk" && "$disk" != /dev/loop* ]] || continue
  [[ "$(lsblk -dn -o TYPE "$disk")" == disk && "$(lsblk -dn -o TRAN "$disk")" == usb ]] || continue
  [[ -z "${SEEN_DISKS[$disk]:-}" ]] || continue
  SEEN_DISKS["$disk"]=1
  USB_IDS+=("$link")
  printf '  %d) %s -> %s\n' "${#USB_IDS[@]}" "$link" "$disk"
  lsblk -dn -o PATH,SIZE,MODEL,SERIAL "$disk"
done
(( ${#USB_IDS[@]} > 0 )) || die '没有发现带 /dev/disk/by-id/usb-* 稳定链接的 USB 整盘。' '重新插入读卡器，运行 lsblk -p -o PATH,TYPE,TRAN,SIZE,MODEL,SERIAL,MOUNTPOINTS 和 ls -l /dev/disk/by-id/usb-* 核对。'
read -r -p '输入目标 USB 整盘编号：' CHOICE </dev/tty || die '未收到目标盘选择。' '在交互式终端重新运行。'
[[ "$CHOICE" =~ ^[1-9][0-9]*$ ]] && (( CHOICE <= ${#USB_IDS[@]} )) || die '目标盘编号无效。' '重新运行脚本并从列表中选择整盘，不选分区。'
TARGET_ID="${USB_IDS[CHOICE-1]}"
TARGET_DISK="$(readlink -f -- "$TARGET_ID")"
EXPECTED_MODEL="$(lsblk -dn -o MODEL "$TARGET_DISK" | xargs)"
EXPECTED_SERIAL="$(lsblk -dn -o SERIAL "$TARGET_DISK" | xargs)"
EXPECTED_BYTES="$(sudo blockdev --getsize64 "$TARGET_DISK")"

check_target() {
  local current disk_bytes mount_source mount_device ancestors mount_path
  sudo udevadm settle || die '目标盘设备信息同步失败。' '检查 USB 连接并重新运行。'
  [[ -L "$TARGET_ID" && ! "$TARGET_ID" =~ -part[0-9]+$ ]] || die '目标 by-id 整盘链接已消失或变成分区链接。' '重新插入设备并从头选择。'
  current="$(readlink -f -- "$TARGET_ID")"
  [[ "$current" == "$TARGET_DISK" && -b "$current" && "$current" != /dev/loop* ]] || die '目标设备路径已变化。' '停止操作，重新运行并重新核对目标盘。'
  [[ "$(lsblk -dn -o TYPE "$current")" == disk && "$(lsblk -dn -o TRAN "$current")" == usb ]] || die '目标不是 USB 整盘。' '只选择 /dev/disk/by-id/usb-* 且不带 -partN 的链接。'
  [[ "$(lsblk -dn -o MODEL "$current" | xargs)" == "$EXPECTED_MODEL" && "$(lsblk -dn -o SERIAL "$current" | xargs)" == "$EXPECTED_SERIAL" ]] || die '目标盘型号或序列号已变化。' '设备可能被重新枚举；重新选择并确认。'
  disk_bytes="$(sudo blockdev --getsize64 "$current")"
  [[ "$disk_bytes" == "$EXPECTED_BYTES" ]] || die '目标盘容量在选择后变化。' '重新核对物理设备并从头运行。'
  (( disk_bytes >= IMAGE_BYTES )) || die '目标盘容量小于未压缩镜像。' '换用容量足够的 USB 盘或 microSD 卡。'
  [[ "$(sudo blockdev --getro "$current")" == 0 ]] || die '目标盘只读或写保护。' '检查 microSD 锁扣、读卡器和 dmesg；更换设备后重试。'
  for mount_path in / /boot /boot/efi; do
    [[ -d "$mount_path" ]] || continue
    mount_source="$(findmnt -n -o SOURCE --target "$mount_path")" || die "无法识别宿主机 $mount_path 的来源。" '检查宿主机挂载配置，勿继续烧录。'
    mount_device="$(readlink -f -- "$mount_source")" || die '无法解析宿主机系统分区。' '检查 findmnt 和 lsblk 后重试。'
    [[ -b "$mount_device" ]] || die '无法确认宿主机系统盘。' '先人工排查系统分区来源，勿继续烧录。'
    ancestors="$(lsblk -srnpo PATH "$mount_device")" || die '无法追踪宿主机系统盘。' '检查 LVM/分区结构，勿继续烧录。'
    if grep -Fxq -- "$current" <<< "$ancestors"; then
      die '所选 USB 盘属于宿主机系统盘。' '停止操作，选择另一块可移除的目标盘。'
    fi
  done
  if lsblk -nrpo MOUNTPOINTS "$current" | grep -q '[^[:space:]]'; then
    lsblk -p -o PATH,TYPE,SIZE,MOUNTPOINTS "$current"
    die '目标盘或其分区仍有挂载点。' '核对每个分区后手工 sudo umount <分区挂载点>，再从头运行；脚本不会自动卸载。'
  fi
  printf '目标复核：%s -> %s（%s bytes）\n' "$TARGET_ID" "$current" "$disk_bytes"
  lsblk -p -o PATH,TYPE,TRAN,SIZE,MODEL,SERIAL,MOUNTPOINTS "$current"
}

check_target
printf '\n即将覆盖整个 %s，数据将被清除。\n' "$TARGET_DISK"
read -r -p "输入完整目标路径 $TARGET_DISK 确认：" CONFIRM </dev/tty || die '未收到最终确认。' '目标盘未写入；需要时重新运行。'
[[ "$CONFIRM" == "$TARGET_DISK" ]] || die '确认路径不匹配。' '目标盘未写入；重新核对设备并运行。'
check_target

# 用户确认后再核验一次源文件；任何不一致都在写盘前停止。
[[ "$(stat -c '%s' "$IMAGE")" == "$IMAGE_BYTES" ]] || die '工作镜像大小已变化。' '停止注入进程，重新打包并从头烧录。'
CURRENT_IMAGE_SHA="$(sha256sum "$IMAGE")"; CURRENT_IMAGE_SHA="${CURRENT_IMAGE_SHA%% *}"
CURRENT_ARCHIVE_SHA="$(sha256sum "$ARCHIVE")"; CURRENT_ARCHIVE_SHA="${CURRENT_ARCHIVE_SHA%% *}"
[[ "$CURRENT_IMAGE_SHA" == "$IMAGE_SHA" && "$CURRENT_ARCHIVE_SHA" == "$ARCHIVE_SHA" ]] || die '确认期间镜像或压缩包发生变化。' '重新打包并从头运行烧录脚本。'
[[ ! -e "$BUILD/VALIDATION_ONLY_DO_NOT_FLASH.txt" && ! -L "$BUILD/VALIDATION_ONLY_DO_NOT_FLASH.txt" ]] || die '确认期间出现验证专用标记。' '停止烧录，按第 2 节重新验收镜像。'

if [[ "$METHOD" == dd ]]; then
  printf '开始 dd 写入：%s\n' "$TARGET_DISK"
  xz -dc -- "$ARCHIVE" | sudo dd of="$TARGET_DISK" bs=4M iflag=fullblock status=progress conv=fsync || die 'dd 写入或解压失败，介质内容不完整。' '检查 dmesg、USB 连接和读卡器；重新运行完整烧录流程，不要使用当前介质。'
  sudo blockdev --flushbufs "$TARGET_DISK" || die '写入后刷新设备缓存失败。' '检查设备 I/O，重新烧录并验证；不要使用当前介质。'
  check_target
  READ_SHA="$(sudo dd if="$TARGET_DISK" bs=4M count="$IMAGE_BYTES" iflag=count_bytes status=progress | sha256sum)" || die '无法完整读回目标盘。' '检查 USB 连接和 dmesg；更换故障介质后重新烧录。'
  READ_SHA="${READ_SHA%% *}"
  [[ "$READ_SHA" == "$IMAGE_SHA" ]] || die "写后读回 SHA256 不匹配：$READ_SHA" '检查 USB 盘/读卡器和 dmesg，换设备后重新烧录；此介质不可投入使用。'
  printf 'dd 写入和全镜像读回校验通过：%s\n' "$READ_SHA"
else
  sudo "$IMAGER" --cli --sha256 "$ARCHIVE_SHA" "$ARCHIVE" "$TARGET_DISK" || die 'Imager 写入或默认写后校验失败。' '查看 Imager 输出和设备日志；更换故障介质后重新运行，不要使用当前介质。'
  printf 'Imager 写入及默认写后校验通过。\n'
fi
printf '完成；请安全移除介质，再进行树莓派真实启动验收。\n'
