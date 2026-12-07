package desktop

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	defaultCuaTimeout   = 30 * time.Second
	maxCuaScriptTimeout = 120 * time.Second
	mcpProtocolVersion  = "2024-11-05"
	maxStderrTailBytes  = 4096
)

var _ SemanticDriver = (*CuaClient)(nil)

// CuaClient manages a persistent `cua-driver mcp` stdio JSON-RPC 2.0 child process.
type CuaClient struct {
	cfg             CuaConfig
	binaryPath      string
	resolvedDisplay string

	clientCtx    context.Context
	clientCancel context.CancelFunc

	mu        sync.Mutex
	closed    bool
	available bool
	version   string
	lastError string
	proc      *cuaProcess
}

type cuaProcess struct {
	cmd       *exec.Cmd
	stdin     io.WriteCloser
	writeMu   sync.Mutex
	pendingMu sync.Mutex
	pending   map[int64]chan rpcResponse
	nextID    atomic.Int64

	done      chan struct{}
	exitErr   error
	closeOnce sync.Once
}

type rpcRequest struct {
	JSONRPC string `json:"jsonrpc"`
	ID      *int64 `json:"id,omitempty"`
	Method  string `json:"method"`
	Params  any    `json:"params,omitempty"`
}

type rpcMessage struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method,omitempty"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   *rpcError       `json:"error,omitempty"`
}

type rpcError struct {
	Code    int             `json:"code"`
	Message string          `json:"message"`
	Data    json.RawMessage `json:"data,omitempty"`
}

func (e *rpcError) Error() string {
	if e == nil {
		return ""
	}
	return fmt.Sprintf("mcp json-rpc error %d: %s", e.Code, e.Message)
}

type rpcResponse struct {
	result json.RawMessage
	err    error
}

// NewCuaClient initializes a CuaClient according to cfg.Mode (auto, on, or off).
func NewCuaClient(cfg CuaConfig) (*CuaClient, error) {
	normCfg, err := normalizeCuaConfig(cfg)
	if err != nil {
		return nil, err
	}

	clientCtx, clientCancel := context.WithCancel(context.Background())
	client := &CuaClient{
		cfg:          normCfg,
		clientCtx:    clientCtx,
		clientCancel: clientCancel,
	}

	if normCfg.Mode == CuaModeOff {
		client.lastError = "cua-driver disabled (mode=off)"
		return client, nil
	}

	binPath, binErr := resolveCuaBinary(normCfg.BinaryPath)
	if binErr != nil {
		if normCfg.Mode == CuaModeOn {
			clientCancel()
			return nil, fmt.Errorf("%w: %v", ErrCuaUnavailable, binErr)
		}
		client.lastError = binErr.Error()
		return client, nil
	}
	client.binaryPath = binPath

	if runtime.GOOS == "linux" || strings.TrimSpace(normCfg.Display) != "" {
		client.resolvedDisplay = ResolveDesktopDisplay(normCfg.Display)
	}

	client.mu.Lock()
	startErr := client.startProcessLocked(clientCtx)
	if startErr != nil {
		client.available = false
		client.lastError = startErr.Error()
		client.mu.Unlock()
		if normCfg.Mode == CuaModeOn {
			clientCancel()
			return nil, fmt.Errorf("%w: %v", ErrCuaUnavailable, startErr)
		}
		return client, nil
	}
	client.available = true
	client.lastError = ""
	client.mu.Unlock()

	return client, nil
}

