package server

import (
	"sync"
	"sync/atomic"
	"testing"
)

func TestTunnelSessionStoreRoundRobin(t *testing.T) {
	store := NewTunnelSessionStore()
	first := NewTunnelSession("shared", "app.localhost", nil, 0)
	second := NewTunnelSession("shared", "app.localhost", nil, 0)
	store.Add(first)
	store.Add(second)

	for _, want := range []*TunnelSession{first, second, first, second} {
		got, found := store.Reserve("app.localhost")
		if !found || got != want {
			t.Fatalf("round robin selected %p (found=%v), want %p", got, found, want)
		}
		got.Release()
	}
	if got := store.Count(); got != 2 {
		t.Fatalf("connection count = %d, want 2", got)
	}
	if ids := store.ActiveTunnelIDs(); len(ids) != 1 || ids[0] != "shared" {
		t.Fatalf("active IDs = %v, want [shared]", ids)
	}

	store.Remove(first)
	got, found := store.Reserve("app.localhost")
	if !found || got != second {
		t.Fatal("removing one connection must leave the other routable")
	}
	got.Release()
	store.Remove(second)
	if _, found := store.Reserve("app.localhost"); found {
		t.Fatal("domain still found after removing the last connection")
	}
}

func TestTunnelSessionStoreSkipsUnavailableConnections(t *testing.T) {
	store := NewTunnelSessionStore()
	closed := NewTunnelSession("app", "app.localhost", nil, 1)
	close(closed.done) // A closed connection awaiting removal.
	first := NewTunnelSession("app", "app.localhost", nil, 1)
	second := NewTunnelSession("app", "app.localhost", nil, 2)
	parent := NewTunnelSession("parent", "localhost", nil, 0)
	for _, session := range []*TunnelSession{closed, first, second, parent} {
		store.Add(session)
	}

	for _, want := range []*TunnelSession{first, second, second} {
		got, found := store.Reserve("extra.app.localhost")
		if !found || got != want {
			t.Fatalf("selected %p (found=%v), want %p", got, found, want)
		}
	}
	if got, found := store.Reserve("app.localhost"); got != nil || !found {
		t.Fatal("full pool must not fall back to a different domain")
	}
	if got := store.ActiveRequestCount(); got != 3 {
		t.Fatalf("active requests = %d, want 3", got)
	}
	if removed := store.RemoveTunnel("app"); len(removed) != 3 {
		t.Fatalf("detached %d connections, want 3", len(removed))
	}
	if got, _ := store.Reserve("extra.app.localhost"); got != parent {
		t.Fatal("parent should serve after the nearest pool is removed")
	}
}

func TestTunnelSessionStoreConcurrentReservations(t *testing.T) {
	store := NewTunnelSessionStore()
	for range 2 {
		store.Add(NewTunnelSession("shared", "app.localhost", nil, 3))
	}
	var accepted atomic.Int32
	var wg sync.WaitGroup
	for range 40 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if session, _ := store.Reserve("app.localhost"); session != nil {
				accepted.Add(1)
			}
		}()
	}
	wg.Wait()
	if got := accepted.Load(); got != 6 {
		t.Fatalf("accepted %d requests, want 6", got)
	}
}
