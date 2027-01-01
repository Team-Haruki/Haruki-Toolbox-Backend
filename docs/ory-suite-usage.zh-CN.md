# Haruki Toolbox Backend 中 Ory 套件的使用说明

本文档说明当前项目如何使用 Ory Kratos、Ory Hydra 与 Ory Oathkeeper，以及这些组件在代码中的职责边界、配置入口、请求路径、数据映射关系与注意事项。

## 1. 总体架构

当前项目把 Ory 套件拆成三层职责：

- `Kratos`：负责浏览器身份、自助认证流程、邮箱验证、找回密码、设置流、浏览器 session
- `Oathkeeper`：负责浏览器受保护 API 的反向代理与会话鉴权，把可信 header 注入给后端
- `Hydra`：负责 OAuth2 / OIDC 客户端、授权码流程、设备授权的底层机制、token / revoke / consent / login challenge
- 身份入口：Kratos public 与 Oathkeeper 前面的反向代理，不属于 Ory，除来源检查外原样转发（§11.4）
- `Backend`：负责本地业务数据、用户映射、管理员能力、OAuth2 兼容入口（含设备授权的端点、令牌端点兼容层与服务端代驱链，§10.5）、Kratos/Hydra 与业务数据库之间的桥接

代码入口：

- 启动装配：`internal/bootstrap/run.go`
- 路由总装配：`api/route.go`
- Kratos / Auth Proxy 会话处理：`internal/platform/api/session_handler.go`（`VerifySessionToken` 在 `session_verify.go`，Auth Proxy 解析在 `session_auth_proxy.go`）
- Hydra 路由兼容层：`internal/modules/oauth2/hydra_routes.go`
- Hydra token introspection：`internal/platform/oauth2/middleware.go`

## 2. 项目为什么要用 Ory

项目没有把“用户表 + 本地密码校验 + 本地 OAuth2 授权服务器”继续全部放在后端内部，而是把身份与 OAuth2 能力拆给 Ory，原因大致可以总结为：

- 浏览器登录、注册、找回密码、验证、设置这些标准身份流程由 Kratos 接管
- OAuth2 / OIDC 客户端与 token 生命周期由 Hydra 接管
- 浏览器访问受保护 API 时，不要求前端自己管理一套后端 session，而是让 Oathkeeper 对 Kratos session 做检查
- 后端只保留“本地业务用户模型”和 “Kratos identity / Hydra subject” 的映射关系

这使得项目能够把：

- 身份认证
- 浏览器会话
- OAuth2 授权
- 业务数据

拆成边界更清晰的几个层次。

## 3. 三个 Ory 组件分别承担什么职责

### 3.1 Kratos

Kratos 在当前项目里承担这些职责：

- 浏览器身份提供者
- 邮箱密码认证
- 浏览器 session
- recovery / verification / settings self-service flow
- identity 的 traits / verifiable addresses

项目在配置层面强制把浏览器身份提供者固定为 `kratos`。相关字段在：

- `config/types.go`（字段定义；默认值在 `config/defaults.go`，环境变量覆盖在 `config/env.go`）
- `user_system.auth_provider`
- `user_system.kratos_public_url`
- `user_system.kratos_admin_url`
- `user_system.kratos_session_header`
- `user_system.kratos_session_cookie`

启动时会做强校验，见 `internal/bootstrap/validate.go` 的 `validateUserSystemConfig`（由 `internal/bootstrap/run.go` 的 `Build` 调用）：

- `user_system.kratos_public_url` 不能为空
- `user_system.kratos_admin_url` 不能为空

### 3.2 Oathkeeper

Oathkeeper 在当前项目里不是 OAuth2 server，也不是用户数据库，它的职责是：

- 作为浏览器受保护 API 的网关
- 用 Kratos `/sessions/whoami` 检查浏览器 session
- 把可信身份头转发给 backend
- 让 backend 在 `auth_proxy_enabled=true` 时信任这些 header

对 backend 而言，Oathkeeper 产出的 header 不是“可选优化”，而是部署契约的一部分。

尤其要注意：

- `auth_proxy_trusted_header`
- `auth_proxy_trusted_value`
- `auth_proxy_subject_header`
- `auth_proxy_session_header`

其中 `auth_proxy_session_header` 现在是强制项，原因是后台某些敏感操作不只需要知道“是谁”，还需要知道“是哪个浏览器会话完成了重认证”。

更换代理密钥时，可以用 `auth_proxy_previous_trusted_value` 暂时保留旧值：backend 同时接受两个值，Oathkeeper 与 backend 不必在同一时刻切换。对应的环境变量是 `AUTH_PROXY_PREVIOUS_TRUSTED_VALUE` 或 `OATHKEEPER_PREVIOUS_SHARED_SECRET`（仓库自带的 compose 从 `.env` 传入后者），非空时覆盖 YAML 中的值，为空时 YAML 中的值仍然生效。设置期间每次启动都会记录一条警告，更换完成后两处都必须清空，否则旧值仍能冒充任何用户。

### 3.3 Hydra

Hydra 在当前项目里负责：

- OAuth2 / OIDC 客户端管理
- authorize / token / revoke / consent / login challenge
- 管理端 OAuth 客户端 CRUD
- access token introspection
- 设备授权（RFC 8628）的底层机制：签发设备码与用户码、保存设备码行、兑换令牌。Hydra 的设备端点只由后端调用

后端不是另起一套 OAuth2 server，而是提供一层兼容 / 编排逻辑，把业务用户状态和 Hydra 的授权流程拼接起来。

设备授权是这种编排最重的一处：Hydra v26.2.0 的设备流程不限流、不保证单次批准、不把拒绝和过期告诉设备、也不清理过期的设备码行，所以 Hydra 自己的 `/oauth2/device/auth`、`/oauth2/device/verify`、`/oauth2/fallbacks/device` 不经 Oathkeeper 对外（公网 404）。设备调用后端的 `POST /api/oauth2/device/auth` 并轮询令牌端点兼容层 `POST /api/oauth2/token`；用户在前端 `/device` 页输入用户码，后端在 approve 请求内代替浏览器走完 Hydra 的 verify → login → consent 链。两份发现文档（`/.well-known/openid-configuration` 与 `/.well-known/oauth-authorization-server`）的 `device_authorization_endpoint` 和 `token_endpoint` 都由 Hydra 环境变量覆盖为后端地址（§11.3）。过期设备码行由 compose 中的 `hydra-device-janitor` 每小时分批删除。设备流程的端点见 §10.1，架构见 §10.5，配置与开关见 §10.6。

相关入口：

- `internal/modules/oauth2/hydra_routes.go`
- `internal/modules/adminoauth/hydra_client_handlers.go`、`hydra_revoke_handlers.go`
- `internal/platform/oauth2/middleware.go`
- `internal/platform/oauth2/provider.go`

## 4. Backend 如何装配 Ory

启动流程在 `internal/bootstrap/run.go` 中完成。

关键步骤：

1. 加载配置并校验 Ory 必需项
2. 初始化 PostgreSQL（业务库与游戏数据库）、Redis
3. 创建 `SessionHandler`
4. 调用 `ConfigureIdentityProvider(...)` 注入 Kratos 配置
5. 调用 `ConfigureAuthProxy(...)` 注入 Oathkeeper/Auth Proxy 配置
6. 调用 `ConfigureAuthProxySessionHeader(...)` 设置代理会话头
7. 调用 `ConfigureTrustedBrowserOrigins(...)` 设置可以用浏览器会话改状态的页面来源（见 §6.3）

这意味着：

- Kratos 模式
- Auth Proxy 模式
- 后端本地用户映射

并不是散落在各模块自己解析，而是集中由 `SessionHandler` 协调。

## 5. 本地用户与 Kratos identity 的关系

项目没有直接把全部业务都建立在 Kratos identity 上，而是保留了本地业务用户表 `users`，再通过 `users.kratos_identity_id` 做映射。

常见关系：

- 本地业务用户主键：`users.id`
- Kratos 身份主键：`users.kratos_identity_id`
- Hydra subject：优先使用 `kratos_identity_id`，兼容旧 `users.id`

这一层映射很关键，因为项目里大量业务表、权限、日志、管理员能力仍然围绕本地 `users.id` 展开。

对于已关联的 identity，SessionHandler 在同一请求内复用映射查询返回的 ID、名称、邮箱和 identity ID，供资料同步比较使用，避免重复读取。新建、按邮箱关联和自定义 resolver 分支仍重新读取资料。这不缓存会话、角色或权限；每次请求继续执行原有的身份和对象范围校验。

会话只会把已验证的地址同步到 `users.email`（管理员直接设置的地址除外）。用户在 Kratos 改邮箱后，确认新地址之前这一列保留原地址，通知邮件和 OAuth2 的 `email` 也仍用原地址；`GET /api/user/me` 的 `emailInfo` 则始终描述会话中的地址，即新地址和 `verified: false`。原地址此时在 Kratos 中已经可以被别人使用：别人验证了它，后端就向 Kratos 查证原持有账号，把那一行改成它自己当前的已验证地址，让出该邮箱。它的新地址还没有验证时，这一列改存占位值 `<用户 ID>@unconfirmed.invalid`（`platformIdentity.UnconfirmedEmail`）：不会往那里发信，OAuth2 不下发 `email`，管理端会看到这个占位值；验证新地址后的下一次请求会写回真实地址。

因此当前架构不是“完全无本地用户表”，而是：

- 认证在 Ory
- 业务主体仍然在本地 PostgreSQL

## 6. 浏览器登录态在项目里的验证方式

### 6.1 统一入口：SessionHandler.VerifySessionToken

绝大多数用户受保护接口都使用：

- `apiHelper.SessionHandler.VerifySessionToken`

这个中间件会优先尝试 Auth Proxy，再回退到 Kratos token / cookie 验证。

行为大致分两种：

#### 模式 A：Auth Proxy 模式

如果 `auth_proxy_enabled=true`，后端会信任来自 Oathkeeper 的 header：

- `X-Auth-Proxy-Secret`
- `X-Kratos-Identity-Id`
- `X-User-Name`
- `X-User-Email`
- `X-User-Email-Verified`
- `X-User-Id`
- `X-Auth-Proxy-Session-Id`

其中：

- `X-Kratos-Identity-Id` 用于定位 Kratos identity
- `X-Auth-Proxy-Session-Id` 用于管理员敏感操作的“会话级重认证标记”

管理员角色变更、代重置密码、更改用户邮箱、删除或恢复用户、写入或转移用户的游戏账号绑定和社交账号、重新生成用户的 iOS 上传码、代撤销用户 OAuth 授权、创建、修改、停用、删除或恢复 OAuth 客户端、轮换其密钥、写入 OAuth 客户端的 webhook、修改运行配置和公开 API 字段前，需先在当前会话完成管理员重认证。封禁、解封、强制下线、风控规则、撤销客户端的全部授权和清除上传码不需要。完整清单在 `api/route_permissions_test.go`。更改邮箱后，原邮箱会收到一封通知邮件。

目标账号是管理员时，这些操作连同封禁、解封和强制下线只有超级管理员能做，见 `docs/backend-architecture.zh-CN.md` 的管理员角色层级。

Toolbox 和 Event Tracker 的受保护路由使用独立的代理凭据。运维资料另行维护。

管理端写请求必须带有与 `user_system.frontend_url` 同源的 `Origin`。代重置密码时，若提交密码则使用 `application/json`。代撤销单个客户端授权时传入 `clientId`，撤销该用户全部 OAuth 授权时显式提交 JSON `{"revokeAll":true}`。

Kratos 的会话校验要求达到身份已配置的最高认证等级。已启用第二因素的用户需要完成第二因素才能访问浏览器受保护 API。

管理员路由另行要求会话达到 AAL2。管理员须先注册第二因素；没有第二因素的账号不能被提升为管理员或超级管理员（409 `target user has no second factor`，批量接口的单项代码为 `no_second_factor`）；Oathkeeper 从已验证会话写入 `X-Auth-Proxy-Session-Aal`，直接 Kratos 模式使用同一会话响应中的认证等级。

#### 模式 B：直接 Kratos 模式

如果不是 Auth Proxy 模式，`VerifySessionToken` 会尝试从以下来源解析 Kratos session：

- `Authorization: Bearer ...`
- `X-Session-Token`
- `Cookie: ory_kratos_session=...`

然后调用 Kratos whoami / session 相关逻辑，再映射回本地用户。

#### 还没有工具箱账号的身份

邮箱验证之前没有工具箱账号，`VerifySessionToken` 对这样的会话返回 401。验证邮箱的两个接口（§8.4）因此使用 `VerifySessionIdentity`：来源检查、代理凭据和 Kratos 会话的要求都相同，但只写入 `identityID`，不查找、不关联也不新建账号，处理函数得不到用户和角色。它后面要接 `usercore.CheckIdentityNotBanned`。需要用户的接口不要使用它。

### 6.2 为什么 `auth_proxy_session_header` 很重要

项目中有一类管理员敏感操作，要求不是“这个用户身份曾经登录过”就够，而是要验证：

- 当前这个代理会话是否真正完成过最近一次重认证

因此不能只依赖：

- `user_id`
- `kratos_identity_id`

必须额外使用代理 session id。

这也是为什么：

- 启动时会强校验 `user_system.auth_proxy_session_header`
- Oathkeeper 需要把会话 `id` 注入 header

### 6.3 改状态的请求须来自受信任页面

Kratos 会话 cookie 是 `SameSite=Lax`，挡不住同一注册域名下的其他子域。`VerifySessionToken` 因此在
`GET`、`HEAD`、`OPTIONS` 之外的请求上先检查来源，再解析会话；WebSocket 升级虽是 `GET`，也按同样规则检查来源：

- 带 `Origin` 时必须恰好一个，且属于 `user_system.frontend_url`、`user_system.trusted_browser_origins`
  或启用中的 `oauth2.device_flow.allowed_origins`，否则 403 `untrusted request origin`；都未配置时只认前端自己
- 没有 `Origin` 时放行：浏览器发这类请求必带 `Origin`，缺少它的是其他客户端
- 请求体为 `application/x-www-form-urlencoded`、`multipart/form-data` 或 `text/plain` 时 415：
  这三种是跨站页面不经预检就能发出的类型，没有浏览器会话接口需要它们。手动上传
  `POST /api/manual/:server/:user_id/:data_type/upload` 读取原始请求体，同样受此限制：带会话 cookie 的脚本
  须写明 `Content-Type: application/octet-stream`（`curl --data-binary` 默认发送的是表单类型，会得到 415）

Auth Proxy 模式下所有请求都检查；直接 Kratos 模式下只检查由 cookie 携带会话的请求，
`Authorization: Bearer` 与 `X-Session-Token` 客户端不受影响。OAuth2 中由登录用户操作的端点
（登录、同意与设备授权的决定）同样经过它；令牌、设备码申请、撤销和登出端点，以及公开 API、iOS、
爱发电回调与内部接口不经过 `VerifySessionToken`，不受影响；例外是打开联动登出后的接受登出（§10.2.3），
它自己做同样的检查。设备授权的 lookup / approve / deny 先按自己的规则检查，这两种拒绝因此带 `updatedData.code`（见 §10.5.5）。

`trusted_browser_origins`（环境变量 `TRUSTED_BROWSER_ORIGINS`，CSV）写成 `scheme://host[:port]`，
不带路径，格式不对时 backend 拒绝启动。Oathkeeper 的 CORS 列表里如有需要用浏览器会话写数据的来源，
须同时列在这里；管理端写请求仍只接受 `frontend_url`。

## 7. 浏览器登录、注册、找回密码、改密为什么大量返回 410

这些流程由前端直接走 Kratos self-service flow，后端没有自己的实现；只有找回账号由后端的
`POST /api/user/reset-password/send` 发起（见 §8.3），邮箱也可以由后端验证（见 §8.4）。旧入口只为仍在调用它们的客户端保留，
无论配置如何都返回 `410 Gone` 和统一提示
`browser identity is managed by Ory Kratos; use Kratos self-service flows instead`：

- `POST /api/user/login`
- `POST /api/user/register`
- `POST /api/user/reset-password`
- `PUT /api/user/:toolbox_user_id/change-password`

处理函数是 `internal/modules/userauth/managed_identity.go` 的 `LegacyAuthDisabledHandler`，
由 `userauth`、`userpasswordreset`、`userprofile` 三个模块各自注册。

没有配置可以恢复本地登录：`user_system.auth_provider` 设为 `kratos` 以外的值，或缺少
`user_system.kratos_public_url`、`user_system.kratos_admin_url` 时，后端拒绝启动
（`internal/bootstrap/validate.go` 的 `validateUserSystemConfig`）。

## 8. Kratos 在项目里的具体使用方式

### 8.1 从 Kratos 身份到本地用户

用户在 Kratos 登录或注册后，后端在第一个带会话的请求里把 Kratos identity 解析成本地用户
（`SessionHandler.resolveKratosIdentityWithProfile`）：

- `users.kratos_identity_id` 已关联时直接使用
- 未关联、邮箱已验证、没有同邮箱的账号时，按 `kratos_auto_provision_user`（默认开）新建账号
- 未关联、邮箱已验证、同邮箱的旧账号还没有关联任何身份时，看 `kratos_auto_link_by_email`：
  - 关（默认，不写也是关）：不关联也不新建，每个需要会话的请求都返回 403 `an account with this email address exists but is not linked to this sign-in, please contact an administrator`
  - 开：把旧账号关联到这个身份
- 同邮箱的旧账号已关联另一个身份时不关联也不新建，返回 401
- 邮箱未验证时不关联也不新建，返回 401，也不说明邮箱是否已有账号

### 8.2 后端自己调用 Kratos 的地方

除了用 `whoami` 验证会话（§6），主要有：

- 校验密码（`VerifyKratosPasswordByIdentityID`）：管理员二次确认和引继码保险库。后端走一次 native 登录流程，随后撤销这次登录产生的临时会话
- 管理员重置用户密码、修改用户邮箱。重置后只有新密码能登录，原来没有密码的用户也会得到这个密码；通行密钥、第二因素和已关联的登录方式不变；修改邮箱的响应用 `remainingSignInMethods` 列出仍然有效的登录方式（查不到时不返回）。处理被盗账号时先重置密码，再改邮箱：改后的地址未经验证，原主人用它找回账号时，原有登录方式会全部移除
  - Kratos 的设置请求结束时会写回它开始时读到的整个身份。所以后端写完新密码或新邮箱、结束会话之后继续查看，被这样改回去就再写一次，直到连续 3 秒没有变化（`KratosChange.Keep`）。每次查看都再结束一次会话，因为改动之前已经开始的登录会在之后才建立会话。回答因此至少要 3 秒，最多约 10 秒
  - 不能确认改动保持住时，回答仍是 200（临时密码照常返回），带 `changeUnconfirmed: true`，审计日志记为失败，`reason` 是 `change_unconfirmed`。管理员应检查结果，或再做一次
  - 新邮箱与另一次更改恰好同时保存时，Kratos 可能把原邮箱留作第二个登录名，它的接口也去不掉（v25.4.0 和 v26.2.0 都是这样）。后端看到第二个登录名就按不能确认处理。这时再做一次没有用，要在 Kratos 的数据库里删掉多出来的那一条
- 改一个身份的请求（密码、邮箱、移除登录方式、邮箱标记）遇到 409 时最多试 5 次：两次更改同时保存时，Kratos 让其中一次以 409 失败，什么都不写
- 撤销会话（`RevokeKratosSessionsByIdentityID`，封禁用 `RevokeKratosSessionsAfterBan`）：封禁、强制下线、管理员重置密码、管理员改邮箱，以及找回邮箱从未验证过的账号（§8.3）。打开联动登出后，除封禁以外也结束其他应用里的登录（§10.2.3）。浏览器会话只存在于 Kratos。身份存在但没有会话也算成功；Kratos 对两种情况都回答 404，所以后端会再查一次身份。强制下线没有成功时返回 503；封禁仍然有效，响应里是 `clearedSessions: false`。两者都在审计日志里记为失败
- 删除登录身份（`DeleteKratosIdentity`）：永久删除账号

### 8.3 找回账号

找回账号由后端发起，在 Kratos 的 recovery 页面完成（`internal/modules/userpasswordreset`）：

1. 找回页面调用 `POST /api/user/reset-password/send`，提交 `email` 与 Turnstile 的 `challengeToken`。
2. 后端立即回答。之后才查找账号：有账号时经 Kratos admin API 创建 recovery flow 和验证码，发出一封同时带链接和验证码的邮件；没有账号时什么也不发。
3. 用户打开邮件里的链接，输入验证码，随后在 settings 页面设置新密码。

要保持的规则：

