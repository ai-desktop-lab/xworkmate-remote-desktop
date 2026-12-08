package desktop

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestMain(m *testing.M) {
	if os.Getenv("GO_WANT_CUA_HELPER") == "1" {
		os.Exit(runFakeCuaMCPServer())
	}
	if os.Getenv("GO_WANT_BROWSER_HELPER") == "1" {
		os.Exit(runFakeBrowserMCPServer())
	}
	os.Exit(m.Run())
}

// TestHelperProcess documents the fake stdio MCP helper entrypoint handled in TestMain.
func TestHelperProcess(t *testing.T) {
	if os.Getenv("GO_WANT_CUA_HELPER") != "1" {
		return
	}
}

func runFakeCuaMCPServer() int {
	if len(os.Args) < 2 || os.Args[1] != "mcp" {
		fmt.Fprintf(os.Stderr, "expected 'mcp' subcommand, got %v\n", os.Args)
		return 2
	}
	for _, arg := range os.Args {
		if arg == "--permission-mode" || arg == "--dangerously-bypass-approvals" {
			fmt.Fprintf(os.Stderr, "forbidden CLI flag on mcp: %s\n", arg)
			return 2
		}
	}

	reader := bufio.NewReaderSize(os.Stdin, 64*1024)
	var writeMu sync.Mutex
	writeJSONLine := func(v any) {
		data, err := json.Marshal(v)
		if err != nil {
			return
		}
		writeMu.Lock()
		defer writeMu.Unlock()
		_, _ = os.Stdout.Write(append(data, '\n'))
	}

	var stateMu sync.Mutex
	initialized := false
	var wg sync.WaitGroup

	for {
		line, err := reader.ReadBytes('\n')
		trimmed := strings.TrimSpace(string(line))
		if trimmed != "" {
			var req struct {
				JSONRPC string          `json:"jsonrpc"`
				ID      json.RawMessage `json:"id,omitempty"`
				Method  string          `json:"method"`
				Params  json.RawMessage `json:"params,omitempty"`
			}
			if uErr := json.Unmarshal([]byte(trimmed), &req); uErr == nil {
				switch req.Method {
				case "initialize":
					writeJSONLine(map[string]any{
						"jsonrpc": "2.0",
						"id":      req.ID,
						"result": map[string]any{
							"protocolVersion": mcpProtocolVersion,
							"capabilities":    map[string]any{"tools": map[string]any{}},
							"serverInfo": map[string]any{
								"name":    "fake-cua-driver",
								"version": "0.73.1-test",
							},
						},
					})

				case "notifications/initialized":
					stateMu.Lock()
					initialized = true
					stateMu.Unlock()

				case "tools/list":
					stateMu.Lock()
					isInit := initialized
					stateMu.Unlock()
					if !isInit {
						writeJSONLine(map[string]any{
							"jsonrpc": "2.0",
							"id":      req.ID,
							"error":   map[string]any{"code": -32002, "message": "not initialized"},
						})
						continue
					}
					toolNames := []string{
						"check_permissions", "get_window_state", "get_desktop_state",
						"run_steps", "run_script", "verify_state",
						"click", "double_click", "right_click", "type_text",
						"set_value", "invoke_menu", "hotkey", "press_key",
						"scroll", "drag", "echo", "slow",
					}
					tools := make([]map[string]any, 0, len(toolNames))
					for _, name := range toolNames {
						tools = append(tools, map[string]any{
							"name":        name,
							"description": "fake tool " + name,
							"inputSchema": map[string]any{"type": "object"},
						})
					}
					writeJSONLine(map[string]any{
						"jsonrpc": "2.0",
						"id":      req.ID,
						"result":  map[string]any{"tools": tools},
					})

				case "tools/call":
					stateMu.Lock()
					isInit := initialized
					stateMu.Unlock()
					if !isInit {
						writeJSONLine(map[string]any{
							"jsonrpc": "2.0",
							"id":      req.ID,
							"error":   map[string]any{"code": -32002, "message": "not initialized"},
						})
						continue
					}

					var callParams struct {
						Name      string         `json:"name"`
						Arguments map[string]any `json:"arguments"`
					}
					_ = json.Unmarshal(req.Params, &callParams)

					wg.Add(1)
					go func(id json.RawMessage, name string, args map[string]any) {
						defer wg.Done()
						switch name {
						case "crash":
							os.Exit(42)
						case "slow":
							delayMs := 200
							if v, ok := args["delay_ms"].(float64); ok && v > 0 {
								delayMs = int(v)
							}
							time.Sleep(time.Duration(delayMs) * time.Millisecond)
							writeJSONLine(map[string]any{
								"jsonrpc": "2.0",
								"id":      id,
								"result": map[string]any{
									"content":           []map[string]any{{"type": "text", "text": "slow done"}},
									"structuredContent": map[string]any{"delay_ms": delayMs, "tag": args["tag"]},
								},
							})
						case "rpc_error":
							writeJSONLine(map[string]any{
								"jsonrpc": "2.0",
								"id":      id,
								"error":   map[string]any{"code": -32000, "message": "simulated rpc error"},
							})
						case "tool_error":
							writeJSONLine(map[string]any{
								"jsonrpc": "2.0",
								"id":      id,
								"result": map[string]any{
									"content": []map[string]any{{"type": "text", "text": "simulated tool failure"}},
									"isError": true,
								},
							})
						case "check_permissions":
							writeJSONLine(map[string]any{
								"jsonrpc": "2.0",
								"id":      id,
								"result": map[string]any{
									"content": []map[string]any{{"type": "text", "text": "permissions ok"}},
									"structuredContent": map[string]any{
										"accessibility":    true,
										"screen_recording": true,
									},
								},
							})
						default:
							writeJSONLine(map[string]any{
								"jsonrpc": "2.0",
								"id":      id,
								"result": map[string]any{
									"content": []map[string]any{{"type": "text", "text": "ok:" + name}},
									"structuredContent": map[string]any{
										"tool":      name,
										"arguments": args,
										"pid":       os.Getpid(),
										"args":      os.Args[1:],
										"display":   os.Getenv("DISPLAY"),
										"perm_mode": os.Getenv("CUA_DRIVER_PERMISSION_MODE"),
									},
								},
							})
						}
					}(req.ID, callParams.Name, callParams.Arguments)
				}
			}
		}
		if err != nil {
			if err == io.EOF {
				break
			}
			return 1
		}
	}

	wg.Wait()
	return 0
}

