package agentruntime

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/weftplane/weftplane-operator/internal/agentcfg"
)

func testConfig() agentcfg.Config {
	return agentcfg.Config{
		Name:        "helper",
		Description: "A test agent",
		URL:         "http://wp-r1.agents.svc",
		Model:       agentcfg.Model{Provider: "Anthropic", Model: "claude-sonnet-5-5"},
		Skills:      []agentcfg.Skill{{Name: "triage", Procedure: "Do the thing."}},
	}
}

func testServer(t *testing.T) *Server {
	t.Helper()
	s := New(testConfig())
	n := 0
	s.newID = func() string { n++; return "id-" + strconv.Itoa(n) }
	s.now = func() time.Time { return time.Date(2026, 11, 19, 12, 0, 0, 0, time.UTC) }
	return s
}

func rpc(t *testing.T, s *Server, body string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/", bytes.NewBufferString(body))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	s.ServeHTTP(rec, req)
	return rec
}

func TestAgentCardGolden(t *testing.T) {
	s := testServer(t)
	req := httptest.NewRequest(http.MethodGet, "/.well-known/agent-card.json", nil)
	rec := httptest.NewRecorder()
	s.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("card status = %d", rec.Code)
	}
	want := `{"protocolVersion":"0.3.0","name":"helper","description":"A test agent","url":"http://wp-r1.agents.svc","preferredTransport":"JSONRPC","version":"0.1.0","capabilities":{"streaming":false,"pushNotifications":false,"stateTransitionHistory":false},"defaultInputModes":["text/plain"],"defaultOutputModes":["text/plain"],"skills":[{"id":"triage","name":"triage","description":"Do the thing.","tags":["skill"]}]}`
	if got := rec.Body.String(); got != want+"\n" {
		t.Errorf("card mismatch:\ngot  %s\nwant %s", got, want)
	}
}

