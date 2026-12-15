# AGENTS.md

## 1. 项目概览

- **定位**：为 Raspberry Pi OS Lite 64 位镜像预置 FRPC，并在设备首启后获取、维护 FRPC 配置的 Go CLI 工具。
- **语言与环境**：以 `go.mod` 声明的 Go 1.23.3 为最低工具链版本；设备端目标为 Linux arm64，镜像注入端在 Linux 宿主机运行，二者均涉及 root 权限及 systemd。
- **目录职责**：
  - `cmd/frp-init/`：设备端 `firstrun`、`firstboot`、`refresh`、`uninstall`、只读 `status` 命令入口。
  - `cmd/stage-image/`：向已挂载的 Raspberry Pi OS rootfs 注入程序、配置和 systemd 单元的命令入口；不负责解析镜像文件。
  - `internal/device/`：设备端凭证、首启、刷新、回滚、卸载及状态检查。
  - `internal/config/`：镜像与设备端共用的连接配置格式、校验和读取；`internal/units/`：共用的 systemd 单元模板。
  - `internal/stage/`：镜像注入与托管文件校验；`internal/fileops/`：两端共用的原子文件操作。
  - `script/host/`：宿主机镜像处理脚本；`script/firstboot/`：旧流程参考脚本，新镜像不执行它们。
- 部署流程、镜像操作及目标设备验收要求以 `README.md` 为准；修改相关行为前先核对对应源码和文档。

## 2. 构建、测试与检查命令

修改 Go 代码后，按以下顺序验证；仅在依赖发生变化时运行 `go mod tidy`，并审查其对 `go.mod`、`go.sum` 的改动。

1. 仅对本次修改的 Go 文件执行 `gofmt -w <文件...>`；用 `gofmt -l <文件...>` 确认无输出。不要对整个脏工作区运行 `gofmt -w .`。
2. 运行 `go build ./...`、`go test ./...`、`go vet ./...`；安装了 `staticcheck` 时再运行 `staticcheck ./...`。
3. 在具备 C 编译器的 Linux 环境运行 `CGO_ENABLED=1 go test -race ./...`；涉及 Linux 专属行为时在 Linux 上执行对应测试，不能以 Windows 测试替代。
4. 验证设备端交叉构建：`CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build -o build/frp-init-linux-arm64 ./cmd/frp-init`。镜像注入端应构建为 Linux 宿主机架构，具体发布步骤见 `README.md`。

打包向导会用 `FRP_TEST_FRPC` 将本次选定的 Linux arm64 FRPC 传给 Go 测试。独立运行测试时，显式指定绝对路径即可验证该产物；未指定且旧版 `assets/frpc-linux-arm64` 不存在时，只跳过外部 FRPC 产物测试，测试内置 ELF 样本不受影响。发布前须用实际待注入的二进制完成该验证。

## 3. Go 编码与测试约定

- 显式处理非预期 `error`；跨层返回时用 `%w` 补充上下文，同时保留原始错误。文件关闭、删除、同步及锁释放错误不得无故丢弃。
- 网络请求和外部命令遵循现有 `context.Context` 传递与取消机制；新增 goroutine 时明确退出条件。维持当前小接口与依赖注入方式，不引入全局可变业务状态。
- 修改凭证、Hostname、文件权限或原子写入时，保持敏感数据不进入日志、临时文件可清理、失败可重试。修改首启或刷新流程时，保持已保存状态、回滚及重复执行语义；不要仅为消除重复而合并安全策略不同的流程。
- 测试优先与源码同包，适合时使用表驱动；文件与镜像测试使用临时 rootfs，系统命令和 HTTPS 请求使用可控替身或本地测试服务器，不依赖真实设备或外部网络。行为修复先补回归用例。
- 只在非显然的安全约束、状态转换和恢复逻辑处添加注释，说明原因而非复述代码。

## 4. 安全与操作边界

- 保留工作区已有未提交改动；不恢复或覆盖他人的删除、配置和构建产物。带 `Code generated ... DO NOT EDIT.` 标记的文件应通过源文件重新生成，不直接编辑。
- 新增第三方依赖，或改变凭证与配置协议、持久化格式、systemd 行为、托管路径及卸载范围前，先向开发者说明兼容与恢复方案并取得确认。
- 对镜像注入、分区挂载、烧录或真实设备操作，先确认目标路径或设备及授权范围；测试默认使用临时目录，不对真实磁盘或设备执行破坏性操作。
- 代码、示例和测试中使用占位值或测试凭证，不写入真实密钥、Token、私有证书或生产服务器地址；日志与 `status` 输出不得暴露凭证内容。
