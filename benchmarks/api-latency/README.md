# 工具箱读取 API 延迟实验

Go 入口只装配现有的 Fiber 路由、Ent、lib/pq、pgx 和 Redis 客户端。Python 对照是本机只读的 ASGI 应用，用 Uvicorn、httptools、uvloop、asyncpg、redis-py/hiredis 和 orjson。两者直连同一临时 PostgreSQL 和 Redis。这个对照只实现已绑定身份、只读、无资料变更的实验路径，不是可部署的工具箱替代后端。

| 请求场景 | 工作量 |
|---|---|
| 健康检查 | 顺序探活工具箱 PG、Redis、游戏数据 PG 池；两个 PG 池连同一数据库，未加载复原 schema。Go 使用两个驱动原有的 Ping；Python 用 SELECT 1 代替空 SQL，各一次往返。 |
| 工单首页 | 验证代理头，查询 Kratos subject 对应的本地用户，检查属主及封禁，再 count 和分页取整行。每个用户有 25 条，首页返回 20 条；另测 status=closed 返回空页。 |
| 游戏头像框 | Redis 读取私有 API 配置，校验 token/UA；查 verified 绑定及未封禁属主，再按用户资格查目录。命中样本是 granted 的非爱发电账号，返回完整横竖框；未命中也执行真实绑定查询。两端均逐次解码项目的 frame catalog。 |

固定 512 个虚构用户、512 个绑定、12,800 条工单，不使用生产配置、数据或身份服务。没有外部代理、access logger、压缩或限流。工单成功路径两端都是 4 次 SQL 请求；头像框命中为 Redis GET + 2 次 SQL。Python 用参数化 SQL，不模拟 Ent 的 SQL 生成、扫描和实体分配；asyncpg 使用其原生协议和语句缓存。这些差异属于被测栈，不能解释为语言本身的时间。连接池上限各 16；Python 只读池不对每次归还执行会产生额外往返的 session reset。

## 重跑

从仓库根目录执行。需要 Go（版本见 go.mod）、Python 3.13、uv、Docker、redis-server。在单独的终端启动两个本地服务，端口和数据库均为本实验专用：

```sh
docker run -d --rm --name haruki-language-bench-pg -p 127.0.0.1:35432:5432 \
  -e POSTGRES_PASSWORD=local-bench -e POSTGRES_DB=languagebench postgres:18.6-alpine
redis-server --bind 127.0.0.1 --port 36379 --save '' --appendonly no
```

```sh
B=$(mktemp -d)
uv venv --python 3.13 "$B/venv"
uv pip install --python "$B/venv/bin/python" -r benchmarks/api-latency/requirements.txt
go build -o "$B/go-api" ./benchmarks/api-latency
go build -o "$B/driver" ./benchmarks/api-latency/driver
"$B/go-api" schema
docker exec -i haruki-language-bench-pg psql -X -v ON_ERROR_STOP=1 -U postgres -d languagebench < benchmarks/api-latency/seed.sql
GOMAXPROCS=1 "$B/go-api" &
GO_PID=$!
"$B/venv/bin/python" benchmarks/api-latency/python_api.py &
PY_PID=$!
# Wait for both startup messages before starting the driver.
"$B/driver" > "$B/baseline.csv"
```

诊断一：另起 Python 实例，设置 BENCH_PY_PORT=38083 和 BENCH_STATEMENT_CACHE=0，再以 BENCH_PY_PORT=38083 BENCH_TICKETS_ONLY=1 启动 driver。诊断二：停止单核运行的 Go 实例，去掉 GOMAXPROCS 重启，以 BENCH_C8_ONLY=1 启动 driver，Python 用默认缓存的原实例。结束后停止自己启动的服务并运行 `docker stop haruki-language-bench-pg` 删除临时数据库。

## 样本和统计口径

