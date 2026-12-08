package main

import (
	"context"
	"errors"
	"net/http"
	"strings"

	"github.com/ai-workspace-lab/xworkmate-remote-desktop/server/desktop"
)

func writeBrowserUnavailable(w http.ResponseWriter, msg string, statusPayload ...desktop.BrowserStatus) {
	if strings.TrimSpace(msg) == "" {
		msg = desktop.ErrBrowserUnavailable.Error()
	}
	body := map[string]any{
		"error": "browser_unavailable",
		"error_detail": map[string]any{
			"code":      "browser_unavailable",
			"message":   msg,
			"retryable": true,
		},
		"message": msg,
	}
	if len(statusPayload) > 0 {
		body["status"] = statusPayload[0]
	}
	writeJSON(w, http.StatusServiceUnavailable, body)
}

func writeBrowserError(w http.ResponseWriter, err error) {
	switch {
	case err == nil:
		return
	case errors.Is(err, desktop.ErrBrowserUnavailable):
		writeBrowserUnavailable(w, err.Error())
	case errors.Is(err, context.DeadlineExceeded):
		writeJSONError(w, http.StatusGatewayTimeout, "browser_timeout", err.Error())
	default:
		writeJSONError(w, http.StatusBadGateway, "browser_error", err.Error())
	}
}

func (s *Server) handleBrowserStatus(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if s.browserClient == nil {
		writeBrowserUnavailable(w, desktop.ErrBrowserUnavailable.Error())
		return
	}
	status := s.browserClient.Status(r.Context())
	if !status.Available {
		writeBrowserUnavailable(w, firstNonEmpty(status.Error, desktop.ErrBrowserUnavailable.Error()), status)
		return
	}
	writeJSON(w, http.StatusOK, status)
}

func (s *Server) handleBrowserTools(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if s.browserClient == nil {
		writeBrowserUnavailable(w, desktop.ErrBrowserUnavailable.Error())
		return
	}
	tools, err := s.browserClient.ListTools(r.Context())
	if err != nil {
		writeBrowserError(w, err)
		return
	}
	if tools == nil {
		tools = []desktop.CuaTool{}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"backend": s.browserClient.Capabilities().Backend,
		"tools":   tools,
		"count":   len(tools),
	})
}

func (s *Server) handleBrowserCall(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	payload, ok := readJSONObjectBody(w, r)
	if !ok {
		return
	}
	toolStr, _ := payload["tool"].(string)
	nameStr, _ := payload["name"].(string)
	toolName := firstNonEmpty(toolStr, nameStr)
	if toolName == "" {
		writeJSONError(w, http.StatusBadRequest, "missing_tool", "tool is required")
		return
	}

	var args map[string]any
	if rawArgs, exists := payload["arguments"]; exists && rawArgs != nil {
		typedArgs, valid := rawArgs.(map[string]any)
		if !valid {
			writeJSONError(w, http.StatusBadRequest, "invalid_arguments", "arguments must be a JSON object")
			return
		}
		args = typedArgs
	} else {
		args = map[string]any{}
	}

	if s.browserClient == nil {
		writeBrowserUnavailable(w, desktop.ErrBrowserUnavailable.Error())
		return
	}
	res, err := s.browserClient.CallTool(r.Context(), toolName, args)
	if err != nil {
		writeBrowserError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, cuaCallResultPayload(res))
}
