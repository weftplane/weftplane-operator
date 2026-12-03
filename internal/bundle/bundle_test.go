package bundle

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	agentsv1alpha1 "github.com/weftplane/weftplane-operator/api/v1alpha1"
)

const (
	manifestCT = "application/vnd.oci.image.manifest.v1+json"
	indexCT    = "application/vnd.oci.image.index.v1+json"
	envelopeCT = "application/vnd.weftplane.agentbundle.v1+json"

	testRepoPath = "/weftplane/agents"
)

// testRegistry is a minimal OCI endpoint whose served bytes and status a test
// can flip between resolves to simulate a misbehaving mirror or an outage.
type testRegistry struct {
	mu                 sync.Mutex
	manifest           []byte
	manifestCT         string
	config             []byte
	configCT           string
	status             int
	manifestGets       int
	blobGets           int
	lastManifestPath   string
	lastManifestAccept string
	lastBlobPath       string
	// bearerRealm, when set, makes every unauthenticated GET answer 401 with
	// a Bearer challenge pointing at the realm; the expected token is
	// bearerToken and the last Authorization header is lastAuth.
	bearerRealm  string
	bearerToken  string
	bearerHeader string // WWW-Authenticate override; empty = well-formed challenge
	lastAuth     string
}

func (tr *testRegistry) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	tr.mu.Lock()
	defer tr.mu.Unlock()
	if tr.bearerRealm != "" && req.Header.Get("Authorization") == "" {
		ch := tr.bearerHeader
		if ch == "" {
			ch = fmt.Sprintf(`Bearer realm=%q,service="test-service",scope="repository:weftplane/agents:pull"`, tr.bearerRealm)
		}
		w.Header().Set("WWW-Authenticate", ch)
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	tr.lastAuth = req.Header.Get("Authorization")
	if tr.bearerRealm != "" && tr.lastAuth != "Bearer "+tr.bearerToken {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	if tr.status != 0 {
		w.WriteHeader(tr.status)
		return
	}
	switch {
	case strings.Contains(req.URL.Path, "/manifests/"):
		tr.manifestGets++
		tr.lastManifestPath = req.URL.Path
		tr.lastManifestAccept = req.Header.Get("Accept")
		if tr.manifest == nil {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", tr.manifestCT)
		_, _ = w.Write(tr.manifest)
	case strings.Contains(req.URL.Path, "/blobs/"):
		tr.blobGets++
		tr.lastBlobPath = req.URL.Path
		if tr.config == nil {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", tr.configCT)
		_, _ = w.Write(tr.config)
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

func (tr *testRegistry) serveManifest(b []byte, ct string) {
	tr.mu.Lock()
	defer tr.mu.Unlock()
	tr.manifest, tr.manifestCT = b, ct
}

func (tr *testRegistry) serveConfig(b []byte, ct string) {
	tr.mu.Lock()
	defer tr.mu.Unlock()
	tr.config, tr.configCT = b, ct
}

func (tr *testRegistry) serveStatus(code int) {
	tr.mu.Lock()
	defer tr.mu.Unlock()
	tr.status = code
}

func (tr *testRegistry) observed() (manifestGets, blobGets int, manifestPath, manifestAccept, blobPath string) {
	tr.mu.Lock()
	defer tr.mu.Unlock()
	return tr.manifestGets, tr.blobGets, tr.lastManifestPath, tr.lastManifestAccept, tr.lastBlobPath
}

func sha256Hex(b []byte) string {
	sum := sha256.Sum256(b)
	return "sha256:" + hex.EncodeToString(sum[:])
}

func manifestBytes(configDigest string) []byte {
	return []byte(`{"schemaVersion":2,"mediaType":"` + manifestCT + `","config":{"digest":"` + configDigest + `","mediaType":"` + envelopeCT + `"},"layers":[]}`)
}

func indexBytes() []byte {
	return []byte(`{"schemaVersion":2,"mediaType":"` + indexCT + `","manifests":[]}`)
}

func testConfig(spec string) []byte {
	return []byte(`{"schemaVersion":1,"type":"agentbundle","spec":` + spec + `}`)
}

// startServer serves manifest/config from a live httptest registry and
// returns it with a ref pinning the manifest digest.
func startServer(t *testing.T, manifest, config []byte) (*testRegistry, agentsv1alpha1.ArtifactRef) {
	t.Helper()
	tr := &testRegistry{}
	tr.serveManifest(manifest, manifestCT)
	tr.serveConfig(config, envelopeCT)
	srv := httptest.NewServer(tr)
	t.Cleanup(srv.Close)
	return tr, agentsv1alpha1.ArtifactRef{
		Repository: srv.Listener.Addr().String() + testRepoPath,
		Digest:     sha256Hex(manifest),
	}
}

func startResolver(t *testing.T, manifest, config []byte, opts ...Option) (*Resolver, *testRegistry, agentsv1alpha1.ArtifactRef) {
	t.Helper()
	tr, ref := startServer(t, manifest, config)
	opts = append([]Option{WithScheme("http")}, opts...)
	return New(opts...), tr, ref
}

func TestResolveHappyPath(t *testing.T) {
	t.Parallel()
	config := testConfig(`{"name":"triage"}`)
	r, tr, ref := startResolver(t, manifestBytes(sha256Hex(config)), config)

	res, err := r.Resolve(context.Background(), ref)
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	if res.Stale {
		t.Error("fresh fetch reported Stale")
	}
	if !bytes.Equal(res.Meta.Config, config) {
		t.Errorf("Config = %q, want %q", res.Meta.Config, config)
	}
	if res.Meta.Artifact != ref {
		t.Errorf("Artifact = %+v, want %+v", res.Meta.Artifact, ref)
	}
	mg, bg, mPath, accept, bPath := tr.observed()
	if mg != 1 || bg != 1 {
		t.Errorf("requests = (%d manifest, %d blob), want (1, 1)", mg, bg)
	}
	if want := "/v2" + testRepoPath + "/manifests/" + ref.Digest; mPath != want {
		t.Errorf("manifest path = %q, want %q", mPath, want)
	}
	if want := "/v2" + testRepoPath + "/blobs/" + sha256Hex(config); bPath != want {
		t.Errorf("blob path = %q, want %q", bPath, want)
	}
	if accept != manifestAccept {
		t.Errorf("manifest Accept = %q, want %q", accept, manifestAccept)
	}
}

func TestResolveSecondCallIsCacheHit(t *testing.T) {
	t.Parallel()
	config := testConfig(`{}`)
	r, tr, ref := startResolver(t, manifestBytes(sha256Hex(config)), config)
	for i := 0; i < 2; i++ {
		res, err := r.Resolve(context.Background(), ref)
		if err != nil {
			t.Fatalf("Resolve %d: %v", i+1, err)
		}
		if res.Stale || !bytes.Equal(res.Meta.Config, config) {
			t.Fatalf("Resolve %d = %+v", i+1, res)
		}
	}
	if mg, bg, _, _, _ := tr.observed(); mg != 1 || bg != 1 {
		t.Errorf("requests = (%d manifest, %d blob), want zero additional after the first resolve", mg, bg)
	}
}

func TestManifestDigestMismatchNotCached(t *testing.T) {
	t.Parallel()
	config := testConfig(`{}`)
	good := manifestBytes(sha256Hex(config))
	tampered := manifestBytes(sha256Hex(testConfig(`{"name":"evil"}`)))
	r, tr, ref := startResolver(t, good, config)
	tr.serveManifest(tampered, manifestCT)

	if _, err := r.Resolve(context.Background(), ref); !errors.Is(err, ErrDigestMismatch) {
		t.Fatalf("err = %v, want ErrDigestMismatch", err)
	}
	if _, bg, _, _, _ := tr.observed(); bg != 0 {
		t.Errorf("blob gets = %d, want 0 (tampered manifest must not be parsed further)", bg)
	}

	tr.serveManifest(good, manifestCT)
	res, err := r.Resolve(context.Background(), ref)
	if err != nil {
		t.Fatalf("Resolve after fixing mirror: %v", err)
	}
	if !bytes.Equal(res.Meta.Config, config) {
		t.Errorf("Config = %q, want %q", res.Meta.Config, config)
	}
	if mg, _, _, _, _ := tr.observed(); mg != 2 {
		t.Errorf("manifest gets = %d, want 2 (mismatch must not be cached)", mg)
	}
}

func TestConfigDigestMismatch(t *testing.T) {
	t.Parallel()
	config := testConfig(`{}`)
	r, tr, ref := startResolver(t, manifestBytes(sha256Hex(config)), config)
	tr.serveConfig(testConfig(`{"name":"evil"}`), envelopeCT)

	_, err := r.Resolve(context.Background(), ref)
	if !errors.Is(err, ErrDigestMismatch) {
		t.Fatalf("err = %v, want ErrDigestMismatch", err)
	}
}

func TestOutageServesExpiredCacheStale(t *testing.T) {
	t.Parallel()
	base := time.Unix(1_700_000_000, 0)
	now := base
	config := testConfig(`{}`)
	r, tr, ref := startResolver(t, manifestBytes(sha256Hex(config)), config,
		WithClock(func() time.Time { return now }))

	if _, err := r.Resolve(context.Background(), ref); err != nil {
		t.Fatalf("initial Resolve: %v", err)
	}
	now = base.Add(6 * time.Minute) // past the 5-minute TTL
	tr.serveStatus(http.StatusInternalServerError)

	res, err := r.Resolve(context.Background(), ref)
	if err != nil {
		t.Fatalf("stale fallback Resolve: %v", err)
	}
	if !res.Stale {
		t.Error("Stale = false, want true")
	}
	if !bytes.Equal(res.Meta.Config, config) {
		t.Errorf("Config = %q, want the cached copy %q", res.Meta.Config, config)
	}

	tr.serveStatus(0)
	res, err = r.Resolve(context.Background(), ref)
	if err != nil {
		t.Fatalf("Resolve after recovery: %v", err)
	}
	if res.Stale {
		t.Error("recovered fetch reported Stale")
	}
}

func TestOutageWithoutCacheIsUnavailable(t *testing.T) {
	t.Parallel()
	config := testConfig(`{}`)
	r, tr, ref := startResolver(t, manifestBytes(sha256Hex(config)), config)
	tr.serveStatus(http.StatusServiceUnavailable)

	_, err := r.Resolve(context.Background(), ref)
	if !errors.Is(err, ErrUnavailable) {
		t.Fatalf("err = %v, want ErrUnavailable", err)
	}
}

func TestManifestNotFoundIsUnavailable(t *testing.T) {
	t.Parallel()
	r, _, ref := startResolver(t, nil, nil)

	_, err := r.Resolve(context.Background(), ref)
	if !errors.Is(err, ErrUnavailable) {
		t.Fatalf("err = %v, want ErrUnavailable", err)
	}
}

func TestHostlessRepositoryRejected(t *testing.T) {
	t.Parallel()
	r := New()
	_, err := r.Resolve(context.Background(), agentsv1alpha1.ArtifactRef{
		Repository: "weftplane/agents",
		Digest:     sha256Hex(nil),
	})
	if err == nil || !strings.Contains(err.Error(), "must include a registry host") {
		t.Fatalf("err = %v, want a registry-host error", err)
	}
}

func TestIndexManifestRejected(t *testing.T) {
	t.Parallel()
	idx := indexBytes()
	cases := []struct {
		name string
		ct   string
	}{
		{"content-type", indexCT},
		{"embedded-media-type", manifestCT},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r, tr, ref := startResolver(t, idx, nil)
			tr.serveManifest(idx, tc.ct)

			_, err := r.Resolve(context.Background(), ref)
			if err == nil || !strings.Contains(err.Error(), "index manifests are not supported") {
				t.Fatalf("err = %v, want index-manifest error", err)
			}
			if _, bg, _, _, _ := tr.observed(); bg != 0 {
				t.Errorf("blob gets = %d, want 0", bg)
			}
		})
	}
}

func TestOversizedConfigBlobRejected(t *testing.T) {
	t.Parallel()
	big := bytes.Repeat([]byte("a"), 1<<20+1)
	r, _, ref := startResolver(t, manifestBytes(sha256Hex(big)), big)

	_, err := r.Resolve(context.Background(), ref)
	if !errors.Is(err, ErrUnavailable) {
		t.Fatalf("err = %v, want ErrUnavailable", err)
	}
}

func TestCanceledContextFails(t *testing.T) {
	t.Parallel()
	config := testConfig(`{}`)
	r, _, ref := startResolver(t, manifestBytes(sha256Hex(config)), config)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	_, err := r.Resolve(ctx, ref)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
}

func TestCapacityEvictsStaleFallback(t *testing.T) {
	t.Parallel()
	config := testConfig(`{}`)
	trA, refA := startServer(t, manifestBytes(sha256Hex(config)), config)
	_, refB := startServer(t, manifestBytes(sha256Hex(config)), config)
	r := New(WithScheme("http"), WithCapacity(1))
	ctx := context.Background()

	if _, err := r.Resolve(ctx, refA); err != nil {
		t.Fatalf("Resolve A: %v", err)
	}
	if _, err := r.Resolve(ctx, refB); err != nil {
		t.Fatalf("Resolve B: %v", err)
	}
	trA.serveStatus(http.StatusInternalServerError)
	if _, err := r.Resolve(ctx, refA); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("err = %v, want ErrUnavailable (A was evicted)", err)
	}
}

func TestHostNotAllowedWhenAllowlistSet(t *testing.T) {
	t.Parallel()
	config := testConfig(`{}`)
	// startServer binds a loopback host:port that is deliberately absent from
	// the allowlist; policy denial must precede any request.
	tr, ref := startServer(t, manifestBytes(sha256Hex(config)), config)
	r := New(WithScheme("http"), WithAllowedHosts([]string{"ghcr.io"}))
	_ = tr

	_, err := r.Resolve(context.Background(), ref)
	if !errors.Is(err, ErrHostNotAllowed) {
		t.Fatalf("err = %v, want ErrHostNotAllowed", err)
	}
	if mg, bg, _, _, _ := tr.observed(); mg != 0 || bg != 0 {
		t.Errorf("requests = (%d, %d), want zero — policy denial must not probe", mg, bg)
	}
}

func TestAllowlistPermitsConfiguredHost(t *testing.T) {
	t.Parallel()
	config := testConfig(`{"name":"ok"}`)
	_, ref := startServer(t, manifestBytes(sha256Hex(config)), config)
	host, _, _ := strings.Cut(ref.Repository, "/")
	r := New(WithScheme("http"), WithAllowedHosts([]string{"GHCR.IO", host}))

	if _, err := r.Resolve(context.Background(), ref); err != nil {
		t.Fatalf("Resolve with allowlisted host: %v", err)
	}
}

func TestErrorMessagesScrubbed(t *testing.T) {
	t.Parallel()
	config := testConfig(`{}`)
	// Status path: no URL, no host.
	r, tr, ref := startResolver(t, manifestBytes(sha256Hex(config)), config)
	tr.serveStatus(http.StatusInternalServerError)
	_, err := r.Resolve(context.Background(), ref)
	if !errors.Is(err, ErrUnavailable) {
		t.Fatalf("err = %v, want ErrUnavailable", err)
	}
	if strings.Contains(err.Error(), "127.0.0.1") {
		t.Fatalf("status error leaks the target host: %q", err)
	}

	// Transport path: a dead server's url.Error embeds the dial target.
	config2 := testConfig(`{}`)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(200) }))
	ref3 := agentsv1alpha1.ArtifactRef{Repository: srv.Listener.Addr().String() + "/x/y", Digest: sha256Hex(config2)}
	r3 := New(WithScheme("http"))
	srv.Close() // refuse connections; cache is empty

	_, err = r3.Resolve(context.Background(), ref3)
	if !errors.Is(err, ErrUnavailable) {
		t.Fatalf("err = %v, want ErrUnavailable", err)
	}
	if strings.Contains(err.Error(), "127.0.0.1") || strings.Contains(err.Error(), "http://") {
		t.Fatalf("transport error leaks the dial target: %q", err)
	}
}

