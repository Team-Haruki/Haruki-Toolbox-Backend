# 后端架构与渐进重构约定

本文描述 Haruki Toolbox Backend 的目标结构与迁移约束。它是后续代码评审的架构基线，不要求为了目录整齐一次性搬动现有代码。

## 1. 总体形态

项目采用按业务域组织的模块化单体：同一业务用例的用户端、管理员端、后台任务和外部适配逻辑共享一个领域边界，HTTP 身份不是拆分业务模块的依据。

```text
main.go                         进程入口，仅加载配置并驱动应用生命周期
api/                            总路由装配与 HTTP 契约清单
internal/bootstrap/             composition root、资源获取、生命周期与配置校验
internal/modules/<domain>/       业务域；handler、use case、消费方接口
internal/platform/               跨业务域复用的平台能力
utils/                           数据库、HTTP、邮件等基础设施与外部系统适配器
ent/                             Ent schema 与代码生成入口
utils/database/postgresql/       Toolbox Ent 生成产物（迁移期保持位置不变）
utils/database/neopg/            Bot Ent 生成产物（迁移期保持位置不变）
```

小模块可以保持少量平铺文件；只有当职责已经明确并且文件数量足够多时，才拆成 `transport`、`service`、`store` 或 `adapter` 子目录。目录层级不应先于实际依赖边界出现。

### 当前共享包布局

| 目录 | 职责 |
| --- | --- |
| `internal/platform/api` | HTTP 公共响应、会话验证、身份集成、审计及游戏数据访问；`data`、`ios` 为子包 |
| `internal/platform/upload` | 游戏上传预处理、Suite 复原编排、同步与通知 |
| `internal/platform/gamebindings` | 游戏账号绑定的规则：绑定、转移、解绑与默认账号，用户端与管理端共用 |
| `internal/platform/uploadtrace` | 用户最近一次取 iOS 模块、脚本和发来数据的时间（`upload_traces`），供客服排查；在后台写入，同一行 10 分钟内不重写 |
| `internal/platform/runtimeconfig` | 可由管理员修改的运行期设置（如 `oauth2DeviceFlowEnabled`、`diagnosticsEnabled`） |
| `internal/platform/mailnotify` | 有界的通知邮件派发；邮件被接受还是拒绝的记录（`Record`） |
| `internal/platform/mailcode` | 寄到 QQ 邮箱的 6 位验证码：所有用户合计的错误上限 |
| `internal/platform/mailtemplate` | 所有邮件（含生成的 Kratos 邮件模板）的统一版式与内容 |
| `internal/platform/{authheader,filtering,identity,pagination,timeutil}` | bearer 头解析、CSV 过滤值、邮箱规范化、分页与时间范围工具 |
| `internal/platform/oauth2` | Hydra 客户端（含不跟随重定向的 `DoWithoutRedirect`）、token introspection（bearer 中间件与内部 API 共用 `IntrospectAccessToken`）、scope 定义与鉴权中间件 |
| `utils/game/sekai`、`utils/game/sekaiapi` | 游戏客户端加解密、协议处理及 SekaiAPI 适配 |
| `utils/game/nuverserestore` | 统一 AVSC 加载、Suite/MYSEKAI 复原、compact 列式展开及离线对照工具 |
| `utils/codec/{jsoncodec,jsonvalue,msgpackcodec}` | 通用 JSON/MessagePack 编解码与 JSON 值操作 |
| `utils/orderedmap` | 通用有序容器 |
| `utils/database` | 数据库连接、游戏数据存储、Redis 及 Ent 生成代码 |
| `utils/{http,smtp,cloudflare,logger,background,perfstats,perfdebug,redact}` | 网络、邮件、外部适配、日志、日志脱敏与运行期基础设施 |
| `utils/circuitbreaker` | 按 key（通常是游戏服务器）独立计数的上游熔断器，供引继上传与 SekaiAPI 资料查询使用 |
| `internal/platform/inheritvault` | 引继码保险库：用户密钥对的生成、包裹与迁移，凭据与引继码的密封、Redis 暂存与回填，回收器 |
| `internal/platform/logretention` | `upload_logs`、`system_logs`、`risk_events`、`bot_security_alerts` 与 `admin_agent_requests`（沿用 `system_logs` 的天数）的保留期：每天小批量删除过期的行，同一时间只有一个实例执行；天数在 `log_retention`，0 表示永久保留 |

### 引继任务与保险库的代码落点

引继上传是后台任务：任务停在确认步骤等属主确认后才执行引继，执行后立即把游戏登录凭据写入保险库，登录后先签发新引继码再取数据。契约见 [inherit-jobs.md](inherit-jobs.md)。

| 位置 | 职责 |
| --- | --- |
| `utils/game/sekai/inherit_*.go` | `InheritSession`：一次引继会话的全部游戏请求，按步骤暴露（`Bootstrap`、`Preview`、`Execute`、`Login`、`IssueInheritCode`、`FetchSuite`、`FetchMysekai`）；JP/EN 差异在 `inheritRegions`；不写日志，子步骤经 `Progress` 回调上报 |
| `internal/modules/upload/inherit_job*.go` | 任务模型与 Redis 记录、步骤编排（`runPhases`）、HTTP 与 WebSocket 接口、一次性 WebSocket 票据 |
| `internal/modules/upload/inherit_unlock*.go` | 二次验证：Kratos 密码或保险库 PIN，首次使用时创建密钥，改密码后用旧密码迁移；旧密码加新 PIN 把密钥改为 PIN（不经 Kratos） |
| `internal/modules/upload/inherit_vault_handlers.go` | 保险库列表、查看、重新签发、销毁与重置，邮件提醒 |
| `internal/platform/inheritvault` | 加密格式、存储、Redis 暂存与回收器；主密钥由 `inherit_vault.master_key_file` 指定，缺失或打不开已存密钥时只关闭本功能，到期内容照常清理 |

### OAuth2 设备授权的代码落点

RFC 8628 设备授权集中在 `internal/modules/oauth2`，不另建模块；行为、Redis 键与状态机以 [Ory 套件使用说明](ory-suite-usage.zh-CN.md) §10.5 为准，配置与启动校验以 §10.6.1 为准。

