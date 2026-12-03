# doolla.ai 数据库验收

> 历史验收记录。文中的接口和命令按当前命名展示，原始测试日期、结果及二进制指纹对应更名前的构建。

2026-11-25 补验通过：发行版 SDK 通过 Argus ODBC 0.7.0、unixODBC 2.3.14 查询 Apache HiveServer2 4.0.1 的双行表。下列 11 月 23 日结果为初次验收记录。[最新部署与集成验收](Go-8089升级与本地集成验收.md)

2026 年 11 月 23 日在本机从 更名前的 Go 工作区运行。服务探针调用与 CLI 共用的 `database.Open`，将连接池传给 `doolla.SQLTool.Run`，并检查工具返回的 `dataframe`、行列数和值。SQLite 和 MES 另有业务数据断言。11 个后端中有 9 个已连接真实引擎并核对结果，BigQuery 和 Snowflake 缺少云端验收配置。

| 后端 | 状态 | 服务版本与验收结果 |
| --- | --- | --- |
| SQLite | 通过 | SQLite 3.50.4，使用文件数据库按地区汇总得到 7 和 3。已验证 CSV 转柱状图、跨用户读取被拒绝、只读连接拒绝更新及可写连接更新 3 行。 |
| DuckDB | 通过 | DuckDB v2.0.0，内存数据库返回一行一列 42。两个并行占用的物理连接都能读到初始化 SQL 创建的会话临时视图，初始化失败时重试仍返回错误。CLI 已验证省略 DSN 的启动和初始化报错。 |
| PostgreSQL | 通过 | PostgreSQL 18.6，在独立数据目录启动数据库，经 Unix 套接字使用 pgx 查询得到 42。 |
| MySQL | 通过 | MySQL 26.7.0，在独立数据目录启动 mysqld，经 Unix 套接字查询得到 42。 |
| Microsoft SQL Server | 通过 | Microsoft SQL Server 2022 Developer，镜像构建版本 16.0.4265.3。在独立临时容器中使用 go-mssqldb 直连，查询得到 42。 |
| Trino | 通过 | 标准 `doolla_trino` 驱动连接 Trino 484。解压源码发行包后编译，在 Chrome 核对双聚合、第二张业务表、跨 catalog 关联和查询错误反馈。 |
| Presto | 通过 | 官方 PrestoDB 0.300-01f660f，独立本机协调器，Temurin 21。标准 Presto DSN 经 Go 驱动与 SQLTool 实测常量 42 和三行求和 42，每次均返回一行一列。Trino 484 的 MES 兼容性另见下文。 |
| ClickHouse | 通过 | 官方 ClickHouse 26.10.10.3 原生服务，绑定回环地址并使用独立数据目录。clickhouse-go 通过原生 TCP 协议查询得到 42。 |
| Hive | 通过 | Apache HiveServer2 4.0.1，以原生 Thrift 和 NOSASL 连接独立服务，SQLTool 返回 42，CLI 启动连接检查后首页返回 HTTP 200。已有 ODBC DSN 的驱动选择通过回归测试，厂商 ODBC 驱动与生产认证待现场验证。 |
| Oracle | 通过 | Oracle AI Database 26ai Free Lite 23.26.4.0.0。首次使用实例初始化账号登录被拒绝，在独立 PDB 中创建仅有 CREATE SESSION 权限的测试账号后，Go 驱动对 DUAL 查询得到 42。 |
| BigQuery | 缺少服务配置 | 需要获准使用的 GCP 项目、数据集、区域和查询身份，可使用已配置的应用默认凭据或只读账号。 |
| Snowflake | 缺少服务配置 | 需要 Snowflake 账号标识、数据库、schema、可用仓库和查询身份。 |

PrestoDB 的协调器报告查询状态为 `FINISHED`。常量查询 ID 为 `20261123_125710_00000_xej2p`、`20261123_125710_00002_xej2p`。聚合查询 `SELECT sum(n) AS answer FROM (VALUES 10, 12, 20) AS sample(n)` 的 ID 为 `20261123_125710_00001_xej2p`。

旧 MES 演示入口使用自定义 HTTP transport 转换 Presto 和 Trino 请求头并限制可执行的 SQL。已验证订单汇总返回一行两列，尝试读取订单明细时被拒绝。MES 验收使用以下两项聚合。Go 工具拿到实际行值后才判为通过。Go 工具直测的 Trino 查询 ID 为 `20261120_173701_00024_vmhby`。Chrome 中文复验由本机 Qwen2.5:1.5b 生成统计 SQL，得到 4100 / 4100，Trino 查询 ID 为 `20261120_181059_00026_vmhby`。见[本轮功能与真实服务验收](Go-功能与真实服务验收.md)。

```sql
SELECT count(*) AS total_orders, count(DISTINCT moid) AS unique_order_ids
FROM mes.dbo.pro_mo
```

## 本地复测

在仓库根目录执行下列命令。SQLite 测试自建临时数据。DuckDB 空 DSN 会创建内存数据库。

```sh
go -C src/doolla test -count=1 -run '^(TestQueryAndVisualization|TestExplainUpdateReturnsQueryPlan)$' -v .
DOOLLA_TEST_DSN_DUCKDB='' go test \
  -race -tags doolla_duckdb -count=1 -run '^TestDuckDB|^TestLiveBackends$/^duckdb$' -v ./tests/drivers
```