// tokenServer serves the anonymous token document and counts its GETs.
type tokenServer struct {
	mu    sync.Mutex
	gets  int
	body  string
	code  int
	srv   *httptest.Server
	close func()
}

func newTokenServer(t *testing.T, body string) *tokenServer {
	t.Helper()
	ts := &tokenServer{body: body}
	ts.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		ts.mu.Lock()
		defer ts.mu.Unlock()
		ts.gets++
		if ts.code != 0 {
			w.WriteHeader(ts.code)
			return
		}
		if req.Header.Get("Authorization") != "" {
			t.Error("token request carried an Authorization header; the flow is anonymous")
		}
		if got := req.URL.Query().Get("service"); got != "test-service" {
			t.Errorf("token request service = %q, want test-service", got)
		}
		if got := req.URL.Query().Get("scope"); got != "repository:weftplane/agents:pull" {
			t.Errorf("token request scope = %q, want repository:weftplane/agents:pull", got)
		}
		_, _ = w.Write([]byte(ts.body))
	}))
	t.Cleanup(ts.srv.Close)
	return ts
}

// TestBearerTokenFlow pins the ghcr-class seam: 401 + Bearer challenge →
// anonymous token GET → single authorized retry, on both the manifest and the
// config blob leg.
func TestBearerTokenFlow(t *testing.T) {
	t.Parallel()
	config := testConfig(`{"name":"triage"}`)
	tr := &testRegistry{bearerToken: "tok-1"}
	tr.serveManifest(manifestBytes(sha256Hex(config)), manifestCT)
	tr.serveConfig(config, envelopeCT)
	srv := httptest.NewServer(tr)
	t.Cleanup(srv.Close)
	ts := newTokenServer(t, `{"token":"tok-1"}`)
	tr.bearerRealm = ts.srv.URL

	r := New(WithScheme("http"), WithAllowedHosts([]string{srv.Listener.Addr().String(), ts.srv.Listener.Addr().String()}))
	ref := agentsv1alpha1.ArtifactRef{Repository: srv.Listener.Addr().String() + testRepoPath, Digest: sha256Hex(manifestBytes(sha256Hex(config)))}
	res, err := r.Resolve(context.Background(), ref)
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	if !bytes.Equal(res.Meta.Config, config) {
		t.Errorf("Config = %q, want %q", res.Meta.Config, config)
	}
	if got := tr.lastAuth; got != "Bearer tok-1" {
		t.Errorf("registry Authorization = %q, want Bearer tok-1", got)
	}
	if n := ts.gets; n != 2 {
		t.Errorf("token GETs = %d, want 2 (one per registry leg)", n)
	}
}