| 位置 | 职责 |
| --- | --- |
| `hydra_device_authorization.go` | `POST /api/oauth2/device/auth`，代理 Hydra 并签发包装设备码 `hdc_…` |
| `hydra_token_endpoint.go` | `POST /api/oauth2/token` 兼容层：设备授权许可走本地状态机，其余请求经 `handleHydraPublicProxy` 逐字节转发 |
| `hydra_device_browser.go`、`hydra_device_verification.go` | `/device` 页面调用的 lookup / approve / deny，以及 approve 内的服务端代驱链 |
| `hydra_device_store.go`、`hydra_device_decision_store.go`、`hydra_device_rate_limit.go` | Redis 流程状态机、Lua 脚本与限流计数 |
| `hydra_device_codes.go`、`hydra_device_policy.go`、`hydra_device_challenge.go` | 码的生成、密封与规范化；设备授权的 scope 策略；通用 login / consent 拒绝设备模式的 challenge |
| `hydra_device_config.go` | 不可变的 `DeviceFlowConfig` 与运行时闸门 `Active(ctx)` |
| `hydra_device_reaper.go` | 回收器 `StartDeviceFlowReaper`：撤销已批准却从未兑换的授权（见 §3） |
| `internal_introspect.go` | 供自有服务使用的内部令牌校验接口（不对外），只在配置了内部 token 时注册，不经 Oathkeeper |
| `internal/modules/useroauth`、`adminoauth`、`adminusers` | 按设备列出与撤销授权；管理端 client 的 `grantTypes` / `devicePolicy`；管理员只读镜像 |
| `utils/database/redis/keys.go` | `BuildOAuth2Device*Key`：`haruki:oauth2-device:` 与 `haruki:rate-limit:oauth2-device:` 两个前缀，码只以 HMAC 出现在键名里 |
| `utils/redact` | 访问日志里 `user_code`、`device_code`、`flowHandle` 与令牌字面量的脱敏 |

配置分两处：启动配置 `oauth2.device_flow.*`、`oauth2.internal_api.*` 与作为键名 HMAC 密钥的 `user_system.session_sign_token`（`config/types.go`，校验在 `internal/bootstrap/validate.go`），以及运行期设置 `oauth2DeviceFlowEnabled`（`internal/platform/runtimeconfig`，字段缺失视为关闭）。过期的 Hydra 设备码行由 compose 中的 `hydra-device-janitor` 清理，它是独立容器，不在后端进程里。

`utils` 根暂保留共享类型和枚举。包迁移直接更新调用方，不保留旧路径转发包；修改 Go 导入路径不改变 HTTP、配置、存储或加密协议。测试数据随包迁移，仓库 `data/` 中的发布 schema 路径保持不变。

### Bot 安全告警的代码落点

`internal/modules/botsecurity` 是一个完整业务域：Haruki Cloud 推送的 bot 安全告警（阈值越线）由内部接口接收并去重写入 Toolbox 库的 `bot_security_alerts`（不对外、不经 Oathkeeper，只在配置了 `bot_security.ingest_token_sha256` 时注册）；管理端在 `/api/admin/bot-security` 下列出、处理与汇总告警，告警所属 bot 的主人 QQ 按页批量从 Bot 库查询，Bot 库不可用时只置空、不让列表失败。

### 客服代理的代码落点

`internal/modules/adminagent` 让名单内的超级管理员给自己电脑上的客服代理（AI 程序）一个短期令牌。`service.go` 保管并校验令牌，不依赖 Fiber；`token_handlers.go` 是管理端页面使用的接口；`authenticate.go` 是代理请求的入口检查；`audit.go` 写审计日志，同一个令牌反复被拒绝时写一条风险事件。配置是 `admin_agent`（`config/types.go`），没有开启时不注册任何路由，开启却没有写名单时拒绝启动。

代理经 `POST /api/agent/mcp` 使用工具，只有 `ticket_replies_send` 与 `action_request` 会写入。`mcp_route.go` 把 Fiber 请求转给 MCP 官方库（它只认 `net/http`），请求体上限 256 KiB，带 `Origin` 的请求一律拒绝；`mcp_server.go` 在每次调用前计数并核对权限（同一属主同时最多执行两个，其余排队），之后写一条审计日志，只记被查询的 ID；`ticket_tools.go` 与 `account_tools.go` 定义工具的输入和回答，`accounts.go` 与 `account_queries.go` 是账号诊断的查询。`trace_tools.go` 定义另外两个工具：`upload_trace`（`upload_trace.go`）按上传方式说明走到了哪一步，`mail_trace`（`mail_trace.go`）列出最近发给用户的邮件是否被接受，来源是 `system_logs` 与 Kratos 的 `GET /admin/courier/messages`（只读模板名、状态和时间）。iOS 模块的代理模式不带上传码，读出游戏账号之前被拒绝的请求认不出是谁的，所以这一方式没有单独的到达记录。读工单由 `tickets` 模块的 `agent_reads.go` 完成，经 `TicketReader` 在 `api/` 注入。拒绝上传的错误信息在 PostgreSQL 里先去掉网址、地址、引号内的文字和长数字再分组，同一组正则须在 PostgreSQL 与 Go 里含义相同（`TestErrorPatterns`）。

回复工单分两步（`reply_tools.go`）：`ticket_replies_check` 说明每条回复会怎样，并给出 `checkId`；`ticket_replies_send` 在 30 分钟内凭它和同样的回复全文发送。Redis 里只存这一批的摘要和各工单当时的状态，发送后存结果，同一个 `checkId` 再次提交得到第一次的结果；中途中断的一批，结果是 `unknown`，由代理读工单确认。最后一条消息或状态已和检查时不同的工单，结果是 `changed`，不发送。同一属主的各批依次执行。写入由 `tickets` 模块的 `AdminReplies`（`admin_replies.go`）完成，后台页面的回复也经过它：先在邮件队列里占位，占不到就不写；回复与状态在同一个事务里提交。两边共用的类型与错误在 `admincore/ticket_replies.go`，经 `TicketReplier` 在 `api/` 注入。代理写的消息带 `ticket_messages.via_agent`，管理端工单详情以 `viaAgent` 返回，用户端接口不返回。回复数量按属主每小时和每天限制（`limits.go`），没有发出的不计。

需要改动账号时，代理只能提交申请，由令牌的属主在管理端批准或拒绝。`request_tools.go` 是代理提交与查看申请的工具，`request_handlers.go` 是管理端接口，`requests.go` 负责保存、批准与执行，`present_state.go` 读取申请涉及的账号的现状，供提交时核对、列表显示和批准时再次比较；一页申请的查询次数固定，与条数无关。

