package loinc

import (
	"context"
	"path/filepath"
	"testing"
)

// TestSearchSpellingFallback checks Store.Search's use of the installed QueryCorrector: a query
// that finds nothing is corrected and rerun; a query that finds terms is left alone; short words are
// never sent for correction.
func TestSearchSpellingFallback(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "loinc.sqlite")
	if _, err := Ingest(ctx, IngestOptions{ReleaseDir: writeTestRelease(t), DBPath: dbPath}); err != nil {
		t.Fatalf("ingest: %v", err)
	}
	store, err := OpenStore(dbPath, StoreOptions{CacheEntries: 8})
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer store.Close()

	var asked [][]string
	SetQueryCorrector(func(_ context.Context, words []string) map[string]string {
		asked = append(asked, words)
		out := map[string]string{}
		for _, w := range words {
			if w == "glucoze" {
				out[w] = "glucose"
			}
		}
		return out
	})
	defer SetQueryCorrector(nil)

	fixed, err := store.Search(ctx, SearchParams{Query: "Glucoze", Limit: 10})
	if err != nil {
		t.Fatal(err)
	}
	if fixed.Total == 0 || fixed.CorrectedQuery != "glucose" || fixed.Query != "Glucoze" {
		t.Fatalf("typo not corrected: total=%d corrected=%q query=%q", fixed.Total, fixed.CorrectedQuery, fixed.Query)
	}

	asked = nil
	clean, err := store.Search(ctx, SearchParams{Query: "glucose", Limit: 10})
	if err != nil {
		t.Fatal(err)
	}
	if clean.CorrectedQuery != "" || len(asked) != 0 {
		t.Fatalf("a query with results must not be corrected: corrected=%q asked=%v", clean.CorrectedQuery, asked)
	}

	asked = nil
	if _, err := store.Search(ctx, SearchParams{Query: "qz", Limit: 10}); err != nil {
		t.Fatal(err)
	}
	if len(asked) != 0 {
		t.Fatalf("short words must not be corrected, asked %v", asked)
	}
}
