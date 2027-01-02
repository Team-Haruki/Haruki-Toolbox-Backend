# AGENTS.md

本文件是本仓库给编码代理（Claude Code、Codex、Copilot 等）的唯一权威说明。`CLAUDE.md` 只指向这里；`.github/copilot-instructions.md` 是给 Copilot 代码评审用的精简摘要，与本文件冲突时以本文件为准。

## 项目概览

Haruki Toolbox Backend（module `github.com/Team-Haruki/Haruki-Toolbox-Backend`）收集用户上传的 suite / mysekai 游戏数据并提供公开 API。项目基于 Go 1.27（版本以 `go.mod` 为准），核心技术栈包括：

- Fiber v3：HTTP 路由与中间件
- Ent：PostgreSQL schema 与 ORM
- 游戏数据：独立 PostgreSQL pool 存储 suite / mysekai；MongoDB 已退役，仅保留 BSON 兼容工具
- Redis：缓存、验证码状态、限流状态、会话辅助状态
- Ory Kratos：浏览器身份体系与自助认证流程
- Ory Hydra：OAuth2 / OIDC
- Ory Oathkeeper：浏览器受保护 API 的身份代理

默认本地配置文件为 `haruki-toolbox-configs.yaml`（YAML，支持 `${ENV_VAR}` 插值；可用 `HARUKI_CONFIG_PATH` 指定路径，未指定时从工作目录逐级向上查找）。全部字段见 `haruki-toolbox-configs.example.yaml`，环境变量覆盖见 `config/env.go`。

## 构建与运行

```bash
go build -o haruki-toolbox-backend ./main.go   # 构建
go run ./main.go                                # 运行（需要 haruki-toolbox-configs.yaml）
```

## 当前仓库结构

当前仓库以源码为中心，不再保留部署包快照、迁移临时目录或运行期产物。

主源码目录：

- `main.go`
- `api/`
- `cmd/`（辅助命令行工具，目前只有 `nuverse-restore-compare`）
- `config/`
- `data/`（suite 复原用的 Avro schema，随发布包和镜像分发）
- `ent/`
- `internal/`（`internal/e2e/` 是身份服务的端到端测试，它启动的整套服务在 `external/e2e/`）
- `utils/`
- `version/`（构建时由 `-ldflags -X` 注入版本信息）
- `.github/copilot-instructions.md`
- `docs/`（架构说明、Ory 文档、API 对接文档）
- `external/`（Kratos / Hydra / Oathkeeper 配置；`external/oathkeeper/` 含 access rules，`external/hydra/it/` 是真实 Hydra 集成测试用的 compose；`external/identity-ingress/` 是 Kratos public 与 Oathkeeper 前面的身份入口代理的 Caddy 配置）

请不要在没有明确需求的情况下重新引入以下类型的内容：

- 部署快照目录（如 `deploy/`）
- 一次性迁移脚本目录
- 本地构建产物
- 调试缓存目录
- 临时导出数据目录

## 分层规则

- `main.go` 只负责加载配置并进入启动流程。
- `api/`（`api/route.go`）只负责注册路由，不承载业务逻辑。
- `internal/bootstrap/` 负责启动装配、依赖初始化、配置校验、Fiber 设置。
- `internal/modules/<name>/` 放业务处理逻辑（handler 与模块内逻辑）。
- `internal/platform/...` 放跨模块复用但偏业务的平台能力（`api`、`authheader`、`filtering`、`gamebindings`、`identity`、`idp`、`mailnotify`、`mailtemplate`、`oauth2`、`pagination`、`runtimeconfig`、`timeutil`、`upload`）。
- `utils/...` 放基础设施、通用 helper、外部系统适配器；`utils/codec/` 放通用编解码，`utils/game/` 放游戏协议和结构复原。
- `internal/platform/api`、`upload`、`oauth2` 分别承载共享 API/会话能力、上传编排和 OAuth2 集成；`utils` 不得反向依赖平台层（`internal/architecture` 的 `TestUtilsDoNotImportPlatform`）。
- handler 保持薄，复杂逻辑下沉到模块或 helper。

## 常用包