- Kratos 只完成后端发起的找回。验证码正确之后、签发会话之前，Kratos 先询问后端（`selfservice.flows.recovery.after.hooks` 的第一项）；其他来源的验证码一律拒绝，不签发会话，也不影响该账号已有的会话，后端改为发送上述邮件。后端没有回答时同样拒绝。
- 拒绝必须用 400 或以上的状态码。除了 204，Kratos 还会把 201、304 和带 JSON 的 200 当作同意，不看 JSON 的内容，所以 Kratos 与后端之间不能有会改写状态码的代理。更新 Kratos 或它的配置之后，要确认由 Kratos 自己发出的验证码仍被拒绝；只看有没有报错不够。
- 验证码必须从受信任的页面提交。后端发起的 recovery flow 不属于任何浏览器，Kratos 不检查它是从哪里提交的，所以由后端检查：带 `Origin` 时必须是 §6.3 列出的来源之一，否则拒绝；没有 `Origin` 的不是浏览器，放行。`Origin` 由 `external/kratos/recovery.jsonnet` 传给后端，部署时要一起更新这个文件，否则这项检查不起作用。Kratos `serve.public.cors.allowed_origins` 里能打开找回页面的来源，都要在后端受信任。
- 由 Kratos 管理接口直接生成的验证码不是后端发起的，会被拒绝。帮助用户时使用管理端的代重置密码，或让用户重新发起找回。
- recovery flow 的 ID 与验证码同等保密：只出现在邮件里，不进入任何响应、日志或 Redis 键名（键名经 `KeyBuilder` 做 HMAC）。
- 是否存在账号不得从响应内容、响应时间或限流看出，所以与账号有关的操作都在回答之后进行，限流对所有地址一视同仁。
- 邮件 30 分钟内有效，后发的邮件不会使先发的失效。限流为每个 IP（IPv6 按 /64）每 10 分钟 20 封、每个邮箱每 10 分钟 3 封；邮件的有效期必须长于这个窗口，这样即使别人用完了次数，账号主人的邮箱里也总有一封可用的邮件。
- 登记同时记下收件邮箱（HMAC）。账号换了邮箱之后，发到旧邮箱的邮件不再有效。
- 邮箱从未验证过的账号被找回时，原有的登录方式全部移除（密码、通行密钥、TOTP、备用码、安全密钥和已关联的登录方式），所有会话结束，之后才登录找回的人。邮箱已验证的账号保留全部登录方式，否则只凭邮箱就能绕过第二因素。
  - 是否验证过以 Kratos 的标记为准，但只对已有工具箱账号的身份有效；没有工具箱账号的身份一律移除。工具箱数据库没有回答时拒绝找回。
  - 用一次 JSON PATCH 移除，要么全部成功，要么什么都不变（Kratos 的 DELETE 接口不支持通行密钥）。随后等 3 秒没有登录方式重新出现，期间反复结束会话，最后才标记邮箱：正在进行的设置请求结束时会把旧的登录方式写回去，正在进行的登录会在之后才建立会话。
  - 之后的 30 秒里每 2 秒再看一次：旧的登录方式又出现就再移除并结束会话，用户需要重新找回；查询失败时下一次再试。这段时间里用户自己换了邮箱，不会因此被登出。后端在这 30 秒内重启时不再检查。
  - 任何一步失败都拒绝找回，页面显示消息 4990003，用户可以重新发起。
  - 工具箱账号的数据不变。系统日志 `user.reset_password.remove_sign_in_methods` 记下移除了哪几类登录方式；用户会收到一封邮件。
  - 已知限制：用户把账号邮箱改成一个写错的、尚未验证的地址时，这个地址的主人可以找回该账号，原有的第二因素不再起作用。Kratos 的数据分不出这种情况与从未验证过邮箱的旧账号。
- 通过后端邮件完成的找回会把该邮箱标记为已验证：能读到验证码就说明邮箱是本人的。标记失败时拒绝找回。Kratos 收到自己发出的正确验证码时，会在询问后端之前就把邮箱标为已验证。拒绝时，工具箱没有确认过这个邮箱的，后端撤回该标记；Redis 没有回答时同样撤回。工具箱数据库没有回答时标记保留，因为多数标记本来就有。后端停着时没有人能撤回：找回仍被拒绝，但该邮箱会留下已验证的标记。

### 8.4 邮箱验证状态

项目使用 Kratos identity 上的：

- `verifiable_addresses[].verified`
- `verifiable_addresses[].status`

来表示验证状态。传给 OAuth2 客户端的 `email_verified` 与发出的 `email` 绑定。只有会话中存在匹配的已验证地址才发出 `true`。

本地历史 `users.email_verified` 只在迁移期和同步期有意义，不应再作为长期浏览器身份真相来源。

#### 由后端验证邮箱

已登录的用户用两个接口验证自己的邮箱（`internal/modules/userpasswordreset/verification.go`）。标记仍然只存在 Kratos 里，由后端经 admin API 写入：

1. `POST /api/user/me/email-verification/send`，提交 Turnstile 的 `challengeToken`。后端把 8 位数字的验证码发到该身份当前的邮箱，30 分钟内有效。
2. `POST /api/user/me/email-verification/verify`，提交 `code`。正确时标记邮箱已验证，下一个请求就会关联或新建工具箱账号（§8.1）。

要保持的规则：

- 地址只取自 Kratos 中的当前身份，请求里不能指定。
- 验证码只对请求它的身份和当时的邮箱有效。Redis 里只存三者合起来的 HMAC，键名也由身份 ID 的 HMAC 得出；验证码和邮箱不进入日志或错误。
- 输入的验证码按邮箱计数，每小时最多 10 次，不论它属于哪一封邮件；重新发送不会重新计数。格式不对的不算。
- 次数只按邮箱限制，不设全站总数，否则少数人就能让所有人无法验证。验证码的位数按这一点选定；改动位数、次数或有效期时，要保持 `TestAddressCodeBudget` 的上限。
- 邮件的限流与找回账号相同（每个邮箱每 10 分钟 3 封，每个 IP 20 封），但分开计数：用掉一种的次数不影响另一种。后发的邮件不会使先发的失效，有效期必须长于限流窗口。
- 写入标记之后再读一次身份，邮箱已经换掉时返回 409，不算成功。更改邮箱总是使标记失效，换回原来的邮箱也要重新验证。
- 验证码用过之后在有效期内仍可再用：同时进行的设置请求结束时可能把标记写回去，用户用同一个验证码就能再验证一次。
- Redis 或 Kratos 没有回答时返回 503，不放行。
- 对方邮箱拒收时返回 422 `this mailbox does not accept our emails`，重试没有用，页面应请用户检查或更换邮箱；其他原因发不出去时返回 503，可以稍后再试。这个接口里两种都计入发送次数。绑定 QQ 邮箱和注册机器人时的验证码邮件用同一个 422。
- 被封禁的用户不能使用这两个接口。
- 审计日志为 `user.email_verification.send` 与 `user.email_verification.verify`，`reason` 是 `ok`、`rate_limited`、`mailbox_refused`、`mail_failed`、`code_wrong`、`code_expired`、`address_changed` 或 `unavailable`；还没有工具箱账号时记下 `identityId`。

社交登录注册的邮箱同样要用邮件验证：`external/kratos/` 的 Google 和 Apple mapper 不把地址标为已验证。

#### 停用 Kratos 自己的验证

Kratos 自己的验证流程默认仍然开着，两种方式可以同时使用，标记是同一个。按下面的顺序逐步切换：

1. 更新后端，并更新 Oathkeeper 的 `access-rules.yml`（规则 `haruki-protected-user-post` 包含这两个接口）。原来的页面继续使用 Kratos 的流程，不受影响。
2. 更新前端，使用这两个接口。
3. 确认新页面可以注册并验证、浏览器里也不再有旧版前端之后（旧页面在这一步之后只会得到错误页），在 Kratos 的环境变量里设 `SELFSERVICE_FLOWS_VERIFICATION_ENABLED=false`（`docker-compose.yml`），把 `kratos.yml` 的 `selfservice.flows.verification.enabled` 改成一致，重建 Kratos 容器。各处的 `show_verification_ui` 可以留着，关闭后不起作用。
4. 删除已经建立的流程：在 Kratos 的数据库执行 `DELETE FROM selfservice_verification_flows;`。只关闭开关时，已经打开的旧页面仍能继续使用。

关闭之后（在 v25.4.0 与 v26.2.0 上测试过，`TestKratosWithoutItsVerificationLive`）：

- 已验证的地址保持已验证，未验证的保持未验证；新注册和更改邮箱照常登记地址，状态为 `pending`，Kratos 不发邮件。
- 切换时正在等 Kratos 验证码的用户，手上的验证码不再有效，在验证页面重新发送即可。
- 注册完成后 Kratos 不再转到 `/user/verification`，而是直接回到 `return_to`，由前端把邮箱未验证的会话带到验证页面。

要撤回时反过来做：先重新开启 Kratos 的验证并重建容器，再换回前端，最后换回后端（9.10.1 或更早的版本没有这两个接口）。后端写入的标记保留。关闭期间登记的地址不会自动收到 Kratos 的邮件，用户在设置页点「验证」后才会发送。

### 8.5 用户更改邮箱或登录方式后的邮件

用户在 Kratos 设置页存好更改之后，Kratos 通知后端（`selfservice.flows.settings.after` 下每种方式各有一个 `web_hook`），后端发一封邮件。处理函数在 `internal/modules/userpasswordreset/settings_hook.go`，与找回账号用同一个令牌。

| 更改 | 收件人 | 会话 |
| --- | --- | --- |
| 邮箱 | 原邮箱 | 后端结束其他会话，保留进行更改的那一个（`RevokeOtherKratosSessions`） |
| 密码 | 账号邮箱 | Kratos 结束其他会话（`revoke_active_sessions`） |
| 通行密钥、安全密钥、验证器 App、备用恢复码、已关联的第三方登录 | 账号邮箱 | 不变 |
| 只改名称 | 不发 | 不变 |

要保持的规则：

- Kratos 不等待后端（`response.ignore: true`）。后端停着、变慢或邮件发不出去，都不影响更改，也不会让设置请求变慢。
- 收件人是工具箱记录的邮箱（`users.email`）。新邮箱验证之前它仍是原来的地址，所以换邮箱后接着改密码，通知也发到原邮箱。没有工具箱账号的身份没有经过验证的邮箱，不发邮件。
- 邮箱是否换过，看 Kratos 从什么时候开始有这个地址（`external/kratos/settings.jsonnet` 传来的 `address_since` 与 `changed_at`），不看它与 `users.email` 是否相同：新邮箱未验证时两者一直不同，只改名称也会经过同一个接口。
- 每人每小时最多 3 封换邮箱的通知和 5 封登录方式的通知，分开计数，所以别的更改不会用掉换邮箱的通知。最后一封写明一小时内不再逐一通知。Redis 不可用时不计数，照常发送。
- 管理员的更改和找回账号时的移除经 Kratos admin API 进行，不触发这些 hook，它们有各自的邮件。找回之后用户在设置页设的新密码属于用户自己的更改，会发通知。
- 邮件写明更改了什么、时间，以及不是本人操作时怎么办；不含新邮箱、IP 或操作链接。
- `kratos.yml` 与 `docker-compose.yml` 的环境变量逐项对应，顺序相同（`internal/architecture/kratos_config_test.go` 会检查）。部署时要一起放上 `external/kratos/settings.jsonnet`，缺少时更改照常完成，但没有邮件，换邮箱也不会结束其他会话。

## 9. Oathkeeper 在项目里的具体作用

从后端视角看，Oathkeeper 主要解决两个问题：

### 9.1 受保护浏览器 API 网关

浏览器访问 `/api/user/*`、`/api/admin/*` 等受保护接口时，不需要后端自己直接暴露“浏览器 cookie session 校验网关”能力，而是由 Oathkeeper 先做：

- 检查 Kratos session
- 把可信用户信息写入 header
- 再把请求转发给 backend

当前 Toolbox 前端可通过以下登录用户接口读取自己已验证绑定账号的数据：

- `GET /api/user/:toolbox_user_id/game-account/:server/:game_user_id/:data_type`
- `:data_type` 允许 `suite`、`mysekai`、`profile`
- `suite` 和 `mysekai` 复用 public API / OAuth2 game-data 的数据读取逻辑，并支持 `key` 查询参数
- `suite` 和 `mysekai` 支持 `known_upload_time=<上次完整响应中的 upload_time>` 条件读取；数据未变化时返回 `304 Not Modified`、空响应体和 `X-Upload-Time` 响应头
- 使用 `key` 过滤时必须同时请求 `upload_time` 才可能返回 304；suite 的公开字段允许列表不包含 `upload_time` 时也会回退到完整响应
- 完整响应的时间戳始终以响应体 `upload_time` 为准；时间戳精度为 unix 秒，同一秒内多次上传无法区分
- `profile` 通过 Haruki Sekai API 读取绑定账号 profile，并直接透传 JSON 响应体
- 该接口会校验浏览器登录态、`:toolbox_user_id` 是否为当前用户、账号绑定是否属于当前用户且已验证；`suite` / `mysekai` 也允许通过有效的游戏账号数据授权读取
- `suite` 数据会保留 `userGamedata.userId` number 字段，并额外返回 `userGamedata.userIdString` 字符串镜像；前端应优先使用字符串字段避免 64 位整数精度丢失
- 当数据响应暴露顶层 `_id` 时，会同时返回 `_idString`

旧的 `GET /api/user/:toolbox_user_id/game-data/:server/:data_type/:user_id` 未正式接入前端，已由上述 `game-account` 入口替代。

设备授权（RFC 8628）相关路径在 Oathkeeper 上的归属（`external/oathkeeper/access-rules.yml`，架构测试 `internal/architecture/oathkeeper_oauth2_device_rules_test.go` 守护，每条路径加方法恰好命中一条规则）：

| 路径 | 方法 | 规则 | 认证 |
| --- | --- | --- | --- |
| `/api/oauth2/device/auth`、`/api/oauth2/token` | POST | `haruki-public-oauth-proxy` | noop（匿名；客户端认证由 Hydra 做） |
| `/api/oauth2/device/lookup`、`/approve`、`/deny` | POST | `haruki-protected-oauth-consent` | cookie_session + header mutator |
| `/api/user/:toolbox_user_id/oauth2/authorizations[/:client_id[/consents/:consent_request_id]]` | GET / DELETE | `haruki-protected-user-get` / `haruki-protected-user`（未新增规则） | cookie_session + header mutator |
| `/oauth2/device/auth`、`/oauth2/device/verify`、`/oauth2/fallbacks/device`（Hydra） | 任意 | **无**（404） | — |
| `/oauth2/token`（兼容写死地址的授权码客户端） | POST | `haruki-public-legacy-token` | noop |

验证邮箱的 `POST /api/user/me/email-verification/{send,verify}`（§8.4）属于 `haruki-protected-user-post`（cookie_session + header mutator），由 `TestAddressVerificationNeedsASession` 守护。

- `TestDeviceAuthRoutesToPublicProxyOnly`：`/api/oauth2/device/` 下只有 `device/auth` 可匿名访问，且只到 backend
- `TestDeviceDecisionRoutesRequireCookieSession`：lookup / approve / deny 任何方法都不能匿名命中
- `TestHydraDeviceEndpointsAreNotRouted`：Hydra 的设备路径任何方法都不命中规则；发现文档与 Hydra `/oauth2/token` 仍然路由
- `TestPerDeviceRevokeRouteCovered`：按设备撤销由现有 `haruki-protected-user` 覆盖；路由清单（`api/testdata/routes.golden`）里每条 `/api/user/:toolbox_user_id/oauth2/authorizations…` 路由都必须恰好命中一条 cookie_session 规则

**内部路由不走 Oathkeeper。** 后端另有少量只供自有服务调用的内部路由，它们没有任何 Oathkeeper 规则、不属于对外接口，公网请求得到 404；不要为它们加规则，架构测试 `TestInternalAPINotRoutedByOathkeeper` 会拒绝这类规则。它们的说明不在本仓库。

兼容期内项目仍保留组卡推荐输入数据接口：

- `GET /api/user/:toolbox_user_id/game-account/:server/:game_user_id/recommend-data`
- 查询参数 `mode=suite|mysekai`（别名 `data_type`），默认 `suite`
- 两种模式都只读 suite，只需要 suite 读权限：烤森组卡用到的 `userMysekaiGates`、`userMysekaiCanvases`、`userMysekaiFixtureGameCharacterPerformanceBonuses` 都是 suite 顶层键，MySekai 上传里没有组卡引擎要用的数据。`mode` 只为兼容保留，并写回响应：写回的是规范化后的值（去掉首尾空白、转小写后的 `suite` 或 `mysekai`，缺省为 `suite`）

绑定的数据共享开关：

- `PATCH /api/user/:toolbox_user_id/game-account/:server/:game_user_id` 只修改请求体里出现的部分：省略 `suite`、`mysekai` 或 `isDefault` 时保留原值；出现的开关对象整体替换，对象内缺少的开关视为关闭；`null` 关闭该对象的全部开关。管理端写入同一绑定（`PUT /api/admin/users/:target_user_id/game-account-bindings/:server/:game_user_id`）时，`suite` 与 `mysekai` 遵循同样的规则
- 只有上述 `PATCH` 读取 `isDefault`；用户端与管理端的 `PUT` 都忽略它：新增的账号，或由此完成验证的账号，在该用户没有默认账号时成为默认账号
- 可选的 `expected`（`{"suite": {...}, "mysekai": {...}}`）写入页面当时显示的开关值。其中任何一项与已保存的值不同，返回 `409 binding settings changed` 且不做修改，客户端应重新读取绑定。v9.8.1 及更早版本会忽略 `expected`，并把省略的 `suite` / `mysekai` 清空，因此需要兼容旧后端的客户端应继续发送完整开关
- 再次添加本人已验证的账号（`PUT` 同一路径）会保存本次提交的开关，省略与 `null` 的含义同上
- 管理员转移绑定后，新所有者的开关全部为关闭，原所有者会收到一封通知邮件

游戏账号数据授权（把账号数据的读或写授权给其他 Toolbox 用户）的读写规则见 [OAuth2 / OIDC 接入](oauth2-integration.zh-CN.md) §7.4。

### 9.2 会话级重认证支撑

管理端某些操作不是只校验“当前是不是管理员”，还要校验“当前浏览器会话是否做过最近重认证”。

这依赖：

- Oathkeeper 注入 `X-Auth-Proxy-Session-Id`
- 后端将其放入 `Locals("authProxySessionID")`
- 管理员重认证逻辑根据这个值生成和校验 marker

### 9.3 Public API 游戏数据读取

- `GET /api/public/:server/mysekai/:user_id` 与 `GET /public/:server/mysekai/:user_id` 行为一致。绑定必须已验证，账号必须开启 Mysekai 公开访问。
- 不带 `key` 时返回该账号已保存的 Mysekai 游戏数据。`key` 接受逗号分隔的顶层字段名，只返回请求中存在的字段，保留 JSON 对象和嵌套结构。请求的字段全部不存在时返回 `404`。
- 退款和未完成订单（`userBillingRefunds`、`userUnprocessedOrders`，不论在顶层还是 `updatedResources` 里）不在公开和 OAuth2 的回答里，用 `key` 指定也按不存在处理；账号主人的私有读取不变。嵌套的 `userGamedata` 与顶层的一样只含七个字段。
- 客户端用 `If-None-Match` 回传同一路径和字段选择的 `ETag`，并附带 `known_upload_time`。指定 `key` 时需包含 `upload_time` 才可能收到 `304`。
- 所有响应（含错误）带 `Cache-Control: no-cache`：可以缓存，但每次使用前要先向后端确认。

## 10. Hydra 在项目里的具体作用

### 10.1 OAuth2 浏览器兼容入口

项目提供了一组后端兼容入口，背后实际对接 Hydra：

- `/api/oauth2/authorize`
- `/api/oauth2/token`（令牌端点兼容层，见下文）
- `/api/oauth2/revoke`
- `/api/oauth2/device/auth`（RFC 8628 设备授权端点，匿名；见 §10.5）
- `/api/oauth2/device/lookup`、`/api/oauth2/device/approve`、`/api/oauth2/device/deny`（设备授权的浏览器决定端点，须登录；见下文与 §10.5）
- `/api/oauth2/login`
- `/api/oauth2/login/accept`
- `/api/oauth2/login/reject`
- `/api/oauth2/consent`
- `/api/oauth2/consent/accept`
- `/api/oauth2/consent/reject`
- `/api/oauth2/authorize/consent`（legacy frontend compatibility）

这些入口的核心实现位于：

- `internal/modules/oauth2/hydra_routes.go`

`/api/oauth2/token` 是令牌端点兼容层（`hydra_token_endpoint.go`）：

- 兼容层接收最多 64 KiB 的未压缩请求体。非设备授权表单通过客户端启用检查后逐字节转发，响应原样返回。`TestTokenShimNonDeviceGrantVerbatim` 和 `TestTokenEndpointsDenyDisabledClientAndPreserveActiveRequest` 覆盖转发契约与停用检查
- 设备授权的兑换请求使用后端签发的 `hdc_…`。公开客户端过早轮询时由后端直接返回 `slow_down`。机密客户端先将请求交 Hydra 认证，再更新轮询状态。发放令牌前重新核对客户端及已批准 scope 的当前设备授权策略，策略不再允许时扣留并撤销 Hydra 签发的令牌（§10.5.4）。
- 设备分支的每个响应（包括透传的 Hydra 响应）都带 `Cache-Control: no-store` 与 `Pragma: no-cache`
- 旧 `/oauth2/token` 由后端兼容层处理，并与发现文档中的令牌端点共用客户端启用检查。设备码继续使用 `/api/oauth2/token`

`/api/oauth2/device/lookup`、`approve`、`deny` 是 `/device` 页面调用的浏览器端点（`hydra_device_browser.go`、`hydra_device_verification.go`），与 consent 一样经会话守卫：

- 会话守卫之前依次检查功能开关（关闭 403 `feature_disabled`）、`Content-Type: application/json`（否则 415）、`Origin` 在 `oauth2.device_flow.allowed_origins` 中（否则 403）、请求体 ≤ 1 KiB；错误一律放在 `updatedData.code`，`message` 是固定英文短句，从不转发 Hydra 的文本，处理函数自己从不返回 401
- lookup 用 Redis Lua 认领用户码并返回审核卡与流程句柄；未知、过期、已被他人认领的码统一 400 `invalid_code` 并计入失败预算，格式错误的 `malformed_code` 不计
- approve 先做认领者、会话、句柄与尝试次数的 CAS，再由后端在同一请求内用不跟随重定向、不保持连接的 `HydraConfig.DoWithoutRedirect` 和每次批准新建的内存 Cookie 容器走完 Hydra 的 verify → device accept → login accept → consent accept → 最后一跳（只校验不访问）；每一跳都校验流程标记 `haruki_dfl` 与 `client_id`，login `skip` 直接失败，login / consent 都以 `remember=false` 接受。consent accept 的请求体由 `buildHydraConsentAcceptBody` 构造，浏览器同意页共用它
- deny 只写 Redis，不调用 Hydra 的 reject；流程已记录 `consent_request_id` 时随后按它撤销

### 10.2 登录同意与用户 subject

Hydra 需要 subject。项目里的策略是：

- 优先用 `kratos_identity_id`
- 兼容旧 `users.id`

这由以下 helper 实现：

