package desktop

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"
)

const defaultBrowserTimeout = 30 * time.Second

var _ BrowserDriver = (*BrowserClient)(nil)

// BrowserClient manages a lightweight browser MCP stdio JSON-RPC 2.0 child process.
// By default it uses agent-browser mcp with auto-connect / CDP against an existing Chrome
// without requiring a separate bundled browser, while supporting playwright-extension
// and chrome-devtools as optional backends.
type BrowserClient struct {
	cfg             BrowserConfig
	binaryPath      string
	commandArgs     []string
	commandEnv      []string
	resolvedDisplay string

	clientCtx    context.Context
	clientCancel context.CancelFunc

	mu         sync.Mutex
	closed     bool
	available  bool
	version    string
	lastError  string
	proc       *cuaProcess
	knownTools map[string]bool
}

// NewBrowserClient initializes a BrowserClient according to cfg.Mode (auto, on, or off).
// In auto mode the binary is resolved eagerly but the child process is lazily spawned on first use
// to keep idle RAM overhead at zero until browser tools are needed.
// In on mode the child process is eagerly started and initialized to fail fast on misconfiguration.
func NewBrowserClient(cfg BrowserConfig) (*BrowserClient, error) {
	normCfg, err := normalizeBrowserConfig(cfg)
	if err != nil {
		return nil, err
	}

	clientCtx, clientCancel := context.WithCancel(context.Background())
	client := &BrowserClient{
		cfg:          normCfg,
		clientCtx:    clientCtx,
		clientCancel: clientCancel,
		knownTools:   make(map[string]bool),
	}

	if normCfg.Mode == BrowserModeOff {
		client.lastError = "browser mcp backend disabled (mode=off)"
		return client, nil
	}

	binPath, args, extraEnv, resolveErr := resolveBrowserCommand(normCfg)
	if resolveErr != nil {
		if normCfg.Mode == BrowserModeOn {
			clientCancel()
			return nil, fmt.Errorf("%w: %v", ErrBrowserUnavailable, resolveErr)
		}
		client.lastError = resolveErr.Error()
		return client, nil
	}

	client.binaryPath = binPath
	client.commandArgs = args
	client.commandEnv = extraEnv

	if runtime.GOOS == "linux" || strings.TrimSpace(normCfg.Display) != "" {
		client.resolvedDisplay = ResolveDesktopDisplay(normCfg.Display)
	}

	if normCfg.Mode == BrowserModeOn {
		client.mu.Lock()
		startErr := client.startProcessLocked(clientCtx)
		if startErr != nil {
			client.available = false
			client.lastError = startErr.Error()
			client.mu.Unlock()
			clientCancel()
			return nil, fmt.Errorf("%w: %v", ErrBrowserUnavailable, startErr)
		}
		client.available = true
		client.lastError = ""
		client.mu.Unlock()
		return client, nil
	}

	// Auto mode: binary is resolved and ready for lazy spawn on first tool discovery or call.
	client.available = true
	return client, nil
}

func normalizeBrowserConfig(cfg BrowserConfig) (BrowserConfig, error) {
	mode := BrowserMode(strings.ToLower(strings.TrimSpace(string(cfg.Mode))))
	if mode == "" {
		mode = BrowserModeAuto
	}
	switch mode {
	case BrowserModeAuto, BrowserModeOn, BrowserModeOff:
	default:
		return BrowserConfig{}, fmt.Errorf("invalid browser mode %q: expected auto, on, or off", cfg.Mode)
	}
	cfg.Mode = mode

	backend := BrowserBackend(strings.ToLower(strings.TrimSpace(string(cfg.Backend))))
	if backend == "" {
		backend = BrowserBackendAgentBrowser
	}
	switch backend {
	case BrowserBackendAgentBrowser, BrowserBackendPlaywrightExtension, BrowserBackendChromeDevTools:
	default:
		return BrowserConfig{}, fmt.Errorf("invalid browser backend %q: expected agent-browser, playwright-extension, or chrome-devtools", cfg.Backend)
	}
	cfg.Backend = backend

	cfg.BinaryPath = strings.TrimSpace(cfg.BinaryPath)
	cfg.CDPURL = strings.TrimSpace(cfg.CDPURL)
	cfg.Engine = strings.TrimSpace(cfg.Engine)
	cfg.Provider = strings.TrimSpace(cfg.Provider)
	cfg.ToolsProfile = strings.TrimSpace(cfg.ToolsProfile)
	cfg.Display = strings.TrimSpace(cfg.Display)

	if cfg.Timeout <= 0 {
		cfg.Timeout = defaultBrowserTimeout
	}
	return cfg, nil
}