- `internal/platform/api/` — `SessionHandler`、`HarukiToolboxRouterHelpers`、路由中间件
- `internal/platform/oauth2/` — Hydra 客户端（`HydraConfig`，含 `DoWithoutRedirect`）、scope、bearer 中间件与共享的 `IntrospectAccessToken`
- `internal/modules/oauth2/` — Hydra 路由兼容层、令牌端点兼容层、设备授权（`hydra_device_*.go`，含回收器）与内部令牌校验 API
- `utils/database/` — `HarukiToolboxDBManager`，汇总下列客户端
- `utils/database/postgresql/` — Toolbox 主库 Ent 客户端（生成）
- `utils/database/neopg/` — Bot 数据库 Ent 客户端（生成）
- `utils/database/idppg/` — 身份状态库 Ent 客户端（生成），只由 `internal/platform/idp` 与启动装配使用
- `utils/database/gamedata/` — suite / mysekai 游戏数据的独立 PostgreSQL pool 与读写（含上传字段名校验和大小上限）
- `utils/database/redis/` — Redis 客户端与 `KeyBuilder`
- `internal/platform/idp/` — 身份状态（登录事务、Kratos 报告的登录、Hydra 会话与 Kratos 会话的对应）。这部分以后会整体移出后端：不得引用工具箱的表、用户 ID 或概念，工具箱代码也不得直接查它的表
- `internal/modules/admincore/` — 管理端共享逻辑（含角色层级守卫 `EnsureAdminCanManageTargetUser`（写）与 `EnsureAdminCanViewTargetUser`（读）、`CurrentAdminActor`）
- `internal/modules/usercore/` — 用户端共享逻辑
- `internal/modules/images/` — 以文件保存的公开图片：头像（`/avatars/`，取自 `user_system.avatar_save_dir`）、友链图片与页面图标（`static_images.directory`，未配置则不提供）。只发 PNG、JPEG、GIF、WebP，文件名先按白名单核对再经 `os.OpenInRoot` 打开；正文以流发送，访问日志和中间件不得读取它（`TestAnswersFromFilesStayFiles`）
- `internal/modules/harukibotneo/` — HarukiBot NEO 注册与凭据重置（状态、发信、注册/重置）
- `internal/modules/botsecurity/` — Haruki Cloud 推送的 bot 安全告警：内部接收（`bot_security.ingest_token_sha256`，未配置不注册路由）与 `/api/admin/bot-security` 管理端；主人 QQ 从 Bot 库按页批量解析，Bot 库不可用时置空
- `internal/modules/sponsor/` + `adminsponsor/` — 爱发电赞助墙（公开读取 + webhook；爱发电 webhook 无签名，真实性靠 URL secret 和/或经爱发电 API 回查订单）与管理端。赞助时长分两个来源：爱发电时长由 `sponsor_afdian_orders` 中的订单重算，手动时长是管理员录入的 `sponsor_manual_durations` 条目（带备注、录入人），实际到期 = 爱发电时长之后依次接上手动条目。订单分类（`ClassifyAfdianOrder`）、两源合并（`ComputeAfdianPeriod` / `ComputeEffectiveExpiry`）与「当前 / 曾经」分类（`SponsorCategory`，实际到期在未来即当前，其余一律为曾经）只在 `sponsor/duration.go` 与 `helpers.go` 各有一处，公开接口直接下发 `category`，不要在别处（包括前端）另行推导；`sponsors.plan_expires_at`、`is_active`、`has_duration` 等只是重算出的缓存。手动条目、备注与订单金额只出现在管理端接口。订单留言也是写给维护者的：`sponsors.message` 存最新的订单留言，赞助墙只显示 `public_message`（管理员写的，或管理员选择公开的文字，见 `sponsor/message.go`），新订单不会改动它
- `internal/platform/gamebindings/` — 游戏账号绑定规则的唯一实现：绑定、转移、解绑、修改授权开关与选择默认账号都经 `Reserve` 得到的 `Reservation` 执行，它锁住游戏账号，在可能产生新的默认账号时一并锁住相关用户，并统一处理默认标记、赞助框、数据授权与公开缓存。用户端（`usergamebindings`）与管理端（`admingamebindings`、`adminusers`）共用，不要在模块里直接改绑定的属主或 `is_default`
- `internal/platform/inheritvault/` — 引继码保险库：用户密钥对（私钥先经 Argon2id 由 Toolbox 密码或保险库 PIN 包裹、再经服务端主密钥包裹）、按用户公钥密封的游戏登录凭据与新引继码、PostgreSQL 写入失败时的 Redis 暂存与回填、回收器。引继任务与保险库的接口在 `internal/modules/upload/inherit_*.go`，契约见 `docs/inherit-jobs.md`
- `internal/platform/logretention/` — `upload_logs`、`system_logs`、`risk_events`、`bot_security_alerts` 的保留期清理（`log_retention`，按天，0 表示永久保留）。读取这些表的代码不能把它们当作完整历史；新增会随使用不断增长的日志表时，同时在这里给它保留期
- `utils/game/sekai/` 的 `InheritSession` — 一次引继会话（HTTP client、请求头、会话 token、按步骤调用；JP/EN 的差异只在 `inheritRegions`）。它不写日志，进度经 `Progress` 回调交给任务层
- `internal/platform/mailtemplate/` — 所有邮件的统一版式：每封邮件是一个 `mailtemplate.Email`（数据，构造函数在 `emails.go`），`Render` 用同一份数据生成 HTML 与纯文本两部分，经 `smtp.HarukiSMTPClient.SendMessage` 以 multipart/alternative 发出。新邮件只加构造函数和测试样例，不要另写 HTML；邮件里不得出现引继码、密码或任何凭据，时间用 `FormatTime`（北京时间）。Kratos 的邮件模板（`external/kratos/courier-templates/`）也由这里生成，改版式或文案后按 `kratos.go` 顶部说明重新生成
- `utils/codec/msgpackcodec/` — 面向不可信上传数据的有界 MessagePack 解码与 JSON 转换（`ValidateGenericDecode` 在解码前校验深度与规模，限额见 `docs/backend-architecture.zh-CN.md` 的「上传限额」）；`utils/orderedmap/` 是其 OrderedMap 存储

优先复用 `SessionHandler`、`admincore`、`usercore` 与 `internal/platform/oauth2/`，不要另起平行 helper。

## Ory 相关工作准则

### 1. 身份体系默认前提

- 浏览器身份提供者只支持 `Kratos`
- OAuth2 提供者只支持 `Hydra`
- 浏览器受保护 API 的标准部署模式是 `Oathkeeper -> Backend`

### 2. 不要重新引入旧浏览器认证体系

浏览器登录、注册、找回密码和改密只走 Kratos self-service flow，后端没有自己的实现。以下旧入口无条件返回 `410 Gone`（`userauth.LegacyAuthDisabledHandler`）：

- `/api/user/login`
- `/api/user/register`
- `/api/user/reset-password`
- `/api/user/:toolbox_user_id/change-password`

保留这些入口（`TestFormerLoginRoutesAnswerGone`），不要再把它们改回本地密码体系。启动校验 `validateUserSystemConfig` 拒绝 `kratos` 以外的 `auth_provider` 和缺失的 Kratos 地址，不要放宽。

`POST /api/user/reset-password/send` 是 Ory 驱动的：找回账号一律由后端经 Kratos admin API 发起，Kratos 在签发会话前询问后端，只有后端发起的找回才会完成（`internal/modules/userpasswordreset`，规则见 `docs/ory-suite-usage.zh-CN.md` §8.3）。用户在 Kratos 设置页更改邮箱或登录方式后，Kratos 通知后端，由后端发邮件（§8.5）；Kratos 不等待后端。

`POST /api/user/me/email-verification/{send,verify}` 由后端验证当前身份的邮箱（§8.4）。地址只取自 Kratos 中的当前身份，次数按邮箱计数，标记只存在 Kratos。这时用户通常还没有工具箱账号，所以它们用 `VerifySessionIdentity` 与 `CheckIdentityNotBanned`；其他用户接口不要用这一组。

### 3. Auth Proxy 约束

如果启用了 `user_system.auth_proxy_enabled`：