Apple M4（10 个逻辑 CPU），macOS/arm64；源代码 1b7052c，Go 1.27.3、Fiber 3.5.0、CPython 3.13.12、PostgreSQL 18.6（本机 OrbStack）、Redis 8.0.2。主实验 Go 的 GOMAXPROCS=1，Python 为单进程单事件循环，不限制数据库 CPU。另测 Go 使用本机默认并行度。

同一 Go HTTP 客户端，不带压缩，复用连接，读完整个响应体才停止计时。并发 1、8 是固定数量的闭环客户端（完成一个再发下一个），不是固定到达率、极限吞吐或过载测试。每个并发度 × 场景 × 实现先热身 200 次，再做 4 轮，每轮 1,024 次；交替先测 Go、先测 Python。每轮轮询所有 512 个 ID 两遍。计时前检查 24 对 HTTP 状态和 JSON 内容（只忽略实时生成的时间）；包含跨用户、伪造用户头和错误 token 的拒绝。计时期间有非 200 或传输错误即终止。

CSV 中 all 行是把同一条件下 4,096 个单次请求合并后，用 nearest-rank 直接算 P50/P95/P99，不是取四轮分位数的均值。保留每轮结果便于查看抖动。样本属于热库、小数据集、本机 HTTP 客户端端到端计时；生产 access log 是真实流量下的后端计时，二者不能直接相除。

## 工单列表的 Go 驱动对照

使用上面的 schema、seed 和两个二进制，每个 Go 实例设置 `GOMAXPROCS=1`。同一个 Ent 客户端和 Fiber handler 根据 `BENCH_GO_DRIVER` 选择工具箱主库的 database/sql 驱动。游戏数据连接池保持原配置。Python 使用同一实现，`BENCH_STATEMENT_CACHE=100`。同时运行四个实例时，临时 PostgreSQL 的启动命令在镜像名之后加 `-c max_connections=200`。

| BENCH_GO_DRIVER | 工具箱主库驱动和模式 | HTTP 端口 |
|---|---|---:|
| pq | 原版 lib/pq | 38081 |
| pgx-cache | pgx stdlib，cache_statement，每连接缓存 100 个语句 | 38083 |
| pgx-no-cache | pgx stdlib，describe_exec，每次描述再执行，禁用语句和描述缓存 | 38084 |
| pgx-exec | pgx stdlib，exec，单次往返、文本传输，禁用语句和描述缓存 | 38085 |

两轮实验均启动 pq、pgx-cache 和 Python（38082），另一个 Go 实例在第一轮使用 pgx-no-cache，第二轮换成 pgx-exec。Go 实例启动时在同一数据库会话执行参数化探针并检查 pg_prepared_statements。每轮用以下相应命令测量，等 driver 完成再切换实例。

```sh
BENCH_DRIVER_MATRIX=1 "$B/driver" > "$B/ticket-driver-matrix.csv"
BENCH_DRIVER_MATRIX=1 BENCH_PGX_EXEC=1 "$B/driver" > "$B/ticket-driver-exec.csv"
```

每个场景的四轮依次轮换四个实例的执行顺序。每个实例都校验首页、空页、跨用户和伪造身份头的结果。CSV 中的 go 是 lib/pq，python 是开缓存的 asyncpg。

## 公开读取用户上传的 Suite / MYSEKAI

`BENCH_UPLOAD_READ=1` 测 `GET /api/public/jp/{suite,mysekai}/{id}`，不带字段过滤。Go 注册项目现有 public handler。主库分别走 lib/pq、pgx cache_statement、pgx describe_exec，游戏数据池在三个实例中均使用项目的 pgxpool。Python 使用前述 asyncpg 对照实例。绑定与属主每次从主库读取。Suite 还会读取公开字段配置；回源时各端都会重读游戏数据版本以确认缓存写入，写入压缩响应及其索引。

在上述临时数据库创建 Ent schema 并执行 seed.sql 后运行：

