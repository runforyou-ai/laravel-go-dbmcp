// Package dbmcp 为 Laravel Go 应用提供基于 go.laravel.com/db 的多数据库只读 MCP 扩展包。
//
// 在 bootstrap/app.go 中安装扩展包：
//
//	laravel.Options{
//		Configure: dbmcp.ConfigureReadOnly,
//		Packages: []laravel.Package{
//			dbmcp.New(),
//		},
//	}
package dbmcp

import (
	"context"
	"crypto/subtle"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	laravel "go.laravel.com"
	"go.laravel.com/config"
	"go.laravel.com/routing"
)

const (
	DefaultPath      = "/ops/db/mcp"
	DefaultRouteName = "ops.db.mcp"
	DefaultTokenEnv  = "OPS_DB_TOKEN"
	DefaultPrefix    = "ops_"

	defaultQueryTimeout = 3 * time.Second
	defaultLockTimeout  = 500 * time.Millisecond
	defaultMaxRows      = 50
	defaultHardMaxRows  = 200
	defaultMaxCellLen   = 500
)

// Config 定义 dbmcp 扩展包的路由、鉴权、连接选择、超时、截断与工具扩展选项。
type Config struct {
	Name          string              // MCP Server 名称，留空时默认 "<APP_NAME>-dbmcp"
	Instructions  string              // MCP Server 使用说明
	Path          string              // 注册的裸路由路径，默认 "/ops/db/mcp"
	RouteName     string              // 路由名称，默认 "ops.db.mcp"
	TokenEnv      string              // 读取静态 Bearer 令牌的环境变量名，默认 "OPS_DB_TOKEN"
	Token         string              // 显式指定的静态 Bearer 令牌；非空时优先于 TokenEnv
	Connection    string              // Laravel 命名数据库连接名；留空时优先使用 "dbmcp"，未注册则回退默认连接
	ToolPrefix    string              // 内置工具名前缀，默认 "ops_"（生成 ops_db_tables、ops_db_query）
	QueryTimeout  time.Duration       // 单次查询超时，默认 3s
	LockTimeout   time.Duration       // 锁等待超时，默认 500ms
	DefaultLimit  int                 // 默认最大返回行数，默认 50
	MaxLimit      int                 // 单次查询允许返回的行数上限，默认 200
	MaxCellLen    int                 // 单个字段文本截断字符数，默认 500
	RegisterTools func(s *mcp.Server) // 可选回调：向同一个 MCP Server 注册项目自定义工具
}

// DefaultConfig 返回 dbmcp 扩展包的默认配置。
func DefaultConfig() Config {
	return Config{
		Instructions: "只读数据库排障工具集：可查看数据库表结构与执行只读 SQL 查询。",
		Path:         DefaultPath,
		RouteName:    DefaultRouteName,
		TokenEnv:     DefaultTokenEnv,
		ToolPrefix:   DefaultPrefix,
		QueryTimeout: defaultQueryTimeout,
		LockTimeout:  defaultLockTimeout,
		DefaultLimit: defaultMaxRows,
		MaxLimit:     defaultHardMaxRows,
		MaxCellLen:   defaultMaxCellLen,
	}
}

// Validate 校验 Config 字段取值是否合法。
func (c Config) Validate() error {
	if !strings.HasPrefix(c.Path, "/") {
		return fmt.Errorf("dbmcp: Path 必须以 / 开头，实际为 %q", c.Path)
	}
	if c.QueryTimeout <= 0 {
		return fmt.Errorf("dbmcp: QueryTimeout 必须大于 0，实际为 %s", c.QueryTimeout)
	}
	if c.LockTimeout <= 0 {
		return fmt.Errorf("dbmcp: LockTimeout 必须大于 0，实际为 %s", c.LockTimeout)
	}
	if c.DefaultLimit <= 0 {
		return fmt.Errorf("dbmcp: DefaultLimit 必须大于 0，实际为 %d", c.DefaultLimit)
	}
	if c.MaxLimit < c.DefaultLimit {
		return fmt.Errorf("dbmcp: MaxLimit (%d) 不能小于 DefaultLimit (%d)", c.MaxLimit, c.DefaultLimit)
	}
	if c.MaxCellLen <= 0 {
		return fmt.Errorf("dbmcp: MaxCellLen 必须大于 0，实际为 %d", c.MaxCellLen)
	}
	return nil
}

// Package 向 Laravel Go 应用注册只读数据库 MCP 裸路由与服务实例。
type Package struct {
	configure []func(cfg *Config)

	mu      sync.RWMutex
	cfg     Config
	handler http.Handler
}

// New 创建 dbmcp 扩展包实例；可选的 configure 回调会依次覆盖默认配置。
func New(configure ...func(cfg *Config)) *Package {
	return &Package{configure: configure}
}

