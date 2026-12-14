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
EXPECTED_IDENTITY=''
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
for command in sudo lsblk readlink blockdev sha256sum xz dd findmnt flock udevadm; do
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

while true; do
  printf '\n烧录方式：\n  1) dd（默认，写后按镜像长度读回 SHA256）\n  2) Raspberry Pi Imager（需预先安装 AppImage）\n'
  read -r -p '选择方式 [1]：' METHOD_CHOICE </dev/tty || die '未收到烧录方式选择，已取消。' '如需继续，请在交互式 SSH 终端重新运行。'
  case "${METHOD_CHOICE:-1}" in
    1) METHOD=dd; break ;;
    2)
      if [[ "$(uname -m)" == x86_64 && -f "$IMAGER" && -x "$IMAGER" ]]; then
        METHOD=imager
        break
      fi
      printf 'Imager 不可用：需要 x86_64 宿主机及可执行的 AppImage。请按 README 第 3.2 节检查安装，或选 1 使用 dd。\n' >&2
      ;;
    *) printf '无效选择：请输入 1 或 2，或直接回车选择 dd。\n' >&2 ;;
  esac
done

usb_disk_path() {
  local link="$1" disk
  [[ -L "$link" && ! "$link" =~ -part[0-9]+$ ]] || return 1
  disk="$(readlink -f -- "$link")" || return 1
  [[ -b "$disk" && "$disk" != /dev/loop* ]] || return 1
  printf '%s\n' "$disk"
}

# 保存列表显示时的设备身份，而不是在用户选完编号后才记住设备。
usb_disk_identity() {
  local disk="$1" info type bus bytes rest node
  info="$(lsblk -bdnr -o TYPE,TRAN,SIZE,MODEL,SERIAL "$disk")" || return 1
  read -r type bus bytes rest <<< "$info" || return 1
  [[ "$type" == disk && "$bus" == usb && "$bytes" =~ ^[1-9][0-9]*$ ]] || return 1
  node="$(stat -Lc '%d:%i:%t:%T' -- "$disk")" || return 1
  printf '%s\n%s\n' "$info" "$node"
}

scan_usb_disks() {
  local link disk identity details
  local -A seen_disks=()
  USB_IDS=()
  USB_DISKS=()
  USB_IDENTITIES=()
  sudo udevadm settle || die 'udev 设备信息同步失败。' '检查读卡器连接及 udev 服务后重试。'
  printf '\n可选 USB 整盘（不显示分区和 loop）：\n'
  for link in /dev/disk/by-id/usb-*; do
    disk="$(usb_disk_path "$link")" || continue
    [[ -z "${seen_disks[$disk]:-}" ]] || continue
    identity="$(usb_disk_identity "$disk")" || continue
    if ! details="$(lsblk -dn -o PATH,SIZE,MODEL,SERIAL "$disk")"; then
      printf '无法读取 %s，已从选项中排除；可刷新重试。\n' "$disk" >&2
      continue
    fi
    seen_disks["$disk"]=1
    USB_IDS+=("$link")
    USB_DISKS+=("$disk")
    USB_IDENTITIES+=("$identity")
    printf '  %d) %s -> %s\n%s\n' "${#USB_IDS[@]}" "$link" "$disk" "$details"
  done
}

check_target() {
  local current identity disk_bytes type bus rest read_only mount_source mount_device ancestors mount_path mounts
  sudo udevadm settle || die '目标盘设备信息同步失败。' '检查 USB 连接并重新运行。'
  if ! current="$(usb_disk_path "$TARGET_ID")" || [[ "$current" != "$TARGET_DISK" ]] ||
    ! identity="$(usb_disk_identity "$current")" || [[ "$identity" != "$EXPECTED_IDENTITY" ]]; then
    printf '目标盘已拔出、路径或身份已变化，或不再是可识别的 USB 整盘。\n' >&2
    return 1
  fi
  read -r type bus disk_bytes rest <<< "$identity"
  if (( disk_bytes < IMAGE_BYTES )); then
    printf '目标盘容量不足；请换用容量足够的 USB 盘或 microSD 卡。\n' >&2
    return 1
  fi
  if ! read_only="$(sudo blockdev --getro "$current")"; then
    printf '无法读取目标盘的只读状态；请核对设备连接。\n' >&2
    return 1
  fi
  if [[ "$read_only" != 0 ]]; then
    printf '目标盘只读或写保护；请检查 microSD 锁扣或更换设备。\n' >&2
    return 1
  fi
  for mount_path in / /boot /boot/efi; do
    [[ -d "$mount_path" ]] || continue
    mount_source="$(findmnt -n -o SOURCE --target "$mount_path")" || die "无法识别宿主机 $mount_path 的来源。" '检查宿主机挂载配置，勿继续烧录。'
    mount_device="$(readlink -f -- "$mount_source")" || die '无法解析宿主机系统分区。' '检查 findmnt 和 lsblk 后重试。'
    [[ -b "$mount_device" ]] || die '无法确认宿主机系统盘。' '先人工排查系统分区来源，勿继续烧录。'
    ancestors="$(lsblk -srnpo PATH "$mount_device")" || die '无法追踪宿主机系统盘。' '检查 LVM/分区结构，勿继续烧录。'
    if grep -Fxq -- "$current" <<< "$ancestors"; then
      printf '所选 USB 盘属于宿主机系统盘，不能烧录；请另选目标。\n' >&2
      return 1
    fi
  done
  mounts="$(lsblk -nrpo MOUNTPOINTS "$current")" || die '无法确认目标盘的挂载状态。' '检查设备连接和 lsblk 输出，不要继续烧录。'
  if [[ "$mounts" =~ [^[:space:]] ]]; then
    printf '目标盘或其分区仍有挂载点：\n%s\n' "$mounts" >&2
    printf '请人工核对后手动卸载；脚本不会自动卸载。\n' >&2
    return 1
  fi
  printf '目标复核：%s -> %s（%s bytes）\n' "$TARGET_ID" "$current" "$disk_bytes"
  lsblk -p -o PATH,TYPE,TRAN,SIZE,MODEL,SERIAL,MOUNTPOINTS "$current" || die '无法显示目标盘复核信息。' '检查设备连接和 lsblk 输出，不要继续烧录。'
}

