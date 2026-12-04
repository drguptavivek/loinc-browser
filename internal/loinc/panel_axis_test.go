package loinc

import (
	"context"
	"os"
	"testing"
)

// TestPanelAxis checks panels=only and panels=exclude split one query's results cleanly: "lipid"
// has both panels (24331-1 Lipid panel) and single items, and the two halves add up to the whole.
func TestPanelAxis(t *testing.T) {
	dbPath := os.Getenv("LOINC_TEST_DB")
	if dbPath == "" {
		t.Skip("LOINC_TEST_DB is not set")
	}
	store, err := OpenStore(dbPath, StoreOptions{CacheEntries: 4})
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	ctx := context.Background()
	search := func(p SearchParams) SearchResponse {
		p.Query, p.Limit = "lipid panel", 200
		r, err := store.Search(ctx, p)
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	all, only, items := search(SearchParams{}), search(SearchParams{PanelOnly: true}), search(SearchParams{ExcludePanels: true})
	if only.Total == 0 || items.Total == 0 || only.Total+items.Total != all.Total {
		t.Fatalf("panels split: all %d, only %d, exclude %d", all.Total, only.Total, items.Total)
	}
	for _, r := range items.Results {
		if r.LOINCNum == "24331-1" {
			t.Fatal("panels=exclude still returns 24331-1 Lipid panel")
		}
	}
}
