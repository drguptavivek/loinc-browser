package loinc

import (
	"context"
	"path/filepath"
	"testing"
)

// TestBusyTimeoutOnEveryConnection checks busy_timeout reaches every pooled connection, not just
// the one configureRuntimePragmas ran on: otherwise concurrent writers fail with SQLITE_BUSY.
func TestBusyTimeoutOnEveryConnection(t *testing.T) {
	store, err := OpenStore(filepath.Join(t.TempDir(), "dsn.sqlite"), StoreOptions{CacheEntries: 1})
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	ctx := context.Background()
	for i := 0; i < 3; i++ { // hold several connections at once so the pool must open new ones
		conn, err := store.db.Conn(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
		var ms int
		if err := conn.QueryRowContext(ctx, `pragma busy_timeout`).Scan(&ms); err != nil {
			t.Fatal(err)
		}
		if ms != 5000 {
			t.Fatalf("connection %d: busy_timeout = %d, want 5000", i, ms)
		}
	}
}