func newFakeCuaConfig(allowScript bool) CuaConfig {
	return CuaConfig{
		Mode:           CuaModeOn,
		BinaryPath:     os.Args[0],
		Display:        ":42",
		PermissionMode: "standard",
		AllowScript:    allowScript,
		Timeout:        5 * time.Second,
	}
}

func TestCuaClientModes(t *testing.T) {
	t.Run("off mode disables without probing", func(t *testing.T) {
		client, err := NewCuaClient(CuaConfig{
			Mode:       CuaModeOff,
			BinaryPath: "/nonexistent/cua-driver-should-not-probe",
		})
		if err != nil {
			t.Fatalf("expected nil error in off mode, got %v", err)
		}
		defer client.Close()

		if client.Available() {
			t.Fatal("expected Available() false in off mode")
		}
		caps := client.Capabilities()
		if caps.Available || caps.Mode != "off" || !caps.MCPJSONRPC {
			t.Fatalf("unexpected capabilities in off mode: %+v", caps)
		}
		status := client.Status(context.Background())
		if status.Available || status.Mode != "off" {
			t.Fatalf("unexpected status in off mode: %+v", status)
		}
		if _, err := client.CallTool(context.Background(), "list_windows", nil); !errors.Is(err, ErrCuaUnavailable) {
			t.Fatalf("expected ErrCuaUnavailable, got %v", err)
		}
	})

	t.Run("auto mode gracefully degrades when binary missing", func(t *testing.T) {
		missing := filepath.Join(t.TempDir(), "missing-cua-driver")
		client, err := NewCuaClient(CuaConfig{
			Mode:       CuaModeAuto,
			BinaryPath: missing,
		})
		if err != nil {
			t.Fatalf("expected nil error in auto mode, got %v", err)
		}
		defer client.Close()

		if client.Available() {
			t.Fatal("expected Available() false when binary missing")
		}
		if _, err := client.ListTools(context.Background()); !errors.Is(err, ErrCuaUnavailable) {
			t.Fatalf("expected ErrCuaUnavailable, got %v", err)
		}
	})

	t.Run("on mode returns error when binary missing", func(t *testing.T) {
		missing := filepath.Join(t.TempDir(), "missing-cua-driver")
		_, err := NewCuaClient(CuaConfig{
			Mode:       CuaModeOn,
			BinaryPath: missing,
		})
		if !errors.Is(err, ErrCuaUnavailable) {
			t.Fatalf("expected ErrCuaUnavailable in on mode, got %v", err)
		}
	})

	t.Run("invalid mode rejected", func(t *testing.T) {
		if _, err := NewCuaClient(CuaConfig{Mode: CuaMode("bogus")}); err == nil {
			t.Fatal("expected error for invalid mode")
		}
	})
}