- `HydraSubjectsForUser`
- `PreferredHydraSubject`
- `CurrentHydraSubjects`
- `CurrentHydraSubject`
- `CurrentHydraSubjectMatches`

意义在于：

- 新 OAuth2 数据尽量围绕 Kratos identity 稳定下来
- 老数据、过渡期客户端仍有兼容空间

通用 login / consent 端点另有三条 Hydra 自己不做的校验（`internal/modules/oauth2/hydra_device_challenge.go`、`hydra_consent_routes.go`）：

- **拒绝设备授权模式的 challenge**：Hydra 的 login / consent 请求不带设备授权标记，只能靠 `request_url` 识别（路径以 `/oauth2/device/verify` 结尾）。查询、接受、拒绝（含旧版 `authorize/consent` 的两个分支）一律返回 403（`updatedData.code` 为 `device_flow_challenge`），不向 Hydra 发出 accept / reject。设备授权的 challenge 只由设备授权专用端点处理，即使泄漏也不能从通用端点接受或拒绝。为此 login accept / reject 会先 GET 一次 login request。consent 端点先校验请求主体：不属于当前用户的请求仍返回原有的主体不符错误，不暴露它是不是设备授权流程。
- **不转发浏览器提交的 `acr`**：login accept 只发送 `subject`、`remember`、`remember_for`，用户不能自报 id_token 里的认证强度。只有开启登录事务（§10.2.2）后才发送 `acr`，值由后端按登录记录得出。
- **登录时间检查**（`oauth2.enforce_fresh_login`，默认关闭，`hydra_login_freshness.go`；开启登录事务后由 §10.2.2 代替）：Hydra 收到 `prompt=login` 或过期的 `max_age` 时只会重新要一次 login accept，并把 accept 的时刻记为 `auth_time`；用户是否真的重新登录过，只有 Kratos 知道。开启后，accept 从 `request_url` 读取这两个参数，再用 Oathkeeper 注入的会话 ID 向 Kratos admin API 查该会话的 `authenticated_at`：早于授权请求的时间（`max_age` 则为早于 `现在 - max_age` 且早于授权请求）就返回 403 `fresh_login_required`，不发出 accept。查不到时返回 503，不放行。浏览器提交的时间一律不看。
  - Hydra 的 login request 不包含 `requested_at`（v26.2.0 实测），所以用后端第一次看到该 challenge 的时间代替，存于 Redis `haruki:oauth2-login:seen:{hash}`，2 小时过期。登录页在用户登录之前就会查询 login request，因此未登录的用户只登录一次。记录丢失的后果是多登录一次，不会放过旧会话
  - 只认查询串里的参数。Hydra 对 `POST` 表单里的 `prompt`、`max_age` 同样照办，但 `request_url` 只记录查询串，后端看不到（v26.2.0 实测，`TestHydraLoginLive`），重走授权请求时也会丢失。这一限制写在给接入方的 [`oidc-provider.zh-CN.md`](oidc-provider.zh-CN.md) 里；没有把 `/oauth2/auth` 限制为 `GET`，因为 OIDC 要求授权端点支持 `POST`
  - `prompt=none` 且会话过旧时不能展示页面，后端直接 reject 为 `login_required`，返回的 `redirect_to` 照常跳转
  - 前端契约见 [`oauth2-integration.zh-CN.md`](oauth2-integration.zh-CN.md) 第 5、7 步。不认识 `fresh_login_required` 的前端会让已登录的用户停在错误提示上，只能自行退出后重试，所以要先上线前端再开启
- **停用的 client 不能完成 consent**：Hydra 不认识 `metadata.haruki.active`。consent accept 在主体校验之后、发出 accept 之前查 client，已停用或已删除都返回 403（`updatedData.code` 为 `client_disabled`，不区分两者），查询失败返回 503（措辞与 bearer 中间件相同）；OAuth2 webhook 扇出（`WebhookAuthorizer`）同样剔除停用的 client。已签发的 token 仍由 bearer 中间件按 client 状态拦截。

### 10.2.1 RP-Initiated Logout（2026-08-26 打通）

登出与登录同构，但**三个编排端点是匿名的**：

```text
GET  /api/oauth2/logout          查询 logout request
POST /api/oauth2/logout/accept   接受，返回 redirect_to
POST /api/oauth2/logout/reject   拒绝，Hydra 返回 204 无 body
```

匿名是刻意的。到达登出挑战的用户正在退出，Kratos 会话可能已经失效 —— 要求登录会让登出恰好
在最需要的时刻失败。challenge 本身就是凭证：Hydra 签发、一次性、指名要结束的会话。这与
consent 端点要求登录的取舍不同，因为 consent 是在授予权限，登出是在收回。

匿名意味着要限量：每个客户端地址对这三个端点合计每分钟 60 次，超出返回 429（`updatedData.code` 为 `rate_limited`，附 `Retry-After`）；Redis 不可用时放行，不妨碍退出。accept / reject 的请求体上限为 8 KiB，超出返回 413。

登录、授权、登出的 challenge 超过 8 KiB 时后端直接返回 400（`challenge is too long`），不询问 Hydra。登出 challenge 是一个 UUID；登录和授权的 challenge 是加密后的整个流程，约 2.5 KiB，客户端授权 URL 里的内容（如很长的 `state`）另按约 4/3 倍计入。

完整链条：

```text
RP 带 id_token_hint 请求 /oauth2/sessions/logout
  → Oathkeeper 放行（hydra-public-oauth 规则）
  → Hydra 生成 logout_challenge，跳转 URLS_LOGOUT
  → 前端 /logout 页面消费上面三个端点
  → accept 时前端同时注销 Kratos 会话
  → 浏览器跳回 RP 的 post_logout_redirect_uri
```

**登出确认页依赖「记住登录」**（`oauth2.remember_login_session`，默认关闭）。Hydra 处理 `id_token_hint` 时按其中的 `sid` 查找登录会话，而且只认 `remember = TRUE` 的会话；找不到就直接跳回 RP，不产生 `logout_challenge`，也不展示 `/logout`（v26.2.0 实测，`TestHydraLoginLive`）。前端目前接受登录时不带 `remember`，所以开启这个开关之前签发的 ID Token 都走这条路：RP 看到的登出是「成功」的，Kratos 会话却还在。开启后：

- 后端对每次 login accept 发送 `remember=true, remember_for=0`（用满 Hydra 的 `ttl.authentication_session`），忽略浏览器提交的值；设备授权链不受影响，仍然是 `remember=false`
- 同一浏览器再次授权时 login request 会带 `skip=true`，accept 仍要求有效的 Kratos 会话，不会凭 Hydra 会话静默登录
- 浏览器里换了 Toolbox 账号时，Hydra 会话还属于上一个用户。后端先按 `sid` 结束那个会话，再让浏览器重走原授权请求。如果直接 accept，Hydra 会自己给请求加上 `prompt=login`，变成客户端没有提过的重新登录要求
- `prompt=none` 会进入登录页而不再直接返回 `login_required`；Kratos 会话已失效的用户会看到登录按钮

**前端在 accept 时一并注销 Kratos 会话**，这是必需的：只结束 Hydra 会话而保留 Kratos 的话，
用户下次授权会因 `skip=true` 被静默重新登录，等于没退出。打开联动登出（§10.2.3）后由后端负责，前端在 accept 之后再注销一次也没有影响。

一个实现细节：`reject` 不能复用 `sendHydraAdminJSON`。Hydra 对它返回 204 空 body，而那个
helper 会尝试把响应解析成 `redirect_to`，空 body 会解析失败 —— 用户取消登出反而收到 500。

### 10.2.2 登录事务（`oauth2.login_transactions`，默认关闭）

通用登录端点（`GET /api/oauth2/login`、`POST /api/oauth2/login/accept`、`/reject`）的另一套判断，代码在 `internal/modules/oauth2/hydra_login_transaction.go`。关闭时行为与 §10.2 完全相同。原则是 **Kratos 会话与 Kratos 报告的登录是唯一依据，Hydra 的 `skip` 只是提示**。

**登录钩子。** Kratos 的会话记录不是登录日志，看不出某次登录是为哪个请求、第二因素是什么时候用的。所以由 Kratos 的登录后钩子逐次报告登录（`hydra_login_hook.go`；请求体由 `external/kratos/hooks/login.jsonnet` 生成）。绑定第二因素、注册和找回账号都不是登录，不会报告。登录发生时的 `return_to` 是带 `login_challenge` 的登录页时，这次登录就算作对该请求的回应。后端自己校验密码用的 API 流程不记录。

**身份状态库。** 上述记录放在独立的 PostgreSQL 数据库（`idp.db_url`，schema 在 `ent/idp/`，读写在 `internal/platform/idp`），有自己的角色，不含任何工具箱概念，以后可以整体移交给别的服务。内容只有四张表：登录事务和登出请求（2 小时）、登录记录与 Hydra 会话对应关系（30 天），每小时清理一次。登出请求只有联动登出（§10.2.3）使用。challenge 与浏览器标识只存 SHA-256。

第一次查询某个 `login_challenge` 时建立登录事务，记下时间和当时已登录的账号，并用 cookie `__Host-idp_txn`（2 小时，每次请求续期）绑定浏览器。接受时按下表判断：

| 请求 | 处理 |
| --- | --- |
| 普通请求 | 有 Kratos 会话就接受 |
| `prompt=login` | 必须有回应本次请求的登录，已有会话、为别的目的登录、只输入第二因素都不算 |
| `max_age=<秒>` | 按 Kratos 会话的 `authenticated_at`，规则与 §10.2 相同 |
| `acr_values` 含 `aal2` | 12 小时内在本会话的登录流程中用过第二因素；刚绑定、没用过的不算 |
| 要求 `aal2` 但用户没有第二因素 | 403 `second_factor_setup_required`，本次请求不能再接受，设置后重新发起；用户取消时仍向 Hydra 拒绝。有没有第二因素看 Kratos 身份的凭据，不看会话级别：删除第二因素后会话仍是 `aal2` |
| `prompt=none` 且不满足 | 向 Hydra 拒绝为 `login_required`，不显示页面 |
| 登录的账号与事务开始时、或 Hydra 以 `skip=true` 报告的账号不同 | 新账号满足要求后，先结束原账号由该会话产生的全部 Hydra 会话，再撤销它在本浏览器的 Kratos 会话，然后继续；其他设备不受影响 |
| 登录的账号相同，但会话换了 | 用社交账号重新登录时 Kratos 会新建会话并留下旧的：撤销原会话，它的 Hydra 会话改记到新会话名下。会话在请求之前就换了的（例如账号设置要求重新验证），按 Hydra 记住的会话找到原会话 |
| 同一个 challenge 已经回答过 | 返回原授权请求的地址，从头开始。拒绝请求也一样，不会再向 Hydra 回答一次 |
| 从另一个浏览器打开 | 403 `login_other_browser`，拒绝请求也一样 |

- challenge 只接受 Hydra 发出的那一种写法，否则返回 400：Hydra 解码时忽略换行和多余的位，同一个请求有多种写法，不能各算一个事务（`TestHydraLoginLive` 用真实 Hydra 复核）
- 设置 cookie 的响应可能丢失，或被同时打开的另一个登录页的 cookie 覆盖。这时仍持有事务开始时那个 Kratos 会话的请求算作同一个浏览器；开始时没有人登录的，只在 2 分钟内、仍未登录时可以重新绑定。其余情况请用户从应用重新发起
- 需要重新登录或补第二步时返回 200，`updatedData` 为 `redirect_to`、`code: "login_step_required"` 与 `step`。`redirect_to` 指向 Kratos，完成后回到登录页，因此只会跳转的前端也能走完
- 接受时 `remember_for` 不超过 Kratos 会话的剩余时间；`remember` 仍由 `oauth2.remember_login_session` 或浏览器决定。`acr` 为 `aal2`（12 小时内用过第二因素）或 `aal1`
- 原账号与原会话只能按上表的途径找到，而 `prompt=login` 时 Hydra 不报告它记住的登录。所以先退出、再以 `prompt=login` 发起并换账号（同意页的「切换账号」就是这样）时，没有原账号可以收尾，它在其他应用的登录保持原样；请求之前就换掉的会话，也要等下一次不带 `prompt=login` 的请求才会撤销
- 用户在 `prompt=login` 途中改为注册或找回账号时，之后还要再登录一次
- 设备授权链（§10.5）不经过这些端点，不受影响

**故障时的行为。** 身份状态库查不到时，查询与接受返回 503 `login_state_unavailable`，不放行；拒绝不依赖它，照常发给 Hydra。**钩子报告失败时 Kratos 会重试，随后拒绝这次登录**。也就是说，设置了 `idp.login_hook_token` 之后，backend 或身份状态库停止服务期间无法新登录，已登录的用户不受影响。数据库在 backend 启动时没有响应不会阻止启动，恢复后自动继续。数据库有响应但表无法使用、又设置了钩子令牌时，backend 拒绝启动并说明原因，否则所有新登录都会失败。

**启用顺序**（每一步都可以单独停留或回退）：

1. 建立数据库和角色，设置 `IDP_DB_URL`，重建 backend。四张表由 backend 建立，需要 `BACKEND_AUTO_MIGRATE=true`（compose 的默认值；配置文件的默认值是 `false`）。关闭自动迁移的部署要先按 `ent/idp/schema/` 手工建表，日志里没有 `Sign-ins will not be recorded` 才能继续
2. 把整个 `external/kratos/hooks/` 目录复制到 `${STACK_HOST_ROOT}/kratos/hooks`。必须先于重建 Kratos，否则 Docker 会在那里建一个空目录，Kratos 找不到请求体模板而拒绝所有登录
3. 设置 `IDP_LOGIN_HOOK_TOKEN`（同一个值同时交给 Kratos 与 backend，只能含字母、数字、`-`、`_`，至少 16 个字符）并开启身份入口与 `BACKEND_INTERNAL_PORT`（§11.4）。先重建 backend，再重建 Kratos，然后立即登录一次：`login_records` 应该多一行。登录失败时看 Kratos 日志里的 web hook 错误。此后只记录登录，不影响判断
4. 设置 `OAUTH2_LOGIN_TRANSACTIONS=true`，重建 backend。第 3 步之前登录的会话没有第二因素记录，`acr_values=aal2` 会让这些用户再验证一次

回退按相反的顺序。清除钩子令牌时先重建 Kratos，再重建 backend：没有令牌的 backend 不提供接收登录报告的路由，仍带钩子的 Kratos 会因此拒绝所有登录。把 backend 换回没有登录钩子的旧版本之前也必须先这样做。

第一方客户端与联动登出（§10.2.3）是在第 4 步之后各自打开的两个开关，回退第 4 步之前要先关掉它们，否则 backend 拒绝启动。

`docker-compose.yml` 为 Kratos 的每一种登录方式各配置一份钩子，因为设置了单独钩子的方式不再执行全局钩子；增加登录方式时必须同时增加（`TestKratosReportsEverySignInMethod`）。需要 Docker Compose 2.24 以上，更旧的版本会把这个值展开成无效的 JSON。

### 10.2.3 第一方客户端与联动登出（默认关闭）

两个互相独立的开关，都建立在登录事务之上：设置了任何一个而没有打开 `oauth2.login_transactions` 时，backend 拒绝启动。

**第一方客户端**（`oauth2.first_party_clients`，代码在 `internal/modules/oauth2/hydra_first_party.go`）是我们自己的应用，按 client ID 列出，默认为空。只列出还不够：Hydra 里登记的 client 必须有密钥（`token_endpoint_auth_method` 不是 `none`）并且没有停用。公开 client 的 ID 谁都可以冒用，列了也按第三方处理，日志里会有一条警告。对第一方客户端：

- `GET /api/oauth2/consent` 返回 `skip: true`，同意页收到后自动提交；请求带 `prompt=consent` 时仍然询问
- 接受同意时固定发送 `remember=true, remember_for=0`。Hydra 对没有记住过同意的 `prompt=none` 请求直接回答 `consent_required`，不会来问后端，所以必须记住
- ID Token 带 claim `seiunx_auth`，说明这次登录的情况：

| 字段 | 含义 |
| --- | --- |
| `aal` | 12 小时内在登录流程中用过第二因素为 `aal2`，否则 `aal1`，与 `acr` 一致 |
| `session` | Kratos 会话 ID |
| `aal2_at` | 本会话最近一次在登录流程中使用第二因素的时间，没有则为 0 |
| `reauth_at` | 用户为本次请求用密码、passkey 或安全密钥登录的时间；没有重新登录，或用的是社交账号、验证码时为 0 |
| `cred_changed_at` | 所用凭据（含最近一次的第二因素）中最晚的新增或修改时间；为本次请求登录过多次时全部计入。查不到时填本次登录的时间，不会让凭据显得比实际更旧 |

时间都是 Unix 秒。注册不算登录，所以注册后没有再登录过的会话，`cred_changed_at` 就是本次登录的时间。恢复码每次使用都会被 Kratos 改写，因此也总是刚刚修改过。刷新令牌得到的 ID Token 沿用原来的值，不会更新。

这些内容在接受登录时算好，作为 `context` 交给 Hydra，再由 Hydra 随同意请求交回；同意页的接口不返回它。第三方客户端、公开客户端和设备授权（§10.5）都没有自动同意，也得不到这个 claim。

把一个 client 移出名单后，用管理端撤销它的全部授权：Hydra 记住的同意不会随名单失效，在撤销之前同意页仍会跳过。

**联动登出**（`oauth2.linked_logout`，代码在 `internal/modules/oauth2/hydra_linked_logout.go`）还要求 `oauth2.remember_login_session`，否则 Hydra 不会把浏览器带到登出页。Hydra 自己只结束 ID Token 指明的那一次登录；打开后，后端按登录事务记下的对应关系把同一个 Kratos 会话产生的其他登录一起结束，登记了 back-channel logout 的应用会收到通知：

- `GET /api/oauth2/logout` 多返回一个 `skip`。只有登出由第一方客户端发起，并且 ID Token 对应的正是本浏览器当前的 Kratos 会话时才是 `true`，页面可以不询问直接接受。第三方发起、没有登录、登录的是别人、对应关系未知，或者查询失败时都是 `false`，页面必须先问用户。字段不存在（开关关闭）时同样要问
- `POST /api/oauth2/logout/accept` 先向 Hydra 接受，再结束该会话的其他 Hydra 登录，最后撤销 Kratos 会话。要结束哪个会话只看浏览器自己的 Kratos cookie：Hydra 不核对登出链接里的 ID Token 是不是这个浏览器的，不能凭它结束别人的会话。因为用到 cookie，这个端点也按 §6.3 检查来源，来源不对返回 403
- 查询登出请求时，后端记下本浏览器当时的 Kratos 会话（表 `logout_requests`，2 小时，challenge 只存 SHA-256）。接受时会话可能已经不在：页面先向 Kratos 退出再接受，或者重复提交上一次没有完成的登出。这时用记下的会话，确认它已经结束后结束它的登录。所以页面在两者之间哪个先做都可以，但要先查询、再退出
- 用户在别处设置了第二因素、本浏览器还没有用过时，`whoami` 因 `required_aal` 返回 403，不说明是哪个会话。后端用 Kratos 的登出流程结束它，该流程不检查级别；如果 ID Token 所属的会话随之结束，浏览器用的就是它。否则不知道它有哪些登录，重复提交也不会改变这个结果
- ID Token 可能属于另一个会话。同一个用户的（应用保存的 ID Token 比会话更久，或者用社交账号重新登录后会话换了，旧的仍然有效）：询问过用户之后一并结束，包括它的 Kratos 会话。别人的：只在它已经结束时清理它剩下的登录，否则除了 Hydra 结束的那一次登录，其他都不动
- Hydra 已接受，但身份状态库、Kratos 或其他登录处理失败，或者不能确定本浏览器的会话都已结束时，仍返回 `redirect_to`，并带 `incomplete: true`：账号或其他应用可能还保持登录，页面应当告诉用户。没有人登录、ID Token 所属的会话却还有效时也是这样，因为它可能是本浏览器以前的会话。在离开页面之前重复提交会继续处理剩下的。Hydra 不可用时返回错误，什么都不改变，可以重试
- 后端撤销某个用户的全部 Kratos 会话时，同时结束这些会话产生的全部 Hydra 登录。这包括管理端的强制下线、修改邮箱、带强制下线的重置密码，不包括封禁：封禁只结束 Kratos 会话，其他应用里的登录保留（见「管理员永久删除账号」一节）。没有全部结束时按「会话没有清理干净」返回（例如强制下线返回 503，重置密码返回 `clearedSessions: false`），再执行一次会继续处理剩下的
- 永久删除用户时，在撤销授权之前先结束这些登录，因为 Hydra 靠授权记录找到要通知的应用。没有全部结束时返回 503，用户保持原样，可以重试

其他浏览器和设备上的会话不受登出影响，除非登出链接里的 ID Token 就来自那里。令牌也不受影响，要让 access token 和 refresh token 失效需要撤销授权。用户自己在 Kratos 完成的操作不会联动：退出、「退出其他设备」、修改密码、更改邮箱（后端结束其他 Kratos 会话，§8.5）和找回账号。例外是找回邮箱从未验证过的账号：后端移除原有登录方式时一并结束其他应用里的登录，没有全部结束就拒绝这次找回，用户可以重试。

### 10.3 Token Introspection

后端对 OAuth2 bearer token 的校验不是本地解 token，而是通过 Hydra admin introspection：

- 调 Hydra introspection endpoint
- 取 `sub`
- 先尝试按 `users.kratos_identity_id` 找本地用户
- 找不到时再 fallback 到 `users.id`

实现位于：

- `internal/platform/oauth2/middleware.go`

这让 API 的 bearer token 身份与浏览器身份迁移可以在同一项目内逐步收敛。

内省的判定规则（非 active、不是 `access_token`、已过期、找不到本地用户或用户被封禁、客户端已停用或已删除都视为无效）集中在 `internal/platform/oauth2/introspect.go` 的 `IntrospectAccessToken`，bearer 中间件与后端供自有服务使用的内部令牌校验接口共用它。内部接口不是对外接口，不写进本仓库的文档。

