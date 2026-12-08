package dbmcp

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"
	"unicode"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"go.laravel.com/db"
)

// allowedSQLStarts 是 db_query 放行的只读查询首关键字，覆盖 PostgreSQL/MySQL/MariaDB/SQLite 常见只读语句。
var allowedSQLStarts = map[string]bool{
	"SELECT":   true,
	"WITH":     true,
	"EXPLAIN":  true,
	"SHOW":     true,
	"VALUES":   true,
	"TABLE":    true,
	"DESCRIBE": true,
	"DESC":     true,
}

type dbTablesArgs struct {
	Schema string `json:"schema,omitempty" jsonschema:"可选：按 schema（或数据库名）筛选；留空返回全部表"`
	Table  string `json:"table,omitempty" jsonschema:"可选：指定表名（如 users 或 public.users）时同时返回该表的列定义、索引与外键"`
}

type dbTableSummary struct {
	Schema string `json:"schema"`
	Name   string `json:"name"`
}

type dbViewSummary struct {
	Schema string `json:"schema"`
	Name   string `json:"name"`
}

type dbColumnInfo struct {
	Name          string `json:"name"`
	Type          string `json:"type"`
	Nullable      bool   `json:"nullable"`
	Default       string `json:"default,omitempty"`
	AutoIncrement bool   `json:"auto_increment,omitempty"`
	Comment       string `json:"comment,omitempty"`
}

type dbIndexInfo struct {
	Name    string   `json:"name"`
	Columns []string `json:"columns,omitempty"`
	Unique  bool     `json:"unique,omitempty"`
	Primary bool     `json:"primary,omitempty"`
}

type dbForeignKeyInfo struct {
	Name           string   `json:"name,omitempty"`
	Columns        []string `json:"columns"`
	ForeignSchema  string   `json:"foreign_schema,omitempty"`
	ForeignTable   string   `json:"foreign_table"`
	ForeignColumns []string `json:"foreign_columns"`
	OnUpdate       string   `json:"on_update,omitempty"`
	OnDelete       string   `json:"on_delete,omitempty"`
}

type dbTablesResult struct {
	Dialect     string             `json:"dialect"`
	Tables      []dbTableSummary   `json:"tables"`
	Views       []dbViewSummary    `json:"views,omitempty"`
	Columns     []dbColumnInfo     `json:"columns,omitempty"`
	Indexes     []dbIndexInfo      `json:"indexes,omitempty"`
	ForeignKeys []dbForeignKeyInfo `json:"foreign_keys,omitempty"`
}

func (h *mcpHandler) resolveDB(ctx context.Context) (*db.DB, error) {
	if h.cfg.Connection != "" {
		ctx = db.Connection(ctx, h.cfg.Connection)
	}
	conn := db.From(ctx)
	if conn == nil || conn.Pool() == nil {
		return nil, errors.New("数据库连接池不可用")
	}
	return conn, nil
}

