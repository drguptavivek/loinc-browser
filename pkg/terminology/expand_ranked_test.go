package terminology

import (
	"context"
	"os"
	"testing"

	"loinc-browser/internal/loinc"
)

// TestExpandFilterPagesRankedThenRest pages a filtered $expand one concept at a time: the ranked
// head and the display-match tail must together give each match exactly once, matching total.
func TestExpandFilterPagesRankedThenRest(t *testing.T) {
	svc := newValueSetTestService(t)
	ctx := context.Background()
	first, err := svc.Expand(ctx, ExpandParams{URL: "http://loinc.org/vs", Filter: "CHOLES", Count: expandCount(100)})
	if err != nil {
		t.Fatalf("expand: %v", err)
	}
	seen := map[string]bool{}
	for offset := 0; offset < first.Expansion.Total+1; offset++ {
		off := offset
		vs, err := svc.Expand(ctx, ExpandParams{URL: "http://loinc.org/vs", Filter: "CHOLES", Offset: &off, Count: expandCount(1)})
		if err != nil {
			t.Fatalf("expand offset %d: %v", offset, err)
		}
		for _, c := range vs.Expansion.Contains {
			if seen[c.Code] {
				t.Errorf("offset %d repeats %s", offset, c.Code)
			}
			seen[c.Code] = true
		}
	}
	if len(seen) != first.Expansion.Total {
		t.Errorf("paged %d distinct codes, total says %d", len(seen), first.Expansion.Total)
	}
	// Deprecated matches come after the ranked (active) ones.
	if c := first.Expansion.Contains; len(c) == 2 && c[0].Inactive && !c[1].Inactive {
		t.Errorf("deprecated term ranked before the active one: %+v", c)
	}
}

// TestExpandFilterPickerAgainstRelease is what a picker such as CARE's observation code search
// sends (inline compose of all LOINC, a short filter, count 10): the expected code must be on the
// first page, and no deprecated term may be. Needs LOINC_TEST_DB (the real release database).
func TestExpandFilterPickerAgainstRelease(t *testing.T) {
	dbPath := os.Getenv("LOINC_TEST_DB")
	if dbPath == "" {
		t.Skip("LOINC_TEST_DB is not set; skipping picker ranking against the full release")
	}
	store, err := loinc.OpenStore(dbPath, loinc.StoreOptions{CacheEntries: 4})
	if err != nil {
		t.Fatalf("open %s: %v", dbPath, err)
	}
	defer store.Close()
	svc := NewService(func() (*loinc.Store, error) { return store, nil })
	inline := &InlineValueSet{Compose: &ValueSetCompose{Include: []ValueSetInclude{{System: loincSystem}}}}
	probes := []struct {
		filter string
		want   []string // any of these on the first page passes
	}{
		{"hemoglobin", []string{"718-7"}},
		{"hb", []string{"718-7"}},
		{"hba1c", []string{"4548-4", "17856-6"}},
		{"spo2", []string{"59408-5"}},
		{"egfr", []string{"62238-1", "77147-7", "98979-8"}},
		{"body weight", []string{"29463-7", "3141-9"}},
		{"phq-8", []string{"94328-2"}},
		{"visual acuity", []string{"28631-0", "98497-1"}},
	}
	for _, probe := range probes {
		vs, outcomeErr := svc.Expand(context.Background(), ExpandParams{Inline: inline, Filter: probe.filter, Count: expandCount(10)})
		if outcomeErr != nil {
			t.Fatalf("%s: %v", probe.filter, outcomeErr)
		}
		found := false
		for _, c := range vs.Expansion.Contains {
			if c.Inactive {
				t.Errorf("%s: deprecated %s %q on the first page", probe.filter, c.Code, c.Display)
			}
			for _, want := range probe.want {
				found = found || c.Code == want
			}
		}
		if !found {
			t.Errorf("%s: none of %v on the first page: %+v", probe.filter, probe.want, vs.Expansion.Contains)
		}
	}
}