func TestMessageSendFailsClosed(t *testing.T) {
	s := testServer(t)
	rec := rpc(t, s, `{"jsonrpc":"2.0","id":1,"method":"message/send","params":{"message":{"role":"user","parts":[{"kind":"text","text":"hi"}],"messageId":"m1","kind":"message"}}}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d body %s", rec.Code, rec.Body.String())
	}
	var resp struct {
		Result *Task `json:"result"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	task := resp.Result
	if task == nil || task.Kind != "task" {
		t.Fatalf("no task in result: %s", rec.Body.String())
	}
	if task.Status.State != TaskStateFailed {
		t.Errorf("state = %q, want failed (fail-closed v0.1)", task.Status.State)
	}
	if task.Status.Message == nil || len(task.Status.Message.Parts) != 1 {
		t.Fatal("no agent diagnostic message")
	}
	var part TextPart
	if err := json.Unmarshal(task.Status.Message.Parts[0], &part); err != nil {
		t.Fatal(err)
	}
	if part.Kind != "text" || part.Text == "" {
		t.Errorf("diagnostic part = %+v", part)
	}
	if len(task.History) != 1 || task.History[0].MessageID != "m1" || task.History[0].Role != "user" {
		t.Errorf("history = %+v", task.History)
	}
	// No dial target in the diagnostic: it names the cause, not an endpoint.
	if bytes.Contains([]byte(part.Text), []byte("http")) {
		t.Errorf("diagnostic leaks a dial target: %s", part.Text)
	}
}

func TestTasksGetTrimsHistory(t *testing.T) {
	s := testServer(t)
	r1 := rpc(t, s, `{"jsonrpc":"2.0","id":1,"method":"message/send","params":{"message":{"role":"user","parts":[],"messageId":"m1","kind":"message"}}}`)
	var created struct {
		Result *Task `json:"result"`
	}
	if err := json.Unmarshal(r1.Body.Bytes(), &created); err != nil {
		t.Fatal(err)
	}
	params, _ := json.Marshal(map[string]any{"id": created.Result.ID, "historyLength": 0})
	rec := rpc(t, s, `{"jsonrpc":"2.0","id":2,"method":"tasks/get","params":`+string(params)+`}`)
	var got struct {
		Result *Task `json:"result"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if got.Result == nil || got.Result.ID != created.Result.ID || len(got.Result.History) != 0 {
		t.Errorf("tasks/get = %s", rec.Body.String())
	}

	rec = rpc(t, s, `{"jsonrpc":"2.0","id":3,"method":"tasks/get","params":{"id":"missing"}}`)
	if !bytes.Contains(rec.Body.Bytes(), []byte(`"code":-32001`)) {
		t.Errorf("missing task error = %s", rec.Body.String())
	}
}

func TestTasksCancel(t *testing.T) {
	s := testServer(t)
	r1 := rpc(t, s, `{"jsonrpc":"2.0","id":1,"method":"message/send","params":{"message":{"role":"user","parts":[],"messageId":"m1","kind":"message"}}}`)
	var created struct {
		Result *Task `json:"result"`
	}
	if err := json.Unmarshal(r1.Body.Bytes(), &created); err != nil {
		t.Fatal(err)
	}
	// The v0.1 task already failed synchronously — a terminal state.
	rec := rpc(t, s, `{"jsonrpc":"2.0","id":2,"method":"tasks/cancel","params":{"id":`+`"`+created.Result.ID+`"}}`)
	if !bytes.Contains(rec.Body.Bytes(), []byte(`"code":-32002`)) {
		t.Errorf("cancel of terminal task = %s", rec.Body.String())
	}
	rec = rpc(t, s, `{"jsonrpc":"2.0","id":3,"method":"tasks/cancel","params":{"id":"missing"}}`)
	if !bytes.Contains(rec.Body.Bytes(), []byte(`"code":-32001`)) {
		t.Errorf("cancel of missing task = %s", rec.Body.String())
	}
}

// TestCancelWorkingTask exercises the non-terminal cancel path by seeding a
// task in "working" directly.
func TestCancelWorkingTask(t *testing.T) {
	s := testServer(t)
	s.tasks["t1"] = Task{ID: "t1", ContextID: "c1", Kind: "task", Status: TaskStatus{State: TaskStateWorking}}
	rec := rpc(t, s, `{"jsonrpc":"2.0","id":1,"method":"tasks/cancel","params":{"id":"t1"}}`)
	var resp struct {
		Result *Task `json:"result"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if resp.Result == nil || resp.Result.Status.State != TaskStateCanceled {
		t.Errorf("cancel = %s", rec.Body.String())
	}
}

func TestUnsupportedMethods(t *testing.T) {
	s := testServer(t)
	cases := map[string]string{
		"message/stream":                     `-32004`,
		"tasks/pushNotificationConfig/set":   `-32003`,
		"agent/getAuthenticatedExtendedCard": `-32007`,
		"no/such/method":                     `-32601`,
	}
	for method, code := range cases {
		rec := rpc(t, s, `{"jsonrpc":"2.0","id":1,"method":`+strconv.Quote(method)+`}`)
		if !bytes.Contains(rec.Body.Bytes(), []byte(`"code":`+code)) {
			t.Errorf("%s: got %s, want code %s", method, rec.Body.String(), code)
		}
	}
}

func TestRequestValidation(t *testing.T) {
	s := testServer(t)
	cases := []struct {
		name string
		body string
		code string
	}{
		{"bad json", `{`, `-32700`},
		{"wrong version", `{"jsonrpc":"1.0","id":1,"method":"tasks/get"}`, `-32600`},
		{"no method", `{"jsonrpc":"2.0","id":1}`, `-32600`},
		{"no message", `{"jsonrpc":"2.0","id":1,"method":"message/send"}`, `-32602`},
		{"no messageId", `{"jsonrpc":"2.0","id":1,"method":"message/send","params":{"message":{"role":"user","parts":[],"kind":"message"}}}`, `-32602`},
		{"agent role", `{"jsonrpc":"2.0","id":1,"method":"message/send","params":{"message":{"role":"agent","parts":[],"messageId":"m","kind":"message"}}}`, `-32602`},
	}
	for _, tc := range cases {
		rec := rpc(t, s, tc.body)
		if !bytes.Contains(rec.Body.Bytes(), []byte(`"code":`+tc.code)) {
			t.Errorf("%s: got %s, want code %s", tc.name, rec.Body.String(), tc.code)
		}
	}
}

func TestNotificationGetsNoBody(t *testing.T) {
	s := testServer(t)
	req := httptest.NewRequest(http.MethodPost, "/", bytes.NewBufferString(`{"jsonrpc":"2.0","method":"tasks/get","params":{"id":"x"}}`))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	s.ServeHTTP(rec, req)
	if rec.Code != http.StatusNoContent || rec.Body.Len() != 0 {
		t.Errorf("notification: status = %d body = %q", rec.Code, rec.Body.String())
	}
}

func TestTransportGuards(t *testing.T) {
	s := testServer(t)
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	rec := httptest.NewRecorder()
	s.ServeHTTP(rec, req)
	if rec.Code != http.StatusMethodNotAllowed {
		t.Errorf("GET /: status = %d", rec.Code)
	}

	req = httptest.NewRequest(http.MethodPost, "/", bytes.NewBufferString(`{}`))
	rec = httptest.NewRecorder()
	s.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnsupportedMediaType {
		t.Errorf("no content-type: status = %d", rec.Code)
	}

	// The card route is GET-safe and always served.
	req = httptest.NewRequest(http.MethodGet, "/.well-known/agent-card.json", nil)
	rec = httptest.NewRecorder()
	s.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || !bytes.Contains(rec.Body.Bytes(), []byte(`"protocolVersion":"0.3.0"`)) {
		t.Errorf("card route: status = %d body = %s", rec.Code, rec.Body.String())
	}
}

func TestLoadRefusesStdioMCP(t *testing.T) {
	dir := t.TempDir()
	cfg := `{"name":"a","model":{"provider":"Anthropic","model":"m"},"mcp_servers":[{"name":"local","transport":"stdio","command":["./server"]}]}`
	path := filepath.Join(dir, "config.json")
	if err := os.WriteFile(path, []byte(cfg), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(path, dir); err == nil {
		t.Error("stdio MCP config accepted")
	}
}

func TestLoadReadsInstructionsArtifactFromBundle(t *testing.T) {
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "instructions"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "instructions", "sys.md"), []byte("Be helpful."), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := `{"name":"a","model":{"provider":"Anthropic","model":"m"},"instructions_artifact":{"repository":"ghcr.io/x/y","digest":"sha256:` + string(bytes.Repeat([]byte("a"), 64)) + `","path":"sys.md"}}`
	path := filepath.Join(dir, "config.json")
	if err := os.WriteFile(path, []byte(cfg), 0o600); err != nil {
		t.Fatal(err)
	}
	got, err := Load(path, dir)
	if err != nil {
		t.Fatal(err)
	}
	if got.Instructions != "Be helpful." {
		t.Errorf("instructions = %q", got.Instructions)
	}

	// A non-bundle-relative path is refused before any read.
	bad := `{"name":"a","model":{"provider":"Anthropic","model":"m"},"instructions_artifact":{"repository":"ghcr.io/x/y","digest":"sha256:` + string(bytes.Repeat([]byte("a"), 64)) + `","path":"../../etc/passwd"}}`
	if err := os.WriteFile(path, []byte(bad), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(path, dir); err == nil {
		t.Error("escaping artifact path accepted")
	}
}