func normalizeCuaConfig(cfg CuaConfig) (CuaConfig, error) {
	mode := CuaMode(strings.ToLower(strings.TrimSpace(string(cfg.Mode))))
	if mode == "" {
		mode = CuaModeAuto
	}
	switch mode {
	case CuaModeAuto, CuaModeOn, CuaModeOff:
	default:
		return CuaConfig{}, fmt.Errorf("invalid cua mode %q: expected auto, on, or off", cfg.Mode)
	}
	cfg.Mode = mode
	cfg.BinaryPath = strings.TrimSpace(cfg.BinaryPath)
	cfg.SocketPath = strings.TrimSpace(cfg.SocketPath)
	cfg.Display = strings.TrimSpace(cfg.Display)
	cfg.CapabilityManifest = strings.TrimSpace(cfg.CapabilityManifest)

	perm := strings.ToLower(strings.TrimSpace(cfg.PermissionMode))
	if perm == "" {
		perm = "standard"
	}
	cfg.PermissionMode = perm

	if cfg.Timeout <= 0 {
		cfg.Timeout = defaultCuaTimeout
	}
	return cfg, nil
}

func resolveCuaBinary(configured string) (string, error) {
	if configured != "" {
		resolved, err := exec.LookPath(configured)
		if err != nil {
			return "", fmt.Errorf("cua-driver binary %q not found: %w", configured, err)
		}
		return resolved, nil
	}

	if resolved, err := exec.LookPath("cua-driver"); err == nil {
		return resolved, nil
	}

	home, err := os.UserHomeDir()
	if err == nil && strings.TrimSpace(home) != "" {
		binName := "cua-driver"
		if runtime.GOOS == "windows" {
			binName = "cua-driver.exe"
		}
		candidate := filepath.Join(home, ".local", "bin", binName)
		if resolved, lookErr := exec.LookPath(candidate); lookErr == nil {
			return resolved, nil
		}
	}

	return "", errors.New("cua-driver binary not found in PATH or ~/.local/bin")
}

// buildCuaCommandSpec builds the `cua-driver mcp` args and sanitized environment.
// Authorization policies are conveyed via CUA_DRIVER_* env vars because `cua-driver mcp`
// rejects daemon-only CLI flags like --permission-mode. It never sets
// --dangerously-bypass-approvals or CUA_DRIVER_DANGEROUSLY_BYPASS_APPROVALS.
func buildCuaCommandSpec(cfg CuaConfig, resolvedDisplay string) ([]string, []string) {
	args := []string{"mcp"}
	if cfg.SocketPath != "" {
		args = append(args, "--socket", cfg.SocketPath)
	}

	baseEnv := desktopCommandEnv(resolvedDisplay)
	env := make([]string, 0, len(baseEnv)+4)
	for _, entry := range baseEnv {
		if strings.HasPrefix(entry, "CUA_DRIVER_PERMISSION_MODE=") ||
			strings.HasPrefix(entry, "CUA_DRIVER_CAPABILITY_MANIFEST_FILE=") ||
			strings.HasPrefix(entry, "CUA_DRIVER_CAPABILITY_MANIFEST_APPROVED=") ||
			strings.HasPrefix(entry, "CUA_DRIVER_DISABLE_RUN_SCRIPT=") ||
			strings.HasPrefix(entry, "CUA_DRIVER_DANGEROUSLY_BYPASS_APPROVALS=") {
			continue
		}
		env = append(env, entry)
	}

	if cfg.PermissionMode != "" {
		env = append(env, "CUA_DRIVER_PERMISSION_MODE="+cfg.PermissionMode)
	}
	if cfg.CapabilityManifest != "" {
		env = append(env, "CUA_DRIVER_CAPABILITY_MANIFEST_FILE="+cfg.CapabilityManifest)
	}
	if cfg.ApproveManifest {
		env = append(env, "CUA_DRIVER_CAPABILITY_MANIFEST_APPROVED=1")
	}
	if !cfg.AllowScript {
		env = append(env, "CUA_DRIVER_DISABLE_RUN_SCRIPT=1")
	}
	return args, env
}

