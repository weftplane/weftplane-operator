package agentruntime

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/weftplane/weftplane-operator/internal/agentcfg"
)

// maxConfigBytes caps the rendered config; it is a small machine document.
const maxConfigBytes = 1 << 20

// Load parses and validates the adapter-rendered config. Startup refusals are
// named errors (the binary exits 1), never silent drops (§5.8).
func Load(path, bundleDir string) (agentcfg.Config, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return agentcfg.Config{}, fmt.Errorf("read config: %w", err)
	}
	if len(b) > maxConfigBytes {
		return agentcfg.Config{}, fmt.Errorf("config %d bytes exceeds the %d byte cap", len(b), maxConfigBytes)
	}
	var cfg agentcfg.Config
	if err := json.Unmarshal(b, &cfg); err != nil {
		return agentcfg.Config{}, fmt.Errorf("parse config: %w", err)
	}
	if cfg.Name == "" {
		return agentcfg.Config{}, errors.New("config carries no name")
	}
	if cfg.Model.Provider == "" || cfg.Model.Model == "" {
		return agentcfg.Config{}, errors.New("config carries no model profile")
	}
	for _, m := range cfg.MCPServers {
		if len(m.Command) > 0 {
			return agentcfg.Config{}, fmt.Errorf("stdio MCP server %q unsupported: the runtime image has no shell; ship the server binary in the image or use streamable-http/sse (§5.8)", m.Name)
		}
	}
	if cfg.InstructionsArtifact != nil {
		text, err := readInstructions(cfg.InstructionsArtifact.Path, bundleDir)
		if err != nil {
			return agentcfg.Config{}, err
		}
		cfg.Instructions = text
	}
	return cfg, nil
}

// readInstructions reads the init-container-pulled instructions artifact from
// the bundle. The path must stay bundle-relative: it originates in the CR and
// must never escape the mount.
func readInstructions(path, bundleDir string) (string, error) {
	if bundleDir == "" {
		return "", errors.New("instructions_artifact requires a bundle directory")
	}
	if path == "" || strings.HasPrefix(path, "/") || strings.Contains(path, "..") {
		return "", fmt.Errorf("instructions artifact path %q is not bundle-relative", path)
	}
	b, err := os.ReadFile(filepath.Join(bundleDir, "instructions", filepath.FromSlash(path)))
	if err != nil {
		return "", fmt.Errorf("read instructions artifact from bundle: %w", err)
	}
	return string(b), nil
}
