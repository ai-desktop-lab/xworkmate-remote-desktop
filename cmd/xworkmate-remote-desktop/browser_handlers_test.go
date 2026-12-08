package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/ai-workspace-lab/xworkmate-remote-desktop/server/desktop"
)

type mockBrowserDriver struct {
	available bool
	backend   string
	tools     []desktop.CuaTool
	callFn    func(ctx context.Context, name string, args map[string]any) (*desktop.CuaCallResult, error)
}

func (m *mockBrowserDriver) Available() bool { return m.available }

func (m *mockBrowserDriver) Status(ctx context.Context) desktop.BrowserStatus {
	backend := m.backend
	if backend == "" {
		backend = string(desktop.BrowserBackendAgentBrowser)
	}
	return desktop.BrowserStatus{
		Available:   m.available,
		Running:     m.available,
		Mode:        string(desktop.BrowserModeAuto),
		Backend:     backend,
		Version:     "0.10.0-mock",
		Transport:   "mcp-stdio",
		AutoConnect: true,
		ToolCount:   len(m.tools),
	}
}

func (m *mockBrowserDriver) Capabilities() desktop.BrowserCapabilities {
	backend := m.backend
	if backend == "" {
		backend = string(desktop.BrowserBackendAgentBrowser)
	}
	return desktop.BrowserCapabilities{
		Available:   m.available,
		Mode:        string(desktop.BrowserModeAuto),
		Backend:     backend,
		Version:     "0.10.0-mock",
		AutoConnect: true,
		CDP:         true,
		MultiEngine: backend == string(desktop.BrowserBackendAgentBrowser),
		MCPJSONRPC:  true,
	}
}

func (m *mockBrowserDriver) ListTools(ctx context.Context) ([]desktop.CuaTool, error) {
	if !m.available {
		return nil, desktop.ErrBrowserUnavailable
	}
	return m.tools, nil
}

func (m *mockBrowserDriver) HasTool(ctx context.Context, name string) bool {
	if !m.available {
		return false
	}
	for _, t := range m.tools {
		if t.Name == name {
			return true
		}
	}
	return false
}

func (m *mockBrowserDriver) CallTool(ctx context.Context, name string, args map[string]any) (*desktop.CuaCallResult, error) {
	if !m.available {
		return nil, desktop.ErrBrowserUnavailable
	}
	if m.callFn != nil {
		return m.callFn(ctx, name, args)
	}
	return &desktop.CuaCallResult{
		Content: []map[string]any{{"type": "text", "text": "browser:" + name}},
		StructuredContent: map[string]any{
			"driver":    "browser",
			"tool":      name,
			"arguments": args,
		},
	}, nil
}

func (m *mockBrowserDriver) Close() error { return nil }

func TestParseFlagsAndEnvBrowserDefaultsAndOverrides(t *testing.T) {
	cfg, _, err := parseFlagsAndEnv([]string{"-token", "test-tok"})
	if err != nil {
		t.Fatalf("parse defaults: %v", err)
	}
	if cfg.BrowserMode != "auto" || cfg.BrowserBackend != "agent-browser" || !cfg.BrowserAutoConnect {
		t.Fatalf("unexpected browser defaults: mode=%q backend=%q autoConnect=%v", cfg.BrowserMode, cfg.BrowserBackend, cfg.BrowserAutoConnect)
	}

	cfg, _, err = parseFlagsAndEnv([]string{
		"-token", "test-tok",
		"-browser-mode", "on",
		"-browser-backend", "chrome-devtools",
		"-browser-cdp-url", "9222",
		"-browser-auto-connect=false",
	})
	if err != nil {
		t.Fatalf("parse overrides: %v", err)
	}
	if cfg.BrowserMode != "on" || cfg.BrowserBackend != "chrome-devtools" || cfg.BrowserCDPURL != "9222" || cfg.BrowserAutoConnect {
		t.Fatalf("unexpected overrides: %+v", cfg)
	}

	if _, _, err := parseFlagsAndEnv([]string{"-token", "test-tok", "-browser-backend", "bad-backend"}); err == nil {
		t.Fatal("expected error for invalid browser-backend")
	}
}

