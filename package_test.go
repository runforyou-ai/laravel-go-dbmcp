package dbmcp_test

import (
	"context"
	"encoding/json"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	laravel "go.laravel.com"
	"go.laravel.com/config"
	"go.laravel.com/db"
	"go.laravel.com/db/sqlite"
	"go.laravel.com/laraveltest"

	dbmcp "github.com/runforyou-ai/laravel-go-dbmcp"
)

func newSQLiteTestClient(t *testing.T, extraEnv map[string]string, pkgOpts ...func(*dbmcp.Config)) *laraveltest.Client {
	t.Helper()

	dbPath := filepath.Join(t.TempDir(), "test.sqlite")
	env := map[string]string{
		"DATABASE_URL": "sqlite:" + dbPath,
	}
	for k, v := range extraEnv {
		env[k] = v
	}

	opts := laravel.Options{
		Drivers:   []db.Driver{sqlite.Driver},
		Configure: dbmcp.ConfigureReadOnly,
		Packages: []laravel.Package{
			dbmcp.New(pkgOpts...),
		},
	}

	client := laraveltest.New(t, opts, laraveltest.Env(env))
	seedTestSchema(t, client.Context())
	return client
}

func seedTestSchema(t *testing.T, ctx context.Context) {
	t.Helper()

	conn := db.From(ctx)
	if err := conn.Schema().Create(ctx, "users", func(table *db.Blueprint) {
		table.ID()
		table.String("name")
		table.String("email").Unique()
		table.String("note").Nullable()
	}); err != nil {
		t.Fatalf("create users table: %v", err)
	}
	if err := conn.Schema().Create(ctx, "posts", func(table *db.Blueprint) {
		table.ID()
		table.ForeignID("user_id").Constrained()
		table.String("title")
	}); err != nil {
		t.Fatalf("create posts table: %v", err)
	}

	for _, row := range []db.Values{
		{
			"name":  "Alice",
			"email": "alice@example.com",
			"note":  "short note",
		},
		{
			"name":  "Bob",
			"email": "bob@example.com",
			"note":  strings.Repeat("a", 120),
		},
		{
			"name":  "Carol",
			"email": "carol@example.com",
			"note":  `{"role":"admin","active":true}`,
		},
	} {
		if err := db.Table("users").Insert(ctx, row); err != nil {
			t.Fatalf("seed users: %v", err)
		}
	}
}

func callMCP(t *testing.T, client *laraveltest.Client, token string, body map[string]any) map[string]any {
	t.Helper()

	payload, err := json.Marshal(body)
	if err != nil {
		t.Fatalf("marshal MCP request: %v", err)
	}
	req := client.WithHeader("Accept", "application/json, text/event-stream")
	if token != "" {
		req = req.WithHeader("Authorization", "Bearer "+token)
	}
	resp := req.PostBody("/ops/db/mcp", "application/json", payload)
	resp.AssertStatus(http.StatusOK)

	var out map[string]any
	if err := json.Unmarshal([]byte(resp.Body), &out); err != nil {
		t.Fatalf("unmarshal MCP response: %v (body=%s)", err, resp.Body)
	}
	return out
}

