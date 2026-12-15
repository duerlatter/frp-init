#!/usr/bin/env bash
# Ubuntu 宿主机：准备工作镜像，并生成可烧录的压缩包。
if [[ "${BASH_SOURCE[0]}" != "$0" ]]; then
  printf '[错误][启动] 请直接运行 pack-image.sh，不能使用 source。\n' >&2
  return 2
fi
set -Eeuo pipefail

ROOT="$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")/../.." && pwd -P)"
BUILD="$ROOT/build"
IMAGE_NAME=frp-pi.img
IMAGE="$BUILD/$IMAGE_NAME"
ARCHIVE="$BUILD/frp-pi.img.xz"
SUM_FILE="$ARCHIVE.sha256"
MARKER="$BUILD/VALIDATION_ONLY_DO_NOT_FLASH.txt"
INIT_NAME=frp-init-linux-arm64
STAGE_NAME=stage-image
MANIFEST=build-artifacts.sha256
FRPC_NAME=frpc-linux-arm64
FRPC_SUM_NAME="$FRPC_NAME.sha256"
FRPC_CACHE="$BUILD/$FRPC_NAME"
FRPC_LEGACY="$ROOT/assets/$FRPC_NAME"
FRPC=''
FRPC_SHA=''
FRPC_PENDING=0
WORK_IMAGE="$IMAGE"
CHECK_MNT=''
CHECK_LOOP=''
LOOP_ATTEMPTED=0
IMPORT_DIR=''
CLEANUP_FAILED=0
TMP_DIR=''
COMPILE_DIR=''
PUBLISH_TEMP=''
PUBLISH_BACKUP=''
PUBLISH_FILES=()
PUBLISHED_ITEMS=()
LAST_PUBLISH_PHASE=''
PHASE='宿主机预检'

usage() {
  cat <<'EOF'
用法：./script/host/pack-image.sh [--check|--help]
  无参数   交互选择 FRPC、核验或构建程序、导入、注入并压缩镜像
  --check  只核验已有 FRPC、镜像和压缩包，不询问、不发布产物
  --help   显示本帮助
EOF
}

ui_log() { printf '[%s][%s] %s\n' "$1" "$PHASE" "$2" >&2; }
info() { ui_log 信息 "$1"; }
warn() { ui_log 警告 "$1"; }