// A rejected token (second 401) surfaces as a status error, never a loop.
func TestBearerTokenRejectedStillFailsClosed(t *testing.T) {
	t.Parallel()
	config := testConfig(`{}`)
	tr := &testRegistry{bearerToken: "tok-1"}
	tr.serveManifest(manifestBytes(sha256Hex(config)), manifestCT)
	tr.serveConfig(config, envelopeCT)
	srv := httptest.NewServer(tr)
	t.Cleanup(srv.Close)
	ts := newTokenServer(t, `{"token":"wrong-token"}`)
	tr.bearerRealm = ts.srv.URL

	r := New(WithScheme("http"), WithAllowedHosts([]string{srv.Listener.Addr().String(), ts.srv.Listener.Addr().String()}))
	ref := agentsv1alpha1.ArtifactRef{Repository: srv.Listener.Addr().String() + testRepoPath, Digest: sha256Hex(manifestBytes(sha256Hex(config)))}
	_, err := r.Resolve(context.Background(), ref)
	if err == nil || !strings.Contains(err.Error(), "status 401") {
		t.Fatalf("err = %v, want an unavailable status-401 error", err)
	}
}

// The challenge's realm is registry-supplied: a host outside the allowlist
// is refused before any request (ErrHostNotAllowed, policy not availability).
func TestTokenRealmHostNotAllowed(t *testing.T) {
	t.Parallel()
	config := testConfig(`{}`)
	tr := &testRegistry{bearerToken: "tok-1"}
	tr.serveManifest(manifestBytes(sha256Hex(config)), manifestCT)
	tr.serveConfig(config, envelopeCT)
	srv := httptest.NewServer(tr)
	t.Cleanup(srv.Close)
	ts := newTokenServer(t, `{"token":"tok-1"}`)
	tr.bearerRealm = ts.srv.URL

	r := New(WithScheme("http"), WithAllowedHosts([]string{srv.Listener.Addr().String()}))
	ref := agentsv1alpha1.ArtifactRef{Repository: srv.Listener.Addr().String() + testRepoPath, Digest: sha256Hex(manifestBytes(sha256Hex(config)))}
	_, err := r.Resolve(context.Background(), ref)
	if !errors.Is(err, ErrHostNotAllowed) {
		t.Fatalf("err = %v, want ErrHostNotAllowed", err)
	}
	if ts.gets != 0 {
		t.Errorf("token GETs = %d, want 0 (refused before any request)", ts.gets)
	}
}