func TestCuaCommandSpecSecurityAndEnv(t *testing.T) {
	t.Setenv("CUA_DRIVER_DANGEROUSLY_BYPASS_APPROVALS", "1")
	args, env := buildCuaCommandSpec(CuaConfig{
		SocketPath:         "/tmp/cua-test.sock",
		PermissionMode:     "bounded",
		CapabilityManifest: "/etc/cua/manifest.yaml",
		ApproveManifest:    true,
		AllowScript:        false,
	}, ":99")

	if !slices.Equal(args, []string{"mcp", "--socket", "/tmp/cua-test.sock"}) {
		t.Fatalf("unexpected args: %v", args)
	}
	for _, arg := range args {
		if strings.Contains(arg, "dangerously-bypass-approvals") {
			t.Fatalf("forbidden bypass flag in args: %v", args)
		}
	}
	for _, e := range env {
		if strings.HasPrefix(e, "CUA_DRIVER_DANGEROUSLY_BYPASS_APPROVALS=") {
			t.Fatalf("forbidden bypass env var in env: %s", e)
		}
	}
	wantEnv := []string{
		"DISPLAY=:99",
		"CUA_DRIVER_PERMISSION_MODE=bounded",
		"CUA_DRIVER_CAPABILITY_MANIFEST_FILE=/etc/cua/manifest.yaml",
		"CUA_DRIVER_CAPABILITY_MANIFEST_APPROVED=1",
		"CUA_DRIVER_DISABLE_RUN_SCRIPT=1",
	}
	for _, want := range wantEnv {
		if !slices.Contains(env, want) {
			t.Fatalf("expected env to contain %q, got %v", want, env)
		}
	}
}

func TestCuaClientHandshakeToolsStatusAndClose(t *testing.T) {
	t.Setenv("GO_WANT_CUA_HELPER", "1")

	client, err := NewCuaClient(newFakeCuaConfig(true))
	if err != nil {
		t.Fatalf("NewCuaClient failed: %v", err)
	}

	if !client.Available() {
		t.Fatal("expected client to be available after handshake")
	}
	caps := client.Capabilities()
	if !caps.Available || caps.Version != "0.73.1-test" || !caps.AccessibilityTree || !caps.ElementTokens || !caps.BatchSteps || !caps.ScriptSandbox || !caps.BackgroundControl || !caps.MCPJSONRPC {
		t.Fatalf("unexpected capabilities: %+v", caps)
	}

	tools, err := client.ListTools(context.Background())
	if err != nil {
		t.Fatalf("ListTools failed: %v", err)
	}
	var names []string
	for _, tool := range tools {
		names = append(names, tool.Name)
	}
	if !slices.Contains(names, "run_script") || !slices.Contains(names, "get_window_state") {
		t.Fatalf("expected run_script and get_window_state in tools, got %v", names)
	}

	status := client.Status(context.Background())
	if !status.Available || status.ToolCount != len(tools) || status.Version != "0.73.1-test" || status.Transport != "stdio" {
		t.Fatalf("unexpected status: %+v", status)
	}
	if status.Permissions == nil {
		t.Fatal("expected status.Permissions to be populated from check_permissions")
	}

	res, err := client.CallTool(context.Background(), "echo", map[string]any{"hello": "world"})
	if err != nil {
		t.Fatalf("CallTool echo failed: %v", err)
	}
	sc, ok := res.StructuredContent.(map[string]any)
	if !ok {
		t.Fatalf("expected structuredContent map, got %T", res.StructuredContent)
	}
	if sc["display"] != ":42" || sc["perm_mode"] != "standard" {
		t.Fatalf("unexpected child env echo: %+v", sc)
	}

	if err := client.Close(); err != nil {
		t.Fatalf("Close failed: %v", err)
	}
	if err := client.Close(); err != nil {
		t.Fatalf("second Close failed: %v", err)
	}
	if client.Available() {
		t.Fatal("expected Available() false after Close")
	}
	if _, err := client.CallTool(context.Background(), "echo", nil); !errors.Is(err, ErrCuaUnavailable) {
		t.Fatalf("expected ErrCuaUnavailable after Close, got %v", err)
	}
}