- 必须保留 trusted header 校验
- 必须保留 `user_system.auth_proxy_session_header`
- 代理密钥的比较只经 `SessionHandler.AuthProxyTrustedValueMatches`：更换密钥期间它同时接受 `user_system.auth_proxy_previous_trusted_value`，平时该项必须为空（设置时启动会记录警告）
- 涉及管理员二次确认、敏感操作复用校验等逻辑时，必须使用“代理会话级标识”，不能只用 `user_id` 或 `kratos_identity_id`
- 管理端每个改状态的路由都要在 `api/route_permissions_test.go` 的两张表之一里：需要管理员近期输入过密码（`RequireRecentAdminReauth`），或明确不需要

当前实现对 `auth_proxy_session_header` 有启动期强校验，不能省略。

浏览器会话的来源检查只在 `SessionHandler.VerifySessionToken` 里做一次（`browser_request.go`）：改状态的请求（包括 WebSocket 升级）须来自 `user_system.frontend_url`、`user_system.trusted_browser_origins` 或启用中的 `oauth2.device_flow.allowed_origins`，且不能是表单类请求体。新的会话路由都要经过它，不要另写一套；管理端另有只认 `frontend_url` 的 `RequireTrustedBrowserOrigin`，设备授权的浏览器端点在它之前先按自己的错误码检查（`checkRequest`）。

### 4. Hydra Subject 规则

Hydra subject 当前采用“优先 Kratos identity ID，兼容 fallback 本地 user ID”的策略：

- 新逻辑优先使用 `users.kratos_identity_id`
- 兼容逻辑仍允许旧 `users.id`

如果改动：

- `CurrentHydraSubject`
- `CurrentHydraSubjects`
- `HydraSubjectsForUser`
- OAuth2 introspection subject 映射

必须保证兼容过渡期行为不被破坏。

### 5. SessionHandler 是 Ory 集成核心

与 Kratos / Auth Proxy / 会话验证相关的改动，优先集中在 `internal/platform/api/session_*.go` 这一族文件：

- `session_handler.go`（`SessionHandler` 类型与配置）
- `session_verify.go`、`session_auth_proxy.go`、`session_kratos_*.go`（会话解析与身份解析）

避免在各业务模块里复制一套会话解析、Kratos whoami 查询、header 信任逻辑。

### 6. 登录事务与登录钩子

`oauth2.login_transactions`（默认关闭，`internal/modules/oauth2/hydra_login_transaction.go`、`hydra_login_hook.go`，规则见 `docs/ory-suite-usage.zh-CN.md` §10.2.2）打开后，通用登录端点按 Kratos 会话与 Kratos 报告的登录判断。改动时保持：

- 关闭时行为不变；查不到记录一律当作没有登录过，不放行
- 是否真的登录过、是否用过第二因素只看登录钩子写入的记录；Kratos 的会话记录不是登录日志，不能代替它
- 每个 `login_challenge` 只向 Hydra 回答一次，接受与拒绝都算；challenge 先过 `isHydraChallenge` 再使用，Hydra 接受同一个 challenge 的多种写法。challenge 与 `__Host-idp_txn` 的值只存哈希，不进日志
- 新增 Kratos 登录方式时在 `docker-compose.yml` 里同时加上它的钩子（`TestKratosReportsEverySignInMethod`）

第一方客户端（`oauth2.first_party_clients`，`hydra_first_party.go`）与联动登出（`oauth2.linked_logout`，`hydra_linked_logout.go`）建立在登录事务之上，规则见同一文档 §10.2.3。改动时保持：

- 是不是第一方只由 `firstPartyClients.has` 判断：在名单里，并且 Hydra 确认有密钥、未停用。第三方、公开客户端和设备授权永远没有自动同意，也得不到 `seiunx_auth`
- `seiunx_auth` 不返回给同意页；拿不准的时间宁可显得更新（`cred_changed_at`）或当作没有发生（`reauth_at`、`aal2_at` 为 0）
- 登出结束哪个 Kratos 会话只看浏览器自己的 cookie，或者查询登出请求时记下的会话；不确定就返回 `skip: false`，由页面询问用户。`id_token_hint` 属于同一个用户的另一个会话时一并结束；属于别人时不能凭它结束仍然有效的会话
- 不是由本次请求的 cookie 证明的会话，先确认已经结束，才结束它的 Hydra 登录。不能确定全部结束时返回 `incomplete: true`；没有查明的事，重复提交后也不能当作完成
- `whoami` 返回 403 表示会话还在、只差第二因素，登出时不能当作没有登录
- 撤销一个用户的全部 Kratos 会话一律走 `SessionHandler.RevokeKratosSessionsByIdentityID`，Hydra 会话由它一并结束，没有全部结束时它返回错误；`KratosChange.Keep` 反复撤销时只动 Kratos，更改站稳以后才结束 Hydra 会话，否则 Hydra 不可用时更改就没有人守着。唯一的例外是封禁：它只影响工具箱，走 `RevokeKratosSessionsAfterBan`，不动其他应用的登录。之后还要撤销授权的（删除用户），先调用 `RevokeKratosSessionsByIdentityID`：Hydra 靠授权记录找到要通知的应用

### 7. OAuth2 设备授权（RFC 8628）由后端中介

设备授权的代码集中在 `internal/modules/oauth2`（`hydra_device_*.go`、`hydra_token_endpoint.go`），架构见 `docs/ory-suite-usage.zh-CN.md` §10.5，配置与开关见 §10.6。改动时保持：