func (h *mcpHandler) handleDBTables(ctx context.Context, _ *mcp.CallToolRequest, in dbTablesArgs) (*mcp.CallToolResult, dbTablesResult, error) {
	slog.InfoContext(ctx, "dbmcp tool called",
		"tool", h.cfg.ToolPrefix+"db_tables",
		"connection", h.cfg.Connection,
		"schema", in.Schema,
		"table", in.Table,
	)

	conn, err := h.resolveDB(ctx)
	if err != nil {
		return nil, dbTablesResult{}, err
	}

	schemaFilter := strings.TrimSpace(in.Schema)
	tableFilter := strings.TrimSpace(in.Table)
	if dotSchema, dotTable, ok := strings.Cut(tableFilter, "."); ok {
		if schemaFilter == "" {
			schemaFilter = strings.TrimSpace(dotSchema)
		}
		tableFilter = strings.TrimSpace(dotTable)
	}

	qctx, cancel := context.WithTimeout(ctx, h.cfg.QueryTimeout+time.Second)
	defer cancel()

	schemaBuilder := conn.Schema()
	allTables, err := schemaBuilder.Tables(qctx)
	if err != nil {
		return nil, dbTablesResult{}, fmt.Errorf("查询表清单失败：%w", err)
	}

	res := dbTablesResult{
		Dialect: conn.Dialect().String(),
		Tables:  make([]dbTableSummary, 0, len(allTables)),
	}
	for _, t := range allTables {
		if schemaFilter != "" && t.Schema != schemaFilter {
			continue
		}
		if tableFilter != "" && t.Name != tableFilter {
			continue
		}
		res.Tables = append(res.Tables, dbTableSummary{
			Schema: t.Schema,
			Name:   t.Name,
		})
	}

	if tableFilter == "" {
		views, err := schemaBuilder.Views(qctx)
		if err != nil {
			return nil, dbTablesResult{}, fmt.Errorf("查询视图清单失败：%w", err)
		}
		for _, v := range views {
			if schemaFilter != "" && v.Schema != schemaFilter {
				continue
			}
			res.Views = append(res.Views, dbViewSummary{
				Schema: v.Schema,
				Name:   v.Name,
			})
		}
		return nil, res, nil
	}

	if len(res.Tables) == 0 {
		return nil, res, nil
	}

	targetTable := res.Tables[0].Name
	cols, err := schemaBuilder.Columns(qctx, targetTable)
	if err != nil {
		return nil, dbTablesResult{}, fmt.Errorf("查询列定义失败：%w", err)
	}
	res.Columns = make([]dbColumnInfo, 0, len(cols))
	for _, c := range cols {
		col := dbColumnInfo{
			Name:          c.Name,
			Type:          c.Type,
			Nullable:      c.Nullable,
			AutoIncrement: c.AutoIncrement,
			Comment:       c.Comment,
		}
		if c.Default != nil {
			col.Default = *c.Default
		}
		res.Columns = append(res.Columns, col)
	}

	indexes, err := schemaBuilder.Indexes(qctx, targetTable)
	if err != nil {
		return nil, dbTablesResult{}, fmt.Errorf("查询索引定义失败：%w", err)
	}
	res.Indexes = make([]dbIndexInfo, 0, len(indexes))
	for _, idx := range indexes {
		res.Indexes = append(res.Indexes, dbIndexInfo{
			Name:    idx.Name,
			Columns: idx.Columns,
			Unique:  idx.Unique,
			Primary: idx.Primary,
		})
	}

	fks, err := schemaBuilder.ForeignKeys(qctx, targetTable)
	if err != nil {
		return nil, dbTablesResult{}, fmt.Errorf("查询外键定义失败：%w", err)
	}
	res.ForeignKeys = make([]dbForeignKeyInfo, 0, len(fks))
	for _, fk := range fks {
		res.ForeignKeys = append(res.ForeignKeys, dbForeignKeyInfo{
			Name:           fk.Name,
			Columns:        fk.Columns,
			ForeignSchema:  fk.ForeignSchema,
			ForeignTable:   fk.ForeignTable,
			ForeignColumns: fk.ForeignColumns,
			OnUpdate:       fk.OnUpdate,
			OnDelete:       fk.OnDelete,
		})
	}

	return nil, res, nil
}

type dbQueryArgs struct {
	SQL   string `json:"sql" jsonschema:"要执行的单条只读 SQL 查询（仅允许 SELECT/WITH/EXPLAIN/SHOW/VALUES/TABLE/DESCRIBE/DESC）"`
	Limit int    `json:"limit,omitempty" jsonschema:"最多返回的行数，默认 50，上限 200"`
}

type dbQueryResult struct {
	Dialect    string   `json:"dialect"`
	Columns    []string `json:"columns"`
	Rows       [][]any  `json:"rows"`
	RowCount   int      `json:"row_count"`
	Truncated  bool     `json:"truncated"`
	DurationMS int64    `json:"duration_ms"`
}

