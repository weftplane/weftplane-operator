package agentruntime

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/weftplane/weftplane-operator/internal/agentcfg"
)

func gatewayConfig(endpoint string) agentcfg.Config {
	return agentcfg.Config{
		Name:         "helper",
		URL:          "http://wp-r1.agents.svc",
		Instructions: "Be helpful.",
		Model: agentcfg.Model{
			Provider: "Gateway",
			Model:    "claude-haiku-5-5",
			BaseURL:  endpoint,
			Params:   map[string]string{"max_tokens": "128", "temperature": "0.2"},
		},
	}
}

func writeToken(t *testing.T, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func sendText(t *testing.T, s *Server, text string) *Task {
	t.Helper()
	payload, err := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      1,
		"method":  "message/send",
		"params": map[string]any{
			"message": map[string]any{
				"role":      "user",
				"parts":     []map[string]any{{"kind": "text", "text": text}},
				"messageId": "m1",
				"kind":      "message",
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	rec := rpc(t, s, string(payload))
	var resp struct {
		Result *Task `json:"result"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode response %s: %v", rec.Body.String(), err)
	}
	if resp.Result == nil {
		t.Fatalf("no task in response: %s", rec.Body.String())
	}
	return resp.Result
}

func messageText(t *testing.T, m *Message) string {
	t.Helper()
	if m == nil || len(m.Parts) == 0 {
		t.Fatal("message carries no parts")
	}
	var p TextPart
	if err := json.Unmarshal(m.Parts[0], &p); err != nil {
		t.Fatal(err)
	}
	return p.Text
}

func TestInferURL(t *testing.T) {
	cases := []struct {
		base string
		want string
	}{
		{"http://gateway.weftplane-system.svc:8080", "http://gateway.weftplane-system.svc:8080/v1/infer"},
		{"http://gateway.weftplane-system.svc:8080/v1", "http://gateway.weftplane-system.svc:8080/v1/infer"},
		{"http://gateway.weftplane-system.svc:8080/v1/", "http://gateway.weftplane-system.svc:8080/v1/infer"},
		{"https://gateway.example.com/v1/infer", "https://gateway.example.com/v1/infer"},
		{"http://gateway.weftplane-system.svc:8080/prefix", "http://gateway.weftplane-system.svc:8080/prefix/v1/infer"},
	}
	for _, tc := range cases {
		got, err := inferURL(tc.base)
		if err != nil {
			t.Errorf("inferURL(%q) error: %v", tc.base, err)
			continue
		}
		if got != tc.want {
			t.Errorf("inferURL(%q) = %q, want %q", tc.base, got, tc.want)
		}
	}
	for _, bad := range []string{"", "gateway:8080/v1", "ftp://gateway/v1", "http://user@gateway/v1", "http://gateway/v1?x=1", "http://gateway/v1#frag"} {
		if got, err := inferURL(bad); err == nil {
			t.Errorf("inferURL(%q) = %q, want error", bad, got)
		}
	}
}

func TestReadLeaseToken(t *testing.T) {
	token := "eyJhbGciOiJFUzI1NiJ9.test.sig"
	if got, err := readLeaseToken(writeToken(t, token+"\n")); err != nil || got != token {
		t.Fatalf("readLeaseToken = %q, %v; want %q", got, err, token)
	}
	if _, err := readLeaseToken(filepath.Join(t.TempDir(), "missing")); err == nil || !strings.Contains(err.Error(), "no gateway lease token") {
		t.Errorf("missing token err = %v", err)
	}
	if _, err := readLeaseToken(writeToken(t, "")); err == nil {
		t.Error("empty token accepted")
	}
	if _, err := readLeaseToken(writeToken(t, "two\nlines")); err == nil {
		t.Error("token with embedded newline accepted")
	}
	if _, err := readLeaseToken(writeToken(t, strings.Repeat("a", maxLeaseTokenBytes+1))); err == nil {
		t.Error("oversized token accepted")
	}
}

func TestExtractAssistantTextShapes(t *testing.T) {
	cases := []struct {
		name string
		body string
		want string
	}{
		{"openai string", `{"choices":[{"message":{"content":"hello"}}]}`, "hello"},
		{"openai blocks", `{"choices":[{"message":{"content":[{"type":"text","text":"hello"}]}}]}`, "hello"},
		{"anthropic", `{"content":[{"type":"text","text":"hello"}]}`, "hello"},
		{"responses output_text", `{"output_text":"hello"}`, "hello"},
		{"responses output", `{"output":[{"content":[{"type":"output_text","text":"hello"}]}]}`, "hello"},
		{"fallback text", `{"text":"hello"}`, "hello"},
		{"fallback message", `{"message":{"content":"hello"}}`, "hello"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := extractAssistantText([]byte(tc.body))
			if !ok || got != tc.want {
				t.Fatalf("extractAssistantText = %q, %v; want %q, true", got, ok, tc.want)
			}
		})
	}
	for _, bad := range []string{`not json`, `{}`, `{"choices":[]}`, `{"content":[]}`} {
		if got, ok := extractAssistantText([]byte(bad)); ok {
			t.Errorf("extractAssistantText(%q) = %q, want no text", bad, got)
		}
	}
}

func TestGatewayRuntimeCompletesTurn(t *testing.T) {
	type capture struct {
		path    string
		auth    string
		body    map[string]json.RawMessage
		rawBody []byte
		unknown error
	}
	requests := make(chan capture, 1)
	gw := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		cap := capture{path: r.URL.Path, auth: r.Header.Get("Authorization"), rawBody: raw}
		dec := json.NewDecoder(bytes.NewReader(raw))
		dec.DisallowUnknownFields()
		var typed struct {
			Model    string `json:"model"`
			System   string `json:"system"`
			Messages []struct {
				Role    string `json:"role"`
				Content string `json:"content"`
			} `json:"messages"`
			MaxTokens   int      `json:"maxTokens"`
			Temperature *float64 `json:"temperature"`
		}
		cap.unknown = dec.Decode(&typed)
		_ = json.Unmarshal(raw, &cap.body)
		requests <- cap
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"hello back"}}]}`))
	}))
	defer gw.Close()

	token := "lease-token-abc"
	tokenPath := writeToken(t, token)
	s := New(gatewayConfig(gw.URL + "/v1"))
	s.tokenPath = func() string { return tokenPath }
	s.newID = func() string { return "id-fixed" }
	s.now = func() time.Time { return time.Date(2026, 12, 28, 0, 0, 0, 0, time.UTC) }

	task := sendText(t, s, "hi")
	if task.Status.State != TaskStateCompleted {
		t.Fatalf("state = %q, want completed", task.Status.State)
	}
	if got := messageText(t, task.Status.Message); got != "hello back" {
		t.Errorf("status message = %q, want hello back", got)
	}
	if len(task.History) != 2 || task.History[0].Role != "user" || task.History[1].Role != "agent" {
		t.Errorf("history = %+v, want user + agent", task.History)
	}
	if got := messageText(t, &task.History[1]); got != "hello back" {
		t.Errorf("history agent text = %q", got)
	}

	cap := <-requests
	if cap.path != "/v1/infer" {
		t.Errorf("gateway path = %q, want /v1/infer", cap.path)
	}
	if cap.auth != "Bearer "+token {
		t.Errorf("authorization = %q", cap.auth)
	}
	if cap.unknown != nil {
		t.Fatalf("wire request did not match the infer schema: %v\n%s", cap.unknown, cap.rawBody)
	}
	if len(cap.body) != 5 {
		t.Errorf("wire keys = %v, want model/system/messages/maxTokens/temperature", cap.body)
	}
	var got struct {
		Model    string `json:"model"`
		System   string `json:"system"`
		Messages []struct {
			Role    string `json:"role"`
			Content string `json:"content"`
		} `json:"messages"`
		MaxTokens   int      `json:"maxTokens"`
		Temperature *float64 `json:"temperature"`
	}
	if err := json.Unmarshal(cap.rawBody, &got); err != nil {
		t.Fatal(err)
	}
	if got.Model != "claude-haiku-5-5" || got.System != "Be helpful." || got.MaxTokens != 128 {
		t.Errorf("wire request = %+v", got)
	}
	if got.Temperature == nil || *got.Temperature != 0.2 {
		t.Errorf("temperature = %v", got.Temperature)
	}
	if len(got.Messages) != 1 || got.Messages[0].Role != "user" || got.Messages[0].Content != "hi" {
		t.Errorf("messages = %+v", got.Messages)
	}
}