- 同一个对象同时只有一条待处理的申请，由 `pending_target` 列的唯一约束保证，申请结束时清空。申请 72 小时后过期，过期按 `expires_at` 计算，没有定时任务改写状态。
- 批准时先锁住涉及的账号，现状与申请不一致就以 `changed` 结束，什么都不改；一致才执行。改动与申请的结束在同一个事务里，而结束的语句以「仍在等待」为条件，所以一条申请只会执行一次，也不会只写入一半。为此 `gamebindings` 的 `Transfer` 与 `Unbind` 接受要在同一事务里完成的写入。
- 审计日志、通知邮件和缓存清理在提交之后进行，与管理端页面相同。执行失败时申请以 `failed` 结束；无法确认结果时返回不带错误码的 500，以申请自身的状态为准。

## 2. 依赖方向

允许的核心依赖方向如下：

```text
main -> bootstrap -> api -> modules -> platform
                         \---------------> utils
              \--------------------------> modules
              \--------------------------> platform
              \--------------------------> utils
```

- `internal/bootstrap` 可以 import 业务模块，用于构造模块配置、启动模块的长期任务（如 `StartDeviceFlowReaper`）及注入依赖；反向禁止。
- `main.go` 不创建数据库、外部客户端或业务 handler。
- `api/` 只组合路由，不实现用例。
- 业务模块可以依赖 `internal/platform` 和 `utils`，但不应通过反向 import 暴露自身能力。
- `internal/platform` 与 `utils` 都不得 import `internal/modules`。
- `internal/platform` 可以依赖 `utils`；`utils` 不得反向依赖 `internal/platform`。原有例外已随平台服务迁移清除，架构测试禁止重新引入。
- 跨域调用依赖由消费方定义的窄接口，通过 `internal/bootstrap` 注入；不得新增可变包级回调或服务定位器字段。
- 业务代码不直接依赖另一个模块的 HTTP handler、Fiber 路由或响应类型。

仓库中的架构测试（`internal/architecture`）守卫：`utils/**`、`internal/platform/**` 不 import `internal/modules/**`；`utils/**` 不 import `internal/platform/**`；`api`、`internal/modules`、`internal/platform`、`utils` 不新增全局 `config.Cfg` 读取（遗留读取按白名单只减不增）；`HarukiToolboxRouterHelpers` 与 `HarukiToolboxDBManager` 不新增字段。`internal/modules` 各模块之间现有的 import 列在 `module_edges_test.go` 中，同样只减不增，可以新增的只有对共享模块 `admincore`、`usercore` 的 import。

## 3. Composition root 与生命周期

`internal/bootstrap.Build` 是唯一的进程级装配入口：

1. 校验不可变启动配置。
2. 获取PostgreSQL（业务库与游戏数据库）、Redis、日志、HTTP 与第三方客户端。
3. 构造业务服务并显式注入模块。
4. 注册路由和后台任务。
5. 返回拥有全部资源的 `Application`。

`Application.Serve` 只负责运行并响应取消；`Application.Close` 幂等完成关闭。收到停止信号后依次执行：

1. **通知任务组**（`TaskGroup.BeginShutdown`）：立即执行，先于任何可能耗时的阶段。此后不再有任务能进入不可逆步骤（`background.EnterCritical` 返回 false），只在等待的任务（等确认、等验证码、等重试）马上结束。任务组这时仍接受新任务，因为正在收尾的请求可能还要派生后续工作。
2. **停止长期 scheduler**：爱发电同步、OAuth2 设备授权回收器（`oauth2.device_flow.enabled=true` 时启动，不受运行时总开关影响）、日志保留期清理、性能采样、诊断监听器等。
3. **Fiber 停止接收请求并完成 handler drain**。
4. **封口任务组并有界等待**（`TaskGroup.Drain`）：upload audit、上传 fanout、birthday/webhook 通知、iOS 异步组包、引继任务都属于请求派生的有限任务。

第 2、3、4 步各自最多等待 `backend.shutdown_timeout_seconds`（默认 10 秒）。任何一步失败或超时都不会跳过第 4 步。唯一允许更长等待的是**关键区**：引继任务从请求游戏执行引继的前一刻起，到任务结束为止；两种存储都没有收下结果时，延续到存入为止（见 `inherit_job_runner.go`）。这期间账号的新凭据可能只存在于本进程内存，提前退出会让用户永久失去账号，所以第 4 步会一直等到关键区清空，上限是从停止信号算起的 `backend.transfer_drain_timeout_seconds`（默认 150 秒）；没有这样的任务时不会多等。容器的 `stop_grace_period` 必须大于两个超时之和（`TestBackendStopGracePeriodCoversTheTransferDrain`）。

只有以上各步都成功，才按资源获取的逆序释放连接；任一阶段超时都保留 PostgreSQL、Redis 等仍可能被使用的资源。`internal/platform/mailnotify` 当前仍使用自身的有界派发器，不属于任务组，后续应单独迁移。不要在业务模块中自行管理进程信号或长期资源的关闭顺序。

**500 的原因**：响应通常只给客户端一句固定文案，原因写在日志里。`internal/platform/api/error_cause.go` 的 `LogInternalErrors` 对每个 500 响应记一行（方法、路由模式、脱敏后的错误），panic 除外，它由 `recoverPanics` 连同堆栈记录。原因由决定返回 500 的代码经 `ErrorInternal`、`InternalError` 或 `SetErrorCause` 交出；日志里出现 `no cause was given` 说明某处漏了。

**panic 边界**：HTTP handler 的 panic 由 `internal/bootstrap/recover.go` 捕获，记录堆栈并返回常规 JSON 格式的 500。recover 只对自己所在的 goroutine 有效，中间件救不了 handler 启动的 goroutine、WebSocket 的 hijack goroutine 和 `errgroup`，任何一个漏网都会结束整个进程，连同其中正在进行的上传与引继任务。因此新启动的 goroutine 一律经 `utils/background` 的 `Guard` / `GuardErr` / `RecoverErr` 或任务组运行。内存或栈耗尽无法 recover，只能靠输入限额预防。

**请求期限**：每个请求的 `c.Context()` 都有期限，数据库或 Ory 失去响应时请求按该 handler 已有的错误结束，不会一直占着连接（`internal/platform/api/request_deadline.go`）。

| 范围 | 期限 | 声明位置 |
| --- | --- | --- |
| 所有路由的缺省值 | 30 秒 | `newFiberApp` |
| 管理员接口，含日志导出与统计 | 60 秒 | `admincore.AdminRootGroup` |
| 逐个处理许多用户、绑定、授权或订单的管理员操作 | 10 分钟 | 注册路由处的 `RequestDeadline(AdminBulkTimeout)` |
| 接收整份游戏数据的上传、WebSocket | 无，由 handler 自己限制（上传 2 分钟） | 注册路由处的 `NoRequestDeadline` |
| 封禁与管理员角色检查；会话与 bearer 检查 | 3 秒；5 秒 | 检查自身，超时返回 503 |