### 10.4 管理端 OAuth Client 管理

管理员对 OAuth client 的查询、创建、更新、启停等能力，当前已经改为 Hydra-backed：

- 客户端列表
- 创建 client
- 更新 client
- 激活 / 禁用
- revoke / consent session 相关统计与操作

编辑、启停、恢复和轮换 secret 都通过 `PATCH /admin/clients/{id}`（JSON Patch，请求体是操作数组）完成，不用整体 `PUT`：

- 只改管理端负责的字段：`client_name`、`scope`、`redirect_uris`、`post_logout_redirect_uris`、`token_endpoint_auth_method`、`client_secret`、`metadata.haruki.active`，以及载荷里带了才改的 `grant_types` / `response_types` 与 `metadata.haruki.device` 的三个键（写到已存在的最深父节点）。token 寿命、`skip_consent` 和其他 metadata 保持原样
- 只用 `add` / `replace`，不用 `test`（Hydra 对 `test` 返回 500，即使值匹配）
- 公开客户端切换为保密客户端时，新 secret 和 `token_endpoint_auth_method` 写在同一个 patch 里。只改认证方式不写 secret，Hydra 也会接受，但客户端之后无法认证
- 公开客户端（`token_endpoint_auth_method=none`）拒绝轮换 secret
- `PUT /admin/clients/{id}/lifespans` 会整体替换所有寿命字段，后端不调用它

客户端 webhook 保存的 `bearer` 不会再显示。把 `callbackUrl` 改到另一个 origin（协议、主机或端口不同）时，请求必须同时带新的 `bearer`，或用 `clearBearer: true` 清除，否则返回 400 `bearer must be entered again when the callback origin changes`，不保存任何改动。只改路径不受影响。

停用、撤销全部授权和删除客户端时，授权按 subject 撤销：

- Hydra v26.2.0 的授权会话撤销接口（`DELETE /admin/oauth2/auth/sessions/consent`）只接受三种参数组合：只带 `consent_request_id`；`subject`+`client`；`subject`+`all=true`。按客户端整体撤销（`client=X&all=true`，或只带 `client`）返回 400，所以撤销一个客户端的授权要对每个 subject 各调用一次 `subject`+`client`
- 清理刷新授权、查出哪些 subject 持有某个客户端的授权，都要直接访问 Hydra 的数据库（下称授权库），由 `oauth2.hydra_grant_store_url` 指定，角色只需读 `hydra_client`、`hydra_oauth2_flow` 并删除 `hydra_oauth2_refresh`。未设置时后端启动会警告；撤销全部授权、启用或恢复已停用的客户端返回 503 `oauth grant store is not configured`，停用则返回 200 且 `revocationComplete` 为 false
- 停用或撤销全部授权时，先清掉该客户端在 Hydra 中的全部刷新授权和 access token（各一次调用，访问随即停止），再撤销授权会话。要撤销的 subject 从授权库的 `hydra_oauth2_flow` 查出，条件与 Hydra 自己撤销时相同，所以包括授权列表不显示的授权和没有本地账号的 subject；没有授权的用户不会被问到。未配置授权库、角色没有读 `hydra_oauth2_flow` 的权限、授权库里没有这个客户端或查询失败时，退回到对每个本地用户的两个兼容 subject（`kratos_identity_id` 和 `users.id`）各撤销一次，这时覆盖不到没有本地账号的 subject，用户多时也可能在时限内做不完。每次退回扫描都从随机的用户开始。授权库已配置但读不到时，重复「撤销全部授权」能逐步覆盖所有人，但只要一次做不完，`revocationComplete` 就一直是 false；解决办法是让授权库可读。未配置授权库时只有停用会扫描，撤销全部授权返回 503，要先配置授权库
- 撤销以 8 个并发进行。停用和撤销全程持有该客户端的独占锁，所以整个操作（从拿到锁算起）最多 30 秒；Hydra 连续 8 个请求没有应答时提前结束。授权库没有应答时也按时结束：停用时清刷新授权、查出 subject 两步各最多占时限的三分之一，不影响其余由 Hydra 完成的步骤。没来得及处理的 subject 与撤销失败的一样计入 `failedSubjects`
- 指定用户撤销按该用户的 subject 直接操作，不先查授权列表：`POST /api/admin/users/:target_user_id/revoke-oauth` 带 `clientId` 时，列表里没有该客户端也照常撤销并返回 200（`revokedAuthorizations` 是撤销前列表里的数量，`revokedAuthorizationsExact` 恒为 false），只有 Hydra 不认识该客户端时才返回 404。
- 查询串用 `url.Values` 构造，subject 中的 `+` 编码为 `%2B`。未编码的 `+` 会被 Hydra 解成空格，返回 204 但什么都没删
- 同意的结果由浏览器带回 Hydra，Hydra 只在授权会话还在库里时记得它已经用过。所以每次撤销先在 Redis 里记下“此刻以前的同意作废”（按 subject、客户端或 `consent_request_id`，保留 1 小时），再调用 Hydra。`session.access_token` 带有 `granted_at`（毫秒）和 `consent_request_id`；用授权码换令牌时，后端核对这两项，已作废的回答 `invalid_grant` 并再次撤销，读不到记录时回答 503、不交出令牌。刷新不受影响。`ttl.login_consent_request` 与 `ttl.auth_code` 之和必须小于 1 小时（默认 30 + 10 分钟）
- 撤销授权会话会级联删除该会话签发的 access token 和 refresh token，这才是真正的撤销。`DELETE /admin/oauth2/tokens?client_id=` 只删 access token，refresh token 仍能换出新的 access token，只作补充清理
- 停用（`PUT /api/admin/oauth-clients/:client_id/active`，`active=false`）：先改 metadata，再清刷新授权和 access token，最后逐 subject 撤销。metadata 改完后一律返回 200，响应带 `revokedSubjects`（Hydra 接受撤销的 subject 数：从授权库查出时就是实际持有授权的 subject 数；退回到逐个尝试本地用户时，还包含没有任何授权的 subject）、`failedSubjects`（没有确认撤销的 subject：Hydra 拒绝、没有应答或时限内没轮到。只列当前管理员有权管理的用户的 subject 和管理员本人的 subject；没有本地用户的 subject 只列给超级管理员。这几个路由只有超级管理员能访问，所以目前不会过滤掉任何 subject；按角色层级过滤是纵深防御，防止将来放宽路由守卫后普通管理员看到超级管理员的 subject）和 `revocationComplete`（任何一步失败或没做完即为 false，此时 `failedSubjects` 可能为空，例如时限在查出 subject 之前就已用完）。停用之后界面上只剩「启用」，没撤销完的授权用「撤销全部授权」补救（需要已配置授权库）
- 撤销全部授权（`POST /api/admin/oauth-clients/:client_id/revoke`，不指定用户）同样先清刷新授权和 access token，再逐 subject 撤销。读取本地用户失败，或者没有任何授权能确认撤销时，返回 500 `failed to revoke oauth authorizations`。这时刷新授权已经清掉；access token 只在 `revokeTokens` 为 true 时清理，而且这一步本身也可能失败（审计日志带 `revokeTokensFailed`），所以客户端仍启用时要重试到成功为止。`revokedAuthorizations` 是撤销前从 Hydra 授权列表数出的、已确认撤销的本地用户授权数，尽力而为：列表读取失败或超过总时限的三分之一时为 0，不影响撤销。退回到逐个尝试本地用户时，本地用户不超过 1024 个才数，并先撤销列表里查到的持有者；用户更多时不数（为 0），时间全部留给撤销。`revokedSubjects` 的含义与停用相同。部分撤销成功时返回 200 和上述字段。逐 subject 撤销是幂等操作，可重试失败的请求
- 删除客户端时，Hydra 通过外键级联删除它的授权会话和 token，后端不再先调用撤销接口；`deletedAuthorizations` 仍按枚举到的授权数计

实现主要在：

- `internal/modules/oauth2/hydra_clients.go`
- `internal/modules/oauth2/hydra_consent.go`
- `internal/modules/adminoauth/hydra_client_handlers.go`
- `internal/modules/adminoauth/hydra_client_grant_revocation.go`
- `internal/modules/adminusers/user_oauth_handlers.go`

### 10.5 设备授权（RFC 8628）：架构

设备授权是 Toolbox OAuth 提供方的一项通用能力：任何由管理员登记、并按客户端开通设备授权许可的客户端，都能在没有浏览器的环境里以 Toolbox 用户的身份取得令牌，不绑定特定接入方，也不改变授权码客户端。第一个接入方是 Haruki-Client 的车牌收集：公开客户端 `haruki-client` 走设备授权拿到带 `station:room:write` 的令牌，以 `Authorization: Bearer` 向 Sekai Station 提交车牌；Station 在服务端向 Toolbox 校验令牌，接受任何有效且带该 scope 的令牌，不限客户端。Haruki-Client 的机器人功能使用 Haruki Cloud 的认证，与这里完全分开：设备授权的发码与展示不经机器人通道，设备标签与内省结果里没有 bot_id、QQ 号或任何 Cloud 身份，Toolbox 令牌也从不发给 Haruki Cloud。

接入方契约（轮询算法、错误表、展示与令牌保存要求、示例）只写在 [OAuth2 / OIDC 接入](oauth2-integration.zh-CN.md) §4A；本节写我们自己的实现，配置与开关见 §10.6。部署配置见 §11.3，Oathkeeper 规则见 §9.1。

总体做法是**后端中介 + 服务端代驱**：Hydra 的设备机制只由后端经内部地址调用。设备调用后端的 `POST /api/oauth2/device/auth`，拿到后端签发的包装设备码和前端短地址 `https://haruki.seiunx.com/device`；用户登录后在 `/device` 输入 8 位用户码，后端用 Redis Lua 认领并返回审核卡；用户点「允许」时，后端在同一个请求里用新建的内存 Cookie 容器经 `http://hydra:4444` 走完 verify → device accept → login accept → consent accept → 最后一跳；点「拒绝」只写 Redis。`/api/oauth2/token` 是令牌端点兼容层，非设备授权许可逐字节透传。回收器撤销「已批准却从未兑换」的授权，清理服务删除过期设备码行。

#### 10.5.1 Hydra 的缺口与后端的补偿

目标 Hydra 版本为 v26.2.0（`ORY_VERSION`），不打补丁；下表在上一个版本 v25.4.0 上同样成立。每一项都由真实 Hydra 集成测试复核（§11.3「真实 Hydra 集成测试」），测试失败消息以「§10.5.1」开头。

| Hydra 的行为 | 后端的做法 |
| --- | --- |
| `POST /oauth2/device/auth` 只收表单；用 HTTP Basic 时表单里也必须有 `client_id`；响应多一个 `"Header":null`，带 `ory_dc_…`、不分组的用户码、`expires_in`（599）、`interval`（5） | 代理从 Basic 注入 `client_id`，重建响应去掉 `Header`，`ory_dc_` 不出服务端 |
| `verification_uri` 固定为 issuer + `/oauth2/device/verify`；`WEBFINGER_OIDC_DISCOVERY_*` 只改两份发现文档，不改 `verification_uri`、issuer 与 `authorization_endpoint` | 后端改写为前端短地址；两项发现文档覆盖都指向后端（§11.3） |
| 用户码按 LENGTH + CHARACTER_SET 生成，精确匹配、区分大小写（小写、带 `-` 或空格都 400）；输错不消耗 challenge；只做 accept 不会把码标为已用；schema 中熵预设与 `{length, character_set}` 是 `oneOf` | 服务端规范化后再提交；单次使用由后端保证；compose 只设 LENGTH + CHARACTER_SET（§12.9） |
| 从不返回 `slow_down`；从未批准的码过期后仍返回 `authorization_pending`，只有「过期后才批准」的码返回 `expired_token` | 兼容层本地实现 `slow_down`；`now ≥ exp` 时返回 `expired_token` |
| login / consent 的 reject 到不了设备：浏览器得到裸 JSON 400，设备继续 pending，同一用户码之后仍可被接受 | 拒绝只写 Redis `denied`，兼容层返回 `access_denied` |
| 批准不是单次的：同一用户码可以在多个 challenge 上 accept；Postgres 上不带 `openid` 时两边都显示成功，带 `openid` 时先完成者胜、败者 409；败者都留下孤儿授权会话 | Lua 认领 + 批准 CAS，都在任何 Hydra 调用之前 |
| 设备模式的 login / consent 请求没有设备字段和用户码；`request_url` = issuer 的 verify 地址 + 首个 verify 的查询串（`user_code` 的值被替换为 `****`），自定义参数一路保留 | 首个 verify 附流程标记 `haruki_dfl=<fid>`、绝不带 `user_code`；每一跳校验标记与 `client_id`；通用 login / consent 端点按 `request_url` 识别并拒绝设备模式（§10.2） |
| device accept（`PUT /admin/oauth2/auth/requests/device/accept`）是唯一的设备 admin 端点，没有 GET 和 reject；码错或过期 400，challenge 不存在 404，超过 `ttl.login_consent_request` 401 | 首次尝试 400 → `code_expired`，重试时 400 → `unconfirmed`；401 / 404 换新容器重来一次 |
| non-dev 下所有 Cookie 带 `Secure`，标准 cookiejar 经内部 http 会丢弃，下一跳 403 "No CSRF value…"；`ory_hydra_device_csrf` 不带客户端后缀，同一浏览器第二次 verify 会覆盖它 | 「名称 → 值」容器强制回放；每次批准新建容器 |
| 共享容器中 `remember=true` 登录后，下一流程 login `skip=true` 且带上一个用户的 subject；机密客户端即使新容器也会 consent `skip=true` | login `remember=false, remember_for=0`，`skip==true` 直接失败；忽略 consent skip |
| consent accept 完成、尚未访问 `consent_verifier` 时崩溃：授权会话列表为空，设备仍 pending，新链可成功；新容器重放旧 verifier 得 403 | 崩溃恢复与 `unconfirmed` 语义（§10.5.7） |
| `hdc_…` 直接交给 Hydra `/oauth2/token` 得到 400 `invalid_grant`；Hydra 先认证客户端再看设备码：secret 错误时即使码有效也 401 | 写死 Hydra 地址的轮询方明确失败；兼容层先转发 Hydra 认证再改写，并本地校验请求客户端 = 流程客户端 |
| 设备令牌与授权码令牌相同；内省没有授权类型字段，`ext` 即 consent accept 的 `session.access_token` | Bearer 中间件与资源接口不改；设备令牌靠 `ext.flow="device"` 区分 |
| `DELETE /admin/oauth2/auth/sessions/consent?consent_request_id=X`（单独使用）撤销该链 AT + RT（含刷新所得）；不存在的 ID 也返回 204；兑换前撤销会级联删除设备码行，之后轮询 `invalid_grant` | 按设备撤销前先确认 ID 属于调用者；回收器与拒绝用它干净地取消 |
| Hydra 不看 `metadata.haruki.active`，停用的客户端照样能发码并完成设备流程 | device/auth、lookup、approve、兼容层四处检查 active |
| 每次 device/auth 写一行（约 1.2 KB），单个匿名客户端可打到约 465 req/s；只有成功签发才删行，janitor 不清理；`expires_at` 无索引，按 UTC 写入 `timestamp without time zone` | 在 Hydra 之前限流（§10.5.10），另加清理服务（§11.3） |
| pairwise subject 的设备客户端没有 `redirect_uri` / `sector_identifier_uri` 时在 consent 一跳 400 | 后端从不设置 `subject_type` |

#### 10.5.2 参与方、不变量与端到端步骤

| 角色 | 地址 | 说明 |
| --- | --- | --- |
| API（后端 + Hydra issuer） | `https://toolbox-api-direct.haruki.seiunx.com` | 链路 边缘 WAF → 身份入口 → Oathkeeper → `backend:16666` / `hydra:4444`（仓库 compose 的服务名）；OAuth 与设备流程一律不走 `toolbox-api-cdn` |
| 前端 SPA | `https://haruki.seiunx.com` | `/device`、`/device/done`；`/device` 的请求固定发往 direct 端点 |
| Hydra 内部地址 | public `http://hydra:4444`，admin `http://hydra:4445` | 只有后端访问 |
| 设备（如 Haruki-Client） | 运行者的主机 | 只调用 device/auth、token、revoke 与 `/api/oauth2/user/profile` |
| Sekai Station 后端 | 独立进程 | 只在服务端校验令牌，不经对外接口 |

不变量：浏览器**从不**访问 Hydra 主机；设备**只**拿到 `hdc_…`，`ory_dc_…` 密封存放在 Redis；代驱链的 Cookie 容器每次批准新建、只在内存、处理函数返回即丢弃，从不持久化或写日志；原始用户码、`hdc`、`ory_dc_`、流程句柄从不出现在 Redis 键名和日志中；Hydra 的 `/oauth2/device/auth`、`/oauth2/device/verify`、`/oauth2/fallbacks/device` 在 Oathkeeper 上返回 404（`TestHydraDeviceEndpointsAreNotRouted`）。

API = `https://toolbox-api-direct.haruki.seiunx.com`，FE = `https://haruki.seiunx.com`。日志与代码注释里的 H1–H15 指下表：

| 步骤 | 调用方 → 被调方 | 方法与路径 | 作用 / 预期 |
| --- | --- | --- | --- |
| H1 | 设备 → 后端 | `POST API/api/oauth2/device/auth`，表单 `client_id`、`scope`、`device_label?` | 发起流程（§10.5.3） |
| H2 | 后端 → Hydra admin | `GET /admin/clients/{client_id}`（device/auth 与兼容层进程内缓存 5 s；浏览器端点的刷新不缓存） | 存在、active、设备授权许可、允许名单、scope 策略、发码上限 |
| H3 | 后端 → Hydra public | `POST /oauth2/device/auth`，只带 `client_id` 与 `scope`，转发原 `Authorization` | Hydra 认证客户端，返回 `ory_dc_…` 与用户码 |
| H4 | 后端 → Redis → 设备 | `deviceFlowCreateScript`；200 | `{device_code: hdc_…, user_code: "BCDF-GHJK", verification_uri: FE/device, …}`，状态 `pending` |
| H5 | 设备 → 用户 | 只在本机展示用户码与验证地址，同时开始轮询 | — |
| H6 | 浏览器 → 前端 | `GET FE/device?user_code=…` | 未登录时页面内显示登录卡片；读取 `user_code` 后立即清掉查询串，不自动提交 |
| H7 | 浏览器 → 后端 | `POST API/api/oauth2/device/lookup` `{"userCode"}` | 规范化、限流、认领（`pending → claimed`，租约 300 s）、再做一次 H2，返回审核卡与 `flowHandle` |
| H8 | 浏览器 → 后端 | `POST API/api/oauth2/device/approve` `{flowHandle,userCode,label,acknowledged:true}` | 同步执行 H9a–H9k，整链 15 s |
| H9a | 后端 → Redis | `deviceFlowBeginApproveScript` | `claimed → approving`（租约 30 s、`anonce`、`att+1`） |
| H9b | 后端 → Hydra public | `GET /oauth2/device/verify?haruki_dfl={fid}`（无 Cookie，**绝不带** `user_code`） | 302 `FE/device?device_challenge=X`；`ory_hydra_device_csrf` 进容器 |
| H9c | 后端 → Hydra admin | `PUT …/requests/device/accept?device_challenge=X` `{"user_code":"BCDFGHJK"}` | `redirect_to` 含 `client_id`、`device_verifier`、`haruki_dfl`，**不含** `user_code` |
| H9d | 后端 → Hydra public | `GET` verify（H9c 的查询串），带容器 | 302 `FE/oauth2/login?login_challenge=L` |
| H9e | 后端 → Hydra admin | `GET …/requests/login?login_challenge=L` | `skip==false`、客户端、标记、scope、audience 为空 |
| H9f | 后端 → Hydra admin | `PUT …/login/accept` `{"subject":S,"remember":false,"remember_for":0}` | `redirect_to` 含 `login_verifier`、`client_id`、`haruki_dfl` |
| H9g | 后端 → Hydra public | `GET` 改写后的 `redirect_to`，带容器 | 302 `FE/oauth2/consent?consent_challenge=K` |
| H9h | 后端 → Hydra admin + Redis | `GET …/consent?consent_challenge=K`；`deviceFlowRecordConsentScript` | 在 consent accept **之前**写入 `crid`、`sub` 并加入未兑换集合 |
| H9i | 后端 → Hydra admin | `PUT …/consent/accept` | `redirect_to` 含 `consent_verifier`、`client_id`、`haruki_dfl` |
| H9j | 后端 → Hydra public | `GET` 改写后的 `redirect_to`，带容器 | 预期 302 `FE/device/done?client_id=C`，只校验、不访问 |
| H9k | 后端 → Redis / 审计 | `deviceFlowFinishApproveScript`（→ `approved`），审计 `user.oauth.device.approve`，丢弃容器 | 200 `{status:"approved",…}` |
| H10 | 浏览器 → 后端 | `POST API/api/oauth2/device/deny` `{flowHandle, reason}` | `deviceFlowDenyScript` → `denied`；不调用 Hydra reject；有 `crid` 时随后按它撤销 |
| H11 | 设备 → 后端 | `POST API/api/oauth2/token`，`grant_type=…device_code&device_code=hdc_…` | 校验设备码与客户端。公开客户端过早轮询时直接返回 `slow_down`。 |
| H12 | 后端 → Hydra public | `POST /oauth2/token`，`device_code=ory_dc_…`、`client_id`，转发原 `Authorization` | 按流程状态改写（§10.5.4）；`deviceFlowSettleScript` 落定 |
| H13 | 设备 → 后端 | `GET API/api/oauth2/user/profile`（`user:read`） | 设备显示「已授权为 <name>」 |
| H14 | 回收器 → Hydra admin | `DELETE /admin/oauth2/auth/sessions/consent?consent_request_id=…` | 未兑换集合中到 `exp + 60 s` 仍未签发的流程（§10.5.9） |
| H15 | 清理服务 → Postgres | 分批 `DELETE FROM hydra_oauth2_device_auth_codes …` | 每小时一次（§11.3） |