check_source() {
  local image_sha archive_sha
  # 用户确认后再核验源文件，任何不一致都在写盘前停止。
  [[ "$(stat -c '%s' "$IMAGE")" == "$IMAGE_BYTES" ]] || die '工作镜像大小已变化。' '停止注入进程，重新打包并从头烧录。'
  image_sha="$(sha256sum "$IMAGE")"
  archive_sha="$(sha256sum "$ARCHIVE")"
  [[ "${image_sha%% *}" == "$IMAGE_SHA" && "${archive_sha%% *}" == "$ARCHIVE_SHA" ]] || die '确认期间镜像或压缩包发生变化。' '重新打包并从头运行烧录脚本。'
  [[ ! -e "$BUILD/VALIDATION_ONLY_DO_NOT_FLASH.txt" && ! -L "$BUILD/VALIDATION_ONLY_DO_NOT_FLASH.txt" ]] || die '确认期间出现验证专用标记。' '停止烧录，按第 2 节重新验收镜像。'
}

scan_usb_disks
while true; do
  count="${#USB_IDS[@]}"
  if (( count == 0 )); then
    printf '没有发现带 USB 整盘 by-id 链接的设备。\n' >&2
    read -r -p '插入或重新连接设备后按回车扫描：' CHOICE </dev/tty || die '已取消目标盘选择。' '未写入设备。'
    scan_usb_disks
    continue
  fi
  read -r -p "输入 USB 整盘编号（1-$count，r 刷新）：" CHOICE </dev/tty || die '已取消目标盘选择。' '未写入设备。'
  if [[ "$CHOICE" == r ]]; then
    scan_usb_disks
    continue
  fi
  if ! [[ "$CHOICE" =~ ^[1-9][0-9]*$ && ${#CHOICE} -le ${#count} ]] || (( CHOICE > count )); then
    printf '目标盘编号无效：请输入 1-%s，或输入 r 刷新。\n' "$count" >&2
    continue
  fi
  TARGET_ID="${USB_IDS[CHOICE-1]}"
  TARGET_DISK="${USB_DISKS[CHOICE-1]}"
  EXPECTED_IDENTITY="${USB_IDENTITIES[CHOICE-1]}"
  if ! check_target; then
    printf '未写入设备；处理后输入 r 刷新，或选择其他目标盘。\n' >&2
    continue
  fi

  printf '\n即将覆盖整个 %s，数据将被清除。\n' "$TARGET_DISK"
  while true; do
    IFS= read -r -p "输入完整目标路径 $TARGET_DISK 确认（r 返回列表）：" CONFIRM </dev/tty || die '已取消目标盘确认。' '未写入设备。'
    if [[ "$CONFIRM" == r ]]; then
      scan_usb_disks
      continue 2
    fi
    if [[ "$CONFIRM" != "$TARGET_DISK" ]]; then
      printf '确认路径不匹配；未写入设备，请重新输入。\n' >&2
      continue
    fi
    check_source
    if check_target; then
      break 2
    fi
    printf '本次确认已失效，未写入设备；请刷新列表后重新选择和确认。\n' >&2
    continue 2
  done
done

if [[ "$METHOD" == dd ]]; then
  printf '开始 dd 写入：%s\n' "$TARGET_DISK"
  xz -dc -- "$ARCHIVE" | sudo dd of="$TARGET_DISK" bs=4M iflag=fullblock status=progress conv=fsync || die 'dd 写入或解压失败，介质内容不完整。' '检查 dmesg、USB 连接和读卡器；重新运行完整烧录流程，不要使用当前介质。'
  sudo blockdev --flushbufs "$TARGET_DISK" || die '写入后刷新设备缓存失败。' '检查设备 I/O，重新烧录并验证；不要使用当前介质。'
  check_target || die '写入后无法安全复核目标盘。' '不要使用该介质；检查连接或自动挂载情况后重新完整烧录。'
  READ_SHA="$(sudo dd if="$TARGET_DISK" bs=4M count="$IMAGE_BYTES" iflag=count_bytes status=progress | sha256sum)" || die '无法完整读回目标盘。' '检查 USB 连接和 dmesg；更换故障介质后重新烧录。'
  READ_SHA="${READ_SHA%% *}"
  [[ "$READ_SHA" == "$IMAGE_SHA" ]] || die "写后读回 SHA256 不匹配：$READ_SHA" '检查 USB 盘/读卡器和 dmesg，换设备后重新烧录；此介质不可投入使用。'
  printf 'dd 写入和全镜像读回校验通过：%s\n' "$READ_SHA"
else
  sudo "$IMAGER" --cli --sha256 "$ARCHIVE_SHA" "$ARCHIVE" "$TARGET_DISK" || die 'Imager 写入或默认写后校验失败。' '查看 Imager 输出和设备日志；更换故障介质后重新运行，不要使用当前介质。'
  printf 'Imager 写入及默认写后校验通过。\n'
fi
printf '完成；请安全移除介质，再进行树莓派真实启动验收。\n'