- 缺省值不合适的新路由（长时间处理、流式响应、长连接）在注册处显式声明，并加进 `TestRoutesWithADeadlineOfTheirOwn` 的清单
- 这个 context 在请求结束时取消。响应之后继续的工作（任务组、通知、引继任务、升级后的 WebSocket）不得使用它，要从 `context.Background()` 取得自己的期限
- 期限已过也必须完成的收尾（审计日志、归还限流名额、清除缓存、撤销刚签发的会话）使用 `CleanupContext`
- 改动已经写入、后续步骤必须做完而 `CleanupContext` 的 5 秒不够时（改密码或封禁后撤销旧会话、已经开始的设备授权批准、用设备码换取令牌），用 `context.WithoutCancel` 脱离请求的期限，但每一步都要有自己的时限

## 4. 配置所有权

配置分为两个明确平面：

- **启动配置**：YAML 与环境变量加载得到的不可变配置，只在 composition root 读取，并以按能力裁剪后的值注入消费者。
- **运行期设置**：管理员可修改、存储在 PostgreSQL（`runtime_configurations`）的设置，由 `internal/platform/runtimeconfig.Service` 统一拥有。

私有 API 的令牌只属于运行期设置，更换时在管理后台的运行配置里改，保存后立即生效。启动配置里的
`PRIVATE_API_SECRET`（`mongodb.private_api_secret`）不起作用，模板里也没有。

配置文件里程序不认识的键不会生效，也不阻止启动。启动日志对每个这样的键，以及上面那个仍然设置着的值，各写一条
`Configuration:` 开头的警告，只写名字和行号，不写值（`config/warnings.go`）。升级或改过配置以后要看一眼。

新代码不得直接读取全局 `config.Cfg`。迁移旧代码时先保持现有默认值、环境变量别名和覆盖顺序，再把所需字段收敛成 typed config 或窄接口。运行期设置必须保持现有 Redis key 和 JSON 字段兼容。

## 5. 业务模块内部边界

一个成熟业务域通常包含以下职责，但不强制为每项创建目录：

- **transport**：解析 Fiber 请求、鉴权结果和分页参数，映射既有状态码与 JSON。
- **service/use case**：事务、状态转移和跨实体规则；不依赖 Fiber。
- **ports**：该用例实际需要的存储、通知或外部服务窄接口，定义在消费方。
- **adapters/store**：将 Ent、PostgreSQL 游戏数据存储、Redis 或第三方客户端适配到 ports。

用户端和管理员端可以保留不同 transport，但共同的状态机、校验、事务与通知规则应进入同一个领域服务。鉴权与审计仍由各自 transport 负责。

## 6. 数据访问与生成代码

- Toolbox 与 Bot 数据库保持独立 DSN、独立 Ent schema 和独立生成目标。
- 当前迁移阶段不移动 Ent 生成目录，也不手工修改生成文件。
- 不为每张表预先创建通用 repository；只为具体用例抽取最小接口。
- `owner_user_id` 等名字相似的字段不构成跨数据库外键，禁止据此合库。
- schema 或数据语义变化独立于结构重构，使用 expand、backfill、switch、contract 的数据库演进流程。

### PostgreSQL 连接的时限

由 `internal/bootstrap/database.go` 设置，不需要改数据库 URL；URL 里写明的 `connect_timeout`、`statement_timeout`、`lock_timeout` 优先。

- 建立连接最多 5 秒，Toolbox 与 Bot 的连接池都适用
- Toolbox 的会话带 `statement_timeout`（60 秒）与 `lock_timeout`（15 秒），引继锁与 Hydra 授权锁的连接也一样；后者不短于启动迁移一步的时间，也长于代码里等待 advisory lock 的时间。两个值作为启动参数发送：经 PgBouncer 连接时，要把它们加进它的 `ignore_startup_parameters`，否则连接会被拒绝
- 不要设置 `idle_in_transaction_session_timeout`：引继任务和 Hydra 授权锁靠空闲的事务持有 advisory lock，被服务器结束会让锁提前失效
- lib/pq 在 context 结束后只请求服务器取消查询，仍然等待回答。`postgres_conn.go` 在 context 结束 1 秒后让这条连接的读写失败，连接随即被丢弃

### 游戏数据存储约束

Suite / MYSEKAI 由独立 PostgreSQL pool 读写；`game_data.url`（或 `GAME_DATA_URL`）为必填，`game_data.read_source` 仅接受 `postgres`。MongoDB 已退役，残留 BSON 工具及 `mongodb.private_api_*` 配置命名仅用于兼容，不建立 Mongo 连接。

游戏字段以 `utils/database/gamedata/catalog` 为准。`userInherit`、`userPlatformInheritIos`、`userPlatformInheritAndroid`、`userPlatforms`、`userRegistration` 包含继承凭据或个人信息，必须维持拒绝存储规则；不得因删除旧的字段置空配置而重新纳入。API 的投影与授权另行生效。引继任务为属主取回的凭据与新引继码只进 `inherit_vault_entries` 的密封字段（见 `AGENTS.md`「安全不变量」），游戏数据库与缓存中不得出现。

游戏数据的 revision 与缓存一致性改造尚未落地；在此之前，条件读取以 unix 秒精度的 `upload_time` 为准，同一秒内的多次上传无法区分。

#### 私有数据接口的服务端视图（`profile`）

私有 token 接口 `GET /api/private/game-data/:server/suite/:user_id` 接受 `profile=<名称>`，返回服务端定义的视图：完整私有文档减去该视图的拒绝列表。目前只有 `cloud`，拒绝 `userCostume3dStatuses` 与 `userCostume3dShopItems`（Haruki Cloud 不读这两项，它们占 JP 压缩响应约 47%、CN/TW 约 23%）。

- 视图按完整文档渲染，不是 key 投影：保留 `extra` 中的未编目键（新游戏版本的键先落在这里），行中不存在的键省略而不是返回 `null`，`userGamedata` 照常只返回七个允许字段；被拒绝键在 `extra` 中的 compact 别名同样不返回。读库时不选择被拒绝的列。
- 鉴权与完整文档完全相同：先由已验证绑定解析数据属主，授权查询带 `UserIDEQ(owner)`。`profile` 只在查询参数层面校验，不改变任何鉴权分支。
- 缓存：每个文档版本一份规范条目，surface 段为 `private-profile-<名称>-<拒绝列表摘要>`（不含 `:`；与完整文档一样经 `SetGameDataBodyCache` 写入该文档的缓存索引 `game_data:idx:…`），TTL 与完整文档相同（7 天，新版本窗口内 5 分钟）。上传清理完整文档缓存时一并清理；拒绝列表变化时摘要变化，读者直接换到新条目。任意 `?key=` 组合仍是 6 小时上限。
- `known_upload_time` 条件读取（304 + `X-Upload-Time`）与 zstd 直通（`Content-Encoding: zstd`）和完整文档一致。
- 未知名称、与 `key` 同时使用、或用于 `suite` 以外的数据类型，返回 400。
- 新增视图只改 `internal/modules/userprivateapi/profile.go` 的注册表；拒绝列表只放消费方确定不读的键。

