package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/ai-workspace-lab/xworkmate-remote-desktop/server/desktop"
)

const (
	mcpJSONRPCErrorParse          = -32700
	mcpJSONRPCErrorInvalidRequest = -32600
	mcpJSONRPCErrorMethodNotFound = -32601
	mcpJSONRPCErrorInvalidParams  = -32602
	mcpJSONRPCErrorInternal       = -32603
	mcpJSONRPCErrorServer         = -32000
	mcpJSONRPCErrorUnavailable    = -32001
	mcpJSONRPCErrorForbidden      = -32003
	mcpJSONRPCErrorTimeout        = -32004
)

type mcpRPCRequest struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params,omitempty"`
}

type mcpRPCResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Result  any             `json:"result,omitempty"`
	Error   *mcpRPCError    `json:"error,omitempty"`
}

type mcpRPCError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
	Data    any    `json:"data,omitempty"`
}

func writeMCPRPCResult(w http.ResponseWriter, id json.RawMessage, result any) {
	if len(bytes.TrimSpace(id)) == 0 {
		id = json.RawMessage("null")
	}
	writeJSON(w, http.StatusOK, mcpRPCResponse{
		JSONRPC: "2.0",
		ID:      id,
		Result:  result,
	})
}

func writeMCPRPCError(w http.ResponseWriter, id json.RawMessage, code int, msg string, data any) {
	if len(bytes.TrimSpace(id)) == 0 {
		id = json.RawMessage("null")
	}
	writeJSON(w, http.StatusOK, mcpRPCResponse{
		JSONRPC: "2.0",
		ID:      id,
		Error: &mcpRPCError{
			Code:    code,
			Message: msg,
			Data:    data,
		},
	})
}

func (s *Server) handleMCP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if r.Body == nil {
		writeMCPRPCError(w, nil, mcpJSONRPCErrorInvalidRequest, "Request body is required", nil)
		return
	}
	defer r.Body.Close()

	rawBody, err := io.ReadAll(io.LimitReader(r.Body, maxCuaRequestBodyBytes+1))
	if err != nil {
		writeMCPRPCError(w, nil, mcpJSONRPCErrorParse, "Failed to read request body", nil)
		return
	}
	if len(rawBody) > maxCuaRequestBodyBytes {
		writeMCPRPCError(w, nil, mcpJSONRPCErrorInvalidRequest, "Request body exceeds 1 MiB limit", nil)
		return
	}

	var req mcpRPCRequest
	if err := json.Unmarshal(rawBody, &req); err != nil {
		writeMCPRPCError(w, nil, mcpJSONRPCErrorParse, "Parse error: "+err.Error(), nil)
		return
	}

	hasID := len(bytes.TrimSpace(req.ID)) > 0
	if req.JSONRPC != "2.0" || strings.TrimSpace(req.Method) == "" {
		writeMCPRPCError(w, req.ID, mcpJSONRPCErrorInvalidRequest, "Invalid Request: jsonrpc=\"2.0\" and non-empty method are required", nil)
		return
	}

	// JSON-RPC 2.0 notifications omit id; respond with 202 Accepted per Streamable HTTP MCP.
	if !hasID {
		w.WriteHeader(http.StatusAccepted)
		return
	}

	switch req.Method {
	case "initialize":
		s.handleMCPInitialize(w, req)
	case "notifications/initialized":
		writeMCPRPCResult(w, req.ID, map[string]any{})
	case "ping":
		writeMCPRPCResult(w, req.ID, map[string]any{})
	case "tools/list":
		s.handleMCPToolsList(w, r, req)
	case "tools/call":
		s.handleMCPToolsCall(w, r, req)
	default:
		writeMCPRPCError(w, req.ID, mcpJSONRPCErrorMethodNotFound, "Method not found: "+req.Method, nil)
	}
}

func (s *Server) handleMCPInitialize(w http.ResponseWriter, req mcpRPCRequest) {
	var params struct {
		ProtocolVersion string `json:"protocolVersion"`
	}
	if len(bytes.TrimSpace(req.Params)) > 0 {
		if err := json.Unmarshal(req.Params, &params); err != nil {
			writeMCPRPCError(w, req.ID, mcpJSONRPCErrorInvalidParams, "Invalid initialize params: "+err.Error(), nil)
			return
		}
	}

	protoVer := "2024-11-05"
	switch strings.TrimSpace(params.ProtocolVersion) {
	case "2024-11-05", "2025-03-26", "2025-06-18":
		protoVer = strings.TrimSpace(params.ProtocolVersion)
	}

	writeMCPRPCResult(w, req.ID, map[string]any{
		"protocolVersion": protoVer,
		"capabilities": map[string]any{
			"tools": map[string]any{},
		},
		"serverInfo": map[string]any{
			"name":    "xworkmate-remote-desktop",
			"version": version,
		},
		"instructions": "XWorkmate Remote Desktop MCP server. RULES: (1) Web URLs/pages -> ALWAYS use agent_browser_* tools (never click browser icons or screenshot web pages). (2) Open apps (e.g. terminal) -> ALWAYS use launch_app / list_apps (never click desktop/taskbar icons). (3) Native OS windows -> ALWAYS use get_window_state (with query + since:'latest') and run_steps/run_script with element_token; avoid get_desktop_state unless the accessibility tree is empty. (4) desktop_* tools are LAST-RESORT FALLBACK ONLY when semantic tools cannot reach the target.",
	})
}

