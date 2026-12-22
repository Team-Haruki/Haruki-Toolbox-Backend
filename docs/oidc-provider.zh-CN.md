# 用 Haruki 账号登录你的站点（OIDC Provider 接入）

本文档面向**外部服务商** —— 你有自己的网站或应用，想让用户用 Haruki 账号登录，不需要读取游戏数据。

如果你要的是读取用户的游戏数据、绑定信息或代理上传，那不是这篇，见
[`oauth2-integration.zh-CN.md`](oauth2-integration.zh-CN.md)。没有浏览器、也没有回调地址的程序
（命令行工具、常驻进程）也不是这篇：它们用设备授权，见同一文档 §4A。

Haruki Toolbox 是一个标准的 OpenID Connect Provider，底层是 Ory Hydra。你可以用任何成熟的
OIDC 客户端库接入，不需要为 Haruki 写特殊代码 —— **除了 §4 那一处偏差**。

---

## 1. 你需要的全部信息

**Issuer：**

```text
https://toolbox-api-direct.haruki.seiunx.com
```

绝大多数库只需要这一个值，其余端点从 Discovery 自动获取：

```text
https://toolbox-api-direct.haruki.seiunx.com/.well-known/openid-configuration
```

端点清单（2026-08-26 实测；Token 与 Device Authorization 两行自设备授权上线起）：

| 用途 | 端点 | 状态 |
| --- | --- | --- |
| Discovery | `/.well-known/openid-configuration` | ✅ 200 |
| Authorization | `/oauth2/auth` | ✅ 302 |
| Token | `/api/oauth2/token`（Discovery 公布的 `token_endpoint`） | ✅ 见下文 |
| JWKS | `/.well-known/jwks.json` | ✅ 2 把 RS256 密钥 |
| UserInfo | `/userinfo` | ✅ |
| Revocation | `/oauth2/revoke` | ✅ |
| End Session | `/oauth2/sessions/logout` | ✅ 见 §5 |
| Device Authorization | `/api/oauth2/device/auth`（Discovery 公布的 `device_authorization_endpoint`） | 无浏览器设备用，登录场景用不到 |

支持 `authorization_code` + PKCE（只支持 `S256`，不支持 `plain`），签名算法 RS256。公开客户端必须使用 PKCE。

**Token 端点的两个地址都能用。** Discovery 的 `token_endpoint` 是 `https://toolbox-api-direct.haruki.seiunx.com/api/oauth2/token`：
它是 Haruki 后端的令牌端点兼容层。已启用的客户端可提交未压缩且不超过 64 KiB 的授权码与刷新令牌请求，后端原样转发给 Hydra。旧 `/oauth2/token` 使用同样的校验。兼容层也处理设备授权许可。
以前写死在配置里的 `/oauth2/token` 仍然可用，不需要改；`private_key_jwt` 的 `aud` 写两个地址中的任何一个都会被接受。
Issuer、`authorization_endpoint`、`jwks_uri` 与 `userinfo_endpoint` 不变。
`/.well-known/oauth-authorization-server`（RFC 8414）与上面的 Discovery 公布同样的 `token_endpoint` 和
`device_authorization_endpoint`；`grant_types_supported` 里出现设备授权许可
`urn:ietf:params:oauth:grant-type:device_code`，只表示服务端支持，client 要由管理员单独开通才能使用，登录场景不需要它。

---

## 2. 申请 client

联系管理员创建，提供：

| 字段 | 说明 |
| --- | --- |
| `clientId` | 你指定的标识，例如 `example-site` |
| `name` | 展示给用户的应用名，**会出现在授权页上** |
| `clientType` | `public`（SPA / 移动端）或 `confidential`（有后端） |
| `redirectUris` | 完整回调地址，**必须精确匹配，不能带 fragment** |
| `scopes` | 登录场景通常是 `openid profile email`；要长期访问再加 `offline_access` |

`confidential` 会返回**仅显示一次**的 `client_secret`。

`profile` 和 `email` **不能脱离 `openid` 单独登记**。

---

## 3. 接入

标准 OIDC 授权码流程，你的库会处理。发起授权时至少请求 `openid`：

```text
scope=openid profile email
```

用户会被带到 Haruki 的登录页与授权页完成登录，然后跳回你的 `redirect_uri`。

> 你**不需要**实现 `/oauth2/login` 或 `/oauth2/consent` 页面 —— 那是 Haruki 自己前端的职责。
> 主文档里提到的"前端必须提供两个页面"说的是 Haruki 的前端，不是你的。

### ID Token 校验