func TestCuaClientConcurrentCallsAndOutOfOrderResponses(t *testing.T) {
	t.Setenv("GO_WANT_CUA_HELPER", "1")

	client, err := NewCuaClient(newFakeCuaConfig(true))
	if err != nil {
		t.Fatalf("NewCuaClient failed: %v", err)
	}
	defer client.Close()

	const n = 16
	var wg sync.WaitGroup
	errs := make(chan error, n)

	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			var res *CuaCallResult
			var callErr error
			if idx%2 == 0 {
				res, callErr = client.CallTool(context.Background(), "slow", map[string]any{
					"delay_ms": 60 - (idx%4)*10,
					"tag":      idx,
				})
				if callErr == nil {
					sc, _ := res.StructuredContent.(map[string]any)
					if int(sc["tag"].(float64)) != idx {
						errs <- fmt.Errorf("mismatched tag: got %v want %d", sc["tag"], idx)
						return
					}
				}
			} else {
				res, callErr = client.CallTool(context.Background(), "echo", map[string]any{"idx": idx})
				if callErr == nil {
					sc, _ := res.StructuredContent.(map[string]any)
					argsMap, _ := sc["arguments"].(map[string]any)
					if int(argsMap["idx"].(float64)) != idx {
						errs <- fmt.Errorf("mismatched echo idx: got %v want %d", argsMap["idx"], idx)
						return
					}
				}
			}
			if callErr != nil {
				errs <- callErr
			}
		}(i)
	}
	wg.Wait()
	close(errs)

	for err := range errs {
		t.Fatalf("concurrent call failed: %v", err)
	}
}

func TestCuaClientTimeoutAndErrors(t *testing.T) {
	t.Setenv("GO_WANT_CUA_HELPER", "1")

	cfg := newFakeCuaConfig(false)
	cfg.Timeout = 2 * time.Second
	client, err := NewCuaClient(cfg)
	if err != nil {
		t.Fatalf("NewCuaClient failed: %v", err)
	}
	defer client.Close()

	// AllowScript=false filters run_script from ListTools and rejects RunScript/CallTool.
	tools, err := client.ListTools(context.Background())
	if err != nil {
		t.Fatalf("ListTools failed: %v", err)
	}
	for _, tool := range tools {
		if tool.Name == "run_script" {
			t.Fatal("expected run_script to be filtered when AllowScript=false")
		}
	}
	if _, err := client.RunScript(context.Background(), map[string]any{"script": "return 1;"}); !errors.Is(err, ErrCuaScriptDisabled) {
		t.Fatalf("expected ErrCuaScriptDisabled from RunScript, got %v", err)
	}
	if _, err := client.CallTool(context.Background(), "run_script", map[string]any{"script": "return 1;"}); !errors.Is(err, ErrCuaScriptDisabled) {
		t.Fatalf("expected ErrCuaScriptDisabled from CallTool, got %v", err)
	}

	// Context timeout cancellation.
	timeoutCtx, cancel := context.WithTimeout(context.Background(), 40*time.Millisecond)
	defer cancel()
	_, err = client.CallTool(timeoutCtx, "slow", map[string]any{"delay_ms": 500})
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected DeadlineExceeded, got %v", err)
	}

	// JSON-RPC error vs MCP tool isError.
	if _, err := client.CallTool(context.Background(), "rpc_error", nil); err == nil || !strings.Contains(err.Error(), "simulated rpc error") {
		t.Fatalf("expected rpc error, got %v", err)
	}
	toolRes, err := client.CallTool(context.Background(), "tool_error", nil)
	if err != nil {
		t.Fatalf("expected nil Go error for MCP isError result, got %v", err)
	}
	if !toolRes.IsError {
		t.Fatal("expected IsError=true")
	}
}