主要取舍（已定案）：

- **服务端代驱，而不是让浏览器跳到 Hydra**：只有驱动方能把 login / consent 和用户码对应起来；同时避开 device CSRF Cookie 被覆盖、API 主机上的裸 JSON 页、应用内 webview 的 Cookie 问题、verifier 重放与登录会话 skip。
- **包装设备码**：交给设备的是 `hdc_` + base64url(32 随机字节)，Hydra 的 `ory_dc_` 以 AES-256-GCM 密封在 Redis。Hydra 换不了 `hdc_`，所有轮询必经兼容层；拿到 Redis 转储也换不出令牌。
- 发现文档中的 `token_endpoint` 指向后端。受支持的非设备授权请求通过客户端状态检查后逐字节透传。旧 `/oauth2/token` 保留为同一后端的兼容地址。
- **统一 `invalid_code`**：未知、认领前已过期、被其他账号认领或处理的码一律 400 `invalid_code` 并计入失败预算，文案点明「已被其他账号使用」；猜码者拿不到额外信号。
- **拒绝只写 Redis**，不调用 Hydra reject（它什么都不保存）；最后一跳结果未知时 Hydra 可能已完成同意，所以有 `crid` 就按它撤销。
- **不按 IP 限流**：`c.IP()` 是 Oathkeeper 的地址，边缘 WAF 也不支持按路径规则；预算全部由后端的全局、按用户、按客户端计数承担。
- **允许的客户端**：公共与机密都可以，须管理员创建并按客户端开通设备授权许可；另有可选的客户端允许名单（默认留空 = 所有持有许可的客户端）。`station:room:write` 是普通 scope，不需要额外许可。
- **撤销全部仍按用户枚举**，不建设备授权登记表；发起人提示、写操作的升级认证都不在 v1。

#### 10.5.3 设备授权端点 `POST /api/oauth2/device/auth`

`handleHydraDeviceAuthorization`（`hydra_device_authorization.go`），Oathkeeper `haruki-public-oauth-proxy`（noop）。处理顺序固定：

1. 解析：`application/x-www-form-urlencoded`（`mime.ParseMediaType`，允许 `charset`）、body ≤ 4096 字节、`scope` / `device_label` / `client_id` 不得重复、不得出现 `audience`；客户端 = Basic 用户名（base64 解码后两部分各自 URL 反转义），否则表单 `client_id`；两者都在时须相等。其余字段（含 `haruki_*`）丢弃。都不访问 Redis 或 Hydra。
2. 功能闸门 `cfg.Active(ctx)`：明确关闭 ⇒ 400 `unauthorized_client`；运行时配置读取出错（且无 1 s 内缓存值）⇒ 503。
3. H2，结果按 `client_id` 进程内缓存 5 s（存在与 404 都缓存）。404 ⇒ 计数 `auth-attempt:unknown-client`（只告警）并 401 `invalid_client`；Hydra admin 不可达 ⇒ 503。
4. `auth-attempt:client:{hx}` 计数，**只告警不拒绝**：机密客户端的 secret 要到 H3 才由 Hydra 校验，按客户端拒绝会让带错误 secret 的匿名洪泛挡住真正的客户端。
5. 校验允许名单、启用状态、设备授权许可和 scope 策略（§10.5.11）。公开客户端在 H3 前预占当期发码额度。机密客户端在 H3 前检查剩余额度，并受并发限制（见 §10.5.4 末尾），认证通过后才预占发码额度。发码额度耗尽时返回 429 `temporarily_unavailable` 并附带 `Retry-After`。
6. H3 只发送 `client_id` 和 `scope`，转发原 `Authorization`。上游失败时释放公开客户端的预占。Hydra 的非 200 响应原样透传。已通过认证但未获发码额度的上游记录由清理服务处理。
7. 自检：`normalizeDeviceUserCode(user_code)` 须成功且等于原值，否则 500 并记 `charset_mismatch`；`expires_in` 不得超过 `user_code_ttl` 5 s 以上，否则 500 并记 `ttl_mismatch`（Hydra 与后端配置漂移时失败关闭）。
8. 生成 `fid`、`hdc`、密封值，`deviceFlowCreateScript`（`UC_COLLISION` ⇒ 500；Redis 失败 ⇒ 503，已产生的 Hydra 行交给清理服务）→ 200，`interval = max(Hydra interval, min_poll_interval_seconds)`。

面向设备的两个端点（device/auth 与兼容层的设备分支）用 RFC 6749 / 8628 错误体 `{"error","error_description"}`（`slow_down` 另带 `interval`），每个响应（含透传的 Hydra 响应）都带 `Cache-Control: no-store` 与 `Pragma: no-cache`。后端自产错误只用 `invalid_request`、`invalid_client`、`unauthorized_client`、`invalid_scope`、`invalid_grant`、`slow_down`、`access_denied`、`expired_token`、`temporarily_unavailable`、`server_error`；限流用 429 `temporarily_unavailable`，不用 `slow_down`。对接入方公开的错误表见 oauth2-integration §4A.2。

#### 10.5.4 令牌端点兼容层 `POST /api/oauth2/token`

`handleHydraTokenEndpoint`（`hydra_token_endpoint.go`）。不是表单、或 `grant_type` 不是设备授权许可的请求经 `handleHydraPublicProxy` 逐字节转发（§10.1）。设备分支从 Basic 用户名或表单 `client_id` 获取客户端 ID，校验参数、`hdc_`、`dc` 索引、流程归属及功能闸门。公开客户端在调用 Hydra 前运行 `deviceFlowPollScript`。机密客户端使用独立的并发预算，先把解封后的设备码交给 Hydra 认证，收到 `authorization_pending` 后才运行轮询脚本。Hydra 签发令牌后，后端重新读取客户端配置，校验客户端启用状态、设备授权许可和流程 scope，再执行 `deviceFlowSettleScript`。

**并发限制按客户端地址分配**（`hydra_admission.go`）：令牌请求同时处理 16 个，单个地址最多 8 个；机密客户端的设备轮询与设备码签发各有独立的 8 个，单个地址最多 4 个，同一地址上的同一客户端最多同时签发 2 个。超出份额的请求排队，空出的名额由各地址轮流取得，最多等 2 秒，仍轮不到时返回 503 `temporarily_unavailable`，请求没有到达 Hydra，可以原样重试。同一 /64 的 IPv6 地址算作一个地址。`client_id` 是公开的，不能单独作为份额的依据，否则任何人都能用错误的密钥占满指定客户端的份额。

| 条件 | 响应 | 状态变化 |
| --- | --- | --- |
| 缺客户端、缺 `device_code`、参数重复、表单 `client_id` ≠ Basic 用户名、Basic 格式错误 | 400 `invalid_request` | — |
| `device_code` 不是 `hdc_` + 32 字节；查不到 `dc` 索引；请求客户端 ≠ 流程 `cid` | 400 `invalid_grant` | — |
| 启动开关或运行时总开关为关 | 400 `expired_token` | — |
| 运行时配置读取出错；Redis 不可用；已批准类预取客户端失败；Hydra 不可达 | 503 `temporarily_unavailable` | — |
| 早到（`now − lpoll < ivl·1000 − 1000 ms`） | 400 `slow_down`，附 `interval` | `ivl=min(ivl+5, 60)`，`sdn+1`；`pending` / `claimed` 时 `sdn>30` ⇒ `failed` |
| Hydra 401 或其他非 200 / 非 400 响应 | 透传 | — |
| Hydra 200，已批准类，当前策略仍允许兑换相应 scope | 透传令牌，审计 `user.oauth.device.token_issued` | → `issued`，移出集合，flow 与 `dc` 300 s 后过期 |
| Hydra 200，已批准类，客户端已停用或策略已撤销设备授权权限 | 按 `crid` 撤销刚签发的 AT / RT，返回 400 `access_denied` | → `denied`，撤销成功才移出集合 |
| Hydra 200，`st∈{pending,claimed,denied,failed,expired}` | 不交出令牌，按 `crid` 撤销；`denied` ⇒ `access_denied`，其余 ⇒ `expired_token`；记 `token_after_terminal` | 不变；撤销成功才移出集合 |
| Hydra 200，flow 已不存在 | 不交出令牌，按轮询时读到的 `crid` 撤销；`expired_token` | — |
| `authorization_pending` 且 `denied` / `failed` | `access_denied` / `expired_token` | — |
| `authorization_pending` 且（`expired` 或 `now ≥ exp`） | `expired_token` | 非终态 → `expired`（有 `crid` 的保留在集合） |
| `authorization_pending`，其他 | 透传 | — |
| Hydra `expired_token` | `expired_token` | `pending` / `claimed` → `expired`；已批准类 → `expired` 但**不移出集合**，由回收器撤销 |
| `invalid_grant` 且 `denied`；或已批准类且客户端已停用 | `access_denied` | 后者 → `denied`，移出集合 |
| `invalid_grant` 且 `st=expired`（含回收器撤销之后） | `expired_token` | — |
| `invalid_grant` 且已批准类（客户端启用） | 透传 | → `expired`，移出集合（令牌可能已被一次结算失败的轮询领走，或授权已被撤销） |
| 其他 | 透传 | — |

- 轮询脚本按 `lpoll` 判定早到并更新时间。机密客户端认证失败时透传 Hydra 的响应，保留流程状态、轮询时间和退避计数。
- 客户端认证之前，兼容层只会本地回答参数错误、公开客户端的 `slow_down`、未知码或客户端不符的 `invalid_grant`、功能关闭的 `expired_token` 和 503。
- 「不交出令牌」一律用 `RevokeHydraConsentSessionByID(crid)`；`crid` 为空在设计上不会发生，万一发生照样不交出并记 error 日志。
- Hydra 已签发令牌但 Redis 写入失败时，短退避重试两次。若仍失败，仅在流程已批准且最新策略允许所请求 scope 时交出令牌，并记录 `settle_failed`。回收器将在 `exp + 60 s` 撤销仍在未兑换集合中的授权。无法确认策略时返回 503 并尝试撤销签发的令牌。
- 签发审计用 `WriteSystemLog`（actor 匿名，target = 认领者），不用 `WriteUserAuditLog`（会把 actor 记成目标用户本人）。

#### 10.5.5 浏览器端点：lookup / approve / deny

`hydra_device_browser.go`，Oathkeeper `haruki-protected-oauth-consent`（cookie_session）；`/device` 页面消费它们。共同规则见 §10.1；另外：

- **lookup** 返回的审核卡：`flowHandle`（`dfh_…`，只在 JSON 体中传递，前端只放内存）、`userCode`（`XXXX-XXXX`）、`client{clientId, clientName, clientType, firstParty, initiatorVerified}`、`scopes[{scope, risk}]`、`deviceLabel`、`requestedAt` / `expiresAt`（UTC，RFC 3339）、`account{userId, name}`、`writeWarning`。风险分级：`openid`、`profile` → `identity`；`offline_access` → `offline`；`user:read`、`bindings:read`、`game-data:read` → `read`；`game-data:write`、`station:room:write` 以及表里没有的 scope → `write`（任一 `write` 时 `writeWarning=true`）。`firstParty` = 设备策略 `firstParty` ∧ 机密客户端（公共客户端的 `client_id` 任何人都能冒用，永远不报「官方」）；`initiatorVerified` = 机密客户端。
- **lookup 顺序**：先检查用户请求额度并规范化设备码，再预占用户失败额度。Redis 脚本原子执行全局额度检查、设备码查找及失败计数。额度耗尽时，只允许当前用户查找自己已认领的流程，其余查找返回 429。合法认领、已有流程及全局拒绝的请求释放预占的用户失败额度。
- **approve 顺序**：`acknowledged === true`（否则 `ack_required`）→ `decision:user-day` 计数 → `fh` 索引（缺失 ⇒ `flow_conflict`）→ 规范化 `userCode` 并与流程的 `uch` 常数时间比较（不等 ⇒ `flow_conflict`）→ 清洗 `label` → H2 刷新 → `deviceFlowBeginApproveScript`（`HANDLE_MISMATCH` / `IN_PROGRESS` ⇒ `flow_conflict`，`SESSION_CHANGED` ⇒ `session_changed`，`NOT_CLAIMER` / `HANDLED` ⇒ `already_handled`，`TOO_LATE` / `EXPIRED` ⇒ `code_expired`，`MAX_ATTEMPTS` ⇒ 502 `approval_failed`、`retryable:false`）→ 代驱链（§10.5.7）→ 200 `{status:"approved", clientName, consentRequestId, accountName}`，或 202 `{status:"unconfirmed"}`（最后一跳结果未知；Hydra 实际已完成时设备仍会拿到令牌）。
- **标签**：用户填写的非空 `label`（`label_source=user`）> 设备自报 `device_label`（`device`）> 默认 `"{clientName} · {YYYY-MM-DD}"`（Asia/Shanghai 日期，`default`）；非空但清洗后为空 ⇒ `invalid_request`。最终标签写进 consent `context.haruki.label` 与 `session.access_token.device_label`，批准后不能改。
- **deny**：`reason` 为 `user_denied`（缺省）或 `not_initiated_by_me`（另记 `phishing_signal`），其他值 `invalid_request`；`decision:user-day` 计数 → `fh` 索引 → `deviceFlowDenyScript`（成功返回 `crid`）→ `crid` 非空则按它撤销（期望 204）→ 审计 `user.oauth.device.deny`。允许拒绝的状态是 `claimed` 与批准租约已过期的 `approving`：后者正是「后端在最后一跳后崩溃」或「最后一跳结果未知后用户改点拒绝」，Hydra 可能已完成同意，所以写入 `denied` 后立即撤销，Hydra 级联删除设备码行，之后轮询得到 `invalid_grant` 并被翻译为 `access_denied`。撤销失败仍返回 200，由兼容层和回收器兜底。

| `updatedData.code` | HTTP | 条件 | 计入 lookup 失败预算 |
| --- | --- | --- | --- |
| （无） | 401 / 404 | 401：Oathkeeper cookie_session 失败（处理函数自己从不返回 401）；404：网关或后端没有该路由 | — |
| `feature_disabled` | 403 | 启动开关或运行时总开关为关 | — |
| `unsupported_media_type` | 415 | Content-Type 不是 `application/json` | — |
| `origin_rejected` | 403 | 缺 `Origin` 或不在 `allowed_origins` | — |
| `invalid_request` | 400 | JSON 错、缺字段、label 只有控制字符、未知 deny reason、body 超过 1 KiB | 否 |
| `malformed_code` | 400 | 规范化失败 | 否 |
| `invalid_code` | 400 | 未知、认领前已过期、已被其他账号认领或处理 | **是** |
| `rate_limited` | 429（`Retry-After` 与 `updatedData.retryAfter`） | 任一浏览器侧限制 | — |
| `code_expired` | 410 | 本人的流程已过期、批准时剩余不足 30 s、首次 device accept 收到 Hydra 400 | 否 |
| `already_handled` | 409 | 本人的流程已是 `approved` / `unconfirmed` / `issued` / `denied` / `failed` | 否 |
| `flow_conflict` | 409 | 流程句柄不匹配、批准已在进行、`userCode` 与流程不符 | 否 |
| `session_changed` | 409 | 认领发生在另一个 Kratos 会话 | 否 |
| `ack_required` | 400 | `acknowledged !== true` | 否 |
| `client_unavailable` | 403 | 客户端已删除 / 停用 / 被移除设备授权许可 / 不在允许名单 / 不再符合 scope 策略 | 否 |
| `approval_failed` | 502（`retryable`） | Hydra 链路确定失败；可重试时流程回到 `claimed` | 否 |
| `temporarily_unavailable` | 503 | Redis 或 Hydra 不可达；运行时配置读取出错 | 否 |

秒数同时放在 `updatedData.retryAfter`：Oathkeeper CORS 的 `exposed_headers` 从 9.10.0 之后才有 `Retry-After`，按旧配置部署的网关上，页面读不到这个响应头。

#### 10.5.6 按设备列出与撤销授权

- `GET /api/user/:toolbox_user_id/oauth2/authorizations` 与管理员只读镜像 `GET /api/admin/users/:target_user_id/oauth-authorizations` 的每一项带 `flowType`（`device` / `browser`）与 `deviceLabel`（浏览器授权为空串）。`flowType="device"` 当且仅当 consent `context.haruki.flow=="device"`，或 `request_url` 的 path 以 `/oauth2/device/verify` 结尾。
- `DELETE /api/user/:toolbox_user_id/oauth2/authorizations/:client_id/consents/:consent_request_id`（`internal/modules/useroauth/oauthmanage.go`）：先列出调用者自己全部 subject 的授权会话，`(consent_request_id, client_id)` 没有匹配就 404 `authorization_not_found` 且**不调用 Hydra**（Hydra 对不存在的 ID 也返回 204，预检是唯一的越权防线）；否则只带 `consent_request_id` 撤销，200 `{revoked:true}`，Hydra 出错 502 `revoke_failed`；审计 `user.oauth.authorization.revoke_consent`。按应用撤销 `DELETE …/authorizations/:client_id` 不变（subject + client），同时删掉该客户端的浏览器与设备授权。

#### 10.5.7 服务端代驱链

`hydra_device_verification.go`：

- **HTTP 客户端**：`HydraConfig.DoWithoutRedirect`（不跟随重定向、无 Jar）；public 侧响应体限 64 KiB。不发送 `Host` / `X-Forwarded-*`。
- **Cookie 容器** `deviceCookieJar`（name → value）：BeginApprove **之后**创建，每次批准一个；吸收每个 Hydra public 响应的 Cookie，忽略 `Secure` / `Domain` / `Path` / `SameSite`，过期即删；只在请求 Hydra 内部 verify 地址时合并成一个 `Cookie` 头发送。
- **唯一的 URL 改写**：源等于 issuer 源、path 等于 issuer path + `/oauth2/device/verify` 的绝对 URL，改写为内部 `PublicEndpoint("/oauth2/device/verify")` + 原查询串。指向前端的 `Location` 只解析、不请求，源须等于前端源：H9b `/device` + `device_challenge`；H9d `/oauth2/login` + `login_challenge`；H9g `/oauth2/consent` + `consent_challenge`；H9j `/device/done` + `client_id == cid`。其他任何情况（他源、他路径、缺参数、带 `prompt`、出现 `user_code`、该 302 却不是）都失败关闭，记 `chain_error stage=<H9x> reason=<枚举>`（不含 URL）。
- **流程标记**：H9c / H9f / H9i 的每个 `redirect_to` 与 H9e / H9h 的 `request_url` 都须 `haruki_dfl==fid` 且 `client_id==cid`。
- **时间预算**：每次尝试最多 4 次 public GET（另加 1 次 H9j 重试）和 6 次 admin 调用；整链 `approval_timeout_seconds`（15 s），小于 30 s 的批准租约；H9j 的重试与撤销各用独立短超时。

| 跳 | 必须满足 | 失败时 |
| --- | --- | --- |
| H2 刷新 | 客户端存在、启用、仍有设备授权许可、仍在允许名单、流程 scope 仍符合策略 | `failed`，403 `client_unavailable` |
| H9b | 只带 `haruki_dfl`；302 → 前端 `/device?device_challenge=…`；容器里有 `ory_hydra_device_csrf` | 网络 / 5xx：回退，502 可重试 |
| H9c | 200；`redirect_to` = issuer verify 地址，含 `device_verifier`、标记与 `client_id`，不含 `user_code` | 400：`att=1` ⇒ `failed`、410 `code_expired`；`att>1` ⇒ `unconfirmed`、202。401 / 404 ⇒ 换新容器从 H9b 重来一次，仍失败回退、502 可重试；从不对外暴露 401 |
| H9d | 302 → 前端 `/oauth2/login?login_challenge=L` | 403（容器缺陷）⇒ 回退、502 可重试 + error 日志 |
| H9e | `skip == false`；客户端、`request_url`、标记一致；`requested_scope` 集合 == 流程 scope；audience 为空 | `skip==true` ⇒ `failed` + `login_skip_unexpected`（绝不 accept、不回显 subject）；其他不匹配 ⇒ `failed`、502 不可重试 |
| H9f | body 恰为 `{"subject":CurrentHydraSubject,"remember":false,"remember_for":0}`（无 `acr`、无 `context`）；`redirect_to` 含 `login_verifier`、标记与 `client_id`，无 `prompt` | 回退、502 可重试（不匹配 ⇒ `failed`） |
| H9g | 302 → 前端 `/oauth2/consent?consent_challenge=K` | 回退、502 可重试 |
| H9h | `subject == S`；客户端、`request_url`、scope、audience 同 H9e；忽略 `skip`；在 H9i **之前** RecordConsent | 不匹配 ⇒ `failed` |
| H9i | `redirect_to` 含 `consent_verifier`、标记与 `client_id` | 回退、502 可重试 |
| H9j | 302 → 前端 `/device/done?client_id=cid` ⇒ 成功 | **首次结果未知**（超时 / 传输错误）⇒ 同容器、短超时重试一次：302 即成功；任何非 302（实测 403 "The consent verifier has already been used"，说明首跳已在 Hydra 完成）或仍未知 ⇒ `unconfirmed`、202。**首次即明确非 302** ⇒ 先按 `crid` 撤销（Hydra 先写授权会话、再在另一事务里更新设备码，5xx 时可能已留下授权会话），204 后才回退为 `claimed` 并移出集合、502 可重试；撤销失败 ⇒ `unconfirmed`、202 |

H9c–H9i 任一处 admin 5xx 或网络错误 ⇒ 回退、502 可重试（H9j 之前放弃的挑战不会持久化；H9h 之后回退时一并移出集合）。3 次尝试后流程置 `failed`。

consent accept 的请求体由 `buildHydraConsentAcceptBody` 构造，浏览器同意页共用它（浏览器路径的 `session.access_token` 仍只有 `{"uid":…}` 且不带 `context`）。设备路径：