- Hydra 的 `/oauth2/device/*`、`/oauth2/fallbacks/device` 不加 Oathkeeper 规则；设备只调用后端的 `POST /api/oauth2/device/auth` 与 `POST /api/oauth2/token`，lookup / approve / deny 走 cookie_session 规则（`internal/architecture/oathkeeper_oauth2_device_rules_test.go`）
- `/api/oauth2/token` 是令牌端点兼容层：非设备授权许可的请求逐字节转发给 Hydra（`TestTokenShimNonDeviceGrantVerbatim`）；两份发现文档的 `token_endpoint` 与 `device_authorization_endpoint` 由 compose 中的 Hydra 环境变量指向后端（`TestOryDeviceFlowDeploymentContract`）
- Hydra 与 backend 的用户码字符集、长度、TTL 只来自 `.env` 的 `DEVICE_FLOW_USER_CODE_*`，不设 Hydra 的 user_code 熵预设
- 运行时总开关 `oauth2DeviceFlowEnabled` 字段缺失视为关闭，不要改成缺省开启
- 原始用户码、`hdc_…`、`ory_dc_…`、`dfh_…` 不进入 Redis 键名与日志：键名经 `KeyBuilder` 用 `user_system.session_sign_token` 做 HMAC，日志经 `utils/redact` 脱敏
- `/internal/*` 下供自有服务调用的内部路由只在 backend 端口上、不加 Oathkeeper 规则（`TestInternalAPINotRoutedByOathkeeper`）。只有身份服务（Kratos、Hydra、Oathkeeper）调用的内部路由例外：新的一律用 `api.RegisterIdentityRoutes` 注册，只在可选的 `backend.internal_port` 上，经身份入口的中继到达。Kratos 就找回账号与设置变更询问、通知后端的两条（`userpasswordreset`）仍在 backend 端口上，由 Kratos 直接调用：没有它们谁也找回不了账号，所以不能依赖可以不开的端口。这个端口和中继端口都不得发布，路由自己校验调用方（`TestIdentityRoutesOnlyOnTheInternalPort`、`TestInternalPortsAreNotPublished`）。两类路由的说明都只放在私有运维文档中，不写进本仓库的任何文档

## 安全不变量

以下规则源自历次安全审计，**不得回退**：

- **Auth Proxy 身份只信 Oathkeeper 注入的 subject 头，不信客户端头。** auth-proxy 模式下身份必须经 `resolveKratosIdentityWithProfile` 从 `X-Kratos-Identity-Id` 解析；**绝不**把客户端自带的 `X-User-Id` 当权威——若存在必须等于解析结果，否则拒绝。后端**只能**经 Oathkeeper 访问（不要把后端端口发布到公网，绑内网/Tailscale 接口可以）。信任密钥是整个身份伪造边界：用 `crypto/subtle.ConstantTimeCompare` 比较；启动时拒绝占位值或 <16 字符；oathkeeper mutator 必须注入全部信任头（含会话 id）并清除 `X-User-Id`。
- **封禁只影响工具箱，不撤销 OAuth2 授权。** 被封禁的用户仍能登录 Kratos，其 Hydra 令牌也仍然有效，所以每个会话路由和每处令牌校验都必须自己拒绝被封禁的用户：会话路由经 `CheckUserNotBanned`（管理端经 `requireAnyRole`），令牌经 `IntrospectAccessToken` 或 bearer 中间件，OAuth2 回调检查所属用户。`api/banned_user_routes_test.go` 遍历已注册的路由核对。写入前可能等待（等锁、等游戏服务器）的用户端路由，拿到锁以后还要再查一次：用 `usercore.LockUser`，锁不同时在拿到以后调用 `usercore.EnsureNotBanned`。
- **所有密钥常量时间比较。** 共享密钥、token、OTP、验证码一律 `crypto/subtle.ConstantTimeCompare`，禁用 `==`/`!=`。
- **对象级鉴权（防 IDOR）。** 每个 per-user 对象的读写都要 scope 到已认证本人或由数据解析出的属主，绝不信 body/param 里的 id。管理员对目标用户的写入必须过 `admincore.EnsureAdminCanManageTargetUser`，读取（detail/role/activity/system-logs）必须过 `admincore.EnsureAdminCanViewTargetUser`：只有超级管理员能改动管理员的账号，普通管理员能看到其他管理员，看不到超级管理员。`api/route_permissions_test.go` 遍历已注册的路由核对。绕过 Oathkeeper 的 token 网关端点（`/api/private/*`、harukiproxy、社交验证、`/internal/*`）每请求自鉴权，是最高价值攻击面。
- **不可信上传解析。** 上传体用**公开**的 Project Sekai 客户端密钥解密，解出的内容即攻击者可控：解码前校验嵌套深度和解码后的规模，并拒绝依赖库没有解码器的 ext 值（`msgpackcodec.ValidateGenericDecode`，配置 `upload_limits`），按剩余长度封顶分配，按位置数组还原前先计数，大文档按估算内存共享一份预算（`internal/platform/upload/decode_admission.go`）；解出的值不得再指向输入的字节，输入解完就还给缓冲池（升级 MessagePack 库时 `utils/game/sekai` 的 `TestUnpackMsgpackOwns*` 与 `TestUnpackMsgpackRefusesExtValuesWithoutADecoder` 必须通过）；写入游戏数据库前拒绝含 `.`/`$`、NUL 或非法 UTF-8 的字段名（`gamedata.ValidateUploadFieldNames`，MongoDB 退役后仍保留），并按 `gamedata.Limits` 限制单键与整行大小。Go 栈溢出和内存耗尽是 fatal，`recover()` 救不了。请求体在登录检查前就已读入内存，只有接收游戏数据的路由允许大请求体（`internal/bootstrap/fiber.go`）。
- **限流/计数原子化。** attempt 计数与限流用原子 `IncrementWithTTL`，禁用 GetCache 后 SetCache（竞态会绕过上限）。按客户端地址计数时用 `fairslots.AddressName(c.IP())`，IPv6 一个 /64 算一个客户端。短验证码除了每个码的上限，还要有所有用户合计的上限（`internal/platform/mailcode`）。`c.IP()` 只在 `EnableIPValidation` 开启且 `trusted_proxies` 收窄到真实边缘代理时才可信。
- **SSRF。** 对用户提供 URL 的出站请求（webhook 回调）必须在 **dial 时**重新解析并拒绝私网/链路本地 IP、pin 已校验 IP，而不只是事前校验 DNS（防 rebinding）。
- **OAuth2 bearer。** introspection 固定 `access_token` 类型，拒绝已禁用 client 的 token，禁用 client 时要真正吊销其 token/consent（不只改 metadata）。
- **公开响应/枚举。** 公开端点不暴露付费金额、PII、凭据；错误信息或时序不得区分「不存在」与「无权限」。
- **找回账号只认后端发起的。** 登记（flow、identity 与收件邮箱三者一致）是唯一依据，flow 自带的字段不算；查不到、查不了或后端没有回答都算拒绝。`recovery.after.hooks` 里询问后端的一项必须在 `revoke_active_sessions` 之前。recovery flow ID 与验证码同等保密，只出现在发给账号邮箱的邮件里，不进响应、日志、错误信息和 Redis 键名；与账号是否存在有关的操作都在回答之后进行。邮箱从未验证过的账号在登录找回的人之前先移除全部原有登录方式，移除不了就拒绝；已验证的账号保留全部登录方式。
- **引继执行不可重来。** `Execute` 可能已到达游戏时，引继码就可能已作废：发送前必须先把 `code_state=unknown` 写进任务记录并进入停机排空的临界区，之后任何失败都不得声称「引继码仍然有效」（`docs/inherit-jobs.md`）。
- **goroutine 不得裸跑。** recover 只对自己所在的 goroutine 有效，一个漏网的 panic 会结束整个进程，包括进行中的引继；新 goroutine 经 `utils/background` 的 `Guard` 系列或任务组启动。
- **请求的 context 有期限，并在请求结束时取消。** 需要更长时间或自行限时的路由在注册处用 `RequestDeadline` / `NoRequestDeadline` 声明；响应之后继续的工作使用自己的 context，期限已过也要完成的收尾用 `CleanupContext`（`docs/backend-architecture.zh-CN.md` §3「请求期限」）。
- **引继材料只进加密保险库。** 引继 ID、引继密码、游戏登录凭据和新签发的引继码只允许以三种形式存在：请求处理与任务运行期间的内存；`inherit_vault_entries` 中按属主公钥密封的字段（凭据最多保留 7 天，引继码 24 小时，属主可随时销毁，回收器硬删除）；PostgreSQL 不可用时同样密封后暂存的 Redis 记录（7 天 TTL，属主绑定，之后回填）。唯一的例外是任务进行中展示给属主的新引继码：仅用服务端主密钥密封在任务记录里，随任务记录 1 小时过期。它们不进日志、错误信息、system log 元数据、Redis 键名或任何明文存储；每次存入、查看、重新签发、销毁和密钥创建/迁移/重置都写 system log（只含 ID、服务器和打码后的游戏用户 ID）。解开私钥必须每次由属主提供密码或 PIN，用完即清除，不得缓存。主密钥只从文件读取，不得打印。
- **后端按收到的路径原样路由。** Oathkeeper 按请求原样的路径决定谁能访问什么，有些路径它根本没有规则；后端如果把路径改写后再路由，服务的就不是网关放行的那个路径。路径里的 `.`、`..` 段（含 `%2e` 写法）在进入任何路由之前按不存在处理（`internal/bootstrap` 的 `refuseDotSegments`）。Fiber 从 v3.6.0 起会自行解析这些段，升级 Fiber 或 fasthttp 时 `TestPathsWithDotSegmentsReachNoHandler` 必须通过，并重新确认路由前没有别的改写会让请求换到另一个前缀。
- **路由之前被拒绝的请求，回答里只有状态名。** 读不了、太大或没有收完的请求在进入路由之前就结束；Fiber 会把错误的文字写进回答，而 fasthttp 的这类错误会引用它收到的字节，其中有网关加上的请求头。`internal/bootstrap` 的 `answerRefusedRequests` 把这些回答的正文一律换成状态名。哪些请求算读不了，随 fasthttp 的版本变化：升级 Fiber 或 fasthttp 时 `TestRefusedRequestsAreAnsweredWithoutTheirBytes` 必须通过，新版本多拒绝的请求写法要加进这条测试。

