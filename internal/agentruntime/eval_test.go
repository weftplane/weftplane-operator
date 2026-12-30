package agentruntime

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"
)

type evalTestEnvelope struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Result  json.RawMessage `json:"result"`
	Error   *struct {
		Code    int            `json:"code"`
		Message string         `json:"message"`
		Data    map[string]any `json:"data"`
	} `json:"error"`
}

func decodeEvalEnvelope(t *testing.T, body []byte) evalTestEnvelope {
	t.Helper()
	var env evalTestEnvelope
	if err := json.Unmarshal(body, &env); err != nil {
		t.Fatalf("decode envelope %s: %v", body, err)
	}
	return env
}

func evalTestServer(t *testing.T, gwURL, tokenPath string) *Server {
	t.Helper()
	s := New(gatewayConfig(gwURL + "/v1"))
	s.tokenPath = func() string { return tokenPath }
	s.cfg.Model.Params["top_p"] = "0.9"
	return s
}

func TestEvalInvokeGatewaySuccessShapes(t *testing.T) {
	const (
		token = "lease-token-xyz"
		id    = "run-1:case-2:3"
	)
	params := func(inputs string) string {
		return `{"jsonrpc":"2.0","id":"` + id + `","method":"eval/invoke","params":{"session":{"runId":"run-1","workspaceId":"ws-1","caseId":"case-2","attempt":3},"inputs":` + inputs + `}}`
	}
	cases := []struct {
		name         string
		inputs       string
		gatewayBody  string
		wantOutput   string
		wantCalls    []evalToolCall
		wantUsage    evalUsage
		wantMessages []inferMessage
		wantKeys     int
	}{
		{
			name:        "openai text and usage",
			inputs:      `[{"role":"user","content":"question"},{"role":"assistant","content":"prior answer"},{"role":"system","content":"stay terse"},{"role":"","content":"   "}]`,
			gatewayBody: `{"choices":[{"message":{"content":"42"}}],"usage":{"prompt_tokens":11,"completion_tokens":7}}`,
			wantOutput:  "42",
			wantUsage:   evalUsage{InputTokens: 11, OutputTokens: 7},
			wantMessages: []inferMessage{
				{Role: "user", Content: "question"},
				{Role: "assistant", Content: "prior answer"},
				{Role: "user", Content: "stay terse"},
			},
			wantKeys: 6,
		},
		{
			name:        "anthropic text tool_use and usage",
			inputs:      `[{"role":"user","content":"look it up"}]`,
			gatewayBody: `{"content":[{"type":"text","text":"calling tool"},{"type":"tool_use","name":"lookup","input":{"q":"x","n":2}}],"usage":{"input_tokens":20,"output_tokens":5}}`,
			wantOutput:  "calling tool",
			wantCalls:   []evalToolCall{{Name: "lookup", Args: map[string]any{"q": "x", "n": float64(2)}}},
			wantUsage:   evalUsage{InputTokens: 20, OutputTokens: 5},
			wantMessages: []inferMessage{
				{Role: "user", Content: "look it up"},
			},
			wantKeys: 6,
		},
		{
			name:        "openai tool_calls decoded and camel usage",
			inputs:      `[{"role":"assistant","content":"context"},{"role":"user","content":"compute"}]`,
			gatewayBody: `{"choices":[{"message":{"content":null,"tool_calls":[{"type":"function","function":{"name":"calc","arguments":"{\"expr\":\"1+1\"}"}},{"function":{"name":"noop","arguments":"{}"}}]}}],"usage":{"inputTokens":3,"outputTokens":4}}`,
			wantOutput:  "",
			wantCalls: []evalToolCall{
				{Name: "calc", Args: map[string]any{"expr": "1+1"}},
				{Name: "noop", Args: map[string]any{}},
			},
			wantUsage: evalUsage{InputTokens: 3, OutputTokens: 4},
			wantMessages: []inferMessage{
				{Role: "assistant", Content: "context"},
				{Role: "user", Content: "compute"},
			},
			wantKeys: 6,
		},
		{
			name:        "no tool calls or usage yields empty array and zeroes",
			inputs:      `[{"role":"user","content":"plain"}]`,
			gatewayBody: `{"choices":[{"message":{"content":"plain answer"}}]}`,
			wantOutput:  "plain answer",
			wantUsage:   evalUsage{},
			wantMessages: []inferMessage{
				{Role: "user", Content: "plain"},
			},
			wantKeys: 6,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			requests := make(chan []byte, 1)
			gw := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodPost || r.URL.Path != "/v1/infer" {
					t.Errorf("gateway got %s %s", r.Method, r.URL.Path)
				}
				if r.Header.Get("Content-Type") != "application/json" || r.Header.Get("Authorization") != "Bearer "+token {
					t.Errorf("gateway headers: %v", r.Header)
				}
				raw, _ := io.ReadAll(r.Body)
				requests <- raw
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(tc.gatewayBody))
			}))
			defer gw.Close()

			s := evalTestServer(t, gw.URL, writeToken(t, token+"\n"))
			rec := rpc(t, s, params(tc.inputs))
			if rec.Code != http.StatusOK {
				t.Fatalf("status = %d body %s", rec.Code, rec.Body.String())
			}
			if got := rec.Header().Get("Content-Type"); got != "application/json" {
				t.Errorf("response content-type = %q", got)
			}
			env := decodeEvalEnvelope(t, rec.Body.Bytes())
			if env.JSONRPC != "2.0" || string(bytes.TrimSpace(env.ID)) != strconv.Quote(id) {
				t.Fatalf("envelope = %s", rec.Body.String())
			}
			if env.Error != nil {
				t.Fatalf("unexpected error: %+v", env.Error)
			}
			var rawResult map[string]json.RawMessage
			if err := json.Unmarshal(env.Result, &rawResult); err != nil {
				t.Fatalf("result decode %s: %v", env.Result, err)
			}
			for _, key := range []string{"finalOutput", "toolCalls", "usage"} {
				if _, ok := rawResult[key]; !ok {
					t.Errorf("result missing %q: %s", key, env.Result)
				}
			}
			var got evalResult
			if err := json.Unmarshal(env.Result, &got); err != nil {
				t.Fatalf("result %s: %v", env.Result, err)
			}
			if got.FinalOutput != tc.wantOutput || got.Usage != tc.wantUsage {
				t.Errorf("result = %+v, want output=%q usage=%+v", got, tc.wantOutput, tc.wantUsage)
			}
			if got.ToolCalls == nil {
				t.Errorf("toolCalls must be an array, got null")
			}
			if len(tc.wantCalls) == 0 {
				if len(got.ToolCalls) != 0 {
					t.Errorf("toolCalls = %+v, want empty", got.ToolCalls)
				}
				if string(bytes.TrimSpace(rawResult["toolCalls"])) != "[]" {
					t.Errorf("toolCalls JSON = %s, want []", rawResult["toolCalls"])
				}
			} else if !reflect.DeepEqual(got.ToolCalls, tc.wantCalls) {
				t.Errorf("toolCalls = %+v, want %+v", got.ToolCalls, tc.wantCalls)
			}

			var rawWire []byte
			select {
			case rawWire = <-requests:
			default:
				t.Fatal("gateway was not called")
			}
			var rawKeys map[string]json.RawMessage
			if err := json.Unmarshal(rawWire, &rawKeys); err != nil {
				t.Fatalf("wire request: %v", err)
			}
			if len(rawKeys) != tc.wantKeys {
				t.Errorf("wire keys = %v, want %d keys", rawKeys, tc.wantKeys)
			}
			var wire struct {
				Model       string         `json:"model"`
				System      string         `json:"system"`
				Messages    []inferMessage `json:"messages"`
				MaxTokens   int            `json:"maxTokens"`
				Temperature *float64       `json:"temperature"`
				TopP        *float64       `json:"topP"`
			}
			dec := json.NewDecoder(bytes.NewReader(rawWire))
			dec.DisallowUnknownFields()
			if err := dec.Decode(&wire); err != nil {
				t.Fatalf("wire request schema: %v\n%s", err, rawWire)
			}
			if wire.Model != "claude-haiku-5-5" || wire.System != "Be helpful." || wire.MaxTokens != 128 {
				t.Errorf("wire request = %+v", wire)
			}
			if wire.Temperature == nil || *wire.Temperature != 0.2 || wire.TopP == nil || *wire.TopP != 0.9 {
				t.Errorf("sampling params = temp=%v topP=%v", wire.Temperature, wire.TopP)
			}
			if !reflect.DeepEqual(wire.Messages, tc.wantMessages) {
				t.Errorf("messages = %+v, want %+v", wire.Messages, tc.wantMessages)
			}
		})
	}
}