// A token-realm transport failure is redacted: no dial target may reach the
// condition surface.
func TestTokenTransportErrorRedacted(t *testing.T) {
	t.Parallel()
	config := testConfig(`{}`)
	tr := &testRegistry{bearerToken: "tok-1"}
	tr.serveManifest(manifestBytes(sha256Hex(config)), manifestCT)
	tr.serveConfig(config, envelopeCT)
	srv := httptest.NewServer(tr)
	t.Cleanup(srv.Close)
	dead := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	deadURL := dead.URL
	dead.Close() // refuse connections at a previously valid port
	tr.bearerRealm = deadURL

	r := New(WithScheme("http"), WithAllowedHosts([]string{srv.Listener.Addr().String(), dead.Listener.Addr().String()}))
	ref := agentsv1alpha1.ArtifactRef{Repository: srv.Listener.Addr().String() + testRepoPath, Digest: sha256Hex(manifestBytes(sha256Hex(config)))}
	_, err := r.Resolve(context.Background(), ref)
	if err == nil {
		t.Fatal("Resolve succeeded against a dead token realm")
	}
	if strings.Contains(err.Error(), deadURL) {
		t.Errorf("err = %q, carries the realm dial target", err)
	}
	if !errors.Is(err, ErrUnavailable) {
		t.Errorf("err = %v, want ErrUnavailable", err)
	}
}