func TestBrowserRestEndpointsAndUnifiedMCPRouting(t *testing.T) {
	srv := NewServer(Config{
		ListenAddr:  "127.0.0.1:0",
		Token:       "secret-token",
		CuaMode:     string(desktop.CuaModeOff),
		BrowserMode: string(desktop.BrowserModeOff),
	})
	defer srv.Close()

	srv.browserClient = &mockBrowserDriver{
		available: true,
		backend:   string(desktop.BrowserBackendAgentBrowser),
		tools: []desktop.CuaTool{
			{Name: "agent_browser_open", Description: "Open URL in Chrome"},
			{Name: "agent_browser_snapshot", Description: "Accessibility tree snapshot"},
		},
	}
	srv.cuaClient = &mockSemanticDriver{
		available: true,
		tools: []desktop.CuaTool{
			{Name: "observe", Description: "Observe native OS desktop"},
		},
	}

	mux := srv.setupRoutes()

	// 1. /api/v1/desktop/browser/status requires Bearer auth
	req := httptest.NewRequest(http.MethodGet, "/api/v1/desktop/browser/status", nil)
	rr := httptest.NewRecorder()
	mux.ServeHTTP(rr, req)
	if rr.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 without bearer, got %d", rr.Code)
	}

	// 2. /api/v1/desktop/browser/status with Bearer succeeds
	req = httptest.NewRequest(http.MethodGet, "/api/v1/desktop/browser/status", nil)
	req.Header.Set("Authorization", "Bearer secret-token")
	rr = httptest.NewRecorder()
	mux.ServeHTTP(rr, req)
	if rr.Code != http.StatusOK || !strings.Contains(rr.Body.String(), `"agent-browser"`) {
		t.Fatalf("unexpected browser status response: code=%d body=%s", rr.Code, rr.Body.String())
	}

	// 3. /api/v1/desktop/browser/call invokes browser tool
	req = httptest.NewRequest(http.MethodPost, "/api/v1/desktop/browser/call", bytes.NewBufferString(`{"tool":"agent_browser_open","arguments":{"url":"https://example.com"}}`))
	req.Header.Set("Authorization", "Bearer secret-token")
	rr = httptest.NewRecorder()
	mux.ServeHTTP(rr, req)
	if rr.Code != http.StatusOK || !strings.Contains(rr.Body.String(), `"browser:agent_browser_open"`) {
		t.Fatalf("unexpected browser call response: code=%d body=%s", rr.Code, rr.Body.String())
	}

	// 4. Unified /api/v1/desktop/mcp tools/list aggregates browser + cua + legacy desktop_*
	req = httptest.NewRequest(http.MethodPost, "/api/v1/desktop/mcp", bytes.NewBufferString(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`))
	req.Header.Set("Authorization", "Bearer secret-token")
	rr = httptest.NewRecorder()
	mux.ServeHTTP(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("mcp tools/list failed: %d %s", rr.Code, rr.Body.String())
	}
	body := rr.Body.String()
	if !strings.Contains(body, `"agent_browser_open"`) || !strings.Contains(body, `"observe"`) || !strings.Contains(body, `"desktop_info"`) {
		t.Fatalf("mcp tools/list missing expected tools: %s", body)
	}

	// 5. Unified /api/v1/desktop/mcp tools/call routes agent_browser_open -> browserClient
	req = httptest.NewRequest(http.MethodPost, "/api/v1/desktop/mcp", bytes.NewBufferString(`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"agent_browser_open","arguments":{"url":"https://example.com"}}}`))
	req.Header.Set("Authorization", "Bearer secret-token")
	rr = httptest.NewRecorder()
	mux.ServeHTTP(rr, req)
	if rr.Code != http.StatusOK || !strings.Contains(rr.Body.String(), `"driver":"browser"`) {
		t.Fatalf("mcp tools/call browser routing failed: %d %s", rr.Code, rr.Body.String())
	}

	// 6. /api/v1/desktop/info includes capabilities.browser_mcp
	req = httptest.NewRequest(http.MethodGet, "/api/v1/desktop/info", nil)
	req.Header.Set("Authorization", "Bearer secret-token")
	rr = httptest.NewRecorder()
	mux.ServeHTTP(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("desktop info failed: %d %s", rr.Code, rr.Body.String())
	}
	var info desktop.DisplayInfo
	if err := json.Unmarshal(rr.Body.Bytes(), &info); err != nil {
		t.Fatalf("decode desktop info: %v", err)
	}
	if info.Capabilities.BrowserMCP == nil || !info.Capabilities.BrowserMCP.Available || info.Capabilities.BrowserMCP.Backend != "agent-browser" || !info.Capabilities.BrowserMCP.MultiEngine {
		t.Fatalf("unexpected browser_mcp capabilities: %+v", info.Capabilities.BrowserMCP)
	}
}

func TestBrowserOpenAPIAndBearerOnlyAuth(t *testing.T) {
	srv := NewServer(Config{
		ListenAddr:  "127.0.0.1:0",
		Token:       "secret-token",
		CuaMode:     string(desktop.CuaModeOff),
		BrowserMode: string(desktop.BrowserModeOff),
	})
	defer srv.Close()

	mockDriver := &mockBrowserDriver{
		available: true,
		backend:   string(desktop.BrowserBackendAgentBrowser),
		tools: []desktop.CuaTool{
			{Name: "agent_browser_open", Description: "Open URL in Chrome"},
		},
	}
	srv.browserClient = mockDriver
	mux := srv.setupRoutes()

	// 1. /api/v1/openapi.json documents /api/v1/desktop/browser/{status,tools,call} with bearerAuth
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
	browserSpecs := []struct {
		path      string
		method    string
		responses []string
	}{
		{"/api/v1/desktop/browser/status", "get", []string{"200", "401", "503"}},
		{"/api/v1/desktop/browser/tools", "get", []string{"200", "401", "503"}},
		{"/api/v1/desktop/browser/call", "post", []string{"200", "400", "401", "503"}},
	}
	for _, tc := range browserSpecs {
		pathObj, _ := paths[tc.path].(map[string]any)
		if pathObj == nil {
			t.Fatalf("OpenAPI missing path %s", tc.path)
		}
		op, _ := pathObj[tc.method].(map[string]any)
		if op == nil {
			t.Fatalf("OpenAPI path %s missing method %s", tc.path, tc.method)
		}
		sec, _ := op["security"].([]any)
		hasBearer := false
		for _, item := range sec {
			if m, ok := item.(map[string]any); ok {
				if _, ok := m["bearerAuth"]; ok {
					hasBearer = true
				}
			}
		}
		if !hasBearer {
			t.Errorf("OpenAPI %s %s missing bearerAuth security: %v", tc.method, tc.path, op["security"])
		}
		resps, _ := op["responses"].(map[string]any)
		for _, code := range tc.responses {
			if resps[code] == nil {
				t.Errorf("OpenAPI %s %s missing response %s", tc.method, tc.path, code)
			}
		}
	}

	// 2. /api/v1/desktop/mcp/manifest advertises browser_* endpoints
	req = httptest.NewRequest(http.MethodGet, "/api/v1/desktop/mcp/manifest", nil)
	req.Header.Set("Authorization", "Bearer secret-token")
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
	for _, key := range []string{"browser_status", "browser_tools", "browser_call"} {
		if eps == nil || eps[key] == nil {
			t.Errorf("manifest missing endpoints.%s: %v", key, eps)
		}
	}

	// 3. Bearer-only auth across /api/desktop/browser/* and /api/v1/desktop/browser/* (cookie-only rejected)
	routes := []struct {
		method string
		path   string
		body   string
	}{
		{http.MethodGet, "/api/desktop/browser/status", ""},
		{http.MethodGet, "/api/v1/desktop/browser/status", ""},
		{http.MethodGet, "/api/desktop/browser/tools", ""},
		{http.MethodGet, "/api/v1/desktop/browser/tools", ""},
		{http.MethodPost, "/api/desktop/browser/call", `{"tool":"agent_browser_open","arguments":{"url":"https://example.com"}}`},
		{http.MethodPost, "/api/v1/desktop/browser/call", `{"tool":"agent_browser_open","arguments":{"url":"https://example.com"}}`},
	}
	for _, rt := range routes {
		// Unauthenticated -> 401
		req = httptest.NewRequest(rt.method, rt.path, strings.NewReader(rt.body))
		if rt.body != "" {
			req.Header.Set("Content-Type", "application/json")
		}
		rr = httptest.NewRecorder()
		mux.ServeHTTP(rr, req)
		if rr.Code != http.StatusUnauthorized {
			t.Errorf("%s %s without auth: expected 401, got %d", rt.method, rt.path, rr.Code)
		}

		// Cookie-only -> 401
		req = httptest.NewRequest(rt.method, rt.path, strings.NewReader(rt.body))
		if rt.body != "" {
			req.Header.Set("Content-Type", "application/json")
		}
		req.AddCookie(&http.Cookie{Name: "xc_session", Value: "secret-token"})
		rr = httptest.NewRecorder()
		mux.ServeHTTP(rr, req)
		if rr.Code != http.StatusUnauthorized {
			t.Errorf("%s %s with cookie-only: expected 401, got %d", rt.method, rt.path, rr.Code)
		}

		// Valid Bearer -> 200
		req = httptest.NewRequest(rt.method, rt.path, strings.NewReader(rt.body))
		if rt.body != "" {
			req.Header.Set("Content-Type", "application/json")
		}
		req.Header.Set("Authorization", "Bearer secret-token")
		rr = httptest.NewRecorder()
		mux.ServeHTTP(rr, req)
		if rr.Code != http.StatusOK {
			t.Errorf("%s %s with Bearer: expected 200, got %d (%s)", rt.method, rt.path, rr.Code, rr.Body.String())
		}
	}

	// 4. 400 on invalid /api/v1/desktop/browser/call payload & 503 when unavailable
	req = httptest.NewRequest(http.MethodPost, "/api/v1/desktop/browser/call", bytes.NewBufferString(`{"arguments":{}}`))
	req.Header.Set("Authorization", "Bearer secret-token")
	rr = httptest.NewRecorder()
	mux.ServeHTTP(rr, req)
	if rr.Code != http.StatusBadRequest {
		t.Errorf("browser/call missing tool: expected 400, got %d (%s)", rr.Code, rr.Body.String())
	}

	mockDriver.available = false
	for _, rt := range routes {
		req = httptest.NewRequest(rt.method, rt.path, strings.NewReader(rt.body))
		if rt.body != "" {
			req.Header.Set("Content-Type", "application/json")
		}
		req.Header.Set("Authorization", "Bearer secret-token")
		rr = httptest.NewRecorder()
		mux.ServeHTTP(rr, req)
		if rr.Code != http.StatusServiceUnavailable {
			t.Errorf("%s %s when unavailable: expected 503, got %d (%s)", rt.method, rt.path, rr.Code, rr.Body.String())
		}
	}
}