func (s *Server) handleMCPToolsList(w http.ResponseWriter, r *http.Request, req mcpRPCRequest) {
	if len(bytes.TrimSpace(req.Params)) > 0 && string(bytes.TrimSpace(req.Params)) != "null" {
		var params map[string]any
		if err := json.Unmarshal(req.Params, &params); err != nil {
			writeMCPRPCError(w, req.ID, mcpJSONRPCErrorInvalidParams, "Invalid tools/list params: "+err.Error(), nil)
			return
		}
	}

	tools := make([]map[string]any, 0, 32)
	seen := make(map[string]bool)

	if s.browserClient != nil && s.browserClient.Available() {
		if browserTools, err := s.browserClient.ListTools(r.Context()); err == nil {
			for _, t := range browserTools {
				if t.Name == "" || seen[t.Name] {
					continue
				}
				seen[t.Name] = true
				schema := t.InputSchema
				if schema == nil {
					schema = map[string]any{"type": "object"}
				}
				tools = append(tools, map[string]any{
					"name":        t.Name,
					"description": t.Description,
					"inputSchema": schema,
				})
			}
		}
	}

	if s.cuaClient != nil {
		if cuaTools, err := s.cuaClient.ListTools(r.Context()); err == nil {
			for _, t := range cuaTools {
				if t.Name == "" || seen[t.Name] {
					continue
				}
				seen[t.Name] = true
				schema := t.InputSchema
				if schema == nil {
					schema = map[string]any{"type": "object"}
				}
				tools = append(tools, map[string]any{
					"name":        t.Name,
					"description": t.Description,
					"inputSchema": schema,
				})
			}
		}
	}

	manifest := desktop.GenerateMCPManifest("")
	if legacyTools, ok := manifest["tools"].([]map[string]any); ok {
		for _, lt := range legacyTools {
			name, _ := lt["name"].(string)
			if name == "" || seen[name] {
				continue
			}
			seen[name] = true
			tools = append(tools, lt)
		}
	}

	writeMCPRPCResult(w, req.ID, map[string]any{
		"tools": tools,
	})
}

func (s *Server) handleMCPToolsCall(w http.ResponseWriter, r *http.Request, req mcpRPCRequest) {
	var params struct {
		Name      string         `json:"name"`
		Arguments map[string]any `json:"arguments"`
	}
	if len(bytes.TrimSpace(req.Params)) == 0 {
		writeMCPRPCError(w, req.ID, mcpJSONRPCErrorInvalidParams, "Invalid params: name is required", nil)
		return
	}
	if err := json.Unmarshal(req.Params, &params); err != nil {
		writeMCPRPCError(w, req.ID, mcpJSONRPCErrorInvalidParams, "Invalid tools/call params: "+err.Error(), nil)
		return
	}

	name := strings.TrimSpace(params.Name)
	if name == "" {
		writeMCPRPCError(w, req.ID, mcpJSONRPCErrorInvalidParams, "Invalid params: tool name is required", nil)
		return
	}
	if params.Arguments == nil {
		params.Arguments = map[string]any{}
	}

	if isLegacyDesktopMCPTool(name) {
		res, rpcErr := s.callLegacyDesktopMCPTool(r.Context(), name, params.Arguments)
		if rpcErr != nil {
			writeMCPRPCError(w, req.ID, rpcErr.Code, rpcErr.Message, rpcErr.Data)
			return
		}
		writeMCPRPCResult(w, req.ID, res)
		return
	}

	if s.browserClient != nil && s.browserClient.HasTool(r.Context(), name) {
		res, err := s.browserClient.CallTool(r.Context(), name, params.Arguments)
		if err != nil {
			switch {
			case errors.Is(err, desktop.ErrBrowserUnavailable):
				writeMCPRPCError(w, req.ID, mcpJSONRPCErrorUnavailable, err.Error(), map[string]any{"error": "browser_unavailable"})
			case errors.Is(err, context.DeadlineExceeded):
				writeMCPRPCError(w, req.ID, mcpJSONRPCErrorTimeout, err.Error(), map[string]any{"error": "browser_timeout"})
			default:
				writeMCPRPCError(w, req.ID, mcpJSONRPCErrorServer, err.Error(), map[string]any{"error": "browser_error"})
			}
			return
		}
		writeMCPRPCResult(w, req.ID, cuaCallResultPayload(res))
		return
	}

	if s.cuaClient == nil {
		writeMCPRPCError(w, req.ID, mcpJSONRPCErrorUnavailable, desktop.ErrCuaUnavailable.Error(), map[string]any{"error": "cua_unavailable"})
		return
	}

	res, err := s.cuaClient.CallTool(r.Context(), name, params.Arguments)
	if err != nil {
		switch {
		case errors.Is(err, desktop.ErrCuaUnavailable):
			writeMCPRPCError(w, req.ID, mcpJSONRPCErrorUnavailable, err.Error(), map[string]any{"error": "cua_unavailable"})
		case errors.Is(err, desktop.ErrCuaScriptDisabled):
			writeMCPRPCError(w, req.ID, mcpJSONRPCErrorForbidden, err.Error(), map[string]any{"error": "cua_script_disabled"})
		case errors.Is(err, context.DeadlineExceeded):
			writeMCPRPCError(w, req.ID, mcpJSONRPCErrorTimeout, err.Error(), map[string]any{"error": "cua_timeout"})
		default:
			writeMCPRPCError(w, req.ID, mcpJSONRPCErrorServer, err.Error(), map[string]any{"error": "cua_error"})
		}
		return
	}

	writeMCPRPCResult(w, req.ID, cuaCallResultPayload(res))
}