## 数据与模型规则

项目使用三个独立的 Ent 数据库：

| 数据库 | Schema 目录 | 生成命令 | 生成产物 |
|--------|------------|---------|---------|
| Toolbox（主库） | `ent/toolbox/schema/` | `go generate ./ent/toolbox` | `utils/database/postgresql/` |
| Bot（HarukiBot NEO） | `ent/bot/schema/` | `go generate ./ent/bot` | `utils/database/neopg/` |
| 身份状态（idp） | `ent/idp/schema/` | `go generate ./ent/idp` | `utils/database/idppg/` |

- Bot 数据库使用独立的 DSN（配置项 `haruki_bot.db_url`），身份状态库也是（`idp.db_url`，可以不配置）
- 不要手改生成文件，除非任务明确要求

## 日志规则

- 优先使用项目 logger helper
- 全局 logger 应遵循当前启动时设置的 log level 和 writer
- 避免在包级提前固化旧日志配置
- 请求 ID 只由后端生成（`api.RequestID`，`newFiberApp` 的第一批中间件），写入响应头 `X-Request-ID`、access log 的 `${requestID}`、system log 的 `request_id` 与上传日志；客户端自带的 `X-Request-ID` 只经 `api.ClientRequestID` 清理截断后记在单独的字段里，不得当作本请求的 ID
- 耗时 500 毫秒以上的数据库语句由 `utils/database/slowlog` 记一行：动词、表名、耗时与是否失败，不含参数、语句文本和错误内容。新的 PostgreSQL 连接池也要接上它（database/sql 用 `Connector`，pgx 用 `Tracer`）
- 诊断监听器（`internal/bootstrap/diagnostics.go`）没有登录检查，只监听 `127.0.0.1`，缺省关闭；`diagnosticsEnabled` 字段缺失视为关闭。它与采样器输出的数据不得含凭据或用户、账号、请求的标识，也不得把 pprof 或 expvar 挂到对外的 Fiber 应用上
- 凭据不进日志：项目 logger、access log（`redact.Writer`）、system log 的 path 与上传审计的错误信息都经 `utils/redact` 脱敏。引继 ID、引继密码、游戏登录凭据与新引继码一律替换为 `<redacted>`；知道确切值的调用方（`InheritSession`）把它们传给 `redact.Text` / `redact.Error`
- 每个 500 响应由中间件 `api.LogInternalErrors` 记一行原因：方法、路由模式、经 `redact.Cause` 脱敏的错误；handler 自己不再记录。决定返回 500 的代码把底层错误交给 `api.ErrorInternal`，返回错误而不直接写响应时用 `api.InternalError`，响应体或状态码另有来源时先调 `api.SetErrorCause`；手里没有 `fiber.Ctx` 的函数用 `%w` 同时包住 `*fiber.Error` 与原因，由 handler 转交，不能原样返回给 Fiber（否则原因会写进响应）。`internal/architecture/internal_error_cause_test.go` 拦截没有原因的 500
- 游戏用户 ID 一般可以出现在日志里（公开数据 URL 本身就带它，上传失败日志把它作为结构化字段）。例外是引继流程：引继解析出的 ID 在 `InheritSession` 返回的错误与 `APIError` 里经 `redact.MaskIDs` / `redact.IDsInError` 换成 `redact.Fingerprint`（进程内随机密钥的 HMAC，只能在同一进程内关联，不可逆），上传审计行另行记录原值
- 引继任务不逐请求写日志：步骤进度只走任务的 WebSocket 事件，每个任务结束时只写一行结构化日志（任务 ID、服务器、上传类型、最后一步、结果与错误码、耗时），不含用户 ID、游戏用户 ID 或任何凭据