func (h *mcpHandler) handleDBQuery(ctx context.Context, _ *mcp.CallToolRequest, in dbQueryArgs) (*mcp.CallToolResult, dbQueryResult, error) {
	start := time.Now()
	status := "ok"
	dialectName := ""
	var rowCount int
	var truncated bool
	defer func() {
		slog.InfoContext(ctx, "dbmcp tool called",
			"tool", h.cfg.ToolPrefix+"db_query",
			"connection", h.cfg.Connection,
			"dialect", dialectName,
			"sql", truncateString(in.SQL, 300),
			"status", status,
			"rows", rowCount,
			"truncated", truncated,
			"duration_ms", time.Since(start).Milliseconds(),
		)
	}()

	query, err := checkReadOnlySQL(in.SQL)
	if err != nil {
		status = "rejected"
		return nil, dbQueryResult{}, err
	}

	limit := in.Limit
	if limit <= 0 {
		limit = h.cfg.DefaultLimit
	}
	if limit > h.cfg.MaxLimit {
		limit = h.cfg.MaxLimit
	}

	conn, err := h.resolveDB(ctx)
	if err != nil {
		status = "error"
		return nil, dbQueryResult{}, err
	}
	dialect := conn.Dialect()
	dialectName = dialect.String()
	pool := conn.Pool()

	qctx, cancel := context.WithTimeout(ctx, h.cfg.QueryTimeout+time.Second)
	defer cancel()

	rows, cleanup, err := h.execReadOnlyQuery(qctx, pool, dialect, query)
	if err != nil {
		status = "error"
		return nil, dbQueryResult{}, err
	}
	defer cleanup()
	defer func() { _ = rows.Close() }()

	cols, err := rows.Columns()
	if err != nil {
		status = "error"
		return nil, dbQueryResult{}, fmt.Errorf("读取结果列名失败：%w", err)
	}

	resultRows := make([][]any, 0, min(limit, 32))
	rawVals := make([]any, len(cols))
	ptrs := make([]any, len(cols))
	for i := range rawVals {
		ptrs[i] = &rawVals[i]
	}
	for rows.Next() {
		if len(resultRows) >= limit {
			truncated = true
			break
		}
		if err := rows.Scan(ptrs...); err != nil {
			status = "error"
			return nil, dbQueryResult{}, fmt.Errorf("扫描查询结果失败：%w", err)
		}
		record := make([]any, len(cols))
		for i, v := range rawVals {
			record[i] = formatSQLCell(v, h.cfg.MaxCellLen)
		}
		resultRows = append(resultRows, record)
	}
	if err := rows.Err(); err != nil {
		status = "error"
		return nil, dbQueryResult{}, fmt.Errorf("读取查询结果失败：%w", err)
	}

	rowCount = len(resultRows)
	return nil, dbQueryResult{
		Dialect:    dialectName,
		Columns:    cols,
		Rows:       resultRows,
		RowCount:   rowCount,
		Truncated:  truncated,
		DurationMS: time.Since(start).Milliseconds(),
	}, nil
}

// execReadOnlyQuery 按数据库方言在只读约束下执行原生 SQL（直接走 *sql.DB 保留原生占位符与操作符）。
func (h *mcpHandler) execReadOnlyQuery(ctx context.Context, pool *sql.DB, dialect db.Dialect, query string) (*sql.Rows, func(), error) {
	if dialect == db.SQLite {
		if !h.readOnlyConn {
			return nil, nil, errors.New("SQLite 必须通过 dbmcp.ConfigureReadOnly 或只读命名连接（PRAGMA query_only = ON / mode=ro）启用只读查询")
		}
		rows, err := pool.QueryContext(ctx, query)
		if err != nil {
			return nil, nil, fmt.Errorf("执行只读查询失败：%w", err)
		}
		return rows, func() {}, nil
	}

	tx, err := pool.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, nil, fmt.Errorf("开启只读事务失败：%w", err)
	}
	rollback := func() { _ = tx.Rollback() }

	if !h.readOnlyConn && dialect == db.Postgres {
		stmtMS := max(h.cfg.QueryTimeout.Milliseconds(), 1)
		lockMS := max(h.cfg.LockTimeout.Milliseconds(), 1)
		if _, err := tx.ExecContext(ctx, fmt.Sprintf(
			"SET LOCAL statement_timeout = '%dms'; SET LOCAL lock_timeout = '%dms'",
			stmtMS, lockMS,
		)); err != nil {
			rollback()
			return nil, nil, fmt.Errorf("设置只读事务超时失败：%w", err)
		}
	}

	rows, err := tx.QueryContext(ctx, query)
	if err != nil {
		rollback()
		return nil, nil, fmt.Errorf("执行只读查询失败：%w", err)
	}
	return rows, rollback, nil
}