拿到 token 后必须校验 `id_token`：

- 用 Discovery 里的 `jwks_uri` 取公钥验签（RS256）
- 校验 `iss` 等于上面的 issuer
- 校验 `aud` 包含你的 `client_id`
- 校验 `exp` 未过期
- 校验 `nonce` 与你发起授权时生成的一致

### 要求用户重新登录

授权请求支持标准的 `prompt=login` 与 `max_age=<秒>`。启用了登录时间检查的部署按下面的规则执行；未启用时，已登录的用户会直接通过，这两个参数不会要求他重新登录。

| 参数 | 行为 |
| --- | --- |
| `prompt=login` | 用户必须在这次授权请求之后登录过一次，已有的登录态不算数 |
| `max_age=<秒>` | 用户上次登录距今不超过这个秒数，否则要求重新登录；`0` 等同于 `prompt=login` |
| `acr_values=aal2` | 用户 12 小时内登录时用过第二因素，否则先补上。没有设置第二因素的用户无法继续，会被提示先去设置。只在启用了登录事务的部署上生效 |
| `prompt=none` | 不要依赖它做静默登录：用户没有可用的登录态，或没有记住过授权时，返回 `login_required` 或 `consent_required` |

用了 `acr_values=aal2` 的应用必须检查 ID Token 的 `acr`：只有值为 `aal2` 才说明第二因素验证过，授权请求里的参数用户可以自己改掉。`acr` 的取值是 `aal1` 或 `aal2`；ID Token 没有 `acr` 时，表示该部署没有启用这项检查。

授权请求用 `GET`，参数全部放在 URL 的查询串里。`prompt` 或 `max_age` 放在 `POST` 表单里不会触发上面的检查：已登录的用户照样通过，`auth_time` 却是刚才；参数全部放在表单里的请求，用户登录后会以 `invalid_client` 失败。

ID Token 里的 `auth_time` 是 Haruki 确认这次登录的时间，**不是**用户上次输入凭据的时间。没有带上面两个参数时，用户可能早就登录过，`auth_time` 仍然是刚才；带 `max_age` 时，两者最多相差 `max_age`。需要确认用户刚刚登录过，就带 `prompt=login`，不要只看 `auth_time`。

### 用 `sub` 做主键

```text
sub    ← 稳定标识，用这个
email  ← 用户可以改，不要用作主键
uid    ← 公共 subject 客户端的兼容扩展，pairwise 客户端的 ID token 省略该字段
```

### claims 的实际发放

按用户**实际授权**的 scope 最小化发放：

| scope | 得到的 claims |
| --- | --- |
| `openid` | `sub` |
| `profile` | 增加 `name` |
| `email` | 增加 `email`、`email_verified`。当前会话验证过的邮箱与发出的 `email` 一致时才发出 `email_verified: true` |

授权页目前不能逐项勾选，用户只能整体允许或拒绝；但没有邮箱的账号即使授权了 `email` 也不会带 `email` claim，所以**你的代码必须容忍 `name` 或 `email` 缺失**。

---

## 4. 偏差一：不要信 Discovery 的 `scopes_supported` 和 `claims_supported`

Discovery 目前公布的是：

```json
"scopes_supported": ["offline_access", "offline", "openid"],
"claims_supported": ["sub"]
```

这是 Hydra 的默认公告行为，**不是实际能力**。真实可用的 scope 由管理员为你的 client 登记（§2），claims 见 §3。

**影响：** 有些库会按 `scopes_supported` 做能力协商，发现 `profile` / `email` 不在列表里就拒绝请求或静默丢弃。如果你的库有这类校验，请关掉它，或把 scope 硬编码进配置。

---

## 5. 登出（RP-Initiated Logout）

Discovery 公布的 `end_session_endpoint` 现已可用：

```text
https://toolbox-api-direct.haruki.seiunx.com/oauth2/sessions/logout
```

标准流程：带 `id_token_hint`（可选 `post_logout_redirect_uri`、`state`）请求该端点 → Haruki 展示确认页 →
用户确认后浏览器跳回你的 `post_logout_redirect_uri`。

如果 ID Token 对应的那次登录已经结束，或签发它的部署当时没有开启「记住登录」，浏览器不经确认页直接跳回，此时用户在 Haruki 的登录态**不会**被结束。回跳本身不能证明用户已经从 Haruki 登出；登出后需要强制重新登录时，下次授权请带 `prompt=login`。

**`post_logout_redirect_uri` 必须随 client 一起登记**，和 `redirect_uris` 一样精确匹配。申请
client 时一并提供；它的 scheme、host、port 必须与你登记的某个 `redirect_uri` 相同。