```json
{"grant_scope":["<流程 scope>"],"grant_access_token_audience":[],"remember":false,"remember_for":0,
 "session":{"access_token":{"uid":"<users.id>","flow":"device","device_flow_id":"<fid>","device_label":"<label>"},
            "id_token":{"…":"按授予的 scope 构造"}},
 "context":{"haruki":{"flow":"device","device_flow_id":"<fid>","label":"<label>","label_source":"user|device|default","approved_via":"device-bff/v1"}}}
```

`grant_scope` 里永远没有 `email`，id_token 不含 email 声明。崩溃恢复：后端在链中途崩溃时流程停在 `approving`（过了 H9h 则已在未兑换集合中），批准租约过后认领者可以用新容器走新链（Hydra 不持久化半途的同意，旧 verifier 无法重放）；崩溃在最后一跳之后时，重试的 device accept 收到 Hydra 400，按 `att>1` 进入 `unconfirmed`；认领者改点拒绝则按 `crid` 撤销；都不做时设备照常兑换，或回收器在 `exp + 60 s` 撤销。

#### 10.5.8 标识符、Redis 键与状态机

| 名称 | 格式（`crypto/rand`） | 谁能看到 | 用途 |
| --- | --- | --- | --- |
| `fid` | 32 位小写 hex | 服务端；Hydra `request_url`（`haruki_dfl`）；consent context；内省 `ext.device_flow_id`；审计 `deviceFlowID` | 流程主键 + 流程标记 |
| `hdc` | `hdc_` + base64url-nopad(32 字节) | 仅设备 | 轮询用的秘密；密封 `ory_dc_` 的密钥材料 |
| `flowHandle` | `dfh_` + base64url-nopad(32 字节) | 认领者浏览器（只在 JSON 体中） | approve / deny 的认领凭证 |
| `anonce` | 32 位 hex | 仅服务端 | 保护某一次批准尝试的 Record / Finish / Revert |

密封：`key = HKDF-SHA256(raw32, salt=fid, info="haruki/oauth2-device/dc-wrap/v1")`；AES-256-GCM，12 字节随机 nonce，AAD = `"v1|" + fid + "|" + cid`。Redis 里只有密文 `wdc`，没有 `hdc` 解不开。

`hx(d, v)` = hex(HMAC-SHA256(`user_system.session_sign_token`, d + "\x00" + v))，**不 trim、不转小写**（`hdc` 区分大小写）。设备流程启用时启动校验要求该密钥非空且 ≥ 16 字符，不接受无密钥的 SHA-256 退化（否则拿到 Redis 转储即可离线穷举 2.56×10^10 的码空间）。更换它会让进行中的设备流程（以及邮箱验证码、QQ 验证码）失效。

| Key | 类型 | 值 | TTL |
| --- | --- | --- | --- |
| `haruki:oauth2-device:flow:{fid}` | HASH | 字段见下 | `expires_in + record_grace_seconds`（1800 s）；`issued` 后 300 s |
| `haruki:oauth2-device:dc:{hx("dc",hdc)}` | STRING | fid | 同 flow |
| `haruki:oauth2-device:uc:{hx("uc",规范化用户码)}` | STRING（SET NX） | fid | `expires_in` |
| `haruki:oauth2-device:fh:{hx("fh",flowHandle)}` | STRING | fid | `min(300 s, exp−now)`，续租时重置 |
| `haruki:oauth2-device:unredeemed` | ZSET | 成员 fid，score = `exp`（ms） | 无（签发、撤销成功或回收时移除） |
| `haruki:oauth2-device:crid:{fid}` | STRING | crid | flow 剩余 TTL + 7 天；回收器每次撤销失败续到 7 天；fid 离开未兑换集合时同时删除 |
| `haruki:rate-limit:oauth2-device:…` | 计数器 | §10.5.10 的 10 个计数器；客户端维度后缀 `{hx("cid",cid)}`，用户维度 `{hx("uid",users.id)}` | 带 `-day` 的 86400 s，其余 600 s |

流程 HASH 字段（名称固定）：`v`（结构版本 `"1"`）、`cid`、`ctype`（`public|confidential`）、`scope`（去重排序后空格连接）、`dlb`（清洗后的 device_label）、`uch`（`hx("uc", 用户码)`）、`wdc`（密封的 `ory_dc_`）、`crt` / `exp`（ms）、`ivl` / `lpoll` / `sdn`、`st`、`cby` / `csh` / `cuntil` / `hnd`（认领者 `users.id`、会话哈希、认领租约、`hx("fh", flowHandle)`）、`att` / `auntil` / `anonce`、`sub` / `crid`（H9h 写入）、`lbl` / `lsrc` / `dres` / `ist`。

状态：`pending` · `claimed` · `approving` · `approved` · `unconfirmed` · `issued` · `denied` · `failed` · `expired`；后四个为终态。每个脚本开头先做惰性过期（`pending` / `claimed` 且 `now ≥ exp` ⇒ `expired`）。

| 从 | 事件 | 到 | 守卫 |
| --- | --- | --- | --- |
| — | device/auth 成功 | `pending` | — |
| `pending` | 用户 U lookup | `claimed`（`cuntil=min(now+300 s, exp)`） | `now < exp` |
| `claimed` | 认领者再次 lookup（续租、签发新句柄）；他人 lookup（接管） | `claimed` | 接管须 `cuntil < now` |
| `claimed`（或 `auntil < now` 的 `approving`） | BeginApprove | `approving`（`auntil=now+30 s`、`anonce`、`att+1`） | 认领者、句柄、会话匹配 ∧ `exp−now ≥ 30 s` ∧ `att < 3` |
| `approving` | RecordConsent | `approving`（写 `crid`、`sub`，加入集合） | `anonce` |
| `approving` | 代驱链成功 | `approved` | `anonce` |
| `approving` | H9j 之前确定的可重试失败；或 H9j 首次即明确非 302 且撤销 204 | `claimed`（`att ≥ 3` ⇒ `failed`） | `anonce` |
| `approving` | 校验不匹配 / login skip / 客户端不可用 / `att=1` 时 device accept 400 | `failed` | `anonce` |
| `approving` | H9j 结果未知且重试仍非 302 或仍未知；H9j 明确非 302 但撤销失败；`att>1` 时 device accept 400 | `unconfirmed` | `anonce` |
| `claimed`（或租约过期的 `approving`） | 认领者拒绝 | `denied`；有 `crid` 时随后撤销，成功则移出集合 | 句柄、会话匹配 |
| `pending` / `claimed` | `now ≥ exp`；`slow_down` 超过 30 次；H2 刷新发现客户端不可用 | `expired` / `failed` / `failed` | — |
| 已批准类 | 兼容层看到的 Hydra 结果 | 见 §10.5.4 | — |
| 集合中任一非 `issued` 状态 | 回收器在 `exp + 60 s` 处理 | 按 `crid` 撤销；非终态 → `expired`，`denied` / `failed` 不变 | 抢到 ZREM ∧ `crid` 非空 |

**未兑换集合**的成员资格与状态分开管理：RecordConsent 时加入；只在五种情况移出——签发成功、Hydra 对已批准流程返回 `invalid_grant`、按 `crid` 撤销成功、H9j 之前的回退（Hydra 侧没有完成的同意）、回收器认领。带 `crid` 的 `denied` / `failed` / `expired` 在撤销成功前一直留在集合里。

流程定位：lookup 用 `uc` 索引，approve / deny 用 `fh` 索引，令牌请求用 `dc` 索引。

Lua 脚本（`hydra_device_store.go`、`hydra_device_decision_store.go`，`now` 以 ARGV 毫秒传入）：`deviceFlowCreateScript`（`OK` / `UC_COLLISION`）、`deviceFlowClaimScript`（`CLAIMED_NEW`、`CLAIMED_RENEWED`、`TAKEN`、`EXPIRED`、`EXPIRED_OWN`、`HANDLED_OWN`、`IN_PROGRESS_OWN`、`MISSING`）、`deviceFlowBeginApproveScript`、`deviceFlowRecordConsentScript`、`deviceFlowFinishApproveScript`（`approved` / `unconfirmed` / `revert` / `failed`；`ALREADY_ISSUED` 按成功处理）、`deviceFlowDenyScript`、`deviceFlowPollScript`、`deviceFlowSettleScript`、`deviceFlowReapScript` / `deviceFlowMarkExpiredScript`、`deviceFlowRequeueScript` / `deviceFlowRemoveUnredeemedScript`、客户端停用与失败标记脚本、限流的预占 / 释放脚本。Claim 在脚本内 `GET uc` 得 fid 再拼出 flow key，该 key 没有在 KEYS 中声明，只适用于单节点 Redis（当前部署与测试都是单节点），将来改集群必须改写。

Redis 不可用时一律失败关闭（503）。仓库 compose 未设 `maxmemory-policy`（默认 `noeviction`）；方案不依赖淘汰策略：热键都有 TTL，未兑换集合由回收器清空，内存打满表现为写入报错（503），不会静默丢键。

#### 10.5.9 回收器与 crid 键

`StartDeviceFlowReaper`（`hydra_device_reaper.go`），启动开关 `enabled=true` 时启动，由 `application.stopWorkers` 等待退出，**不受运行时总开关影响**。每 `reaper_interval_seconds`（60 s）一轮：

1. `ZRANGEBYSCORE unredeemed -inf (now − reaper_grace)` 取最多 100 个 fid。
2. 对每个 fid 执行 `deviceFlowReapScript`：先 ZREM 抢占（多实例只处理一次），仅当抢到、`st≠issued` 且 `crid` 已知时返回 `REVOKE`（flow 已过期时取 crid 键）。
3. `RevokeHydraConsentSessionByID(crid)`（期望 204）；失败则以 score = now 重新加入、crid 键续到 7 天，下一个宽限期后再试。
4. 成功后 `deviceFlowMarkExpiredScript`：删 crid 键，非终态置 `expired`，`denied` / `failed` 不变；记 `reaped`。

为什么要宽限期之后的回收：Hydra 在 `exp` 后拒绝兑换迟到的批准，但**不删**授权会话，清理服务也只删设备码行；没有回收器，「批准了却从没兑换」的流程会一直留在用户的「已授权应用」和 webhook 推送范围里。代价是「交出了令牌但结算失败」时会撤销已交出的令牌（§10.5.4）。

为什么要单独的 crid 键：flow HASH 只活 `expires_in + record_grace_seconds`。如果撤销一直失败超过这段时间（Hydra admin 长时间不可用），回收器只靠 flow 就找不到要撤销的授权。crid 键比 flow 多活 7 天，并在每次撤销失败时续期，所以 7 天只限制「回收器完全停摆」的时长；fid 离开未兑换集合的每条路径都同时删除它。选它而不把 crid 编进 ZSET 成员，是为了让成员保持 fid，已有的 ZREM 调用方与多实例抢占都不用改。键名直接用 fid（服务端随机、非秘密），值里的 crid 也不是凭据（撤销要 Hydra admin）。

#### 10.5.10 用户码、限流与暴力破解预算

`normalizeDeviceUserCode`（`hydra_device_codes.go`）：全角 U+FF01–U+FF5E 映射为 ASCII，U+3000 映射为空格；ASCII 转大写；删除空白以及 `-`、`_`、`.`、U+2010–U+2015、U+2212、U+30FC；长度恰为 `user_code_length` 且每个字符都在字母表中才接受，否则 `malformed_code`（不计预算）。字母表 `BCDFGHJKLMNPQRSTVWXZ`（20 个辅音：纯字母不用切键盘，无元音不拼词，无 0/O/1/I），8 位（约 34.58 bit），TTL 10 min，显示为 `XXXX-XXXX`。`sanitizeDeviceLabel`：删除 Unicode Cc 与 Cf（含零宽与双向覆盖字符），连续空白合并为一个空格，截断到 64 rune，trim。

限流是固定窗口（INCR + 首次 PEXPIRE），上限只在 YAML `oauth2.device_flow.limits`（§10.6.1）。键前缀 `haruki:rate-limit:oauth2-device:`：

| Key | 窗口 | 默认上限 | 类型 | 超限 |
| --- | --- | --- | --- | --- |
| `auth-attempt:unknown-client` | 10 min | 6000 | 只告警 | 记 `auth_unknown_client_warn` |
| `auth-attempt:client:{hx}` | 10 min | 10 × 该客户端 `maxCodesPer10m` | 只告警 | 记 `auth_attempt_client_warn` |
| `auth-issued:global:public` / `…:confidential` | 10 min | 各 600（之和 ≤ `auth_issued_global_per_10m` 1200；各到 300 时记 `auth_issued_global_warn pool=…`） | 公开客户端请求 Hydra 前预占，非 200 时释放。机密客户端在 Hydra 返回 200 后预占。 | 429 `temporarily_unavailable` |
| `auth-issued:client:{hx}` | 10 min | 客户端 `maxCodesPer10m`（默认 60） | 预占时机与对应的全局池相同 | 同上 |
| `lookup:user:{hx}` | 10 min | 30 | 计数 | 429 `rate_limited` |
| `lookup-fail:user:{hx}` | 10 min | 5 | 预占，认领成功释放 | 429 `rate_limited` |
| `lookup-fail:user-day:{hx}` | 24 h | 20 | 预占，认领成功释放 | 429 `rate_limited` |
| `lookup-fail:global` | 10 min | **150 硬上限**（50 时记 `lookup_fail_global_warn`） | 查找共享索引前检查，只计失败的新查找 | 429 `rate_limited` |
| `decision:user-day:{hx}` | 24 h | 20 | 计数（approve + deny） | 429 `rate_limited` |
| 流程 `att` | 流程生命周期 | 3 | Lua | `failed`，502 `approval_failed` |
| 流程 `ivl` / `sdn` | 每次轮询 | 初始 5 s，早到 +5 s（保持），上限 60 s，容差 1 s；`pending` / `claimed` 时早到超过 30 次 ⇒ `failed` | Lua | 400 `slow_down` |

`Retry-After` 取超限 key 的剩余 TTL（至少 1 s）；每个告警只在计数恰好等于阈值时记一次。公共客户端的 `client_id` 任何人都能冒用，公共池与机密池分开后，冒用最多耗尽公共池，不影响机密客户端。边缘不做按路径或按 IP 的限流，设备侧两个 POST 也不需要边缘豁免；CDN 对 `/api/oauth2/*` 设「不缓存」只作兜底。

暴力破解预算（期望命中须 ≤ 1 次 / 年，启动校验）：

| 量 | 取值 |
| --- | --- |
| 码空间 S / 每年 10 分钟窗口数 W | 20^8 = 2.56×10^10 / 52,560 |
| 同时存活的码 N_live | ≤ (⌈TTL / 600 s⌉ + 1) × 1200 = 2400 |
| 每年失败查询 G | ≤ 150 × 52,560 = 7.884×10^6（成功不耗全局预算，格式错误不算猜测） |
| 最坏期望 | G × N_live / S ≈ **0.74 次 / 年**；实际 N_live ≈ 20 时约 6.2×10^-3 次 / 年 |
| 攻击成本 | 每账号每天最多 20 次失败 ⇒ 打满 G 每天至少约 1,080 个新账号；触发全局熔断需每 10 min 30 个账号。Kratos 注册不限一次性邮箱（只要求验证邮箱），所以熔断的 DoS 成本很低，告警必须有人值守 |
| 命中后果 | 攻击者只能用**自己的账号**批准陌生人的设备（设备会显示「已授权为 <攻击者>」），拿不到受害者账号 |
| DoS 杠杆（接受） | 全局熔断只阻断 lookup ≤ 10 min；device/auth、轮询和已认领流程的批准不受影响 |
| 设备码 | `hdc` 256 位、`ory_dc_` 不出服务端，不可暴力破解 |
| Hydra 行数 / 轮询上界 | 稳态 ≤ 约 16k 行（约 19 MB）；转发到 Hydra 的轮询 ≤ N_live / 4 s = 600 次 / 秒，实际 < 5 次 / 秒 |

启动校验公式：`52560 × lookup_fail_global_per_10m × (⌈user_code_ttl / 600 s⌉ + 1) × auth_issued_global_per_10m / len(charset)^length > 1.0` 即拒绝启动。默认 ≈ 0.74；默认限额下 TTL 超过 10 min 时系数至少为 3（≈ 1.11），会拒绝启动，延长 TTL 必须同时调低限额。

#### 10.5.11 scope 策略、审计与日志

- **scope 策略**（`hydra_device_policy.go`，device/auth 与每次 H2 刷新时执行）：`scope` 非空且都已为该客户端登记，并 ⊆ {`openid`, `profile`, `offline_access`, `user:read`, `bindings:read`, `game-data:read`, `station:room:write`} ∪（公共客户端且 `allow_write` 时加 `game-data:write`）；**必须含** `user:read`；含 `email` ⇒ `invalid_scope`；带 `audience` ⇒ `invalid_request`。`station:room:write` 公共与机密客户端都可以申请，不需要 `allow_write`。管理端客户端校验见 oauth2-integration §10。
- **审计**：浏览器端点用 `WriteUserAuditLog`，签发用 `WriteSystemLog`；device/auth 量大，不写审计行，只写结构化日志。元数据始终含 `clientID`、`deviceFlowID`，从不含任何码。

| action | 时机 | 额外元数据 |
| --- | --- | --- |
| `user.oauth.device.claim` | lookup 认领成功 | `scopes` |
| `user.oauth.device.approve` | approve 结束（成功或失败） | `result`、`reason`、`scopes`、`label`、`consentRequestId`、`attempt` |
| `user.oauth.device.deny` | deny 成功 | `reason` |
| `user.oauth.device.token_issued` | 兼容层交出令牌（actor 匿名，target = 认领者） | — |
| `user.oauth.authorization.revoke_consent` | 按设备撤销 | `consentRequestId` |

- **结构化日志**统一为 `oauth2_device event=<e> fid=… cid=… [stage=… reason=… status=… hydra_error=…]`，`<e>` ∈ {`authorize`, `poll`, `lookup_fail`, `lookup_conflict`, `lookup_fail_global_warn`, `claim`, `approve`, `deny`, `phishing_signal`, `chain_error`, `login_skip_unexpected`, `unconfirmed`, `poll_slow_down`, `token_issued`, `token_after_terminal`, `settle_failed`, `reaped`, `charset_mismatch`, `ttl_mismatch`, `auth_issued_global_warn`, `auth_unknown_client_warn`, `auth_attempt_client_warn`}。
- **永不记录**：Cookie 容器内容、`Set-Cookie`、`Location` / `redirect_to`、challenge、verifier、`user_code`、`hdc`、`ory_dc_`、`flowHandle`、Hydra device/auth 的响应体。访问日志按 `utils/redact` 脱敏 `user_code` / `device_code` 查询参数、`userCode` / `deviceCode` / `flowHandle` JSON 字段，以及 `ory_at_` / `ory_rt_` / `ory_ac_` / `ory_dc_` / `hdc_` / `dfh_` 字面量。

#### 10.5.12 安全要点

| 威胁 | 主要措施 | 残余风险 |
| --- | --- | --- |
| 用户码暴力破解（RFC 8628 §5.1） | 20^8 码空间、10 min TTL；先登录；统一 `invalid_code`；三档失败预算在读索引前检查；首次 lookup 即认领；启动预算校验 | 最坏约 0.74 次 / 年，只造成账号混淆 |
| 设备码暴力破解（RFC 8628 §5.2） | `hdc_` 256 位；`ory_dc_` 密封不出服务端；Hydra 直连换不了 `hdc_` | 无 |
| 仿冒地址与标签（RFC 8628 §5.3） | 固定第一方短地址；只有管理员开通的客户端能发起；审核卡信息来自管理端登记；标签清洗并标为「应用自述」按纯文本渲染 | 用户不核对域名仍可能在仿冒站泄露密码（所有 OAuth 流程共有） |
| 远程钓鱼与非可视化传码（RFC 8628 §5.4、§5.7） | 接入方契约要求只在本机展示代码、回显账号名、标签不含个人标识；页面不自动提交；审核卡展示客户端、风险着色、时间、固定警告与代码核对，必须勾选确认（后端校验 `acknowledged`）；「不是我发起的」记 `phishing_signal`；`email` 永不授予；`remember=false`；按设备撤销；每账号每天 20 次决定 | 服务端无法强制接入方遵守；`station:room:write` 对所有登记了它的客户端开放，公共客户端 `haruki-client` 的 `client_id` 任何人都能冒用：攻击者可诱骗用户授权，从而以受害者的身份向 Station 提交车牌。影响限于提交车牌（审核卡与同意页红色提示），受害者可以按设备或按应用撤销，Station 可以按 `user_id` 封禁 |
| 会话窥视、抢先批准（RFC 8628 §5.5） | 首次 lookup 认领（用户、Kratos 会话哈希、句柄，租约 300 s）；只能由认领者在同一会话批准；设备必须回显「已授权为 <name>」 | 抢先者成功时受害者需要重新开始，账号不受影响 |
| 非机密客户端被冒用与匿名洪泛（RFC 8628 §5.6） | 公共客户端默认只读、永不显示「官方」；每客户端配额；公共池与机密池分开；未知客户端只计告警；只有签发预占能拒绝，错误 secret 在 H3 后立即释放 | 被冒用的公共客户端（或公共池）最多被阻断 10 min |
| 浏览器端点 CSRF、点击劫持、重复提交；按设备撤销越权 | 只收 JSON（415）；Origin 允许名单（403）；句柄只在 JSON 中；approve 须重新提交匹配的 `userCode`；`/device` 在 iframe 内不渲染审核卡；BeginApprove CAS + `anonce`；按设备撤销先匹配本人授权，否则 404 且不调用 Hydra | 没有响应头级的 `frame-ancestors` |
| 代驱链的 SSRF / 开放跳转与凭据泄漏 | 不跟随重定向；只改写一种 URL；前端 Location 只解析不请求；响应体上限；整链超时；容器、challenge、verifier 不返回浏览器、不记日志 | 无 |
| Redis 被读取或篡改；码进入日志或 URL | 键名只有 HMAC，启动时拒绝空密钥；`ory_dc_` 密封；日志脱敏；页面读取后立即清除查询串；前端统计去掉敏感参数 | 密钥本身泄漏；有写权限者可让流程失败；前端托管方的访问日志可能记录首次请求的 `?user_code=` |
| Hydra 行为随版本变化 | 代驱链依赖未文档化的 Cookie / 重定向机制，由真实 Hydra 集成测试在每次升级前验证（§11.3） | — |

