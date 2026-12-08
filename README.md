# laravel-go-dbmcp

基于 [Laravel for Go](https://go.laravel.com) 的多数据库只读 MCP 扩展包：通过 Streamable HTTP（默认 `/ops/mcp`）向 AI Agent 提供只读表结构内省与只读 SQL 查询工具。

## 特性

- **原生多数据库支持**：复用 `go.laravel.com/db`（`conn.Schema()` + `conn.Pool()`），按宿主注册的驱动自动支持 PostgreSQL、MySQL、MariaDB、SQLite，包本身不引入任何数据库驱动依赖。
- **连接层只读与超时**：通过 `dbmcp.ConfigureReadOnly` 自动按方言注入连接级只读与超时约束（`default_transaction_read_only` / `transaction_read_only` / `PRAGMA query_only = ON`），推荐配合 `OPS_DATABASE_URL` 使用数据库只读账号。
- **开箱即用的只读保护**：静态 Bearer Token 鉴权（未配置令牌时返回 `404`）、首关键字白名单与单语句校验、只读事务、行数与单元格截断。
- **支持按项目扩展工具**：通过 `RegisterTools` 回调在同一个 MCP Server 上追加业务专属只读排障工具。

## 安装与接入

```go
package bootstrap

import (
	dbmcp "github.com/runforyou-ai/laravel-go-dbmcp"
	laravel "go.laravel.com"
	"go.laravel.com/db"
	"go.laravel.com/db/postgres"
)

func Options() laravel.Options {
	return laravel.Options{
		Drivers:   []db.Driver{postgres.Driver},
		Configure: dbmcp.ConfigureReadOnly,
		Packages: []laravel.Package{
			dbmcp.New(),
		},
	}
}
```

## 环境变量

| 变量 | 说明 |
| :--- | :--- |
| `OPS_TOKEN` | 访问 `/ops/mcp` 所需的静态 Bearer Token；留空时端点返回 `404` |
| `OPS_DATABASE_URL` | 可选的只读数据库 DSN（推荐配置独立只读账号）；留空时回退到 `DATABASE_URL` 并注入连接层只读参数 |

### PostgreSQL 14+ 快速创建只读账号示例

```sql
CREATE ROLE ops_ro LOGIN PASSWORD 'replace-me';
GRANT pg_read_all_data TO ops_ro;
ALTER ROLE ops_ro SET default_transaction_read_only = on;
ALTER ROLE ops_ro SET statement_timeout = '3s';
ALTER ROLE ops_ro SET lock_timeout = '500ms';
```

## 内置 MCP 工具

- `ops_db_tables`：基于 `db.SchemaBuilder` 列出当前数据库方言、表与视图清单；传入 `table` 时返回列定义、索引与外键。
- `ops_db_query`：在只读与超时保护下执行只读 SQL 查询，自动截断行数（默认 50 / 上限 200）与长文本（默认 500 字符）。
