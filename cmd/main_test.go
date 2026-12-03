package main

import (
	"testing"
	"time"
)

func TestCacheOptionsClusterScopedByDefault(t *testing.T) {
	o := cacheOptions(10*time.Hour, "")
	if o.DefaultNamespaces != nil {
		t.Fatalf("empty flag must stay cluster-scoped, got %v", o.DefaultNamespaces)
	}
	if o.SyncPeriod == nil || *o.SyncPeriod != 10*time.Hour {
		t.Fatalf("resync must be preserved, got %v", o.SyncPeriod)
	}
}

func TestCacheOptionsNamespaced(t *testing.T) {
	o := cacheOptions(10*time.Hour, "team-a, team-b ,team-a")
	got := make([]string, 0, len(o.DefaultNamespaces))
	for ns := range o.DefaultNamespaces {
		got = append(got, ns)
	}
	if len(got) != 2 {
		t.Fatalf("want 2 unique namespaces, got %v", got)
	}
	if _, ok := o.DefaultNamespaces["team-b"]; !ok {
		t.Fatalf("missing team-b: %v", o.DefaultNamespaces)
	}
}

func TestCacheOptionsOnlyWhitespace(t *testing.T) {
	o := cacheOptions(10*time.Hour, "  , ")
	if o.DefaultNamespaces != nil {
		t.Fatalf("whitespace-only flag must stay cluster-scoped, got %v", o.DefaultNamespaces)
	}
}
