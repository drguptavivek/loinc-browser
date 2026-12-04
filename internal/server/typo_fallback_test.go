package server

import (
	"context"
	"os"
	"slices"
	"testing"

	"loinc-browser/internal/loinc"
)

func TestEditDistance(t *testing.T) {
	for _, c := range []struct {
		a, b string
		want int
	}{{"potasium", "potassium", 1}, {"hemoglobn", "hemoglobin", 1}, {"glucose", "glucose", 0}, {"", "abc", 3}, {"kitten", "sitting", 3}} {
		if got := editDistance(c.a, c.b); got != c.want {
			t.Errorf("editDistance(%q, %q) = %d, want %d", c.a, c.b, got, c.want)
		}
	}
}

// TestTypoFallbackAgainstRelease runs misspelt picker queries through Store.Search with the
// Bleve-backed corrector, against the real release. Needs LOINC_TEST_DB and LOINC_TEST_SEARCH_INDEX.
func TestTypoFallbackAgainstRelease(t *testing.T) {
	dbPath, indexPath := os.Getenv("LOINC_TEST_DB"), os.Getenv("LOINC_TEST_SEARCH_INDEX")
	if dbPath == "" || indexPath == "" {
		t.Skip("set LOINC_TEST_DB and LOINC_TEST_SEARCH_INDEX to run typo probes against the release")
	}
	store, err := loinc.OpenStore(dbPath, loinc.StoreOptions{CacheEntries: 4})
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	loinc.SetQueryCorrector(newLocalSearchService(indexPath).correctWords)
	defer loinc.SetQueryCorrector(nil)

	probes := []struct {
		query string
		want  []string // any of these in the top 5 passes
	}{
		{"hemoglobn", []string{"718-7"}},
		{"potasium", []string{"2823-3", "6298-4"}},
		{"cholestrol", []string{"2093-3"}},
		{"bilirubn total", []string{"1975-2"}},
		{"creatinine serum", []string{"2160-0"}}, // correct spelling: unchanged
	}
	for _, p := range probes {
		resp, err := store.Search(context.Background(), loinc.SearchParams{Query: p.query, Limit: 5})
		if err != nil {
			t.Fatalf("%s: %v", p.query, err)
		}
		var codes []string
		for _, r := range resp.Results {
			codes = append(codes, r.LOINCNum)
		}
		if !slices.ContainsFunc(p.want, func(code string) bool { return slices.Contains(codes, code) }) {
			t.Errorf("%q (corrected %q): none of %v in top 5 %v", p.query, resp.CorrectedQuery, p.want, codes)
		}
	}
}
