// Package bundle resolves agent bundle metadata from an OCI registry by
// digest. Only the manifest and config blob travel the hot path;
// payload layers are pulled by the rendered pod at runtime. Fetched bytes are
// hash-verified against the requested digest before parsing or caching, and
// the last verified copy is retained past its TTL so a registry outage
// degrades to stale metadata instead of re-resolution (there are no tags).
package bundle

import (
	"container/list"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/url"
	"path"
	"strings"
	"sync"
	"time"

	agentsv1alpha1 "github.com/weftplane/weftplane-operator/api/v1alpha1"
	"github.com/weftplane/weftplane-operator/internal/adapter"
)

const (
	ociManifestMT        = "application/vnd.oci.image.manifest.v1+json"
	dockerManifestMT     = "application/vnd.docker.distribution.manifest.v2+json"
	ociIndexMT           = "application/vnd.oci.image.index.v1+json"
	dockerManifestListMT = "application/vnd.docker.distribution.manifest.list.v2+json"

	manifestAccept = ociManifestMT + ", " + dockerManifestMT
	blobAccept     = "*/*"

	// C3 caps the envelope at 1 MiB; bodies are read with a one-byte-higher
	// limit so an oversized body is rejected rather than silently truncated.
	maxMetadataBytes = 1 << 20
)

// Sentinel errors for controller condition mapping (SyncFailed); always
// wrapped, never replaced.
var (
	ErrDigestMismatch = errors.New("fetched bytes do not match requested digest")
	ErrUnavailable    = errors.New("bundle registry unavailable and no cached copy")
	// ErrHostNotAllowed is policy, not availability: the configured registry
	// host allowlist rejected the repository (F-op-3 — ArtifactRef.repository
	// is author-supplied and must not reach unlisted internal targets).
	ErrHostNotAllowed = errors.New("registry host is not in the configured allowlist")
)

// Result reports what Resolve served and from where.
type Result struct {
	// Meta is the verified bundle metadata: the pinned artifact and its
	// config blob (registry C3 envelope).
	Meta adapter.BundleMeta
	// Stale is true only when served from the expired-cache fallback during
	// a registry outage; fresh fetches and valid-TTL hits are false.
	Stale bool
}

// Resolver resolves bundle manifests and config blobs by digest, caching
// metadata LRU-by-digest with a TTL and a stale fallback.
type Resolver struct {
	client     *http.Client
	scheme     string
	ttl        time.Duration
	now        func() time.Time
	maxEntries int
	// allowedHosts is a strict allowlist when non-empty; empty means no host
	// policy is configured. Entries are host or host:port, case-insensitive.
	allowedHosts []string

	mu      sync.Mutex
	lru     *list.List
	entries map[string]*list.Element
}

// Option configures a Resolver; unset fields keep the http.DefaultClient-style
// defaults (5s per-request timeout, 5-minute TTL, 128-entry LRU).
type Option func(*Resolver)

// WithHTTPClient replaces the default client.
func WithHTTPClient(c *http.Client) Option { return func(r *Resolver) { r.client = c } }

// WithScheme overrides the https default; a seam for httptest registries.
func WithScheme(scheme string) Option { return func(r *Resolver) { r.scheme = scheme } }

// WithTTL overrides the 5-minute metadata TTL.
func WithTTL(ttl time.Duration) Option { return func(r *Resolver) { r.ttl = ttl } }

// WithCapacity overrides the 128-entry LRU capacity.
func WithCapacity(n int) Option { return func(r *Resolver) { r.maxEntries = n } }

// WithClock overrides time.Now so tests can drive TTL expiry deterministically.
func WithClock(now func() time.Time) Option { return func(r *Resolver) { r.now = now } }

// WithAllowedHosts sets the strict registry-host allowlist (F-op-3). Empty
// (the default) imposes no host policy; a non-empty list rejects any
// repository whose host does not match an entry before any request is made.
func WithAllowedHosts(hosts []string) Option {
	return func(r *Resolver) { r.allowedHosts = hosts }
}