func resolveBrowserCommand(cfg BrowserConfig) (string, []string, []string, error) {
	switch cfg.Backend {
	case BrowserBackendAgentBrowser:
		binPath, err := resolveNamedBinary(cfg.BinaryPath, "agent-browser")
		if err != nil {
			return "", nil, nil, err
		}
		args := []string{"mcp"}
		if cfg.ToolsProfile != "" {
			args = append(args, "--tools", cfg.ToolsProfile)
		}
		var env []string
		if cfg.CDPURL != "" {
			env = append(env, "AGENT_BROWSER_CDP="+cfg.CDPURL)
		} else if cfg.AutoConnect && cfg.Engine == "" && cfg.Provider == "" {
			env = append(env, "AGENT_BROWSER_AUTO_CONNECT=1")
		}
		if cfg.Engine != "" {
			env = append(env, "AGENT_BROWSER_ENGINE="+cfg.Engine)
		}
		if cfg.Provider != "" {
			env = append(env, "AGENT_BROWSER_PROVIDER="+cfg.Provider)
		}
		return binPath, args, env, nil

	case BrowserBackendPlaywrightExtension:
		if cfg.BinaryPath != "" {
			binPath, err := exec.LookPath(cfg.BinaryPath)
			if err != nil {
				return "", nil, nil, fmt.Errorf("playwright-extension binary %q not found: %w", cfg.BinaryPath, err)
			}
			return binPath, []string{"--extension"}, nil, nil
		}
		if binPath, err := exec.LookPath("playwright-mcp"); err == nil {
			return binPath, []string{"--extension"}, nil, nil
		}
		if npxPath, err := exec.LookPath("npx"); err == nil {
			return npxPath, []string{"-y", "@playwright/mcp@latest", "--extension"}, nil, nil
		}
		return "", nil, nil, errors.New("playwright-mcp or npx not found in PATH")

	case BrowserBackendChromeDevTools:
		var binPath string
		var args []string
		if cfg.BinaryPath != "" {
			resolved, err := exec.LookPath(cfg.BinaryPath)
			if err != nil {
				return "", nil, nil, fmt.Errorf("chrome-devtools binary %q not found: %w", cfg.BinaryPath, err)
			}
			binPath = resolved
		} else if resolved, err := exec.LookPath("chrome-devtools-mcp"); err == nil {
			binPath = resolved
		} else if npxPath, err := exec.LookPath("npx"); err == nil {
			binPath = npxPath
			args = append(args, "-y", "chrome-devtools-mcp@latest")
		} else {
			return "", nil, nil, errors.New("chrome-devtools-mcp or npx not found in PATH")
		}
		if cfg.CDPURL != "" {
			args = append(args, "--browser-url", normalizeCDPBrowserURL(cfg.CDPURL))
		} else if cfg.AutoConnect {
			args = append(args, "--autoConnect")
		}
		return binPath, args, nil, nil

	default:
		return "", nil, nil, fmt.Errorf("unsupported browser backend %q", cfg.Backend)
	}
}

