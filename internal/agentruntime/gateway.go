package agentruntime

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/weftplane/weftplane-operator/internal/agentcfg"
)

const (
	maxLeaseTokenBytes = 16 << 10
	maxInferResponse   = 1 << 20
	defaultMaxTokens   = 1024
	inferTimeout       = 30 * time.Second
)

type gatewayResponse struct {
	status int
	body   []byte
}

func defaultGatewayClient() *http.Client {
	return &http.Client{
		Timeout: inferTimeout,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
}

func readLeaseToken(path string) (string, error) {
	fail := fmt.Errorf("model egress unavailable: no gateway lease token at %s", path)
	if path == "" {
		return "", fail
	}
	f, err := os.Open(path)
	if err != nil {
		return "", fail
	}
	defer f.Close()
	raw, err := io.ReadAll(io.LimitReader(f, maxLeaseTokenBytes+1))
	if err != nil || len(raw) > maxLeaseTokenBytes {
		return "", fail
	}
	token := strings.TrimSpace(string(raw))
	if token == "" || strings.ContainsAny(token, "\r\n\t ") {
		return "", errors.New("model egress unavailable: gateway lease token is malformed")
	}
	return token, nil
}

// inferURL maps the chart-configured Gateway base (commonly .../v1) to the
// neutral model surface. Query, fragment, userinfo, and non-HTTP schemes fail
// closed before any request is built.
func inferURL(base string) (string, error) {
	base = strings.TrimSpace(base)
	if base == "" {
		return "", errors.New("model egress unavailable: gateway endpoint is not configured")
	}
	u, err := url.Parse(base)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return "", errors.New("model egress unavailable: gateway endpoint is invalid")
	}
	path := strings.TrimRight(u.Path, "/")
	switch {
	case strings.HasSuffix(path, "/v1/infer"):
	case strings.HasSuffix(path, "/v1"):
		path += "/infer"
	default:
		path += "/v1/infer"
	}
	if path == "" {
		path = "/v1/infer"
	}
	u.Path = path
	return u.String(), nil
}

type inferMessage struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

type inferRequest struct {
	Model       string         `json:"model"`
	System      string         `json:"system,omitempty"`
	Messages    []inferMessage `json:"messages"`
	MaxTokens   int            `json:"maxTokens"`
	Temperature *float64       `json:"temperature,omitempty"`
	TopP        *float64       `json:"topP,omitempty"`
	Stream      bool           `json:"stream,omitempty"`
}

func taskMessages(task Task) ([]inferMessage, error) {
	var out []inferMessage
	for _, m := range task.History {
		var role string
		switch m.Role {
		case "user":
			role = "user"
		case "agent":
			role = "assistant"
		default:
			continue
		}
		parts := make([]string, 0, len(m.Parts))
		for _, raw := range m.Parts {
			var part TextPart
			if json.Unmarshal(raw, &part) == nil && part.Kind == "text" && part.Text != "" {
				parts = append(parts, part.Text)
			}
		}
		if len(parts) == 0 {
			continue
		}
		out = append(out, inferMessage{Role: role, Content: strings.Join(parts, "\n")})
	}
	if len(out) == 0 {
		return nil, errors.New("model egress unavailable: message carries no text content")
	}
	return out, nil
}

func maxTokensFromParams(params map[string]string) int {
	for _, key := range []string{"max_tokens", "maxTokens"} {
		v := strings.TrimSpace(params[key])
		if v == "" {
			continue
		}
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			return n
		}
	}
	return defaultMaxTokens
}

func optionalParamFloat(params map[string]string, keys ...string) *float64 {
	for _, key := range keys {
		v := strings.TrimSpace(params[key])
		if v == "" {
			continue
		}
		if f, err := strconv.ParseFloat(v, 64); err == nil {
			return &f
		}
	}
	return nil
}

func (s *Server) leaseTokenPath() string {
	path := agentcfg.LeaseTokenPathFromEnv(os.Getenv)
	if s.tokenPath != nil {
		path = s.tokenPath()
	}
	return path
}

