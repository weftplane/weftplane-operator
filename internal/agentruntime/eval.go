package agentruntime

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
)

const maxEvalInferResponse = 16 << 20

type evalInput struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

type evalParams struct {
	Session struct {
		RunID       string `json:"runId"`
		WorkspaceID string `json:"workspaceId"`
		CaseID      string `json:"caseId"`
		Attempt     int    `json:"attempt"`
	} `json:"session"`
	Inputs []evalInput `json:"inputs"`
}

type evalToolCall struct {
	Name string         `json:"name"`
	Args map[string]any `json:"args"`
}

type evalUsage struct {
	InputTokens  int64 `json:"inputTokens"`
	OutputTokens int64 `json:"outputTokens"`
}

type evalResult struct {
	FinalOutput string         `json:"finalOutput"`
	ToolCalls   []evalToolCall `json:"toolCalls"`
	Usage       evalUsage      `json:"usage"`
}

func evalInvalidParams(message string) *rpcError {
	return &rpcError{Code: CodeInvalidParams, Message: message}
}

func evalFailed(message string) *rpcError {
	return &rpcError{Code: CodeInternalError, Message: message}
}

func (s *Server) evalInvoke(ctx context.Context, params json.RawMessage) (any, *rpcError) {
	var p evalParams
	if len(params) == 0 {
		return nil, evalInvalidParams("eval/invoke params are required")
	}
	if err := json.Unmarshal(params, &p); err != nil {
		return nil, evalInvalidParams("params are not valid JSON")
	}
	if strings.TrimSpace(p.Session.RunID) == "" {
		return nil, evalInvalidParams("session.runId is required")
	}
	if len(p.Inputs) == 0 {
		return nil, evalInvalidParams("inputs must be non-empty")
	}
	messages, err := evalInputMessages(p.Inputs)
	if err != nil {
		return nil, evalInvalidParams(err.Error())
	}
	if s.cfg.Model.Provider != "Gateway" {
		return nil, evalFailed("model egress unavailable: only provider Gateway is supported by this runtime")
	}
	resp, err := s.gatewayPost(ctx, messages, maxEvalInferResponse)
	if err != nil {
		return nil, evalFailed(err.Error())
	}
	if resp.status < http.StatusOK || resp.status >= http.StatusMultipleChoices {
		return nil, evalGatewayFailure(resp)
	}
	result, err := parseEvalResult(resp.body)
	if err != nil {
		return nil, evalFailed(err.Error())
	}
	return result, nil
}

func evalInputMessages(inputs []evalInput) ([]inferMessage, error) {
	out := make([]inferMessage, 0, len(inputs))
	for _, in := range inputs {
		if strings.TrimSpace(in.Content) == "" {
			continue
		}
		role := "user"
		if strings.EqualFold(strings.TrimSpace(in.Role), "assistant") {
			role = "assistant"
		}
		out = append(out, inferMessage{Role: role, Content: in.Content})
	}
	if len(out) == 0 {
		return nil, errors.New("inputs must contain at least one non-empty message")
	}
	return out, nil
}

// gatewayProblemSlug extracts the slug from an RFC 9457 problem type URI.
// Only the parsed type field is inspected; arbitrary response text never
// influences error classification.
func gatewayProblemSlug(body []byte) string {
	var problem struct {
		Type string `json:"type"`
	}
	if json.Unmarshal(body, &problem) != nil {
		return ""
	}
	slug := strings.TrimRight(strings.ToLower(strings.TrimSpace(problem.Type)), "/")
	if i := strings.LastIndexAny(slug, "/#"); i >= 0 {
		slug = slug[i+1:]
	}
	return slug
}

func gatewayBudgetDenied(resp *gatewayResponse) bool {
	if resp.status == http.StatusPaymentRequired {
		return true
	}
	switch gatewayProblemSlug(resp.body) {
	case "budget-exceeded", "cost-exceeded":
		return true
	default:
		return false
	}
}

