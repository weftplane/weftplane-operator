// Server implements the A2A v0.3.0 JSON-RPC surface. Inbound requests
// are cluster-internal (the per-unit Service is plumbing, not publication);
// authn on the A2A path is Gateway/NetworkPolicy territory in v0.1, deliberately not
// here. Tasks are held in memory and snapshotted per request: message/send
// finalizes the task before it becomes visible, and every read returns a copy,
// so no request ever observes a half-mutated task.
package agentruntime

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"os"
	"sync"
	"time"

	"github.com/weftplane/weftplane-operator/internal/agentcfg"
)

// leaseTokenPath is the design-operator.md §7.5 lease mount; the token reader lands with the
// operator-owned lease-refresh loop.
const (
	leaseTokenPath = "/var/run/wfp/lease/token"
	maxRequestBody = 1 << 20
)

// Server serves the A2A surface for one agent unit.
type Server struct {
	cfg   agentcfg.Config
	tasks map[string]Task

	mu    sync.Mutex
	now   func() time.Time
	newID func() string
}

// New returns a Server for cfg.
func New(cfg agentcfg.Config) *Server {
	return &Server{
		cfg:   cfg,
		tasks: make(map[string]Task),
		now:   time.Now,
		newID: cryptoRandID,
	}
}

func cryptoRandID() string {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		panic("crypto/rand unavailable: " + err.Error())
	}
	return hex.EncodeToString(b)
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	switch r.URL.Path {
	case "/healthz":
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
		return
	case "/.well-known/agent-card.json":
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(buildCard(s.cfg))
		return
	}
	if r.URL.Path != "/" {
		http.NotFound(w, r)
		return
	}
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		writeRPCStatus(w, http.StatusMethodNotAllowed, nil, nil, &rpcError{Code: CodeInvalidRequest, Message: "A2A JSON-RPC requires POST"})
		return
	}
	if mt, _, err := mime.ParseMediaType(r.Header.Get("Content-Type")); err != nil || mt != "application/json" {
		writeRPCStatus(w, http.StatusUnsupportedMediaType, nil, nil, &rpcError{Code: CodeInvalidRequest, Message: "Content-Type must be application/json"})
		return
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, maxRequestBody+1))
	if err != nil {
		writeRPCStatus(w, http.StatusBadRequest, nil, nil, &rpcError{Code: CodeInternalError, Message: "request body unreadable"})
		return
	}
	if len(body) > maxRequestBody {
		writeRPCStatus(w, http.StatusRequestEntityTooLarge, nil, nil, &rpcError{Code: CodeInvalidRequest, Message: "request body exceeds the 1 MiB cap"})
		return
	}
	var req rpcRequest
	if err := json.Unmarshal(body, &req); err != nil {
		writeRPCStatus(w, http.StatusOK, nil, nil, &rpcError{Code: CodeParseError, Message: "request is not valid JSON"})
		return
	}
	if req.JSONRPC != "2.0" || req.Method == "" {
		writeRPCStatus(w, http.StatusOK, nil, nil, &rpcError{Code: CodeInvalidRequest, Message: "jsonrpc must be \"2.0\" with a method"})
		return
	}
	if req.ID == nil {
		// JSON-RPC notification: no response body.
		w.WriteHeader(http.StatusNoContent)
		return
	}
	result, rerr := s.dispatch(req)
	writeRPCStatus(w, http.StatusOK, req.ID, result, rerr)
}