// New returns a Resolver with default transport, cache, and clock settings.
func New(opts ...Option) *Resolver {
	r := &Resolver{
		client:     &http.Client{Timeout: 5 * time.Second},
		scheme:     "https",
		ttl:        5 * time.Minute,
		now:        time.Now,
		maxEntries: 128,
		lru:        list.New(),
		entries:    make(map[string]*list.Element),
	}
	for _, opt := range opts {
		opt(r)
	}
	return r
}

// Resolve returns the digest-verified config blob for ref, from cache when
// fresh, from the registry otherwise, and from the expired cache when the
// registry is unavailable.
func (r *Resolver) Resolve(ctx context.Context, ref agentsv1alpha1.ArtifactRef) (Result, error) {
	if err := validateRef(ref); err != nil {
		return Result{}, err
	}
	if err := r.checkHost(ref.Repository); err != nil {
		return Result{}, err
	}
	key := ref.Repository + "@" + ref.Digest
	if res, ok := r.cached(key, false); ok {
		return res, nil
	}
	res, err := r.fetch(ctx, ref)
	if err != nil {
		// A digest mismatch means the bytes served under the pin are wrong;
		// falling back to the previously verified copy (or re-caching it)
		// would launder the tamper, so it surfaces directly.
		if errors.Is(err, ErrDigestMismatch) {
			return Result{}, err
		}
		if res, ok := r.cached(key, true); ok {
			res.Stale = true
			return res, nil
		}
		return Result{}, err
	}
	r.store(key, res)
	return res, nil
}

type ociManifest struct {
	MediaType string `json:"mediaType"`
	Config    struct {
		Digest    string `json:"digest"`
		MediaType string `json:"mediaType"`
	} `json:"config"`
}

func (r *Resolver) fetch(ctx context.Context, ref agentsv1alpha1.ArtifactRef) (Result, error) {
	manifest, contentType, err := r.getVerified(ctx, ref.Repository, "manifests", ref.Digest, manifestAccept)
	if err != nil {
		return Result{}, err
	}
	var mf ociManifest
	if err := json.Unmarshal(manifest, &mf); err != nil {
		return Result{}, unavailable(fmt.Errorf("manifest %s is not valid JSON: %w", ref.Digest, err))
	}
	if isIndex(contentType) || isIndex(mf.MediaType) {
		return Result{}, errors.New("index manifests are not supported; pin the platform manifest digest")
	}
	config, _, err := r.getVerified(ctx, ref.Repository, "blobs", mf.Config.Digest, blobAccept)
	if err != nil {
		return Result{}, err
	}
	return Result{Meta: adapter.BundleMeta{Artifact: ref, Config: config}}, nil
}

// getVerified GETs /v2/<repo>/<kind>/<digest> and hash-verifies the exact
// bytes against digest BEFORE any parsing, so a misbehaving mirror cannot
// feed a parser bytes it did not promise. Everything but a mismatch is
// treated as an unavailability (eligible for the stale fallback).
func (r *Resolver) getVerified(ctx context.Context, repo, kind, digest, accept string) ([]byte, string, error) {
	if _, err := digestHex(digest); err != nil {
		return nil, "", unavailable(err)
	}
	u, err := registryURL(r.scheme, repo, kind, digest)
	if err != nil {
		return nil, "", err
	}
	resp, err := r.authenticatedGet(ctx, kind, u, accept)
	if err != nil {
		return nil, "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return nil, "", unavailable(fmt.Errorf("%s GET: status %d", label(kind), resp.StatusCode))
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxMetadataBytes+1))
	if err != nil {
		return nil, "", unavailable(&redacted{label: label(kind), err: err})
	}
	if len(body) > maxMetadataBytes {
		return nil, "", unavailable(fmt.Errorf("%s GET: %d bytes exceeds the %d byte metadata cap", label(kind), len(body), maxMetadataBytes))
	}
	if err := verifyDigest(body, digest); err != nil {
		return nil, "", err
	}
	return body, resp.Header.Get("Content-Type"), nil
}

// checkHost enforces the configured allowlist; entries match the repository's
// host[:port] segment case-insensitively. The host is safe to echo: it is the
// author's own input and the denial carries no reachability signal.
func (r *Resolver) checkHost(repo string) error {
	if host, _, _ := strings.Cut(repo, "/"); !r.hostAllowed(host) {
		return fmt.Errorf("%w: %q", ErrHostNotAllowed, host)
	}
	return nil
}

