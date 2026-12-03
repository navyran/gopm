# Guardian 服务模板

以下模板只供审阅和手工部署，本次开发没有安装或启动系统服务。所有二进制、配置、日志与工作目录须替换为绝对路径；服务账号必须对配置目录可写。不要在生产中使用仓库内测试路径。

服务管理器运行 `gopm --conf /absolute/config.yml start-server -f`。此进程是 guardian；它以相同二进制启动 worker，并负责实例锁、控制路径探测和进程归属清理。不要手工设置 `GOPM_WORKER`、`GOPM_GUARDIAN_*`、`GOPM_GENERATION` 或 `GOPM_OPERATION_ID`。

打开 `/manage` 管理应用、实例配置和 API Key。新实例默认监听 `127.0.0.1:11313`。使用自定义管理地址时，在 `--conf` 指定的配置中同时设置监听地址 `server.addr` 和 CLI 访问地址 `client.server_url`。例如，监听 `127.0.0.1:18083` 的隔离实例可将 `client.server_url` 设为 `http://127.0.0.1:18083`。设置管理员后，浏览器通过会话登录，CLI 从 `GOPM_API_KEY` 读取 Bearer Key。为 `gopm shutdown` 和 `gopm shutdown --restart` 分配 `instance:operate`，为应用命令单独分配应用范围。版本化接口规范可从 `/api/v1/openapi` 读取。

忘记管理员密码时，先停止实例，再用 `gopm --conf /absolute/config.yml recover-account --username <username>` 从标准输入接收新密码。正常恢复保留现有 Key 及吊销记录。认证文件丢失或损坏时，显式传入 `--discard-damaged-security` 才能重建，此时原 Key 全部失效。

## macOS

`com.example.gopm.agent.plist` 适合用户登录后的 LaunchAgent；把 USER_HOME、BINARY、CONFIG、WORKDIR 替换为当前用户的真实绝对路径。无需 root 或 `/var/run`。需要无人登录运行时使用 `com.example.gopm.daemon.plist`，明确指定低权限服务账号、日志目录与配置路径，由管理员审阅后安装。服务环境没有交互式 shell PATH，模板显式给出最小 PATH。

人工安装前可执行 `plutil -lint /path/to/reviewed.plist` 检查格式。通过 launchctl 的 bootstrap/bootout 管理启动停止；不要同时运行 LaunchAgent 和 LaunchDaemon 管理同一配置。停止时应优先使用 gopm shutdown，让 worker 完成业务快照及排空，再由 guardian 清理并退出。

Unix 支持保持前台且不自行 setsid/daemonize 的程序。worker 及每个受管命令使用独立进程组，登记在放行用户命令之前完成。guardian 信号发送前校验进程出生身份；leader 已退出但组仍非空等归属不确定情形会阻止替换。对自行脱离组或通过外部服务派生的进程，进程组不能提供完整监管保证，应使用原生服务管理或明确适配器。

## Windows

普通 Go 命令行程序不能直接作为 SCM 服务安装。请使用经过管理员审核的 WinSW 服务包装器，并参考 `gopm-service.xml`；在自己的发布目录放置匹配的 WinSW 可执行文件及 XML。模板没有附带、下载或执行包装器。安装/启动/卸载命令应按所选包装器版本文档执行，先在 Windows 测试机验证。

guardian 在 worker 挂起期间先分配带 KILL_ON_JOB_CLOSE 的 Job 再恢复执行；worker 创建的各个 Job 句柄在登记响应前复制到 guardian。嵌套 Job、容器、终端、服务账号权限与控制台停止行为需要 Windows 实机验收；分配 Job 失败会拒绝启动，没有无归属降级。Windows 的 guardian 崩溃会由句柄关闭终止所拥有 Job。

## 崩溃与重启恢复

配置文件旁的 `.guardian.json` 是版本代数、operationId、归属信息和重启预算账本，`.guardian.json.lock` 是系统实例锁。账本含 dirty 标记表示上次未完成清理；guardian 会拒绝启动，避免重复进程或误杀复用 PID 的其他程序。即使 Windows Job 已自动清理，也需要人工核实后解除 dirty 状态。不要仅凭 PID 或进程名批量终止进程，不要在运行中删除锁或账本。

恢复前先停用服务管理器的自动拉起并保留账本及日志，依据其中出生身份/配置与目标系统工具核实旧 worker 和所有受管容器已退出。确认无残留后备份账本，再移走原账本，重新启动；无法确认时保持停机。预算在账本中持久保留，默认 5 分钟最多 5 次替换；不要通过服务包装器不断删除状态文件绕过预算。

正常重启的业务期望集合由配置目录内的 `runtime.json` 保存；worker 在请求替换前完成排空事务并传入 operationId。新 worker 通过 `GOPM_GENERATION` 与 `GOPM_OPERATION_ID` 关联进度。冷启动按 `start_auto` 启动，同一 guardian 内换代按快照恢复，手工停止的程序保持停止。恢复快照缺失、损坏、清理失败或配置哈希不匹配时拒绝恢复，不回退为自动启动全部程序。

可选 `stop_command`（API JSON 为 `stopCommand`）可调用应用自己的退出接口，尤其适合 Windows 程序。它继承程序的目录、环境和账号，与主程序共用 `stop_timeout` 宽限期；失败或超时后仍由进程组/Job 完成强制清理。没有配置时沿用默认停止流程。`start_retries` 表示每次人工启动后的额外尝试次数，成功启动或运行较长时间不会重置预算，`start_seconds` 字段保留兼容。

## 检查更新、升级与回滚

登录 `/manage` 后会自动检查 GitHub Release，发现匹配当前平台的新版本时显示提示。“实例设置 → 软件更新”可以手动检查和切换通道。CLI 保留 `stable` 为默认通道，只检查正式发行版。`dev` 同时接受正式版和预发行版。管理台在运行预发行构建时默认查询 `dev`。

```sh
/absolute/gopm --conf /absolute/config.yml update-self --check
/absolute/gopm --conf /absolute/config.yml update-self --channel dev --check
```

安装前备份主配置及程序配置，暂停服务管理器的自动拉起，并正常停止所有共用该 gopm 可执行文件的实例。确认 guardian、worker 和受管进程均已退出后，对服务使用的同一个 gopm 可执行文件运行 `update-self`，去掉 `--check`。`--yes` 跳过交互确认。Windows 使用服务指向的 `gopm.exe`，并将配置路径换成对应的绝对路径。版本为 `master` 等无法比较的构建，也可以检查发行包。若明确要用选定通道的发行包覆盖此类构建，请在安装命令追加 `--allow-unversioned`。

安装匹配当前平台的发行包时会校验 SHA-256，并核对包内程序报告的版本与发布标签一致。历史 `v0.2.0-rc.1` 早于 guardian，会显示为不兼容。安装成功后会输出旧可执行文件的备份路径。升级成功后按原方式手动启动服务。回滚也先正常停止新版，再恢复备份的旧二进制和匹配的配置。若 Windows 替换中断并且安装路径缺文件，从同目录下的 `.gopm-backup-*` 中找出本次操作保留的旧程序，再恢复该安装路径。

默认健康策略：30 秒启动宽限、2 秒探测间隔、3 秒请求期限、连续 3 次失败；清理期限 15 秒，重试退避从 1 秒指数增加至 30 秒。探测必须走真实 Supervisor 控制锁和 Process 控制路径，单纯 HTTP 存活不能作为健康证据。后台探针只有一个并发槽，避免控制锁卡死时反复创建探测协程。
