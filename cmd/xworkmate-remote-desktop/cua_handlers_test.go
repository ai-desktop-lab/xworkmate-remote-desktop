package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ai-workspace-lab/xworkmate-remote-desktop/server/desktop"
)

type recordedToolCall struct {
	Name string
	Args map[string]any
}

type mockSemanticDriver struct {
	mu          sync.Mutex
	available   bool
	mode        string
	version     string
	allowScript bool
	tools       []desktop.CuaTool

	calls           []recordedToolCall
	semanticActions []desktop.AgentAction
	callErr         error
	semanticErr     error
	closed          bool
}

func newMockSemanticDriver() *mockSemanticDriver {
	return &mockSemanticDriver{
		available:   true,
		mode:        "auto",
		version:     "0.73.1-mock",
		allowScript: true,
		tools: []desktop.CuaTool{
			{Name: "check_permissions", Description: "Check permissions", InputSchema: map[string]any{"type": "object"}},
			{Name: "list_windows", Description: "List windows", InputSchema: map[string]any{"type": "object"}},
			{Name: "get_window_state", Description: "Get window state", InputSchema: map[string]any{"type": "object"}},
			{Name: "get_desktop_state", Description: "Get desktop state", InputSchema: map[string]any{"type": "object"}},
			{Name: "run_steps", Description: "Run steps", InputSchema: map[string]any{"type": "object"}},
			{Name: "run_script", Description: "Run script", InputSchema: map[string]any{"type": "object"}},
			{Name: "verify_state", Description: "Verify state", InputSchema: map[string]any{"type": "object"}},
		},
	}
}

func (m *mockSemanticDriver) Available() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.available && !m.closed
}

func (m *mockSemanticDriver) Status(ctx context.Context) desktop.CuaStatus {
	m.mu.Lock()
	defer m.mu.Unlock()
	if !m.available || m.closed {
		return desktop.CuaStatus{
			Available:   false,
			Mode:        m.mode,
			AllowScript: m.allowScript,
			Error:       desktop.ErrCuaUnavailable.Error(),
		}
	}
	count := len(m.tools)
	if !m.allowScript {
		count = 0
		for _, t := range m.tools {
			if t.Name != "run_script" {
				count++
			}
		}
	}
	return desktop.CuaStatus{
		Available:      true,
		Mode:           m.mode,
		BinaryPath:     "/usr/local/bin/cua-driver",
		Version:        m.version,
		Transport:      "stdio",
		PermissionMode: "standard",
		AllowScript:    m.allowScript,
		ToolCount:      count,
		Permissions: map[string]any{
			"accessibility":    true,
			"screen_recording": true,
		},
	}
}

func (m *mockSemanticDriver) Capabilities() desktop.CuaDriverCapabilities {
	m.mu.Lock()
	defer m.mu.Unlock()
	avail := m.available && !m.closed
	return desktop.CuaDriverCapabilities{
		Available:         avail,
		Mode:              m.mode,
		Version:           m.version,
		AccessibilityTree: avail,
		ElementTokens:     avail,
		BatchSteps:        avail,
		ScriptSandbox:     avail && m.allowScript,
		BackgroundControl: avail,
		MCPJSONRPC:        true,
	}
}

func (m *mockSemanticDriver) ListTools(ctx context.Context) ([]desktop.CuaTool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if !m.available || m.closed {
		return nil, desktop.ErrCuaUnavailable
	}
	var out []desktop.CuaTool
	for _, t := range m.tools {
		if t.Name == "run_script" && !m.allowScript {
			continue
		}
		out = append(out, t)
	}
	return out, nil
}

func (m *mockSemanticDriver) CallTool(ctx context.Context, name string, args map[string]any) (*desktop.CuaCallResult, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if !m.available || m.closed {
		return nil, desktop.ErrCuaUnavailable
	}
	if name == "run_script" && !m.allowScript {
		return nil, desktop.ErrCuaScriptDisabled
	}
	if m.callErr != nil {
		return nil, m.callErr
	}
	m.calls = append(m.calls, recordedToolCall{Name: name, Args: args})
	return &desktop.CuaCallResult{
		Content: []map[string]any{
			{"type": "text", "text": "mock:" + name},
		},
		StructuredContent: map[string]any{
			"tool":      name,
			"arguments": args,
		},
		Raw: json.RawMessage(`{"should_not_leak_in_http_body":true}`),
	}, nil
}

func (m *mockSemanticDriver) Observe(ctx context.Context, req map[string]any) (*desktop.CuaCallResult, error) {
	tool := "get_window_state"
	if target, _ := req["target"].(string); strings.EqualFold(target, "desktop") {
		tool = "get_desktop_state"
	}
	return m.CallTool(ctx, tool, req)
}

