# 身份入口（identity ingress）

**尚未启用。** 仓库的 `docker-compose.yml` 没有这个服务，Kratos 与 Oathkeeper 仍然自己发布端口。在有人部署它并把端口交给它之前，这个目录对任何环境都没有影响。

它是一个 Caddy 反向代理，位于边缘代理与 Kratos public、Oathkeeper 之间：

| 监听 | 上游 | 规则 |
| --- | --- | --- |
| `:4433` | `kratos:4433` | 来源检查，其余原样通过 |
| `:4455` | `oathkeeper:4455` | 全部原样通过 |

它不使用数据库、Redis 或出网连接，上游没有启动时也能启动。配置在 [`Caddyfile`](Caddyfile)，要用的 Caddy 版本见 [`.github/workflows/identity-ingress.yml`](../../.github/workflows/identity-ingress.yml)。升级 Caddy 时先改那里的版本与校验和，让测试在新版本上通过：Caddy 的默认值会随版本变化。

## 来源检查

发往 Kratos 监听端口的请求，在下面两种情况下 `Origin` 必须与 `IDENTITY_INGRESS_ALLOWED_ORIGINS` 中的一项逐字相同：

- 方法不是 `GET`、`HEAD`、`OPTIONS`，即 `POST`、`PUT`、`PATCH`、`DELETE` 以及任何少见的方法。
- 查询参数里有 `csrf_token`：按提交表单处理，不论方法。

没有 `Origin`、`Origin: null`、重复的 `Origin` 都不通过。

唯一的例外是 `POST /self-service/methods/oidc/callback/apple`：Apple 用表单从自己的域名返回。只认这一种写法，编码、大小写、多余的斜杠都不算。

`IDENTITY_INGRESS_ORIGIN_CHECK` 决定不通过时怎么办：

- `log`（默认）：照常转发，只记一行 `"origin_check":"would_refuse"`。
- `enforce`：返回 403 与 JSON 错误，不转发，记一行 `"origin_check":"refused"`。

先用 `log` 运行几天，确认日志里没有正常用户的请求，再改成 `enforce`。需要留意三类：

- 向 Kratos 提交表单的页面不能使用 `Referrer-Policy: no-referrer`，否则浏览器发送 `Origin: null`。
- 直接调用 Kratos 的非浏览器程序通常不带 `Origin`。
- 浏览器打开链接时不带 `Origin`，所以链接里不能有 `csrf_token`。

## 原样通过

上游看到的方法、路径、查询、请求头和请求体与没有这层代理时相同，请求体与响应都边收边发，WebSocket 可用。`X-Forwarded-*` 与 `Via` 原样转交，不追加这一跳，所以后端的 `BACKEND_TRUSTED_PROXIES` 不用因它改变（见 [Ory 套件使用说明](../../docs/ory-suite-usage.zh-CN.md) §11.2）。它也因此不辨别这些头的真假：和 Kratos、Oathkeeper 的端口一样，只能让边缘代理连接它，不要发布到公网。

已知的差别：

- 上游看到的连接来自这层代理的地址，而且总是 HTTP/1.1。`Connection` 等只对一段连接有效的请求头不转发。
- 每个请求单独使用一条上游连接，用完即关，不同客户端的请求不会共用。Linux 默认约有 2.8 万个临时端口，每个在关闭后占用 60 秒，所以对同一个上游持续每秒 400 个请求以上时才需要调整端口设置。
- 同名的多个 `X-Forwarded-*` 或 `Via` 合并成一个，用逗号分隔。
- 名称里带 `_` 或 `.` 的请求头会被 Caddy 丢弃。
- 响应多一个 `Via: 1.1 Caddy`。

## 日志

日志不含请求与响应的内容：URL、查询参数、请求头、响应头都不写。只有未通过来源检查的请求例外，写入方法、路径、来源和 User-Agent：路径只写 Kratos 的路由（会话 ID 写成 `{id}`，其他写成 `other`），来源只写协议加主机的形式（`missing` 表示没有，`malformed` 表示不是一个来源）。不要打开 Caddy 的 `debug`。

## 环境变量

| 变量 | 默认值 | 说明 |
| --- | --- | --- |
| `IDENTITY_INGRESS_ALLOWED_ORIGINS` | 无，必填 | 允许的来源，用空格分隔，如 `https://toolbox.example.com`。全小写，不带路径和末尾的斜杠 |
| `IDENTITY_INGRESS_ORIGIN_CHECK` | `log` | `log` 或 `enforce`，其他值（包括空值）使配置无效。启动时使用；重新加载时由 `reload.sh` 的参数决定 |
| `IDENTITY_INGRESS_KRATOS_UPSTREAM` | `kratos:4433` | |
| `IDENTITY_INGRESS_OATHKEEPER_UPSTREAM` | `oathkeeper:4455` | |
| `IDENTITY_INGRESS_KRATOS_PORT`、`IDENTITY_INGRESS_OATHKEEPER_PORT` | `4433`、`4455` | 监听端口 |
| `IDENTITY_INGRESS_BIND` | `0.0.0.0` | 监听地址 |
| `IDENTITY_INGRESS_ADMIN` | `localhost:2019` | Caddy 管理接口，重新加载时使用，不要对外开放 |

## 重新加载

[`reload.sh`](reload.sh) 先校验再加载，无效的配置不会影响运行中的实例。进行中的请求有 2 分钟完成，已建立的 WebSocket 保留 1 小时；切换瞬间刚到达的个别连接可能被重置。

每次都要写明来源检查的模式，切换模式不需要重启：

```bash
docker compose exec <服务名> sh /etc/caddy/reload.sh enforce
```

模式只认参数 `log` 或 `enforce`，不写就拒绝执行；成功后最后一行输出 `origin check: <模式>`。不要直接运行 `caddy reload`：容器的环境变量在创建时就固定了，它会按旧值加载，把已经切到 `enforce` 的检查悄悄改回 `log`。

重新加载只影响运行中的进程，容器重启后按创建时的环境变量启动。要让 `enforce` 一直有效，还要修改部署用的环境变量并重建容器：只改变量，对已有的容器不起作用。

其他变量取自执行 `reload.sh` 的环境，默认就是容器创建时的值；用 `docker compose exec -e` 临时改过的，重建容器之前每次重新加载都要再带上。

`/etc/caddy` 要挂载整个目录，不要只挂载单个文件：替换文件后，单文件挂载仍指向旧内容。

## 测试

`internal/architecture/identity_ingress_live_test.go`（build tag `ingress_live`，普通的 `go test ./...` 不编译它）启动真实的 Caddy，上游是测试进程里的替身。约需一分钟，加 `-short` 跳过其中等待静默连接的一项后只要几秒：

```bash
IDENTITY_INGRESS_IT_CADDY=/path/to/caddy \
  go test -race -tags ingress_live -count=1 -run TestIdentityIngress ./internal/architecture
```

改动这个目录或该测试的 PR 会触发 GitHub Actions 的 `Identity ingress`，它不属于 `CI OK`。