// startProcessLocked spawns `cua-driver mcp` and performs the MCP initialize handshake.
// Caller must hold c.mu.
func (c *CuaClient) startProcessLocked(ctx context.Context) error {
	if c.closed || c.cfg.Mode == CuaModeOff || c.binaryPath == "" {
		return ErrCuaUnavailable
	}

	args, env := buildCuaCommandSpec(c.cfg, c.resolvedDisplay)
	cmd := exec.Command(c.binaryPath, args...)
	cmd.Env = env

	stdin, err := cmd.StdinPipe()
	if err != nil {
		return fmt.Errorf("open cua-driver stdin pipe: %w", err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		_ = stdin.Close()
		return fmt.Errorf("open cua-driver stdout pipe: %w", err)
	}
	stderr, err := cmd.StderrPipe()
	if err != nil {
		_ = stdin.Close()
		return fmt.Errorf("open cua-driver stderr pipe: %w", err)
	}

	if err := cmd.Start(); err != nil {
		_ = stdin.Close()
		return fmt.Errorf("start cua-driver mcp: %w", err)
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
		return fmt.Errorf("cua-driver mcp initialize failed: %w", err)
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
		return fmt.Errorf("cua-driver mcp notifications/initialized failed: %w", err)
	}

	c.proc = proc
	return nil
}

func (p *cuaProcess) isDone() bool {
	if p == nil {
		return true
	}
	select {
	case <-p.done:
		return true
	default:
		return false
	}
}

func (p *cuaProcess) closedErr() error {
	if p == nil {
		return ErrCuaUnavailable
	}
	if p.exitErr != nil {
		return p.exitErr
	}
	return errors.New("cua-driver process closed")
}

func (p *cuaProcess) terminate() {
	if p == nil {
		return
	}
	p.closeOnce.Do(func() {
		if p.stdin != nil {
			_ = p.stdin.Close()
		}
		select {
		case <-p.done:
			return
		case <-time.After(2 * time.Second):
		}
		if p.cmd != nil && p.cmd.Process != nil {
			_ = p.cmd.Process.Kill()
		}
		<-p.done
	})
}

func (p *cuaProcess) readLoop(stdout io.Reader, stderrDone <-chan struct{}, stderrBuf *tailBuffer) {
	reader := bufio.NewReaderSize(stdout, 64*1024)
	var readErr error
	for {
		line, err := reader.ReadBytes('\n')
		trimmed := bytes.TrimSpace(line)
		if len(trimmed) > 0 {
			var msg rpcMessage
			if uErr := json.Unmarshal(trimmed, &msg); uErr == nil {
				if id, ok := parseRPCID(msg.ID); ok {
					p.deliverResponse(id, msg)
				}
			}
		}
		if err != nil {
			if err != io.EOF {
				readErr = err
			}
			break
		}
	}

	<-stderrDone
	waitErr := p.cmd.Wait()
	stderrText := strings.TrimSpace(stderrBuf.String())

	switch {
	case waitErr != nil && stderrText != "":
		p.exitErr = fmt.Errorf("cua-driver exited (%w): %s", waitErr, stderrText)
	case waitErr != nil:
		p.exitErr = fmt.Errorf("cua-driver exited: %w", waitErr)
	case readErr != nil && stderrText != "":
		p.exitErr = fmt.Errorf("cua-driver stdout read failed (%w): %s", readErr, stderrText)
	case readErr != nil:
		p.exitErr = fmt.Errorf("cua-driver stdout read failed: %w", readErr)
	case stderrText != "":
		p.exitErr = fmt.Errorf("cua-driver closed stdout (%s)", stderrText)
	default:
		p.exitErr = errors.New("cua-driver closed stdout")
	}

	p.failPending(p.exitErr)
	close(p.done)
}

func parseRPCID(raw json.RawMessage) (int64, bool) {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" || trimmed == "null" {
		return 0, false
	}
	id, err := strconv.ParseInt(trimmed, 10, 64)
	if err != nil {
		return 0, false
	}
	return id, true
}

func (p *cuaProcess) deliverResponse(id int64, msg rpcMessage) {
	p.pendingMu.Lock()
	ch, ok := p.pending[id]
	if ok {
		delete(p.pending, id)
	}
	p.pendingMu.Unlock()
	if !ok {
		return
	}
	if msg.Error != nil {
		ch <- rpcResponse{err: msg.Error}
		return
	}
	ch <- rpcResponse{result: msg.Result}
}