func writeRPCStatus(w http.ResponseWriter, status int, id json.RawMessage, result any, rerr *rpcError) {
	if len(id) == 0 {
		id = json.RawMessage("null")
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(rpcResponse{JSONRPC: "2.0", ID: id, Result: result, Error: rerr})
}

func (s *Server) dispatch(req rpcRequest) (any, *rpcError) {
	switch req.Method {
	case "message/send":
		return s.messageSend(req.Params)
	case "tasks/get":
		return s.tasksGet(req.Params)
	case "tasks/cancel":
		return s.tasksCancel(req.Params)
	case "message/stream":
		return nil, &rpcError{Code: CodeUnsupportedOperation, Message: "streaming is not supported (capabilities.streaming is false)"}
	}
	if len(req.Method) > len("tasks/pushNotificationConfig/") && req.Method[:len("tasks/pushNotificationConfig/")] == "tasks/pushNotificationConfig/" {
		return nil, &rpcError{Code: CodePushNotSupported, Message: "push notifications are not supported"}
	}
	if req.Method == "agent/getAuthenticatedExtendedCard" {
		return nil, &rpcError{Code: CodeExtendedCardNotConfigured, Message: "authenticated extended card is not configured"}
	}
	return nil, &rpcError{Code: CodeMethodNotFound, Message: fmt.Sprintf("method %q not found", req.Method)}
}

// messageSend creates the task, runs one agent turn synchronously, and
// returns the final task. A turn with no egress path fails closed with the
// named reason — the correct v0.1 empty state — rather than wedging
// the task in "working".
func (s *Server) messageSend(params json.RawMessage) (any, *rpcError) {
	var p struct {
		Message *Message `json:"message"`
	}
	if len(params) > 0 {
		if err := json.Unmarshal(params, &p); err != nil {
			return nil, &rpcError{Code: CodeInvalidParams, Message: "params are not valid JSON"}
		}
	}
	if p.Message == nil || p.Message.MessageID == "" {
		return nil, &rpcError{Code: CodeInvalidParams, Message: "message with a messageId is required"}
	}
	if p.Message.Role != "user" {
		return nil, &rpcError{Code: CodeInvalidParams, Message: "role must be \"user\""}
	}

	task := Task{
		ID:        s.newID(),
		ContextID: s.newID(),
		Status:    TaskStatus{State: TaskStateWorking, Timestamp: s.now().UTC().Format(time.RFC3339)},
		History:   []Message{*p.Message},
		Kind:      "task",
	}
	if err := s.runTurn(); err != nil {
		task.Status = TaskStatus{State: TaskStateFailed, Message: s.agentMessage(task, err.Error()), Timestamp: s.now().UTC().Format(time.RFC3339)}
	}
	s.mu.Lock()
	s.tasks[task.ID] = task
	s.mu.Unlock()
	return task, nil
}

// runTurn performs one model turn through the Gateway. v0.1: the lease loop
// has not landed, so there is never a usable token — every turn fails closed
// with the named reason (fail-closed posture: no token, no egress, no direct
// provider dial). The real dial lands with the lease loop.
func (s *Server) runTurn() error {
	if _, err := os.Stat(leaseTokenPath); err == nil {
		return errors.New("model egress unavailable: gateway endpoint is not configured in this runtime version")
	}
	return fmt.Errorf("model egress unavailable: no gateway lease token at %s (lease loop pending)", leaseTokenPath)
}

func (s *Server) agentMessage(task Task, text string) *Message {
	raw, err := json.Marshal(TextPart{Kind: "text", Text: text})
	if err != nil {
		raw = []byte(`{"kind":"text","text":"agent turn failed"}`)
	}
	return &Message{
		Role:      "agent",
		Parts:     []json.RawMessage{raw},
		MessageID: s.newID(),
		TaskID:    task.ID,
		ContextID: task.ContextID,
		Kind:      "message",
	}
}

func (s *Server) tasksGet(params json.RawMessage) (any, *rpcError) {
	var p struct {
		ID            string `json:"id"`
		HistoryLength *int   `json:"historyLength"`
	}
	if err := json.Unmarshal(params, &p); err != nil || p.ID == "" {
		return nil, &rpcError{Code: CodeInvalidParams, Message: "task id is required"}
	}
	s.mu.Lock()
	task, ok := s.tasks[p.ID]
	s.mu.Unlock()
	if !ok {
		return nil, &rpcError{Code: CodeTaskNotFound, Message: "Task not found"}
	}
	if p.HistoryLength != nil && *p.HistoryLength >= 0 && len(task.History) > *p.HistoryLength {
		task.History = task.History[len(task.History)-*p.HistoryLength:]
	}
	return task, nil
}

func (s *Server) tasksCancel(params json.RawMessage) (any, *rpcError) {
	var p struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(params, &p); err != nil || p.ID == "" {
		return nil, &rpcError{Code: CodeInvalidParams, Message: "task id is required"}
	}
	s.mu.Lock()
	task, ok := s.tasks[p.ID]
	if ok {
		if terminalState(task.Status.State) {
			s.mu.Unlock()
			return nil, &rpcError{Code: CodeTaskNotCancelable, Message: "Task cannot be canceled"}
		}
		task.Status = TaskStatus{State: TaskStateCanceled, Timestamp: s.now().UTC().Format(time.RFC3339)}
		s.tasks[p.ID] = task
	}
	s.mu.Unlock()
	if !ok {
		return nil, &rpcError{Code: CodeTaskNotFound, Message: "Task not found"}
	}
	return task, nil
}