func TestEvalInvokeBudgetDeniedAndSanitizedErrors(t *testing.T) {
	const token = "lease-token-xyz"
	cases := []struct {
		name        string
		status      int
		body        string
		wantBudget  bool
		wantMessage string
		wantAbsent  string
	}{
		{
			name:       "429 budget-exceeded slug",
			status:     http.StatusTooManyRequests,
			body:       `{"type":"https://weftplane.io/problems/budget-exceeded","title":"Budget exceeded","status":429,"detail":"provider-secret-value","requestId":"req-1","details":{"scope":"workspace"}}`,
			wantBudget: true,
		},
		{
			name:       "402 cost-exceeded slug",
			status:     http.StatusPaymentRequired,
			body:       `{"type":"https://weftplane.io/problems/cost-exceeded","title":"Cost budget exceeded","status":402,"detail":"provider-secret-value"}`,
			wantBudget: true,
		},
		{
			name:       "402 without problem type still budget denied",
			status:     http.StatusPaymentRequired,
			body:       `{"detail":"provider-secret-value"}`,
			wantBudget: true,
		},
		{
			name:        "403 audience-not-granted is not budget",
			status:      http.StatusForbidden,
			body:        `{"type":"https://weftplane.io/problems/audience-not-granted","title":"Audience not granted","status":403,"detail":"provider-secret-value budget denied"}`,
			wantMessage: "gateway audience not granted (status 403)",
			wantAbsent:  "budget denied",
		},
		{
			name:        "403 model-not-allowed is not budget",
			status:      http.StatusForbidden,
			body:        `{"type":"https://weftplane.io/problems/model-not-allowed","title":"Model not allowed","status":403,"detail":"provider-secret-value"}`,
			wantMessage: "gateway model not allowed (status 403)",
			wantAbsent:  "budget denied",
		},
		{
			name:        "429 rate-limited is not budget",
			status:      http.StatusTooManyRequests,
			body:        `{"type":"https://weftplane.io/problems/rate-limited","title":"Rate limited","status":429,"detail":"provider-secret-value"}`,
			wantMessage: "gateway rate limited (status 429)",
			wantAbsent:  "budget denied",
		},
		{
			name:        "429 policy-unavailable is not budget",
			status:      http.StatusTooManyRequests,
			body:        `{"type":"https://weftplane.io/problems/policy-unavailable","title":"Policy unavailable","status":429,"detail":"provider-secret-value","details":{"retryAfterSeconds":10}}`,
			wantMessage: "gateway policy unavailable (status 429)",
			wantAbsent:  "budget denied",
		},
		{
			name:        "429 budget-unavailable is retryable, not budget denied",
			status:      http.StatusTooManyRequests,
			body:        `{"type":"https://weftplane.io/problems/budget-unavailable","title":"Budget unavailable","status":429,"detail":"provider-secret-value","details":{"retryAfterSeconds":5}}`,
			wantMessage: "gateway budget unavailable (status 429); retry later",
			wantAbsent:  "budget denied",
		},
		{
			name:        "other upstream error sanitized",
			status:      http.StatusInternalServerError,
			body:        `{"type":"https://weftplane.io/problems/provider-secret-value","detail":"provider-secret-value","echo":"` + token + `"}`,
			wantMessage: "gateway returned status 500",
			wantAbsent:  "provider-secret-value",
		},
		{
			name:        "malformed 429 is not budget denied",
			status:      http.StatusTooManyRequests,
			body:        `not-json provider-secret-value ` + token,
			wantMessage: "gateway returned status 429",
			wantAbsent:  "budget denied",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			gw := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(tc.body))
			}))
			defer gw.Close()

			s := evalTestServer(t, gw.URL, writeToken(t, token))
			rec := rpc(t, s, `{"jsonrpc":"2.0","id":7,"method":"eval/invoke","params":{"session":{"runId":"r1"},"inputs":[{"role":"user","content":"hi"}]}}`)
			if rec.Code != http.StatusOK {
				t.Fatalf("status = %d", rec.Code)
			}
			env := decodeEvalEnvelope(t, rec.Body.Bytes())
			if env.Error == nil {
				t.Fatalf("want error, got %s", rec.Body.String())
			}
			if env.Error.Code != CodeInternalError {
				t.Errorf("code = %d, want %d", env.Error.Code, CodeInternalError)
			}
			if tc.wantBudget {
				if !strings.HasPrefix(strings.ToLower(env.Error.Message), "budget denied") {
					t.Errorf("message = %q, want budget denied prefix", env.Error.Message)
				}
				if env.Error.Data["reason"] != "budget-denied" {
					t.Errorf("data = %+v, want reason budget-denied", env.Error.Data)
				}
			} else {
				if !strings.Contains(env.Error.Message, tc.wantMessage) {
					t.Errorf("message = %q, want %q", env.Error.Message, tc.wantMessage)
				}
				if env.Error.Data != nil {
					t.Errorf("non-budget error carries data: %+v", env.Error.Data)
				}
				if tc.wantAbsent != "" && strings.Contains(strings.ToLower(env.Error.Message), strings.ToLower(tc.wantAbsent)) {
					t.Errorf("message = %q, must not contain %q", env.Error.Message, tc.wantAbsent)
				}
			}
			body := rec.Body.String()
			if strings.Contains(body, "provider-secret-value") || strings.Contains(body, token) || strings.Contains(body, gw.URL) {
				t.Errorf("error leaks upstream details: %s", body)
			}
		})
	}
}