func (p *cuaProcess) failPending(err error) {
	p.pendingMu.Lock()
	pending := p.pending
	p.pending = make(map[int64]chan rpcResponse)
	p.pendingMu.Unlock()
	for _, ch := range pending {
		ch <- rpcResponse{err: err}
	}
}

func (p *cuaProcess) sendNotification(method string, params any) error {
	payload, err := json.Marshal(rpcRequest{
		JSONRPC: "2.0",
		Method:  method,
		Params:  params,
	})
	if err != nil {
		return err
	}
	payload = append(payload, '\n')

	p.writeMu.Lock()
	defer p.writeMu.Unlock()
	if p.isDone() {
		return p.closedErr()
	}
	_, err = p.stdin.Write(payload)
	return err
}

func (p *cuaProcess) sendRequest(ctx context.Context, method string, params any) (json.RawMessage, error) {
	id := p.nextID.Add(1)
	ch := make(chan rpcResponse, 1)

	p.pendingMu.Lock()
	if p.isDone() {
		p.pendingMu.Unlock()
		return nil, p.closedErr()
	}
	p.pending[id] = ch
	p.pendingMu.Unlock()

	payload, err := json.Marshal(rpcRequest{
		JSONRPC: "2.0",
		ID:      &id,
		Method:  method,
		Params:  params,
	})
	if err != nil {
		p.removePending(id)
		return nil, err
	}
	payload = append(payload, '\n')

	p.writeMu.Lock()
	if p.isDone() {
		p.writeMu.Unlock()
		p.removePending(id)
		return nil, p.closedErr()
	}
	_, writeErr := p.stdin.Write(payload)
	p.writeMu.Unlock()
	if writeErr != nil {
		p.removePending(id)
		return nil, fmt.Errorf("write json-rpc request %s: %w", method, writeErr)
	}

	select {
	case resp := <-ch:
		return resp.result, resp.err
	case <-p.done:
		select {
		case resp := <-ch:
			return resp.result, resp.err
		default:
			return nil, p.closedErr()
		}
	case <-ctx.Done():
		p.removePending(id)
		return nil, ctx.Err()
	}
}

func (p *cuaProcess) removePending(id int64) {
	p.pendingMu.Lock()
	delete(p.pending, id)
	p.pendingMu.Unlock()
}

func (c *CuaClient) ensureProcess(ctx context.Context) (*cuaProcess, error) {
	c.mu.Lock()
	defer c.mu.Unlock()

	if c.closed || c.cfg.Mode == CuaModeOff || c.binaryPath == "" {
		return nil, ErrCuaUnavailable
	}
	if c.proc != nil && !c.proc.isDone() {
		return c.proc, nil
	}

	// Clean up exited process reference before restarting.
	c.proc = nil
	if err := c.startProcessLocked(ctx); err != nil {
		c.available = false
		c.lastError = err.Error()
		return nil, fmt.Errorf("%w: %v", ErrCuaUnavailable, err)
	}
	c.available = true
	c.lastError = ""
	return c.proc, nil
}

