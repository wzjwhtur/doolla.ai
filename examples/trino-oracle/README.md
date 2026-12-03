# 通过 Trino 关联 Oracle 与 SQL Server

Doolla 连接 Trino 协调器，协调器负责访问两个数据库。此示例适用于 Trino 484、Oracle 23 或以上版本，以及已经配置好的 SQL Server catalog `mes`。

1. 在协调器和所有 worker 的启动环境中设置 `ORACLE_JDBC_URL`、`ORACLE_READ_USER`、`ORACLE_READ_PASSWORD`。服务名形式的 JDBC URL 示例为 `jdbc:oracle:thin:@//oracle-host:1521/FREEPDB1`。节点需要能解析该主机名并访问监听端口。
2. 把 [oracle.properties](oracle.properties) 放到各 Trino 节点的 `etc/catalog/`。按集群部署方式重新加载静态 catalog。在 Trino 中运行 `SHOW SCHEMAS FROM oracle`，再用 `SHOW TABLES FROM oracle.<schema>` 核对账号可见的对象。
3. 对已有 Oracle 业务库，为连接账号授予 `CREATE SESSION` 和目标对象的 `SELECT`。要重现本示例，在测试 PDB 中准备独立的表所有者 `DOOLLA_DEMO` 和登录账号 `DOOLLA_READER`，前者需要建表权限及表空间配额。用表所有者执行一次 [quantity-class.sql](quantity-class.sql)，这会创建并填充四行测试字典并授权读取。
4. 在 Trino 中运行 [cross-source.sql](cross-source.sql)。该查询按 SQL Server 工单数量的正、零、负和空值分类，再从 Oracle 读取类别名。查询保留所有实际出现的类别。名称为空表示 Oracle 缺少相应字典项。各类计数之和应等于同一时点的 `SELECT count(*) FROM mes.dbo.pro_mo`。
5. 使用带 `doolla_trino` 构建标签的 `doolla-db`，设置 `DOOLLA_DATABASE=trino` 和现有协调器的 `DOOLLA_DSN`。在对话中提问：“根据 mes.dbo.pro_mo 的 moqty 正、零、负、空值映射 P、Z、N、U，关联 oracle.doolla_demo.order_quantity_class 的 class_code，列出 class_name 和工单数。” 将实际执行的 SQL 和答复与第 4 步对照。

本次实测中，Oracle 26ai 的 JDBC 账号使用 39 字节 ASCII 口令可以通过 Trino 查询。同一口令用于 Go 直连时，当前驱动 go-ora v2.9.0 返回 `ORA-01017`。使用单独的 30 字节随机口令后，Go 直连通过。若现场要求更长口令，可以沿用 Trino 路径。[go-ora 上游问题 #774](https://github.com/sijms/go-ora/issues/774)

构建、TLS 和 DSN 参数见[配置参考](../../docs/guide/配置参考.md)。Oracle 服务连接串和权限要求见 [Trino Oracle connector](https://trino.io/docs/484/connector/oracle.html)。

在测试数据稳定时可运行以下验收命令。先通过环境变量注入指向同一 MES 实例的直连 `DOOLLA_TEST_DSN_MSSQL` 和协调器连接串 `DOOLLA_TEST_DSN_TRINO`。测试将 SQL Server 直连的分类计数与 Doolla `run_sql` 执行示例所得的类别名、计数逐项比较。

```sh
DOOLLA_TEST_TRINO_ORACLE_MES=1 go test -mod=readonly -count=1 \
  -tags 'doolla_mssql doolla_trino' -run '^TestLiveTrinoOracleMESJoin$' ./tests/drivers
```
