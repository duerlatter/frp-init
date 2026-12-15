#!/usr/bin/env bash
# Ubuntu 宿主机：交互选择 USB 整盘，并写入经核验的压缩镜像。
if [[ "${BASH_SOURCE[0]}" != "$0" ]]; then
  printf '[错误][启动] 请直接运行 burn-image.sh，不能使用 source。\n' >&2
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
PHASE='1/5 镜像预检'
MEDIA_STATUS=untouched

usage() {
  cat <<'EOF'
用法：./script/host/burn-image.sh [--check|--help]
  无参数   交互选择介质，先确认快速格式化，再确认烧录
  --check  只核验工作镜像和压缩包，不扫描或写入 USB
  --help   显示本帮助
EOF
}

ui_log() { printf '[%s][%s] %s\n' "$1" "$PHASE" "$2" >&2; }
info() { ui_log 信息 "$1"; }
warn() { ui_log 警告 "$1"; }

media_impact() {
  case "$MEDIA_STATUS" in
    untouched) printf '未向当前目标介质写入数据。' ;;
    formatting) printf '格式化尚未通过核验；目标介质可能已被部分修改，未烧录镜像。' ;;
    formatted) printf '目标介质已格式化，未烧录镜像。' ;;
    writing) printf '目标介质可能已被修改；未确认镜像写入和校验结果，请勿使用。' ;;
    verifying) printf '镜像写入已结束，但写后校验未通过；请勿使用该介质。' ;;
    verified) printf '镜像写入和写后校验均已通过。' ;;
  esac
}

report_failure() {
  ui_log 错误 "$1"
  printf '  影响：%s\n  下一步：%s\n' "$(media_impact)" "$2" >&2
}

die() {
  report_failure "$1" "$2"
  exit 1
}

cancel() {
  info "$1"
  printf '  影响：%s\n' "$(media_impact)" >&2
  exit "${2:-1}"
}

unexpected_error() {
  if (( BASH_SUBSHELL == 0 )); then
    report_failure "步骤执行失败（第 $2 行，退出码 $1）。" '查看上方命令输出，处理后重新运行。'
  fi
}

trap 'cancel "已取消当前操作（Ctrl+C）。" 130' INT
trap 'cancel "当前操作已终止（SIGTERM）。" 143' TERM
trap 'unexpected_error "$?" "$LINENO"' ERR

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
info '核验工作镜像、压缩包和 SHA256 校验文件。'
if ! bash "$ROOT/script/host/pack-image.sh" --check; then
  warn '预检未通过，未选择或写入 USB 介质。请按上方诊断处理后重试。'
  exit 1
fi
if [[ "$MODE" == --check ]]; then
  info '只读预检通过；未扫描或写入 USB 介质。'
  exit 0
fi
for command in sudo lsblk readlink blockdev blkid sha256sum xz dd findmnt flock udevadm; do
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

PHASE='2/5 选择目标'
while true; do
  info '请选择烧录方式。'
  printf '  1) dd（默认；写后读回并核对 SHA256）\n  2) Raspberry Pi Imager（需安装 AppImage）\n' >&2
  read -r -p '烧录方式 [回车选 1]：' METHOD_CHOICE </dev/tty || cancel '未收到输入，已取消烧录方式选择。'
  case "${METHOD_CHOICE:-1}" in
    1) METHOD=dd; break ;;
    2)
      if [[ "$(uname -m)" == x86_64 && -f "$IMAGER" && -x "$IMAGER" ]]; then
        METHOD=imager
        break
      fi
      warn 'Imager 不可用：需要 x86_64 宿主机及可执行的 AppImage。请按 README 第 3.2 节检查安装，或改选 1。'
      ;;
    *) warn '烧录方式无效。请输入 1 或 2；回车选 1。' ;;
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
  local disk="$1" info type bus bytes devno rest node sequence=''
  info="$(lsblk -bdnr -o TYPE,TRAN,SIZE,MAJ:MIN,MODEL,SERIAL "$disk")" || return 1
  read -r type bus bytes devno rest <<< "$info" || return 1
  [[ "$type" == disk && "$bus" == usb && "$bytes" =~ ^[1-9][0-9]*$ && "$devno" =~ ^[0-9]+:[0-9]+$ ]] || return 1
  node="$(stat -Lc '%d:%i:%t:%T' -- "$disk")" || return 1
  if [[ -e "/sys/dev/block/$devno/diskseq" ]]; then
    read -r sequence < "/sys/dev/block/$devno/diskseq" || return 1
  fi
  printf '%s\n%s\n%s\n' "$info" "$node" "$sequence"
}

