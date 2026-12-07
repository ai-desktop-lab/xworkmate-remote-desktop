package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"

	"github.com/ai-workspace-lab/xworkmate-remote-desktop/server/desktop"
)

const maxCuaRequestBodyBytes = 1 << 20

type cuaToolResponse struct {
	Content           []map[string]any `json:"content,omitempty"`
	StructuredContent any              `json:"structuredContent,omitempty"`
	IsError           bool             `json:"isError,omitempty"`
}

func cuaCallResultPayload(res *desktop.CuaCallResult) cuaToolResponse {
	if res == nil {
		return cuaToolResponse{}
	}
	return cuaToolResponse{
		Content:           res.Content,
		StructuredContent: res.StructuredContent,
		IsError:           res.IsError,
	}
}

func writeCuaUnavailable(w http.ResponseWriter, msg string, statusPayload ...desktop.CuaStatus) {
	if strings.TrimSpace(msg) == "" {
		msg = desktop.ErrCuaUnavailable.Error()
	}
	body := map[string]any{
		"authenticated": false,
		"error":         "cua_unavailable",
		"error_detail": map[string]any{
			"code":      "cua_unavailable",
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

func writeCuaError(w http.ResponseWriter, err error) {
	switch {
	case err == nil:
		return
	case errors.Is(err, desktop.ErrCuaUnavailable):
		writeCuaUnavailable(w, err.Error())
	case errors.Is(err, desktop.ErrCuaScriptDisabled):
		writeJSONError(w, http.StatusForbidden, "cua_script_disabled", err.Error())
	case errors.Is(err, context.DeadlineExceeded):
		writeJSONError(w, http.StatusGatewayTimeout, "cua_timeout", err.Error())
	default:
		writeJSONError(w, http.StatusBadGateway, "cua_error", err.Error())
	}
}

func readJSONObjectBody(w http.ResponseWriter, r *http.Request) (map[string]any, bool) {
	if r.Body == nil {
		writeJSONError(w, http.StatusBadRequest, "invalid_json", "Request body is required")
		return nil, false
	}
	defer r.Body.Close()

	rawBody, err := io.ReadAll(io.LimitReader(r.Body, maxCuaRequestBodyBytes+1))
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, "bad_request", "Failed to read request body")
		return nil, false
	}
	if len(rawBody) > maxCuaRequestBodyBytes {
		writeJSONError(w, http.StatusRequestEntityTooLarge, "body_too_large", "Request body exceeds 1 MiB limit")
		return nil, false
	}
	if len(bytes.TrimSpace(rawBody)) == 0 {
		writeJSONError(w, http.StatusBadRequest, "invalid_json", "Request body must be a JSON object")
		return nil, false
	}

	var payload map[string]any
	if err := json.Unmarshal(rawBody, &payload); err != nil || payload == nil {
		writeJSONError(w, http.StatusBadRequest, "invalid_json", "Failed to parse JSON object body")
		return nil, false
	}
	return payload, true
}

func (s *Server) handleCuaStatus(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if s.cuaClient == nil {
		writeCuaUnavailable(w, desktop.ErrCuaUnavailable.Error())
		return
	}
	status := s.cuaClient.Status(r.Context())
	if !status.Available {
		writeCuaUnavailable(w, firstNonEmpty(status.Error, desktop.ErrCuaUnavailable.Error()), status)
		return
	}
	writeJSON(w, http.StatusOK, status)
}

func (s *Server) handleCuaTools(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if s.cuaClient == nil {
		writeCuaUnavailable(w, desktop.ErrCuaUnavailable.Error())
		return
	}
	tools, err := s.cuaClient.ListTools(r.Context())
	if err != nil {
		writeCuaError(w, err)
		return
	}
	if tools == nil {
		tools = []desktop.CuaTool{}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"tools": tools,
		"count": len(tools),
	})
}

func (s *Server) handleCuaObserve(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	payload, ok := readJSONObjectBody(w, r)
	if !ok {
		return
	}
	if s.cuaClient == nil {
		writeCuaUnavailable(w, desktop.ErrCuaUnavailable.Error())
		return
	}
	res, err := s.cuaClient.Observe(r.Context(), payload)
	if err != nil {
		writeCuaError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, cuaCallResultPayload(res))
}

func (s *Server) handleCuaSteps(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	payload, ok := readJSONObjectBody(w, r)
	if !ok {
		return
	}
	steps, hasSteps := payload["steps"].([]any)
	if !hasSteps || len(steps) == 0 {
		writeJSONError(w, http.StatusBadRequest, "missing_steps", "steps must be a non-empty array")
		return
	}
	if s.cuaClient == nil {
		writeCuaUnavailable(w, desktop.ErrCuaUnavailable.Error())
		return
	}
	res, err := s.cuaClient.RunSteps(r.Context(), payload)
	if err != nil {
		writeCuaError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, cuaCallResultPayload(res))
}

func (s *Server) handleCuaScript(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	payload, ok := readJSONObjectBody(w, r)
	if !ok {
		return
	}
	script, _ := payload["script"].(string)
	if strings.TrimSpace(script) == "" {
		writeJSONError(w, http.StatusBadRequest, "missing_script", "script must be a non-empty string")
		return
	}
	if s.cuaClient == nil {
		writeCuaUnavailable(w, desktop.ErrCuaUnavailable.Error())
		return
	}
	res, err := s.cuaClient.RunScript(r.Context(), payload)
	if err != nil {
		writeCuaError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, cuaCallResultPayload(res))
}

func (s *Server) handleCuaVerify(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	payload, ok := readJSONObjectBody(w, r)
	if !ok {
		return
	}
	expect, hasExpect := payload["expect"].([]any)
	if !hasExpect || len(expect) == 0 {
		writeJSONError(w, http.StatusBadRequest, "missing_expect", "expect must be a non-empty array")
		return
	}
	if s.cuaClient == nil {
		writeCuaUnavailable(w, desktop.ErrCuaUnavailable.Error())
		return
	}
	res, err := s.cuaClient.VerifyState(r.Context(), payload)
	if err != nil {
		writeCuaError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, cuaCallResultPayload(res))
}

func (s *Server) handleCuaCall(w http.ResponseWriter, r *http.Request) {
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

	if s.cuaClient == nil {
		writeCuaUnavailable(w, desktop.ErrCuaUnavailable.Error())
		return
	}
	res, err := s.cuaClient.CallTool(r.Context(), toolName, args)
	if err != nil {
		writeCuaError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, cuaCallResultPayload(res))
}