// Register 解析配置、校验只读连接并向应用注册无状态 Streamable HTTP MCP 处理器。
func (p *Package) Register(app *laravel.Registrar) error {
	cfg := DefaultConfig()
	for _, change := range p.configure {
		if change != nil {
			change(&cfg)
		}
	}

	if cfg.Token == "" && strings.TrimSpace(cfg.TokenEnv) != "" && app.Env() != nil {
		cfg.Token = strings.TrimSpace(app.Env().String(cfg.TokenEnv, ""))
	}
	if strings.TrimSpace(cfg.Name) == "" {
		appName := ""
		if appCfg := app.Config(); appCfg != nil {
			appName = strings.TrimSpace(appCfg.App.Name)
		}
		if appName != "" {
			cfg.Name = appName + "-dbmcp"
		} else {
			cfg.Name = "laravel-dbmcp"
		}
	}
	if err := cfg.Validate(); err != nil {
		return err
	}

	connName, readOnlyConn, err := resolveConnectionConfig(cfg.Connection, app.Config())
	if err != nil {
		return err
	}
	cfg.Connection = connName

	h := newMCPHandler(cfg, readOnlyConn)

	p.mu.Lock()
	p.cfg = cfg
	p.handler = h
	p.mu.Unlock()

	app.Services(p)
	app.Bare(func(route *routing.Router, _ *config.Config) {
		route.Handle(cfg.Path, h).Name(cfg.RouteName)
	})

	return nil
}

// From 从 ctx 中取出已注册的 *Package 实例。
func From(ctx context.Context) *Package {
	return laravel.ServicesOf[*Package](ctx)
}

// Config 返回当前生效配置的一份副本。
func (p *Package) Config() Config {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.cfg
}

// Handler 返回已装配的 MCP HTTP 处理器。
func (p *Package) Handler() http.Handler {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.handler
}

// resolveConnectionConfig 解析实际使用的数据库连接名，并判断该连接是否已在连接层配置只读。
func resolveConnectionConfig(requested string, appCfg *config.Config) (string, bool, error) {
	req := strings.TrimSpace(requested)
	if appCfg == nil {
		if req != "" {
			return "", false, errors.New("dbmcp: 应用配置为空，无法解析命名数据库连接")
		}
		return "", false, nil
	}

	if req != "" {
		connCfg, ok := appCfg.Database.Connections[req]
		if !ok {
			return "", false, fmt.Errorf("dbmcp: 未在 config.Database.Connections 中找到连接 %q", req)
		}
		return req, isConnectionReadOnly(connCfg), nil
	}

	if connCfg, ok := appCfg.Database.Connections[DefaultConnectionName]; ok {
		return DefaultConnectionName, isConnectionReadOnly(connCfg), nil
	}
	return "", isConnectionReadOnly(appCfg.Database.Connection), nil
}

// mcpHandler 负责静态 Bearer Token 鉴权并将合法请求交给 MCP Streamable HTTP 服务。
type mcpHandler struct {
	cfg          Config
	readOnlyConn bool
	sdk          http.Handler
}

func newMCPHandler(cfg Config, readOnlyConn bool) *mcpHandler {
	h := &mcpHandler{
		cfg:          cfg,
		readOnlyConn: readOnlyConn,
	}

	logger := slog.Default().With("component", "dbmcp")
	srv := mcp.NewServer(&mcp.Implementation{
		Name:    cfg.Name,
		Version: "1.0.0",
	}, &mcp.ServerOptions{
		Instructions: cfg.Instructions,
		Logger:       logger,
	})

	readOnly := &mcp.ToolAnnotations{ReadOnlyHint: true}

	mcp.AddTool(srv, &mcp.Tool{
		Name:        cfg.ToolPrefix + "db_tables",
		Title:       "查看数据库表结构",
		Description: "列出当前数据库方言、表与视图清单；传入 table 时同时返回该表的列定义、索引与外键，便于编写精确的只读查询。",
		Annotations: readOnly,
	}, h.handleDBTables)

	mcp.AddTool(srv, &mcp.Tool{
		Name:        cfg.ToolPrefix + "db_query",
		Title:       "执行只读 SQL 查询",
		Description: "在只读约束与超时保护下执行只读 SQL 查询，自动截断行数与长文本。",
		Annotations: readOnly,
	}, h.handleDBQuery)

	if cfg.RegisterTools != nil {
		cfg.RegisterTools(srv)
	}

	h.sdk = mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server {
		return srv
	}, &mcp.StreamableHTTPOptions{
		Stateless:                  true,
		JSONResponse:               true,
		Logger:                     logger,
		DisableLocalhostProtection: true,
	})

	return h
}

// ServeHTTP 在未配置令牌时返回 404，令牌缺失或不匹配返回 401，校验通过后转发给 MCP SDK。
func (h *mcpHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if h.cfg.Token == "" {
		http.NotFound(w, r)
		return
	}

	w.Header().Set("Cache-Control", "no-store")
	token := bearerToken(r.Header.Get("Authorization"))
	if token == "" || subtle.ConstantTimeCompare([]byte(token), []byte(h.cfg.Token)) != 1 {
		w.Header().Set("WWW-Authenticate", "Bearer")
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"error":"unauthorized"}`))
		return
	}

	h.sdk.ServeHTTP(w, r)
}

// bearerToken 从 Authorization 请求头中提取 Bearer 令牌。
func bearerToken(header string) string {
	scheme, token, ok := strings.Cut(strings.TrimSpace(header), " ")
	if !ok || !strings.EqualFold(scheme, "Bearer") {
		return ""
	}
	return strings.TrimSpace(token)
}
