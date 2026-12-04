package server

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
)

// TestFHIRUpstreamSettings saves, applies, turns off and resets the upstream through the API, and
// checks a SNOMED lookup is routed to whichever upstream is active at that moment.
func TestFHIRUpstreamSettings(t *testing.T) {
	snowstorm := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/fhir/metadata":
			_, _ = io.WriteString(w, `{"resourceType":"CapabilityStatement","fhirVersion":"4.0.1","software":{"name":"Snowstorm","version":"11.0.0"}}`)
		default:
			_, _ = io.WriteString(w, `{"resourceType":"Parameters","parameter":[{"name":"display","valueString":"from-upstream"}]}`)
		}
	}))
	defer snowstorm.Close()
	kvPath := filepath.Join(t.TempDir(), "kv.json")
	server := httptest.NewServer(New(Options{
		AppKeyPath:         filepath.Join(t.TempDir(), "app.key"),
		KVPath:             kvPath,
		FHIRUpstreamURL:    "http://127.0.0.1:1/fhir", // env default: unreachable
		OfficialPassphrase: "pass",
	}))
	defer server.Close()

	get := func() map[string]any {
		resp, err := http.Get(server.URL + "/api/v1/fhir-upstream")
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var body map[string]any
		_ = json.NewDecoder(resp.Body).Decode(&body)
		return body
	}
	put := func(body, passphrase string) int {
		req, _ := http.NewRequest(http.MethodPut, server.URL+"/api/v1/fhir-upstream", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set(officialPassphraseHeader, passphrase)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		return resp.StatusCode
	}
	snomedLookup := func() string {
		resp, err := http.Get(server.URL + "/fhir/CodeSystem/$lookup?system=http://snomed.info/sct&code=386661006")
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return string(b)
	}

	if s := get(); s["source"] != "env" || s["url"] != "http://127.0.0.1:1/fhir" {
		t.Fatalf("env default not active: %v", s)
	}
	if code := put(`{"url":"`+snowstorm.URL+`/fhir"}`, "wrong"); code != http.StatusUnauthorized {
		t.Fatalf("wrong passphrase: got %d, want 401", code)
	}
	if code := put(`{"url":"ftp://x/fhir"}`, "pass"); code != http.StatusBadRequest {
		t.Fatalf("non-http URL: got %d, want 400", code)
	}
	if code := put(`{"url":"`+snowstorm.URL+`/fhir"}`, "pass"); code != http.StatusOK {
		t.Fatalf("save: got %d", code)
	}
	if s := get(); s["source"] != "saved" || s["url"] != snowstorm.URL+"/fhir" {
		t.Fatalf("saved URL not active: %v", s)
	}
	if body := snomedLookup(); !strings.Contains(body, "from-upstream") {
		t.Fatalf("SNOMED lookup not sent to the saved upstream: %s", body)
	}

	// The test endpoint reports the server and whether it answers SNOMED lookups.
	req, _ := http.NewRequest(http.MethodPost, server.URL+"/api/v1/fhir-upstream/test", strings.NewReader(`{}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(officialPassphraseHeader, "pass")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	var probe map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&probe)
	resp.Body.Close()
	if probe["ok"] != true || probe["software"] != "Snowstorm 11.0.0" || probe["snomed"] != true {
		t.Fatalf("test result: %v", probe)
	}

	if code := put(`{"url":""}`, "pass"); code != http.StatusOK {
		t.Fatalf("turn off: got %d", code)
	}
	if s := get(); s["enabled"] != false || s["source"] != "none" {
		t.Fatalf("upstream not off: %v", s)
	}
	if body := snomedLookup(); strings.Contains(body, "from-upstream") {
		t.Fatalf("lookup still proxied after turning the upstream off: %s", body)
	}

	if code := put(`{"reset":true}`, "pass"); code != http.StatusOK {
		t.Fatalf("reset: got %d", code)
	}
	if s := get(); s["source"] != "env" {
		t.Fatalf("reset did not fall back to the env value: %v", s)
	}

	// A saved value survives a restart.
	_ = put(`{"url":"`+snowstorm.URL+`/fhir"}`, "pass")
	restarted := newFHIRUpstream("http://127.0.0.1:1/fhir", kvPath)
	if restarted.current() == nil || restarted.current().String() != snowstorm.URL+"/fhir" {
		t.Fatalf("saved upstream not loaded on restart: %v", restarted.current())
	}
}