func (m *mockSemanticDriver) RunSteps(ctx context.Context, req map[string]any) (*desktop.CuaCallResult, error) {
	return m.CallTool(ctx, "run_steps", req)
}

func (m *mockSemanticDriver) RunScript(ctx context.Context, req map[string]any) (*desktop.CuaCallResult, error) {
	m.mu.Lock()
	allowScript := m.allowScript
	avail := m.available && !m.closed
	m.mu.Unlock()
	if !avail {
		return nil, desktop.ErrCuaUnavailable
	}
	if !allowScript {
		return nil, desktop.ErrCuaScriptDisabled
	}
	return m.CallTool(ctx, "run_script", req)
}

func (m *mockSemanticDriver) VerifyState(ctx context.Context, req map[string]any) (*desktop.CuaCallResult, error) {
	return m.CallTool(ctx, "verify_state", req)
}

func (m *mockSemanticDriver) ExecuteSemanticAction(ctx context.Context, action desktop.AgentAction) (*desktop.ActionResult, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if !m.available || m.closed {
		return nil, desktop.ErrCuaUnavailable
	}
	if m.semanticErr != nil {
		return nil, m.semanticErr
	}
	m.semanticActions = append(m.semanticActions, action)
	actName := action.Type
	if actName == "" {
		actName = action.Action
	}
	if actName == "" && len(action.MenuPath) > 0 {
		actName = "invoke_menu"
	}
	return &desktop.ActionResult{
		Success:    true,
		Action:     actName,
		Message:    "mock semantic action executed",
		DurationMs: 3,
	}, nil
}

func (m *mockSemanticDriver) Close() error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.closed = true
	return nil
}

func newMockCuaServer(driver desktop.SemanticDriver, allowScript bool) (*Server, http.Handler) {
	srv := NewServer(Config{
		Token:          "cua-test-token",
		CuaMode:        "off",
		CuaAllowScript: allowScript,
	})
	srv.cuaClient = driver
	return srv, srv.setupRoutes()
}

func TestParseCuaFlagsAndEnv(t *testing.T) {
	// Defaults
	cfg, _, err := parseFlagsAndEnv([]string{})
	if err != nil {
		t.Fatalf("default parseFlagsAndEnv failed: %v", err)
	}
	if cfg.CuaMode != "auto" {
		t.Errorf("expected default CuaMode=auto, got %q", cfg.CuaMode)
	}
	if cfg.CuaPermissionMode != "standard" {
		t.Errorf("expected default CuaPermissionMode=standard, got %q", cfg.CuaPermissionMode)
	}
	if !cfg.CuaAllowScript {
		t.Error("expected default CuaAllowScript=true")
	}
	if cfg.CuaTimeout != 30*time.Second {
		t.Errorf("expected default CuaTimeout=30s, got %v", cfg.CuaTimeout)
	}

	// Environment variables + CLI flag precedence
	t.Setenv("XRD_CUA_MODE", "on")
	t.Setenv("XRD_CUA_BIN", "/env/cua-driver")
	t.Setenv("XRD_CUA_SOCKET", "/tmp/env.sock")
	t.Setenv("XRD_CUA_PERMISSION_MODE", "bounded")
	t.Setenv("XRD_CUA_CAPABILITY_MANIFEST", "/etc/cua/manifest.json")
	t.Setenv("XRD_CUA_APPROVE_CAPABILITY_MANIFEST", "true")
	t.Setenv("XRD_CUA_ALLOW_SCRIPT", "false")
	t.Setenv("XRD_CUA_TIMEOUT", "45s")

	cfg, _, err = parseFlagsAndEnv([]string{"--cua-mode=off", "--cua-bin=/cli/cua-driver", "--cua-timeout=12s"})
	if err != nil {
		t.Fatalf("env+cli parseFlagsAndEnv failed: %v", err)
	}
	if cfg.CuaMode != "off" {
		t.Errorf("expected CLI flag override CuaMode=off, got %q", cfg.CuaMode)
	}
	if cfg.CuaBin != "/cli/cua-driver" {
		t.Errorf("expected CLI flag override CuaBin=/cli/cua-driver, got %q", cfg.CuaBin)
	}
	if cfg.CuaSocket != "/tmp/env.sock" {
		t.Errorf("expected env CuaSocket=/tmp/env.sock, got %q", cfg.CuaSocket)
	}
	if cfg.CuaPermissionMode != "bounded" || cfg.CuaCapabilityManifest != "/etc/cua/manifest.json" || !cfg.CuaApproveManifest {
		t.Errorf("unexpected bounded env config: %+v", cfg)
	}
	if cfg.CuaAllowScript {
		t.Error("expected XRD_CUA_ALLOW_SCRIPT=false to set CuaAllowScript=false")
	}
	if cfg.CuaTimeout != 12*time.Second {
		t.Errorf("expected CLI timeout 12s, got %v", cfg.CuaTimeout)
	}

	// Validation errors
	if _, _, err := parseFlagsAndEnv([]string{"--cua-mode=bogus"}); err == nil {
		t.Fatal("expected error for invalid --cua-mode")
	}
	if _, _, err := parseFlagsAndEnv([]string{"--cua-permission-mode=invalid"}); err == nil {
		t.Fatal("expected error for invalid --cua-permission-mode")
	}
	if _, _, err := parseFlagsAndEnv([]string{"--cua-permission-mode=bounded", "--cua-capability-manifest="}); err == nil {
		t.Fatal("expected error when bounded mode omits capability manifest")
	}
}