func TestEvalInvokeFailsClosedWithoutEgress(t *testing.T) {
	const token = "lease-token-xyz"
	cases := []struct {
		name    string
		setup   func(t *testing.T, s *Server)
		wantMsg string
	}{
		{
			name: "missing token",
			setup: func(t *testing.T, s *Server) {
				s.tokenPath = func() string { return filepath.Join(t.TempDir(), "missing") }
			},
			wantMsg: "no gateway lease token",
		},
		{
			name: "malformed token spaces",
			setup: func(t *testing.T, s *Server) {
				path := writeToken(t, "bad token\n")
				s.tokenPath = func() string { return path }
			},
			wantMsg: "lease token is malformed",
		},
		{
			name: "empty token",
			setup: func(t *testing.T, s *Server) {
				path := writeToken(t, " \n")
				s.tokenPath = func() string { return path }
			},
			wantMsg: "lease token is malformed",
		},
		{
			name: "gateway endpoint unset",
			setup: func(t *testing.T, s *Server) {
				s.cfg.Model.BaseURL = ""
				s.tokenPath = func() string { return writeToken(t, token) }
			},
			wantMsg: "gateway endpoint is not configured",
		},
		{
			name: "gateway endpoint invalid",
			setup: func(t *testing.T, s *Server) {
				s.cfg.Model.BaseURL = "http://gw/v1?x=1"
				s.tokenPath = func() string { return writeToken(t, token) }
			},
			wantMsg: "gateway endpoint is invalid",
		},
		{
			name: "non-gateway provider",
			setup: func(t *testing.T, s *Server) {
				s.cfg.Model.Provider = "Anthropic"
				s.tokenPath = func() string { return writeToken(t, token) }
			},
			wantMsg: "only provider Gateway is supported",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			hits := make(chan []byte, 1)
			gw := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				raw, _ := io.ReadAll(r.Body)
				hits <- raw
				w.WriteHeader(http.StatusOK)
			}))
			defer gw.Close()

			s := evalTestServer(t, gw.URL, writeToken(t, token))
			tc.setup(t, s)
			rec := rpc(t, s, `{"jsonrpc":"2.0","id":1,"method":"eval/invoke","params":{"session":{"runId":"r1"},"inputs":[{"role":"user","content":"hi"}]}}`)
			env := decodeEvalEnvelope(t, rec.Body.Bytes())
			if env.Error == nil || env.Error.Code != CodeInternalError {
				t.Fatalf("want internal error, got %s", rec.Body.String())
			}
			if !strings.Contains(env.Error.Message, tc.wantMsg) {
				t.Errorf("message = %q, want %q", env.Error.Message, tc.wantMsg)
			}
			if strings.Contains(rec.Body.String(), token) || strings.Contains(rec.Body.String(), "http") {
				t.Errorf("diagnostic leaks token or target: %s", rec.Body.String())
			}
			select {
			case raw := <-hits:
				t.Errorf("gateway was called despite fail-closed config: %s", raw)
			default:
			}
		})
	}
}

