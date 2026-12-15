// Package units 保存由镜像注入或设备首启生成的 systemd 模板。
package units

// FirstRunUnit 在通用镜像中启用，首次启动时调用 Go 程序进行本地初始化。
const FirstRunUnit = `[Unit]
Description=Initialize FRPC Raspberry Pi on first boot
After=local-fs.target
# 首次运行失败时持续重试，不受默认启动速率限制。
StartLimitIntervalSec=0

[Service]
Type=oneshot
# 直接调用 Go 子命令，不再执行 firstrun.sh。
ExecStart=/usr/local/bin/frp-init firstrun
Restart=on-failure
RestartSec=1min
TimeoutStartSec=30min
User=root

[Install]
WantedBy=multi-user.target
`

// FirstBootUnit 拉取首次 FRPC 配置；由定时器触发而非开机常驻。
const FirstBootUnit = `[Unit]
Description=Fetch initial FRPC configuration
After=network-online.target
Wants=network-online.target

[Service]
Type=oneshot
ExecStart=/usr/local/bin/frp-init firstboot
TimeoutStartSec=10min
User=root
`

// FirstBootTimer 在启用后触发，并按上次服务结束时间持续重试直到成功停用。
const FirstBootTimer = `[Unit]
Description=Retry FRPC firstboot until complete

[Timer]
# 从定时器启用起等待，避免首次启动服务尚未写入完成标记时抢先执行。
OnActiveSec=30s
OnUnitInactiveSec=1min
# 缩小默认的触发窗口，避免一分钟重试出现过大漂移。
AccuracySec=10s
Unit=firstboot.service

[Install]
WantedBy=timers.target
`

// FRPCUnit 管理长驻 FRPC 客户端，异常退出后自动重启。
const FRPCUnit = `[Unit]
Description=FRP Client
After=network-online.target
Wants=network-online.target

[Service]
Type=simple
ExecStart=/usr/local/bin/frpc -c /etc/frp/frpc.toml
# FRPC 异常退出后由 systemd 保持其运行。
Restart=always
RestartSec=5s
TimeoutStopSec=15s
# 与原脚本保持一致的文件描述符上限。
LimitNOFILE=1048576

[Install]
WantedBy=multi-user.target
`

// WatchdogUnit supplements FRPCUnit's exit recovery with a local liveness check.
const WatchdogUnit = `[Unit]
Description=FRPC local liveness watchdog
After=local-fs.target

[Service]
Type=exec
ExecStart=/usr/local/bin/frp-init watchdog
User=root
Restart=always
RestartSec=5s
TimeoutStopSec=5s
NoNewPrivileges=yes
PrivateTmp=yes

[Install]
WantedBy=multi-user.target
`

// RefreshUnit 仅在首启完成标记存在时允许执行配置刷新。
const RefreshUnit = `[Unit]
Description=Update FRPC configuration
After=network-online.target
Wants=network-online.target
# 首启成功前不读取尚未建立的正式配置。
ConditionPathExists=/etc/frp/.firstboot_done
StartLimitIntervalSec=0

[Service]
Type=oneshot
ExecStart=/usr/local/bin/frp-init refresh
Restart=on-failure
RestartSec=15min
TimeoutStartSec=10min
User=root
`

// RefreshTimer 同时覆盖开机后与每日刷新，错过日历触发时会补跑。
const RefreshTimer = `[Unit]
Description=Refresh FRPC config daily and after boot

[Timer]
# 兼顾每日例行刷新和设备重新上电后的首次刷新。
OnCalendar=daily
OnBootSec=5min
# 在一小时窗口内分散多台设备的请求。
RandomizedDelaySec=3600
# 关机期间错过的日历任务将在下次启动时补执行。
Persistent=true
Unit=refresh_frpc_config.service

[Install]
WantedBy=timers.target
`