func (c *CuaClient) callRPC(ctx context.Context, method string, params any, timeout time.Duration) (json.RawMessage, error) {
	if c == nil {
		return nil, ErrCuaUnavailable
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

// Available reports whether the Cua Driver bridge is currently enabled and ready.
func (c *CuaClient) Available() bool {
	if c == nil {
		return false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return !c.closed && c.cfg.Mode != CuaModeOff && c.binaryPath != "" && c.available
}

// Capabilities returns the static/runtime capability summary for /desktop/info.
func (c *CuaClient) Capabilities() CuaDriverCapabilities {
	if c == nil {
		return CuaDriverCapabilities{
			Mode:       string(CuaModeOff),
			MCPJSONRPC: true,
		}
	}
	c.mu.Lock()
	avail := !c.closed && c.cfg.Mode != CuaModeOff && c.binaryPath != "" && c.available
	mode := string(c.cfg.Mode)
	version := c.version
	allowScript := c.cfg.AllowScript
	c.mu.Unlock()

	return CuaDriverCapabilities{
		Available:         avail,
		Mode:              mode,
		Version:           version,
		AccessibilityTree: avail,
		ElementTokens:     avail,
		BatchSteps:        avail,
		ScriptSandbox:     avail && allowScript,
		BackgroundControl: avail,
		MCPJSONRPC:        true,
	}
}

// Status probes live tool availability and permission state for /desktop/cua/status.
func (c *CuaClient) Status(ctx context.Context) CuaStatus {
	if c == nil {
		return CuaStatus{
			Available: false,
			Mode:      string(CuaModeOff),
			Error:     ErrCuaUnavailable.Error(),
		}
	}

	c.mu.Lock()
	transport := "stdio"
	if c.cfg.SocketPath != "" {
		transport = "stdio+socket"
	}
	status := CuaStatus{
		Mode:           string(c.cfg.Mode),
		BinaryPath:     c.binaryPath,
		Version:        c.version,
		Transport:      transport,
		PermissionMode: c.cfg.PermissionMode,
		AllowScript:    c.cfg.AllowScript,
		Error:          c.lastError,
	}
	closed := c.closed
	c.mu.Unlock()

	if closed {
		status.Available = false
		status.Error = "cua-driver client closed"
		return status
	}
	if c.cfg.Mode == CuaModeOff {
		status.Available = false
		if status.Error == "" {
			status.Error = "cua-driver disabled (mode=off)"
		}
		return status
	}

	tools, err := c.ListTools(ctx)
	if err != nil {
		status.Available = false
		status.Error = err.Error()
		return status
	}

	c.mu.Lock()
	status.Version = c.version
	c.mu.Unlock()

	status.Available = true
	status.Error = ""
	status.ToolCount = len(tools)

	for _, t := range tools {
		if t.Name == "check_permissions" {
			permRes, permErr := c.CallTool(ctx, "check_permissions", map[string]any{"prompt": false})
			if permErr == nil && permRes != nil {
				if permRes.StructuredContent != nil {
					status.Permissions = permRes.StructuredContent
				} else if len(permRes.Content) > 0 {
					status.Permissions = permRes.Content
				}
			}
			break
		}
	}
	return status
}

// ListTools lists all available MCP tools from cua-driver, filtering out run_script when disabled.
func (c *CuaClient) ListTools(ctx context.Context) ([]CuaTool, error) {
	if c == nil {
		return nil, ErrCuaUnavailable
	}
	raw, err := c.callRPC(ctx, "tools/list", map[string]any{}, c.cfg.Timeout)
	if err != nil {
		return nil, err
	}

	var resp struct {
		Tools []CuaTool `json:"tools"`
	}
	if err := json.Unmarshal(raw, &resp); err != nil {
		return nil, fmt.Errorf("decode tools/list response: %w", err)
	}

	if c.cfg.AllowScript {
		return resp.Tools, nil
	}
	filtered := make([]CuaTool, 0, len(resp.Tools))
	for _, tool := range resp.Tools {
		if tool.Name == "run_script" {
			continue
		}
		filtered = append(filtered, tool)
	}
	return filtered, nil
}

// CallTool invokes any cua-driver MCP tool by name.
func (c *CuaClient) CallTool(ctx context.Context, name string, args map[string]any) (*CuaCallResult, error) {
	if c == nil {
		return nil, ErrCuaUnavailable
	}
	name = strings.TrimSpace(name)
	if name == "" {
		return nil, errors.New("tool name is required")
	}
	if name == "run_script" && !c.cfg.AllowScript {
		return nil, ErrCuaScriptDisabled
	}

	if args == nil {
		args = map[string]any{}
	}

	timeout := c.cfg.Timeout
	if name == "run_script" && timeout >= defaultCuaTimeout && timeout < maxCuaScriptTimeout {
		timeout = maxCuaScriptTimeout
	}

	raw, err := c.callRPC(ctx, "tools/call", map[string]any{
		"name":      name,
		"arguments": args,
	}, timeout)
	if err != nil {
		return nil, err
	}

	var result CuaCallResult
	if err := json.Unmarshal(raw, &result); err != nil {
		return nil, fmt.Errorf("decode tools/call response: %w", err)
	}
	result.Raw = raw
	return &result, nil
}

// Observe routes to `get_desktop_state` when req["target"] == "desktop", otherwise `get_window_state`.
func (c *CuaClient) Observe(ctx context.Context, req map[string]any) (*CuaCallResult, error) {
	args := cloneMap(req)
	target, _ := args["target"].(string)
	targetLower := strings.ToLower(strings.TrimSpace(target))
	if targetLower == "desktop" || targetLower == "window" {
		delete(args, "target")
	}
	if targetLower == "desktop" {
		return c.CallTool(ctx, "get_desktop_state", args)
	}
	return c.CallTool(ctx, "get_window_state", args)
}

// RunSteps executes batched semantic steps via `run_steps`.
func (c *CuaClient) RunSteps(ctx context.Context, req map[string]any) (*CuaCallResult, error) {
	return c.CallTool(ctx, "run_steps", cloneMap(req))
}

// RunScript executes a sandboxed JavaScript automation program via `run_script`.
func (c *CuaClient) RunScript(ctx context.Context, req map[string]any) (*CuaCallResult, error) {
	if c == nil {
		return nil, ErrCuaUnavailable
	}
	if !c.cfg.AllowScript {
		return nil, ErrCuaScriptDisabled
	}
	return c.CallTool(ctx, "run_script", cloneMap(req))
}

// VerifyState evaluates deterministic post-condition predicates via `verify_state`.
func (c *CuaClient) VerifyState(ctx context.Context, req map[string]any) (*CuaCallResult, error) {
	return c.CallTool(ctx, "verify_state", cloneMap(req))
}

// WantsCua reports whether an AgentAction should route through CuaClient instead of legacy actuation.
func (a AgentAction) WantsCua() bool {
	switch strings.ToLower(strings.TrimSpace(a.Backend)) {
	case "legacy":
		return false
	case "cua":
		return true
	}

	if strings.TrimSpace(a.ElementToken) != "" ||
		len(a.MenuPath) > 0 ||
		a.PID > 0 ||
		strings.TrimSpace(a.WindowID) != "" ||
		strings.TrimSpace(a.DeliveryMode) != "" ||
		strings.TrimSpace(a.Session) != "" {
		return true
	}

	switch strings.ToLower(firstNonEmpty(a.Type, a.Action)) {
	case "invoke_menu", "set_value":
		return true
	}
	return false
}

// ExecuteSemanticAction translates an AgentAction into the corresponding cua-driver MCP tool call.
func (c *CuaClient) ExecuteSemanticAction(ctx context.Context, action AgentAction) (*ActionResult, error) {
	start := time.Now()
	action.ApplyActionAliases()
	actType := strings.ToLower(firstNonEmpty(action.Type, action.Action))
	if actType == "" && len(action.MenuPath) > 0 {
		actType = "invoke_menu"
	}
	if actType == "" {
		return nil, errors.New("action type is required")
	}

	toolName, args, err := mapAgentActionToCuaTool(actType, action)
	if err != nil {
		return &ActionResult{
			Success:    false,
			Action:     actType,
			Message:    err.Error(),
			DurationMs: time.Since(start).Milliseconds(),
		}, err
	}

	res, callErr := c.CallTool(ctx, toolName, args)
	elapsed := time.Since(start).Milliseconds()
	if callErr != nil {
		return &ActionResult{
			Success:    false,
			Action:     toolName,
			Message:    callErr.Error(),
			DurationMs: elapsed,
		}, callErr
	}

	msg := extractCuaResultText(res)
	if res.IsError {
		if msg == "" {
			msg = fmt.Sprintf("cua-driver tool %s returned an error", toolName)
		}
		return &ActionResult{
			Success:    false,
			Action:     toolName,
			Message:    msg,
			DurationMs: elapsed,
		}, errors.New(msg)
	}

	if msg == "" {
		msg = fmt.Sprintf("Executed %s via cua-driver", toolName)
	}
	return &ActionResult{
		Success:    true,
		Action:     toolName,
		Message:    msg,
		DurationMs: elapsed,
	}, nil
}

func mapAgentActionToCuaTool(actType string, action AgentAction) (string, map[string]any, error) {
	args := make(map[string]any)
	applyCuaTargetFields(args, action)

	switch actType {
	case "click", "mouse_click":
		if strings.EqualFold(strings.TrimSpace(action.Button), "right") {
			if action.X != nil && action.Y != nil {
				args["x"] = *action.X
				args["y"] = *action.Y
			}
			return "right_click", args, nil
		}
		if strings.TrimSpace(action.Button) != "" {
			args["button"] = strings.ToLower(strings.TrimSpace(action.Button))
		}
		if action.Count > 1 {
			args["count"] = action.Count
		}
		if action.X != nil && action.Y != nil {
			args["x"] = *action.X
			args["y"] = *action.Y
		}
		if !hasTargetOrCoords(action) {
			args["scope"] = "desktop"
		}
		return "click", args, nil

	case "double_click":
		if action.X != nil && action.Y != nil {
			args["x"] = *action.X
			args["y"] = *action.Y
		}
		return "double_click", args, nil

	case "right_click":
		if action.X != nil && action.Y != nil {
			args["x"] = *action.X
			args["y"] = *action.Y
		}
		return "right_click", args, nil

	case "type", "type_text":
		if action.Text == "" {
			return "", nil, errors.New("text is required")
		}
		args["text"] = action.Text
		if !hasTargetID(action) {
			args["scope"] = "desktop"
		}
		return "type_text", args, nil

	case "set_value":
		args["value"] = action.Text
		return "set_value", args, nil

	case "invoke_menu":
		if len(action.MenuPath) == 0 {
			return "", nil, errors.New("menu_path is required for invoke_menu")
		}
		args["path"] = action.MenuPath
		return "invoke_menu", args, nil

	case "hotkey", "key", "key_press", "press", "press_key":
		parts := parseActionKeys(action)
		if len(parts) == 0 {
			return "", nil, errors.New("key or keys is required")
		}
		if !hasTargetID(action) {
			args["scope"] = "desktop"
		}
		if len(parts) >= 2 {
			args["keys"] = parts
			return "hotkey", args, nil
		}
		args["key"] = parts[0]
		return "press_key", args, nil

	case "scroll":
		dir, amt := resolveScrollParams(action)
		args["direction"] = dir
		args["amount"] = amt
		if action.X != nil && action.Y != nil {
			args["x"] = *action.X
			args["y"] = *action.Y
		}
		if !hasTargetID(action) {
			args["scope"] = "desktop"
		}
		return "scroll", args, nil

	case "drag", "mouse_drag":
		if action.FromX == nil || action.FromY == nil || action.ToX == nil || action.ToY == nil {
			return "", nil, errors.New("drag requires from_x, from_y, to_x, and to_y")
		}
		args["from_x"] = *action.FromX
		args["from_y"] = *action.FromY
		args["to_x"] = *action.ToX
		args["to_y"] = *action.ToY
		if strings.TrimSpace(action.Button) != "" {
			args["button"] = strings.ToLower(strings.TrimSpace(action.Button))
		}
		if action.DurationMs > 0 {
			args["duration_ms"] = action.DurationMs
		}
		if action.PID == 0 && strings.TrimSpace(action.WindowID) == "" {
			args["scope"] = "desktop"
		}
		return "drag", args, nil

	default:
		return "", nil, fmt.Errorf("unsupported semantic action: %s", actType)
	}
}

func applyCuaTargetFields(args map[string]any, action AgentAction) {
	if tok := strings.TrimSpace(action.ElementToken); tok != "" {
		args["element_token"] = tok
	} else {
		if action.PID > 0 {
			args["pid"] = action.PID
		}
		if wid := strings.TrimSpace(action.WindowID); wid != "" {
			if parsed, err := strconv.ParseInt(wid, 0, 64); err == nil {
				args["window_id"] = parsed
			} else {
				args["window_id"] = wid
			}
		}
	}
	if dm := strings.ToLower(strings.TrimSpace(action.DeliveryMode)); dm != "" {
		args["delivery_mode"] = dm
	}
	if sess := strings.TrimSpace(action.Session); sess != "" {
		args["session"] = sess
	}
}

func hasTargetID(action AgentAction) bool {
	return strings.TrimSpace(action.ElementToken) != "" ||
		action.PID > 0 ||
		strings.TrimSpace(action.WindowID) != ""
}

func hasTargetOrCoords(action AgentAction) bool {
	return hasTargetID(action) || (action.X != nil && action.Y != nil)
}

func parseActionKeys(action AgentAction) []string {
	if len(action.Keys) > 0 {
		out := make([]string, 0, len(action.Keys))
		for _, k := range action.Keys {
			if t := strings.TrimSpace(k); t != "" {
				out = append(out, t)
			}
		}
		if len(out) > 0 {
			return out
		}
	}
	raw := strings.TrimSpace(action.Key)
	if raw == "" {
		return nil
	}
	if !strings.Contains(raw, "+") {
		return []string{raw}
	}
	parts := strings.Split(raw, "+")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if t := strings.TrimSpace(p); t != "" {
			out = append(out, t)
		}
	}
	return out
}

func resolveScrollParams(action AgentAction) (string, int) {
	dir := strings.ToLower(strings.TrimSpace(action.Direction))
	amt := 0

	switch dir {
	case "up", "down", "left", "right":
	default:
		switch {
		case action.Dy < 0:
			dir = "up"
			amt = -action.Dy
		case action.Dy > 0:
			dir = "down"
			amt = action.Dy
		case action.Dx < 0:
			dir = "left"
			amt = -action.Dx
		case action.Dx > 0:
			dir = "right"
			amt = action.Dx
		case strings.EqualFold(action.Button, "up") || action.Button == "4":
			dir = "up"
		case strings.EqualFold(action.Button, "left") || action.Button == "6":
			dir = "left"
		case strings.EqualFold(action.Button, "right") || action.Button == "7":
			dir = "right"
		default:
			dir = "down"
		}
	}

	if action.Count > 0 {
		amt = action.Count
	} else if action.Amount > 0 {
		amt = action.Amount
	}
	if amt <= 0 {
		amt = 1
	}
	return dir, amt
}

func extractCuaResultText(res *CuaCallResult) string {
	if res == nil {
		return ""
	}
	var parts []string
	for _, item := range res.Content {
		if txt, ok := item["text"].(string); ok && strings.TrimSpace(txt) != "" {
			parts = append(parts, strings.TrimSpace(txt))
		}
	}
	return strings.Join(parts, "\n")
}

func cloneMap(src map[string]any) map[string]any {
	if len(src) == 0 {
		return map[string]any{}
	}
	dst := make(map[string]any, len(src))
	for k, v := range src {
		dst[k] = v
	}
	return dst
}

// Close gracefully terminates the managed cua-driver mcp child process.
func (c *CuaClient) Close() error {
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

type tailBuffer struct {
	mu  sync.Mutex
	buf []byte
}

func (b *tailBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.buf = append(b.buf, p...)
	if len(b.buf) > maxStderrTailBytes {
		b.buf = append([]byte(nil), b.buf[len(b.buf)-maxStderrTailBytes:]...)
	}
	return len(p), nil
}

func (b *tailBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return string(b.buf)
}