pack_impact() {
  local item
  if (( ${#PUBLISHED_ITEMS[@]} )); then
    printf '  已发布：' >&2
    for item in "${PUBLISHED_ITEMS[@]}"; do printf ' %s；' "$item" >&2; done
    printf '\n' >&2
  else
    printf '  已发布：本次没有已确认完成发布的产物。\n' >&2
  fi
  if [[ -n "$PUBLISH_TEMP" ]]; then
    printf '  当前批次：发布未完成，将尝试回滚。\n' >&2
  elif [[ "$LAST_PUBLISH_PHASE" == "$PHASE" ]]; then
    printf '  当前阶段的产物已发布；后续操作未完成。\n' >&2
  else
    printf '  当前阶段未替换已有产物。\n' >&2
  fi
}

report_failure() {
  ui_log 错误 "$1"
  pack_impact
  printf '  下一步：%s\n' "$2" >&2
}

die() {
  report_failure "$1" "$2"
  exit 1
}

unexpected_error() {
  if (( BASH_SUBSHELL == 0 )); then
    report_failure "步骤执行失败（第 $2 行，退出码 $1）。" '查看上方命令输出，处理后重新运行。'
  fi
}

cleanup_error() {
  CLEANUP_FAILED=1
  report_failure "临时资源清理失败：$1" '用 findmnt 和 sudo losetup -l -O NAME,BACK-FILE 核对；必要时先卸载，再释放本次 loop。'
  printf '  保留现场：镜像 %q；挂载点 %q；loop %q。\n' "$WORK_IMAGE" "$CHECK_MNT" "$CHECK_LOOP" >&2
  return 1
}

unmount_rootfs() {
  [[ -n "$CHECK_MNT" ]] || return 0
  if mountpoint -q "$CHECK_MNT"; then
    sudo umount "$CHECK_MNT" || cleanup_error '无法卸载 rootfs；可以用 sudo fuser -vm 查看占用。'
  elif [[ $? != 32 ]]; then
    cleanup_error '无法确认临时挂载点状态。'
  fi
}

release_rootfs() {
  local mappings
  unmount_rootfs || return 1
  if (( LOOP_ATTEMPTED )); then
    # losetup -d 可能只标记延迟释放；确认 backing file 不再被映射。
    if [[ -n "$CHECK_LOOP" ]] && ! sudo losetup -d "$CHECK_LOOP"; then
      cleanup_error '无法释放本次 loop。'
      return 1
    fi
    if ! sudo udevadm settle ||
      ! mappings="$(sudo losetup -j "$WORK_IMAGE")" || [[ -n "$mappings" ]]; then
      cleanup_error '无法确认本次 loop 已释放。'
      return 1
    fi
    LOOP_ATTEMPTED=0
    CHECK_LOOP=''
  fi
  if [[ -n "$CHECK_MNT" ]]; then
    rmdir -- "$CHECK_MNT" || { cleanup_error '无法删除临时挂载目录。'; return 1; }
    CHECK_MNT=''
  fi
}

cleanup() {
  local status=$? name rollback_failed=0
  trap - EXIT
  if [[ -n "$PUBLISH_TEMP" ]]; then
    # 发布前已保留旧文件；临时文件消失意味着对应的替换已完成。
    for name in "${PUBLISH_FILES[@]}"; do
      [[ ! -e "$PUBLISH_TEMP/$name" ]] || continue
      if [[ -f "$PUBLISH_BACKUP/$name" ]]; then
        mv -fT -- "$PUBLISH_BACKUP/$name" "$BUILD/$name" || rollback_failed=1
      else
        rm -f -- "$BUILD/$name" || rollback_failed=1
      fi
    done
    if (( rollback_failed )); then
      ui_log 错误 '回滚操作未全部完成；不能确认原产物已恢复。'
      printf '  下一步：保留恢复目录，核对受影响的文件及摘要后再重试。\n' >&2
    else
      warn '已执行回滚操作；重试前请核对受影响的产物。'
    fi
    printf '  恢复目录：%q\n' "$PUBLISH_BACKUP" >&2
    exit 1
  fi
  (( CLEANUP_FAILED == 0 )) && release_rootfs || exit 1
  if [[ -n "$IMPORT_DIR" ]]; then
    if [[ -d "$IMPORT_DIR/previous" ]]; then
      rm -f -- "$IMPORT_DIR/previous/$IMAGE_NAME" "$IMPORT_DIR/previous/$FRPC_NAME" "$IMPORT_DIR/previous/$FRPC_SUM_NAME" &&
        rmdir -- "$IMPORT_DIR/previous" || { warn "无法清理临时备份目录：$IMPORT_DIR/previous"; status=1; }
    fi
    if ! rm -f -- "$IMPORT_DIR/$IMAGE_NAME" "$IMPORT_DIR/ca.pem" "$IMPORT_DIR/$FRPC_NAME" "$IMPORT_DIR/$FRPC_SUM_NAME" ||
      ! rmdir -- "$IMPORT_DIR"; then
      warn "无法清理临时导入目录：$IMPORT_DIR。确认无挂载后可手动处理。"
      status=1
    fi
  fi
  if [[ -n "$TMP_DIR" ]]; then rm -rf -- "$TMP_DIR" || { warn "无法清理压缩临时目录：$TMP_DIR"; status=1; }; fi
  if [[ -n "$COMPILE_DIR" ]]; then rm -rf -- "$COMPILE_DIR" || { warn "无法清理构建临时目录：$COMPILE_DIR"; status=1; }; fi
  exit "$status"
}
trap cleanup EXIT
trap 'cancel "已取消当前操作（Ctrl+C）。" 130' INT
trap 'cancel "当前操作已终止（SIGTERM）。" 143' TERM
trap 'unexpected_error "$?" "$LINENO"' ERR

[[ $# -le 1 ]] || { usage >&2; exit 2; }
MODE="${1:-pack}"
case "$MODE" in
  pack|--check) ;;
  --help|-h) usage; exit 0 ;;
  *) usage >&2; exit 2 ;;
esac
if [[ "$MODE" == --check ]]; then PHASE='只读核验'; fi

check_validation_marker() {
  [[ ! -e "$MARKER" && ! -L "$MARKER" ]] || die '存在验证专用镜像标记，禁止打包。' '按 README 第 2 节重新注入真实配置并验收；核对后人工归档标记，不要仅删除标记来绕过检查。'
}

https_origin() {
  python3 -c '
import json
import sys
from urllib.parse import urlsplit

try:
    mode = sys.argv[1]
    if mode == "ca":
        ref = json.load(sys.stdin).get("caCertFile", "")
        if ref not in ("", "/etc/frp-init/ca.pem"):
            sys.exit(1)
        print(ref)
        sys.exit(0)
    value = sys.stdin.read() if mode == "input" else json.load(sys.stdin)["serverBaseURL"]
    if not isinstance(value, str):
        raise ValueError("expected URL string")
    url = urlsplit(value)
    port = url.port
    valid = (
        not any(c.isspace() or ord(c) < 32 or ord(c) == 127 for c in value)
        and url.scheme == "https"
        and url.hostname
        and url.hostname.rstrip(".") != "config.example.com"
        and "@" not in url.netloc
        and not url.netloc.endswith(":")
        and url.path in ("", "/")
        and not any(c in value for c in "?#")
        and (port is None or 1 <= port <= 65535)
    )
except (AttributeError, KeyError, TypeError, ValueError):
    valid = False
if not valid:
    sys.exit(1)
print(value)
' "$1"
}

cancel() {
  info "${1:-已取消当前步骤。}"
  pack_impact
  exit "${2:-1}"
}

menu() {
  local label="$1" default="$2" reuse="$3" redo="$4" input
  while true; do
    info "$label"
    [[ -z "$reuse" ]] || printf '  1) %s\n' "$reuse" >&2
    printf '  2) %s\n  0) 取消\n' "$redo" >&2
    read -r -p "操作编号 [回车选 $default]：" input <&7 || cancel
    CHOICE="${input:-$default}"
    case "$CHOICE" in
      0) cancel ;;
      1) [[ -z "$reuse" ]] || return 0 ;;
      2) return 0 ;;
    esac
    warn '操作编号无效。请输入当前菜单显示的编号。'
  done
}

file_sha() {
  local result
  result="$(sha256sum < "$1")" || return 1
  printf '%s\n' "${result%% *}"
}

safe_destination() {
  [[ ! -L "$1" && ( ! -e "$1" || -f "$1" ) ]] ||
    die "产物路径不是普通文件：$1" '请人工核对或移走该路径；脚本不会覆盖。'
}