## 测试规则

优先跑最小必要验证：

- 触达包测试，例如：
  - `go test ./internal/modules/userauth ./internal/platform/api`
- 涉及 Ory 会话、OAuth2、Auth Proxy 的跨模块改动时：
  - `go test ./...`
- 改登录、会话、OAuth2 或 `external/` 下的 Ory 配置时，跑身份服务的端到端测试（`internal/e2e`，build tag `identity_e2e`）：真实的 PostgreSQL、Redis、Kratos、Hydra、Oathkeeper 与身份入口，加当前代码构建的 backend，没有真实前端和浏览器。步骤见 `docs/ory-suite-usage.zh-CN.md` §11.3，CI 见下文 `Identity end to end`
- 涉及 Ent schema 时：
  - Toolbox: `go generate ./ent/toolbox`
  - Bot: `go generate ./ent/bot`
  - 身份状态: `go generate ./ent/idp`
  - 启动时的 `Schema.Create` 必须带 `keepUnknownSchema`（`internal/bootstrap`，身份状态库在 `internal/platform/idp` 里有自己的一份）：Ent 默认保留不认识的列和索引，但会删除不认识的 CHECK 约束。Bot 库与 Haruki-Cloud 共用，表结构以那边的 `ent/bot/schema` 为准；那边改了已有的列，这里要先同步，否则启动时会被改回去
- 需要真实 PostgreSQL 的测试用 `pgtest.Schema(t, "<DSN 变量名>")`（`utils/database/pgtest`）取得 DSN，不要自己读环境变量再 `t.Skip`：
  - 每个测试得到一个独立的空 schema，结束时删除，所以所有变量可以指向同一个库，各包照常并行；测试里的表名不要写 schema 前缀
  - 本地没有设置变量时跳过；CI 设置了 `HARUKI_TEST_REQUIRE_PG`，缺少变量会直接失败。新增 DSN 变量时，同时加进 `ci.yml` 中 `go` job 的 `env`
  - 本地运行示例：`GAMEDATA_WRITE_TEST_PG='postgres://user:pass@localhost:5432/test?sslmode=disable' go test ./utils/database/gamedata`
- 真实 Hydra 的设备授权测试（`internal/modules/oauth2/hydra_device_live_test.go`，build tag `hydra_live`）不在 `go test ./...` 里，需要真实 Hydra：本地步骤见 `docs/ory-suite-usage.zh-CN.md` §11.3，CI 见下文 `Device flow live`
- 改 `external/identity-ingress/` 时跑身份入口测试（`internal/architecture/identity_ingress_live_test.go`，build tag `ingress_live`），需要真实 Caddy：步骤见 `external/identity-ingress/README.md`，CI 见下文 `Identity ingress`

Ory 相关改动尤其建议关注：

- `internal/platform/api/session_handler*_test.go`
- `internal/platform/oauth2/*_test.go`
- 对应业务模块的 route / managed identity 测试
- `internal/architecture/` 中的 Oathkeeper 规则与 Ory 部署契约测试（改 `access-rules.yml`、`docker-compose.yml`、`hydra.yml`、`.env.example` 时）
- `TestIntegrationDocGoSampleMatchesLiveTest`：`docs/oauth2-integration.zh-CN.md` §4A.8 Go 示例里的 `deviceLogin`、`authorizedAccountName`、`retryAfter`、`sleepContext`（连同注释）必须与 `internal/modules/oauth2/hydra_device_live_test.go` 中的同名函数逐字一致，改一处就要改另一处
- 设备授权或 `ORY_VERSION` 的改动：在待部署的 commit 上手动触发 `Device flow live`（见下文 GitHub Actions）
- 找回账号、邮箱验证、`external/kratos/` 或 `ORY_VERSION` 的改动：用真实 Kratos 跑 `internal/modules/userpasswordreset` 的 live 测试（build tag `kratos_live`，不在 `go test ./...` 里，不需要 Docker，命令见 `recovery_live_test.go` 开头）。Kratos 在签发会话之前询问后端是它的内部行为，升级后必须重新确认

## 文档规则

如果改动以下内容，应同步更新文档：

- Ory 架构
- 浏览器认证行为
- OAuth2 行为
- 受保护 API 接入方式
- Auth Proxy header 约定
- OAuth2 客户端对接
- Webhook 对接
- 新增或移除公开/受保护端点

具体落点：

- Ory 行为、认证流程、OAuth2 流程、Auth Proxy header 约定 → `docs/ory-suite-usage.zh-CN.md`（设备授权：架构 §10.5、配置与开关 §10.6、仓库内的部署配置 §11.3）
- OAuth2 客户端对接 → `docs/oauth2-integration.zh-CN.md`（一份文档覆盖公开客户端、保密客户端、设备授权 §4A 与 OAuth2 Webhook）；只做 OIDC 登录的 RP 能看到的变化（Discovery、端点、登出）另同步 `docs/oidc-provider.zh-CN.md`
- Webhook 行为 → `docs/oauth2-integration.zh-CN.md` §8
- 架构、依赖方向、模块边界 → `docs/backend-architecture.zh-CN.md`；JSON / MessagePack 编解码约定 → `docs/json-conventions.zh-CN.md`、`docs/msgpack-codec.zh-CN.md`
- 生产部署与上线步骤、监控告警、回滚、密钥轮换、数据库手工迁移、内部接口，以及站内前端契约（游戏账号数据授权、上传读写授权页面）、爱发电赞助、上传维护、MYSEKAI 复原、iOS 模块、游戏数据加密配置等运维资料 → 私有运维文档（不在本仓库；需要时向维护者索取）
- 新增或移除公开/受保护端点 → `external/oathkeeper/access-rules.yml`；auth-proxy header 约定同时在 `external/oathkeeper/oathkeeper.yml`（header mutator）