// hostAllowed reports whether host matches an allowlist entry (host or
// host:port, case-insensitive); an empty allowlist imposes no policy.
func (r *Resolver) hostAllowed(host string) bool {
	if len(r.allowedHosts) == 0 {
		return true
	}
	for _, allowed := range r.allowedHosts {
		if strings.EqualFold(host, allowed) {
			return true
		}
	}
	return false
}

// label maps the URL path segment to a condition-safe noun.
func label(kind string) string {
	if kind == "blobs" {
		return "config blob"
	}
	return "manifest"
}

// redacted carries a transport failure without its message (url.Error and
// net.OpError both embed the dial target); Unwrap preserves error identity.
type redacted struct {
	label string
	err   error
}

func (e *redacted) Error() string { return e.label + " GET failed" }
func (e *redacted) Unwrap() error { return e.err }

func registryURL(scheme, repo, kind, digest string) (*url.URL, error) {
	host, repoPath, _ := strings.Cut(repo, "/")
	if !hasRegistryHost(host) {
		return nil, fmt.Errorf("bundle repository %q must include a registry host", repo)
	}
	u := url.URL{Scheme: scheme, Host: host}
	u.Path = path.Join("/v2", repoPath, kind, digest)
	return &u, nil
}

// hasRegistryHost requires the first segment to look like a registry host
// (dotted, ported, or localhost) so a bare path is never read as one.
func hasRegistryHost(host string) bool {
	return host == "localhost" || strings.ContainsAny(host, ".:")
}

func validateRef(ref agentsv1alpha1.ArtifactRef) error {
	if _, err := digestHex(ref.Digest); err != nil {
		return err
	}
	host, _, _ := strings.Cut(ref.Repository, "/")
	if !hasRegistryHost(host) {
		return fmt.Errorf("bundle repository %q must include a registry host", ref.Repository)
	}
	return nil
}

func verifyDigest(body []byte, digest string) error {
	want, err := digestHex(digest)
	if err != nil {
		return err
	}
	sum := sha256.Sum256(body)
	if got := hex.EncodeToString(sum[:]); got != want {
		return fmt.Errorf("%w: body is sha256:%s, requested %s", ErrDigestMismatch, got, digest)
	}
	return nil
}

func digestHex(digest string) (string, error) {
	alg, encoded, ok := strings.Cut(digest, ":")
	if !ok || alg != "sha256" || !isHex64(encoded) {
		return "", fmt.Errorf("digest %q is not sha256 followed by 64 hex chars", digest)
	}
	return encoded, nil
}

func isHex64(s string) bool {
	if len(s) != 64 {
		return false
	}
	for _, c := range s {
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

func isIndex(mediaType string) bool {
	mt, _, err := mime.ParseMediaType(mediaType)
	if err != nil {
		return false
	}
	return mt == ociIndexMT || mt == dockerManifestListMT
}

func unavailable(err error) error {
	return fmt.Errorf("%w: %w", ErrUnavailable, err)
}

type cacheEntry struct {
	key       string
	result    Result
	expiresAt time.Time
}

// cached returns the entry for key; expired entries are still returned when
// expiredOK is set because they are the stale-fallback copy for registry
// outages and are kept until LRU eviction, never proactively dropped.
func (r *Resolver) cached(key string, expiredOK bool) (Result, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	el, ok := r.entries[key]
	if !ok {
		return Result{}, false
	}
	r.lru.MoveToFront(el)
	e := el.Value.(*cacheEntry)
	if !expiredOK && !r.now().Before(e.expiresAt) {
		return Result{}, false
	}
	return e.result, true
}

func (r *Resolver) store(key string, res Result) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if el, ok := r.entries[key]; ok {
		r.lru.MoveToFront(el)
		e := el.Value.(*cacheEntry)
		e.result = res
		e.expiresAt = r.now().Add(r.ttl)
		return
	}
	r.entries[key] = r.lru.PushFront(&cacheEntry{key: key, result: res, expiresAt: r.now().Add(r.ttl)})
	for r.lru.Len() > r.maxEntries {
		oldest := r.lru.Back()
		if oldest == nil {
			return
		}
		r.lru.Remove(oldest)
		delete(r.entries, oldest.Value.(*cacheEntry).key)
	}
}