func TestNewServerCuaModeOnError(t *testing.T) {
	srv := NewServer(Config{
		Token:   "tok",
		CuaMode: "on",
		CuaBin:  "/nonexistent/path/to/cua-driver",
	})
	defer srv.Close()

	if srv.cuaInitErr == nil {
		t.Fatal("expected cuaInitErr when CuaMode=on and binary is missing")
	}
	if srv.cuaClient != nil {
		t.Fatal("expected nil cuaClient interface when initialization failed")
	}
}

func TestCuaAndMCPRoutesRequireBearerAndRejectCookieOnly(t *testing.T) {
	mock := newMockSemanticDriver()
	srv, mux := newMockCuaServer(mock, true)
	defer srv.Close()

	cases := []struct {
		method string
		path   string
		body   string
	}{
		{http.MethodGet, "/api/desktop/cua/status", ""},
		{http.MethodGet, "/api/v1/desktop/cua/status", ""},
		{http.MethodGet, "/api/desktop/cua/tools", ""},
		{http.MethodGet, "/api/v1/desktop/cua/tools", ""},
		{http.MethodPost, "/api/desktop/cua/observe", `{}`},
		{http.MethodPost, "/api/v1/desktop/cua/observe", `{}`},
		{http.MethodPost, "/api/desktop/cua/steps", `{"steps":[{"tool":"click","args":{}}]}`},
		{http.MethodPost, "/api/v1/desktop/cua/steps", `{"steps":[{"tool":"click","args":{}}]}`},
		{http.MethodPost, "/api/desktop/cua/script", `{"script":"return 1;"}`},
		{http.MethodPost, "/api/v1/desktop/cua/script", `{"script":"return 1;"}`},
		{http.MethodPost, "/api/desktop/cua/verify", `{"expect":[{"kind":"window"}]}`},
		{http.MethodPost, "/api/v1/desktop/cua/verify", `{"expect":[{"kind":"window"}]}`},
		{http.MethodPost, "/api/desktop/cua/call", `{"tool":"list_windows","arguments":{}}`},
		{http.MethodPost, "/api/v1/desktop/cua/call", `{"tool":"list_windows","arguments":{}}`},
		{http.MethodPost, "/api/desktop/mcp", `{"jsonrpc":"2.0","id":1,"method":"ping"}`},
		{http.MethodPost, "/api/v1/desktop/mcp", `{"jsonrpc":"2.0","id":1,"method":"ping"}`},
	}

	for _, tc := range cases {
		// 1. No auth -> 401
		req := httptest.NewRequest(tc.method, tc.path, strings.NewReader(tc.body))
		rr := httptest.NewRecorder()
		mux.ServeHTTP(rr, req)
		if rr.Code != http.StatusUnauthorized {
			t.Errorf("%s %s without auth: expected 401, got %d", tc.method, tc.path, rr.Code)
		}

		// 2. Cookie-only -> 401
		req = httptest.NewRequest(tc.method, tc.path, strings.NewReader(tc.body))
		req.AddCookie(&http.Cookie{Name: sessionCookieName, Value: "cua-test-token"})
		rr = httptest.NewRecorder()
		mux.ServeHTTP(rr, req)
		if rr.Code != http.StatusUnauthorized {
			t.Errorf("%s %s cookie-only: expected 401, got %d", tc.method, tc.path, rr.Code)
		}

		// 3. Bearer -> 200
		req = httptest.NewRequest(tc.method, tc.path, strings.NewReader(tc.body))
		req.Header.Set("Authorization", "Bearer cua-test-token")
		rr = httptest.NewRecorder()
		mux.ServeHTTP(rr, req)
		if rr.Code != http.StatusOK {
			t.Errorf("%s %s Bearer: expected 200, got %d (%s)", tc.method, tc.path, rr.Code, rr.Body.String())
		}
	}
}