func (s *Server) gatewayPost(ctx context.Context, messages []inferMessage, maxResponse int) (*gatewayResponse, error) {
	token, err := readLeaseToken(s.leaseTokenPath())
	if err != nil {
		return nil, err
	}
	endpoint, err := inferURL(s.cfg.Model.BaseURL)
	if err != nil {
		return nil, err
	}
	wire := inferRequest{
		Model:       s.cfg.Model.Model,
		System:      s.cfg.Instructions,
		Messages:    messages,
		MaxTokens:   maxTokensFromParams(s.cfg.Model.Params),
		Temperature: optionalParamFloat(s.cfg.Model.Params, "temperature"),
		TopP:        optionalParamFloat(s.cfg.Model.Params, "top_p", "topP"),
	}
	body, err := json.Marshal(wire)
	if err != nil {
		return nil, errors.New("model egress failed: request encoding failed")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return nil, errors.New("model egress failed: request construction failed")
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Authorization", "Bearer "+token)

	client := s.client
	if client == nil {
		client = defaultGatewayClient()
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, errors.New("model egress failed: gateway request failed")
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, int64(maxResponse)+1))
	if err != nil {
		return nil, errors.New("model egress failed: gateway response unreadable")
	}
	if len(raw) > maxResponse {
		return nil, errors.New("model egress failed: gateway response too large")
	}
	return &gatewayResponse{status: resp.StatusCode, body: raw}, nil
}

func (s *Server) runTurnGateway(ctx context.Context, task Task) (*Message, error) {
	messages, err := taskMessages(task)
	if err != nil {
		return nil, err
	}
	resp, err := s.gatewayPost(ctx, messages, maxInferResponse)
	if err != nil {
		return nil, err
	}
	if resp.status < http.StatusOK || resp.status >= http.StatusMultipleChoices {
		return nil, fmt.Errorf("model egress failed: gateway returned status %d", resp.status)
	}
	text, ok := extractAssistantText(resp.body)
	if !ok {
		return nil, errors.New("model egress failed: gateway response carried no assistant text")
	}
	return s.agentMessage(task, text), nil
}

func contentText(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return strings.TrimSpace(s)
	}
	var blocks []struct {
		Type    string          `json:"type"`
		Text    string          `json:"text"`
		Content json.RawMessage `json:"content"`
	}
	if json.Unmarshal(raw, &blocks) == nil {
		parts := make([]string, 0, len(blocks))
		for _, b := range blocks {
			switch {
			case b.Type == "" || b.Type == "text" || b.Type == "output_text":
				if t := strings.TrimSpace(b.Text); t != "" {
					parts = append(parts, t)
				}
			}
			if len(b.Content) > 0 {
				if t := contentText(b.Content); t != "" {
					parts = append(parts, t)
				}
			}
		}
		return strings.Join(parts, "\n")
	}
	var obj struct {
		Type    string          `json:"type"`
		Text    string          `json:"text"`
		Content json.RawMessage `json:"content"`
		Message json.RawMessage `json:"message"`
	}
	if json.Unmarshal(raw, &obj) == nil {
		if strings.TrimSpace(obj.Text) != "" {
			return strings.TrimSpace(obj.Text)
		}
		if len(obj.Content) > 0 {
			if t := contentText(obj.Content); t != "" {
				return t
			}
		}
		if len(obj.Message) > 0 {
			if t := contentText(obj.Message); t != "" {
				return t
			}
		}
	}
	return ""
}

// extractAssistantText reads the common provider response shapes the Gateway
// forwards verbatim (OpenAI chat/completions, Anthropic messages, and the
// Responses output form).
func extractAssistantText(raw []byte) (string, bool) {
	var top map[string]json.RawMessage
	if json.Unmarshal(raw, &top) != nil {
		return "", false
	}
	if choicesRaw, ok := top["choices"]; ok {
		var choices []struct {
			Message struct {
				Content json.RawMessage `json:"content"`
			} `json:"message"`
			Text string `json:"text"`
		}
		if json.Unmarshal(choicesRaw, &choices) == nil {
			parts := make([]string, 0, len(choices))
			for _, c := range choices {
				if t := contentText(c.Message.Content); t != "" {
					parts = append(parts, t)
				} else if t := strings.TrimSpace(c.Text); t != "" {
					parts = append(parts, t)
				}
			}
			if text := strings.TrimSpace(strings.Join(parts, "\n")); text != "" {
				return text, true
			}
		}
	}
	if contentRaw, ok := top["content"]; ok {
		if text := contentText(contentRaw); text != "" {
			return text, true
		}
	}
	if outputTextRaw, ok := top["output_text"]; ok {
		if text := contentText(outputTextRaw); text != "" {
			return text, true
		}
	}
	if outputRaw, ok := top["output"]; ok {
		if text := contentText(outputRaw); text != "" {
			return text, true
		}
	}
	for _, key := range []string{"text", "response", "message"} {
		if rawValue, ok := top[key]; ok {
			if text := contentText(rawValue); text != "" {
				return text, true
			}
		}
	}
	return "", false
}
