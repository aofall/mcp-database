# mcp-database

`mcp-database` 是一个使用 Go 编写的 MCP Server，用于让支持 MCP 的 AI 客户端通过标准输入输出方式访问已配置的数据库实例。当前实现支持只读查询、表结构查看和 SQL 执行计划分析。

## 功能

- 从 YAML 配置文件加载一个或多个数据库实例。
- 通过 `execute_select` 工具执行 `SELECT` 或 `WITH` 查询。
- 通过 `describe_object` 工具查看表或视图的字段结构。
- 通过 `get_execution_plan` 工具获取 SQL 执行计划。
- 支持 Oracle、MySQL、PostgreSQL 和达梦数据库。
- 查询结果默认最多返回 50 行，避免上下文过大。

## 环境要求

- 已安装 Go。
- MCP Server 所在机器能够访问目标数据库。
- 数据库账号具备所需的查询、表结构查看和执行计划权限。

## 配置文件

在项目根目录下复制示例配置：

```powershell
Copy-Item examples\example-config.yaml config.yaml
```

然后编辑 `config.yaml`，填入真实数据库连接信息：

```yaml
instances:
  dev_oracle:
    type: "oracle"
    user: "YOUR_USERNAME"
    password: "YOUR_PASSWORD"
    host: "127.0.0.1"
    port: 1521
    serviceName: "YOUR_SERVICE_NAME"

  dev_mysql:
    type: "mysql"
    user: "YOUR_USERNAME"
    password: "YOUR_PASSWORD"
    host: "127.0.0.1"
    port: 3306
    database: "YOUR_DATABASE"
    charset: "utf8mb4"
    executionTimeout: "30s"

  dev_pg:
    type: "pg"
    user: "YOUR_USERNAME"
    password: "YOUR_PASSWORD"
    host: "127.0.0.1"
    port: 5432
    database: "YOUR_DATABASE"
    sslMode: "disable"

  dev_dm:
    type: "dameng"
    user: "YOUR_USERNAME"
    password: "YOUR_PASSWORD"
    host: "127.0.0.1"
    port: 5236
```

数据库类型支持：

- Oracle：`oracle`
- MySQL：`mysql`
- PostgreSQL：`postgresql`、`postgres`、`pg`
- 达梦：`dameng`、`dm`

每个实例可设置 `executionTimeout`，例如 `"500ms"`、`"30s"` 或 `"2m"`。缺省时默认 **30 秒**，解析时会忽略首尾空白，仅接受正数时长。该时限适用于 `execute_select`、`describe_object` 和 `get_execution_plan`，涵盖等待连接、执行 SQL 和读取结果。达到时限时，工具错误会显示实例、工具名和配置时限，已读取的部分结果将被丢弃。

启动时，每个数据库实例使用独立的 **10 秒**连接探测预算。

PostgreSQL 的会话级 `statement_timeout` 保留 100 毫秒的服务端兜底余量，MCP 仍按配置时限发出取消。
支持 `max_execution_time` 的 MySQL 使用该会话参数。应用触发取消时，会通过同账号的独立连接发出 `KILL CONNECTION`，终止本次操作独占的服务端会话，并丢弃该连接。
达梦通过独立连接调用 `SP_CANCEL_SESSION_OPERATION`，需要数据库允许该账号取消目标会话的操作。为确保取消命令指向正在执行的会话，达梦适配层关闭驱动内部重连和读写分离，连接失效后由连接池重新建立。
Oracle 执行期间使用驱动的协议中断，取数阻塞时会断开连接。若需要数据库端独立强制执行 Oracle 时限，可由 DBA 为 MCP 账号配置 Resource Manager 的 `SWITCH_ELAPSED_TIME` 和 `CANCEL_SQL`。

`examples\example-config.yaml` 只应保存占位示例，可以提交到 Git。`config.yaml` 会保存真实数据库账号、密码、主机地址和服务名，已经被 `.gitignore` 忽略，绝对不要提交到 Git。

## 构建

```powershell
go mod tidy
go build -o mcp-database.exe .
```

达梦驱动以独立本地 Module 的形式保存在项目的 `dm` 目录中。源码构建时必须保留该目录；构建完成后的可执行文件运行时不需要额外携带驱动源码。

在 macOS 上，达梦驱动支持普通连接和内置加密算法，但不支持通过 `cipherPath` 配置的第三方加密插件。如果服务端要求使用外部加密算法，连接会返回明确的不支持错误，不会静默降低加密级别。

## 运行

默认读取当前工作目录下的 `config.yaml`：

```powershell
.\mcp-database.exe
```

也可以通过命令行参数指定配置文件：

```powershell
.\mcp-database.exe -config D:\Projects\mcp-database\config.yaml
```

本服务使用 stdio 作为 MCP 传输方式，因此应由 Claude Desktop、Cursor 等 MCP 客户端直接启动可执行文件，而不是通过 HTTP 地址访问。

## MCP 工具

### execute_select

执行以 `SELECT` 或 `WITH` 开头的 SQL。工具先在数据库中开启只读事务，成功后才发送查询，并在读取结果后回滚事务。账号仍应使用最小权限，尤其要限制可执行的存储函数和文件操作权限。

参数：

- `instance`：`config.yaml` 中配置的数据库实例别名
- `sql`：需要执行的 SQL 文本

### describe_object

返回指定 Schema 下表或视图的字段结构信息。

参数：

- `instance`：`config.yaml` 中配置的数据库实例别名
- `schema_name`：Schema 名称
- `object_name`：表名或视图名

### get_execution_plan

对 SQL 执行数据库对应的执行计划命令，并返回格式化后的执行计划文本。

参数：

- `instance`：`config.yaml` 中配置的数据库实例别名
- `sql`：需要分析执行计划的 SQL 文本

## 安全建议

- 不要提交 `config.yaml`。
- `examples\example-config.yaml` 中只能保留脱敏后的占位信息。
- 给 MCP Server 使用的数据库账号应尽量采用只读或最小权限。
- 虽然服务会拒绝非 `SELECT` / `WITH` SQL，但数据库权限仍应从源头限制写入、DDL 和管理操作。
- 谨慎暴露生产库实例别名、连接信息和查询结果给 AI 客户端。