文档维护约定：

- 关于本项目自身系统的文档只在工作未完成时保留：落地后删除，代码无法表达的内容改为写在相关代码旁的注释里，历史留在 git。给外部集成方的文档始终保留。
- `docs/` 与本仓库其他 Markdown 都是公开的：不写 tailnet / 私网 IP、内部主机名、生产文件路径、生产容器或 compose 项目名、密钥及其存放位置、内部接口（`/internal/*`）及其访问方式、运维手册。集成方必须使用的公开域名（issuer、公开 API 基址）可以写。这类内容写进私有运维文档，公开文档只能说「运维资料另行维护」，不得链接私有仓库或路径。
- `docs/` 内的链接一律用仓库相对路径（`oauth2-integration.zh-CN.md`、`../internal/...`），不要提交本机绝对路径。
- 修改代理规则时先改本文件；`.github/copilot-instructions.md` 只是摘要，涉及其中条目时同步更新，`CLAUDE.md` 保持只指向本文件。

当前文档：

- `docs/README.md` — 文档索引，按读者分组；新增文档在这里登记
- `docs/ory-suite-usage.zh-CN.md` — Ory 总体说明（含设备授权架构 §10.5、配置与开关 §10.6、部署配置 §11.3）
- `docs/oauth2-integration.zh-CN.md` — OAuth2 / OIDC 接入(公开 + 保密客户端 + 设备授权 §4A + Webhook)
- `docs/oidc-provider.zh-CN.md` — 只做 OIDC 登录的外部 RP 接入（令牌端点地址变化见 §1）
- `docs/harukiproxy-v3-client-integration.zh-CN.md` — HarukiProxy v3 客户端对接（OAuth2 上传）
- `docs/backend-architecture.zh-CN.md`、`docs/json-conventions.zh-CN.md`、`docs/msgpack-codec.zh-CN.md` — 贡献者的代码约定
- `docs/inherit-jobs.md` — 引继任务与引继码保险库的前后端接口契约（前端上线后删除）
- `external/oathkeeper/access-rules.yml` — Oathkeeper 访问规则
- `external/oathkeeper/oathkeeper.yml` — Oathkeeper auth-proxy header mutator 约定
- `external/identity-ingress/README.md` — 身份入口的规则、环境变量、启用与回滚步骤、重新加载与测试

## 提交前检查清单

提交前至少确认：

- 代码放在正确层级
- 没有把 Ory 逻辑分散到重复 helper
- 没有重新引入旧本地浏览器认证流程
- `auth_proxy_session_header` 相关行为仍然成立
- Hydra subject 兼容逻辑未被破坏
- 未回退「安全不变量」（鉴权 scope、常量时间比较、不可信上传校验、原子限流、SSRF、客户端头信任等）
- 测试已覆盖触达变更
- 若改动了 Ory 行为，文档已同步

## Git commits

All commit subjects must follow:

```text
[Type] Short description starting with capital letter
```

Allowed types:

| Type      | Usage                                                 |
|-----------|-------------------------------------------------------|
| `[Feat]`  | New feature or capability                             |
| `[Fix]`   | Bug fix                                               |
| `[Chore]` | Maintenance, refactoring, dependency or build changes |
| `[Docs]`  | Documentation-only changes                            |

Rules:

- Description starts with a capital letter.
- Use imperative mood: `Add ...`, not `Added ...`.
- No trailing period.
- Keep the subject at or below roughly 70 characters.
- **Agent attribution uses the standard Git `Co-authored-by:` trailer in the commit body, not a free-form `Agent:` line.** This makes GitHub render the co-author avatar on the commit page. The trailer must be on its own line, separated from the subject by a blank line, in the form `Co-authored-by: <Display Name> <email>`. Suggested values per agent:
  - Claude: `Co-authored-by: Claude Opus 5.5 <noreply@anthropic.com>` (substitute the actual model, e.g. `Claude Opus 4.8`, `Claude Sonnet 4.6`)
  - Codex: `Co-authored-by: Codex <noreply@openai.com>`
  - Copilot: `Co-authored-by: Copilot <223556219+Copilot@users.noreply.github.com>`

Examples from this repo's history:

```text
[Feat] Add owned game account data endpoint
[Fix] Keep birthday fixture drops
[Chore] Go mod tidy
[Docs] Update project docs with credential reset and missing doc references
```

## GitHub Actions workflows