func resolveNamedBinary(configured, defaultName string) (string, error) {
	if configured != "" {
		resolved, err := exec.LookPath(configured)
		if err != nil {
			return "", fmt.Errorf("%s binary %q not found: %w", defaultName, configured, err)
		}
		return resolved, nil
	}
	if resolved, err := exec.LookPath(defaultName); err == nil {
		return resolved, nil
	}
	home, err := os.UserHomeDir()
	if err == nil && strings.TrimSpace(home) != "" {
		binName := defaultName
		if runtime.GOOS == "windows" {
			binName += ".exe"
		}
		candidate := filepath.Join(home, ".local", "bin", binName)
		if resolved, lookErr := exec.LookPath(candidate); lookErr == nil {
			return resolved, nil
		}
	}
	return "", fmt.Errorf("%s binary not found in PATH or ~/.local/bin", defaultName)
}

func upsertEnvVar(env []string, key, value string) []string {
	prefix := key + "="
	for i, item := range env {
		if strings.HasPrefix(item, prefix) {
			env[i] = prefix + value
			return env
		}
	}
	return append(env, prefix+value)
}

func normalizeCDPBrowserURL(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	if strings.HasPrefix(trimmed, "http://") || strings.HasPrefix(trimmed, "https://") ||
		strings.HasPrefix(trimmed, "ws://") || strings.HasPrefix(trimmed, "wss://") {
		return trimmed
	}
	isDigits := true
	for _, r := range trimmed {
		if r < '0' || r > '9' {
			isDigits = false
			break
		}
	}
	if isDigits {
		return "http://127.0.0.1:" + trimmed
	}
	return "http://" + trimmed
}

