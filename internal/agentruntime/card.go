// A2A v0.3.0 wire types and the agent card, verified against the spec's
// types.ts at the v0.3.0 tag (2026-11-19). Only the surface the v0.1 runtime
// serves is modeled (D-C scope): text parts, message/send, tasks/get,
// tasks/cancel.
package agentruntime

import (
	"encoding/json"

	"github.com/weftplane/weftplane-operator/internal/agentcfg"
)

const (
	// ProtocolVersion is the pinned A2A wire version; version-pinned per
	// release — the Gateway translates.
	ProtocolVersion = "0.3.0"
	// RuntimeVersion is the runtime image's own version.
	RuntimeVersion = "0.1.0"

	// Task states — plain strings in v0.3.0 JSON.
	TaskStateSubmitted     = "submitted"
	TaskStateWorking       = "working"
	TaskStateInputRequired = "input-required"
	TaskStateCompleted     = "completed"
	TaskStateCanceled      = "canceled"
	TaskStateFailed        = "failed"
	TaskStateRejected      = "rejected"
	TaskStateAuthRequired  = "auth-required"
	TaskStateUnknown       = "unknown"
)

// TextPart is the only part type the v0.1 runtime emits or reads.
type TextPart struct {
	Kind string `json:"kind"` // "text"
	Text string `json:"text"`
}

// Message is an A2A message (user or agent side).
type Message struct {
	Role      string            `json:"role"` // "user" | "agent"
	Parts     []json.RawMessage `json:"parts"`
	MessageID string            `json:"messageId"`
	TaskID    string            `json:"taskId,omitempty"`
	ContextID string            `json:"contextId,omitempty"`
	Kind      string            `json:"kind"` // "message"
}

// TaskStatus is the task lifecycle snapshot.
type TaskStatus struct {
	State     string   `json:"state"`
	Message   *Message `json:"message,omitempty"`
	Timestamp string   `json:"timestamp,omitempty"`
}

// Task is one stateful operation (A2A "task" discriminator kind).
type Task struct {
	ID        string     `json:"id"`
	ContextID string     `json:"contextId"`
	Status    TaskStatus `json:"status"`
	History   []Message  `json:"history,omitempty"`
	Kind      string     `json:"kind"` // "task"
}

func terminalState(state string) bool {
	switch state {
	case TaskStateCompleted, TaskStateCanceled, TaskStateFailed, TaskStateRejected:
		return true
	}
	return false
}

type agentCapabilities struct {
	Streaming              bool `json:"streaming"`
	PushNotifications      bool `json:"pushNotifications"`
	StateTransitionHistory bool `json:"stateTransitionHistory"`
}

type agentCardSkill struct {
	ID          string   `json:"id"`
	Name        string   `json:"name"`
	Description string   `json:"description"`
	Tags        []string `json:"tags"`
}

// AgentCard is the /.well-known/agent-card.json document.
type AgentCard struct {
	ProtocolVersion    string            `json:"protocolVersion"`
	Name               string            `json:"name"`
	Description        string            `json:"description"`
	URL                string            `json:"url"`
	PreferredTransport string            `json:"preferredTransport"`
	Version            string            `json:"version"`
	Capabilities       agentCapabilities `json:"capabilities"`
	DefaultInputModes  []string          `json:"defaultInputModes"`
	DefaultOutputModes []string          `json:"defaultOutputModes"`
	Skills             []agentCardSkill  `json:"skills"`
}

// buildCard derives the agent card from the rendered config: identity from
// the definition, skills from the compiled-in skill set (procedure text is
// surfaced as context per D-C, never executed).
func buildCard(cfg agentcfg.Config) AgentCard {
	skills := make([]agentCardSkill, 0, len(cfg.Skills))
	for _, s := range cfg.Skills {
		skills = append(skills, agentCardSkill{
			ID:          s.Name,
			Name:        s.Name,
			Description: s.Procedure,
			Tags:        []string{"skill"},
		})
	}
	return AgentCard{
		ProtocolVersion:    ProtocolVersion,
		Name:               cfg.Name,
		Description:        cfg.Description,
		URL:                cfg.URL,
		PreferredTransport: "JSONRPC",
		Version:            RuntimeVersion,
		Capabilities:       agentCapabilities{},
		DefaultInputModes:  []string{"text/plain"},
		DefaultOutputModes: []string{"text/plain"},
		Skills:             skills,
	}
}