func TestAuthAndDisabledState(t *testing.T) {
	t.Parallel()

	disabled := newSQLiteTestClient(t, nil)
	disabled.PostJSON("/ops/db/mcp", map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/list"}).
		AssertStatus(http.StatusNotFound)

	client := newSQLiteTestClient(t, map[string]string{
		"OPS_DB_TOKEN": "secret-ops-token",
	})
	client.PostJSON("/ops/db/mcp", map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/list"}).
		AssertStatus(http.StatusUnauthorized).
		AssertHeader("WWW-Authenticate", "Bearer")
	client.WithHeader("Authorization", "Bearer wrong-token").
		PostJSON("/ops/db/mcp", map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/list"}).
		AssertStatus(http.StatusUnauthorized)

	res := callMCP(t, client, "secret-ops-token", map[string]any{
		"jsonrpc": "2.0",
		"id":      1,
		"method":  "tools/list",
	})
	resultMap, ok := res["result"].(map[string]any)
	if !ok {
		t.Fatalf("expected result map, got %#v", res)
	}
	tools, _ := resultMap["tools"].([]any)
	if len(tools) != 2 {
		t.Fatalf("expected 2 built-in tools, got %d (%#v)", len(tools), tools)
	}
}

func TestDBTablesIntrospection(t *testing.T) {
	t.Parallel()

	client := newSQLiteTestClient(t, map[string]string{"OPS_DB_TOKEN": "tok"})

	listRes := callMCP(t, client, "tok", map[string]any{
		"jsonrpc": "2.0",
		"id":      1,
		"method":  "tools/call",
		"params": map[string]any{
			"name":      "ops_db_tables",
			"arguments": map[string]any{},
		},
	})
	structured := extractStructuredContent(t, listRes)
	if structured["dialect"] != "sqlite" {
		t.Fatalf("expected dialect=sqlite, got %#v", structured["dialect"])
	}
	tables, _ := structured["tables"].([]any)
	if len(tables) < 2 {
		t.Fatalf("expected at least 2 tables, got %#v", tables)
	}

	detailRes := callMCP(t, client, "tok", map[string]any{
		"jsonrpc": "2.0",
		"id":      2,
		"method":  "tools/call",
		"params": map[string]any{
			"name":      "ops_db_tables",
			"arguments": map[string]any{"table": "posts"},
		},
	})
	detail := extractStructuredContent(t, detailRes)
	cols, _ := detail["columns"].([]any)
	fks, _ := detail["foreign_keys"].([]any)
	if len(cols) != 3 {
		t.Fatalf("expected 3 columns on posts, got %#v", cols)
	}
	if len(fks) != 1 {
		t.Fatalf("expected 1 foreign key on posts, got %#v", fks)
	}
}

func TestDBQueryTruncationAndReadOnly(t *testing.T) {
	t.Parallel()

	client := newSQLiteTestClient(t, map[string]string{"OPS_DB_TOKEN": "tok"}, func(cfg *dbmcp.Config) {
		cfg.MaxCellLen = 30
		cfg.DefaultLimit = 2
	})

	queryRes := callMCP(t, client, "tok", map[string]any{
		"jsonrpc": "2.0",
		"id":      1,
		"method":  "tools/call",
		"params": map[string]any{
			"name": "ops_db_query",
			"arguments": map[string]any{
				"sql": "/* lead */ SELECT name, email, note FROM users ORDER BY id;",
			},
		},
	})
	data := extractStructuredContent(t, queryRes)
	if data["row_count"] != float64(2) || data["truncated"] != true {
		t.Fatalf("expected 2 rows truncated=true, got %#v", data)
	}
	rows := data["rows"].([]any)
	row0 := rows[0].([]any)
	if row0[0] != "Alice" || row0[1] != "alice@example.com" || row0[2] != "short note" {
		t.Fatalf("unexpected row 0: %#v", row0)
	}
	row1 := rows[1].([]any)
	note1, _ := row1[2].(string)
	if !strings.HasSuffix(note1, "…(truncated)") {
		t.Fatalf("expected truncated note on row 1, got %q", note1)
	}

	// 验证写语句与会话控制语句均被拦截，且数据库数据未被修改。
	for _, badSQL := range []string{
		"DELETE FROM users",
		"INSERT INTO users(name, email, note) VALUES ('x','x@e.com','n')",
		"PRAGMA query_only = OFF",
		"SELECT 1; PRAGMA query_only = OFF; DELETE FROM users",
		"SELECT 'foo\\'; PRAGMA query_only = OFF; DELETE FROM users; --'",
	} {
		badRes := callMCP(t, client, "tok", map[string]any{
			"jsonrpc": "2.0",
			"id":      2,
			"method":  "tools/call",
			"params": map[string]any{
				"name":      "ops_db_query",
				"arguments": map[string]any{"sql": badSQL},
			},
		})
		resultMap, _ := badRes["result"].(map[string]any)
		isErr, _ := resultMap["isError"].(bool)
		// 即使驱动忽略多语句尾段，也不能删除任何数据。
		count, err := db.SelectOne[int](client.Context(), "SELECT COUNT(*) FROM users")
		if err != nil {
			t.Fatalf("count users: %v", err)
		}
		if count != 3 {
			t.Fatalf("sql %q mutated database! remaining rows=%d (isError=%v)", badSQL, count, isErr)
		}
		if !isErr {
			t.Fatalf("expected error for unsafe sql %q, got %#v", badSQL, badRes)
		}
	}
}

func TestSQLiteRefusesWithoutReadOnlyConnection(t *testing.T) {
	t.Parallel()

	dbPath := filepath.Join(t.TempDir(), "rw.sqlite")
	opts := laravel.Options{
		Drivers: []db.Driver{sqlite.Driver},
		Packages: []laravel.Package{
			dbmcp.New(),
		},
	}
	client := laraveltest.New(t, opts, laraveltest.Env(map[string]string{
		"DATABASE_URL": "sqlite:" + dbPath,
		"OPS_DB_TOKEN": "tok",
	}))

	res := callMCP(t, client, "tok", map[string]any{
		"jsonrpc": "2.0",
		"id":      1,
		"method":  "tools/call",
		"params": map[string]any{
			"name":      "ops_db_query",
			"arguments": map[string]any{"sql": "SELECT 1"},
		},
	})
	resultMap, _ := res["result"].(map[string]any)
	if isErr, _ := resultMap["isError"].(bool); !isErr {
		t.Fatalf("expected sqlite without readonly connection to fail, got %#v", res)
	}
}

func TestRegisterCustomTools(t *testing.T) {
	t.Parallel()

	type pingArgs struct{}
	type pingResult struct {
		Pong bool `json:"pong"`
	}

	client := newSQLiteTestClient(t, map[string]string{"OPS_DB_TOKEN": "tok"}, func(cfg *dbmcp.Config) {
		cfg.RegisterTools = func(s *mcp.Server) {
			mcp.AddTool(s, &mcp.Tool{
				Name:        "ops_ping",
				Description: "test ping tool",
			}, func(_ context.Context, _ *mcp.CallToolRequest, _ pingArgs) (*mcp.CallToolResult, pingResult, error) {
				return nil, pingResult{Pong: true}, nil
			})
		}
	})

	res := callMCP(t, client, "tok", map[string]any{
		"jsonrpc": "2.0",
		"id":      1,
		"method":  "tools/call",
		"params": map[string]any{
			"name":      "ops_ping",
			"arguments": map[string]any{},
		},
	})
	data := extractStructuredContent(t, res)
	if data["pong"] != true {
		t.Fatalf("expected pong=true, got %#v", data)
	}
}

func TestReadOnlyConnectionInitPerDialect(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name     string
		url      string
		contains string
	}{
		{name: "postgres", url: "postgres://user:pass@localhost/app", contains: "default_transaction_read_only = on"},
		{name: "mysql", url: "mysql://user:pass@localhost/app", contains: "max_execution_time = 2000"},
		{name: "mariadb", url: "mariadb://user:pass@localhost/app", contains: "max_statement_time = 2.000"},
		{name: "sqlite", url: "sqlite:storage/app.sqlite", contains: "PRAGMA query_only = ON"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			conn := dbmcp.ReadOnlyConnection(tc.url, func(o *dbmcp.ReadOnlyOptions) {
				o.QueryTimeout = 2 * time.Second
				o.LockTimeout = 300 * time.Millisecond
			})
			joined := strings.Join(conn.Init, "; ")
			if !strings.Contains(joined, tc.contains) {
				t.Fatalf("expected Init to contain %q, got %v", tc.contains, conn.Init)
			}
			if conn.MaxConnections != 2 {
				t.Fatalf("expected default MaxConnections=2, got %d", conn.MaxConnections)
			}
		})
	}

	// 验证 ConfigureReadOnly 优先读取 OPS_DB_URL，未配置时回退 cfg.Database.URL。
	cfg := &config.Config{
		Database: config.Database{
			Connection: config.Connection{URL: "postgres://primary/app"},
		},
	}
	dbmcp.ConfigureReadOnly(cfg, config.NewEnv(map[string]string{
		"OPS_DB_URL": "postgres://ro@primary/app",
	}))
	got, ok := cfg.Database.Connections[dbmcp.DefaultConnectionName]
	if !ok || got.URL != "postgres://ro@primary/app" {
		t.Fatalf("expected OPS_DB_URL to take precedence, got %#v", got)
	}
}

func extractStructuredContent(t *testing.T, rpcResp map[string]any) map[string]any {
	t.Helper()

	resultMap, ok := rpcResp["result"].(map[string]any)
	if !ok {
		t.Fatalf("missing result in RPC response: %#v", rpcResp)
	}
	if isErr, _ := resultMap["isError"].(bool); isErr {
		t.Fatalf("tool call returned error: %#v", resultMap)
	}
	structured, ok := resultMap["structuredContent"].(map[string]any)
	if !ok {
		t.Fatalf("missing structuredContent in result: %#v", resultMap)
	}
	return structured
}