scan_usb_disks() {
  local link disk identity details
  local -A seen_disks=()
  PHASE='2/5 选择目标'
  USB_IDS=()
  USB_DISKS=()
  USB_IDENTITIES=()
  sudo udevadm settle || die 'udev 设备信息同步失败。' '检查读卡器连接及 udev 服务后重试。'
  info '可选目标为带 by-id 链接的 USB 整盘；分区和 loop 设备不在列表中。'
  for link in /dev/disk/by-id/usb-*; do
    disk="$(usb_disk_path "$link")" || continue
    [[ -z "${seen_disks[$disk]:-}" ]] || continue
    identity="$(usb_disk_identity "$disk")" || continue
    if ! details="$(lsblk -dn -o PATH,SIZE,MODEL,SERIAL "$disk")"; then
      warn "无法读取 $disk，已从列表排除。检查连接后可刷新。"
      continue
    fi
    seen_disks["$disk"]=1
    USB_IDS+=("$link")
    USB_DISKS+=("$disk")
    USB_IDENTITIES+=("$identity")
    printf '  %d) %s -> %s\n%s\n' "${#USB_IDS[@]}" "$link" "$disk" "$details" >&2
  done
}

check_target() {
  local current identity disk_bytes actual_bytes type bus rest read_only mount_source mount_device ancestors mount_path mounts details
  sudo udevadm settle || die '目标盘设备信息同步失败。' '检查 USB 连接并重新运行。'
  if ! current="$(usb_disk_path "$TARGET_ID")" || [[ "$current" != "$TARGET_DISK" ]] ||
    ! identity="$(usb_disk_identity "$current")" || [[ "$identity" != "$EXPECTED_IDENTITY" ]]; then
    warn '无法确认原目标盘：设备已断开、设备标识变化，或不再是 USB 整盘。'
    return 1
  fi
  read -r type bus disk_bytes rest <<< "$identity"
  if (( disk_bytes < IMAGE_BYTES )); then
    warn "目标容量不足：整盘 $disk_bytes 字节，镜像需要 $IMAGE_BYTES 字节。请另选介质。"
    return 1
  fi
  if ! actual_bytes="$(sudo blockdev --getsize64 "$current")" || [[ "$actual_bytes" != "$disk_bytes" ]]; then
    warn '无法确认目标容量，或容量已变化。请刷新设备列表。'
    return 1
  fi
  if ! read_only="$(sudo blockdev --getro "$current")"; then
    warn '无法读取目标盘的只读状态。请检查设备连接。'
    return 1
  fi
  if [[ "$read_only" != 0 ]]; then
    warn '目标盘只读或受写保护。请检查读卡器的写保护开关，或另选介质。'
    return 1
  fi
  for mount_path in / /boot /boot/efi; do
    [[ -d "$mount_path" ]] || continue
    mount_source="$(findmnt -n -o SOURCE --target "$mount_path")" || die "无法识别宿主机 $mount_path 的来源。" '检查宿主机挂载配置，勿继续烧录。'
    mount_device="$(readlink -f -- "$mount_source")" || die '无法解析宿主机系统分区。' '检查 findmnt 和 lsblk 后重试。'
    [[ -b "$mount_device" ]] || die '无法确认宿主机系统盘。' '先人工排查系统分区来源，勿继续烧录。'
    ancestors="$(lsblk -srnpo PATH "$mount_device")" || die '无法追踪宿主机系统盘。' '检查 LVM/分区结构，勿继续烧录。'
    if grep -Fxq -- "$current" <<< "$ancestors"; then
      warn '所选设备属于宿主机系统盘，禁止烧录。请另选目标。'
      return 1
    fi
  done
  mounts="$(lsblk -nrpo MOUNTPOINTS "$current")" || die '无法确认目标盘的挂载状态。' '检查设备连接和 lsblk 输出，不要继续烧录。'
  if [[ "$mounts" =~ [^[:space:]] ]]; then
    warn '目标盘或其分区仍处于挂载状态。请核对以下挂载点，手动卸载后刷新列表。'
    printf '%s\n' "$mounts" >&2
    return 1
  fi
  details="$(lsblk -p -o PATH,TYPE,TRAN,SIZE,MODEL,SERIAL,MOUNTPOINTS "$current")" ||
    die '无法读取目标盘复核信息。' '检查设备连接和 lsblk 输出，再重新运行。'
  if [[ "${1:-}" != quiet ]]; then
    info "目标盘复核通过：$current（$disk_bytes 字节）；稳定标识：$TARGET_ID"
    printf '%s\n' "$details" >&2
  fi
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

layout_failure() {
  # 复核的调用方会报告确认失效，这里只补充分区层面的具体原因。
  if [[ "${LAYOUT_RECHECK:-0}" == 1 ]]; then
    warn "$1 $2"
    exit 1
  fi
  die "$1" "$2"
}

media_layout() {
  local layout node type devno size start extra first=1
  layout="$(lsblk -bnrpo PATH,TYPE,MAJ:MIN,SIZE "$TARGET_DISK")" ||
    layout_failure '无法确认目标盘分区布局。' '检查 lsblk、USB 连接，或另选介质。'
  while read -r node type devno size extra; do
    if [[ ! -b "$node" || ! "$devno" =~ ^[0-9]+:[0-9]+$ || ! "$size" =~ ^[1-9][0-9]*$ || -n "$extra" ]]; then
      layout_failure '目标设备拓扑不完整。' '重新连接并核对目标，可用 lsblk 手工排查。'
    fi
    if (( first )); then
      [[ "$node" == "$TARGET_DISK" && "$type" == disk ]] ||
        layout_failure '无法确认目标整盘。' '重新选择 USB 整盘。'
      start=-
      first=0
    else
      [[ "$type" == part ]] ||
        layout_failure '目标盘存在 LVM、RAID 或其他活动映射。' '不要在脚本内清理映射，请换用可独占的介质。'
      # 旧版 lsblk 没有 START；直接读取同一分区的内核起始扇区。
      if ! IFS= read -r start 2>/dev/null < "/sys/dev/block/$devno/start" ||
        [[ ! "$start" =~ ^[0-9]+$ ]]; then
        layout_failure "无法确认分区 $node（$devno）的起始扇区。" '核对 /sys/dev/block 中对应的 start 文件，重新连接并检查介质；不要跳过校验。'
      fi
    fi
    printf '%s %s %s %s %s\n' "$node" "$type" "$devno" "$size" "$start"
  done <<< "$layout"
}

check_media_layout() {
  local current
  current="$(LAYOUT_RECHECK=1 media_layout)" || return 1
  [[ "$current" == "$MEDIA_LAYOUT" ]]
}

probe_media() {
  local node="$1" output rc key value
  PROBE_TYPE=''
  PROBE_TABLE=''
  PROBE_USAGE=''
  if output="$(sudo blkid -p -s TYPE -s PTTYPE -s USAGE -o export -- "$node")"; then
    while IFS='=' read -r key value; do
      case "$key" in
        TYPE) PROBE_TYPE="$value" ;;
        PTTYPE) PROBE_TABLE="$value" ;;
        USAGE) PROBE_USAGE="$value" ;;
      esac
    done <<< "$output"
  else
    rc=$?
    [[ "$rc" == 2 ]] ||
      die "无法可靠识别 $node 的文件系统或存在冲突签名。" '核对设备签名，或换用已知可识别的介质后重新运行。'
  fi
}

