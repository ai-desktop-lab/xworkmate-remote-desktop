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

func runFakeBrowserMCPServer() int {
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
								"name":    "fake-agent-browser",
								"version": "0.10.0-test",
							},
						},
					})
				case "notifications/initialized":
				case "tools/list":
					writeJSONLine(map[string]any{
						"jsonrpc": "2.0",
						"id":      req.ID,
						"result": map[string]any{
							"tools": []map[string]any{
								{"name": "agent_browser_open", "description": "Open URL", "inputSchema": map[string]any{"type": "object"}},
								{"name": "agent_browser_snapshot", "description": "Accessibility snapshot", "inputSchema": map[string]any{"type": "object"}},
							},
						},
					})
				case "tools/call":
					var callParams struct {
						Name      string         `json:"name"`
						Arguments map[string]any `json:"arguments"`
					}
					_ = json.Unmarshal(req.Params, &callParams)
					writeJSONLine(map[string]any{
						"jsonrpc": "2.0",
						"id":      req.ID,
						"result": map[string]any{
							"content": []map[string]any{{"type": "text", "text": "browser_ok:" + callParams.Name}},
							"structuredContent": map[string]any{
								"tool":         callParams.Name,
								"arguments":    callParams.Arguments,
								"args":         os.Args[1:],
								"auto_connect": os.Getenv("AGENT_BROWSER_AUTO_CONNECT"),
								"cdp":          os.Getenv("AGENT_BROWSER_CDP"),
								"engine":       os.Getenv("AGENT_BROWSER_ENGINE"),
								"provider":     os.Getenv("AGENT_BROWSER_PROVIDER"),
							},
						},
					})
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
	return 0
}

func writeFakeBrowserWrapper(t *testing.T, name string) string {
	t.Helper()
	testBin, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	wrapperPath := filepath.Join(t.TempDir(), name)
	script := fmt.Sprintf("#!/bin/sh\nexport GO_WANT_BROWSER_HELPER=1\nexec %q \"$@\"\n", testBin)
	if err := os.WriteFile(wrapperPath, []byte(script), 0o755); err != nil {
		t.Fatalf("write wrapper: %v", err)
	}
	return wrapperPath
}

func TestNormalizeBrowserConfigDefaultsAndValidation(t *testing.T) {
	cfg, err := normalizeBrowserConfig(BrowserConfig{})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if cfg.Mode != BrowserModeAuto {
		t.Fatalf("expected default mode auto, got %q", cfg.Mode)
	}
	if cfg.Backend != BrowserBackendAgentBrowser {
		t.Fatalf("expected default backend agent-browser, got %q", cfg.Backend)
	}
	if cfg.Timeout != defaultBrowserTimeout {
		t.Fatalf("expected default timeout %v, got %v", defaultBrowserTimeout, cfg.Timeout)
	}

	if _, err := normalizeBrowserConfig(BrowserConfig{Mode: "invalid"}); err == nil {
		t.Fatal("expected error for invalid mode")
	}
	if _, err := normalizeBrowserConfig(BrowserConfig{Backend: "unknown"}); err == nil {
		t.Fatal("expected error for invalid backend")
	}
}