#### suite 大列的变更门

suite 上传的 upsert 对每列执行 `COALESCE(EXCLUDED.c, t.c)`，值未变也会重新校验、压缩、写 TOAST 和 WAL。`writer.go` 的 `changeGatedSuiteKeys` 列出的列（目前是 `user_costume3d_statuses_j`、`user_costume3d_shop_items_j`，约占 JP 行存储的 62%）在写入事务内先以 `SELECT sha256(convert_to(col::text, 'UTF8')) ... FOR UPDATE` 读取已存值摘要，与本次最终编码字节（复原、拒绝键丢弃、别名与目录解析之后）的摘要相同时传 NULL，由 COALESCE 保留原 TOAST 指针。

- 不存摘要列，摘要每次从已存值现算，因此手工修复、`WriteMigrate` 重建或目录变化都不会留下过期摘要。
- 门内列用排序键编码（`json.Deterministic`）：上传解码为 Go map，默认编码的键顺序每次不同，不排序摘要永远不相等。其它列编码不变。
- 历史合并键（`userEvents` 等）与全部 mysekai 列不能加入：前者要与已存值合并，后者的扁平子列由 `EXCLUDED` 硬赋值，传 NULL 会清空。
- 行锁保证比较与 upsert 之间没有其它写入；行不存在或列为 NULL 时照常写入。加入新列前先确认它在两次上传之间通常不变，否则只多付一次摘要读取。

性能工作优先减少重复解析、展开、查询和复制；引继等待及代理上游耗时不计入后处理优化收益。对照测试应保持投影、压缩协商、缓存状态和响应体积一致，分别记录延迟分位与分配量，不能将微基准结果直接当作生产 API 收益。

## 7. 契约与安全边界

结构重构默认不改变：

- HTTP 方法、路径、鉴权类型、状态码与 JSON 结构；
- Oathkeeper、Kratos 与 Hydra 的 header、subject 和会话语义；
- Redis key、TTL 与原子计数语义；
- PostgreSQL 游戏数据列、响应字段和 int64 精度；
- Webhook 的 dial-time DNS 校验、IP pin、重定向与 proxy 限制；
- 带凭据的外发请求（游戏服务器、SekaiAPI、数据同步、生日通知）只跟随同一主机内的重定向，指向别处的重定向按失败的回答处理；回答有大小上限：游戏数据同 `max_body_mib`，SekaiAPI 8 MiB，数据同步 64 KiB，`utils/http` 的其余请求 1 MiB。引继取 Cookie 和版本号的请求不带凭据，可以跟到其他主机（`harukiHttp.AnyHost`）；
- 上传深度、字段名、剩余长度等不可信输入限制；
- 管理员角色层级、对象级 scope 和公开接口的防枚举行为。

管理员操作的密码确认：改变账号归属、绑定、社交账号、OAuth2 客户端（包括它的 webhook）或运行配置的
操作，以及删除和恢复用户，要求当前会话近期用 `POST /api/admin/me/reauth` 验证过密码，否则返回 403
`reauthentication required`。封禁、解封、强制下线、风控规则、撤销 OAuth2 客户端的授权和清除上传码
不要求，以便出事时迅速处理。两类路由的完整清单在 `api/route_permissions_test.go`。密码输错按管理员
计数，15 分钟内 10 次，超出返回 429 和 `Retry-After`；Redis 不可用时不校验密码。

管理员角色层级必须在数据库查询阶段生效，而不是在构造响应时事后隐藏：
普通 `admin` 的列表、分页总数、聚合、导出与详情都不得包含
`super_admin` 作为 actor、owner、creator 或 target 的用户级对象。

只有超级管理员管理管理员。对目标账号的操作按角色分为：

| 操作者 | 目标是普通用户 | 目标是其他管理员 | 目标是其他超级管理员 | 目标是自己 |
|---|---|---|---|---|
| 普通管理员 | 读、写 | 只读，写入返回 403 `only super admin can manage admin users` | 看不到，写入被拒绝 | 不可以（400 `cannot manage current user`） |
| 超级管理员 | 读、写 | 读、写 | 读、写 | 不可以（同上），赞助资格和工单通知开关除外 |

写入包括封禁、解封、强制下线、重置密码、改邮箱、删除与恢复、绑定（作为原主人或新主人）、社交
账号、iOS 上传码、代撤销 OAuth 授权、国服 MySekai 许可和赞助资格。批量操作逐个判断，被拒绝的
那一项带 `code: permission_denied`，其余照常执行；批量改角色也逐个加锁，正忙的用户带 `code: busy`，
没有改动。单个操作等不到用户锁时不执行，在审计日志里记一条 `reason: user_busy` 的失败。封禁和强制
下线不依赖这把锁，见 `docs/ory-suite-usage.zh-CN.md` 的封禁说明。写操作先调用
`admincore.EnsureAdminCanManageTargetUser`，更新语句再带上同样的条件（角色可能在检查之后改变）；
读操作和不改动账号的工作（答复与分配工单、记录风险事件）调用
`admincore.EnsureAdminCanViewTargetUser`。iOS 上传码是凭据，读取也按写入的规则：普通管理员看其他管理员
的详情时没有 `iosUploadCode` 字段，和没有上传码的账号一样。

创建者的账号已删除时，工单按普通用户的工单处理：列表里看得到的管理员同样可以打开、答复、分配和关闭它
（创建者只剩用户 ID，没有名字，也不再发通知邮件）。

新增管理员全局视图时，应同时覆盖正常列表与
alternate route（统计、审计、风险、OAuth、工单等），并为普通管理员不可见超级管理员数据补回归测试。

### 寄到 QQ 邮箱的验证码

注册 HarukiBot NEO（或重置凭据）和绑定 QQ 时，后端向 `<QQ>@qq.com` 寄 6 位数字的验证码。每个验证码最多错 5 次、
每个用户和每个收件人能收几封都有各自的上限；除此之外，`internal/platform/mailcode` 把两处的错误合在一起计数：