func TestCuaRestEndpoints(t *testing.T) {
	mock := newMockSemanticDriver()
	srv, mux := newMockCuaServer(mock, true)
	defer srv.Close()

	doReq := func(method, path, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer cua-test-token")
		rr := httptest.NewRecorder()
		mux.ServeHTTP(rr, req)
		return rr
	}

	// Status 200
	rr := doReq(http.MethodGet, "/api/v1/desktop/cua/status", "")
	if rr.Code != http.StatusOK {
		t.Fatalf("status expected 200, got %d: %s", rr.Code, rr.Body.String())
	}
	var st desktop.CuaStatus
	if err := json.Unmarshal(rr.Body.Bytes(), &st); err != nil {
		t.Fatalf("decode status: %v", err)
	}
	if !st.Available || st.ToolCount != 7 || st.Version != "0.73.1-mock" {
		t.Fatalf("unexpected status: %+v", st)
	}

	// Wrong HTTP method -> 405
	if rr := doReq(http.MethodPost, "/api/v1/desktop/cua/status", "{}"); rr.Code != http.StatusMethodNotAllowed {
		t.Errorf("POST /cua/status expected 405, got %d", rr.Code)
	}
	if rr := doReq(http.MethodGet, "/api/v1/desktop/cua/observe", ""); rr.Code != http.StatusMethodNotAllowed {
		t.Errorf("GET /cua/observe expected 405, got %d", rr.Code)
	}

	// Tools list
	rr = doReq(http.MethodGet, "/api/v1/desktop/cua/tools", "")
	if rr.Code != http.StatusOK {
		t.Fatalf("tools expected 200, got %d", rr.Code)
	}
	var toolsResp struct {
		Tools []desktop.CuaTool `json:"tools"`
		Count int               `json:"count"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &toolsResp); err != nil || toolsResp.Count != 7 {
		t.Fatalf("unexpected tools response: err=%v resp=%+v", err, toolsResp)
	}

	// Observe -> get_window_state & get_desktop_state, and ensure Raw field is not leaked
	rr = doReq(http.MethodPost, "/api/v1/desktop/cua/observe", `{"pid":42,"query":"Save"}`)
	if rr.Code != http.StatusOK {
		t.Fatalf("observe expected 200, got %d: %s", rr.Code, rr.Body.String())
	}
	if strings.Contains(rr.Body.String(), "should_not_leak_in_http_body") {
		t.Error("expected raw field to be omitted from HTTP response")
	}

	rr = doReq(http.MethodPost, "/api/v1/desktop/cua/observe", `{"target":"desktop"}`)
	if rr.Code != http.StatusOK {
		t.Fatalf("observe desktop expected 200, got %d", rr.Code)
	}

	// Steps validation & execution
	if rr := doReq(http.MethodPost, "/api/v1/desktop/cua/steps", `{"steps":[]}`); rr.Code != http.StatusBadRequest {
		t.Errorf("empty steps expected 400, got %d", rr.Code)
	}
	rr = doReq(http.MethodPost, "/api/v1/desktop/cua/steps", `{"steps":[{"tool":"click","args":{"element_token":"s1:0"}}],"session":"s"}`)
	if rr.Code != http.StatusOK {
		t.Fatalf("steps expected 200, got %d: %s", rr.Code, rr.Body.String())
	}

	// Verify validation & execution
	if rr := doReq(http.MethodPost, "/api/v1/desktop/cua/verify", `{}`); rr.Code != http.StatusBadRequest {
		t.Errorf("empty verify expected 400, got %d", rr.Code)
	}
	rr = doReq(http.MethodPost, "/api/v1/desktop/cua/verify", `{"pid":42,"expect":[{"kind":"text","contains":"OK"}]}`)
	if rr.Code != http.StatusOK {
		t.Fatalf("verify expected 200, got %d", rr.Code)
	}

	// Call validation & execution
	if rr := doReq(http.MethodPost, "/api/v1/desktop/cua/call", `{"arguments":{}}`); rr.Code != http.StatusBadRequest {
		t.Errorf("call without tool expected 400, got %d", rr.Code)
	}
	if rr := doReq(http.MethodPost, "/api/v1/desktop/cua/call", `{"tool":"list_windows","arguments":"bad"}`); rr.Code != http.StatusBadRequest {
		t.Errorf("call with non-object arguments expected 400, got %d", rr.Code)
	}
	rr = doReq(http.MethodPost, "/api/v1/desktop/cua/call", `{"tool":"list_windows","arguments":{"app":"Finder"}}`)
	if rr.Code != http.StatusOK {
		t.Fatalf("call list_windows expected 200, got %d", rr.Code)
	}

	// Oversized body (> 1 MiB) -> 413
	huge := `{"query":"` + strings.Repeat("a", maxCuaRequestBodyBytes+10) + `"}`
	if rr := doReq(http.MethodPost, "/api/v1/desktop/cua/observe", huge); rr.Code != http.StatusRequestEntityTooLarge {
		t.Errorf("oversized body expected 413, got %d", rr.Code)
	}

	// Verify recorded calls
	mock.mu.Lock()
	var called []string
	for _, c := range mock.calls {
		called = append(called, c.Name)
	}
	mock.mu.Unlock()
	for _, want := range []string{"get_window_state", "get_desktop_state", "run_steps", "verify_state", "list_windows"} {
		if !slices.Contains(called, want) {
			t.Errorf("expected tool %q to be called, got %v", want, called)
		}
	}
}

func TestCuaRestDegradationAndScriptPolicy(t *testing.T) {
	t.Run("403 when script disabled", func(t *testing.T) {
		mock := newMockSemanticDriver()
		mock.allowScript = false
		srv, mux := newMockCuaServer(mock, false)
		defer srv.Close()

		for _, tc := range []struct {
			path string
			body string
		}{
			{"/api/v1/desktop/cua/script", `{"script":"return 1;"}`},
			{"/api/v1/desktop/cua/call", `{"tool":"run_script","arguments":{"script":"return 1;"}}`},
		} {
			req := httptest.NewRequest(http.MethodPost, tc.path, strings.NewReader(tc.body))
			req.Header.Set("Authorization", "Bearer cua-test-token")
			rr := httptest.NewRecorder()
			mux.ServeHTTP(rr, req)
			if rr.Code != http.StatusForbidden {
				t.Fatalf("%s expected 403, got %d (%s)", tc.path, rr.Code, rr.Body.String())
			}
			var errResp map[string]any
			_ = json.Unmarshal(rr.Body.Bytes(), &errResp)
			if errResp["error"] != "cua_script_disabled" {
				t.Errorf("%s expected error=cua_script_disabled, got %v", tc.path, errResp)
			}
		}

		// /cua/tools omits run_script
		req := httptest.NewRequest(http.MethodGet, "/api/v1/desktop/cua/tools", nil)
		req.Header.Set("Authorization", "Bearer cua-test-token")
		rr := httptest.NewRecorder()
		mux.ServeHTTP(rr, req)
		if rr.Code != http.StatusOK {
			t.Fatalf("tools expected 200, got %d", rr.Code)
		}
		if strings.Contains(rr.Body.String(), `"run_script"`) {
			t.Errorf("expected run_script to be filtered from /cua/tools when disabled: %s", rr.Body.String())
		}
	})

	t.Run("503 when unavailable", func(t *testing.T) {
		srv := NewServer(Config{Token: "cua-test-token", CuaMode: "off", CuaAllowScript: true})
		defer srv.Close()
		mux := srv.setupRoutes()

		endpoints := []struct {
			method string
			path   string
			body   string
		}{
			{http.MethodGet, "/api/v1/desktop/cua/status", ""},
			{http.MethodGet, "/api/v1/desktop/cua/tools", ""},
			{http.MethodPost, "/api/v1/desktop/cua/observe", `{}`},
			{http.MethodPost, "/api/v1/desktop/cua/steps", `{"steps":[{"tool":"click","args":{}}]}`},
			{http.MethodPost, "/api/v1/desktop/cua/script", `{"script":"return 1;"}`},
			{http.MethodPost, "/api/v1/desktop/cua/verify", `{"expect":[{"kind":"window"}]}`},
			{http.MethodPost, "/api/v1/desktop/cua/call", `{"tool":"list_windows","arguments":{}}`},
		}
		for _, ep := range endpoints {
			req := httptest.NewRequest(ep.method, ep.path, strings.NewReader(ep.body))
			req.Header.Set("Authorization", "Bearer cua-test-token")
			rr := httptest.NewRecorder()
			mux.ServeHTTP(rr, req)
			if rr.Code != http.StatusServiceUnavailable {
				t.Errorf("%s %s expected 503, got %d (%s)", ep.method, ep.path, rr.Code, rr.Body.String())
			}
			var errResp map[string]any
			_ = json.Unmarshal(rr.Body.Bytes(), &errResp)
			if errResp["error"] != "cua_unavailable" {
				t.Errorf("%s %s expected error=cua_unavailable, got %v", ep.method, ep.path, errResp)
			}
		}
	})
}

func TestMCPEndpointJSONRPC(t *testing.T) {
	mock := newMockSemanticDriver()
	srv, mux := newMockCuaServer(mock, true)
	defer srv.Close()

	postMCP := func(body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/api/v1/desktop/mcp", strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer cua-test-token")
		req.Header.Set("Content-Type", "application/json")
		rr := httptest.NewRecorder()
		mux.ServeHTTP(rr, req)
		return rr
	}

	// 1. initialize
	rr := postMCP(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18"}}`)
	if rr.Code != http.StatusOK {
		t.Fatalf("initialize expected 200, got %d", rr.Code)
	}
	var initResp struct {
		JSONRPC string `json:"jsonrpc"`
		ID      int    `json:"id"`
		Result  struct {
			ProtocolVersion string         `json:"protocolVersion"`
			Capabilities    map[string]any `json:"capabilities"`
			ServerInfo      struct {
				Name string `json:"name"`
			} `json:"serverInfo"`
		} `json:"result"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &initResp); err != nil {
		t.Fatalf("unmarshal initialize: %v", err)
	}
	if initResp.JSONRPC != "2.0" || initResp.ID != 1 || initResp.Result.ProtocolVersion != "2025-06-18" || initResp.Result.ServerInfo.Name != "xworkmate-remote-desktop" {
		t.Fatalf("unexpected initialize response: %+v", initResp)
	}

	// 2. notifications/initialized (notification without id -> 202 Accepted)
	rr = postMCP(`{"jsonrpc":"2.0","method":"notifications/initialized"}`)
	if rr.Code != http.StatusAccepted {
		t.Errorf("notification expected 202, got %d", rr.Code)
	}

	// 3. ping
	rr = postMCP(`{"jsonrpc":"2.0","id":"p1","method":"ping"}`)
	if rr.Code != http.StatusOK {
		t.Errorf("ping expected 200, got %d", rr.Code)
	}

	// 4. tools/list merges cua-driver tools and legacy desktop_* tools
	rr = postMCP(`{"jsonrpc":"2.0","id":2,"method":"tools/list","params":{}}`)
	if rr.Code != http.StatusOK {
		t.Fatalf("tools/list expected 200, got %d", rr.Code)
	}
	var listResp struct {
		Result struct {
			Tools []struct {
				Name string `json:"name"`
			} `json:"tools"`
		} `json:"result"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &listResp); err != nil {
		t.Fatalf("unmarshal tools/list: %v", err)
	}
	var names []string
	for _, tl := range listResp.Result.Tools {
		names = append(names, tl.Name)
	}
	for _, want := range []string{
		"get_window_state", "run_steps", "run_script", "verify_state",
		"desktop_info", "desktop_screenshot", "desktop_action", "desktop_batch_actions",
		"desktop_clipboard", "desktop_list_windows", "desktop_focus_window",
	} {
		if !slices.Contains(names, want) {
			t.Errorf("tools/list missing %q in %v", want, names)
		}
	}

	// 5. tools/call -> cua-driver tool
	rr = postMCP(`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"get_window_state","arguments":{"pid":10,"query":"Save"}}}`)
	if rr.Code != http.StatusOK {
		t.Fatalf("tools/call get_window_state expected 200, got %d", rr.Code)
	}
	var callResp map[string]any
	_ = json.Unmarshal(rr.Body.Bytes(), &callResp)
	if callResp["error"] != nil {
		t.Fatalf("unexpected RPC error: %v", callResp["error"])
	}

	// 6. tools/call -> legacy desktop_info & desktop_screenshot & desktop_action (semantic + legacy)
	rr = postMCP(`{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"desktop_info","arguments":{}}}`)
	if rr.Code != http.StatusOK || !strings.Contains(rr.Body.String(), `"cua_driver"`) {
		t.Errorf("desktop_info failed: %d %s", rr.Code, rr.Body.String())
	}

	rr = postMCP(`{"jsonrpc":"2.0","id":5,"method":"tools/call","params":{"name":"desktop_screenshot","arguments":{"format":"png"}}}`)
	if rr.Code != http.StatusOK || !strings.Contains(rr.Body.String(), `"type":"image"`) {
		t.Errorf("desktop_screenshot failed: %d %s", rr.Code, rr.Body.String())
	}

	rr = postMCP(`{"jsonrpc":"2.0","id":6,"method":"tools/call","params":{"name":"desktop_action","arguments":{"action":"click","element_token":"s1:5"}}}`)
	if rr.Code != http.StatusOK || !strings.Contains(rr.Body.String(), "mock semantic action executed") {
		t.Errorf("desktop_action semantic failed: %d %s", rr.Code, rr.Body.String())
	}

	rr = postMCP(`{"jsonrpc":"2.0","id":7,"method":"tools/call","params":{"name":"desktop_action","arguments":{"action":"sleep","duration_ms":1}}}`)
	if rr.Code != http.StatusOK || !strings.Contains(rr.Body.String(), `"success":true`) {
		t.Errorf("desktop_action legacy sleep failed: %d %s", rr.Code, rr.Body.String())
	}

	// 7. Invalid JSON-RPC requests
	invalidCases := []struct {
		name     string
		body     string
		wantCode int
	}{
		{"parse_error", `{bad json`, mcpJSONRPCErrorParse},
		{"bad_version", `{"jsonrpc":"1.0","id":1,"method":"ping"}`, mcpJSONRPCErrorInvalidRequest},
		{"unknown_method", `{"jsonrpc":"2.0","id":1,"method":"unknown/op"}`, mcpJSONRPCErrorMethodNotFound},
		{"missing_tool_name", `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"arguments":{}}}`, mcpJSONRPCErrorInvalidParams},
	}
	for _, tc := range invalidCases {
		rr = postMCP(tc.body)
		if rr.Code != http.StatusOK {
			t.Errorf("%s expected HTTP 200 JSON-RPC error, got %d", tc.name, rr.Code)
		}
		var errResp mcpRPCResponse
		if err := json.Unmarshal(rr.Body.Bytes(), &errResp); err != nil || errResp.Error == nil {
			t.Fatalf("%s expected JSON-RPC error payload, got %s", tc.name, rr.Body.String())
		}
		if errResp.Error.Code != tc.wantCode {
			t.Errorf("%s expected code %d, got %d", tc.name, tc.wantCode, errResp.Error.Code)
		}
	}

	// 8. Disabled run_script & unavailable degradation on MCP
	mock.mu.Lock()
	mock.allowScript = false
	mock.mu.Unlock()
	rr = postMCP(`{"jsonrpc":"2.0","id":8,"method":"tools/list"}`)
	if strings.Contains(rr.Body.String(), `"run_script"`) {
		t.Errorf("tools/list should omit run_script when disabled")
	}
	rr = postMCP(`{"jsonrpc":"2.0","id":9,"method":"tools/call","params":{"name":"run_script","arguments":{"script":"return 1;"}}}`)
	var scriptErr mcpRPCResponse
	_ = json.Unmarshal(rr.Body.Bytes(), &scriptErr)
	if scriptErr.Error == nil || scriptErr.Error.Code != mcpJSONRPCErrorForbidden {
		t.Errorf("expected -32003 for disabled run_script, got %+v", scriptErr.Error)
	}

	mock.mu.Lock()
	mock.available = false
	mock.mu.Unlock()
	rr = postMCP(`{"jsonrpc":"2.0","id":10,"method":"tools/list"}`)
	if !strings.Contains(rr.Body.String(), `"desktop_screenshot"`) || strings.Contains(rr.Body.String(), `"get_window_state"`) {
		t.Errorf("expected fallback desktop_* tools when cua unavailable, got: %s", rr.Body.String())
	}
	rr = postMCP(`{"jsonrpc":"2.0","id":11,"method":"tools/call","params":{"name":"get_window_state","arguments":{}}}`)
	var unavailErr mcpRPCResponse
	_ = json.Unmarshal(rr.Body.Bytes(), &unavailErr)
	if unavailErr.Error == nil || unavailErr.Error.Code != mcpJSONRPCErrorUnavailable {
		t.Errorf("expected -32001 for unavailable cua tool, got %+v", unavailErr.Error)
	}
}

