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
MEDIA_MNT=''

usage() {
  cat <<'EOF'
用法：bash script/host/burn-image.sh [--check|--help]
  无参数   校验镜像及 USB，按需确认格式化，再用 dd/Imager 烧录
  --check  只读校验工作镜像与压缩包；不选择设备、不写盘
EOF
}

die() {
  printf '错误：%s\n下一步：%s\n' "$1" "$2" >&2
  exit 1
}

release_media_mount() {
  [[ -n "$MEDIA_MNT" ]] || return 0
  if mountpoint -q "$MEDIA_MNT"; then
    sudo umount -- "$MEDIA_MNT" || return 1
  elif [[ $? != 32 ]]; then
    return 1
  fi
  rmdir -- "$MEDIA_MNT" || return 1
  MEDIA_MNT=''
}

cleanup() {
  local rc=$?
  if ! release_media_mount; then
    printf '无法清理只读检查点 %q；核对挂载后手动卸载，不要继续烧录。\n' "$MEDIA_MNT" >&2
    exit 1
  fi
  exit "$rc"
}
trap cleanup EXIT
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
for command in sudo lsblk readlink blockdev blkid sha256sum xz dd findmnt flock udevadm mount mountpoint umount find python3; do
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
  local current identity disk_bytes actual_bytes type bus rest read_only mount_source mount_device ancestors mount_path mounts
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
  if ! actual_bytes="$(sudo blockdev --getsize64 "$current")" || [[ "$actual_bytes" != "$disk_bytes" ]]; then
    printf '无法确认目标盘容量，或容量发生变化；请重新识别设备。\n' >&2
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

media_layout() {
  local layout node type devno size start extra first=1
  layout="$(lsblk -bnrpo PATH,TYPE,MAJ:MIN,SIZE "$TARGET_DISK")" ||
    die '无法确认目标盘分区布局。' '检查 lsblk、USB 连接，或另选介质。'
  while read -r node type devno size extra; do
    if [[ ! -b "$node" || ! "$devno" =~ ^[0-9]+:[0-9]+$ || ! "$size" =~ ^[1-9][0-9]*$ || -n "$extra" ]]; then
      die '目标设备拓扑不完整。' '重新连接并核对目标，可用 lsblk 手工排查。'
    fi
    if (( first )); then
      [[ "$node" == "$TARGET_DISK" && "$type" == disk ]] ||
        die '无法确认目标整盘。' '重新选择 USB 整盘。'
      start=-
      first=0
    else
      [[ "$type" == part ]] ||
        die '目标盘存在 LVM、RAID 或其他活动映射。' '不要在脚本内清理映射，请换用可独占的介质。'
      # 旧版 lsblk 没有 START；直接读取同一分区的内核起始扇区。
      if ! IFS= read -r start 2>/dev/null < "/sys/dev/block/$devno/start" ||
        [[ ! "$start" =~ ^[0-9]+$ ]]; then
        die "无法确认分区 $node（$devno）的起始扇区。" '核对 /sys/dev/block 中对应的 start 文件，重新连接并检查介质；不要跳过校验。'
      fi
    fi
    printf '%s %s %s %s %s\n' "$node" "$type" "$devno" "$size" "$start"
  done <<< "$layout"
}

check_media_layout() {
  local current
  current="$(media_layout)" || return 1
  [[ "$current" == "$MEDIA_LAYOUT" ]]
}

scan_full_disk() {
  local disk_bytes scan
  disk_bytes="$(sudo blockdev --getsize64 "$TARGET_ID")" ||
    die '无法读取目标盘容量。' '核对连接并重新选择设备。'
  [[ "$disk_bytes" =~ ^[1-9][0-9]*$ ]] ||
    die '查询到的整盘容量无效。' '检查读卡器和介质。'
  printf '\n全盘只读检查：%s（%s bytes），大容量介质可能需要较长时间。\n' "$TARGET_DISK" "$disk_bytes"
  # dd 的短读不一定是错误退出，另外核对实际收到的字节数。
  scan="$(sudo dd if="$TARGET_ID" bs=4M count="$disk_bytes" iflag=direct,fullblock,count_bytes status=progress |
    python3 -c '
import sys
total = 0
all_zero = True
while chunk := sys.stdin.buffer.read(4 * 1024 * 1024):
    total += len(chunk)
    if all_zero:
        all_zero = chunk.count(b"\x00") == len(chunk)
if total != int(sys.argv[1]):
    print(f"读盘字节数不匹配：实际 {total}，应为 {sys.argv[1]}", file=sys.stderr)
    sys.exit(1)
print("zero" if all_zero else "nonzero")
' "$disk_bytes")" ||
    die '全盘读取失败或未读满；未格式化、未烧录。' '检查连接、读卡器和 dmesg；必要时更换介质。'
  DISK_CONTENT="$scan"
  printf '全盘读取完成。\n'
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
      die "无法可靠识别 $node 的文件系统或存在冲突签名。" '不要格式化或烧录；请核对签名或改用已知可识别的介质。'
  fi
}

