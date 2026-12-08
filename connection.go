package dbmcp

import (
	"fmt"
	"strings"
	"time"

	"go.laravel.com/config"
)

const (
	// DefaultConnectionName 是 ConfigureReadOnly 注册的 Laravel 命名只读数据库连接名。
	DefaultConnectionName = "dbmcp"
	// DefaultDatabaseURLEnv 是只读数据库 DSN 的默认环境变量名。
	DefaultDatabaseURLEnv = "OPS_DATABASE_URL"

	defaultReadOnlyMaxConns = 2
)

// ReadOnlyOptions 控制连接层只读数据库连接的参数。
type ReadOnlyOptions struct {
	ConnectionName string        // 注册到 config.Database.Connections 的连接名，默认 "dbmcp"
	URLEnv         string        // 读取只读数据库 URL 的环境变量名，默认 "OPS_DATABASE_URL"
	QueryTimeout   time.Duration // 连接层单条查询超时，默认 3s
	LockTimeout    time.Duration // 连接层锁等待超时，默认 500ms
	MaxConnections int           // 连接池最大连接数，默认 2
}

// DefaultReadOnlyOptions 返回连接层只读配置的默认值。
func DefaultReadOnlyOptions() ReadOnlyOptions {
	return ReadOnlyOptions{
		ConnectionName: DefaultConnectionName,
		URLEnv:         DefaultDatabaseURLEnv,
		QueryTimeout:   defaultQueryTimeout,
		LockTimeout:    defaultLockTimeout,
		MaxConnections: defaultReadOnlyMaxConns,
	}
}

// ReadOnlyConnection 根据数据库 URL scheme 生成带连接层只读与超时 Init 语句的 config.Connection。
// 支持 PostgreSQL（postgres:// / postgresql://）、MySQL（mysql://）、MariaDB（mariadb://）与 SQLite（sqlite:）。
func ReadOnlyConnection(rawURL string, configure ...func(*ReadOnlyOptions)) config.Connection {
	opts := DefaultReadOnlyOptions()
	for _, fn := range configure {
		if fn != nil {
			fn(&opts)
		}
	}
	if opts.QueryTimeout <= 0 {
		opts.QueryTimeout = defaultQueryTimeout
	}
	if opts.LockTimeout <= 0 {
		opts.LockTimeout = defaultLockTimeout
	}
	if opts.MaxConnections <= 0 {
		opts.MaxConnections = defaultReadOnlyMaxConns
	}

	dsn := strings.TrimSpace(rawURL)
	return config.Connection{
		URL:            dsn,
		MaxConnections: opts.MaxConnections,
		Init:           readOnlyInitSQL(dsn, opts.QueryTimeout, opts.LockTimeout),
	}
}

// ConfigureReadOnly 直接传给 laravel.Options.Configure，注册默认只读命名连接（"dbmcp"）。
// 优先使用 OPS_DATABASE_URL，未设置时回退到 cfg.Database.URL；两者均为空时不注册。
func ConfigureReadOnly(cfg *config.Config, env *config.Env) {
	Configure()(cfg, env)
}

// Configure 返回用于 laravel.Options.Configure 的只读数据库连接配置函数，可自定义连接名、环境变量与超时。
func Configure(configure ...func(*ReadOnlyOptions)) func(cfg *config.Config, env *config.Env) {
	opts := DefaultReadOnlyOptions()
	for _, fn := range configure {
		if fn != nil {
			fn(&opts)
		}
	}
	if strings.TrimSpace(opts.ConnectionName) == "" {
		opts.ConnectionName = DefaultConnectionName
	}
	if strings.TrimSpace(opts.URLEnv) == "" {
		opts.URLEnv = DefaultDatabaseURLEnv
	}

	return func(cfg *config.Config, env *config.Env) {
		rawURL := ""
		if env != nil {
			rawURL = strings.TrimSpace(env.String(opts.URLEnv, ""))
		}
		if rawURL == "" {
			rawURL = strings.TrimSpace(cfg.Database.URL)
		}
		if rawURL == "" {
			return
		}
		if cfg.Database.Connections == nil {
			cfg.Database.Connections = map[string]config.Connection{}
		}
		cfg.Database.Connections[opts.ConnectionName] = ReadOnlyConnection(rawURL, func(o *ReadOnlyOptions) {
			*o = opts
		})
	}
}

// readOnlyInitSQL 按数据库 URL scheme 返回对应的连接初始化只读与超时 SQL 列表。
func readOnlyInitSQL(rawURL string, queryTimeout, lockTimeout time.Duration) []string {
	lower := strings.ToLower(strings.TrimSpace(rawURL))
	stmtMS := max(queryTimeout.Milliseconds(), 1)
	lockMS := max(lockTimeout.Milliseconds(), 1)
	lockSec := max(int((lockTimeout+time.Second-1)/time.Second), 1)

	switch {
	case strings.HasPrefix(lower, "postgres://"), strings.HasPrefix(lower, "postgresql://"):
		return []string{
			"SET default_transaction_read_only = on",
			fmt.Sprintf("SET statement_timeout = '%dms'", stmtMS),
			fmt.Sprintf("SET lock_timeout = '%dms'", lockMS),
		}
	case strings.HasPrefix(lower, "mysql://"):
		return []string{
			"SET SESSION transaction_read_only = 1",
			fmt.Sprintf("SET SESSION max_execution_time = %d", stmtMS),
			fmt.Sprintf("SET SESSION lock_wait_timeout = %d", lockSec),
		}
	case strings.HasPrefix(lower, "mariadb://"):
		return []string{
			"SET SESSION transaction_read_only = 1",
			fmt.Sprintf("SET SESSION max_statement_time = %.3f", max(queryTimeout.Seconds(), 0.001)),
			fmt.Sprintf("SET SESSION lock_wait_timeout = %d", lockSec),
		}
	case strings.HasPrefix(lower, "sqlite:"):
		return []string{
			"PRAGMA query_only = ON",
			fmt.Sprintf("PRAGMA busy_timeout = %d", lockMS),
		}
	default:
		return nil
	}
}

// isConnectionReadOnly 判断某条 config.Connection 是否在连接层配置了只读约束。
func isConnectionReadOnly(c config.Connection) bool {
	lowerURL := strings.ToLower(c.URL)
	if strings.Contains(lowerURL, "mode=ro") || strings.Contains(lowerURL, "default_transaction_read_only=on") {
		return true
	}
	for _, stmt := range c.Init {
		s := strings.ToLower(stmt)
		if strings.Contains(s, "transaction_read_only") || strings.Contains(s, "query_only") {
			return true
		}
	}
	return false
}
