package desktop

import (
	"context"
	"errors"
	"time"
)

// BrowserMode controls how BrowserClient probes and manages the browser MCP child process.
type BrowserMode string

const (
	// BrowserModeAuto probes for the configured browser MCP backend and lazily starts it on demand.
	BrowserModeAuto BrowserMode = "auto"
	// BrowserModeOn requires the configured browser MCP backend at startup and fails if it cannot initialize.
	BrowserModeOn BrowserMode = "on"
	// BrowserModeOff disables the browser MCP backend without probing or spawning a child process.
	BrowserModeOff BrowserMode = "off"
)

// BrowserBackend selects which lightweight browser MCP server implementation to run.
type BrowserBackend string

const (
	// BrowserBackendAgentBrowser uses vercel-labs/agent-browser (agent-browser mcp) with --auto-connect / --cdp by default.
	BrowserBackendAgentBrowser BrowserBackend = "agent-browser"
	// BrowserBackendPlaywrightExtension uses @playwright/mcp --extension to attach to an existing Chrome via extension.
	BrowserBackendPlaywrightExtension BrowserBackend = "playwright-extension"
	// BrowserBackendChromeDevTools uses chrome-devtools-mcp to attach directly to an existing Chrome via CDP.
	BrowserBackendChromeDevTools BrowserBackend = "chrome-devtools"
)

var (
	// ErrBrowserUnavailable is returned when the browser MCP backend is disabled, missing, or closed.
	ErrBrowserUnavailable = errors.New("browser mcp backend is unavailable")
)

// BrowserConfig configures the managed lightweight browser MCP stdio bridge.
type BrowserConfig struct {
	Mode         BrowserMode    `json:"mode"`
	Backend      BrowserBackend `json:"backend"`
	BinaryPath   string         `json:"binary_path,omitempty"`
	AutoConnect  bool           `json:"auto_connect"`
	CDPURL       string         `json:"cdp_url,omitempty"`
	Engine       string         `json:"engine,omitempty"`
	Provider     string         `json:"provider,omitempty"`
	ToolsProfile string         `json:"tools_profile,omitempty"`
	Display      string         `json:"display,omitempty"`
	Timeout      time.Duration  `json:"timeout,omitempty"`
}

// BrowserStatus reports runtime availability and configuration diagnostics for /desktop/browser/status.
type BrowserStatus struct {
	Available    bool     `json:"available"`
	Running      bool     `json:"running"`
	Mode         string   `json:"mode"`
	Backend      string   `json:"backend"`
	BinaryPath   string   `json:"binary_path,omitempty"`
	Args         []string `json:"args,omitempty"`
	Version      string   `json:"version,omitempty"`
	Transport    string   `json:"transport,omitempty"`
	AutoConnect  bool     `json:"auto_connect"`
	CDPURL       string   `json:"cdp_url,omitempty"`
	Engine       string   `json:"engine,omitempty"`
	Provider     string   `json:"provider,omitempty"`
	ToolsProfile string   `json:"tools_profile,omitempty"`
	ToolCount    int      `json:"tool_count"`
	Error        string   `json:"error,omitempty"`
}

// BrowserCapabilities summarizes lightweight browser MCP capabilities advertised via /desktop/info.
type BrowserCapabilities struct {
	Available   bool   `json:"available"`
	Mode        string `json:"mode"`
	Backend     string `json:"backend"`
	Version     string `json:"version,omitempty"`
	AutoConnect bool   `json:"auto_connect"`
	CDP         bool   `json:"cdp"`
	MultiEngine bool   `json:"multi_engine"`
	MCPJSONRPC  bool   `json:"mcp_jsonrpc"`
}

// BrowserDriver defines the browser MCP automation contract implemented by BrowserClient.
type BrowserDriver interface {
	Available() bool
	Status(ctx context.Context) BrowserStatus
	Capabilities() BrowserCapabilities
	ListTools(ctx context.Context) ([]CuaTool, error)
	HasTool(ctx context.Context, name string) bool
	CallTool(ctx context.Context, name string, args map[string]any) (*CuaCallResult, error)
	Close() error
}