- 全站每 24 小时 2500 次。一次猜测猜中的机会是 10⁻⁶，与寄给谁无关，所以全年期望猜中 365 × 2500 × 10⁻⁶ ≈ 0.91 次，
  不超过 1 次（`TestMissBudget` 核对）。
- 每个用户每 24 小时 20 次，这样少数几个用户用不完全站的额度。

达到任一上限后，无论对错一律 429（带 `Retry-After`），验证码保留不动；猜对的不计数。全站达到三分之一时记一条警告，达到
上限时记一条错误，都带最后一次的用户 ID。确认是误报或已处理以后，删除 Redis 键 `haruki:rate-limit:mail-code-miss` 即可
提前恢复。Redis 不可用时不核对验证码。

账号邮箱本身就是 `<QQ>@qq.com` 时，绑定 QQ 不必再寄一次：`verify-qq-mail` 带 `"useAccountEmail": true`，不带 QQ 号和验证码。
后端向 Kratos 同时读取这个地址和它的确认时间（不能用 `users.email`，更改邮箱还没确认时那里是旧地址），180 天以内确认过、
并且是 5–10 位数字的 `@qq.com` 地址才算数；否则回 400，照常寄验证码。QQ 号只属于工具箱，不写进 Kratos 的身份。审计的
`method` 是 `account_email` 或 `mail_code`。

Bot 凭据每次签发都写审计 `user.bot.credential.issue`（`reset` 表示是否替换了原有凭据）；替换时另给该 QQ 邮箱寄通知。

### 上传限额

上传内容用公开的游戏客户端密钥加密，任何能上传的人都能决定解密后的内容；解码后占用的内存可能远大于请求体，而内存耗尽无法 recover。因此在解码**之前**用不分配内存的遍历统计规模，超出就拒绝。限额在 `upload_limits`（环境变量见示例配置），缺省值对真实文档留有很大余量：

| 配置 | 缺省值 | 作用 |
| --- | --- | --- |
| `max_body_mib` | 64 | 单次上传请求体，与 iOS 分块上传的总量相同；游戏服务器给 iOS 代理和引继的单次回答也用这个上限 |
| `max_decoded_values` | 10,000,000 | 文档里的全部值，map 的键、`nil`、空容器都计入 |
| `max_decoded_maps` | 1,000,000 | map 数量，单个 map 的开销最大 |
| `max_restored_rows` | 1,000,000 | 配置了结构文件的区服：由位置数组还原成 map 的行数，含嵌套行；还原前先计数 |
| `max_compact_columns` | 1024 | 单个 compact 列式值的列数；写入和读取都检查，游戏里最宽的 10 列 |
| `large_documents_mib` | 512 | 所有正在处理的大文档合计占用的内存，按内容估算 |

- 每次上传还受 `gamedata.Limits` 限制（单键 64 MiB、整个文档 192 MiB，按 JSON 大小）。行里会保留这次上传没有带的列，所以写入后在同一事务里再量一次整行，超出就回滚，已存的数据不变：MySekai 按 JSON 大小（192 MiB），suite 按磁盘占用（压缩后 16 MiB，`maxStoredSuiteRowBytes`）。suite 的 JSON 大小在读取时检查，超出 192 MiB 返回 422
- 超限返回 413，`error_code` 仍是 `invalid_upload_payload`，不可重试。日志与上传审计只记录规模（字节数、值数、map 数、待还原行数、列数）和限额，不记录内容；真实文档被误拒时按日志里的规模调高限额
- 每次写入前都锁住该游戏账号（`LockGameAccountAndUserMutations`）并重新读取绑定，直到写完：绑定的变更和永久删除不会与写入交错。删除后迟到的上传见 `ory-suite-usage.zh-CN.md`「管理员永久删除账号」
- 请求体超过路由的字节上限时，后端先读掉并丢弃剩余的请求体，再返回 413，否则经过代理的客户端会随机收到 502 或连接中断。丢弃有上限：128 MiB、10 秒、对方停发 2 秒、同时 16 个；超出时立即拒绝（`internal/bootstrap/refused_request.go`）
- 读取已存的 compact 值时，展开耗时与输入输出成正比，并随请求的 context 结束；公开接口遇到超限的值返回 422
- 单个文档的限额挡不住同时上传的多个文档，所以解码前还要估算它解码并还原后占用的内存（`msgpackcodec.Size`；有结构文件的区服把数组也按还原后的 map 计入）。估算不超过 64 MiB 的是普通文档，从不为此等待，数量由上传并发数（10）限制；更大的共享 `large_documents_mib`，数据写入后立即归还，单个超过总额时独占处理（`internal/platform/upload/decode_admission.go`）。普通上传不会被大文档挡住：大文档等待时让出上传并发名额
- 同时处理的上传最多 10 个，由各操作者分用（`utils/fairslots`，规则见下文「公开读取的并发」）：一个用户同时最多 2 个、排队最多 8 个，没有操作者的上传（iOS 代理、内部上传）按游戏账号计。同一用户对同一游戏账号的上传本来就一份接一份写入，所以在取得名额之前排队。其余的排队最多等 10 秒，等待的合计最多 32 个，超出就返回 503：每个等待者都占着整个请求体的内存。引继任务和 iOS 脚本的上传不受等待时间和排队个数的限制，因为它们的数据没有别的副本：脚本的分块在组装时已经删除
- iOS 脚本上传同时组装的最多 2 个，一个用户 1 个，其余在请求里最多等 2 秒，之后返回 429 和 `Retry-After: 3`，脚本会重发最后一块
- 用完自己的份额也返回 503 而不是 429：HarukiProxy 收到带 `Retry-After` 的 429 后会停下全部上传，期间抓到的其他数据不会再传
- 手动上传、OAuth2 上传和 HarukiProxy v3 合计每个用户每分钟 180 次，超出返回 429 和 `Retry-After`
- 大文档的预算同样按操作者轮流使用：一个操作者同时只有一份在处理或等待内存，他的另外几份（最多 4 份）排在后面；所有操作者合计最多 16 份在处理或等待内存，另有最多 16 份排队，超出返回 503
- 大文档的请求最多等 30 秒，之后返回 503；引继任务和 iOS 脚本上传有自己的期限，等到期限为止
- 上传处理返回的 503 可重试并附 `Retry-After`（错误码 `temporarily_unavailable`）；数据库暂时不可用时也是如此，不会当成载荷错误返回 400。有两个例外：
  - iOS 脚本上传的 503 不附 `Retry-After`：分块已经删除，只重发最后一块不会成功，要从第一块重新上传
  - iOS 代理上传不因此返回 503：游戏服务器已经执行了这个请求，重试会让它再执行一次。游戏照常收到游戏服务器的响应，上传失败写在 `X-Haruki-Upload-Result: failed` 与 `X-Haruki-Upload-Error: temporarily_unavailable` 里。写入数据库失败时也一样，`X-Haruki-Upload-Error` 为 `internal_error`