// A non-Bearer 401 falls through to the plain status error with no token
// request at all.
func TestNonBearerChallengeNoTokenFetch(t *testing.T) {
	t.Parallel()
	config := testConfig(`{}`)
	tr := &testRegistry{bearerHeader: `Basic realm="https://example.com/token"`}
	tr.serveManifest(manifestBytes(sha256Hex(config)), manifestCT)
	tr.serveConfig(config, envelopeCT)
	srv := httptest.NewServer(tr)
	t.Cleanup(srv.Close)
	ts := newTokenServer(t, `{"token":"tok-1"}`)
	tr.bearerRealm = ts.srv.URL // set so the handler sends the overridden header

	r := New(WithScheme("http"))
	ref := agentsv1alpha1.ArtifactRef{Repository: srv.Listener.Addr().String() + testRepoPath, Digest: sha256Hex(manifestBytes(sha256Hex(config)))}
	_, err := r.Resolve(context.Background(), ref)
	if err == nil || !strings.Contains(err.Error(), "status 401") {
		t.Fatalf("err = %v, want the plain status-401 error", err)
	}
	if ts.gets != 0 {
		t.Errorf("token GETs = %d, want 0", ts.gets)
	}
}

// The token realm must match the resolver scheme — an http realm against an
// https resolver is refused before any request.
func TestTokenRealmSchemeRefused(t *testing.T) {
	t.Parallel()
	r := New() // default https
	if _, err := r.bearerToken(context.Background(), bearerChallenge{realm: "http://127.0.0.1/token"}); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("err = %v, want ErrUnavailable", err)
	}
}

func TestParseBearerChallenge(t *testing.T) {
	t.Parallel()
	ch, ok := parseBearerChallenge(`Bearer realm="https://auth.docker.io/token",service="ghcr.io",scope="repository:a/b:pull"`)
	if !ok || ch.realm != "https://auth.docker.io/token" || ch.service != "ghcr.io" || ch.scope != "repository:a/b:pull" {
		t.Fatalf("ch = %+v ok = %v", ch, ok)
	}
	if ch, ok := parseBearerChallenge(`bearer realm="https://x/token"`); !ok || ch.realm != "https://x/token" {
		t.Fatalf("lowercase scheme: ch = %+v ok = %v", ch, ok)
	}
	for _, header := range []string{
		`Basic realm="https://x/token"`,
		`Bearer service="s"`,            // no realm
		`Bearer realm=https://x/token`,  // unquoted value
		`Bearer realm="https://x",junk`, // malformed param
		`Bearer`,                        // no params
	} {
		if _, ok := parseBearerChallenge(header); ok {
			t.Errorf("parseBearerChallenge(%q) accepted a malformed challenge", header)
		}
	}
}