进入确认页时，还有两个行为需要知道：

- **必须带 `id_token_hint`。** 只带 `post_logout_redirect_uri` 而不带它，Hydra 会返回
  `invalid_request`。多数库默认会带。
- **用户确认登出时，Haruki 会同时结束用户在本站的登录态。** 这是 OIDC 登出应有的语义 ——
  只结束你这一侧而保留 OP 会话的话，用户下次授权会被静默重新登录，等于没退出。启用了联动登出的部署
  还会结束用户在同一浏览器里、用这次登录进入的其他应用。

用户也可以在确认页上取消，此时浏览器不会跳转回你的站点，你的会话应保持原状。

---

## 6. 常见库的配置要点

以下只列需要偏离默认的地方，其余按库的标准用法即可。

所有库都建议从 Discovery 读取端点，而不是手写。缓存了 Discovery 元数据的库在重启或缓存过期后会改用
`…/api/oauth2/token`，前后两个地址行为相同（§1），不需要做任何调整；手写了 `token-uri` / `tokenURL` 的配置也继续有效。

**Node.js `openid-client`**

```js
const issuer = await Issuer.discover('https://toolbox-api-direct.haruki.seiunx.com');
const client = new issuer.Client({
  client_id: 'example-site',
  client_secret: '...',                  // public client 省略
  redirect_uris: ['https://example.com/callback'],
  response_types: ['code'],
});
// client.endSessionUrl() 可用,记得传 id_token_hint
```

**Spring Security**

```yaml
spring:
  security:
    oauth2:
      client:
        provider:
          haruki:
            issuer-uri: https://toolbox-api-direct.haruki.seiunx.com
        registration:
          haruki:
            client-id: example-site
            scope: openid,profile,email      # 显式写死,不要依赖 scopes_supported
```

可以正常使用 `OidcClientInitiatedLogoutSuccessHandler`，并在后台登记 `post-logout-redirect-uri`。

**`mod_auth_openidc`**

```apache
OIDCProviderMetadataURL https://toolbox-api-direct.haruki.seiunx.com/.well-known/openid-configuration
OIDCScope "openid profile email"
# OIDCProviderEndSessionEndpoint 由 Discovery 提供,无需手动设置
```

---

## 7. 排错

| 现象 | 原因 |
| --- | --- |
| 授权跳转后 404 | `redirect_uri` 与注册值不完全一致（含尾斜杠、协议、端口） |
| 换 token 报 `invalid_client` | `client_id` / `client_secret` 不匹配，或 public client 误用了 secret |
| 换 token 报 `invalid_grant` | `code` 已使用或已过期，或 `redirect_uri` 与授权时不一致 |
| Discovery 的 `token_endpoint` 与以前不同 | 正常：现在是 `…/api/oauth2/token`，旧的 `/oauth2/token` 也照常可用，见 §1 |
| 把 `device_code` 发到 `/oauth2/token` 得到 `invalid_grant` | 设备授权只能经 `/api/oauth2/device/auth` 发起、经 `/api/oauth2/token` 轮询；Hydra 直连地址不认识 Haruki 签发的设备码。设备授权接入见 [`oauth2-integration.zh-CN.md`](oauth2-integration.zh-CN.md) §4A |
| 请求 `/oauth2/device/auth` 或 `/oauth2/device/verify` 得到 404 | 这两个 Hydra 地址不对外开放；用 Discovery 公布的 `device_authorization_endpoint`，用户在 `https://haruki.seiunx.com/device` 输入代码 |
| 公开客户端授权时报 `invalid_request` | 没做 PKCE，或 `code_challenge_method` 不是 `S256` |
| 公开客户端换 token 失败 | `code_verifier` 缺失或与 `code_challenge` 不对应 |
| 拿不到 `refresh_token` | scope 里没有 `offline_access` |
| 拿不到 `name` / `email` | 授权请求没带 `profile` / `email`（或未为 client 登记），或账号本身没有邮箱 |
| 登出报 `invalid_request` | 没带 `id_token_hint`,见 §5 |
| 登出后没跳回来 | `post_logout_redirect_uri` 未登记或不匹配 |

---

## 8. 一句话

> 用 issuer `https://toolbox-api-direct.haruki.seiunx.com` 接标准 OIDC 授权码流程，
> 用 `sub` 做用户主键，**把 scope 写死在配置里**（别信 Discovery 的 `scopes_supported`），
> 登出记得登记 `post_logout_redirect_uri`。