func evalGatewayFailure(resp *gatewayResponse) *rpcError {
	if gatewayBudgetDenied(resp) {
		return &rpcError{
			Code:    CodeInternalError,
			Message: "budget denied: gateway rejected the request",
			Data:    map[string]string{"reason": "budget-denied"},
		}
	}
	switch gatewayProblemSlug(resp.body) {
	case "budget-unavailable":
		return evalFailed(fmt.Sprintf("model egress failed: gateway budget unavailable (status %d); retry later", resp.status))
	case "policy-unavailable":
		return evalFailed(fmt.Sprintf("model egress failed: gateway policy unavailable (status %d); retry later", resp.status))
	case "rate-limited":
		return evalFailed(fmt.Sprintf("model egress failed: gateway rate limited (status %d); retry later", resp.status))
	case "audience-not-granted":
		return evalFailed(fmt.Sprintf("model egress failed: gateway audience not granted (status %d)", resp.status))
	case "model-not-allowed":
		return evalFailed(fmt.Sprintf("model egress failed: gateway model not allowed (status %d)", resp.status))
	}
	return evalFailed(fmt.Sprintf("model egress failed: gateway returned status %d", resp.status))
}

func parseEvalResult(raw []byte) (*evalResult, error) {
	var top map[string]json.RawMessage
	if err := json.Unmarshal(raw, &top); err != nil || top == nil {
		return nil, errors.New("model egress failed: gateway response is not a JSON object")
	}
	text, _ := extractAssistantText(raw)
	toolCalls, err := extractEvalToolCalls(top)
	if err != nil {
		return nil, err
	}
	if toolCalls == nil {
		toolCalls = make([]evalToolCall, 0)
	}
	return &evalResult{
		FinalOutput: text,
		ToolCalls:   toolCalls,
		Usage:       extractEvalUsage(top),
	}, nil
}

func extractEvalToolCalls(top map[string]json.RawMessage) ([]evalToolCall, error) {
	calls := make([]evalToolCall, 0)
	if choicesRaw, ok := top["choices"]; ok {
		var choices []struct {
			Message json.RawMessage `json:"message"`
		}
		if err := json.Unmarshal(choicesRaw, &choices); err != nil {
			return nil, errors.New("model egress failed: gateway response carried malformed choices")
		}
		for _, c := range choices {
			parsed, err := toolCallsFromMessage(c.Message)
			if err != nil {
				return nil, err
			}
			calls = append(calls, parsed...)
		}
		return calls, nil
	}
	if msgRaw, ok := top["message"]; ok {
		parsed, err := toolCallsFromMessage(msgRaw)
		if err != nil {
			return nil, err
		}
		calls = append(calls, parsed...)
	}
	if contentRaw, ok := top["content"]; ok {
		parsed, err := toolCallsFromContent(contentRaw)
		if err != nil {
			return nil, err
		}
		calls = append(calls, parsed...)
	}
	return calls, nil
}

func toolCallsFromMessage(raw json.RawMessage) ([]evalToolCall, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return nil, nil
	}
	var msg struct {
		ToolCalls       json.RawMessage `json:"tool_calls"`
		ToolCallsCamel  json.RawMessage `json:"toolCalls"`
		FunctionCall    json.RawMessage `json:"function_call"`
		FunctionCallAlt json.RawMessage `json:"functionCall"`
	}
	if err := json.Unmarshal(trimmed, &msg); err != nil {
		return nil, errors.New("model egress failed: gateway response carried malformed assistant message")
	}
	out := make([]evalToolCall, 0)
	for _, listRaw := range []json.RawMessage{msg.ToolCalls, msg.ToolCallsCamel} {
		parsed, err := parseToolCallList(listRaw)
		if err != nil {
			return nil, err
		}
		out = append(out, parsed...)
	}
	for _, fnRaw := range []json.RawMessage{msg.FunctionCall, msg.FunctionCallAlt} {
		parsed, err := parseToolCallObject(fnRaw)
		if err != nil {
			return nil, err
		}
		if parsed != nil {
			out = append(out, *parsed)
		}
	}
	return out, nil
}

