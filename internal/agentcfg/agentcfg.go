// Package agentcfg is the typed contract between the custom-agent adapter
// (render side) and the agent runtime image (parse side, cmd/agent-runtime).
// One struct, both consumers — a compile-time drift guard; the golden
// round-trip test is the wire tripwire. Secret material is FORBIDDEN here:
// secrets appear only as env var names referenced from these types.
package agentcfg

import (
	"encoding/json"

	agentsv1alpha1 "github.com/weftplane/weftplane-operator/api/v1alpha1"
)

// Config is the config the runtime image consumes (/cfg/config.json). Field
// order + sorted maps keep adapter rendering byte-identical (G-O7). Name,
// Description, and URL feed the A2A agent card (§5.8).
type Config struct {
	Name                 string                      `json:"name,omitempty"`
	Description          string                      `json:"description,omitempty"`
	URL                  string                      `json:"url,omitempty"`
	Instructions         string                      `json:"instructions,omitempty"`
	InstructionsArtifact *agentsv1alpha1.ArtifactRef `json:"instructions_artifact,omitempty"`
	OutputSchema         json.RawMessage             `json:"output_schema,omitempty"`
	Model                Model                       `json:"model"`
	MCPServers           []MCPServer                 `json:"mcp_servers,omitempty"`
	Skills               []Skill                     `json:"skills,omitempty"`
	Prompts              []Prompt                    `json:"prompts,omitempty"`
	Values               map[string]string           `json:"values,omitempty"`
	ValuesSecretEnv      map[string]string           `json:"values_secret_env,omitempty"`
}

// Model is the model profile; APIKeyEnv names an env var carrying the secret.
type Model struct {
	Provider  string            `json:"provider"`
	Model     string            `json:"model"`
	BaseURL   string            `json:"base_url,omitempty"`
	APIKeyEnv string            `json:"api_key_env,omitempty"`
	Params    map[string]string `json:"parameters,omitempty"`
}

// MCPServer is one MCP server entry. Stdio (Command) is refused by the runtime
// at startup — distroless has no shell, and stdio requires a binary shipped in
// the image or bundle (§5.8). Headers map header name -> env var name carrying
// the secret value; Tools is the allowlist (absent means all exposed tools).
type MCPServer struct {
	Name      string            `json:"name"`
	Transport string            `json:"transport"`
	URL       string            `json:"url,omitempty"`
	Command   []string          `json:"command,omitempty"`
	Args      []string          `json:"args,omitempty"`
	Headers   map[string]string `json:"headers,omitempty"`
	Tools     []string          `json:"tools,omitempty"`
}

// Skill is one compiled-in skill: inline procedure text, or an artifact the
// init-container pulls into the bundle (Digest names it).
type Skill struct {
	Name          string   `json:"name"`
	Digest        string   `json:"digest,omitempty"`
	Procedure     string   `json:"procedure,omitempty"`
	Examples      []string `json:"examples,omitempty"`
	RequiredTools []string `json:"required_tools,omitempty"`
}

// Prompt is one named prompt template set.
type Prompt struct {
	Name      string            `json:"name"`
	Templates map[string]string `json:"templates,omitempty"`
	Variables []string          `json:"variables,omitempty"`
}
