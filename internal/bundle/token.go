package bundle

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
)

const (
	// Tokens are tiny JSON documents; the cap keeps a misbehaving realm from
	// feeding the parser an oversized body.
	maxTokenBytes = 64 << 10
)

// bearerChallenge is the parsed WWW-Authenticate: Bearer challenge.
type bearerChallenge struct {
	realm   string
	service string
	scope   string
}

// authenticatedGet GETs u with the Accept header; on a 401 carrying a Bearer
// WWW-Authenticate challenge it fetches an anonymous token once and retries.
// Transport failures are returned unavailable and redacted (the condition
// surface must never carry a dial target, F-op-3); any response — including
// a second 401 — is returned for the caller's status handling, so the flow
// can never loop. Tokens are deliberately not cached: fetches only happen on
// resolver cache misses, so the artifact TTL already bounds the rate.
func (r *Resolver) authenticatedGet(ctx context.Context, kind string, u *url.URL, accept string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return nil, unavailable(err)
	}
	req.Header.Set("Accept", accept)
	resp, err := r.client.Do(req)
	if err != nil {
		return nil, unavailable(&redacted{label: label(kind), err: err})
	}
	if resp.StatusCode != http.StatusUnauthorized {
		return resp, nil
	}
	challenge, ok := parseBearerChallenge(resp.Header.Get("WWW-Authenticate"))
	if !ok {
		// No usable challenge: fall through to the plain status error.
		return resp, nil
	}
	_ = resp.Body.Close()

	token, err := r.bearerToken(ctx, challenge)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err = r.client.Do(req)
	if err != nil {
		return nil, unavailable(&redacted{label: label(kind), err: err})
	}
	return resp, nil
}

// bearerToken exchanges the challenge for an anonymous token. The realm is
// registry-supplied input: it must match the resolver scheme (https by
// default) and pass the same fail-closed host allowlist as the repository,
// so a compromised registry cannot aim the operator at unlisted internal
// targets. No operator credentials are ever attached — the request carries
// nothing but service and scope.
func (r *Resolver) bearerToken(ctx context.Context, ch bearerChallenge) (string, error) {
	realm, err := url.Parse(ch.realm)
	if err != nil || realm.Host == "" {
		return "", unavailable(errors.New("token realm is not a valid URL"))
	}
	if realm.Scheme != r.scheme {
		return "", unavailable(fmt.Errorf("token realm must use scheme %q", r.scheme))
	}
	if !r.hostAllowed(realm.Host) {
		// Policy denial — safe to name: the realm was refused before any
		// request, so the echo carries no reachability signal.
		return "", fmt.Errorf("%w: token realm host %q is not in the configured allowlist", ErrHostNotAllowed, realm.Host)
	}
	q := url.Values{}
	if ch.service != "" {
		q.Set("service", ch.service)
	}
	if ch.scope != "" {
		q.Set("scope", ch.scope)
	}
	realm.RawQuery = q.Encode()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, realm.String(), nil)
	if err != nil {
		return "", unavailable(err)
	}
	resp, err := r.client.Do(req)
	if err != nil {
		return "", unavailable(&redacted{label: "token", err: err})
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return "", unavailable(fmt.Errorf("token GET: status %d", resp.StatusCode))
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxTokenBytes+1))
	if err != nil {
		return "", unavailable(&redacted{label: "token", err: err})
	}
	if len(body) > maxTokenBytes {
		return "", unavailable(fmt.Errorf("token GET: %d bytes exceeds the %d byte cap", len(body), maxTokenBytes))
	}
	var doc struct {
		Token     string `json:"token"`
		AccessTok string `json:"access_token"`
	}
	if err := json.Unmarshal(body, &doc); err != nil {
		return "", unavailable(errors.New("token response is not valid JSON"))
	}
	token := doc.Token
	if token == "" {
		token = doc.AccessTok
	}
	if token == "" {
		return "", unavailable(errors.New("token response carries no token"))
	}
	return token, nil
}

// parseBearerChallenge parses a Bearer challenge per RFC 7235/6750: scheme
// "Bearer" (case-insensitive) followed by comma-separated auth-param pairs
// with quoted-string values. Malformed input — including quoted commas and
// escape sequences — yields ok=false and the 401 falls through to the plain
// status error; the parser is deliberately strict because its output feeds a
// URL.
func parseBearerChallenge(header string) (bearerChallenge, bool) {
	scheme, rest, ok := strings.Cut(header, " ")
	if !ok || !strings.EqualFold(scheme, "Bearer") {
		return bearerChallenge{}, false
	}
	var ch bearerChallenge
	for _, param := range strings.Split(rest, ",") {
		key, value, ok := strings.Cut(strings.TrimSpace(param), "=")
		if !ok || len(value) < 2 || value[0] != '"' || value[len(value)-1] != '"' {
			return bearerChallenge{}, false
		}
		switch strings.ToLower(key) {
		case "realm":
			ch.realm = value[1 : len(value)-1]
		case "service":
			ch.service = value[1 : len(value)-1]
		case "scope":
			ch.scope = value[1 : len(value)-1]
		}
	}
	if ch.realm == "" {
		return bearerChallenge{}, false
	}
	return ch, true
}