```sh
"$B/go-api" game-schema
docker exec -i haruki-language-bench-pg psql -X -v ON_ERROR_STOP=1 -U postgres -d languagebench < benchmarks/api-latency/upload-read-seed.sql
export BENCH_HARVEST_SCHEMAS='{"cn":"data/suite_user_cn_6.4.0.avsc"}'
# 在四个终端从仓库根目录启动以下实例，均继承上面的配置。
GOMAXPROCS=1 BENCH_GO_DRIVER=pq "$B/go-api"
GOMAXPROCS=1 BENCH_GO_DRIVER=pgx-cache "$B/go-api"
GOMAXPROCS=1 BENCH_GO_DRIVER=pgx-no-cache "$B/go-api"
"$B/venv/bin/python" benchmarks/api-latency/python_api.py

# 在另一终端运行。差分检查会暂时改动专用测试数据库的绑定和游戏表。
"$B/venv/bin/python" benchmarks/api-latency/parity_reads.py
for port in 38081 38082 38083 38084; do
  curl -fsS -o /dev/null "http://127.0.0.1:$port/public/jp/suite/1" || exit 1
done
redis-cli -p 36379 DEL haruki:config:runtime
BENCH_UPLOAD_READ=1 "$B/driver" > "$B/public-reads-parity.csv"
```

每个 Suite 含 2,048 张卡，公开字段为 userCards、upload_time。MYSEKAI 含 1,024 条音乐记录，位于 updatedResources 内。这组计时请求使用普通 JSON 合成数据，客户端请求 gzip 并读取整个压缩响应。compact 展开、采集地图复原、字段投影和条件 304 由单独的差分验证覆盖。正式计时前，对照检查 ID 1 和 512 的冷、热响应，解压后逐字节相等，并检查未公开账号及不存在的账号均返回 404。

每轮访问 512 个不同账号，每个账号恰好一次。命中组由待测实例自行预热所有响应。未命中组在计时前删除这 512 个账号的版本 memo、fallback、正文和索引。每批自动检查计时前后的 Redis 键数。未命中组包含游戏库读取、压缩及写缓存，PG 页缓存维持热状态。每个实现 × 数据类型 × 缓存状态 × 并发度采样 8 轮，各 4,096 个请求；四个实例轮换顺序，使用与工单实验相同的计时和分位数算法。


Python 从项目的 Suite、MYSEKAI 注册表读取列名、别名、存储类型和 updatedResources 的子字段。Suite 根据运行时公开字段配置生成投影。普通 JSON 列直接拼入响应，compact 列按实际枚举字典展开，采集地图按配置的区域 AVSC 复原，文件内容摘要参与版本缓存键。对照包括响应正文缓存、版本缓存、数据库故障回退、按版本复核写入、有效期、同键并发合并及内容编码协商。绑定查询在 Go 中走 Ent，在 Python 中走参数化 SQL。

[当前结果](public-reads-parity.csv) 使用目录驱动的 Python 实现。[旧结果](public-reads.csv) 使用仅支持固定样本的 Python 实现。两个文件分别保留本轮与上一轮的结果。

[差分检查](parity_reads.py) 为每端分别清除专用缓存，比较首次与再次 GET 的状态、Content-Type、Content-Encoding、Vary、X-Upload-Time、解压后 JSON，以及生成的 Redis 键和 TTL。独立用例包括五区、两组路由前缀、字段变化、多键与无效键、用户数据隐私过滤、超大 ID、compact 别名和枚举、extra、地图数组与错误布局、空版本、拒绝访问、游戏表不可用时的 fallback、旧缓存编码和损坏条目的重建。完整 JSON 的对象成员顺序在存在额外字段时可因 Go map 遍历而不同，差分检查比较 JSON 内容；原计时样本另要求解压后字节相同。

本轮差分校验共 86 个 GET 组合，每个分别检查两端的冷、热响应。另有 1 个并发校验，在游戏表上短暂加锁并发出 12 个同键 GET，在 PostgreSQL 的锁视图里核对只有一个读者等待，再提高上传版本并释放锁。所有请求须返回新版本，Redis 中不得出现旧版本正文键。

