# Webhook 用户接入说明

本文档只面向实际接入 Haruki Toolbox Webhook 的使用方，说明你在已经拿到有效 token 后，如何维护订阅关系，以及收到回调时会发生什么。

本接口是 public API 配套的 Webhook 通知能力。OAuth2 客户端的数据更新通知使用独立的 OAuth2 client webhook 配置，不复用本文档里的 token 订阅接口；它的触发条件（包括经设备授权取得的授权）见 [`oauth2-integration.zh-CN.md`](oauth2-integration.zh-CN.md) §8。

## 1. 接入前提

开始接入前，你需要从服务端管理员处拿到：

- 当前 endpoint 的有效 webhook token
- 请求 header 名称：`X-Haruki-Suite-Webhook-Token`
- 已配置的 callback URL

本文档不介绍后台创建、修改、删除 endpoint 的管理操作，只说明 token 拿到之后的接入方式。

## 2. token 的用途

Webhook token 用于访问以下受保护接口：

- `GET /api/webhook/subscribers`
- `PUT /api/webhook/:server/:data_type/:user_id`
- `DELETE /api/webhook/:server/:data_type/:user_id`

请求时需要带上 header：

```http
X-Haruki-Suite-Webhook-Token: <token>
```

> **token 的有效期与吊销**：webhook token 本身不带过期时间（无 `exp`），其有效性由服务端在每次请求时对绑定的 `_id` + credential 做数据库校验决定。因此**吊销方式是轮换 credential**——一旦 credential 变更或删除，旧 token 立即失效。请妥善保管 token；如需作废，更新对应的 credential 即可。管理端只在创建端点或更换 credential 时给出一次 token，之后不再显示；token 遗失时需更换 credential 以取得新的 token。

端点被管理员停用期间不会收到回调，上述接口也一律返回 403 `Webhook endpoint is disabled`。已有订阅保留，重新启用后继续生效。

## 3. 查询当前订阅者

`GET /api/webhook/subscribers`

请求示例：

```http
GET /api/webhook/subscribers HTTP/1.1
Host: toolbox-api-direct.haruki.seiunx.com
X-Haruki-Suite-Webhook-Token: <token>
```

响应示例：

```json
[
  {
    "uid": "123456789",
    "server": "jp",
    "type": "suite"
  }
]
```

字段说明：

- `uid`: 游戏用户 ID
- `server`: 区服
- `type`: 数据类型

订阅列表按订阅记录 ID 从新到旧返回。`page_size` 默认 200，最大 500。响应有 `X-Next-Before-ID` 时，将该值作为下一次请求的 `before_id`，并保持 `page_size` 一致。响应没有该头时，本次遍历结束。

## 4. 订阅某个用户的数据上传事件

`PUT /api/webhook/:server/:data_type/:user_id`

示例：

```http
PUT /api/webhook/jp/suite/123456789 HTTP/1.1
Host: toolbox-api-direct.haruki.seiunx.com
X-Haruki-Suite-Webhook-Token: <token>
```

成功响应：

```json
{
  "status": 200,
  "message": "Registered webhook push user successfully."
}
```

参数说明：

- `server`: `jp` / `en` / `tw` / `kr` / `cn`
- `data_type`: 如 `suite`、`mysekai`
- `user_id`: 正的 64 位整数形式的游戏用户 ID。服务端以规范化后的十进制值保存，同一个订阅重复提交不会新增记录。

每个 endpoint 最多保留 5,000 条订阅。新增订阅达到该上限时返回 `409 Conflict`。每个 endpoint 每分钟最多接受 120 次订阅请求，超限返回 `429 Too Many Requests` 和 `Retry-After`。取消订阅仍可用于清理记录。

## 5. 取消订阅

`DELETE /api/webhook/:server/:data_type/:user_id`

示例：

```http
DELETE /api/webhook/jp/suite/123456789 HTTP/1.1
Host: toolbox-api-direct.haruki.seiunx.com
X-Haruki-Suite-Webhook-Token: <token>
```

成功响应：

```json
{
  "status": 200,
  "message": "Unregistered webhook push user successfully."
}
```

## 6. 什么时候会触发回调

当用户上传对应数据，并且满足以下条件时，服务端会发起回调：