其他后端使用各自获准访问的 DSN。在终端从凭据管理器导入 `DOOLLA_TEST_DSN_<大写后端名>`，如 PostgreSQL 的 `DOOLLA_TEST_DSN_POSTGRES`，再用以下命令选择对应子测试。环境变量缺失时子测试会显示 `SKIP`，只有对应子测试显示 `PASS` 才代表服务验收成功。

```sh
backend=postgres
go test -mod=readonly \
  -tags "doolla_${backend}" -count=1 -run "^TestLiveBackends$/^${backend}$" -v ./tests/drivers
```

参数 `backend` 支持 `bigquery`、`clickhouse`、`duckdb`、`hive`、`mssql`、`mysql`、`oracle`、`postgres`、`presto`、`snowflake` 和 `trino`。Oracle 执行 `SELECT 42 AS answer FROM DUAL`，其余执行 `SELECT 42 AS answer`。Presto 子测试默认连接标准 PrestoDB 端点，现场 MES 测试使用前述 Trino transport 和聚合语句。

Hive 的原生 Thrift 连接可使用形如 `hive://analyst@host:10000/default?auth=NOSASL` 的 DSN。已配置厂商 ODBC 驱动的环境继续使用 `DSN=HiveWarehouse`。Oracle 使用形如 `oracle://user:password@host:1521/FREEPDB1` 的连接信息。

Apple Silicon 上编译 Hive 标签时需设置 unixODBC 头文件和库路径。下面的命令一次构建并检查全部可选驱动注册。构建检查与上表中的服务验收分别记录。

```sh
CGO_CFLAGS="-I$(brew --prefix unixodbc)/include" \
CGO_LDFLAGS="-L$(brew --prefix unixodbc)/lib" \
go test -mod=readonly -count=1 \
  -tags 'doolla_bigquery doolla_clickhouse doolla_duckdb doolla_hive doolla_mssql doolla_mysql doolla_oracle doolla_postgres doolla_presto doolla_snowflake doolla_trino' ./tests/drivers
```

DSN 形式及 DuckDB SDK 和 CLI 参数见[数据库驱动说明](../../src/doolla/integrations/database/README.md)。

### 标准 Trino 数据源验收

使用独立端口和本地记忆目录，从源码发行包构建 `doolla_trino doolla_mssql` 双驱动服务。用 Trino CLI 先取得基准，再在 Chrome 中发送中文问题，对照实际的 `run_sql`、SSE 结果表及最终答复。验证了工单行数与去重数、另一张业务表的零计数，以及两个 SQL Server catalog 之间的去重关联；不存在的表在思考过程中显示工具失败，答复提示本轮未取得结果。该轮覆盖同一 SQL Server 的两个 catalog。

在同一台客户端预热连接后，对同一张表交替从 SQL Server 和 Trino 各执行 20 次，统计从提交 SQL 到读完结果的时间（毫秒）。两条路径每次计数均相同。

| 查询 | SQL Server 中位数 / P95 | Trino 中位数 / P95 | 本次 Trino 执行计划 |
|---|---:|---:|---|
| `COUNT(*)` | 12.8 / 33.3 | 115.2 / 180.8 | 在 SQL Server 执行计数 |
| `COUNT(DISTINCT moid)` | 12.8 / 15.6 | 165.8 / 224.8 | 从源端读取工单号，再在 Trino 去重聚合 |

以上为本次本地部署样本。复测应使用同一数据快照或校对每轮结果，并用 `EXPLAIN` 确认当前连接器、字段类型和查询计划。协议回归覆盖 HTTPS Basic、证书拒绝、分页及中途权限错误、空行集、空值、数值精度与取消。在仓库根目录执行：

```sh
export DOOLLA_TEST_DSN_TRINO='http://analyst@127.0.0.1:18080?catalog=mes&schema=dbo'
go test -race -tags doolla_trino ./tests/drivers -run 'TestTrino|TestLiveBackends/trino'
```


### Oracle 与 SQL Server 的异构关联

2026 年 12 月 3 日，本机 18109 使用 Trino 484 读取 MES SQL Server 和独立的 Oracle AI Database Free Lite 23.26.4.0.0（FREEPDB1）。Oracle 存放四行验收分类字典，连接账号只有显式的 `CREATE SESSION` 和字典表的 `SELECT` 授权。

SQL Server 直连基准与 Go `run_sql` 的跨库结果一致：正数量工单 4,379 条、零数量工单 1 条。SQL Server、Oracle 和 Trino 的 Go 直连探针均通过。Chrome 对 18109 的自然语言问数完成四次 `run_sql` 调用，该轮最终状态为 `succeeded`，结果表和中文答复均包含 `POSITIVE` 4,379 和 `ZERO` 1。Trino 记录的跨库查询 ID 为 `20261203_033321_00023_jfnyu`。计数反映验收时点的数据。

接入配置、测试字典、查询 SQL、自动比对命令及 Oracle 直连的长口令限制见 [Trino 与 Oracle 示例](../../examples/trino-oracle/README.md)。

### 在 GitHub Actions 复跑跨库验收

打开 **Actions → Doolla CI → Run workflow**，选择 `main`，勾选 `live_databases`。Go 和浏览器检查通过后，`Database acceptance` 会在 GitHub 的临时 Ubuntu runner 上启动 Oracle Free、SQL Server 和 Trino。SQL Server 写入六行合成工单，Oracle 加载示例字典，测试通过三个 Go 驱动连接真实引擎，再对比直连与跨库结果。期望的正、零、负和空值工单数分别为 2、2、1 和 1。测试凭据在当次作业中生成，容器和数据卷随作业清理。

[工作流](../../.github/workflows/go.yml) · [数据准备和验收命令](../../.github/ci/databases/test.sh)