func parseToolCallList(raw json.RawMessage) ([]evalToolCall, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return nil, nil
	}
	var list []struct {
		Function  *toolFunction   `json:"function"`
		Name      string          `json:"name"`
		Arguments json.RawMessage `json:"arguments"`
		Input     json.RawMessage `json:"input"`
	}
	if err := json.Unmarshal(trimmed, &list); err != nil {
		return nil, errors.New("model egress failed: gateway response carried malformed tool_calls")
	}
	out := make([]evalToolCall, 0, len(list))
	for _, tc := range list {
		name, argsRaw := tc.Name, tc.Arguments
		if tc.Function != nil {
			name, argsRaw = tc.Function.Name, tc.Function.Arguments
		} else if len(argsRaw) == 0 {
			argsRaw = tc.Input
		}
		call, err := newEvalToolCall(name, argsRaw)
		if err != nil {
			return nil, err
		}
		out = append(out, call)
	}
	return out, nil
}

type toolFunction struct {
	Name      string          `json:"name"`
	Arguments json.RawMessage `json:"arguments"`
}

func parseToolCallObject(raw json.RawMessage) (*evalToolCall, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return nil, nil
	}
	var fn toolFunction
	if err := json.Unmarshal(trimmed, &fn); err != nil {
		return nil, errors.New("model egress failed: gateway response carried malformed function_call")
	}
	call, err := newEvalToolCall(fn.Name, fn.Arguments)
	if err != nil {
		return nil, err
	}
	return &call, nil
}

func newEvalToolCall(name string, argsRaw json.RawMessage) (evalToolCall, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		return evalToolCall{}, errors.New("model egress failed: gateway response carried a tool call without a name")
	}
	args, err := decodeToolArgs(argsRaw)
	if err != nil {
		return evalToolCall{}, err
	}
	return evalToolCall{Name: name, Args: args}, nil
}

func decodeToolArgs(raw json.RawMessage) (map[string]any, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return map[string]any{}, nil
	}
	var obj map[string]any
	if err := json.Unmarshal(trimmed, &obj); err == nil {
		if obj == nil {
			return map[string]any{}, nil
		}
		return obj, nil
	}
	var encoded string
	if err := json.Unmarshal(trimmed, &encoded); err == nil {
		encoded = strings.TrimSpace(encoded)
		if encoded == "" {
			return map[string]any{}, nil
		}
		if err := json.Unmarshal([]byte(encoded), &obj); err == nil {
			if obj == nil {
				return map[string]any{}, nil
			}
			return obj, nil
		}
	}
	return nil, errors.New("model egress failed: gateway response carried malformed tool call arguments")
}

func toolCallsFromContent(raw json.RawMessage) ([]evalToolCall, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || trimmed[0] != '[' {
		return nil, nil
	}
	var blocks []struct {
		Type  string          `json:"type"`
		Name  string          `json:"name"`
		Input json.RawMessage `json:"input"`
	}
	if err := json.Unmarshal(trimmed, &blocks); err != nil {
		return nil, errors.New("model egress failed: gateway response carried malformed content")
	}
	out := make([]evalToolCall, 0)
	for _, block := range blocks {
		if block.Type != "tool_use" {
			continue
		}
		call, err := newEvalToolCall(block.Name, block.Input)
		if err != nil {
			return nil, err
		}
		out = append(out, call)
	}
	return out, nil
}

func extractEvalUsage(top map[string]json.RawMessage) evalUsage {
	var usage evalUsage
	var haveInput, haveOutput bool
	if raw, ok := top["usage"]; ok {
		var m map[string]json.RawMessage
		if json.Unmarshal(raw, &m) == nil && m != nil {
			usage.InputTokens, haveInput = firstInt64(m, "prompt_tokens", "input_tokens", "inputTokens")
			usage.OutputTokens, haveOutput = firstInt64(m, "completion_tokens", "output_tokens", "outputTokens")
		}
	}
	if !haveInput {
		usage.InputTokens, _ = firstInt64(top, "prompt_tokens", "input_tokens", "inputTokens")
	}
	if !haveOutput {
		usage.OutputTokens, _ = firstInt64(top, "completion_tokens", "output_tokens", "outputTokens")
	}
	return usage
}

func firstInt64(m map[string]json.RawMessage, keys ...string) (int64, bool) {
	for _, key := range keys {
		raw, ok := m[key]
		if !ok {
			continue
		}
		var n int64
		if json.Unmarshal(raw, &n) == nil {
			return n, true
		}
		var f float64
		if json.Unmarshal(raw, &f) == nil {
			return int64(f), true
		}
	}
	return 0, false
}