- iOS 代理上传的 MySekai 数据里没有照片时，游戏同样照常收到游戏服务器的响应：玩家进入 MySekai 时游戏发的就是这个请求，收不到响应就进不去，也就拍不了照。响应头为 `X-Haruki-Upload-Result: failed`、`X-Haruki-Upload-Error: invalid_upload_payload` 与 `X-Haruki-Upload-Reason: mysekai_photo_missing`。载荷的其他问题仍返回错误，不转交游戏服务器的响应
- 游戏服务器对 iOS 代理的请求返回 200 以外的状态时（会话失效、版本需要更新、维护等），没有数据可以上传，而且只有游戏知道怎样向玩家说明。游戏收到同样的状态码、响应体和响应头（与成功时一样，只去掉缓存头），后端不尝试上传，也不写上传日志；响应头为 `X-Haruki-Upload-Result: skipped` 与 `X-Haruki-Upload-Reason: game_server_error`，模块不弹通知。没有收到游戏服务器的响应时没有东西可以转交，仍返回 500，`X-Haruki-Upload-Error` 为 `game_server_unavailable`
- 估算的是存活内存，按默认 GC 设置进程可能占到两倍左右。数据同步要还原后的 JSON 时在后台另行解码，最多同时 2 份，大文档同样向这个总额申请，最多等 30 秒，等不到就放弃这些接收方的这一次推送；同一用户的同步和他自己的上传分开轮流
- 被拒绝的上传（`upload_not_allowed`）返回 403，不返回 429：重试不会有不同的结果。同一操作者对同一游戏账号、同一数据类型、同一上传方式、同一原因的拒绝，24 小时内只有前 10 次写入上传日志和运行日志，之后照常返回 403 但不再记录，免得一个反复重发的程序占满记录表。计数在 Redis 里，Redis 不可用时每次都记录（`internal/modules/upload/refusal.go`）
- 请求体在进入 handler 和登录检查之前就已读入内存，而且 fasthttp 读完请求头就按 `Content-Length` 一次分配，不等请求体到达。所以大请求体只对接收整份游戏数据的路由开放，iOS 脚本的分块路由为 12 MiB（分块最大 10 MiB），名单在 `upload.GameDataBodyLimit`，按完整路径匹配；其他路由、未知路径和其他方法一律 1 MiB 或更小，见 `internal/bootstrap/fiber.go` 的 `requestBodyLimit`。新路由默认取小限额，需要更大时在那里显式声明

### Suite 复原与结构文件不一致

配置了 `restore_suite` 的区服把部分列表的每一行作为没有列名的数组发送，列名来自结构文件。游戏先于结构文件更新时，按位置取列名会错位，所以 `utils/game/nuverserestore` 在还原前先核对每一行（`suite_survey.go`）：

| 行的情况 | 处理 |
| --- | --- |
| 某个值的类型与该列不符，或结构文件里这个记录没有列位置 | 整个列表保持游戏发送的数组形式。嵌套列表与外层分开判断，外层照常还原；同一路径的嵌套列表（例如所有卡牌的 `episodes`）是同一种记录，一起判断 |
| 值比已知的列多 | 还原已知的列，多余的值丢弃，不在数据里增加新字段；更新结构文件后，用户下次上传即恢复。历史列表除外，见下 |
| 值比已知的列少 | 有几列还原几列。历史列表除外，见下 |

`nil` 与任何类型相符。列在同类型的列之间移动时，值的类型看不出来，最多只有长度变化能提示，所以以上三种情况都会记录。

`userEvents`、`userWorldBlooms`、`userGachas` 是历史列表：上传的记录并入已存的历史而不是替换它（`utils/database/gamedata/gamemerge`），列名错位的记录一旦并入就不会再被纠正。所以这三个列表的行必须与结构文件完全一致，长度不同也算不符，整个列表保持数组形式；合并只接受带列名的记录，数组形式的行因此不入库，已存的历史不变。更新结构文件之前游戏已不再发送的记录会缺失，警告里点名历史列表时应尽快更新。数据同步仍按原样发送这些数组。

- 每次上传最多一行 `Suite upload does not match the schema` 警告，只含区服、字段路径和行数，不含内容。某个区服每次上传都出现时，说明该更新结构文件了
- 加载结构文件时检查每个记录的整数键是否为 0、1、2……连续；不连续的记录记一行错误日志并只停用它自己，其他字段照常还原
- 换上新的结构文件前，用 `go run ./cmd/nuverse-restore-compare -schema <新文件> -sample <样本>` 核对，不一致的字段列在 `fieldRestoreFailed`，整数键不连续的记录列在 `brokenRecords`（与样本无关）

### 公开读取的并发

public API 与 OAuth2 的数据读取（`internal/platform/api/data/published.go`）同时最多渲染 4 个文档，这是内存上限；为不接受 gzip 的客户端解压 4 MiB 以上的缓存也算渲染。名额由 `utils/fairslots` 按份额分配：每类接口最多 3 个，单个 OAuth2 客户端 2 个、其中单个用户 1 个，public API 单个来源地址 2 个；超出的排队，最多 2 秒，之后返回 503。原样发送的缓存只占一份压缩后的内容，另有 16 个名额，单个调用方最多 8 个。

`fairslots` 用两条规则防止有人靠大量请求挤掉别人（令牌接口也用它，见 `internal/modules/oauth2/hydra_admission.go`）：

- 空出的名额按调用方轮流分配（先轮接口类别，再轮客户端，最后轮用户或地址），不按请求到达的先后。一个调用方最多等其他调用方各一轮；等到超时仍没轮到的，下次来时保留原来的次序
- 队列满时，排队最多的调用方让出它最后的一个位置给排队更少的调用方

因此排队数量只对单个用户或地址设上限，不对客户端或接口类别设：否则少数几个调用方就能占满整组的排队位置。`client_id` 是公开的，任何用户都能取得某个客户端的令牌，它不能单独作为份额。来源地址用 `fairslots.AddressName` 命名，同一 /64 的 IPv6 地址算作一个。

### 上传后的推送

