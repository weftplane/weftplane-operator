package controller

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

type leaseRequestCapture struct {
	path    string
	headers http.Header
	body    map[string]json.RawMessage
}

func TestGatewayLeaseClientRefresh(t *testing.T) {
	requests := make(chan leaseRequestCapture, 1)
	ts := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		cap := leaseRequestCapture{path: r.URL.Path, headers: r.Header.Clone()}
		_ = json.Unmarshal(raw, &cap.body)
		requests <- cap
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"lease_id":"lease-1","token":"  minted-token\n","expires_at":"2026-12-28T01:00:00Z","audiences":[]}`))
	}))
	defer ts.Close()

	client, err := NewGatewayLeaseClient(GatewayLeaseConfig{
		Endpoint:    ts.URL,
		ClusterName: "cluster-1",
		HTTPClient:  ts.Client(),
	})
	if err != nil {
		t.Fatal(err)
	}
	token, err := client.Refresh(context.Background(), "agents", "r1", digest)
	if err != nil {
		t.Fatal(err)
	}
	if token != "minted-token" {
		t.Errorf("token = %q, want minted-token", token)
	}
	cap := <-requests
	if cap.path != "/weftplane.gateway.v1.LeaseService/Refresh" {
		t.Errorf("path = %q", cap.path)
	}
	if cap.headers.Get("Content-Type") != "application/json" || cap.headers.Get("Connect-Protocol-Version") != "1" || cap.headers.Get("Accept") != "application/json" {
		t.Errorf("headers = %v", cap.headers)
	}
	if len(cap.body) != 3 {
		t.Errorf("request keys = %v, want release_ref/release_digest/audiences", cap.body)
	}
	var ref, dig string
	var audiences []string
	_ = json.Unmarshal(cap.body["release_ref"], &ref)
	_ = json.Unmarshal(cap.body["release_digest"], &dig)
	_ = json.Unmarshal(cap.body["audiences"], &audiences)
	if ref != "cluster-1/agents/r1" || dig != digest {
		t.Errorf("request ref=%q digest=%q", ref, dig)
	}
	if audiences == nil || len(audiences) != 0 {
		t.Errorf("audiences = %#v, want empty array", audiences)
	}
}

func TestGatewayLeaseClientRejectsBadConfigAndIdentity(t *testing.T) {
	ts := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Error("server called for invalid input")
	}))
	defer ts.Close()
	bad := []GatewayLeaseConfig{
		{Endpoint: "http://gateway:9443", ClusterName: "c", HTTPClient: ts.Client()},
		{Endpoint: ts.URL + "?x=1", ClusterName: "c", HTTPClient: ts.Client()},
		{Endpoint: ts.URL, ClusterName: "", HTTPClient: ts.Client()},
		{Endpoint: ts.URL, ClusterName: "bad/cluster", HTTPClient: ts.Client()},
		{Endpoint: ts.URL, ClusterName: "c"},
	}
	for _, cfg := range bad {
		if _, err := NewGatewayLeaseClient(cfg); err == nil {
			t.Errorf("NewGatewayLeaseClient(%+v) accepted invalid config", cfg)
		}
	}
	client, err := NewGatewayLeaseClient(GatewayLeaseConfig{Endpoint: ts.URL, ClusterName: "c", HTTPClient: ts.Client()})
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ ns, name, d string }{
		{"", "r1", digest}, {"agents", "", digest}, {"bad/ns", "r1", digest},
		{"agents", "r1", "not-a-digest"}, {"agents", "r1", "sha256:" + strings.Repeat("A", 64)},
	} {
		if _, err := client.Refresh(context.Background(), tc.ns, tc.name, tc.d); err == nil {
			t.Errorf("Refresh(%q, %q, %q) accepted invalid identity", tc.ns, tc.name, tc.d)
		}
	}
}

func TestGatewayLeaseClientFailuresAreSanitized(t *testing.T) {
	cases := []struct {
		name   string
		status int
		body   string
		want   string
	}{
		{"server error", http.StatusServiceUnavailable, `{"token":"server-secret-token"}`, "status 503"},
		{"empty token", http.StatusOK, `{"lease_id":"l","token":"  ","expires_at":"x","audiences":[]}`, "empty token"},
		{"malformed json", http.StatusOK, `not json`, "not valid JSON"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ts := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(tc.body))
			}))
			defer ts.Close()
			client, err := NewGatewayLeaseClient(GatewayLeaseConfig{Endpoint: ts.URL, ClusterName: "c", HTTPClient: ts.Client()})
			if err != nil {
				t.Fatal(err)
			}
			_, err = client.Refresh(context.Background(), "agents", "r1", digest)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want %q", err, tc.want)
			}
			if strings.Contains(err.Error(), "server-secret-token") || strings.Contains(err.Error(), ts.URL) {
				t.Errorf("error leaks server detail: %v", err)
			}
		})
	}
}
