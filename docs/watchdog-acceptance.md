# FRPC 守护实机验收

[返回 README](../README.md) · [设备首启与验收](../README.md#4-首启与设备验收)

使用**新烧录的专用测试树莓派和本地键盘、屏幕**。不要通过 SSH 或 FRP 隧道执行断网、假死测试。仅修改现有测试配置服务对**本台设备**下发的 TOML，先保存 `/api/config/init` 和 `/api/config/update` 的原配置。测试使用可直连的 IPv4/TCP FRPS 和本机无认证的 `127.0.0.1:7501`，不要直接编辑树莓派的 `/etc/frp/frpc.toml`，不要改动其他设备的配置。

## 1. 首启时关闭指标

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

## 2. 刷新开启指标，守护自动启动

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

## 3. 断网不误重启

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

## 4. 假死后由守护恢复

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

## 5. 刷新关闭指标，守护自动停止并禁用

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