format_media() {
  local row part number link layout
  local -a media_rows=() wipe_nodes=()
  check_source
  # 从已检查的拓扑中取得分区，且复核各分区的 by-id 链接。
  mapfile -t media_rows <<< "$MEDIA_LAYOUT"
  for row in "${media_rows[@]:1}"; do
    read -r part _ <<< "$row"
    if ! read -r number < "/sys/class/block/${part##*/}/partition" || [[ ! "$number" =~ ^[1-9][0-9]*$ ]]; then
      die "无法确认 $part 的分区号。" '未格式化，请重新识别目标盘。'
    fi
    link="$TARGET_ID-part$number"
    [[ -L "$link" && "$(readlink -f -- "$link")" == "$part" ]] ||
      die "无法确认 $part 对应的稳定设备链接。" '未格式化，请重新连接设备后重试。'
    wipe_nodes+=("$link")
  done
  if ! check_target quiet || ! check_media_layout; then
    die '格式化确认失效：目标身份或布局未通过复核。' '重新选择并复核目标盘。'
  fi

  # 先清理旧分区，再清理整盘签名（含备份分区表）。
  MEDIA_STATUS=formatting
  info "开始清除旧签名并快速格式化为 FAT32：$TARGET_DISK"
  sudo wipefs --all -- "${wipe_nodes[@]}" "$TARGET_ID" ||
    die '无法清除旧分区或文件系统签名。' '核对设备占用和 I/O；必要时更换介质。'
  sudo blockdev --rereadpt "$TARGET_ID" ||
    die '签名清除后无法重新读取分区表。' '检查是否有进程占用目标盘。'
  check_target quiet || die '签名清除后，目标盘未通过复核。' '检查 USB 连接、设备身份及挂载情况。'
  layout="$(media_layout)" || exit $?
  [[ "$layout" != *$'\n'* ]] ||
    die '旧分区仍然存在，已停止创建整盘 FAT32。' '核对分区表和设备占用。'
  sudo mkfs.fat -I -F 32 "$TARGET_ID" ||
    die 'FAT32 快速格式化失败。' '查看命令输出，检查介质与 dosfstools。'
  sudo blockdev --flushbufs "$TARGET_ID" ||
    die '格式化后无法刷新设备缓存。' '检查介质 I/O。'
  check_target quiet || die '格式化后，目标盘未通过复核。' '检查设备连接及是否被自动挂载。'
  [[ "$(LAYOUT_RECHECK=1 media_layout)" == "$layout" ]] ||
    die '格式化后的布局与预期不符。' '重新核对介质与分区状态。'
  probe_media "$TARGET_DISK"
  [[ "$PROBE_TYPE" == vfat && "$PROBE_USAGE" == filesystem && -z "$PROBE_TABLE" ]] &&
    sudo fsck.fat -n "$TARGET_ID" ||
    die 'FAT32 格式化结果未通过校验。' '检查 U 盘及读卡器，必要时更换介质。'
  MEDIA_LAYOUT="$layout"
  MEDIA_STATUS=formatted
  info 'FAT32 快速格式化及核验通过。若现在取消，介质会保持已格式化状态。'
}