CI reuses the shared templates in
[`seiunx-dev/ci-templates`](https://github.com/seiunx-dev/ci-templates), pinned to the commit of
a release.
The files in `.github/workflows` are thin callers:

- `ci.yml` (`CI`) runs on `main` pushes, pull requests targeting `main`, and manual
  dispatch:
  - `Go` (`go-ci` template, jobs `Lint` and `Test`): `gofmt`, `go mod tidy -diff`,
    `go build` / `go vet` (`-mod=readonly`), `go tool staticcheck` (the `tool` directive in
    `go.mod`), `govulncheck`, then the tests **once**: `go test -race -count=1 ./...` with
    coverage and a PostgreSQL 18 service container for the tests that need one. Go caches are
    written only from `main`.
  - `Sonar` scans that coverage (skipped green on Dependabot/fork PRs); `SONAR_TOKEN` is
    only passed to the scan.
  - `Docker` does not wait for the tests. PRs build only, and only when Go sources, `data/`,
    `external/`, `go.mod`/`go.sum`, the Dockerfile, `.dockerignore`, the example config or
    the workflows change (`pr-paths` in `ci.yml`). On
    `main` it runs in parallel with the tests and pushes the immutable
    `ghcr.io/team-haruki/haruki-toolbox-backend:sha-<full sha>` and `:sha-<7 chars>` as
    soon as the build finishes. The `Docker tags` job (`docker-retag.yml`, after `CI OK`)
    then moves `:main` to that digest without rebuilding, so `:main` only follows commits
    whose `CI OK` passed. Main images carry `VERSION=main-<sha7>`, `GIT_SHA` and
    `BUILD_DATE` = the commit time. Images are `linux/amd64` only. The registry
    `:buildcache` keeps the module download layer.
  - `Workflow lint` runs the `actionlint` template on the workflow files.
  - The aggregate job **`CI OK`** (needs `Go`, `Sonar`, `Docker`, `Workflow lint`) is the
    single status that sums up CI. `main` has no branch protection or rulesets, so GitHub
    does not block a merge on it: confirm it is green before merging. It is enforced only
    downstream, by `release-gate` on tags and by the `Docker tags` job that moves `:main`.
- `release.yml` (`Release`): bump `Version` in `version/version.go` in a PR (9.0.0 is in
  the rc phase: `v9.0.0-rcN`, the current one is in `version/version.go`) → merge and wait
  for `CI OK` on `main` → push the same tag (e.g. `v9.0.0-rc6`). `release-gate` (`version-source: go`) refuses a tag
  that differs from `version/version.go` and waits for `CI OK` on the tagged commit; then
  `go-release` builds `HarukiToolboxBackend-linux-amd64.tar.gz` and
  `HarukiToolboxBackend-linux-arm64.tar.gz` (binary, `data/` and
  `haruki-toolbox-configs.example.yaml` at the archive root; CGO off, `-trimpath`,
  `Version=<tag>`, `Commit=<sha>`, `BuildDate=<commit time>`); the image is **built** (not
  promoted from `main`, because the version is compiled in) with `VERSION=<tag>` and tagged
  `:<version>` (e.g. `:9.0.0-rc6`, which production pulls; stable tags also get
  `:<major>.<minor>` and, for the highest one, `:latest`); and the GitHub Release is
  published with `SHA256SUMS-<tag>.txt` (`-rc` tags as pre-releases that never become
  "latest"). Manual dispatch is a dry run: it builds the binaries with the version from
  `version/version.go` and publishes nothing, also when started on a tag.
- `identity-e2e.yml` (`Identity end to end`) runs on pull requests that touch sign-in, sessions,
  OAuth2 or their deployment files, and by manual dispatch; it is not part of `CI OK`. A custom
  job (the `go-ci` template cannot start the Ory services) runs `external/e2e/stack.sh`, which
  starts `docker-compose.yml` with the override next to the script, and then the
  `identity_e2e`-tagged tests in `internal/e2e`: once with the default settings, once with
  `OAUTH2_ENFORCE_FRESH_LOGIN` and `OAUTH2_REMEMBER_LOGIN_SESSION` on and
  `IDENTITY_INGRESS_ORIGIN_CHECK=enforce`, and once with `OAUTH2_LOGIN_TRANSACTIONS`,
  `OAUTH2_REMEMBER_LOGIN_SESSION` and `OAUTH2_LINKED_LOGOUT` on. A service that becomes part
  of the identity path must be added to `depends_on` in the override or, like the ingress, to
  the `up` in the script.
- `device-flow-live.yml` (`Device flow live`) is manual dispatch only and not part of
  `CI OK`: a custom matrix job (the `go-ci` template cannot start Hydra) that brings up
  `external/hydra/it/docker-compose.device-it.yml` with Hydra `v26.2.0` (`ORY_VERSION` in
  `.env.example`) and `v25.4.0` (the release before it) and runs the `hydra_live`-tagged
  OAuth2 device-flow test against each. Run it on the commit to deploy and before changing
  `ORY_VERSION`; the local recipe is in `docs/ory-suite-usage.zh-CN.md` §11.3.
- `identity-ingress.yml` (`Identity ingress`) runs on pull requests that touch
  `external/identity-ingress/`, its test or the workflow, and is not part of `CI OK`: a custom
  job (the `go-ci` template has no build tags and no Caddy) that downloads the pinned Caddy
  release, checks its SHA-512 and runs the `ingress_live`-tagged test. Change the version and
  the checksum together with the image in `docker-compose.yml`.
- Dockerfile: modules are downloaded in their own layer; `VERSION`, `GIT_SHA` and
  `BUILD_DATE` are declared right before `go build` (and after the runtime stage's `RUN`),
  so their per-commit values no longer invalidate the earlier layers; the builder
  cross-compiles for `TARGETOS`/`TARGETARCH`, so adding `linux/arm64` only needs the
  `platforms` input in `ci.yml` and `release.yml`.

Workflow maintenance rules:

- Use the shared templates first. Add custom jobs or steps only when a template
  genuinely cannot meet the project's needs, keep them in the thin caller files, and
  add a comment explaining why.
- Template bugs and missing features are fixed upstream in `seiunx-dev/ci-templates`
  (new `v1.x.y` tag), not worked around here; the pins then have to move to it.
- Keep top-level `permissions: contents: read`; grant `packages: write` / `contents: write`
  only on the job that needs it.
- Every action and every template is pinned to a full commit SHA with a `# vX.Y.Z` comment
  (`TestWorkflowsPinWhatTheyUse`), all templates to the same one; Dependabot (`github-actions`)
  updates both. A tag can be moved, and these jobs hold secrets and write permissions. The
  `release-gate` template itself still calls two actions of its repository at `@v1`, with read
  permissions only. Do not suppress `githubactions:S7637` in `sonar-project.properties`.
- CI uses the Go version in `go.mod` exactly (`GOTOOLCHAIN=local`); keep the Dockerfile's
  `golang` image on the same version.

## Release notes

Release notes follow the org standard
[RELEASE_NOTES.md](https://github.com/seiunx-dev/ci-templates/blob/main/RELEASE_NOTES.md)
and are written in English.

- The release title is the tag only (e.g. `v9.0.0-rc6`), with no prefix.
- Tags with an `-alpha`, `-beta` or `-rc` suffix are pre-releases; every other tag is a
  regular release, and every tag gets a release.
- Omit empty sections, and end every item with its PR number `(#123)` (the short commit
  SHA when there is no PR).
- `Release` publishes auto-generated notes; once it has published, rewrite them to the
  standard with `gh release edit <tag> --notes-file <file>`.