publish_set() {
  local temp="$1" backup="$2" name
  shift 2
  # 先给旧文件留恢复点，不移动旧文件，直到新文件全部校验完成。
  for name in "$@"; do
    safe_destination "$BUILD/$name"
    [[ -s "$temp/$name" && ! -L "$temp/$name" ]] || die "缺少待发布文件：$name" '检查临时产物后重试。'
    if [[ "$name" == "$IMAGE_NAME" ]]; then
      if (( HAS_IMAGE )); then
        [[ "$IMAGE" -ef "/proc/$$/fd/9" ]] || die '原工作镜像路径已变化。' '停止并发操作后重试。'
      else
        [[ ! -e "$IMAGE" ]] || die '工作镜像已由其他操作创建，不会覆盖。' '核对已有镜像后重试。'
      fi
    fi
    if [[ -e "$BUILD/$name" ]]; then
      ln -T -- "$BUILD/$name" "$backup/$name" || die "无法备份 $name" '检查 build/ 权限与文件系统。'
    fi
  done
  PUBLISH_FILES=("$@")
  PUBLISH_BACKUP="$backup"
  PUBLISH_TEMP="$temp"
  for name in "$@"; do
    safe_destination "$BUILD/$name"
    if [[ -e "$backup/$name" ]]; then
      [[ "$BUILD/$name" -ef "$backup/$name" ]] && mv -fT -- "$temp/$name" "$BUILD/$name" ||
        die "无法替换 $name，或原路径已变化。" '检查 build/ 权限与并发操作；脚本会尝试恢复旧文件。'
    else
      # GNU mv -n 在跳过已存在文件时也可能返回成功，再确认临时文件已移走。
      mv -nT -- "$temp/$name" "$BUILD/$name" && [[ ! -e "$temp/$name" ]] ||
        die "无法发布 $name，或目标已被创建。" '检查 build/ 权限与并发操作；不会覆盖新出现的文件。'
    fi
  done
  PUBLISH_TEMP=''
  LAST_PUBLISH_PHASE="$PHASE"
}

valid_elf() {
  local path="$1" arch="$2" info
  [[ -f "$path" && -r "$path" && -s "$path" && ! -L "$path" ]] || return 1
  info="$(LC_ALL=C file -b -- "$path")" || return 1
  [[ "$info" == 'ELF 64-bit LSB '*executable* ]] || return 1
  [[ "$info" == *'version 1 (SYSV)'* || "$info" == *'version 1 (GNU/Linux)'* ]] || return 1
  case "$arch" in
    amd64) [[ "$info" == *x86-64* ]] ;;
    arm64) [[ "$info" == *'ARM aarch64'* ]] ;;
    *) return 1 ;;
  esac
}

build_manifest() {
  local dir="$1" init_sha stage_sha
  init_sha="$(file_sha "$dir/$INIT_NAME")" || return 1
  stage_sha="$(file_sha "$dir/$STAGE_NAME")" || return 1
  printf '%s  build/%s\n%s  build/%s\n' "$init_sha" "$INIT_NAME" "$stage_sha" "$STAGE_NAME"
}

check_build() {
  local manifest
  local lines=()
  [[ -f "$BUILD/$MANIFEST" && ! -L "$BUILD/$MANIFEST" && -x "$BUILD/$INIT_NAME" && -x "$BUILD/$STAGE_NAME" ]] || return 1
  valid_elf "$BUILD/$INIT_NAME" arm64 && valid_elf "$BUILD/$STAGE_NAME" "$HOST_ARCH" || return 1
  manifest="$(build_manifest "$BUILD")" || return 1
  mapfile -t lines < "$BUILD/$MANIFEST" || return 1
  case "${#lines[@]}" in
    2) ;;
    3) [[ "${lines[2]}" =~ ^[a-f0-9]{64}'  assets/frpc-linux-arm64'$ ]] || return 1 ;;
    *) return 1 ;;
  esac
  [[ "${lines[0]}"$'\n'"${lines[1]}" == "$manifest" ]]
}

build_project() {
  local host frpc_sha
  command -v go >/dev/null && command -v gcc >/dev/null ||
    die '缺少 Go 或 gcc。' '按 README 第 0 节安装 Go 和 build-essential 后重试。'
  host="$(go env GOHOSTOS GOHOSTARCH)"
  [[ "$host" == $'linux\n'"$HOST_ARCH" ]] || die 'Go 工具链与 Linux 宿主机架构不匹配。' '按 README 第 0 节检查 PATH 和 Go 安装。'
  frpc_sha="$(file_sha "$FRPC")"
  COMPILE_DIR="$(mktemp -d "$BUILD/.pack-build.XXXXXX")"
  info '开始验证 Go 依赖、运行测试与静态检查，然后构建设备端和宿主机程序。'
  (
    cd -- "$ROOT"
    export GOOS=linux GOARCH="$HOST_ARCH" CGO_ENABLED=0 FRP_TEST_FRPC="$FRPC"
    go mod download && go mod verify && go test -count=1 ./... &&
      CGO_ENABLED=1 go test -race -count=1 ./... && go vet ./... &&
      GOARCH=arm64 go build -trimpath -o "$COMPILE_DIR/$INIT_NAME" ./cmd/frp-init &&
      go build -trimpath -o "$COMPILE_DIR/$STAGE_NAME" ./cmd/stage-image
  ) || die '项目测试或构建失败，未替换旧构建产物。' '修复上方 Go 错误后重新构建；不要跳过测试。'
  [[ -x "$COMPILE_DIR/$INIT_NAME" && -x "$COMPILE_DIR/$STAGE_NAME" ]] &&
    valid_elf "$COMPILE_DIR/$INIT_NAME" arm64 && valid_elf "$COMPILE_DIR/$STAGE_NAME" "$HOST_ARCH" &&
    [[ "$(file_sha "$FRPC")" == "$frpc_sha" ]] ||
    die '新构建产物架构或权限异常，或 FRPC 在构建期间发生变化。' '核对宿主机工具链和 FRPC 文件后重试。'
  build_manifest "$COMPILE_DIR" > "$COMPILE_DIR/$MANIFEST"
  mkdir -- "$COMPILE_DIR/previous"
  publish_set "$COMPILE_DIR" "$COMPILE_DIR/previous" "$INIT_NAME" "$STAGE_NAME" "$MANIFEST"
  PUBLISHED_ITEMS+=('Go 程序及 SHA256 清单')
  info "构建及核验通过，已发布 $INIT_NAME、$STAGE_NAME 和 $MANIFEST。"
}

assert_no_mapping() {
  local mappings
  mappings="$(sudo losetup -j "$1")" || die '无法查询镜像 loop 状态。' '检查 sudo 权限和 losetup。'
  [[ -z "$mappings" ]] || die "镜像仍有 loop 映射：$mappings" '仅对本镜像先卸载再释放 loop，然后重试。'
}