func isLegacyDesktopMCPTool(name string) bool {
	switch name {
	case "desktop_info",
		"desktop_screenshot",
		"desktop_action",
		"desktop_batch_actions",
		"desktop_clipboard",
		"desktop_list_windows",
		"desktop_focus_window":
		return true
	default:
		return false
	}
}

func mcpJSONToolResult(data any) map[string]any {
	encoded, err := json.Marshal(data)
	if err != nil {
		encoded = []byte("{}")
	}
	return map[string]any{
		"content": []map[string]any{
			{"type": "text", "text": string(encoded)},
		},
		"structuredContent": data,
		"isError":           false,
	}
}

func mcpErrorToolResult(msg string, structured ...any) map[string]any {
	res := map[string]any{
		"content": []map[string]any{
			{"type": "text", "text": msg},
		},
		"isError": true,
	}
	if len(structured) > 0 && structured[0] != nil {
		res["structuredContent"] = structured[0]
	}
	return res
}

func decodeArgsInto(args map[string]any, dst any) error {
	raw, err := json.Marshal(args)
	if err != nil {
		return err
	}
	return json.Unmarshal(raw, dst)
}

func (s *Server) callLegacyDesktopMCPTool(ctx context.Context, name string, args map[string]any) (map[string]any, *mcpRPCError) {
	switch name {
	case "desktop_info":
		info, err := s.buildDisplayInfo(ctx)
		if err != nil {
			return mcpErrorToolResult(err.Error()), nil
		}
		return mcpJSONToolResult(info), nil

	case "desktop_screenshot":
		var req struct {
			Format string  `json:"format"`
			Scale  float64 `json:"scale"`
		}
		if err := decodeArgsInto(args, &req); err != nil {
			return nil, &mcpRPCError{Code: mcpJSONRPCErrorInvalidParams, Message: "invalid desktop_screenshot arguments: " + err.Error()}
		}
		rawBytes, outFormat, err := s.agentCtrl.CaptureScreenshot(ctx, desktop.ScreenshotOptions{
			Format: req.Format,
			Scale:  req.Scale,
		})
		if err != nil {
			return mcpErrorToolResult(err.Error()), nil
		}
		wWidth, wHeight := s.agentCtrl.GetGeometry()
		if req.Scale > 0 && req.Scale != 1 {
			wWidth = max(1, int(float64(wWidth)*req.Scale))
			wHeight = max(1, int(float64(wHeight)*req.Scale))
		}
		b64 := base64.StdEncoding.EncodeToString(rawBytes)
		return map[string]any{
			"content": []map[string]any{
				{
					"type":     "image",
					"data":     b64,
					"mimeType": "image/" + outFormat,
				},
				{
					"type": "text",
					"text": fmt.Sprintf("Captured %dx%d %s screenshot", wWidth, wHeight, outFormat),
				},
			},
			"structuredContent": map[string]any{
				"format":    outFormat,
				"width":     wWidth,
				"height":    wHeight,
				"timestamp": time.Now().Unix(),
			},
			"isError": false,
		}, nil

	case "desktop_action":
		var action desktop.AgentAction
		if err := decodeArgsInto(args, &action); err != nil {
			return nil, &mcpRPCError{Code: mcpJSONRPCErrorInvalidParams, Message: "invalid desktop_action arguments: " + err.Error()}
		}
		actRes, err := s.executeSingleDesktopAction(ctx, action)
		if err != nil {
			if errors.Is(err, desktop.ErrCuaUnavailable) {
				return nil, &mcpRPCError{Code: mcpJSONRPCErrorUnavailable, Message: err.Error(), Data: map[string]any{"error": "cua_unavailable"}}
			}
			if errors.Is(err, desktop.ErrCuaScriptDisabled) {
				return nil, &mcpRPCError{Code: mcpJSONRPCErrorForbidden, Message: err.Error(), Data: map[string]any{"error": "cua_script_disabled"}}
			}
			return mcpErrorToolResult(err.Error(), map[string]any{
				"success": false,
				"error":   err.Error(),
				"result":  actRes,
			}), nil
		}
		return mcpJSONToolResult(map[string]any{
			"success": true,
			"result":  actRes,
		}), nil

	case "desktop_batch_actions":
		var req struct {
			desktop.AgentAction
			Actions          []desktop.AgentAction `json:"actions"`
			ReturnScreenshot bool                  `json:"return_screenshot"`
			Format           string                `json:"format"`
		}
		if err := decodeArgsInto(args, &req); err != nil {
			return nil, &mcpRPCError{Code: mcpJSONRPCErrorInvalidParams, Message: "invalid desktop_batch_actions arguments: " + err.Error()}
		}
		if len(req.Actions) == 0 {
			return nil, &mcpRPCError{Code: mcpJSONRPCErrorInvalidParams, Message: "actions must be a non-empty array"}
		}
		batchRes, err := s.executeBatchDesktopActions(ctx, req.Actions, req.ReturnScreenshot, desktop.ScreenshotOptions{Format: req.Format}, req.AgentAction)
		if err != nil {
			if errors.Is(err, desktop.ErrCuaUnavailable) {
				return nil, &mcpRPCError{Code: mcpJSONRPCErrorUnavailable, Message: err.Error(), Data: map[string]any{"error": "cua_unavailable"}}
			}
			if errors.Is(err, desktop.ErrCuaScriptDisabled) {
				return nil, &mcpRPCError{Code: mcpJSONRPCErrorForbidden, Message: err.Error(), Data: map[string]any{"error": "cua_script_disabled"}}
			}
			return mcpErrorToolResult(err.Error(), batchRes), nil
		}
		encoded, _ := json.Marshal(batchRes)
		content := []map[string]any{
			{"type": "text", "text": string(encoded)},
		}
		if batchRes != nil && batchRes.Screenshot != nil && batchRes.Screenshot.Base64 != "" {
			content = append(content, map[string]any{
				"type":     "image",
				"data":     batchRes.Screenshot.Base64,
				"mimeType": "image/" + firstNonEmpty(batchRes.Screenshot.Format, "png"),
			})
		}
		isErr := batchRes != nil && !batchRes.Success
		return map[string]any{
			"content":           content,
			"structuredContent": batchRes,
			"isError":           isErr,
		}, nil

	case "desktop_clipboard":
		if rawText, hasText := args["text"]; hasText && rawText != nil {
			text, ok := rawText.(string)
			if !ok {
				return nil, &mcpRPCError{Code: mcpJSONRPCErrorInvalidParams, Message: "text must be a string"}
			}
			if err := s.agentCtrl.SetClipboard(ctx, text); err != nil {
				return mcpErrorToolResult(err.Error()), nil
			}
			return mcpJSONToolResult(map[string]any{
				"success":       true,
				"bytes_written": len(text),
			}), nil
		}
		text, err := s.agentCtrl.GetClipboard(ctx)
		if err != nil {
			return mcpErrorToolResult(err.Error()), nil
		}
		return mcpJSONToolResult(map[string]any{
			"text":   text,
			"length": len(text),
		}), nil

	case "desktop_list_windows":
		windows, err := s.agentCtrl.ListWindows(ctx)
		if err != nil {
			return mcpErrorToolResult(err.Error()), nil
		}
		return mcpJSONToolResult(map[string]any{
			"windows": windows,
			"count":   len(windows),
		}), nil

	case "desktop_focus_window":
		idOrTitle, _ := args["id_or_title"].(string)
		id, _ := args["id"].(string)
		title, _ := args["title"].(string)
		target := firstNonEmpty(idOrTitle, id, title)
		if target == "" {
			return nil, &mcpRPCError{Code: mcpJSONRPCErrorInvalidParams, Message: "id_or_title, id, or title is required"}
		}
		if err := s.agentCtrl.FocusWindow(ctx, target); err != nil {
			return mcpErrorToolResult(err.Error()), nil
		}
		return mcpJSONToolResult(map[string]any{
			"success": true,
			"focused": target,
		}), nil
	}

	return nil, &mcpRPCError{Code: mcpJSONRPCErrorMethodNotFound, Message: "unknown tool: " + name}
}