1. 上传成功
2. 对应数据类型在上传时和投递前均允许公开访问。投递前会检查原绑定仍然有效、已验证，且属主未停权
3. webhook 全局开关为开启
4. 当前 endpoint 开关为开启
5. 该 endpoint 已订阅该 `server + data_type + user_id`

如果全局开关关闭，所有 endpoint 都不会收到回调。  
如果某个 endpoint 关闭，只有这个 endpoint 不会收到回调。

触发条件不区分上传来源：手动上传、代理上传、iOS 脚本，以及第三方客户端通过 OAuth2 `game-data:write` 发起的代理上传，都会照常触发回调。

## 7. 回调请求格式

服务端会对 `callbackUrl` 发起：

- 方法：`POST`
- Body：空

默认请求头会包含：

```http
User-Agent: Haruki-Toolbox-Backend/<version>
```

如果 endpoint 配置了 `bearer`，还会附带：

```http
Authorization: Bearer <bearer>
```

## 8. callbackUrl 占位符

回调地址支持以下占位符：

- `{user_id}`
- `{server}`
- `{data_type}`

示例：

```text
https://example.com/apiwebhook/{server}/{data_type}/{user_id}
```

当用户 `123456789` 在 `jp` 区服上传 `suite` 数据时，实际请求地址会变成：

```text
https://example.com/apiwebhook/jp/suite/123456789
```

## 9. callbackUrl 限制

服务端会校验 callback URL，以下情况会被拒绝或跳过：

- 非 `http` / `https`
- 带用户名密码
- `localhost`
- 内网 IP，以及运营商共享（CGNAT）、基准测试、保留等非公网地址段
- 内嵌 IPv4 地址的 IPv6 地址（NAT64、6to4、Teredo，以及已停用的 IPv4 兼容地址）
- 回 DNS 后落到内网/回环地址

因此 callback URL 必须是公网可访问地址。

配置了回调 Bearer 凭据时，回调地址必须使用 HTTPS。

## 10. 接入建议

建议接入方这样做：

1. 从管理员获取当前有效 token 后，再开始调用订阅接口
2. 用该 token 调用订阅接口建立订阅
3. 服务端回调时，以回调是否收到为准，不要依赖同步确认
4. 如果管理员更新了 `credential`，及时替换成新的 token
5. 如果需要轮换授权，联系管理员更新 endpoint 并下发新 token
6. 回调 body 为空，需要自行回源拉取数据；如果除回调外还有轮询兜底逻辑，轮询回源时建议附带 `?known_upload_time=<上次拉取到的 upload_time>`——数据未变化时服务端直接返回 `304 Not Modified`（空响应体，并附带 `X-Upload-Time` 响应头），避免重复拉取全量数据

## 11. 常见问题

### 11.1 已订阅但没有收到回调

优先检查：

1. 全局 webhook 开关是否开启
2. endpoint 开关是否开启
3. 上传是否成功
4. callback URL 是否为公网有效地址
5. 接口是否订阅到了正确的 `server / data_type / user_id`

### 11.2 什么时候需要更新 token

通常只有以下情况需要更新：

- 管理员修改了 endpoint 的 `credential`
- 管理员重新创建了新的 endpoint
- 服务端切换了 webhook JWT secret

### 11.3 bearer 和 token 有什么区别

- `token`: 用于调用 Haruki 的 `/api/webhook/...` 管理订阅接口
- `bearer`: Haruki 在回调你的 `callbackUrl` 时，附带给你的 Authorization 凭证

## 后台调度与到达时间

数据保存后，上传立即得到响应；Webhook 回调和第三方数据同步在后台进行，不影响上传。

- 同时进行的回调数量有限，其余排队，因此回调可能晚于上传，接收端响应慢时尤其如此。单次回调最多等待 10 秒，请尽快返回 2xx，耗时的处理放到响应之后
- 排队数量达到上限时，**等待最久、尚未开始的回调会被丢弃**（个别用户占用过多时先丢弃他的）；服务停止时尚未开始的回调也会丢弃。回调不重试，也不保证送达
- 因此请把回调当作「数据可能已更新」的提示，并保留按需或定期拉取数据的途径，用数据里的 `upload_time` 判断新旧
