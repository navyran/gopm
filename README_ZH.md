# GoPM

[English](README.md)

GoPM 是面向 Linux、macOS 和 Windows 的进程管理工具。通过 Web 控制台管理应用、查看日志，也可以用 CLI 和带版本的 HTTP API 自动化运维操作。

- 启动、停止和重启应用，查看历史日志、实时日志、主机进程和监听端口。
- 保存配置草稿、应用变更或回滚版本。导入 YAML 前可预览变更，也可以导出脱敏配置。
- 注册使用固定可执行文件和类型化参数的作业预设。使用带权限范围的 API Key，限制自动化可操作的应用和动作。
- 支持由系统服务管理器运行。GoPM 的 guardian 负责监管 worker，并在停止或重启时清理受管进程。

## 安装

从 [GitHub Releases](https://github.com/navyran/gopm/releases) 下载对应系统和架构的压缩包。解压后，将 `gopm` 或 `gopm.exe` 放到 `PATH` 包含的目录中。

从源码构建时，使用 [go.mod](go.mod) 指定的 Go 1.27.4 工具链。Web 资源随二进制一起打包。

```sh
go build -o gopm .
```

Windows 上使用 `go build -o gopm.exe .`。

## 快速开始

1. 运行 `gopm start-server -f`，在前台启动 GoPM。
2. 在运行 GoPM 的机器上打开[登录页](http://127.0.0.1:11313/login)。新实例使用账号 `admin` 和页面显示的初始密码登录，再到 **安全** 修改密码。
3. 在[管理控制台](http://127.0.0.1:11313/manage)打开 **应用 → 注册应用**，填写应用 ID、启动命令和工作目录。启动命令应让应用保持前台运行。
4. 启动应用，打开日志确认运行结果。

如果机器装有 Python 3，可以注册一个名为 `demo` 的应用，启动命令填 `python3 -m http.server --bind 127.0.0.1 8000`。Windows 上如果装有 Python 启动器，可用 `py -3 -m http.server --bind 127.0.0.1 8000`。工作目录请选择只包含测试文件的目录。

使用 CLI 时，先在控制台创建 API Key，再通过 `GOPM_API_KEY` 环境变量传给 CLI。为 Key 分配应用范围，授予 `apps:read` 以查询状态，授予 `apps:operate` 以启停应用。

```sh
gopm status
gopm start demo
gopm stop demo
```

## 配置

GoPM 默认使用运行账号主目录下的 `.gopm`。设置 `GOPM_HOME_DIR` 可以更改 GoPM 主目录。

| 相对 GoPM 主目录的路径 | 用途 |
| --- | --- |
| `conf/config.yml` | 实例设置，包括监听地址和 CLI 访问地址 |
| `conf/programs.yml` | 已应用的应用配置 |
| `conf/security.json` | 管理员账号和 API Key 状态 |
| `log/` | 应用日志 |

可用 `gopm --conf /absolute/path/config.yml start-server -f` 指定实例配置文件。`programs.yml` 从该文件所在目录读取，应用日志仍写入 GoPM 主目录。CLI 操作该实例时也使用相同的 `--conf` 路径。

新实例默认监听 `127.0.0.1:11313`。自定义监听地址或端口时，同时设置 `server.addr` 和 CLI 使用的 `client.server_url`。系统服务、远程访问和账号恢复见[部署指南](deploy/README.md)。

Windows 上将应用的 `user` 留空，应用及其作业会继承 GoPM 进程账号。显式填写时，该名称必须解析为同一个 Windows 账号。确保该账号能访问应用工作目录，并具备命令所需的凭据，例如 Git 凭据。

## API 与运维

- **管理 API。** 查看 [OpenAPI 规范](res/openapi.yaml)，或从运行中的实例请求 `GET /api/v1/openapi`。规范涵盖应用启停、日志、配置、作业执行和远程节点接口。
- **作业预设。** 使用对该应用具备 `jobs:run` 权限的 Key，向 `POST /api/v1/apps/{id}/jobs` 提交已注册的预设。收到 `202 Accepted` 后，通过 `Location` 响应头给出的地址查询执行结果。
- **实例运维。** `gopm shutdown` 停止实例，`gopm shutdown --restart` 请求重启。两条命令均需要具备 `instance:operate` 的 API Key。用 `gopm update-self --check` 检查更新。服务模板、升级安装和回滚见[部署指南](deploy/README.md)。

## 开发与许可证

运行 `go test ./...` 执行测试。支持的构建和测试平台见 [CI 配置](.github/workflows/ci.yml)。

GoPM 基于 [codeskyblue/gosuv](https://github.com/codeskyblue/gosuv)，分布式管理包含 [ihaiker/distributed-gosuv](https://github.com/ihaiker/distributed-gosuv) 的贡献。项目使用 [MIT 许可证](LICENSE)。