inspect_files() {
  local node="$1" fstype="$2" driver="$2" options=ro,nodev,nosuid,noexec metadata source flags entries
  case "$fstype" in
    vfat|exfat) ;;
    ntfs)
      command -v ntfs-3g >/dev/null ||
        die '无法检查 NTFS：未安装 ntfs-3g。' '安装 Ubuntu 的 ntfs-3g，或选择其他介质。'
      driver=ntfs-3g
      options+=,norecover
      ;;
    ext4)
      command -v dumpe2fs >/dev/null ||
        die '无法确认 ext4 的日志状态：缺少 dumpe2fs。' '安装 Ubuntu 的 e2fsprogs，或更换介质。'
      metadata="$(sudo env LC_ALL=C dumpe2fs -h "$node")" ||
        die "无法读取 $node 的 ext4 元数据。" '排查介质故障，不要继续烧录。'
      if ! grep -Eq '^Filesystem state:[[:space:]]+clean[[:space:]]*$' <<< "$metadata" ||
        grep -qw needs_recovery <<< "$metadata"; then
        die "ext4 文件系统未干净卸载：$node" '先在可信系统中排查并正常卸载，或改用其他介质；脚本不会回放日志。'
      fi
      options+=,noload
      ;;
    *)
      die "不支持或无法识别 $node 的文件系统：${fstype:-未知}。" '加密、损坏或未知卷不会被当成空盘，请改用可识别的介质。'
      ;;
  esac

  MEDIA_MNT="$(mktemp -d -t frp-usb-check.XXXXXX)"
  sudo mount -t "$driver" -o "$options" -- "$node" "$MEDIA_MNT" ||
    die "无法只读挂载 $node。" '检查文件系统驱动和介质；脚本不会修复或强制挂载。'
  metadata="$(findmnt -rn -o SOURCE,OPTIONS --mountpoint "$MEDIA_MNT")" ||
    die '无法确认检查挂载点。' '停止烧录并核对挂载状态。'
  read -r source flags <<< "$metadata"
  [[ "$source" == "$node" && ",$flags," == *,ro,* ]] ||
    die '检查挂载未能确认是指定分区的只读挂载。' '停止烧录并核对挂载状态。'

  # 只输出标记而非文件名；只有 ext4 默认的空 lost+found 不算数据。
  if [[ "$fstype" == ext4 ]] && sudo test -d "$MEDIA_MNT/lost+found" &&
    sudo test ! -L "$MEDIA_MNT/lost+found"; then
    entries="$(sudo find "$MEDIA_MNT" -mindepth 1 -maxdepth 1 ! -name lost+found -printf x -quit)" ||
      die "无法检查 $node 的目录。" '检查介质 I/O 或换盘。'
    if [[ -z "$entries" ]]; then
      entries="$(sudo find "$MEDIA_MNT/lost+found" -mindepth 1 -maxdepth 1 -printf x -quit)" ||
        die "无法读取 $node 的恢复目录。" '检查介质 I/O 或换盘。'
    fi
  else
    entries="$(sudo find "$MEDIA_MNT" -mindepth 1 -maxdepth 1 -printf x -quit)" ||
      die "无法检查 $node 的目录。" '检查介质 I/O 或换盘。'
  fi
  if [[ -n "$entries" ]]; then HAS_FILES=1; fi
  release_media_mount || die '无法卸载本脚本的只读检查挂载。' '按下方清理提示操作；不会进入格式化或烧录。'
}

