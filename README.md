# frp-init

[![GitHub Stars](https://img.shields.io/github/stars/duerlatter/frp-init?style=flat-square)](https://github.com/duerlatter/frp-init)
[![GitHub Forks](https://img.shields.io/github/forks/duerlatter/frp-init?style=flat-square)](https://github.com/duerlatter/frp-init/forks)
[![GitHub Open Issues](https://img.shields.io/github/issues/duerlatter/frp-init?style=flat-square)](https://github.com/duerlatter/frp-init/issues)
[![GitHub Last Commit](https://img.shields.io/github/last-commit/duerlatter/frp-init/main?style=flat-square)](https://github.com/duerlatter/frp-init/commits/main/)
[![Go 1.23.3+](https://img.shields.io/badge/Go-1.23.3%2B-00ADD8?style=flat-square&logo=go&logoColor=white)](go.mod)
[![Raspberry Pi OS arm64](https://img.shields.io/badge/Raspberry_Pi_OS-arm64-C51A4A?style=flat-square&logo=raspberrypi&logoColor=white)](#0-部署前确认)
[![FRPC v0.72.0+](https://img.shields.io/badge/FRPC-v0.72.0%2B-2563EB?style=flat-square)](https://github.com/fatedier/frp/releases/tag/v0.72.0)

为 **Raspberry Pi OS Lite arm64** 制作预置 FRPC 的启动镜像，并通过 **systemd** 完成设备首启、配置刷新和本机进程守护。打包向导负责构建、注入和压缩，烧录向导负责介质确认与写后校验。

本项目**不提供配置服务或 FRPS**，也不替设备配置基础网络或创建预置管理账号。宿主机脚本只在打包机上运行；树莓派执行 Go 子命令和 systemd 单元。

[部署准备](#0-部署前确认) · [镜像打包](#2-打包与镜像注入) · [预检与烧录](#3-预检与烧录) · [首启与验收](#4-首启与设备验收) · [日常运维](#6-日常运维与卸载)

| 进阶手册 | 何时使用 |
| --- | --- |
| [镜像构建与手工注入](docs/image-build.md) | 安装并核验 Go、手工构建、核验 FRPC 发布版本、手工挂载 rootfs、重新注入或清理残留 loop。 |
| [FRPC 守护实机验收](docs/watchdog-acceptance.md) | 在专用树莓派上验证指标启停、断网不误重启、假死恢复及测试后清理。 |

## 0. 部署前确认

| 项目 | 要求 |
| --- | --- |
| 打包宿主机 | 以 **Ubuntu 22.04 LTS（例如 22.04.4）** 为例，支持 Linux amd64 或 arm64；需 Bash 交互终端、`sudo`、可用的 loop/mount 能力，以及足够的镜像副本和压缩空间。 |
| Go | `go.mod` 要求 **1.23.3 或以上**。可用已有合规工具链；如需安装，参见 [Go 1.27.5 安装示例与官方 SHA256](docs/image-build.md#安装-go)。 |
| 源镜像和 FRPC | [Raspberry Pi OS Lite 64 位](https://www.raspberrypi.com/software/operating-systems/) 的 `.img` 或 `.img.xz`，以及**解压后的 Linux arm64 FRPC v0.72.0 或以上正式版**。[发布前核验版本和摘要](docs/image-build.md#核验-frpc-版本和摘要)，首启也会检查版本。 |
| 设备接入 | 烧录前准备可登录的管理账号（已知密码或 SSH 公钥）和基础网络；确保设备可访问配置服务。随机生成的首启账号不应作为唯一登录通道。若镜像没有 SSH 或 sudo，还需可用的软件源。 |
| 配置服务 | 设备可访问、证书可信的 **HTTPS** 服务，响应为 **FRPC TOML**。向导只接受源地址，例如 `https://config.example.com` 所示的格式，不接受接口路径、查询参数或凭据；该域名是占位值，**不能用于打包**。私有 CA 准备 PEM 文件。见[接口约定](#5-配置服务接口)。 |

在宿主机安装依赖：

```bash
sudo apt-get update &&
  sudo apt-get install -y build-essential ca-certificates coreutils curl file findutils git \
    grep gzip mawk mount psmisc python3 tar udev util-linux xz-utils
```

安装或选定 Go 后检查环境：

```bash
. /etc/os-release
printf '%s %s\n' "$ID" "$VERSION_ID"
go version
go env GOHOSTOS GOHOSTARCH
sudo -v && sudo losetup -f
```

预期：Go 的宿主平台是 `linux/amd64` 或 `linux/arm64`，`losetup -f` 输出可用的 `/dev/loopN`。没有可用 loop 或挂载权限时，先修复宿主机环境。物理烧录另需安装 [第 3.3 节](#33-选择-usb-整盘并烧录)的 `dosfstools`。

## 1. 获取项目

首次使用时在宿主机克隆仓库；已有检出则直接进入项目根目录：

```bash
git clone https://github.com/duerlatter/frp-init.git &&
  cd frp-init
```

后续宿主机命令均从项目根目录运行。常规部署**不需要**先单独编译、解压源镜像或手工挂载；按下一节运行打包向导即可。

## 2. 打包与镜像注入

```bash
if ! ./script/host/pack-image.sh; then
  echo '打包未完成，请按向导的阶段提示处理。' >&2
fi
```

菜单按当前可用选项操作：通常 `1` 复用，`2` 新建或重做，`0` 或 `Ctrl+C` 取消；有默认项时可回车。路径输入应是**完整文件路径**，支持空格，不加引号。

| 阶段 | 输入和预期行为 |
| --- | --- |
| 1. 选择 FRPC | 首次输入二进制路径，例如 `/opt/downloads/frp-linux-arm64/frpc`。不输入目录或压缩包；有已核验缓存时可复用。只换 FRPC 不要求重建已经核验的 Go 程序。 |
| 2. 项目构建 | 架构、权限和摘要检查通过时可复用。首次构建或重建会先下载并校验依赖，执行普通测试、`-race` 和 `go vet`，再编译。设备端 `frp-init` 为 Linux arm64；`stage-image` 与宿主机架构一致。 |
| 3. 工作镜像 | 输入源 `.img` 或 `.img.xz`，例如 `/opt/images/raspios-lite-arm64.img.xz`；也可复用已有工作镜像。重新拷贝使用临时副本，不修改源文件；新副本通过注入和核验后才替换旧工作镜像。 |
| 4. 注入配置 | 填写已联调的 HTTPS 源地址。需要更换二进制或配置时，显式选择重新注入。已有可用地址可回车沿用；已有私有 CA 可回车保留、填写新 PEM 路径替换，或输入 `NONE` 移除。 |
| 5. 压缩校验 | 只允许复用与当前工作镜像完全一致的压缩包。重建时先验证新包完整性和解压摘要，通过后再把旧包及其校验文件归档到 `build/.archive-时间-随机值/`。 |

向导自动选择镜像内唯一一个标签为 `rootfs` 的 ext4 分区。发布前会卸载 rootfs 并释放本次 loop。若最后压缩失败，已验收的工作镜像仍可用于重试，但旧压缩包必须与它匹配才能通过烧录预检。

| 文件 | 用途 |
| --- | --- |
| `build/frp-init-linux-arm64`、`build/stage-image`、`build/build-artifacts.sha256` | 两个 Go 程序和构建摘要；`stage-image` 仅在宿主机使用。 |
| `build/frpc-linux-arm64`、`build/frpc-linux-arm64.sha256` | 通过镜像核验后发布的 FRPC 缓存及摘要。 |
| `build/frp-pi.img` | 工作镜像。保留此文件，烧录预检会将它与压缩包解压内容比对。 |
| `build/frp-pi.img.xz`、`build/frp-pi.img.xz.sha256` | 可交付的压缩包及摘要。以向导输出「已发布」或「复用」并通过预检为准。 |

**遇到残留挂载、找不到唯一 rootfs、需使用 `stage-image -replace` 或需重新验收验证镜像时**，转到[手工注入与清理手册](docs/image-build.md#手工复制分区与注入)。`build/VALIDATION_ONLY_DO_NOT_FLASH.txt` 和镜像中的占位地址都会阻断打包或烧录；应先[重新注入并验收，之后才归档验证标记](docs/image-build.md#归档验证专用标记)，不要通过删除标记绕过检查。

## 3. 预检与烧录

### 3.1 只读预检

```bash
./script/host/pack-image.sh --check
```

成功时显示「只读核验通过：FRPC、工作镜像与压缩包一致」。命令不询问、不构建、不导入、不注入、不发布产物；它可能临时只读挂载工作镜像，不操作 USB，也不依赖首次输入的源路径。若新版 FRPC 缓存已存在但损坏，不会回退使用历史 `assets/frpc-linux-arm64`。只读预检成功不代表设备网络或配置服务器已经联调通过。

### 3.2 可选：安装 Raspberry Pi Imager

默认使用 `dd`，**无需安装 Imager**。只有在想使用 Imager 时，才在 **x86_64 Ubuntu 22.04** 上运行以下命令。脚本查找 `$HOME/.local/opt/rpi-imager.AppImage`，不会自动安装。参考 [Raspberry Pi Imager 官方文档](https://www.raspberrypi.com/documentation/computers/imager.html)。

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

安装 FAT32 快速格式化和核验工具，然后插入目标 U 盘或 USB microSD 读卡器：

```bash
sudo apt-get install -y dosfstools
```

```bash
if ! ./script/host/burn-image.sh; then
  echo '烧录未完成，请查看向导报告的影响和下一步。' >&2
fi
```

1. **选择方式和介质。** 回车选 `dd`，输入 `2` 选已安装的 Imager。根据容量、型号、序列号和 `/dev/disk/by-id/usb-*` 稳定链接核对设备，再输入列表编号，不输入设备路径。分区、loop、系统盘都不能作为目标。如果已有挂载，另开终端核对并手动卸载，回到向导输入 `r` 刷新。
2. **第一次确认：格式化。** 输入 `FORMAT <屏幕显示的完整整盘路径>`，例如屏幕确认目标是 `/dev/sdc` 时才输入 `FORMAT /dev/sdc`。脚本不检查介质里是否有文件；无论是否空盘，必须确认后才清除旧签名并快速格式化为 FAT32。脚本不备份，快速格式化也不是安全擦除。
3. **第二次确认：写入镜像。** 格式化核验通过后，再输入同一个整盘的完整路径，这次不带 `FORMAT`。设备身份或布局变化时原确认失效。格式化后取消，介质已被修改，但没有写入镜像。
4. **等待写后校验。** `dd` 刷新缓存、按镜像字节数读回并比对 SHA256；Imager 校验压缩包摘要并执行默认写后校验。只有出现 `[信息][5/5 写后校验] 烧录完成` 才安全移除介质。写入失败或校验未通过时不要把该介质用于部署。

输错可重试，输入 `r` 返回设备列表，`Ctrl+C` 取消。任一安全复核失败都不会自动重烧。只想预检、不扫描也不写 USB 时：

```bash
./script/host/burn-image.sh --check
```

### 3.4 常见失败

| 现象 | 下一步 |
| --- | --- |
| 找不到工作镜像，或 FRPC 缓存／压缩包摘要不符 | 回到[第 2 节](#2-打包与镜像注入)，提供正确 FRPC 和源镜像；镜像变化后重新压缩。不要混用不同批次的文件。 |
| 注入失败、磁盘空间不足、发布或回滚未完成 | 先看具体阶段及提示的恢复目录。检查源文件、CA、构建产物、可用空间和摘要；回滚失败时不要假定旧产物已恢复。 |
| rootfs 仍挂载、存在残留 loop 或解不出 rootfs | 按[手工注入](docs/image-build.md#手工复制分区与注入)确认正确分区，按[残留清理](docs/image-build.md#清理残留挂载和-loop)先卸载、再释放本项目的 loop。 |
| 验证标记或占位地址 | 按[手册](docs/image-build.md#归档验证专用标记)重新注入真实且兼容的配置，核验后归档标记，再打包。 |
| 找不到 USB，或介质已挂载、写保护、容量不足 | 用 `lsblk -p -o PATH,TYPE,TRAN,SIZE,MODEL,SERIAL,MOUNTPOINTS` 与 `/dev/disk/by-id/usb-*` 核对。更换介质或人工处理挂载后重新扫描。 |
| `lsblk: unknown column: START` | 更新到当前烧录脚本。新版从 sysfs 读取分区起始扇区；若读不到，不应绕过布局检查。 |
| 格式化、写入或写后校验失败 | 不使用该介质；根据出错阶段检查 `dosfstools`、设备占用、USB 连接、读卡器和 I/O 日志，必要时更换介质后重新完成整套流程。 |

不要 `source` 宿主机脚本。若当前登录 Shell 启用了 `set -e`，使用本页的 `if ! ./script/host/…; then …; fi` 调用方式，让脚本失败只影响当前操作。

## 4. 首启与设备验收

将通过写后校验的介质插入树莓派，确认网络可用后启动。用**预置管理账号**登录，不依赖首启生成的随机账号。连不上时先在本地检查链路、IP、默认路由和 DNS；烧录脚本不会配置设备网络。

| 阶段 | 完成条件 |
| --- | --- |
| `frp-init-firstrun.service` | 设置设备身份、账号和 SSH，并启用首启定时器；成功后写 `/var/lib/frp-init/firstrun.done`，禁用自身。失败重试复用已保存的身份。 |
| `firstboot.timer` → `firstboot.service` | 先核验 FRPC 版本，再取 HTTPS/TOML 配置，安装并启用 FRPC、刷新定时器，并按配置启停守护。成功后写 `/etc/frp/.firstboot_done`，清理临时凭证和首启单元。 |
| `refresh_frpc_config.timer` | 开机后和每日计划刷新，按设置分散触发时间。配置变更会重启 FRPC；替换失败回滚，未完成事务在下一次刷新前恢复。 |

```bash
sudo /usr/local/bin/frp-init status
sudo test -f /var/lib/frp-init/firstrun.done &&
  sudo test -f /etc/frp/.firstboot_done &&
  sudo test -s /etc/frp/frpc.toml &&
  sudo test ! -e /var/lib/frp-init/credentials.json &&
  echo '设备首启完成，临时凭证已清理'
sudo systemctl is-active frpc.service
sudo systemctl is-enabled frpc.service refresh_frpc_config.timer
sudo systemctl show frpc-watchdog.service -p LoadState -p ActiveState -p UnitFileState
sudo systemctl list-timers --all refresh_frpc_config.timer
```

预期：两个完成标记均存在，FRPC 显示 `active`，FRPC 和刷新定时器均为 `enabled`，临时凭证已删除。守护按指标配置显示 `active/enabled` 或 `inactive/disabled`。完整的指标启停、断网和假死恢复见[守护实机验收手册](docs/watchdog-acceptance.md)。

初始配置失败时查看 `sudo journalctl -b -u frp-init-firstrun.service -u firstboot.service --no-pager`。排查网络、TLS 证书、FRPC 版本和服务器响应；不要删除首启凭证或完成标记来强行重试。

## 5. 配置服务接口

设备通过 HTTPS `POST` 访问下列接口，查询参数为 `mac`、`hostname`、`version`。响应必须是 **不超过 1 MiB 的 FRPC TOML**，并包含至少一个 `[[proxies]]`。

| 接口 | 请求约定 |
| --- | --- |
| `/api/config/init` | 首次注册；`Authorization: Basic <base64(username:userPassword:rootPassword)>`，不发送 JSON 请求体。 |
| `/api/config/update` | 定期或手动刷新；不发送上述首启凭证，也不发送 JSON 请求体。 |

客户端始终验证 TLS 证书。配置服务只返回 JSON 确认（如 `frp-hub` 的既有接口契约）时不兼容，不能只改地址接通。`/etc/frp/frpc.toml` 按服务端响应维护，变更应从配置服务下发，不直接编辑设备文件。

## 6. 日常运维与卸载

### 状态、日志和刷新

```bash
sudo /usr/local/bin/frp-init status
sudo journalctl -b -u firstboot.service -u frpc.service \
  -u frpc-watchdog.service -u refresh_frpc_config.service -n 100 --no-pager
sudo systemctl start refresh_frpc_config.service  # 需要立即拉取配置时执行
```

`status` 不访问网络，不输出凭证。`overall: healthy` 返回 `0`，不健康返回 `1`；它不是业务隧道测试。刷新留下 `/etc/frp/.refresh_pending` 时，保留标记、配置和备份，按日志排障并让下次刷新完成恢复。

### FRPC 守护

配置服务可在 TOML 中为支持的设备下发：

```toml
[metricsServer]
addr = "127.0.0.1"
port = 7501
pprofEnable = false
```

守护只用本机 HTTP `GET /metrics`；不检查 FRPS 是否在线或隧道是否可用。可同时填写一对 `user`／`password`，也可以同时省略；不使用非回环地址、TLS 或 pprof。`metricsServer` 缺失或端口为 `0` 时守护停止并禁用，刷新成功开启后自动启动。旧设备未安装守护时，刷新不会自动安装。维护时先停刷新定时器和刷新服务，再停守护，避免刷新将守护重新启动。

### 卸载

```bash
sudo /usr/local/bin/frp-init uninstall
```

先确认相关单元已停，再清理托管程序、FRPC 配置、刷新事务、标记和凭证；成功重载 systemd 后才删除卸载程序。遇到失败可排障后重试。卸载不删除已创建的系统用户，也不还原主机名、时区、密码、SSH 或 sudo 策略。

## 仓库与反馈

- [宿主机脚本](script/host/)：交互打包与烧录，不复制到镜像。
- [镜像注入入口](cmd/stage-image/)：只接收已经挂载的 rootfs，不解析或烧录整盘镜像。
- [设备端入口](cmd/frp-init/)、[设备逻辑](internal/device/) 和 [systemd 单元](internal/units/)：负责首启、刷新、守护、状态与卸载。

在 [GitHub Issues](https://github.com/duerlatter/frp-init/issues) 反馈时，请附宿主机架构、Go/FRPC 版本、失败阶段与脱敏后的日志；不要上传密码、Token 或含凭证的配置文件。宿主机测试和写后校验不能替代[树莓派实机验收](docs/watchdog-acceptance.md)。