func TestResolveBrowserCommandProfiles(t *testing.T) {
	fakeBin := writeFakeBrowserWrapper(t, "fake-browser-bin")

	// 1. Default agent-browser with AutoConnect=true
	_, args, env, err := resolveBrowserCommand(BrowserConfig{
		Backend:     BrowserBackendAgentBrowser,
		BinaryPath:  fakeBin,
		AutoConnect: true,
	})
	if err != nil {
		t.Fatalf("agent-browser default: %v", err)
	}
	if !slices.Equal(args, []string{"mcp"}) {
		t.Fatalf("unexpected args: %v", args)
	}
	if !slices.Contains(env, "AGENT_BROWSER_AUTO_CONNECT=1") {
		t.Fatalf("expected AGENT_BROWSER_AUTO_CONNECT=1 in env, got %v", env)
	}

	// 2. agent-browser with explicit CDP + tools + engine + provider
	_, args, env, err = resolveBrowserCommand(BrowserConfig{
		Backend:      BrowserBackendAgentBrowser,
		BinaryPath:   fakeBin,
		AutoConnect:  true,
		CDPURL:       "9222",
		Engine:       "lightpanda",
		Provider:     "browserbase",
		ToolsProfile: "core,network",
	})
	if err != nil {
		t.Fatalf("agent-browser cdp: %v", err)
	}
	if !slices.Equal(args, []string{"mcp", "--tools", "core,network"}) {
		t.Fatalf("unexpected args: %v", args)
	}
	if slices.Contains(env, "AGENT_BROWSER_AUTO_CONNECT=1") {
		t.Fatalf("did not expect AUTO_CONNECT when CDPURL is set: %v", env)
	}
	if !slices.Contains(env, "AGENT_BROWSER_CDP=9222") || !slices.Contains(env, "AGENT_BROWSER_ENGINE=lightpanda") || !slices.Contains(env, "AGENT_BROWSER_PROVIDER=browserbase") {
		t.Fatalf("missing expected env vars: %v", env)
	}

	// 3. playwright-extension
	_, args, _, err = resolveBrowserCommand(BrowserConfig{
		Backend:    BrowserBackendPlaywrightExtension,
		BinaryPath: fakeBin,
	})
	if err != nil {
		t.Fatalf("playwright-extension: %v", err)
	}
	if !slices.Equal(args, []string{"--extension"}) {
		t.Fatalf("unexpected playwright args: %v", args)
	}

	// 4. chrome-devtools with bare port
	_, args, _, err = resolveBrowserCommand(BrowserConfig{
		Backend:    BrowserBackendChromeDevTools,
		BinaryPath: fakeBin,
		CDPURL:     "9222",
	})
	if err != nil {
		t.Fatalf("chrome-devtools: %v", err)
	}
	if !slices.Equal(args, []string{"--browser-url", "http://127.0.0.1:9222"}) {
		t.Fatalf("unexpected chrome-devtools args: %v", args)
	}
}

func TestBrowserClientLazyStartAndStdioMCPRoundTrip(t *testing.T) {
	fakeBin := writeFakeBrowserWrapper(t, "agent-browser")
	client, err := NewBrowserClient(BrowserConfig{
		Mode:        BrowserModeAuto,
		Backend:     BrowserBackendAgentBrowser,
		BinaryPath:  fakeBin,
		AutoConnect: true,
		Timeout:     5 * time.Second,
	})
	if err != nil {
		t.Fatalf("NewBrowserClient: %v", err)
	}
	defer client.Close()

	if !client.Available() {
		t.Fatal("expected client to be available in auto mode")
	}
	// Verify lazy start: process should not be spawned before first RPC.
	client.mu.Lock()
	initialProc := client.proc
	client.mu.Unlock()
	if initialProc != nil {
		t.Fatal("expected lazy start in auto mode (proc should be nil before first call)")
	}

	ctx := context.Background()
	tools, err := client.ListTools(ctx)
	if err != nil {
		t.Fatalf("ListTools: %v", err)
	}
	if len(tools) != 2 || tools[0].Name != "agent_browser_open" {
		t.Fatalf("unexpected tools: %+v", tools)
	}
	if !client.HasTool(ctx, "agent_browser_open") || client.HasTool(ctx, "nonexistent_tool") {
		t.Fatal("HasTool cache mismatch")
	}

	res, err := client.CallTool(ctx, "agent_browser_open", map[string]any{"url": "https://example.com"})
	if err != nil {
		t.Fatalf("CallTool: %v", err)
	}
	structured, ok := res.StructuredContent.(map[string]any)
	if !ok || structured["auto_connect"] != "1" {
		t.Fatalf("expected auto_connect=1 in structuredContent, got %+v", res.StructuredContent)
	}

	status := client.Status(ctx)
	if !status.Available || !status.Running || status.ToolCount != 2 || status.Version != "0.10.0-test" {
		t.Fatalf("unexpected status: %+v", status)
	}
}

func TestBrowserClientModeOffAndModeOnErrors(t *testing.T) {
	offClient, err := NewBrowserClient(BrowserConfig{Mode: BrowserModeOff})
	if err != nil {
		t.Fatalf("mode=off error: %v", err)
	}
	defer offClient.Close()
	if offClient.Available() {
		t.Fatal("expected mode=off to be unavailable")
	}
	if _, err := offClient.ListTools(context.Background()); !errors.Is(err, ErrBrowserUnavailable) {
		t.Fatalf("expected ErrBrowserUnavailable, got %v", err)
	}

	_, err = NewBrowserClient(BrowserConfig{
		Mode:       BrowserModeOn,
		Backend:    BrowserBackendAgentBrowser,
		BinaryPath: "/nonexistent/agent-browser-missing",
	})
	if !errors.Is(err, ErrBrowserUnavailable) {
		t.Fatalf("expected ErrBrowserUnavailable in mode=on with missing binary, got %v", err)
	}
}