func (c *BrowserClient) startProcessLocked(ctx context.Context) error {
	if c.binaryPath == "" {
		return ErrBrowserUnavailable
	}

	cmd := exec.Command(c.binaryPath, c.commandArgs...)
	env := os.Environ()
	if c.resolvedDisplay != "" {
		env = upsertEnvVar(env, "DISPLAY", c.resolvedDisplay)
	}
	for _, kv := range c.commandEnv {
		if idx := strings.IndexByte(kv, '='); idx > 0 {
			env = upsertEnvVar(env, kv[:idx], kv[idx+1:])
		}
	}
	cmd.Env = env

	stdin, err := cmd.StdinPipe()
	if err != nil {
		return fmt.Errorf("open browser mcp stdin pipe: %w", err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		_ = stdin.Close()
		return fmt.Errorf("open browser mcp stdout pipe: %w", err)
	}
	stderr, err := cmd.StderrPipe()
	if err != nil {
		_ = stdin.Close()
		return fmt.Errorf("open browser mcp stderr pipe: %w", err)
	}

	if err := cmd.Start(); err != nil {
		_ = stdin.Close()
		return fmt.Errorf("start browser mcp (%s): %w", c.cfg.Backend, err)
	}

	proc := &cuaProcess{
		cmd:     cmd,
		stdin:   stdin,
		pending: make(map[int64]chan rpcResponse),
		done:    make(chan struct{}),
	}

	var stderrBuf tailBuffer
	stderrDone := make(chan struct{})
	go func() {
		defer close(stderrDone)
		_, _ = io.Copy(&stderrBuf, stderr)
	}()

	go proc.readLoop(stdout, stderrDone, &stderrBuf)

	handshakeCtx, cancel := context.WithTimeout(ctx, c.cfg.Timeout)
	defer cancel()
	stopAfter := context.AfterFunc(c.clientCtx, cancel)
	defer stopAfter()

	initParams := map[string]any{
		"protocolVersion": mcpProtocolVersion,
		"capabilities":    map[string]any{},
		"clientInfo": map[string]string{
			"name":    "xworkmate-remote-desktop",
			"version": "1.0.0",
		},
	}

	rawInit, err := proc.sendRequest(handshakeCtx, "initialize", initParams)
	if err != nil {
		proc.terminate()
		return fmt.Errorf("browser mcp (%s) initialize failed: %w", c.cfg.Backend, err)
	}

	var initResult struct {
		ProtocolVersion string `json:"protocolVersion"`
		ServerInfo      struct {
			Name    string `json:"name"`
			Version string `json:"version"`
		} `json:"serverInfo"`
	}
	if len(rawInit) > 0 && json.Unmarshal(rawInit, &initResult) == nil && initResult.ServerInfo.Version != "" {
		c.version = initResult.ServerInfo.Version
	}

	if err := proc.sendNotification("notifications/initialized", map[string]any{}); err != nil {
		proc.terminate()
		return fmt.Errorf("browser mcp (%s) notifications/initialized failed: %w", c.cfg.Backend, err)
	}

	c.proc = proc
	return nil
}

func (c *BrowserClient) ensureProcess(ctx context.Context) (*cuaProcess, error) {
	c.mu.Lock()
	defer c.mu.Unlock()

	if c.closed || c.cfg.Mode == BrowserModeOff || c.binaryPath == "" {
		return nil, ErrBrowserUnavailable
	}
	if c.proc != nil && !c.proc.isDone() {
		return c.proc, nil
	}

	c.proc = nil
	if err := c.startProcessLocked(ctx); err != nil {
		c.available = false
		c.lastError = err.Error()
		return nil, fmt.Errorf("%w: %v", ErrBrowserUnavailable, err)
	}
	c.available = true
	c.lastError = ""
	return c.proc, nil
}

func (c *BrowserClient) callRPC(ctx context.Context, method string, params any, timeout time.Duration) (json.RawMessage, error) {
	if c == nil {
		return nil, ErrBrowserUnavailable
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if timeout <= 0 {
		timeout = c.cfg.Timeout
	}

	callCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	stopAfter := context.AfterFunc(c.clientCtx, cancel)
	defer stopAfter()

	proc, err := c.ensureProcess(callCtx)
	if err != nil {
		return nil, err
	}
	res, err := proc.sendRequest(callCtx, method, params)
	if err != nil {
		if proc.isDone() {
			c.mu.Lock()
			if c.proc == proc {
				c.available = false
				c.lastError = err.Error()
			}
			c.mu.Unlock()
		}
		return nil, err
	}
	return res, nil
}

// Available reports whether the browser MCP backend is configured and ready.
func (c *BrowserClient) Available() bool {
	if c == nil {
		return false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return !c.closed && c.cfg.Mode != BrowserModeOff && c.binaryPath != "" && c.available
}

// Capabilities returns the capability summary for /desktop/info.
func (c *BrowserClient) Capabilities() BrowserCapabilities {
	if c == nil {
		return BrowserCapabilities{
			Mode:       string(BrowserModeOff),
			Backend:    string(BrowserBackendAgentBrowser),
			MCPJSONRPC: true,
		}
	}
	c.mu.Lock()
	avail := !c.closed && c.cfg.Mode != BrowserModeOff && c.binaryPath != "" && c.available
	mode := string(c.cfg.Mode)
	backend := c.cfg.Backend
	version := c.version
	autoConn := c.cfg.AutoConnect
	cdp := c.cfg.CDPURL != "" || backend == BrowserBackendAgentBrowser || backend == BrowserBackendChromeDevTools
	c.mu.Unlock()

	return BrowserCapabilities{
		Available:   avail,
		Mode:        mode,
		Backend:     string(backend),
		Version:     version,
		AutoConnect: autoConn,
		CDP:         cdp,
		MultiEngine: backend == BrowserBackendAgentBrowser,
		MCPJSONRPC:  true,
	}
}

// Status reports live availability, configuration, and discovered tool count for /desktop/browser/status.
func (c *BrowserClient) Status(ctx context.Context) BrowserStatus {
	if c == nil {
		return BrowserStatus{
			Available: false,
			Mode:      string(BrowserModeOff),
			Backend:   string(BrowserBackendAgentBrowser),
			Error:     ErrBrowserUnavailable.Error(),
		}
	}

	c.mu.Lock()
	status := BrowserStatus{
		Available:    !c.closed && c.cfg.Mode != BrowserModeOff && c.binaryPath != "" && c.available,
		Running:      c.proc != nil && !c.proc.isDone(),
		Mode:         string(c.cfg.Mode),
		Backend:      string(c.cfg.Backend),
		BinaryPath:   c.binaryPath,
		Args:         append([]string(nil), c.commandArgs...),
		Version:      c.version,
		Transport:    "mcp-stdio",
		AutoConnect:  c.cfg.AutoConnect,
		CDPURL:       c.cfg.CDPURL,
		Engine:       c.cfg.Engine,
		Provider:     c.cfg.Provider,
		ToolsProfile: c.cfg.ToolsProfile,
		ToolCount:    len(c.knownTools),
		Error:        c.lastError,
	}
	c.mu.Unlock()

	if !status.Available {
		if status.Error == "" {
			status.Error = ErrBrowserUnavailable.Error()
		}
		return status
	}

	tools, err := c.ListTools(ctx)
	if err != nil {
		status.Available = false
		status.Running = false
		status.Error = err.Error()
		return status
	}

	c.mu.Lock()
	status.Running = c.proc != nil && !c.proc.isDone()
	status.Version = c.version
	c.mu.Unlock()
	status.ToolCount = len(tools)
	status.Error = ""
	return status
}

// ListTools queries MCP tools/list on the configured browser MCP subprocess.
func (c *BrowserClient) ListTools(ctx context.Context) ([]CuaTool, error) {
	raw, err := c.callRPC(ctx, "tools/list", map[string]any{}, c.cfg.Timeout)
	if err != nil {
		return nil, err
	}

	var payload struct {
		Tools []CuaTool `json:"tools"`
	}
	if err := json.Unmarshal(raw, &payload); err != nil {
		return nil, fmt.Errorf("decode browser mcp tools/list response: %w", err)
	}

	c.mu.Lock()
	c.knownTools = make(map[string]bool, len(payload.Tools))
	for _, t := range payload.Tools {
		if t.Name != "" {
			c.knownTools[t.Name] = true
		}
	}
	c.mu.Unlock()

	return payload.Tools, nil
}

// HasTool reports whether the given tool name is served by this browser MCP backend.
func (c *BrowserClient) HasTool(ctx context.Context, name string) bool {
	if c == nil || strings.TrimSpace(name) == "" {
		return false
	}
	c.mu.Lock()
	if c.closed || c.cfg.Mode == BrowserModeOff || c.binaryPath == "" {
		c.mu.Unlock()
		return false
	}
	if c.knownTools[name] {
		c.mu.Unlock()
		return true
	}
	cacheEmpty := len(c.knownTools) == 0
	c.mu.Unlock()

	if !cacheEmpty {
		return false
	}
	if _, err := c.ListTools(ctx); err != nil {
		return false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.knownTools[name]
}

// CallTool invokes an MCP tool on the browser MCP subprocess.
func (c *BrowserClient) CallTool(ctx context.Context, name string, args map[string]any) (*CuaCallResult, error) {
	toolName := strings.TrimSpace(name)
	if toolName == "" {
		return nil, errors.New("tool name is required")
	}
	if args == nil {
		args = map[string]any{}
	}

	raw, err := c.callRPC(ctx, "tools/call", map[string]any{
		"name":      toolName,
		"arguments": args,
	}, c.cfg.Timeout)
	if err != nil {
		return nil, err
	}

	var result CuaCallResult
	if err := json.Unmarshal(raw, &result); err != nil {
		return nil, fmt.Errorf("decode browser mcp tools/call response for %s: %w", toolName, err)
	}
	result.Raw = raw
	return &result, nil
}

// Close terminates the managed browser MCP child process and cancels pending RPCs.
func (c *BrowserClient) Close() error {
	if c == nil {
		return nil
	}
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return nil
	}
	c.closed = true
	c.available = false
	proc := c.proc
	c.proc = nil
	c.mu.Unlock()

	c.clientCancel()
	if proc != nil {
		proc.terminate()
	}
	return nil
}
