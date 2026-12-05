package server

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"testing"
	"time"
)

func TestTunnelDomainKeyMigrationAndRevocation(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "tunnels.db")
	store, err := OpenStore(path)
	if err != nil {
		t.Fatal(err)
	}
	record, err := store.CreateTunnel(ctx, "demo", "demo.localhost", "legacy-key", "", "")
	if err != nil {
		t.Fatal(err)
	}
	// Model a database from before the keys were stored separately.
	if _, err := store.db.ExecContext(ctx, "DROP TABLE tunnel_domain_keys"); err != nil {
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	store, err = OpenStore(path)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	if _, err := store.CreateTunnel(ctx, "demo", record.Domain, "second-key", "", ""); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"legacy-key", "second-key"} {
		got, err := store.FindTunnelForConnection(ctx, record.Domain, key)
		if err != nil || got.ID != record.ID {
			t.Fatalf("key %q: got ID %q, err %v; want ID %q", key, got.ID, err, record.ID)
		}
	}
	if err := store.DeleteTunnel(ctx, record.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := store.CreateTunnel(ctx, "demo", record.Domain, "third-key", "", ""); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"legacy-key", "second-key"} {
		if _, err := store.FindTunnelForConnection(ctx, record.Domain, key); !errors.Is(err, sql.ErrNoRows) {
			t.Fatalf("old key %q: got err %v, want sql.ErrNoRows", key, err)
		}
	}
}

func TestListActiveTunnelsExcludesPending(t *testing.T) {
	store, err := OpenStore(":memory:")
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer store.Close()

	ctx := context.Background()
	record, err := store.CreateTunnel(ctx, "demo", "demo.localhost", "hash-1", "127.0.0.1", "test")
	if err != nil {
		t.Fatalf("create tunnel: %v", err)
	}
	if record.State != "pending" {
		t.Fatalf("expected pending state, got %s", record.State)
	}

	response, err := store.ListActiveTunnels(ctx, 1, 10)
	if err != nil {
		t.Fatalf("list active tunnels: %v", err)
	}
	if len(response.Items) != 0 {
		t.Fatalf("expected no active tunnels, got %d", len(response.Items))
	}
}

func TestReconcileActiveTunnelStatesMarksMissingSessionsDisconnected(t *testing.T) {
	store, err := OpenStore(":memory:")
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer store.Close()

	ctx := context.Background()
	record, err := store.CreateTunnel(ctx, "demo", "demo.localhost", "hash-1", "127.0.0.1", "test")
	if err != nil {
		t.Fatalf("create tunnel: %v", err)
	}
	if err := store.MarkTunnelActive(ctx, record.ID, "127.0.0.1", "test", "test-version"); err != nil {
		t.Fatalf("mark active: %v", err)
	}

	if err := store.ReconcileActiveTunnelStates(ctx, nil); err != nil {
		t.Fatalf("reconcile active tunnels: %v", err)
	}

	updated, err := store.GetTunnelByID(ctx, record.ID)
	if err != nil {
		t.Fatalf("get tunnel: %v", err)
	}
	if updated.State != "disconnected" {
		t.Fatalf("expected disconnected state, got %s", updated.State)
	}
}

func TestExpirePendingTunnelsMarksOldPendingDisconnected(t *testing.T) {
	store, err := OpenStore(":memory:")
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer store.Close()

	ctx := context.Background()
	record, err := store.CreateTunnel(ctx, "demo", "demo.localhost", "hash-1", "127.0.0.1", "test")
	if err != nil {
		t.Fatalf("create tunnel: %v", err)
	}

	if err := store.ExpirePendingTunnels(ctx, time.Now().UTC().Add(time.Minute)); err != nil {
		t.Fatalf("expire pending tunnels: %v", err)
	}

	updated, err := store.GetTunnelByID(ctx, record.ID)
	if err != nil {
		t.Fatalf("get tunnel: %v", err)
	}
	if updated.State != "disconnected" {
		t.Fatalf("expected disconnected state, got %s", updated.State)
	}
}