func TestCuaClientCrashReconnect(t *testing.T) {
	t.Setenv("GO_WANT_CUA_HELPER", "1")

	client, err := NewCuaClient(newFakeCuaConfig(true))
	if err != nil {
		t.Fatalf("NewCuaClient failed: %v", err)
	}
	defer client.Close()

	firstRes, err := client.CallTool(context.Background(), "echo", map[string]any{"step": 1})
	if err != nil {
		t.Fatalf("initial echo failed: %v", err)
	}
	firstPID := firstRes.StructuredContent.(map[string]any)["pid"]

	// Trigger simulated crash in child process.
	if _, err := client.CallTool(context.Background(), "crash", nil); err == nil {
		t.Fatal("expected error when child crashes")
	}

	// Next call must lazily respawn the child process and succeed with a new PID.
	secondRes, err := client.CallTool(context.Background(), "echo", map[string]any{"step": 2})
	if err != nil {
		t.Fatalf("expected lazy reconnect to succeed, got %v", err)
	}
	secondPID := secondRes.StructuredContent.(map[string]any)["pid"]
	if firstPID == secondPID {
		t.Fatalf("expected new child PID after crash reconnect, got same pid %v", secondPID)
	}
	if !client.Available() {
		t.Fatal("expected Available() true after lazy reconnect")
	}
}

func TestCuaClientObserveStepsScriptVerify(t *testing.T) {
	t.Setenv("GO_WANT_CUA_HELPER", "1")

	client, err := NewCuaClient(newFakeCuaConfig(true))
	if err != nil {
		t.Fatalf("NewCuaClient failed: %v", err)
	}
	defer client.Close()

	// Observe desktop -> get_desktop_state without "target" key.
	deskReq := map[string]any{"target": "desktop", "max_image_dimension": 1280}
	deskRes, err := client.Observe(context.Background(), deskReq)
	if err != nil {
		t.Fatalf("Observe desktop failed: %v", err)
	}
	if deskReq["target"] != "desktop" {
		t.Fatal("Observe must not mutate caller map")
	}
	deskSC := deskRes.StructuredContent.(map[string]any)
	if deskSC["tool"] != "get_desktop_state" {
		t.Fatalf("expected get_desktop_state, got %v", deskSC["tool"])
	}
	if _, hasTarget := deskSC["arguments"].(map[string]any)["target"]; hasTarget {
		t.Fatal("expected target key to be stripped before forwarding to get_desktop_state")
	}

	// Observe window -> get_window_state.
	winRes, err := client.Observe(context.Background(), map[string]any{"pid": 123, "window_id": 456, "query": "Save"})
	if err != nil {
		t.Fatalf("Observe window failed: %v", err)
	}
	if winRes.StructuredContent.(map[string]any)["tool"] != "get_window_state" {
		t.Fatalf("expected get_window_state, got %v", winRes.StructuredContent)
	}

	// RunSteps -> run_steps.
	stepsRes, err := client.RunSteps(context.Background(), map[string]any{"steps": []any{}})
	if err != nil {
		t.Fatalf("RunSteps failed: %v", err)
	}
	if stepsRes.StructuredContent.(map[string]any)["tool"] != "run_steps" {
		t.Fatalf("expected run_steps, got %v", stepsRes.StructuredContent)
	}

	// RunScript -> run_script.
	scriptRes, err := client.RunScript(context.Background(), map[string]any{"script": "return 42;"})
	if err != nil {
		t.Fatalf("RunScript failed: %v", err)
	}
	if scriptRes.StructuredContent.(map[string]any)["tool"] != "run_script" {
		t.Fatalf("expected run_script, got %v", scriptRes.StructuredContent)
	}

	// VerifyState -> verify_state.
	verifyRes, err := client.VerifyState(context.Background(), map[string]any{"expect": []any{}})
	if err != nil {
		t.Fatalf("VerifyState failed: %v", err)
	}
	if verifyRes.StructuredContent.(map[string]any)["tool"] != "verify_state" {
		t.Fatalf("expected verify_state, got %v", verifyRes.StructuredContent)
	}
}