inspect_media() {
  local row node
  HAS_FILES=0
  mapfile -t MEDIA_ROWS <<< "$MEDIA_LAYOUT"
  probe_media "$TARGET_DISK"
  if (( ${#MEDIA_ROWS[@]} == 1 )); then
    [[ -z "$PROBE_TABLE" ]] ||
      die '分区表存在但无法识别其分区。' '不要继续烧录，核对分区表或更换介质。'
    if [[ -z "$PROBE_TYPE" && -z "$PROBE_USAGE" && "$DISK_CONTENT" == zero ]]; then
      printf '介质无分区、未识别到签名且全盘为零，跳过格式化。\n'
      return 0
    fi
    [[ "$PROBE_USAGE" == filesystem ]] ||
      die '无法确认整盘文件系统，且介质不是已验证的空白盘。' '换用已知为空的介质或受支持的文件系统。'
    inspect_files "$TARGET_DISK" "$PROBE_TYPE"
  else
    [[ ( "$PROBE_TABLE" == dos || "$PROBE_TABLE" == gpt ) && -z "$PROBE_TYPE" && -z "$PROBE_USAGE" ]] ||
      die '整盘分区表无法识别或存在冲突签名。' '核对分区布局或更换介质。'
    for row in "${MEDIA_ROWS[@]:1}"; do
      read -r node _ <<< "$row"
      probe_media "$node"
      [[ "$PROBE_USAGE" == filesystem && -z "$PROBE_TABLE" ]] ||
        die "分区 $node 无法确认是受支持的文件系统。" '未知、加密或损坏的分区不会被当成空盘；请更换介质。'
      inspect_files "$node" "$PROBE_TYPE"
    done
  fi
  if (( ! HAS_FILES )); then printf '文件系统检查完成，未发现文件，跳过格式化。\n'; fi
}

format_media() {
  local row part number link layout
  local -a wipe_nodes=()
  check_source
  # 从已检查的拓扑中取得分区，且复核各分区的 by-id 链接。
  for row in "${MEDIA_ROWS[@]:1}"; do
    read -r part _ <<< "$row"
    if ! read -r number < "/sys/class/block/${part##*/}/partition" || [[ ! "$number" =~ ^[1-9][0-9]*$ ]]; then
      die "无法确认 $part 的分区号。" '未格式化，请重新识别目标盘。'
    fi
    link="$TARGET_ID-part$number"
    [[ -L "$link" && "$(readlink -f -- "$link")" == "$part" ]] ||
      die "无法确认 $part 对应的稳定设备链接。" '未格式化，请重新连接设备后重试。'
    wipe_nodes+=("$link")
  done
  if ! check_target || ! check_media_layout; then
    die '格式化确认已失效，设备身份或布局发生变化。' '未格式化、未烧录，请重新选择目标。'
  fi

  # 先清理旧分区，再清理整盘签名（含备份分区表）。
  sudo wipefs --all -- "${wipe_nodes[@]}" "$TARGET_ID" ||
    die '清除旧签名失败；介质可能已被部分修改。' '没有烧录镜像；检查设备或换盘。'
  sudo blockdev --rereadpt "$TARGET_ID" ||
    die '清除签名后无法重新读取分区表。' '没有烧录镜像；检查设备是否被占用。'
  check_target || die '签名清理后无法安全确认目标。' '没有烧录镜像；检查连接和挂载情况。'
  layout="$(media_layout)"
  [[ "$layout" != *$'\n'* ]] ||
    die '旧分区仍存在，拒绝创建整盘 FAT32。' '没有烧录镜像；检查分区表和设备占用。'
  sudo mkfs.fat -I -F 32 "$TARGET_ID" ||
    die 'FAT32 快速格式化失败。' '没有烧录镜像；检查介质与 dosfstools。'
  sudo blockdev --flushbufs "$TARGET_ID" ||
    die '格式化后刷新缓存失败。' '没有烧录镜像；检查介质 I/O。'
  check_target || die '格式化后无法安全确认目标。' '没有烧录镜像；检查是否已自动挂载。'
  [[ "$(media_layout)" == "$layout" ]] ||
    die '格式化后设备布局意外变化。' '没有烧录镜像；重新核对介质。'
  probe_media "$TARGET_DISK"
  [[ "$PROBE_TYPE" == vfat && "$PROBE_USAGE" == filesystem && -z "$PROBE_TABLE" ]] &&
    sudo fsck.fat -n "$TARGET_ID" ||
    die '快速格式化结果校验失败。' '没有烧录镜像；排查 U 盘、读卡器或更换介质。'
  MEDIA_LAYOUT="$layout"
  printf 'FAT32 快速格式化及核验通过。取消下一步会保留已格式化状态。\n'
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

  MEDIA_LAYOUT="$(media_layout)"
  scan_full_disk
  if ! check_target || ! check_media_layout; then
    die '全盘读取后目标盘状态发生变化。' '未格式化、未烧录；重新识别设备。'
  fi
  inspect_media
  if ! check_target || ! check_media_layout; then
    die '文件检查后目标盘状态发生变化。' '未格式化、未烧录；重新识别设备。'
  fi
  FORMATTED=0
  if (( HAS_FILES )); then
    for command in wipefs mkfs.fat fsck.fat; do
      command -v "$command" >/dev/null ||
        die "发现已有文件，缺少格式化工具 $command。" '按 README 第 3.3 节安装 dosfstools 和 util-linux。'
    done
    printf '\n检测到已有文件：%s。快速格式化会清除该盘数据，脚本不备份。\n' "$TARGET_DISK"
    while true; do
      IFS= read -r -p "输入 FORMAT $TARGET_DISK 确认格式化（r 返回列表）：" CONFIRM </dev/tty ||
        die '已取消格式化确认。' '未格式化、未烧录。'
      if [[ "$CONFIRM" == r ]]; then
        scan_usb_disks
        continue 2
      fi
      if [[ "$CONFIRM" == "FORMAT $TARGET_DISK" ]]; then
        format_media
        FORMATTED=1
        break
      fi
      printf '格式化确认不匹配；没有写入设备，请重新输入。\n' >&2
    done
  fi

  CANCEL_NOTE='未写入设备。'
  if (( FORMATTED )); then CANCEL_NOTE='介质已格式化，但未烧录镜像。'; fi
  printf '\n即将覆盖整个 %s，数据将被清除。\n' "$TARGET_DISK"
  while true; do
    IFS= read -r -p "输入完整目标路径 $TARGET_DISK 确认烧录（r 返回列表）：" CONFIRM </dev/tty || die '已取消烧录确认。' "$CANCEL_NOTE"
    if [[ "$CONFIRM" == r ]]; then
      printf '%s\n' "$CANCEL_NOTE"
      scan_usb_disks
      continue 2
    fi
    if [[ "$CONFIRM" != "$TARGET_DISK" ]]; then
      printf '烧录确认路径不匹配；未烧录镜像，请重新输入。\n' >&2
      continue
    fi
    check_source
    if check_target && check_media_layout; then
      break 2
    fi
    die '烧录确认已失效，设备身份或布局发生变化。' "$CANCEL_NOTE 请重新选择并检查目标盘。"
  done
done

if [[ "$METHOD" == dd ]]; then
  printf '开始 dd 写入：%s\n' "$TARGET_DISK"
  xz -dc -- "$ARCHIVE" | sudo dd of="$TARGET_ID" bs=4M iflag=fullblock status=progress conv=nocreat,notrunc,fsync || die 'dd 写入或解压失败，介质内容不完整。' '检查 dmesg、USB 连接和读卡器；重新运行完整烧录流程，不要使用当前介质。'
  sudo blockdev --flushbufs "$TARGET_ID" || die '写入后刷新设备缓存失败。' '检查设备 I/O，重新烧录并验证；不要使用当前介质。'
  check_target || die '写入后无法安全复核目标盘。' '不要使用该介质；检查连接或自动挂载情况后重新完整烧录。'
  READ_SHA="$(sudo dd if="$TARGET_ID" bs=4M count="$IMAGE_BYTES" iflag=fullblock,count_bytes status=progress | sha256sum)" || die '无法完整读回目标盘。' '检查 USB 连接和 dmesg；更换故障介质后重新烧录。'
  READ_SHA="${READ_SHA%% *}"
  [[ "$READ_SHA" == "$IMAGE_SHA" ]] || die "写后读回 SHA256 不匹配：$READ_SHA" '检查 USB 盘/读卡器和 dmesg，换设备后重新烧录；此介质不可投入使用。'
  printf 'dd 写入和全镜像读回校验通过：%s\n' "$READ_SHA"
else
  sudo "$IMAGER" --cli --sha256 "$ARCHIVE_SHA" "$ARCHIVE" "$TARGET_DISK" || die 'Imager 写入或默认写后校验失败。' '查看 Imager 输出和设备日志；更换故障介质后重新运行，不要使用当前介质。'
  printf 'Imager 写入及默认写后校验通过。\n'
fi
printf '完成；请安全移除介质，再进行树莓派真实启动验收。\n'