scan_usb_disks
while true; do
  count="${#USB_IDS[@]}"
  if (( count == 0 )); then
    warn '未发现可选的 USB 整盘。请确认介质或读卡器已连接。'
    read -r -p '连接设备后按回车重新扫描：' CHOICE </dev/tty || cancel '已取消目标盘选择。'
    scan_usb_disks
    continue
  fi
  choice_range=1
  if (( count > 1 )); then choice_range="1-$count"; fi
  read -r -p "目标整盘编号 [$choice_range；r 刷新]：" CHOICE </dev/tty || cancel '已取消目标盘选择。'
  if [[ "$CHOICE" == r ]]; then
    scan_usb_disks
    continue
  fi
  if ! [[ "$CHOICE" =~ ^[1-9][0-9]*$ && ${#CHOICE} -le ${#count} ]] || (( CHOICE > count )); then
    warn "目标编号无效（有效编号：$choice_range）。请输入列表编号，或输入 r 刷新；不要输入设备路径。"
    continue
  fi
  TARGET_ID="${USB_IDS[CHOICE-1]}"
  TARGET_DISK="${USB_DISKS[CHOICE-1]}"
  EXPECTED_IDENTITY="${USB_IDENTITIES[CHOICE-1]}"
  MEDIA_STATUS=untouched
  if ! check_target; then
    info '未写入该目标。处理后输入 r 刷新，或选择其他编号。'
    continue
  fi

  PHASE='3/5 确认格式化'
  MEDIA_LAYOUT="$(media_layout)" || exit $?
  for command in wipefs mkfs.fat fsck.fat; do
    command -v "$command" >/dev/null ||
      die "缺少格式化工具 $command。" '按 README 第 3.3 节安装 dosfstools 和 util-linux。'
  done
  warn "不会检查 $TARGET_DISK 上是否有文件。确认后将清除旧签名并快速格式化整盘为 FAT32；如有现存数据，可能无法访问，脚本不备份。"
  while true; do
    IFS= read -r -p "格式化确认：输入 FORMAT $TARGET_DISK（r 返回列表）：" CONFIRM </dev/tty ||
      cancel '已取消格式化，未烧录镜像。'
    if [[ "$CONFIRM" == r ]]; then
      scan_usb_disks
      continue 2
    fi
    if [[ "$CONFIRM" == "FORMAT $TARGET_DISK" ]]; then
      PHASE='4/5 格式化与写入'
      format_media
      break
    fi
    warn "格式化确认不匹配，未写入目标。请输入完整的 FORMAT $TARGET_DISK，或输入 r 返回列表。"
  done

  warn "烧录会用镜像覆盖目标整盘 $TARGET_DISK 的分区布局及数据。"
  while true; do
    IFS= read -r -p "烧录确认：输入完整路径 $TARGET_DISK（r 返回列表）：" CONFIRM </dev/tty ||
      cancel '已取消烧录。'
    if [[ "$CONFIRM" == r ]]; then
      info "$(media_impact)"
      scan_usb_disks
      continue 2
    fi
    if [[ "$CONFIRM" != "$TARGET_DISK" ]]; then
      warn "烧录确认路径不匹配，未开始镜像写入。请输入 $TARGET_DISK，或输入 r 返回列表。"
      continue
    fi
    check_source
    if check_target quiet && check_media_layout; then
      break 2
    fi
    die '烧录确认失效：目标身份或布局未通过复核。' '重新选择并检查目标盘。'
  done
done

if [[ "$METHOD" == dd ]]; then
  MEDIA_STATUS=writing
  info "开始使用 dd 写入镜像：$TARGET_DISK"
  xz -dc -- "$ARCHIVE" | sudo dd of="$TARGET_ID" bs=4M iflag=fullblock status=progress conv=nocreat,notrunc,fsync || die '镜像解压或 dd 写入失败。' '检查镜像、USB 连接和 dmesg，处理后重新运行完整烧录流程。'
  MEDIA_STATUS=verifying
  PHASE='5/5 写后校验'
  info "镜像写入已结束；开始刷新缓存并读回 $IMAGE_BYTES 字节。"
  sudo blockdev --flushbufs "$TARGET_ID" || die '写入后无法刷新设备缓存。' '检查设备 I/O，重新烧录并校验。'
  check_target quiet || die '写入后，目标盘未通过复核。' '检查连接或自动挂载情况，重新运行完整烧录流程。'
  READ_SHA="$(sudo dd if="$TARGET_ID" bs=4M count="$IMAGE_BYTES" iflag=fullblock,count_bytes status=progress | sha256sum)" || die '无法完整读回目标盘。' '检查 USB 连接和 dmesg；必要时更换介质再烧录。'
  READ_SHA="${READ_SHA%% *}"
  [[ "$READ_SHA" == "$IMAGE_SHA" ]] || die "写后 SHA256 不匹配（预期 $IMAGE_SHA，实际 $READ_SHA）。" '检查 U 盘、读卡器和 dmesg；必要时更换介质，再运行完整烧录流程。'
  MEDIA_STATUS=verified
  info "读回 SHA256 校验通过：$READ_SHA"
else
  MEDIA_STATUS=writing
  info "由 Raspberry Pi Imager 执行写入及默认写后校验：$TARGET_DISK"
  sudo "$IMAGER" --cli --sha256 "$ARCHIVE_SHA" "$ARCHIVE" "$TARGET_DISK" || die 'Imager 未能完成写入或默认写后校验。' '查看 Imager 输出和设备日志，处理后重新运行完整烧录流程。'
  MEDIA_STATUS=verified
  PHASE='5/5 写后校验'
  info 'Raspberry Pi Imager 默认写后校验通过。'
fi
info "烧录完成：$TARGET_DISK。请安全移除介质，再在树莓派上验收。"
