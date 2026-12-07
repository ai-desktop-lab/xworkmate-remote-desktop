package desktop

import (
	"context"
	"encoding/json"
	"errors"
	"time"
)

// CuaMode controls how CuaClient probes and manages the cua-driver child process.
type CuaMode string

const (
	// CuaModeAuto probes for cua-driver and gracefully degrades to unavailable if missing.
	CuaModeAuto CuaMode = "auto"
	// CuaModeOn requires cua-driver at startup and fails if it cannot initialize.
	CuaModeOn CuaMode = "on"
	// CuaModeOff disables cua-driver without probing or spawning a child process.
	CuaModeOff CuaMode = "off"
)

var (
	// ErrCuaUnavailable is returned when cua-driver is disabled, missing, or closed.
	ErrCuaUnavailable = errors.New("cua-driver is unavailable")
	// ErrCuaScriptDisabled is returned when run_script is invoked while AllowScript is false.
	ErrCuaScriptDisabled = errors.New("cua-driver run_script is disabled by policy")
)

// CuaConfig configures the managed cua-driver MCP stdio bridge.
type CuaConfig struct {
	Mode               CuaMode       `json:"mode"`
	BinaryPath         string        `json:"binary_path,omitempty"`
	SocketPath         string        `json:"socket_path,omitempty"`
	Display            string        `json:"display,omitempty"`
	PermissionMode     string        `json:"permission_mode,omitempty"`
	CapabilityManifest string        `json:"capability_manifest,omitempty"`
	ApproveManifest    bool          `json:"approve_manifest,omitempty"`
	AllowScript        bool          `json:"allow_script"`
	Timeout            time.Duration `json:"timeout,omitempty"`
}

// CuaTool describes an MCP tool exposed by cua-driver.
type CuaTool struct {
	Name        string         `json:"name"`
	Description string         `json:"description,omitempty"`
	InputSchema map[string]any `json:"inputSchema,omitempty"`
}

// CuaCallResult represents the MCP tools/call result returned by cua-driver.
type CuaCallResult struct {
	Content           []map[string]any `json:"content,omitempty"`
	StructuredContent any              `json:"structuredContent,omitempty"`
	IsError           bool             `json:"isError,omitempty"`
	Raw               json.RawMessage  `json:"raw,omitempty"`
}

// CuaStatus reports runtime availability, configuration, and permission diagnostics for cua-driver.
type CuaStatus struct {
	Available      bool   `json:"available"`
	Mode           string `json:"mode"`
	BinaryPath     string `json:"binary_path,omitempty"`
	Version        string `json:"version,omitempty"`
	Transport      string `json:"transport,omitempty"`
	PermissionMode string `json:"permission_mode,omitempty"`
	AllowScript    bool   `json:"allow_script"`
	ToolCount      int    `json:"tool_count"`
	Permissions    any    `json:"permissions,omitempty"`
	Error          string `json:"error,omitempty"`
}

// CuaDriverCapabilities summarizes semantic automation capabilities advertised via /desktop/info.
type CuaDriverCapabilities struct {
	Available         bool   `json:"available"`
	Mode              string `json:"mode"`
	Version           string `json:"version,omitempty"`
	AccessibilityTree bool   `json:"accessibility_tree"`
	ElementTokens     bool   `json:"element_tokens"`
	BatchSteps        bool   `json:"batch_steps"`
	ScriptSandbox     bool   `json:"script_sandbox"`
	BackgroundControl bool   `json:"background_control"`
	MCPJSONRPC        bool   `json:"mcp_jsonrpc"`
}

// SemanticDriver defines the semantic desktop automation contract implemented by CuaClient.
type SemanticDriver interface {
	Available() bool
	Status(ctx context.Context) CuaStatus
	Capabilities() CuaDriverCapabilities
	ListTools(ctx context.Context) ([]CuaTool, error)
	CallTool(ctx context.Context, name string, args map[string]any) (*CuaCallResult, error)
	Observe(ctx context.Context, req map[string]any) (*CuaCallResult, error)
	RunSteps(ctx context.Context, req map[string]any) (*CuaCallResult, error)
	RunScript(ctx context.Context, req map[string]any) (*CuaCallResult, error)
	VerifyState(ctx context.Context, req map[string]any) (*CuaCallResult, error)
	ExecuteSemanticAction(ctx context.Context, action AgentAction) (*ActionResult, error)
	Close() error
}