### 10.6 设备授权：配置与开关

本节是后端的配置参考。生产上线、监控告警与回滚手册属于运维文档，不在本仓库。部署配置（compose 环境变量、清理服务）见 §11.3；Oathkeeper 规则见 §9.1。

#### 10.6.1 后端配置与启动校验

`config.OAuth2DeviceFlowConfig`，YAML `oauth2.device_flow`（`haruki-toolbox-configs.example.yaml` 有逐键注释的示例块，默认值在 `config/defaults.go`）：

| 分组 | 键（默认值；env） |
| --- | --- |
| 开关与地址 | `enabled`（`false`；`OAUTH2_DEVICE_FLOW_ENABLED`）、`client_allowlist`（`[]` = 所有持有设备授权许可的客户端；`OAUTH2_DEVICE_FLOW_CLIENT_ALLOWLIST`，CSV）、`verification_url`（空 ⇒ `{user_system.frontend_url}/device`；`OAUTH2_DEVICE_FLOW_VERIFICATION_URL`）、`hydra_issuer_url`（空 ⇒ `oauth2.hydra_browser_url`；`OAUTH2_DEVICE_FLOW_HYDRA_ISSUER_URL`）、`allowed_origins`（空 ⇒ `[origin(user_system.frontend_url)]`；`OAUTH2_DEVICE_FLOW_ALLOWED_ORIGINS`，CSV；启用时这些来源同时是会话守卫的受信任页面，见 §6.3） |
| 用户码 | `user_code_charset`（`BCDFGHJKLMNPQRSTVWXZ`）、`user_code_length`（`8`）、`user_code_ttl`（`"10m"`，Go duration）；env `OAUTH2_DEVICE_FLOW_USER_CODE_*`，与 Hydra 同源（§12.9） |
| 时序（无 env） | `min_poll_interval_seconds: 5`、`claim_ttl_seconds: 300`、`approve_lease_seconds: 30`、`approval_timeout_seconds: 15`、`min_remaining_seconds_to_approve: 30`、`max_approve_attempts: 3`、`record_grace_seconds: 1800`、`reaper_interval_seconds: 60`、`reaper_grace_seconds: 60` |
| `limits`（无 env） | `auth_attempt_unknown_client_warn_per_10m: 6000`、`auth_attempt_client_warn_multiplier: 10`、`auth_issued_global_per_10m: 1200`、`auth_issued_public_per_10m: 600`、`auth_issued_confidential_per_10m: 600`、`auth_issued_client_default_per_10m: 60`、`lookup_user_per_10m: 30`、`lookup_fail_user_per_10m: 5`、`lookup_fail_user_per_day: 20`、`lookup_fail_global_per_10m: 150`、`decision_user_per_day: 20`、`max_slow_down: 30`、`max_interval_seconds: 60` |

compose 总会设置 7 个 backend `OAUTH2_DEVICE_FLOW_*` 变量（空串也算设置），会覆盖 YAML 的同名键（§11.3）。启动校验 `validateOAuth2DeviceFlowConfig`（`internal/bootstrap/validate.go`，只在 `enabled=true` 时执行）：

1. Hydra public / admin / browser URL 都已配置，Redis 已配置；issuer URL 与验证 URL 是绝对 `https` 地址（`http` 只允许 localhost / 127.0.0.1）；`allowed_origins` 每项都是纯源；`client_allowlist` 不含空值。
2. 字母表只含 `A-Z0-9`、不重复、至少 8 个字符（Hydra schema 的下限）；`user_code_length` 在 6–12。
3. 所有 limits 与时序值 > 0；`auth_issued_public_per_10m + auth_issued_confidential_per_10m ≤ auth_issued_global_per_10m`；`min_poll_interval_seconds ≤ max_interval_seconds`。
4. `approval_timeout_seconds + 10 < approve_lease_seconds`，且 `min_remaining_seconds_to_approve ≥ approval_timeout_seconds`。
5. `user_code_ttl` 可解析且在 1–30 min，并通过 §10.5.10 的预算公式。
6. `user_system.session_sign_token`（env `SESSION_SIGN_TOKEN`）trim 后至少 16 个字符。

**`session_sign_token` 是什么**：它**不是**会话签名密钥（`NewSessionHandler` 忽略该参数，登录会话由 Kratos 管理），现在唯一的用途是 Redis 键名里邮箱、QQ 等标识的 HMAC 化名密钥，设备流程的 `hx` 也用它。设置或更改它只会让当时进行中的邮箱验证码、QQ 验证码与设备流程作废、限流计数归零，**不会让任何人掉登录**。已经发出、还没有使用的找回邮件也会作废，重新要一封即可。所以在首次启用设备授权时生成写入，之后不再更改、不打印。

#### 10.6.2 开关层级与运行时总开关

| 层级 | 怎么改 | 需重启 | 关闭时的效果 |
| --- | --- | --- | --- |
| 运行时总开关 `oauth2DeviceFlowEnabled` | `PUT /api/admin/config/runtime`（需二次认证） | 否，最多 1 s 后生效 | device/auth `unauthorized_client`；lookup / approve / deny 403 `feature_disabled`；兼容层对 `hdc_` 回答 `expired_token`；非设备授权许可与回收器不受影响 |
| 启动开关 `OAUTH2_DEVICE_FLOW_ENABLED` | 改 env 后重启 backend | 是 | 同上；另外回收器不启动 |
| 客户端允许名单 `OAUTH2_DEVICE_FLOW_CLIENT_ALLOWLIST` | 同上（CSV） | 是 | 名单外客户端 `unauthorized_client`；空 = 全部持有许可的客户端 |
| 单个客户端的设备授权许可 / 配额；停用客户端 | 管理端（JSON Patch；停用时逐 subject 撤销） | 否 | 只影响该客户端，客户端缓存最多 5 s 后生效；停用还拦截已批准流程的兑换并撤销已有授权会话（见 §10.4） |

生效 = 启动开关 ∧ 运行时总开关。运行时总开关是三态：明确开；明确关（`false` **或字段缺失**）；读取出错（503）。字段缺失视为关闭，使开关在状态丢失时失败关闭：Redis 运行时键丢失时种子快照来自启动配置（没有该字段）；Redis 以 `--save 60 1` 持久化，崩溃前 60 s 内的 `PUT false` 可能丢失；旧镜像修改运行时配置时会丢掉该字段。三种情况都回到「关」，不会悄悄重新打开在钓鱼事件中关掉的开关。`Active(ctx)` 把**成功**读取的结果缓存 1 s（出错不缓存），避免匿名洪泛拖住同一把锁后面的私有 API 鉴权。已签发的设备令牌在开关关闭后仍然有效，需要时按授权会话或按客户端撤销。

#### 10.6.3–10.6.5 上线、监控与回滚

这三部分是生产运维手册，维护在私有的运维文档中，不在本仓库。与代码相关的约束都已写在本文其他章节：Hydra 与 backend 的用户码变量必须同时生效（§12.9），发现文档必须指向后端（§12.10），客户端管理必须用 JSON Patch 与逐 subject 撤销（§12.7、§12.8）。

#### 10.6.6 升级 Ory 前

代驱链依赖 Hydra 未文档化的 Cookie 与重定向行为（§10.5.1）。修改 `ORY_VERSION` 前，在待部署的 commit 上对当前版本与目标版本各跑一遍真实 Hydra 集成测试（§11.3），全部通过才能升级；`chain_error` 在升级后出现时，先关闭运行时总开关（§10.6.2）再排查。

## 11. 当前配置层面对 Ory 的约束

### 11.1 Kratos 相关

核心配置项：

- `user_system.auth_provider`
- `user_system.kratos_public_url`
- `user_system.kratos_admin_url`
- `user_system.kratos_request_timeout_seconds`
- `user_system.kratos_session_header`
- `user_system.kratos_session_cookie`
- `user_system.kratos_auto_link_by_email`（默认 `false`，见 §8.1）
- `user_system.kratos_auto_provision_user`

环境变量覆盖项：

- `KRATOS_PUBLIC_URL`
- `KRATOS_PUBLIC_BASE_URL`
- `KRATOS_ADMIN_URL`
- `KRATOS_ADMIN_BASE_URL`
- `KRATOS_REQUEST_TIMEOUT_SECONDS`
- `KRATOS_SESSION_HEADER`
- `KRATOS_SESSION_COOKIE`
- `KRATOS_AUTO_LINK_BY_EMAIL`
- `KRATOS_AUTO_PROVISION_USER`
- `KRATOS_BROWSER_URL`（`user_system.kratos_browser_url`，浏览器访问 Kratos 的地址，只用于登录事务；compose 设为 `KRATOS_PUBLIC_BASE_URL`）

登录后钩子只在 compose 里配置（`SELFSERVICE_FLOWS_LOGIN_AFTER_*`），不写在 `kratos.yml` 中，见 §10.2.2。

改密码（`selfservice.flows.settings.after.password.hooks`）和找回账号（`selfservice.flows.recovery.after.hooks`）都带 `revoke_active_sessions`：完成后该账号在其他设备上的 Kratos session 全部失效，当前会话保留。找回账号在后端接受该次找回后就会执行，早于设置新密码；`recovery.after.hooks` 的顺序不能颠倒，否则被拒绝的找回也会让其他设备退出。这只影响浏览器和直接使用 Kratos session 的客户端；已授权的 OAuth2 客户端仍用各自的令牌，要断开需在授权管理里撤销。这两段是 Kratos 自己的配置，更新后端不会改变已部署的 `kratos.yml`。

#### 11.1.1 Sign in with Apple

Kratos 的 Apple provider 配置位于 `external/kratos/kratos.yml`，claim mapper 位于
`external/kratos/oidc.apple.jsonnet`。Apple 登录完成后仍由 Kratos 创建会话，Backend 和
Oathkeeper 的会话验证方式不变。

在 Apple Developer 后台完成以下配置：

1. 创建并启用 **Sign in with Apple** 的 App ID。
2. 创建 **Services ID**；该 Identifier 是 `KRATOS_OIDC_APPLE_CLIENT_ID`，不是 Bundle ID。
3. 在 Services ID 的 Web Authentication 配置中登记：
   - Domain：`KRATOS_PUBLIC_BASE_URL` 的主机名，例如 `toolbox-auth.example.com`
   - Return URL：`https://<Kratos 公网域名>/self-service/methods/oidc/callback/apple`
4. 创建启用了 Sign in with Apple 的私钥，并记录 Team ID 和 Key ID。

部署环境需要设置：

- `KRATOS_OIDC_APPLE_CLIENT_ID`
- `KRATOS_OIDC_APPLE_TEAM_ID`
- `KRATOS_OIDC_APPLE_PRIVATE_KEY_ID`
- `KRATOS_OIDC_APPLE_PRIVATE_KEY`（完整 `.p8` PEM，包含首尾标记）

`.env` 支持用单引号保存多行 PEM，例如：

```dotenv
KRATOS_OIDC_APPLE_PRIVATE_KEY='-----BEGIN PRIVATE KEY-----
<private key content>
-----END PRIVATE KEY-----'
```

真实私钥不得提交到仓库。Apple 浏览器回调使用 `form_post`，因此 provider 的 `id` 必须保持
为 `apple`，不可改成自定义值。Mapper 只接受 Apple 标记为已验证的邮箱；Apple 的隐藏邮箱
（Private Relay）也可以正常使用。前端无需硬编码 provider 列表，应渲染 Kratos login /
registration flow 中 `method=oidc`、`provider=apple` 的 UI node。

#### 11.1.2 邮件模板

Kratos 发出的邮件（邮箱验证码、找回账号验证码，以及登录 / 注册验证码）与 Backend 自己发出的
邮件共用同一个版式，模板位于 `external/kratos/courier-templates/`，由
`internal/platform/mailtemplate` 生成（见该包的 `kratos.go`），不要手改。改动版式或文案后执行：

```bash
UPDATE_KRATOS_TEMPLATES=1 go test ./internal/platform/mailtemplate -run TestKratosCourierTemplatesAreGenerated
```

Kratos 通过 `courier.template_override_path`（compose 中为 `COURIER_TEMPLATE_OVERRIDE_PATH`）
读取这个目录；目录中缺少的模板会回退到 Kratos 内置模板。Kratos 在进程内缓存已加载的模板，不会热加载
模板文件的改动。

### 11.2 Auth Proxy / Oathkeeper 相关

核心配置项：

- `user_system.auth_proxy_enabled`
- `user_system.auth_proxy_trusted_header`
- `user_system.auth_proxy_trusted_value`
- `user_system.auth_proxy_previous_trusted_value`（只在更换密钥期间设置，见 §3.2）
- `user_system.auth_proxy_subject_header`
- `user_system.auth_proxy_name_header`
- `user_system.auth_proxy_email_header`
- `user_system.auth_proxy_email_verified_header`
- `user_system.auth_proxy_user_id_header`
- `user_system.auth_proxy_session_header`
- `user_system.trusted_browser_origins`（见 §6.3）

其中 `auth_proxy_session_header` 现在是运行必需项，不再是可选项。

部署层面还有两项与 Auth Proxy 直接相关：

- `BACKEND_ENABLE_TRUST_PROXY`（默认 `false`）
- `BACKEND_TRUSTED_PROXIES`

backend 位于 Oathkeeper 之后，`c.IP()` 取到的是 Oathkeeper 的地址而不是真实客户端。
只有在开启 trust proxy **并且**把 `BACKEND_TRUSTED_PROXIES` 精确设为边缘代理地址
（IPv4 写 `/32`、IPv6 写 `/128`）时，`X-Forwarded-For` 才会被采信。

**不要填 Docker、LAN 或 Tailscale 网段。** 那等于信任该网段内的每个容器和节点，
其中任何一个都能伪造 `X-Forwarded-For`。不确定边缘代理地址时就保持 `false`：
限流会退化成按 Oathkeeper 这一个地址计数，粗糙但不会被绕过。代价是所有用户共用每一项按地址计数的限额，
正常访问也会互相挤占，所以关闭时后端启动会记一条警告；生产环境应当开启。
开启后若 `BACKEND_TRUSTED_PROXIES` 为空、含空值或填了网段（不是 `/32`、`/128`），
或 `BACKEND_PROXY_HEADER` 为空，backend 会拒绝启动。

### 11.3 Hydra 相关

核心配置项：

- `oauth2.provider`
- `oauth2.hydra_public_url`
- `oauth2.hydra_browser_url`
- `oauth2.hydra_admin_url`
- `oauth2.hydra_client_id`
- `oauth2.hydra_client_secret`
- `oauth2.hydra_request_timeout_seconds`
- `oauth2.hydra_grant_store_url`（见下）
- `oauth2.enforce_fresh_login`（§10.2）
- `oauth2.remember_login_session`（§10.2.1）
- `oauth2.login_transactions`、`idp.db_url`、`idp.login_hook_token`（§10.2.2）
- `oauth2.first_party_clients`、`oauth2.linked_logout`（§10.2.3）

环境变量覆盖项：

- `HYDRA_PUBLIC_URL`
- `HYDRA_PUBLIC_BASE_URL`
- `HYDRA_BROWSER_URL`
- `HYDRA_ADMIN_URL`
- `HYDRA_ADMIN_BASE_URL`
- `HYDRA_CLIENT_ID`
- `HYDRA_CLIENT_SECRET`
- `HYDRA_REQUEST_TIMEOUT_SECONDS`
- `HYDRA_GRANT_STORE_URL`
- `OAUTH2_ENFORCE_FRESH_LOGIN`（compose 总会设置，默认 `false`）
- `OAUTH2_REMEMBER_LOGIN_SESSION`（同上）
- `OAUTH2_LOGIN_TRANSACTIONS`（同上）
- `OAUTH2_FIRST_PARTY_CLIENTS`（逗号分隔；compose 总会设置，默认为空）
- `OAUTH2_LINKED_LOGOUT`（compose 总会设置，默认 `false`）
- `IDP_DB_URL`、`IDP_LOGIN_HOOK_TOKEN`（空串视为未设置）

#### 公开客户端强制 PKCE

`external/hydra/hydra.yml` 设置了 `oauth2.pkce.enforced_for_public_clients: true`。Hydra 默认不强制，公开客户端不带
`code_challenge` 也能换到令牌，与接入文档不符。机密客户端、刷新令牌与设备授权不受影响。

把这项同步到实际部署前，先确认每个 `token_endpoint_auth_method` 为 `none` 的 client 都在授权请求里发送
`code_challenge` 与 `code_challenge_method=S256`；没有发送的 client 在 Hydra 重启后会立刻无法登录。

#### 设备授权（RFC 8628）的部署配置

设备授权只通过 compose 环境变量配置，`external/hydra/hydra.yml` 不写任何设备相关的键（只有一段说明注释）。`.env.example` 在 `HYDRA_PUBLIC_BASE_URL` 之后有 10 个键：

| 键 | 示例值 | 去向 |
| --- | --- | --- |
| `DEVICE_FLOW_USER_CODE_LENGTH` | `8` | Hydra `OAUTH2_DEVICE_AUTHORIZATION_USER_CODE_LENGTH` 与 backend `OAUTH2_DEVICE_FLOW_USER_CODE_LENGTH` |
| `DEVICE_FLOW_USER_CODE_CHARSET` | `BCDFGHJKLMNPQRSTVWXZ` | Hydra `OAUTH2_DEVICE_AUTHORIZATION_USER_CODE_CHARACTER_SET` 与 backend `OAUTH2_DEVICE_FLOW_USER_CODE_CHARSET` |
| `DEVICE_FLOW_USER_CODE_TTL` | `10m` | Hydra `TTL_DEVICE_USER_CODE` 与 backend `OAUTH2_DEVICE_FLOW_USER_CODE_TTL` |
| `DEVICE_FLOW_POLLING_INTERVAL` | `5s` | Hydra `OAUTH2_DEVICE_AUTHORIZATION_TOKEN_POLLING_INTERVAL`（后端下发 `max(interval, 5)`） |
| `OAUTH2_DEVICE_FLOW_ENABLED` | `false` | backend 启动开关；还须打开运行时开关 `oauth2DeviceFlowEnabled` |
| `OAUTH2_DEVICE_FLOW_CLIENT_ALLOWLIST` | 空 | backend；CSV，空 = 所有持有设备授权许可的客户端 |
| `OAUTH2_DEVICE_FLOW_ALLOWED_ORIGINS` | 空 | backend；CSV，空 = `origin(FRONTEND_URL)`。不要把 `oathkeeper.yml` 的占位 CORS 列表抄进来 |
| `HYDRA_DEVICE_JANITOR_GRACE` | `"1 hour"` | 清理服务：只删过期超过该时长的行 |
| `HYDRA_DEVICE_JANITOR_BATCH` | `5000` | 清理服务：每条 DELETE 最多删的行数 |
| `HYDRA_DEVICE_JANITOR_INTERVAL_SECONDS` | `3600` | 清理服务：两轮之间的间隔 |

`hydra` 服务另有 `URLS_DEVICE_VERIFICATION=${FRONTEND_PUBLIC_URL}/device`、`URLS_DEVICE_SUCCESS=${FRONTEND_PUBLIC_URL}/device/done`（代驱链只解析这两个 Location，从不请求），以及发现文档覆盖 `WEBFINGER_OIDC_DISCOVERY_DEVICE_AUTHORIZATION_URL=${BACKEND_PUBLIC_BASE_URL}/api/oauth2/device/auth`、`WEBFINGER_OIDC_DISCOVERY_TOKEN_URL=${BACKEND_PUBLIC_BASE_URL}/api/oauth2/token`。后者同时改变两份发现文档；`private_key_jwt` 的 audience 新旧令牌地址都接受，issuer、`authorization_endpoint` 不变。`backend` 服务另有 `OAUTH2_DEVICE_FLOW_HYDRA_ISSUER_URL=${HYDRA_PUBLIC_BASE_URL}`（与 `HYDRA_BROWSER_URL` 今天取值相同但语义不同，所以单独传入）。

Toolbox 使用公开 API 基址（`backend.backend_url`）作为 Hydra access token 的资源 audience，启动时必须配置该值。

硬性约束（`internal/architecture/ory_oidc_contract_test.go` 与 `config/compose_device_flow_test.go` 守护）：

- 用户码只用 LENGTH + CHARACTER_SET，**永远不要**再设 Hydra 的 user_code 熵预设（`..._ENTROPY_PRESET`）：Hydra schema 中二者是 `oneOf`。字符集与长度只改 `DEVICE_FLOW_USER_CODE_*`，Hydra 与 backend 同时生效（§12.9）
- 这 7 个 backend `OAUTH2_DEVICE_FLOW_*` 变量 compose 总会设置（空串也算设置），会覆盖 backend YAML 里 `oauth2.device_flow` 的同名键；要改就改 env
- Hydra 不加 `--dev`、不配 `serve.public.tls`，issuer 保持 https，`hydra.yml` 保持 `serve.cookies.same_site_mode: Lax`；**不设置 `URLS_SELF_PUBLIC`**（device accept 的 `redirect_to` 由 PublicURL 构造；将来必须设置时 `OAUTH2_DEVICE_FLOW_HYDRA_ISSUER_URL` 也改成同一 origin）
- 重建 `hydra` 容器会让所有客户端的令牌签发与刷新短暂中断，`hydra-migrate` 随之重跑（空操作），安排在公告过的低峰窗口

清理服务 `hydra-device-janitor`（`postgres:18-alpine`，复用 `HYDRA_DB_USER`，后端不持有 Hydra DSN）：