func TestEvalInvokeInvalidParams(t *testing.T) {
	const token = "lease-token-xyz"
	hits := make(chan []byte, 1)
	gw := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		hits <- raw
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"ok"}}]}`))
	}))
	defer gw.Close()
	s := evalTestServer(t, gw.URL, writeToken(t, token))

	cases := []struct {
		name string
		body string
	}{
		{"missing params", `{"jsonrpc":"2.0","id":1,"method":"eval/invoke"}`},
		{"empty params", `{"jsonrpc":"2.0","id":1,"method":"eval/invoke","params":{}}`},
		{"params wrong type", `{"jsonrpc":"2.0","id":1,"method":"eval/invoke","params":"bad"}`},
		{"missing runId", `{"jsonrpc":"2.0","id":1,"method":"eval/invoke","params":{"session":{"workspaceId":"w"},"inputs":[{"role":"user","content":"hi"}]}}`},
		{"blank runId", `{"jsonrpc":"2.0","id":1,"method":"eval/invoke","params":{"session":{"runId":"   "},"inputs":[{"role":"user","content":"hi"}]}}`},
		{"empty inputs", `{"jsonrpc":"2.0","id":1,"method":"eval/invoke","params":{"session":{"runId":"r1"},"inputs":[]}}`},
		{"inputs wrong type", `{"jsonrpc":"2.0","id":1,"method":"eval/invoke","params":{"session":{"runId":"r1"},"inputs":"hi"}}`},
		{"blank inputs", `{"jsonrpc":"2.0","id":1,"method":"eval/invoke","params":{"session":{"runId":"r1"},"inputs":[{"role":"user","content":"   "}]}}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec := rpc(t, s, tc.body)
			if rec.Code != http.StatusOK {
				t.Fatalf("status = %d", rec.Code)
			}
			env := decodeEvalEnvelope(t, rec.Body.Bytes())
			if env.Error == nil || env.Error.Code != CodeInvalidParams {
				t.Fatalf("want -32602, got %s", rec.Body.String())
			}
			if len(env.Result) != 0 && string(env.Result) != "null" {
				t.Errorf("invalid params carried result: %s", env.Result)
			}
		})
	}
	select {
	case raw := <-hits:
		t.Errorf("gateway called for invalid params: %s", raw)
	default:
	}
}