数据保存后上传立即返回，随后的推送由 `internal/platform/upload/fanout.go` 的三条队列在后台执行：第三方数据同步（同时 4 个，持有的数据合计 64 MiB）、生日订阅（同时 4 个，64 MiB）、Webhook（同时 16 个，不持有上传内容）。

- 没有任何接收方的上传不进入队列：数据同步看开关与配置，Webhook 先查本地数据库里有没有启用的回调，没有就不询问 Hydra
- 等待中的推送只持有上传原文的副本（生日订阅持有解码后的文档），解码后的文档在排队前释放。各队列等待的数量和字节数都有上限（256 / 64 / 512 个，前两者各 64 MiB），超出时**丢弃等待最久、尚未开始的推送**；某个用户占用超过四分之一时，先丢弃他自己等待最久的推送，避免一个用户的大量或超大上传挤掉其他人的。已经开始的推送不会被打断。所以「数据已保存」不保证「已推送」
- 每次丢弃都有一行日志（区服、数据类型、等待时间和字节数，不含用户标识）并计数，性能采样日志的 `fanout` 字段给出每条队列的运行数、等待数、字节数、完成数和丢弃数
- 生日订阅属于登记时的那条已验证绑定：推送前核对绑定和主人没有变、主人没有被封禁，不符就删除订阅、不推送；登记时没有已验证绑定的，之后账号一有主人也同样结束。查不到绑定（数据库故障）时只跳过这一次。登记时数据库或 Redis 出错返回 503，不带错误原文；400 只表示请求本身有误。订阅最长三小时
- iOS 脚本上传和引继任务只等数据和审计记录写完，不等推送。它们结束后留下的推送仍会被已封口的任务组接收（`background.GoFollowUp`），条件是组里还有任务在运行
- 停机时排队的推送在第 4 步的时限内继续执行，时限到了仍未开始的计数后丢弃，停机不会因此变长
- 数据同步的大文档等不到内存时放弃相应的推送（见「上传限额」），同样有一行日志，这次推送计入丢弃数

### 缓存策略

`internal/bootstrap/fiber.go` 的 `privateByDefault` 给所有响应（含错误响应）默认加上
`Cache-Control: private, no-store`：浏览器会话接口的地址对所有用户相同（如 `/api/user/me`），而 CDN
不按 cookie 区分缓存。

公开游戏数据（`/public/`、`/api/public/`，列在 `publicDataPathPrefixes`）的所有响应，包括 304 和错误，
都是 `Cache-Control: no-cache`：缓存可以保存，但每次使用前必须先向后端确认，所以下一次上传或主人关闭
公开以后不会再给出旧的内容。带上 `known_upload_time`（MySekai 另需 `If-None-Match`）时确认才可能得到
304，否则返回完整内容。

其他对所有访问者内容一致的接口列在 `publicPathPrefixes` 里，由 handler 自己决定
策略；其他 handler 也可以用 `c.Set` 改写默认值（剧情翻译、赞助边框预览即如此）。新增公开接口时两处都要改：
`publicPathPrefixes` 与 `cache_policy_test.go` 的公开路由表。

iOS 代理接口转发游戏服务器的响应头，但丢弃其中的缓存头并固定为 `private, no-store`；会话 token 与
cookie 照常转发，游戏客户端靠它们继续会话。

iOS 上传脚本（1.1.3 起）向 `POST /ios/script/upload` 提交，上传码放在 `X-Upload-Code` 请求头，
不进入 URL，也就不会留在 CDN 日志里。`/ios/script/{upload_code}/upload` 为已安装的旧模块保留。

`api/testdata/routes.golden` 固定完整路由清单。任何预期的 API 变化都应单独评审，并同步 Oathkeeper 规则和对接文档。

### 运行情况的观测

- **请求 ID**：后端为每个请求生成一个 ID（`internal/platform/api/request_id.go`），写入响应头 `X-Request-ID`。access log 的 `${requestID}`、system log 与上传日志的 `requestId`、上传失败、handler panic 和 500 答复原因（`500 <方法> <路由> request_id=…`）的日志行都是同一个值，凭用户报告的响应头即可找到对应记录。客户端自带的 `X-Request-ID` 清理并截断到 64 个字符后单独记录（access log 的 `${clientRequestID}`、system log 元数据的 `clientRequestId`）。两个例外：iOS 代理上传转发游戏服务器自己的 `X-Request-ID` 响应头（如果有），日志仍用后端的 ID；引继任务的上传在请求结束之后进行，有自己的 ID。HTTP 服务器在进入任何 handler 之前就拒绝的请求（例如请求体过大）没有 ID，也不在 access log 里
- **慢语句**：耗时 500 毫秒以上的数据库语句记一行（`utils/database/slowlog`），含数据库名、动词与表名、耗时、是否失败；不含参数、语句文本和错误内容。等待连接池的时间不计入
- **运行数据**：采样器（`internal/bootstrap/stats_sampler.go`）始终运行，每 5 分钟记录一次 PostgreSQL 与 Redis 连接池、正在处理与等待名额的上传、上传后的推送队列、后台任务、各处理阶段的耗时分布和 Go 运行时；`backend.profiling_enabled=true` 时改用 `profiling_interval_seconds`。这些数据只有计数、大小和时间，不得加入用户、账号或请求的标识
- **诊断监听器**：`internal/bootstrap/diagnostics.go` 提供 pprof（`/debug/pprof/`）和 `/debug/vars`（与采样器相同的数据，当场读取）。它与对外的 HTTP 服务分开，没有登录检查，所以只监听 `127.0.0.1`，端口为 `backend.diagnostics_port`（默认 6060，`backend.port` 是 6060 时为 6061）。缺省关闭，由运行期设置 `diagnosticsEnabled` 开关（`PUT /api/admin/config/runtime`，需要超级管理员近期重新验证），各实例在 10 秒内生效，不需要重启；读不到设置时保持原状。不提供进程的命令行。用完后应关闭：抓取 profile 和 trace 会占用 CPU

## 8. 渐进迁移顺序

每个业务域按以下顺序独立迁移：

1. 固化该域的路由、响应和安全契约。
2. 提取不依赖 Fiber 的校验、状态转移和事务用例。
3. 在消费方定义存储和外部服务的窄接口。
4. 从 composition root 注入实现，使 handler 只做 transport 映射。
5. 删除旧委托和对 `HarukiToolboxRouterHelpers`、全局配置的依赖。
6. 运行触达包测试、跨模块测试和全量 race 测试。

迁移期间 `HarukiToolboxRouterHelpers` 与聚合 `DBManager` 仅作为兼容层；不得向其中继续添加新的业务能力。一次提交不要同时混入目录移动、Ent schema、数据迁移和外部行为变化。