func TestWantsCuaAndExecuteSemanticAction(t *testing.T) {
	t.Setenv("GO_WANT_CUA_HELPER", "1")

	x100, y200 := 100.0, 200.0
	x300, y400 := 300.0, 400.0

	if (AgentAction{Action: "click", X: &x100, Y: &y200}).WantsCua() {
		t.Fatal("plain pixel click should not want cua")
	}
	if (AgentAction{Action: "click", ElementToken: "s00000001:5", Backend: "legacy"}).WantsCua() {
		t.Fatal("backend=legacy must override semantic fields")
	}
	if !(AgentAction{Action: "click", X: &x100, Y: &y200, Backend: "cua"}).WantsCua() {
		t.Fatal("backend=cua must route to cua")
	}
	for _, act := range []AgentAction{
		{Action: "click", ElementToken: "s00000001:5"},
		{Action: "invoke_menu", MenuPath: []string{"File", "Save"}},
		{Action: "click", PID: 123},
		{Action: "click", WindowID: "456"},
		{Action: "click", DeliveryMode: "background"},
		{Action: "click", Session: "sess-1"},
		{Action: "set_value", Text: "abc"},
	} {
		if !act.WantsCua() {
			t.Fatalf("expected WantsCua() true for %+v", act)
		}
	}

	client, err := NewCuaClient(newFakeCuaConfig(true))
	if err != nil {
		t.Fatalf("NewCuaClient failed: %v", err)
	}
	defer client.Close()

	cases := []struct {
		name     string
		action   AgentAction
		wantTool string
	}{
		{
			name:     "click element_token",
			action:   AgentAction{Action: "click", ElementToken: "s00000001:3", DeliveryMode: "background", Session: "s1"},
			wantTool: "click",
		},
		{
			name:     "double_click",
			action:   AgentAction{Type: "double_click", ElementToken: "s00000001:4"},
			wantTool: "double_click",
		},
		{
			name:     "right_click",
			action:   AgentAction{Action: "right_click", PID: 42, WindowID: "0x10"},
			wantTool: "right_click",
		},
		{
			name:     "type_text",
			action:   AgentAction{Action: "type", ElementToken: "s00000001:7", Text: "hello"},
			wantTool: "type_text",
		},
		{
			name:     "set_value",
			action:   AgentAction{Action: "set_value", ElementToken: "s00000001:8", Text: "updated"},
			wantTool: "set_value",
		},
		{
			name:     "invoke_menu",
			action:   AgentAction{Action: "invoke_menu", PID: 42, WindowID: "99", MenuPath: []string{"File", "Save As..."}},
			wantTool: "invoke_menu",
		},
		{
			name:     "hotkey",
			action:   AgentAction{Action: "hotkey", Keys: []string{"cmd", "s"}, PID: 42},
			wantTool: "hotkey",
		},
		{
			name:     "press_key",
			action:   AgentAction{Action: "key", Key: "Return", ElementToken: "s00000001:9"},
			wantTool: "press_key",
		},
		{
			name:     "scroll",
			action:   AgentAction{Action: "scroll", Direction: "down", Amount: 5, PID: 42},
			wantTool: "scroll",
		},
		{
			name:     "drag",
			action:   AgentAction{Action: "drag", FromX: &x100, FromY: &y200, ToX: &x300, ToY: &y400, PID: 42, WindowID: "99"},
			wantTool: "drag",
		},
	}

	for _, tc := range cases {
		res, actErr := client.ExecuteSemanticAction(context.Background(), tc.action)
		if actErr != nil {
			t.Fatalf("%s failed: %v", tc.name, actErr)
		}
		if !res.Success || res.Action != tc.wantTool {
			t.Fatalf("%s: got %+v, want tool %q", tc.name, res, tc.wantTool)
		}
	}
}