func TestEvalInvokeMalformedGatewayPayloads(t *testing.T) {
	const token = "lease-token-xyz"
	cases := []struct {
		name string
		body string
	}{
		{"not json", `not json`},
		{"choices wrong type", `{"choices":"bad"}`},
		{"tool call missing name", `{"choices":[{"message":{"tool_calls":[{"function":{"name":"","arguments":"{}"}}]}}]}`},
		{"malformed arguments", `{"choices":[{"message":{"tool_calls":[{"function":{"name":"calc","arguments":"{bad"}}]}}]}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			gw := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = w.Write([]byte(tc.body))
			}))
			defer gw.Close()
			s := evalTestServer(t, gw.URL, writeToken(t, token))
			rec := rpc(t, s, `{"jsonrpc":"2.0","id":1,"method":"eval/invoke","params":{"session":{"runId":"r1"},"inputs":[{"role":"user","content":"hi"}]}}`)
			env := decodeEvalEnvelope(t, rec.Body.Bytes())
			if env.Error == nil || env.Error.Code != CodeInternalError {
				t.Fatalf("want internal error, got %s", rec.Body.String())
			}
			if strings.Contains(rec.Body.String(), token) || strings.Contains(rec.Body.String(), gw.URL) {
				t.Errorf("error leaks token or target: %s", rec.Body.String())
			}
		})
	}
}

func TestUnknownMethodStillMethodNotFound(t *testing.T) {
	s := testServer(t)
	rec := rpc(t, s, `{"jsonrpc":"2.0","id":1,"method":"no/such/method"}`)
	env := decodeEvalEnvelope(t, rec.Body.Bytes())
	if env.Error == nil || env.Error.Code != CodeMethodNotFound {
		t.Fatalf("unknown method = %s, want -32601", rec.Body.String())
	}
}

func TestEvalInvokeDoesNotTouchA2ATasks(t *testing.T) {
	const token = "lease-token-xyz"
	requests := make(chan []byte, 4)
	gw := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		requests <- raw
		w.Header().Set("Content-Type", "application/json")
		if bytes.Contains(raw, []byte("a2a-question")) {
			_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"a2a-answer"}}]}`))
			return
		}
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"eval-answer"}}]}`))
	}))
	defer gw.Close()

	s := evalTestServer(t, gw.URL, writeToken(t, token))
	s.newID = func() string { return "fixed-id" }
	s.now = func() time.Time { return time.Date(2026, 12, 28, 0, 0, 0, 0, time.UTC) }

	task := sendText(t, s, "a2a-question")
	if task.Status.State != TaskStateCompleted || len(task.History) != 2 {
		t.Fatalf("a2a task = %+v", task)
	}
	a2aRequest := <-requests
	if !bytes.Contains(a2aRequest, []byte("a2a-question")) {
		t.Fatalf("a2a gateway request = %s", a2aRequest)
	}

	for i, input := range []string{
		`[{"role":"user","content":"eval-one"}]`,
		`[{"role":"user","content":"eval-two-user"},{"role":"assistant","content":"eval-two-assistant"}]`,
	} {
		body := `{"jsonrpc":"2.0","id":"` + strconv.Itoa(i) + `","method":"eval/invoke","params":{"session":{"runId":"run-` + strconv.Itoa(i) + `","workspaceId":"ws","caseId":"case","attempt":` + strconv.Itoa(i) + `},"inputs":` + input + `}}`
		rec := rpc(t, s, body)
		env := decodeEvalEnvelope(t, rec.Body.Bytes())
		if env.Error != nil {
			t.Fatalf("eval %d error: %+v", i, env.Error)
		}
		var got evalResult
		if err := json.Unmarshal(env.Result, &got); err != nil {
			t.Fatalf("eval %d result: %v", i, err)
		}
		if got.FinalOutput != "eval-answer" {
			t.Errorf("eval %d finalOutput = %q", i, got.FinalOutput)
		}

		evalRequest := <-requests
		var wire struct {
			Messages []inferMessage `json:"messages"`
		}
		if err := json.Unmarshal(evalRequest, &wire); err != nil {
			t.Fatalf("eval %d gateway request: %v", i, err)
		}
		var want []inferMessage
		if err := json.Unmarshal([]byte(input), &want); err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(wire.Messages, want) {
			t.Errorf("eval %d messages = %+v, want %+v", i, wire.Messages, want)
		}
		if bytes.Contains(evalRequest, []byte("a2a-question")) || bytes.Contains(evalRequest, []byte("a2a-answer")) {
			t.Errorf("eval %d gateway request carried A2A task history: %s", i, evalRequest)
		}
		if i == 1 && bytes.Contains(evalRequest, []byte("eval-one")) {
			t.Errorf("second eval carried prior eval input: %s", evalRequest)
		}
	}

	s.mu.Lock()
	taskCount := len(s.tasks)
	s.mu.Unlock()
	if taskCount != 1 {
		t.Fatalf("eval calls created tasks: count=%d", taskCount)
	}
	rec := rpc(t, s, `{"jsonrpc":"2.0","id":2,"method":"tasks/get","params":{"id":"`+task.ID+`"}}`)
	var got struct {
		Result *Task `json:"result"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("tasks/get: %v", err)
	}
	if got.Result == nil || got.Result.Status.State != TaskStateCompleted || len(got.Result.History) != 2 {
		t.Fatalf("a2a task mutated after evals: %+v", got.Result)
	}
	if text := messageText(t, got.Result.Status.Message); text != "a2a-answer" {
		t.Errorf("a2a status message = %q", text)
	}
	if text := messageText(t, &got.Result.History[0]); text != "a2a-question" {
		t.Errorf("a2a history[0] = %q", text)
	}
}