prepare_workspace() {
  if [[ -z "$IMPORT_DIR" ]]; then
    IMPORT_DIR="$(mktemp -d "$BUILD/.pack-import.XXXXXX")"
  fi
}

has_frpc_cache() {
  [[ -e "$FRPC_CACHE" || -L "$FRPC_CACHE" || -e "$BUILD/$FRPC_SUM_NAME" || -L "$BUILD/$FRPC_SUM_NAME" ]]
}

cached_frpc_sha() {
  local sum="$BUILD/$FRPC_SUM_NAME" digest
  local lines=()
  [[ -f "$sum" && -r "$sum" && ! -L "$sum" ]] && valid_elf "$FRPC_CACHE" arm64 || return 1
  mapfile -t lines < "$sum" || return 1
  digest="$(file_sha "$FRPC_CACHE")" || return 1
  (( ${#lines[@]} == 1 )) && [[ "${lines[0]}" == "$digest  $FRPC_NAME" ]] || return 1
  printf '%s\n' "$digest"
}

choose_frpc() {
  local source digest
  safe_destination "$FRPC_CACHE"
  safe_destination "$BUILD/$FRPC_SUM_NAME"
  if digest="$(cached_frpc_sha)"; then
    menu "FRPC 缓存已通过核验：$FRPC_CACHE" 1 '复用已保存的 FRPC' '重新指定 FRPC 文件'
    if [[ "$CHOICE" == 1 ]]; then
      FRPC="$FRPC_CACHE"
      FRPC_SHA="$digest"
      info '复用已核验的 FRPC 缓存。'
      return 0
    fi
  elif has_frpc_cache; then
    warn 'FRPC 缓存未通过核验，请重新指定二进制文件。'
  else
    info '尚无 FRPC 缓存，请指定待注入的二进制文件。'
  fi

  while true; do
    IFS= read -r -p 'Linux arm64 FRPC 二进制绝对路径 [0 取消]：' source <&7 || cancel
    [[ "$source" != 0 ]] || cancel
    if [[ "$source" != /* ]] || ! valid_elf "$source" arm64; then
      warn 'FRPC 路径或文件不符合要求。请输入已解压、可读的 Linux arm64 二进制文件的绝对路径，无需引号。'
      continue
    fi
    prepare_workspace
    FRPC="$IMPORT_DIR/$FRPC_NAME"
    cp -- "$source" "$FRPC" || die '无法复制 FRPC。' '检查源文件权限或 build/ 空间后重试。'
    chmod 0600 -- "$FRPC"
    if ! cmp -s -- "$source" "$FRPC" || ! valid_elf "$FRPC" arm64; then
      warn 'FRPC 副本没有通过核验。请确认原文件未被并发修改，或另选文件。'
      continue
    fi
    FRPC_SHA="$(file_sha "$FRPC")"
    printf '%s  %s\n' "$FRPC_SHA" "$FRPC_NAME" > "$IMPORT_DIR/$FRPC_SUM_NAME"
    FRPC_PENDING=1
    info 'FRPC 副本及摘要已核验；将在镜像核验通过后发布。'
    return 0
  done
}

load_frpc_for_check() {
  if has_frpc_cache; then
    FRPC_SHA="$(cached_frpc_sha)" ||
      die 'FRPC 缓存或 SHA256 校验失败。' '运行打包向导重新选择 FRPC，不会回退到旧文件。'
    FRPC="$FRPC_CACHE"
  else
    valid_elf "$FRPC_LEGACY" arm64 ||
      die '找不到可用于核验镜像的 FRPC 缓存。' '运行打包向导导入匹配的 FRPC；只有历史镜像可使用原 assets 文件。'
    FRPC="$FRPC_LEGACY"
    FRPC_SHA="$(file_sha "$FRPC")"
  fi
}

copy_image() {
  local source="$1"
  prepare_workspace
  WORK_IMAGE="$IMPORT_DIR/$IMAGE_NAME"
  info "准备工作镜像的临时副本，来源：$source"
  case "$source" in
    *.img.xz)
      xz -dc -- "$source" > "$WORK_IMAGE" || die '源镜像解压失败。' '检查压缩文件完整性和 build/ 空间后重试。'
      ;;
    *.img)
      cp -- "$source" "$WORK_IMAGE" && cmp -s -- "$source" "$WORK_IMAGE" ||
        die '复制失败或副本与源镜像不一致。' '检查 build/ 空间及源文件状态，停止并发修改后重试。'
      ;;
  esac
  [[ -s "$WORK_IMAGE" ]] || die '导入后的镜像为空。' '核对源文件后重试。'
  chmod 0600 -- "$WORK_IMAGE"
  # 复制品发布前先锁住其 inode；有旧镜像时继续持有旧 inode 的锁。
  exec 10<"$WORK_IMAGE"
  flock -n 10 || die '无法锁住镜像副本。' '检查 build/ 文件系统后重试。'
}

import_source() {
  local source active
  while true; do
    IFS= read -r -p '源镜像绝对路径（.img 或 .img.xz）[0 取消]：' source <&7 || cancel
    [[ "$source" != 0 ]] || cancel
    if [[ "$source" == /* && ( "$source" == *.img || "$source" == *.img.xz ) && -f "$source" && -r "$source" && -s "$source" ]]; then
      active="$(sudo losetup -j "$source")" || die '无法查询源镜像 loop 状态。' '核对源文件和 sudo 权限。'
      if [[ -z "$active" ]]; then break; fi
      warn '源镜像仍有关联的 loop 设备。请核对挂载并清理对应映射，或改用另一个源镜像。'
    else
      warn '镜像路径或文件不符合要求。请输入可读、非空的 .img 或 .img.xz 文件的绝对路径，无需引号。'
    fi
  done
  copy_image "$source"
}

mount_image() {
  local mode="$1" partitions part devno
  local args=(--find --show --partscan)
  local options=ro,noload,nodev,nosuid
  if [[ "$mode" == rw ]]; then
    [[ -n "$IMPORT_DIR" && "$WORK_IMAGE" == "$IMPORT_DIR/$IMAGE_NAME" ]] ||
      die '拒绝读写挂载非临时副本。' '请通过打包向导重新导入。'
    options=rw,nodev,nosuid,noexec
  else
    args+=(--read-only)
  fi
  CHECK_MNT="$(mktemp -d "$BUILD/.pack-check.XXXXXX")"
  LOOP_ATTEMPTED=1
  CHECK_LOOP="$(sudo losetup "${args[@]}" "$WORK_IMAGE")" || die '无法分配镜像 loop。' '检查空闲 loop、权限及残留映射。'
  sudo udevadm settle || die 'udev 设备信息同步失败。' '核对 loop 分区与 udev 状态。'
  partitions="$(lsblk -nrpo PATH,TYPE,FSTYPE,LABEL "$CHECK_LOOP")" || die '无法读取分区信息。' '检查镜像分区表。'
  local parts=()
  mapfile -t parts < <(awk '$2 == "part" && $3 == "ext4" && $4 == "rootfs" { print $1 }' <<< "$partitions")
  (( ${#parts[@]} == 1 )) || die "未找到唯一的 ext4 rootfs（找到 ${#parts[@]} 个）。" '检查 Raspberry Pi OS Lite 镜像，必要时按 README 第 2 节人工确认分区。'
  part="${parts[0]}"
  [[ -b "$part" && "$part" == "${CHECK_LOOP}p"* && "${part#"${CHECK_LOOP}p"}" =~ ^[0-9]+$ ]] ||
    die "rootfs 不是本次 loop 的分区：$part" '检查 loop 分区扫描和 udev 状态。'
  sudo mount -o "$options" "$part" "$CHECK_MNT" || die "无法挂载 rootfs（$mode）。" '检查文件系统和磁盘 I/O。'
  devno="$(mountpoint -x "$part")"
  [[ "$(mountpoint -d "$CHECK_MNT")" == "$devno" ]] || die '临时挂载点不对应所选分区。' '检查挂载点与设备，不要继续注入。'
}

valid_ca() {
  python3 -c '
import ssl
import sys
try:
    ssl.SSLContext(ssl.PROTOCOL_TLS_CLIENT).load_verify_locations(cadata=sys.stdin.read())
except (ssl.SSLError, ValueError):
    sys.exit(1)
'
}

first_run_template() {
  # 从 Go 端唯一的模板读取，避免脚本保留第二份可能过期的 systemd 单元。
  awk '
    { sub(/\r$/, "") }
    /^const FirstRunUnit = `/ { sub(/^const FirstRunUnit = `/, ""); reading=1 }
    reading && /^`$/ { closed=1; exit }
    reading { print }
    END { if (!closed) exit 1 }
  ' "$ROOT/internal/units/units.go"
}

inspect_image() {
  local path raw mode ca_ref='' unit link template name present=0 cmp_status
  local ca="$CHECK_MNT/etc/frp-init/ca.pem"
  local config="$CHECK_MNT/etc/frp-init/config.json"
  unit="$CHECK_MNT/etc/systemd/system/frp-init-firstrun.service"
  link="$CHECK_MNT/etc/systemd/system/multi-user.target.wants/frp-init-firstrun.service"
  IMAGE_REASON=''
  SERVER_BASE=''
  OLD_CA=none
  for path in \
    etc etc/frp-init etc/frp-init/config.json etc/frp-init/ca.pem \
    etc/systemd etc/systemd/system etc/systemd/system/frp-init-firstrun.service \
    etc/systemd/system/multi-user.target.wants usr usr/local usr/local/bin \
    usr/local/bin/frp-init usr/local/bin/frpc; do
    sudo test ! -L "$CHECK_MNT/$path" || die "托管路径是符号链接：/$path" '请使用可信源镜像；不会自动修复危险路径。'
  done
  sudo test -f "$CHECK_MNT/etc/os-release" || die '镜像缺少 /etc/os-release。' '核对 Raspberry Pi OS Lite arm64 的 rootfs。'

  for path in "$config" "$ca" "$unit" "$CHECK_MNT/usr/local/bin/frp-init" "$CHECK_MNT/usr/local/bin/frpc"; do
    if sudo test -e "$path"; then
      sudo test -f "$path" || die "镜像托管路径不是普通文件：${path#"$CHECK_MNT"}" '核对镜像来源和文件类型。'
      present=1
    fi
  done
  if sudo test -e "$link" || sudo test -L "$link"; then present=1; fi
  if (( ! present )); then
    IMAGE_STATE=fresh
    IMAGE_REASON='未发现已注入的 FRP 托管文件。'
    return 0
  fi

  IMAGE_STATE=invalid
  if sudo test -f "$config"; then
    raw="$(sudo cat "$config")" || die '无法读取镜像配置。' '核对文件权限和镜像 I/O。'
    mode="$(sudo stat -c '%a' "$config")"
    if ! SERVER_BASE="$(printf '%s' "$raw" | https_origin json)"; then
      IMAGE_REASON='镜像缺少有效的非占位 HTTPS 配置。'
    elif [[ "$mode" != 600 ]]; then
      IMAGE_REASON='镜像配置权限不是 0600。'
    fi
    if ! ca_ref="$(printf '%s' "$raw" | https_origin ca)"; then
      ca_ref=unknown
    fi
  else
    IMAGE_REASON='镜像配置缺失。'
  fi

  if sudo test -f "$ca"; then
    raw="$(sudo cat "$ca")" || die '无法读取镜像中的 CA。' '核对文件权限和镜像 I/O。'
    if printf '%s\n' "$raw" | valid_ca; then
      OLD_CA=keep
    else
      OLD_CA=invalid
    fi
    if [[ "$OLD_CA" != keep || "$ca_ref" != /etc/frp-init/ca.pem ]]; then
      IMAGE_REASON='镜像的私有 CA 文件或配置不匹配。'
    fi
  elif [[ -n "$ca_ref" ]]; then
    OLD_CA=invalid
    IMAGE_REASON='镜像 CA 配置异常或缺少所引用的 CA 文件。'
  fi
  [[ -z "$IMAGE_REASON" ]] || return 0

  for name in frp-init frpc; do
    if ! sudo test -s "$CHECK_MNT/usr/local/bin/$name" || ! sudo test -x "$CHECK_MNT/usr/local/bin/$name"; then
      IMAGE_REASON="镜像缺少可执行的 $name。"
      return 0
    fi
    path="$FRPC"
    [[ "$name" != frp-init ]] || path="$BUILD/$INIT_NAME"
    if sudo cmp -s -- "$path" "$CHECK_MNT/usr/local/bin/$name"; then
      continue
    else
      cmp_status=$?
      [[ "$cmp_status" == 1 ]] || die "无法比较镜像里的 $name。" '核对文件状态和磁盘 I/O。'
      if [[ "$name" == frpc ]]; then
        IMAGE_REASON='镜像内的 frpc 与本次选择的 FRPC 不一致。'
      else
        IMAGE_REASON="镜像内的 $name 与当前构建产物不一致。"
      fi
      return 0
    fi
  done
  if ! sudo test -s "$unit"; then
    IMAGE_REASON='firstrun systemd 单元缺失或为空。'
    return 0
  fi
  raw="$(sudo cat "$unit")" || die '无法读取镜像里的 firstrun 单元。' '核对文件权限和镜像 I/O。'
  template="$(first_run_template)" || die '无法读取项目的 firstrun 单元模板。' '确认项目源码完整后重试。'
  if [[ "$raw" != "$template" ]] ||
    ! sudo test -L "$link" || [[ "$(sudo readlink "$link")" != '../frp-init-firstrun.service' ]]; then
    IMAGE_REASON='firstrun systemd 单元内容或启用链接不匹配。'
    return 0
  fi

  IMAGE_STATE=ready
  IMAGE_REASON='已注入，配置、程序和 systemd 启用项均通过检查。'
}

read_stage_options() {
  local prompt value
  prompt='请输入已验证兼容的 HTTPS 配置服务源地址（0 取消）：'
  if [[ -n "$SERVER_BASE" ]]; then
    info "当前 HTTPS 配置服务源地址：$SERVER_BASE"
    prompt='请输入新 HTTPS 源地址（回车保留当前值，0 取消）：'
  fi
  while true; do
    IFS= read -r -p "$prompt" value <&7 || cancel
    [[ "$value" != 0 ]] || cancel
    value="${value:-$SERVER_BASE}"
    if printf '%s' "$value" | https_origin input >/dev/null; then break; fi
    warn 'HTTPS 源地址无效或使用了占位地址。请填写实际源地址，不含接口路径、参数或凭证。'
  done
  STAGE_SERVER="${value%/}"
  STAGE_ARGS=(-server-base "$value")
  KEEP_CERT=''
  prepare_workspace
  while true; do
    case "$OLD_CA" in
      keep) prompt='私有 CA：回车保留；输入新 PEM 绝对路径换证；输入 NONE 移除；0 取消：' ;;
      invalid) prompt='现有私有 CA 配置异常：输入有效 PEM 绝对路径，或输入 NONE 移除；0 取消：' ;;
      *) prompt='私有 CA PEM 绝对路径（无则回车，0 取消）：' ;;
    esac
    IFS= read -r -p "$prompt" value <&7 || cancel
    case "$value:$OLD_CA" in
      0:*) cancel ;;
      NONE:*|:none) break ;;
      :keep)
        sudo cat "$CHECK_MNT/etc/frp-init/ca.pem" > "$IMPORT_DIR/ca.pem" || die '无法保留旧 CA。' '检查镜像文件 I/O 后重试。'
        KEEP_CERT="$IMPORT_DIR/ca.pem"
        break
        ;;
      *)
        if [[ "$value" == /* && -f "$value" && -r "$value" && -s "$value" ]] && valid_ca < "$value"; then
          cp -- "$value" "$IMPORT_DIR/ca.pem" || die '无法暂存私有 CA。' '检查文件权限和 build/ 空间。'
          KEEP_CERT="$IMPORT_DIR/ca.pem"
          break
        fi
        warn '无法验证该 PEM 证书。请确认文件存在、可读且格式正确，再重新输入。'
        ;;
    esac
  done
  if [[ -n "$KEEP_CERT" ]]; then STAGE_ARGS+=(-ca-cert "$KEEP_CERT"); fi
}

stage_copy() {
  local replace="$1"
  # 旧镜像只读检查后先释放，再复制；载入的外部源已经是临时副本。
  read_stage_options
  release_rootfs || exit $?
  if [[ "$WORK_IMAGE" == "$IMAGE" ]]; then copy_image "$IMAGE"; fi
  if [[ "$replace" == yes ]]; then STAGE_ARGS+=(-replace); fi
  check_validation_marker
  info '开始向临时工作镜像注入 FRPC 配置和启动单元。'
  mount_image rw
  sudo "$BUILD/$STAGE_NAME" -rootfs "$CHECK_MNT" -frp-init "$BUILD/$INIT_NAME" -frpc "$FRPC" "${STAGE_ARGS[@]}" ||
    die '副本注入失败，未替换工作镜像。' '检查上方错误、HTTPS 地址、CA 和构建产物。'
  release_rootfs || exit $?
  mount_image ro
  inspect_image
  [[ "$IMAGE_STATE" == ready && "${SERVER_BASE%/}" == "$STAGE_SERVER" ]] ||
    die "副本注入后核验未通过：$IMAGE_REASON" '核对注入结果，原工作镜像没有被替换。'
  if [[ -n "$KEEP_CERT" ]]; then
    sudo cmp -s -- "$KEEP_CERT" "$CHECK_MNT/etc/frp-init/ca.pem" ||
      die '注入后的 CA 与选择的文件不符。' '检查注入结果和磁盘 I/O。'
  elif [[ "$OLD_CA" != none ]]; then
    die '注入后仍有私有 CA。' '检查注入终端输出。'
  fi
}

archive_matches() {
  local sum_lines archive_sha unpacked_sha
  [[ -f "$ARCHIVE" && -f "$SUM_FILE" && ! -L "$ARCHIVE" && ! -L "$SUM_FILE" ]] || return 1
  mapfile -t sum_lines < "$SUM_FILE" || return 1
  (( ${#sum_lines[@]} == 1 )) || return 1
  archive_sha="$(file_sha "$ARCHIVE")" || return 1
  [[ "${sum_lines[0]}" == "$archive_sha  frp-pi.img.xz" ]] || return 1
  unpacked_sha="$(xz -dc -- "$ARCHIVE" | sha256sum)" || return 1
  [[ "${unpacked_sha%% *}" == "$IMAGE_SHA" ]]
}

pack_archive() {
  local unpacked compressed backup
  TMP_DIR="$(mktemp -d "$BUILD/.pack.XXXXXX")"
  info "开始压缩已核验的工作镜像：$IMAGE"
  xz -T0 -c -- "$IMAGE" > "$TMP_DIR/frp-pi.img.xz" ||
    die 'xz 压缩失败。' '检查空间、内存和磁盘 I/O，再重新打包。'
  xz -t -- "$TMP_DIR/frp-pi.img.xz" || die '新压缩包完整性检查失败。' '检查磁盘或内存后重试。'
  unpacked="$(xz -dc -- "$TMP_DIR/frp-pi.img.xz" | sha256sum)"
  [[ "${unpacked%% *}" == "$IMAGE_SHA" && "$(file_sha "$IMAGE")" == "$IMAGE_SHA" ]] ||
    die '压缩包或工作镜像发生不一致。' '停止并发修改并重新打包。'
  compressed="$(file_sha "$TMP_DIR/frp-pi.img.xz")"
  printf '%s  frp-pi.img.xz\n' "$compressed" > "$TMP_DIR/frp-pi.img.xz.sha256"

  check_validation_marker
  if [[ -e "$ARCHIVE" || -e "$SUM_FILE" ]]; then
    backup="$(mktemp -d "$BUILD/.archive-$(date -u +%Y%m%dT%H%M%SZ)-XXXXXX")"
  else
    backup="$TMP_DIR/previous"
    mkdir -- "$backup"
  fi
  publish_set "$TMP_DIR" "$backup" frp-pi.img.xz frp-pi.img.xz.sha256
  PUBLISHED_ITEMS+=('压缩包及 SHA256 校验文件')
  if [[ "$backup" != "$TMP_DIR/previous" ]]; then info "旧压缩产物已归档：$backup"; fi
  show_package "新压缩包已通过解压内容核验并发布。SHA256：$compressed"
}

show_package() {
  info "$1"
  printf '  压缩包：%s\n  SHA256 校验文件：%s\n' "$ARCHIVE" "$SUM_FILE" >&2
}

[[ -f "$ROOT/go.mod" ]] || die '找不到项目的 go.mod。' '请从完整项目中运行脚本。'
[[ ! -L "$BUILD" && ( ! -e "$BUILD" || -d "$BUILD" ) ]] || die 'build 不是普通目录。' '核对目录权限和路径。'
check_validation_marker
if [[ "$MODE" == --check && ! -e "$IMAGE" && ! -L "$IMAGE" ]]; then
  die "工作镜像不存在：$IMAGE" '运行打包向导准备镜像。'
fi
for command in sudo losetup udevadm lsblk mount mountpoint umount sha256sum xz python3 cmp flock awk file; do
  command -v "$command" >/dev/null || die "缺少命令：$command" '按 README 第 0 节安装 Ubuntu 依赖。'
done
if [[ "$MODE" == pack ]]; then
  [[ -t 0 ]] || die '打包向导需要交互终端。' '请在 SSH 终端直接运行；只读核验可使用 --check。'
  exec 7</dev/tty
  case "$(uname -m)" in
    x86_64) HOST_ARCH=amd64 ;;
    aarch64) HOST_ARCH=arm64 ;;
    *) die '不支持当前宿主机架构。' '请使用 Linux amd64 或 arm64 宿主机。' ;;
  esac
  mkdir -p -- "$BUILD"
fi
sudo -v || die '当前账号没有可用的 sudo 权限。' '检查账号和 sudo 配置。'

# 目录锁串行化打包流程；image inode 锁与烧录脚本兼容。
exec 8<"$BUILD"
flock -n 8 || die '另一个打包或镜像检查正在运行。' '等待它结束后重试。'
HAS_IMAGE=0
safe_destination "$IMAGE"
if [[ -e "$IMAGE" ]]; then
  [[ -s "$IMAGE" ]] || die '工作镜像为空。' '手动核对并移走异常文件后重试。'
  exec 9<"$IMAGE"
  flock -n 9 || die '另一个打包或烧录进程正在使用工作镜像。' '等待它结束后重试。'
  [[ ! -L "$IMAGE" && "$IMAGE" -ef "/proc/$$/fd/9" ]] || die '工作镜像路径已变化。' '停止并发镜像操作后重试。'
  HAS_IMAGE=1
  assert_no_mapping "$IMAGE"
elif [[ "$MODE" == --check ]]; then
  die '工作镜像已不存在。' '核对 build/frp-pi.img 后重试。'
fi
[[ ! -L "$BUILD/mnt" ]] || die 'build/mnt 是符号链接。' '核对并修复挂载目录。'
if [[ -e "$BUILD/mnt" ]]; then
  if mountpoint -q "$BUILD/mnt"; then
    die 'build/mnt 仍挂载。' '确认并卸载本项目的挂载、释放 loop 后重试。'
  elif [[ $? != 32 ]]; then
    die '无法确认 build/mnt 的挂载状态。' '核对路径与挂载表。'
  fi
fi
LOOP_BACKINGS="$(sudo losetup -l -n -O BACK-FILE)" || die '无法读取 loop 状态。' '核对 sudo 权限和 losetup。'
if [[ "$LOOP_BACKINGS" == *"$IMAGE (deleted)"* || "$LOOP_BACKINGS" == *"$BUILD/.pack-import."* ]]; then
  die '发现本项目工作镜像或临时镜像残留的 loop。' '按 README 第 2 节检查挂载并清理对应 loop。'
fi

if [[ "$MODE" == pack ]]; then
  PHASE='1/5 选择 FRPC'
  choose_frpc
  PHASE='2/5 项目构建'
  for name in "$INIT_NAME" "$STAGE_NAME" "$MANIFEST"; do safe_destination "$BUILD/$name"; done
  if check_build; then
    menu 'Go 构建产物的架构、权限及 SHA256 已通过核验。' 1 '复用已核验的构建产物' '运行完整测试并重新构建'
  else
    menu 'Go 构建产物缺失或未通过架构、权限、摘要核验，不可复用。' 2 '' '运行完整测试并构建'
  fi
  if [[ "$CHOICE" == 2 ]]; then build_project; else info '复用已核验的 Go 构建产物。'; fi

  PHASE='3/5 工作镜像'
  if (( HAS_IMAGE )); then
    menu "检测到工作镜像：$IMAGE" 1 '检查现有工作镜像' '从源文件创建副本（核验通过后再替换）'
    if [[ "$CHOICE" == 2 ]]; then import_source; fi
  else
    info '未发现工作镜像，请选择源镜像文件。'
    import_source
  fi
else
  load_frpc_for_check
  [[ -f "$BUILD/$INIT_NAME" && -s "$BUILD/$INIT_NAME" && ! -L "$BUILD/$INIT_NAME" ]] ||
    die '缺少设备端构建产物，无法核对镜像。' '请先运行打包向导。'
  info '检查 FRPC、工作镜像及压缩包是否一致；不发布产物。'
fi

if [[ "$MODE" == pack ]]; then PHASE='4/5 注入与核验'; fi
mount_image ro
inspect_image
if [[ "$MODE" == --check ]]; then
  [[ "$IMAGE_STATE" == ready ]] || die "$IMAGE_REASON" '运行打包向导检查或更新镜像。'
else
  case "$IMAGE_STATE" in
    ready)
      menu "$IMAGE_REASON" 1 '复用已核验的注入配置' '在副本上重新注入（允许替换托管内容）'
      if [[ "$CHOICE" == 2 ]]; then stage_copy yes; else info '复用镜像内已核验的注入配置。'; fi
      ;;
    fresh)
      menu "$IMAGE_REASON" 2 '' '在副本上注入 FRP 配置'
      stage_copy no
      ;;
    invalid)
      menu "$IMAGE_REASON" 0 '' '在副本上重新注入（允许替换托管内容）'
      stage_copy yes
      ;;
  esac
fi
info "镜像内 FRPC、托管文件和配置已通过核验。HTTPS 源地址：$SERVER_BASE"
release_rootfs || exit $?
check_validation_marker
[[ "$(file_sha "$FRPC")" == "$FRPC_SHA" ]] ||
  die '核验期间 FRPC 发生变化，未发布新镜像或 FRPC 缓存。' '停止并发修改后重试。'

media_files=()
if [[ "$WORK_IMAGE" != "$IMAGE" ]]; then
  if (( HAS_IMAGE )); then
    assert_no_mapping "$IMAGE"
  fi
  media_files+=("$IMAGE_NAME")
fi
if (( FRPC_PENDING )); then media_files+=("$FRPC_NAME" "$FRPC_SUM_NAME"); fi
if (( ${#media_files[@]} )); then
  # 镜像与 FRPC 一同发布，避免注入或发布失败使旧镜像失去匹配的缓存。
  mkdir -- "$IMPORT_DIR/previous"
  publish_set "$IMPORT_DIR" "$IMPORT_DIR/previous" "${media_files[@]}"
  if [[ "$WORK_IMAGE" != "$IMAGE" ]]; then
    PUBLISHED_ITEMS+=('工作镜像')
    info "已发布工作镜像：$IMAGE"
  fi
  WORK_IMAGE="$IMAGE"
  if (( FRPC_PENDING )); then
    PUBLISHED_ITEMS+=('FRPC 缓存及 SHA256 校验文件')
    info "已发布与工作镜像匹配的 FRPC 缓存：$FRPC_CACHE"
  fi
fi

if [[ "$MODE" == pack ]]; then PHASE='5/5 压缩校验'; fi
IMAGE_SHA="$(file_sha "$IMAGE")"
if archive_matches; then
  if [[ "$MODE" == --check ]]; then
    show_package '只读核验通过：FRPC、工作镜像与压缩包一致。'
    exit 0
  fi
  menu '已有压缩包通过 SHA256 和解压内容核验。' 1 '复用现有压缩包和校验文件' '重新压缩并归档旧产物'
  if [[ "$CHOICE" == 1 ]]; then
    show_package '复用已核验的压缩包和校验文件。'
    exit 0
  fi
elif [[ "$MODE" == --check ]]; then
  die '压缩包缺失或校验结果与工作镜像不一致。' '运行打包向导生成或重建。'
else
  if [[ -e "$ARCHIVE" || -e "$SUM_FILE" ]]; then
    menu '现有压缩产物不完整或与当前镜像不一致，不可复用。' 0 '' '重建并归档旧产物'
  else
    menu '尚无压缩包及校验文件。' 2 '' '生成压缩包和 SHA256 校验文件'
  fi
fi
safe_destination "$ARCHIVE"
safe_destination "$SUM_FILE"
pack_archive
