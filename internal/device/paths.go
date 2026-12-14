package device

const (
	// CredentialsPath 保存首次运行生成的临时明文凭证，首启完成后删除。
	CredentialsPath = "/var/lib/frp-init/credentials.json"
	// FirstRunMarker 标记本地账号、SSH 和定时器初始化已完成。
	FirstRunMarker = "/var/lib/frp-init/firstrun.done"
	// FirstBootMarker 标记 FRPC 配置和服务已成功启用。
	FirstBootMarker = "/etc/frp/.firstboot_done"
	// FRPCConfigPath 是 FRPC 实际读取的配置文件路径。
	FRPCConfigPath     = "/etc/frp/frpc.toml"
	RefreshPendingPath = "/etc/frp/.refresh_pending"
)