// checkReadOnlySQL 校验 SQL 为非空单条语句且首关键字属于只读查询白名单，返回去掉末尾分号后的语句。
func checkReadOnlySQL(raw string) (string, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "", errors.New("SQL 不能为空")
	}

	var firstWord string
	stmtEnd := -1
	for i := 0; i < len(s); {
		ch := s[i]
		switch {
		case ch == ' ' || ch == '\t' || ch == '\n' || ch == '\r' || ch == '\f':
			i++
		case ch == '-' && i+1 < len(s) && s[i+1] == '-':
			i += 2
			for i < len(s) && s[i] != '\n' {
				i++
			}
		case ch == '/' && i+1 < len(s) && s[i+1] == '*':
			end := strings.Index(s[i+2:], "*/")
			if end < 0 {
				return "", errors.New("SQL 块注释未闭合")
			}
			i += 2 + end + 2
		case ch == '\'' || ch == '"' || ch == '`':
			if stmtEnd >= 0 {
				return "", errors.New("只允许执行单条 SQL 语句")
			}
			next, ok := skipSQLQuoted(s, i, ch)
			if !ok {
				return "", errors.New("SQL 引号未闭合")
			}
			i = next
		case ch == '$':
			if stmtEnd >= 0 {
				return "", errors.New("只允许执行单条 SQL 语句")
			}
			if next, matched, ok := skipDollarQuoted(s, i); matched {
				if !ok {
					return "", errors.New("SQL 美元引号未闭合")
				}
				i = next
				continue
			}
			i++
		case ch == ';':
			if stmtEnd < 0 {
				stmtEnd = i
			}
			i++
		default:
			if stmtEnd >= 0 {
				return "", errors.New("只允许执行单条 SQL 语句")
			}
			if firstWord == "" {
				start := i
				for i < len(s) && (unicode.IsLetter(rune(s[i])) || s[i] == '_') {
					i++
				}
				if i == start {
					return "", errors.New("只允许执行 SELECT/WITH/EXPLAIN/SHOW/VALUES/TABLE/DESCRIBE/DESC 只读查询")
				}
				firstWord = strings.ToUpper(s[start:i])
				continue
			}
			i++
		}
	}
	if firstWord == "" {
		return "", errors.New("SQL 不能为空")
	}
	if !allowedSQLStarts[firstWord] {
		return "", fmt.Errorf("不支持 %s 语句，只允许执行只读查询", firstWord)
	}
	if stmtEnd >= 0 {
		s = strings.TrimSpace(s[:stmtEnd])
	}
	return s, nil
}

func skipSQLQuoted(s string, start int, quote byte) (int, bool) {
	for i := start + 1; i < len(s); i++ {
		if s[i] == quote {
			if i+1 < len(s) && s[i+1] == quote {
				i++
				continue
			}
			return i + 1, true
		}
	}
	return 0, false
}

func skipDollarQuoted(s string, start int) (next int, matched bool, ok bool) {
	i := start + 1
	if i < len(s) && s[i] == '$' {
		tag := "$$"
		closeIdx := strings.Index(s[i+1:], tag)
		if closeIdx < 0 {
			return 0, true, false
		}
		return i + 1 + closeIdx + len(tag), true, true
	}
	if i >= len(s) || !(s[i] == '_' || (s[i] >= 'a' && s[i] <= 'z') || (s[i] >= 'A' && s[i] <= 'Z')) {
		return 0, false, false
	}
	for i++; i < len(s); i++ {
		c := s[i]
		if c == '$' {
			tag := s[start : i+1]
			closeIdx := strings.Index(s[i+1:], tag)
			if closeIdx < 0 {
				return 0, true, false
			}
			return i + 1 + closeIdx + len(tag), true, true
		}
		if !(c == '_' || (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9')) {
			return 0, false, false
		}
	}
	return 0, false, false
}
