package fhirhttp

import (
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
)

func TestUpstreamRouter(t *testing.T) {
	var upstreamPath, upstreamBody, upstreamCookie string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		upstreamPath, upstreamBody, upstreamCookie = r.URL.Path+"?"+r.URL.RawQuery, string(body), r.Header.Get("Cookie")
		_, _ = io.WriteString(w, "upstream")
	}))
	defer upstream.Close()
	base, _ := url.Parse(upstream.URL + "/fhir")
	local := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		_, _ = io.WriteString(w, "local:"+string(body))
	})
	router := UpstreamRouter(func() *url.URL { return base }, local)

	inline := func(systems ...string) string {
		var includes []string
		for _, s := range systems {
			includes = append(includes, `{"system":"`+s+`"}`)
		}
		return `{"resourceType":"Parameters","parameter":[{"name":"filter","valueString":"x"},` +
			`{"name":"valueSet","resource":{"resourceType":"ValueSet","compose":{"include":[` + strings.Join(includes, ",") + `]}}}]}`
	}
	cases := []struct {
		name, method, target, body, want string
	}{
		{"LOINC expand stays local", "POST", "/fhir/ValueSet/$expand", inline("http://loinc.org"), "local"},
		{"SNOMED expand goes upstream", "POST", "/fhir/ValueSet/$expand", inline("http://snomed.info/sct"), "upstream"},
		{"UCUM expand goes upstream", "POST", "/fhir/ValueSet/$expand", inline("http://unitsofmeasure.org"), "upstream"},
		{"mixed expand goes upstream", "POST", "/fhir/ValueSet/$expand", inline("http://loinc.org", "http://snomed.info/sct"), "upstream"},
		{"SNOMED validate-code coding goes upstream", "POST", "/fhir/ValueSet/$validate-code",
			`{"resourceType":"Parameters","parameter":[{"name":"coding","valueCoding":{"system":"http://snomed.info/sct","code":"386661006"}}]}`, "upstream"},
		{"LOINC lookup GET stays local", "GET", "/fhir/CodeSystem/$lookup?system=http://loinc.org&code=718-7", "", "local"},
		{"SNOMED lookup GET goes upstream", "GET", "/fhir/CodeSystem/$lookup?system=http://snomed.info/sct&code=386661006", "", "upstream"},
		{"LOINC value set url stays local", "GET", "/fhir/ValueSet/$expand?url=http://loinc.org/vs&filter=hb", "", "local"},
		{"metadata stays local", "GET", "/fhir/metadata", "", "local"},
		{"non-FHIR route stays local", "GET", "/api/v1/terms/search?system=http://snomed.info/sct", "", "local"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			req := httptest.NewRequest(c.method, c.target, strings.NewReader(c.body))
			req.Header.Set("Cookie", "session=secret")
			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, req)
			got := rec.Body.String()
			if !strings.HasPrefix(got, c.want) {
				t.Fatalf("got %q, want %s", got, c.want)
			}
			if c.want == "local" && c.body != "" && got != "local:"+c.body {
				t.Errorf("local handler got body %q, want the original", strings.TrimPrefix(got, "local:"))
			}
			if c.want == "upstream" {
				want := c.target
				if !strings.Contains(want, "?") {
					want += "?"
				}
				if upstreamPath != want { // same path under upstream's /fhir, query passed through
					t.Errorf("upstream got %q, want %q", upstreamPath, want)
				}
				if upstreamBody != c.body {
					t.Errorf("upstream body %q, want %q", upstreamBody, c.body)
				}
				if upstreamCookie != "" {
					t.Errorf("cookie forwarded upstream: %q", upstreamCookie)
				}
			}
		})
	}

	off := httptest.NewRecorder()
	UpstreamRouter(func() *url.URL { return nil }, local).ServeHTTP(off,
		httptest.NewRequest("GET", "/fhir/CodeSystem/$lookup?system=http://snomed.info/sct&code=1", nil))
	if !strings.HasPrefix(off.Body.String(), "local") {
		t.Fatalf("no upstream configured: got %q, want local", off.Body.String())
	}
}

func TestUpstreamRouterUnreachable(t *testing.T) {
	base, _ := url.Parse("http://127.0.0.1:1/fhir")
	router := UpstreamRouter(func() *url.URL { return base }, http.NotFoundHandler())
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, httptest.NewRequest("GET", "/fhir/CodeSystem/$lookup?system=http://snomed.info/sct&code=1", nil))
	if rec.Code != http.StatusBadGateway || !strings.Contains(rec.Body.String(), "OperationOutcome") {
		t.Fatalf("got %d %s, want 502 OperationOutcome", rec.Code, rec.Body.String())
	}
}