- Hydra 只在成功签发时删除设备码行，从不清理过期行；该服务每 `HYDRA_DEVICE_JANITOR_INTERVAL_SECONDS` 秒一轮，每批 `LIMIT ${HYDRA_DEVICE_JANITOR_BATCH}` 删除 `expires_at < (now() AT TIME ZONE 'UTC') - :'grace'::interval` 的行，直到一批不足 batch；每轮输出一行 `hydra-device-janitor: deleted=<n> remaining=<表行数>`，失败时输出 `hydra-device-janitor: delete failed` 并等下一轮
- `expires_at` 是按 UTC 写入的 `timestamp without time zone`，所以拿 UTC 墙钟比较；该列无索引，靠 `LIMIT` 限住单条语句的锁和耗时；宽限期 ≥ 1 h 且只删已过期的行，不影响进行中的流程
- command 必须是 `entrypoint: ["/bin/sh", "-c"]` 加单元素列表（`- |` 字面块），不得改成折叠写法（`>`），否则 SQL 引号会丢；脚本里的 `$` 一律写成 `$$` 交给容器内 shell；heredoc 用带引号的 `<<'SQL'`，结束符在块标量去缩进后位于第 0 列
- 改动后用 `docker compose config --quiet` 校验，并 grep 渲染结果里原样的 `expires_at < (now() AT TIME ZONE 'UTC') - :'grace'::interval`
- 清理服务停掉时，手动用 psql 在 `hydra` 库执行同一段 SQL（参数写成字面量 `interval '1 hour'`、`LIMIT 5000`），重复到返回值小于 5000

仓库的 `docker-compose.yml`、`external/hydra/hydra.yml` 与 `external/oathkeeper/access-rules.yml` 是部署配置的参考来源。同步到实际部署时，Hydra 与 backend 的字符集 / 长度变量必须在同一次 `up -d hydra backend` 中生效。

#### 整套身份服务的端到端测试

`internal/e2e`（build tag `identity_e2e`，普通 `go test ./...` 不编译它）对着真实运行的整套服务测试登录与授权：PostgreSQL、Redis、Kratos、Hydra、Oathkeeper（版本取自 `.env.example` 的 `ORY_VERSION`）、它们前面的身份入口（§11.4）和用当前代码构建的 backend。

```bash
external/e2e/stack.sh up      # 全新的数据库与随机密钥，构建 backend 并启动
go test -tags identity_e2e -count=1 ./internal/e2e
external/e2e/stack.sh down    # 失败时先用 stack.sh logs 看各服务日志
```

需要 Docker Compose 2.24.4 以上。`stack.sh` 启动的就是仓库的 `docker-compose.yml`，配置文件、环境变量和启动命令都不另写一份；`external/e2e/docker-compose.e2e.yml` 只去掉出站代理、换成临时数据库、加一个收验证码的邮箱（Mailpit），并把几个端口开在 `127.0.0.1` 上。域名都用 `.test`，测试程序代替边缘反向代理，把它们转到身份入口的端口，其他主机一律拒绝，不会碰到真实环境；不是经身份入口返回的响应会让测试失败。

覆盖的场景：

- 注册、邮箱验证码、密码登录与退出，经 Oathkeeper 访问受保护接口
- 没有会话、伪造身份头（经 Oathkeeper，以及直接访问 backend 端口）
- 还没有工具箱账号的用户能到达后端验证邮箱的接口（backend 在这里没有发信服务器和人机验证，验证码仍由 Kratos 发出）
- 开启 TOTP 后只输入密码不能访问，补上第二因素后可以
- 授权码加 PKCE 的完整流程（登录、同意、换令牌、校验 ID Token）、刷新、用 access token 读取资源
- 撤销授权后 access token 和 refresh token 都失效
- RP 发起的登出，以及已登录时的 `prompt=login`
- 登录事务（§10.2.2）：`prompt=login`、`max_age`、`acr_values=aal2` 与 `prompt=none`，换账号，绑定 TOTP 不算登录，登录页打开两次或在另一个浏览器打开，身份状态库不可用
- 第一方与第三方客户端（§10.2.3）：只有第一方得到自动同意和 `seiunx_auth`
- 联动登出（§10.2.3）：需要与不需要确认、ID Token 属于别人或同一用户更早的会话、同一会话的多次登录、强制下线，以及身份状态库或 Hydra 不可用
- 从其他页面、或不带来源提交登录表单
- 只供身份服务使用的内部路由在所有公开和已发布的端口上都不可达

登出与 `prompt=login` 的结果取决于 `OAUTH2_REMEMBER_LOGIN_SESSION`（§10.2.1）和 `OAUTH2_ENFORCE_FRESH_LOGIN`（§10.2），来源一项取决于 `IDENTITY_INGRESS_ORIGIN_CHECK`（§11.4）。登录事务与第一方客户端的测试只在 `OAUTH2_LOGIN_TRANSACTIONS=true` 时执行，`stack.sh` 这时会一并打开身份状态库与登录钩子，并列出两个第一方客户端；联动登出的测试还需要 `OAUTH2_LINKED_LOGOUT=true`。`stack.sh up` 从环境变量读取这些开关（当前 shell 导出的其他部署变量一律忽略），测试按实际启动的值判断；`prompt=login` 的预期集中写在 `TestPromptLogin` 开头，规则变了只改那里。

**没有真实前端，也没有真实浏览器。** 测试程序保存 cookie、跟随跳转，并发出前端页面会发的请求。因此 `SameSite`、CORS、前端页面本身、passkey、安全密钥和社交登录都不在覆盖范围内；设备授权见下一节。

GitHub Actions 的 `Identity end to end`（`.github/workflows/identity-e2e.yml`）在改动相关路径的 PR 上自动运行，也可以手动触发，默认设置跑一遍，登录时间检查与记住登录都打开并且来源检查为 `enforce` 时再跑一遍，登录事务与联动登出都打开时跑第三遍；它不属于 `CI OK`。修改 `.env.example` 的 `ORY_VERSION` 也会触发它，用新版本运行。

#### 真实 Hydra 集成测试（升级门禁）

`internal/modules/oauth2/hydra_device_live_test.go`（build tag `hydra_live`，普通 `go test ./...` 不编译它）在真实的 non-dev Hydra + Postgres 18 上走完整个设备流程，并复核 §10.5.1 记录的 Hydra 行为（失败消息以「§10.5.1」开头）。后端在测试进程内按正式路由表启动（Redis 用 miniredis、用户库用 SQLite），只有 Hydra 与它的 Postgres 是真的。`external/hydra/it/docker-compose.device-it.yml` 与仓库 `docker-compose.yml` 同构（https issuer + 明文 http、仓库的 `hydra.yml`、同一组设备环境变量），差别只有：用户码 1 分钟过期（让过期类子测试一分钟内跑完）、没有清理服务（测试从 `docker-compose.yml` 提取清理 SQL 自己执行）。端口只绑 `127.0.0.1`（14444 / 14445 / 15432）。子测试 `GoXOAuth2Sample` 运行的就是 [OAuth2 / OIDC 接入](oauth2-integration.zh-CN.md) §4A.8 的 Go 示例，并注入一次 503 验证外层退避；普通 `go test` 里的 `TestIntegrationDocGoSampleMatchesLiveTest` 保证文档与测试代码一致。 `hydra_login_live_test.go`（`TestHydraLoginLive`）用同一个 Hydra 复核 §10.2.1 依赖的登录会话与登出行为。

本地运行（每个版本各一遍，用完 `down -v`）：

```bash
export COMPOSE_FILE=external/hydra/it/docker-compose.device-it.yml
for v in v25.4.0 v26.2.0; do
  HYDRA_IT_VERSION=$v docker compose up -d --wait
  HYDRA_IT_VERSION=$v go test -race -tags hydra_live -count=1 -run 'TestHydra(DeviceFlow|Login|WithdrawnConsent)Live' -v ./internal/modules/oauth2
  docker compose down -v
done
```

单遍约 80 秒（子测试并行，耗时取决于等待过期的两项）。`HYDRA_IT_VERSION` 设置时测试会核对 Hydra `/version`，避免测到旧容器；其余 `HYDRA_IT_*` 变量（地址、DSN、issuer、前端地址、用户码寿命）默认值与 IT compose 一致，只在改端口时需要设置。GitHub Actions 的 `Device flow live`（`.github/workflows/device-flow-live.yml`，只能手动触发、不是必需检查）对两个版本各跑一遍；上线前与修改 `ORY_VERSION` 前都要在待部署的 commit 上跑通。

### 11.4 身份入口

身份入口（compose 服务 `identity-ingress`，配置在 `external/identity-ingress/`）是 Kratos public 与 Oathkeeper 前面的一层 Caddy 反向代理。它持有两者的宿主机端口 `KRATOS_PUBLIC_PORT` 与 `OATHKEEPER_PROXY_PORT`，公网请求都是 边缘代理 → 身份入口 → Kratos 或 Oathkeeper。compose 网络内的调用（Oathkeeper 与 backend 查询 Kratos session、backend 调用 Hydra、Kratos 就找回和设置变更询问与通知 backend，见 §8.3、§8.5）仍然直连，不经过它。

- Kratos 一侧检查改状态请求的 `Origin`，允许的来源默认是 `FRONTEND_PUBLIC_URL`。`IDENTITY_INGRESS_ORIGIN_CHECK` 默认为 `log`，只记录、不拦截。这与后端自己的来源检查（§6.3）互不替代：后者不看发给 Kratos 的请求
- 其余原样通过，`X-Forwarded-*` 不追加这一跳，§11.2 的可信代理设置不用改
- backend 可以另开一个只供身份服务使用的端口（`backend.internal_port`，环境变量 `BACKEND_INTERNAL_PORT`），缺省不开。它与身份入口的 4480 端口一样只在 compose 网络内使用，任何情况下都不得发布；Kratos 配有出站代理，它的 `NO_PROXY` 必须包含 `identity-ingress` 与 `backend`

在已有部署中启用、回滚、切换为 `enforce` 的步骤，以及规则、环境变量与测试见 [身份入口](../external/identity-ingress/README.md)。

## 12. 当前架构下的常见坑

### 12.1 忘记配置 `auth_proxy_session_header`

后果：

- backend 启动直接失败

原因：

- 管理员敏感操作需要会话级重认证 marker

### 12.2 Oathkeeper 没把 session id 注入 header

后果：

- backend 能启动
- 普通接口可能正常
- 管理端重认证相关逻辑会异常

### 12.3 只保留了 Kratos identity，没有同步本地用户映射

后果：

- Kratos 登录成功，但 backend 无法解析本地业务用户
- 表现为 identity unmapped / invalid user session

### 12.4 改动了 Hydra subject 规则但没兼容旧数据

后果：

- OAuth2 授权列表或 revoke 行为出现漏数据
- token introspection 解析不到本地用户

### 12.5 把 Kratos / Oathkeeper / Hydra 逻辑写散

后果：

- 同一种身份解析逻辑在多个模块里重复实现
- 后续改 header、改 subject、改 session 策略时容易漏

正确做法是尽量收敛在：

- `internal/platform/api/session_handler.go`
- `internal/platform/oauth2/...`
- `internal/modules/oauth2/...`

### 12.6 开了 trust proxy 却没限定可信代理

后果：

- `BACKEND_ENABLE_TRUST_PROXY=true` 而 `BACKEND_TRUSTED_PROXIES` 为空、含空值或填了网段
  （不是 `/32`、`/128`）时，backend 启动校验直接拒绝启动
- 若填的是单个地址但不是真正的边缘代理（例如某个容器或节点的 IP），该地址就能伪造
  `X-Forwarded-For`，经它转发的请求上所有以 IP 为键的限流、尝试计数、验证码次数上限全部失效，
  表面上一切正常，日志里的来源 IP 也「看起来对」

原因：

- 启动校验（`internal/bootstrap/validate.go` 的 `validateBackendConfig`）只拦得住空值和网段，
  拦不住填错的单个地址

见 §11.2。

### 12.7 用整体 PUT 更新 Hydra client

后果：

- 每次编辑、启停或轮换 secret 之后，在 Hydra 侧单独配置的授权类型、token 寿命、
  `post_logout_redirect_uris` 和其他 metadata 都被清空，管理端看不出任何异常

原因：

- `PUT /admin/clients/{id}` 是整体替换，载荷里没带的字段都会丢失。生命周期操作要用
  JSON Patch，见 §10.4

### 12.8 按客户端整体撤销授权

后果：

- 停用接口在 metadata 已经改成停用之后返回 500，refresh token 仍然有效，重新启用后又能继续刷新
- 「撤销全部授权」失败；默认的「删除并撤销」在删除之前就失败，客户端没有被删掉

原因：

- Hydra 对 `client=X&all=true` 和只带 `client` 的撤销请求返回 400。要逐个 subject
  用 `subject`+`client` 撤销；`DELETE /admin/oauth2/tokens?client_id=` 只删 access token，
  不能代替撤销。见 §10.4

逐个 subject 撤销后仍有残余：

- 响应的 `revocationComplete` 为 false：Hydra 拒绝、没有应答，或 30 秒内没有做完。用「撤销全部授权」
  继续；subject 从授权库查出时，已撤销的不会再处理一遍
- 没有配置授权库：停用只能从本地用户推出 subject，刷新授权也清不掉，所以 `revocationComplete` 总是
  false；「撤销全部授权」返回 503，重试没有用。先设置 `oauth2.hydra_grant_store_url`，再执行一次
  「撤销全部授权」
- 授权库的角色不能读 `hydra_oauth2_flow`：subject 只能从本地用户推出，没有本地用户的 subject 的授权
  会话撤不到。用户多时一次做不完，重复「撤销全部授权」每次从随机的用户开始，能多撤掉一些，但
  `revocationComplete` 会一直是 false；给该角色 `hydra_oauth2_flow` 的 SELECT 权限后再撤销一次即可。
  见 §10.4

### 12.9 Hydra 与 backend 的用户码配置不一致

后果：

- `POST /api/oauth2/device/auth` 返回 500 `server_error`（日志 `charset_mismatch` 或 `ttl_mismatch`）：Hydra 生成的用户码不在 backend 的字母表或长度内，
  或 Hydra 的 `expires_in` 比 backend 的 `user_code_ttl` 长 5 s 以上时，设备拿不到用户码；授权码流程不受影响，所以容易被当成 Hydra 偶发故障
- 在 `hydra.yml` 或环境变量里再加 user_code 熵预设（`entropy_preset`）时，它与 compose 设置的 LENGTH + CHARACTER_SET
  同时存在，违反 Hydra schema 的 `oneOf`，Hydra 配置校验失败、无法启动

原因：

- 字符集、长度、TTL 只改了 Hydra 或只改了 backend 一侧；或单独 `up -d` 了其中一个服务。backend 的运行时自检（device/auth
  校验 Hydra 返回的用户码与 `expires_in`）在两侧不一致时失败关闭，这是故意的；启动校验只检查 backend 自己的配置，发现不了与 Hydra 的漂移
- 正确做法：只改 `.env` 里的 `DEVICE_FLOW_USER_CODE_*`，同时重建 `hydra` 与 `backend`；Hydra 只用 LENGTH + CHARACTER_SET。见 §11.3

### 12.10 把 Hydra 的设备端点接到 Oathkeeper 上，或发现文档没指向后端

后果：

- 给 `/oauth2/device/auth`、`/oauth2/device/verify` 或 `/oauth2/fallbacks/device` 加规则后，设备和浏览器可以绕开后端：
  没有限流、同一用户码可被多个账号批准、拒绝与过期传不回设备，用户码进入 Hydra 主机的 URL
- 漏设 `WEBFINGER_OIDC_DISCOVERY_DEVICE_AUTHORIZATION_URL` / `…_TOKEN_URL` 时，按发现文档配置的库会直接调用 Hydra：
  device/auth 得到 Oathkeeper 的 404，或者把后端签发的 `hdc_…` 交给 Hydra `/oauth2/token`，只能得到 `invalid_grant`

原因：

- 设备流程的单次使用、限流、拒绝回传与过期语义都在后端实现，Hydra 的设备机制只由后端经内部地址调用
- 正确做法：Hydra 的设备路径保持不路由（`TestHydraDeviceEndpointsAreNotRouted` 守护），两项发现文档覆盖都设为后端地址，
  上线后核对两份 `.well-known` 文档的 `device_authorization_endpoint` 与 `token_endpoint`。见 §3.3、§9.1、§10.5.1、§11.3

## 13. 对后续开发的建议

如果你要继续在本项目里开发 Ory 相关能力，建议遵守以下原则：

1. 浏览器身份逻辑优先考虑 Kratos self-service flow，而不是在 backend 里再造一套页面式认证。
2. 浏览器受保护 API 默认考虑 Oathkeeper/Auth Proxy，而不是让前端直接长期依赖后端本地 session。
3. OAuth2 能力优先通过 Hydra 编排，不要再新增一套本地 OAuth server。
4. 本地用户表仍然是业务真相来源，不能把所有业务都直接挂在 Kratos identity JSON 上。
5. 涉及会话、header、whoami、subject 的修改优先收敛到 `SessionHandler` 和 `internal/platform/oauth2`。
6. 改动 Ory 相关行为时，优先补充：
   - `session_handler` 测试
   - Hydra middleware 测试
   - 对应业务模块 managed identity / route 测试

## 14. 一句话总结

这个项目对 Ory 的使用方式不是“把后端完全变成无状态代理”，而是：

- 用 `Kratos` 承接浏览器身份与认证流程
- 用 `Oathkeeper` 承接浏览器 API 入口与可信身份转发
- 用 `Hydra` 承接 OAuth2 / OIDC
- 用本地 `PostgreSQL users` 承接业务用户主体
- 用 `users.kratos_identity_id` 把 Ory 世界和业务世界桥接起来

这就是当前 Haruki Toolbox Backend 对 Ory 套件的核心集成方式。

## 管理员永久删除账号

`DELETE /api/admin/users/:target_user_id/permanent` 永久删除工具箱账号，JSON 请求体必须包含
`{"confirmUserId":"目标用户 ID"}`。缺少确认或 ID 不匹配返回 400；旧前端发送的空 DELETE
不会执行永久删除。原路径 `DELETE /api/admin/users/:target_user_id` 也要求相同确认；新前端使用
`/permanent` 并检查响应中的 `deleted: true`，避免后端回滚时误调用旧软删除逻辑。权限仍遵循
管理员的目标用户层级守卫，不能删除自己。

删除在同一数据库事务中移除用户、该用户创建的工单及其全部消息，以及外键关联的主社交绑定、授权社交
账号、游戏绑定、双方数据授权、iOS 上传码和加密引继码保险库。提交前撤销 Hydra 的两个兼容 subject 的授权，删除
Kratos 登录身份（会话随之失效；404 视为已完成，可重试），并清理保险库 Redis 暂存。清理服务失败会返回错误，
数据库记录回滚；已撤销的授权或已删除的 Kratos 身份无法回滚，应重试删除。

删除与引继任务共用账号级准入锁：存在活动引继任务时返回 409；删除过程中禁止新任务进入。
未知 Kratos identity 自动创建工具箱账号前必须重新查询 Kratos，防止删除前已验证的延迟代理请求
重新创建账号。审计日志和上传历史保留；删除工具箱账号不删除游戏账号。

此刻绑定在该用户名下且已验证的每个游戏账号，存储的账号数据（suite）与烤森数据（mysekai）及其缓存一并
删除。未验证的绑定、其他区服的相同游戏 ID，以及删除开始前已转给别人的游戏账号都不受影响；用户只是参与
回复的他人工单也保留。封禁、解绑和转移绑定不删除任何数据。

游戏数据可能在另一个数据库，两边不能在同一事务中提交，所以顺序固定：先锁住这些游戏账号和用户，在两个
数据库各开一个事务执行删除但不提交，再处理 Hydra、Kratos 和保险库暂存，然后提交游戏数据的删除并清缓存，
最后才提交账号的删除。中途失败时账号和绑定仍在，重试会做完剩下的部分；在提交游戏数据之前失败的，数据原样
保留。

上传在写入前锁住游戏账号并重新读取绑定，因此只会发生在删除之前或之后。删除后 1 小时内，不带用户身份的上传
（例如 iOS 代理和引继任务）若指向数据已删除且无人绑定的游戏账号，会被拒绝（`upload_not_allowed`），
避免仍在途中的上传把数据写回；iOS 代理照常把游戏服务器的响应交给游戏。之后的新上传按未绑定账号处理。

响应的 `updatedData.removed` 与审计条目的 `removed` 是本次删除的数量：`gameAccounts`（已验证的游戏账号）、
`suiteRecords`、`mysekaiRecords`、`tickets`、`ticketMessages`。失败的尝试若已删掉游戏数据，也记在它自己的
审计条目里。

原有 `[soft_deleted]` 记录不会被自动清除，仍可通过 `/restore` 恢复，也可由管理员明确确认后永久
删除。封禁仍只限制访问并保留绑定，与永久删除是不同操作。

封禁结束该用户的登录会话，但不撤销其 OAuth2 授权：其他应用里已有的登录不受影响，解封后原有授权
照常可用。工具箱自己的会话路由（包括登录与授权确认，所以封禁期间不能批准新的授权）、bearer 资源接口、
令牌校验和 OAuth2 回调每次都检查封禁状态并拒绝。

封禁不受该用户正在做的事影响：先写入封禁标记，再结束会话，最后等他在封禁前开始的操作（执行引继、
重新签发引继码、写入上传）结束，最多 5 秒。时间到了还没有结束时封禁照样有效，响应带
`operationRunning: true`（批量封禁是那一项的 `code: busy`），审计日志记为失败；再封禁一次就是再确认
一次。已经开始执行的引继会做完，凭据和新引继码仍存进保险库。强制下线只调用 Kratos（打开联动登出时还有 Hydra，§10.2.3），不等待。

用户自己绑定、修改或解绑游戏账号，绑定或清除社交账号，写入社交授权和数据授权时，后端在写入前还会再查
一次封禁：请求等待期间被封禁的，什么都不写，返回和其他接口相同的 403。封禁期间经 Bot 提交的社交账号
验证码按已过期处理。

管理员用户列表 `GET /api/admin/users?q=...` 同时搜索工具箱 ID、用户名、邮箱、主社交账号 ID 和
授权社交账号 ID；包含 QQ、官方 Bot QID 等。社交匹配使用关联存在查询，不会因多条授权重复返回
同一用户，计数和分页仍先应用管理员角色范围。
