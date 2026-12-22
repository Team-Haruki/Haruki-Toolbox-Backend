# 身份入口（identity ingress）

身份入口是一个 Caddy 反向代理，位于边缘代理与 Kratos public、Oathkeeper 之间。在仓库的 `docker-compose.yml` 中它是服务 `identity-ingress`，持有 `KRATOS_PUBLIC_PORT` 与 `OATHKEEPER_PROXY_PORT` 两个宿主机端口，Kratos public 与 Oathkeeper 自己不再发布端口。两者的公网流量都经过它，它停止时登录和 API 都不可用。

| 监听 | 上游 | 规则 |
| --- | --- | --- |
| `:4433` | `kratos:4433` | 来源检查，其余原样通过 |
| `:4455` | `oathkeeper:4455` | 全部原样通过 |
| `:4480` | backend | 只供 compose 网络内的服务使用，**不要发布这个端口** |

它不使用数据库、Redis 或出网连接，上游没有启动时也能启动，所以服务没有 `depends_on`；健康检查只看它自己，不看上游。配置在 [`Caddyfile`](Caddyfile)。Caddy 的默认值会随版本变化，所以只部署测试过的版本：升级时同时改 [`.github/workflows/identity-ingress.yml`](../../.github/workflows/identity-ingress.yml) 的版本与校验和，以及 `docker-compose.yml` 的镜像，架构测试 `TestIdentityIngressDeploymentContract` 要求两处一致。

## 在已有部署中启用

边缘代理的上游地址不变。切换时 Kratos 与 Oathkeeper 会重建，登录和 API 中断数秒，进行中的请求和 WebSocket 会断开，安排在低峰时段。

1. 把整个 `external/identity-ingress/` 目录复制到 `${STACK_HOST_ROOT}/identity-ingress`。必须先于容器创建，否则 Docker 会在那里建一个空目录，Caddy 找不到配置而反复重启。
2. 在 `.env` 中确认向 Kratos 提交表单的页面来源。`IDENTITY_INGRESS_ALLOWED_ORIGINS` 留空时使用 `FRONTEND_PUBLIC_URL`，它必须是全小写、不带路径和末尾斜杠的来源；有其他前端时把全部来源都写上。`IDENTITY_INGRESS_ORIGIN_CHECK` 保持 `log`。
3. 换上新的 `docker-compose.yml`，拉取镜像并校验配置。校验失败就不要继续：

   ```bash
   docker compose pull identity-ingress
   docker compose run --rm --no-deps identity-ingress caddy validate --config /etc/caddy/Caddyfile --adapter caddyfile
   ```

4. 先重建 Kratos 与 Oathkeeper，让它们交出端口，再启动身份入口。它需要的端口仍被占用时无法启动：

   ```bash
   docker compose up -d --no-deps kratos oathkeeper && docker compose up -d --no-deps identity-ingress
   ```

5. 确认 `docker compose ps identity-ingress` 显示 `healthy`，两个公开域名的响应都带 `Via: 1.1 Caddy`，然后登录一次、打开一个需要登录的页面，再上传一次。
6. 看几天日志，再决定是否改为 `enforce`，见下文「来源检查」。

backend 只多了一个环境变量 `BACKEND_INTERNAL_PORT`，与这次切换无关，留空时行为与原来相同；下一次不带服务名的 `docker compose up -d` 会因此重建它。

## 回滚

旧的 `docker-compose.yml` 里没有这个服务，所以先用新文件移除它，让出端口，再换回旧文件：

```bash
docker compose rm -sf identity-ingress
# 换回旧的 docker-compose.yml
docker compose up -d --no-deps kratos oathkeeper
```

中断同样只有数秒，没有数据需要恢复。只是来源检查拦了正常请求时不需要回滚，切回 `log` 即可，见「重新加载」。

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
| `IDENTITY_INGRESS_ALLOWED_ORIGINS` | 无，必填；compose 在未设置时传入 `FRONTEND_PUBLIC_URL` | 允许的来源，用空格分隔，如 `https://toolbox.example.com`。全小写，不带路径和末尾的斜杠 |
| `IDENTITY_INGRESS_ORIGIN_CHECK` | `log` | `log` 或 `enforce`，其他值（包括空值）使配置无效。启动时使用；重新加载时由 `reload.sh` 的参数决定 |
| `IDENTITY_INGRESS_KRATOS_UPSTREAM` | `kratos:4433` | |
| `IDENTITY_INGRESS_OATHKEEPER_UPSTREAM` | `oathkeeper:4455` | |
| `IDENTITY_INGRESS_BACKEND_UPSTREAM` | `backend:16667` | compose 按 `BACKEND_INTERNAL_PORT` 传入 |
| `IDENTITY_INGRESS_KRATOS_PORT`、`IDENTITY_INGRESS_OATHKEEPER_PORT`、`IDENTITY_INGRESS_RELAY_PORT` | `4433`、`4455`、`4480` | 监听端口 |
| `IDENTITY_INGRESS_BIND` | `0.0.0.0` | 监听地址 |
| `IDENTITY_INGRESS_ADMIN` | `localhost:2019` | Caddy 管理接口，重新加载时使用，不要对外开放 |

## 重新加载

[`reload.sh`](reload.sh) 先校验再加载，无效的配置不会影响运行中的实例。进行中的请求有 2 分钟完成，已建立的 WebSocket 保留 1 小时；切换瞬间刚到达的个别连接可能被重置。

每次都要写明来源检查的模式，切换模式不需要重启：

```bash
docker compose exec identity-ingress sh /etc/caddy/reload.sh enforce
```

模式只认参数 `log` 或 `enforce`，不写就拒绝执行；成功后最后一行输出 `origin check: <模式>`。不要直接运行 `caddy reload`：容器的环境变量在创建时就固定了，它会按旧值加载，把已经切到 `enforce` 的检查悄悄改回 `log`。

重新加载只影响运行中的进程，容器重启后按创建时的环境变量启动。停止或重建容器时，Docker 在 10 秒后结束进程，未完成的请求和 WebSocket 会断开，所以改 `Caddyfile` 用重新加载，不要重建。要让 `enforce` 一直有效，还要修改部署用的环境变量并重建容器：只改变量，对已有的容器不起作用。

其他变量取自执行 `reload.sh` 的环境，默认就是容器创建时的值；用 `docker compose exec -e` 临时改过的，重建容器之前每次重新加载都要再带上。

`/etc/caddy` 要挂载整个目录，不要只挂载单个文件：替换文件后，单文件挂载仍指向旧内容。

## 测试

`internal/architecture/identity_ingress_live_test.go`（build tag `ingress_live`，普通的 `go test ./...` 不编译它）启动真实的 Caddy，上游是测试进程里的替身。约需一分钟，加 `-short` 跳过其中等待静默连接的一项后只要几秒：

```bash
IDENTITY_INGRESS_IT_CADDY=/path/to/caddy \
  go test -race -tags ingress_live -count=1 -run TestIdentityIngress ./internal/architecture
```

改动这个目录或该测试的 PR 会触发 GitHub Actions 的 `Identity ingress`，它不属于 `CI OK`。整套身份服务的端到端测试也经过身份入口，见 [Ory 套件使用说明](../../docs/ory-suite-usage.zh-CN.md) §11.3。