## 需要展开或复原的公开读取（仅回源）

在全新的本地 languagebench 中建立 Ent 和 game schema，运行 seed.sql，再执行下列命令。四个 API 实例与上一节相同，均配置 CN 采集地图 AVSC。驱动从仓库根目录运行。

```sh
docker exec -i haruki-language-bench-pg psql -X -v ON_ERROR_STOP=1 -U postgres -d languagebench < benchmarks/api-latency/transform-seed.sql
redis-cli -p 36379 SET haruki:config:runtime '{"publicApiAllowedKeys":["userMusicResults","upload_time"]}'
BENCH_UPLOAD_READ=1 BENCH_TRANSFORMS=1 "$B/driver" > "$B/transforms.csv"
```

CN Suite 存的是列数组和枚举表，每个账号须展开 2,048 条 userMusicResults。CN MYSEKAI 存的是位置数组：8 张地图，每张有 32 个采集物和 32 条掉落。驱动先分别校验四端 ID 1 和 512 的解压后完整 JSON、展开行的值及复原后的嵌套字段，再检查私有与不存在账号均为 404。JSON 对象键顺序及 gzip 字节允许不同。两种负载分别在并发 1、8 下测量；每轮删除全部 512 个账号的 4 类缓存键（包含 schema 摘要和 Suite 公开字段摘要），确认计时前为零，计时后全部重新生成。每个账号在一轮中只读一次，PG 页缓存保持热状态。结果是客户端读取完整 gzip 响应的耗时，包含鉴权查询、回源、转换、压缩及缓存写入，不单独测转换函数。逐轮与合并分位数见 [transforms.csv](transforms.csv)。

## 回源分段计时

复用上一节的专用环境、样本、配置、单 worker 和轮换顺序。用下面的命令构建带探针的 Go 实例，在相同的三个端口分别按原配置启动。Python 实例改用 stages/python_stages.py 启动。Go 探针通过编译 overlay 加入实际 handler 和游戏库方法。每批中的账号唯一，这使计时器能把独立 singleflight 的阶段归回原请求。Python 用 ContextVar 随请求及其 load task 传递计时样本。

```sh
python3 benchmarks/api-latency/stages/build.py "$B/go-stages"
# 在对应终端用 go-stages 启动三个 Go 实例，替换原 Python 服务：
"$B/venv/bin/python" benchmarks/api-latency/stages/python_stages.py
# 用当前源码构建 driver，并从仓库根目录执行：
BENCH_UPLOAD_READ=1 BENCH_TRANSFORMS=1 BENCH_STAGE_CSV="$B/raw.csv" "$B/driver" > "$B/e2e.csv"
python3 benchmarks/api-latency/stages/analyze.py "$B/raw.csv" > "$B/stages.csv"
```

[分段统计](stages/results.csv) 以请求为单位，db 累计绑定与属主查询、首次版本查询、游戏正文查询和版本复核的调用耗时，包含池等待及恢复执行的时间。transform 仅包住实际展开或复原函数。gzip 包住压缩调用。write 累计版本 memo、fallback 和正文与索引事务的写入。other 是 handler 内扣除四段后的剩余时间（含读 Redis、取公开字段配置、响应组装及任务切换等）。outside 是完整 HTTP 延迟扣除 handler 时间。每个阶段分别取分位数。near_e2e_p95_mean_ms 是按端到端耗时排序后取第 94–96 百分位这一批请求，再对每个阶段取均值，因此同批的互斥阶段可以相加。

Python 的 other_busy 记录本请求在 handler 内时，单事件循环在其他请求同步转换和 gzip 调用中度过的墙钟时间。db_overlap 和 write_overlap 分别是其中落在本请求查库及写 Redis 调用期间的时间。这三个量与阶段耗时有重叠，单并发对照的三个量均应为零。Redis、PG 本身的服务端执行时间不在本次采样范围内。