func TestGatewayRuntimeFailures(t *testing.T) {
	tokenFile := writeToken(t, "lease-token-abc")
	makeServer := func(endpoint string) *Server {
		s := New(gatewayConfig(endpoint))
		s.tokenPath = func() string { return tokenFile }
		return s
	}

	t.Run("missing token", func(t *testing.T) {
		s := makeServer("http://gateway.invalid/v1")
		s.tokenPath = func() string { return filepath.Join(t.TempDir(), "missing") }
		task := sendText(t, s, "hi")
		if task.Status.State != TaskStateFailed {
			t.Fatalf("state = %q, want failed", task.Status.State)
		}
		msg := messageText(t, task.Status.Message)
		if !strings.Contains(msg, "no gateway lease token") || strings.Contains(msg, "http") || strings.Contains(msg, "lease-token-abc") {
			t.Errorf("diagnostic = %q", msg)
		}
		if len(task.History) != 1 {
			t.Errorf("failed turn history = %d, want 1", len(task.History))
		}
	})

	t.Run("invalid endpoint", func(t *testing.T) {
		s := makeServer("http://gateway.invalid/v1?x=1")
		task := sendText(t, s, "hi")
		if task.Status.State != TaskStateFailed {
			t.Fatalf("state = %q, want failed", task.Status.State)
		}
		msg := messageText(t, task.Status.Message)
		if !strings.Contains(msg, "gateway endpoint is invalid") || strings.Contains(msg, "http") {
			t.Errorf("diagnostic = %q", msg)
		}
	})

	t.Run("upstream status is sanitized", func(t *testing.T) {
		gw := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"detail":"provider-secret-value"}`))
		}))
		defer gw.Close()
		s := makeServer(gw.URL + "/v1")
		task := sendText(t, s, "hi")
		if task.Status.State != TaskStateFailed {
			t.Fatalf("state = %q, want failed", task.Status.State)
		}
		msg := messageText(t, task.Status.Message)
		if !strings.Contains(msg, "status 401") || strings.Contains(msg, "provider-secret-value") || strings.Contains(msg, "lease-token-abc") || strings.Contains(msg, gw.URL) {
			t.Errorf("diagnostic leaks upstream details: %q", msg)
		}
	})

	t.Run("redirect is not followed", func(t *testing.T) {
		reached := make(chan struct{}, 1)
		target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			reached <- struct{}{}
			w.WriteHeader(http.StatusOK)
		}))
		defer target.Close()
		gw := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, target.URL, http.StatusFound)
		}))
		defer gw.Close()
		task := sendText(t, makeServer(gw.URL+"/v1"), "hi")
		if task.Status.State != TaskStateFailed {
			t.Fatalf("state = %q, want failed", task.Status.State)
		}
		select {
		case <-reached:
			t.Error("gateway client followed a redirect")
		default:
		}
		if msg := messageText(t, task.Status.Message); !strings.Contains(msg, "status 302") {
			t.Errorf("redirect diagnostic = %q", msg)
		}
	})

	t.Run("empty assistant text fails closed", func(t *testing.T) {
		gw := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write([]byte(`{}`))
		}))
		defer gw.Close()
		task := sendText(t, makeServer(gw.URL+"/v1"), "hi")
		if task.Status.State != TaskStateFailed {
			t.Fatalf("state = %q, want failed", task.Status.State)
		}
		if msg := messageText(t, task.Status.Message); !strings.Contains(msg, "no assistant text") {
			t.Errorf("diagnostic = %q", msg)
		}
	})
}