func TestDesktopInfoAndSemanticActionRouting(t *testing.T) {
	mock := newMockSemanticDriver()
	srv, mux := newMockCuaServer(mock, true)
	defer srv.Close()

	// 1. /desktop/info includes capabilities.cua_driver
	req := httptest.NewRequest(http.MethodGet, "/api/v1/desktop/info", nil)
	req.Header.Set("Authorization", "Bearer cua-test-token")
	rr := httptest.NewRecorder()
	mux.ServeHTTP(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("info expected 200, got %d", rr.Code)
	}
	var info desktop.DisplayInfo
	if err := json.Unmarshal(rr.Body.Bytes(), &info); err != nil {
		t.Fatalf("unmarshal info: %v", err)
	}
	if info.Capabilities.CuaDriver == nil || !info.Capabilities.CuaDriver.Available || !info.Capabilities.CuaDriver.ElementTokens || !info.Capabilities.CuaDriver.MCPJSONRPC {
		t.Fatalf("unexpected cua_driver capabilities: %+v", info.Capabilities.CuaDriver)
	}

	// 2. Single semantic action routes to CuaClient
	req = httptest.NewRequest(http.MethodPost, "/api/v1/desktop/action", strings.NewReader(`{"action":"click","element_token":"s1:11","session":"test-sess"}`))
	req.Header.Set("Authorization", "Bearer cua-test-token")
	rr = httptest.NewRecorder()
	mux.ServeHTTP(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("semantic click expected 200, got %d: %s", rr.Code, rr.Body.String())
	}

	// 3. Batch action with semantic + legacy sleep routes semantic action to CuaClient
	req = httptest.NewRequest(http.MethodPost, "/api/v1/desktop/action", strings.NewReader(`{
		"actions": [
			{"action":"invoke_menu","menu_path":["File","Save"]},
			{"action":"sleep","duration_ms":1}
		],
		"return_screenshot": true
	}`))
	req.Header.Set("Authorization", "Bearer cua-test-token")
	rr = httptest.NewRecorder()
	mux.ServeHTTP(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("mixed batch expected 200, got %d: %s", rr.Code, rr.Body.String())
	}
	var batchResp desktop.BatchActionResult
	_ = json.Unmarshal(rr.Body.Bytes(), &batchResp)
	if !batchResp.Success || batchResp.ExecutedActions != 2 || batchResp.Screenshot == nil {
		t.Fatalf("unexpected mixed batch result: %+v", batchResp)
	}

	// 4. backend="legacy" bypasses Cua even with pid/window_id
	req = httptest.NewRequest(http.MethodPost, "/api/v1/desktop/action", strings.NewReader(`{"action":"sleep","duration_ms":1,"pid":99,"backend":"legacy"}`))
	req.Header.Set("Authorization", "Bearer cua-test-token")
	rr = httptest.NewRecorder()
	mux.ServeHTTP(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("legacy override expected 200, got %d: %s", rr.Code, rr.Body.String())
	}

	mock.mu.Lock()
	semCount := len(mock.semanticActions)
	mock.mu.Unlock()
	if semCount != 2 {
		t.Errorf("expected 2 semantic actions routed to cuaClient (not backend=legacy), got %d", semCount)
	}

	// 5. Explicit Cua request when unavailable -> 503
	mock.mu.Lock()
	mock.available = false
	mock.mu.Unlock()

	for _, body := range []string{
		`{"action":"click","element_token":"s1:11"}`,
		`{"action":"sleep","duration_ms":1,"backend":"cua"}`,
		`{"actions":[{"action":"invoke_menu","menu_path":["File","Save"]}]}`,
	} {
		req = httptest.NewRequest(http.MethodPost, "/api/v1/desktop/action", strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer cua-test-token")
		rr = httptest.NewRecorder()
		mux.ServeHTTP(rr, req)
		if rr.Code != http.StatusServiceUnavailable {
			t.Errorf("body %s when cua unavailable expected 503, got %d (%s)", body, rr.Code, rr.Body.String())
		}
		var errBody map[string]any
		_ = json.Unmarshal(rr.Body.Bytes(), &errBody)
		if errBody["error"] != "cua_unavailable" {
			t.Errorf("expected error=cua_unavailable, got %v", errBody)
		}
	}
}

func TestOpenAPIAndManifestIncludeCuaAndMCP(t *testing.T) {
	srv := NewServer(Config{Token: "tok", CuaMode: "off"})
	defer srv.Close()
	mux := srv.setupRoutes()

	// OpenAPI
	req := httptest.NewRequest(http.MethodGet, "/api/v1/openapi.json", nil)
	rr := httptest.NewRecorder()
	mux.ServeHTTP(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("openapi expected 200, got %d", rr.Code)
	}
	var spec map[string]any
	if err := json.Unmarshal(rr.Body.Bytes(), &spec); err != nil {
		t.Fatalf("decode openapi: %v", err)
	}
	paths, _ := spec["paths"].(map[string]any)
	for _, p := range []string{
		"/api/v1/desktop/mcp",
		"/api/v1/desktop/cua/status",
		"/api/v1/desktop/cua/tools",
		"/api/v1/desktop/cua/observe",
		"/api/v1/desktop/cua/steps",
		"/api/v1/desktop/cua/script",
		"/api/v1/desktop/cua/verify",
		"/api/v1/desktop/cua/call",
	} {
		if paths[p] == nil {
			t.Errorf("OpenAPI missing path %s", p)
		}
	}
	rawSpec := rr.Body.String()
	for _, field := range []string{"element_token", "menu_path", "delivery_mode", "backend"} {
		if !bytes.Contains([]byte(rawSpec), []byte(field)) {
			t.Errorf("OpenAPI AgentAction schema missing field %q", field)
		}
	}

	// MCP Manifest
	req = httptest.NewRequest(http.MethodGet, "/api/v1/desktop/mcp/manifest", nil)
	req.Header.Set("Authorization", "Bearer tok")
	rr = httptest.NewRecorder()
	mux.ServeHTTP(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("manifest expected 200, got %d", rr.Code)
	}
	var manifest map[string]any
	if err := json.Unmarshal(rr.Body.Bytes(), &manifest); err != nil {
		t.Fatalf("decode manifest: %v", err)
	}
	eps, _ := manifest["endpoints"].(map[string]any)
	if eps == nil || eps["mcp_jsonrpc"] == nil || eps["cua_observe"] == nil {
		t.Errorf("manifest missing endpoints.mcp_jsonrpc or cua_observe: %v", eps)
	}
}
