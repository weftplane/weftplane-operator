package controller

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strings"
	"time"
)

const (
	gatewayLeaseRefreshInterval = 10 * time.Minute
	gatewayLeaseRefreshTimeout  = 15 * time.Second
	maxLeaseRefreshResponse     = 1 << 20
)

var leaseDigestPattern = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)

// LeaseRefresher mints one release-bound gateway lease token over the
// gateway's internal mTLS surface (§7.5).
type LeaseRefresher interface {
	Refresh(ctx context.Context, namespace, name, digest string) (string, error)
}

// GatewayLeaseConfig configures the internal Connect JSON client. Endpoint,
// ClusterName, and the client certificate/CA files are required unless
// HTTPClient is supplied by tests.
type GatewayLeaseConfig struct {
	Endpoint       string
	ClusterName    string
	ClientCertFile string
	ClientKeyFile  string
	CAFile         string
	HTTPClient     *http.Client
}

// GatewayLeaseClient calls /weftplane.gateway.v1.LeaseService/Refresh with the
// operator's SPIFFE identity. Tokens are never logged or returned in errors.
type GatewayLeaseClient struct {
	refreshURL string
	cluster    string
	client     *http.Client
}

// NewGatewayLeaseClient validates cfg and builds the mTLS client.
func NewGatewayLeaseClient(cfg GatewayLeaseConfig) (*GatewayLeaseClient, error) {
	endpoint := strings.TrimSpace(cfg.Endpoint)
	if endpoint == "" {
		return nil, errors.New("gateway lease endpoint is required")
	}
	u, err := url.Parse(endpoint)
	if err != nil || u.Scheme != "https" || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return nil, errors.New("gateway lease endpoint must be an https URL without query, fragment, or userinfo")
	}
	cluster := strings.TrimSpace(cfg.ClusterName)
	if cluster == "" || strings.ContainsAny(cluster, "/ \t\r\n") {
		return nil, errors.New("gateway lease cluster name must be non-empty and contain no slashes or whitespace")
	}

	client := cfg.HTTPClient
	if client == nil {
		if strings.TrimSpace(cfg.ClientCertFile) == "" || strings.TrimSpace(cfg.ClientKeyFile) == "" || strings.TrimSpace(cfg.CAFile) == "" {
			return nil, errors.New("gateway lease client certificate, key, and CA files are required")
		}
		cert, err := tls.LoadX509KeyPair(cfg.ClientCertFile, cfg.ClientKeyFile)
		if err != nil {
			return nil, fmt.Errorf("load gateway lease client certificate: %w", err)
		}
		caPEM, err := os.ReadFile(cfg.CAFile)
		if err != nil {
			return nil, fmt.Errorf("read gateway lease CA: %w", err)
		}
		pool := x509.NewCertPool()
		if !pool.AppendCertsFromPEM(caPEM) {
			return nil, errors.New("gateway lease CA file contains no PEM certificates")
		}
		transport := http.DefaultTransport.(*http.Transport).Clone()
		transport.TLSClientConfig = &tls.Config{
			MinVersion:   tls.VersionTLS12,
			Certificates: []tls.Certificate{cert},
			RootCAs:      pool,
		}
		client = &http.Client{
			Transport: transport,
			Timeout:   gatewayLeaseRefreshTimeout,
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		}
	}

	u.Path = strings.TrimRight(u.Path, "/") + "/weftplane.gateway.v1.LeaseService/Refresh"
	return &GatewayLeaseClient{refreshURL: u.String(), cluster: cluster, client: client}, nil
}

type leaseRefreshRequest struct {
	ReleaseRef    string   `json:"release_ref"`
	ReleaseDigest string   `json:"release_digest"`
	Audiences     []string `json:"audiences"`
}

type leaseRefreshResponse struct {
	LeaseID   string   `json:"lease_id"`
	Token     string   `json:"token"`
	ExpiresAt string   `json:"expires_at"`
	Audiences []string `json:"audiences"`
}

// Refresh requests a short-lived token for {cluster}/{namespace}/{name} at
// the release's pinned digest.
func (c *GatewayLeaseClient) Refresh(ctx context.Context, namespace, name, digest string) (string, error) {
	if c == nil || c.client == nil || c.refreshURL == "" {
		return "", errors.New("gateway lease client is not configured")
	}
	if namespace == "" || name == "" || strings.Contains(namespace, "/") || strings.Contains(name, "/") {
		return "", errors.New("gateway lease release identity is invalid")
	}
	if !leaseDigestPattern.MatchString(digest) {
		return "", errors.New("gateway lease release digest is invalid")
	}
	body, err := json.Marshal(leaseRefreshRequest{
		ReleaseRef:    c.cluster + "/" + namespace + "/" + name,
		ReleaseDigest: digest,
		Audiences:     []string{},
	})
	if err != nil {
		return "", errors.New("gateway lease request encoding failed")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.refreshURL, bytes.NewReader(body))
	if err != nil {
		return "", errors.New("gateway lease request construction failed")
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Connect-Protocol-Version", "1")
	req.Header.Set("Accept", "application/json")

	resp, err := c.client.Do(req)
	if err != nil {
		return "", errors.New("gateway lease refresh request failed")
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxLeaseRefreshResponse+1))
	if err != nil {
		return "", errors.New("gateway lease refresh response unreadable")
	}
	if len(raw) > maxLeaseRefreshResponse {
		return "", errors.New("gateway lease refresh response too large")
	}
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("gateway lease refresh failed: status %d", resp.StatusCode)
	}
	var out leaseRefreshResponse
	if err := json.Unmarshal(raw, &out); err != nil {
		return "", errors.New("gateway lease refresh response is not valid JSON")
	}
	token := strings.TrimSpace(out.Token)
	if token == "" {
		return "", errors.New("gateway lease refresh returned an empty token")
	}
	return token, nil
}
