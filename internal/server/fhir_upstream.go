package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"strings"
	"sync/atomic"
	"time"
)

// fhirUpstreamKey is the KV record holding the saved FHIR upstream (see fhirUpstreamSettings).
const fhirUpstreamKey = "fhir.upstream"

// fhirUpstreamSettings is the saved upstream: its presence overrides LOINC_FHIR_UPSTREAM_URL, and
// an empty URL saved on purpose turns the upstream off.
type fhirUpstreamSettings struct {
	URL string `json:"url"`
}

// fhirUpstream is the FHIR terminology server (e.g. Snowstorm) that /fhir requests naming non-LOINC
// code systems go to. The env/flag value is the default; a value saved from the setup screen wins
// and is applied on save. current() is what fhirhttp.UpstreamRouter reads for each request.
type fhirUpstream struct {
	envURL string
	kvPath string // "" when the app has no settings file: the env value then can't be changed
	active atomic.Pointer[url.URL]
	source atomic.Value // "saved", "env" or "none"
}

func newFHIRUpstream(envURL, kvPath string) *fhirUpstream {
	u := &fhirUpstream{envURL: strings.TrimSpace(envURL), kvPath: strings.TrimSpace(kvPath)}
	saved, ok, err := u.load()
	if err != nil {
		log.Printf("FHIR upstream settings unreadable, using LOINC_FHIR_UPSTREAM_URL: %v", err)
	}
	if ok {
		u.apply(saved.URL, "saved")
	} else {
		u.apply(u.envURL, "env")
	}
	return u
}

func (u *fhirUpstream) current() *url.URL { return u.active.Load() }

// apply sets the active upstream; an unusable URL leaves it off.
func (u *fhirUpstream) apply(raw, source string) {
	parsed, err := parseFHIRUpstream(raw)
	if err != nil {
		log.Printf("ignoring FHIR upstream %q: %v", raw, err)
	}
	if parsed == nil {
		source = "none"
	}
	u.active.Store(parsed)
	u.source.Store(source)
}

// parseFHIRUpstream accepts "" (off) or an http(s) base URL such as http://127.0.0.1:8088/fhir.
func parseFHIRUpstream(raw string) (*url.URL, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil, nil
	}
	parsed, err := url.Parse(raw)
	if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Host == "" || parsed.User != nil {
		return nil, errors.New("want an http(s) base URL such as http://127.0.0.1:8088/fhir, without credentials")
	}
	parsed.RawQuery, parsed.Fragment = "", ""
	return parsed, nil
}

func (u *fhirUpstream) load() (fhirUpstreamSettings, bool, error) {
	if u.kvPath == "" {
		return fhirUpstreamSettings{}, false, nil
	}
	kvFileMu.Lock()
	defer kvFileMu.Unlock()
	store, err := readKVFile(u.kvPath)
	if err != nil {
		return fhirUpstreamSettings{}, false, err
	}
	raw, ok := store[fhirUpstreamKey]
	if !ok {
		return fhirUpstreamSettings{}, false, nil
	}
	var settings fhirUpstreamSettings
	if err := json.Unmarshal(raw, &settings); err != nil {
		return fhirUpstreamSettings{}, false, sanitizedSettingsError(err)
	}
	return settings, true, nil
}

// save writes the setting (reset deletes it, falling back to the env value) and applies it.
func (u *fhirUpstream) save(settings fhirUpstreamSettings, reset bool) error {
	kvFileMu.Lock()
	defer kvFileMu.Unlock()
	store, err := readKVFile(u.kvPath)
	if err != nil {
		return err
	}
	if reset {
		delete(store, fhirUpstreamKey)
	} else {
		raw, err := json.Marshal(settings)
		if err != nil {
			return fmt.Errorf("marshal FHIR upstream settings: %w", err)
		}
		store[fhirUpstreamKey] = raw
	}
	if err := writeKVFile(u.kvPath, store); err != nil {
		return err
	}
	if reset {
		u.apply(u.envURL, "env")
	} else {
		u.apply(settings.URL, "saved")
	}
	return nil
}

func (u *fhirUpstream) response() map[string]any {
	active := ""
	if current := u.current(); current != nil {
		active = current.String()
	}
	return map[string]any{
		"url":      active,
		"enabled":  active != "",
		"source":   u.source.Load(),
		"envUrl":   u.envURL,
		"editable": u.kvPath != "",
	}
}

func (a *app) getFHIRUpstream(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, a.fhirUpstream.response())
}

type fhirUpstreamUpdate struct {
	URL   *string `json:"url"`
	Reset bool    `json:"reset"`
}

func (a *app) putFHIRUpstream(w http.ResponseWriter, r *http.Request) {
	if a.fhirUpstream.kvPath == "" {
		writeError(w, http.StatusServiceUnavailable, errors.New("settings storage is not configured; use LOINC_FHIR_UPSTREAM_URL"))
		return
	}
	var req fhirUpstreamUpdate
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<14)).Decode(&req); err != nil || (req.URL == nil && !req.Reset) {
		writeError(w, http.StatusBadRequest, errors.New(`send {"url": "..."} ("" turns it off) or {"reset": true}`))
		return
	}
	settings := fhirUpstreamSettings{}
	if req.URL != nil {
		parsed, err := parseFHIRUpstream(*req.URL)
		if err != nil {
			writeError(w, http.StatusBadRequest, err)
			return
		}
		if parsed != nil {
			settings.URL = parsed.String()
		}
	}
	if err := a.fhirUpstream.save(settings, req.Reset); err != nil {
		writeError(w, http.StatusServiceUnavailable, err)
		return
	}
	writeJSON(w, http.StatusOK, a.fhirUpstream.response())
}

// testFHIRUpstream checks a candidate URL (or the active one): its CapabilityStatement, and whether
// it can look up a SNOMED CT concept, since that is what the upstream is for.
func (a *app) testFHIRUpstream(w http.ResponseWriter, r *http.Request) {
	var req struct {
		URL string `json:"url"`
	}
	_ = json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<14)).Decode(&req)
	target, err := parseFHIRUpstream(req.URL)
	if err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	if target == nil {
		target = a.fhirUpstream.current()
	}
	if target == nil {
		writeError(w, http.StatusBadRequest, errors.New("no upstream URL to test"))
		return
	}
	writeJSON(w, http.StatusOK, probeFHIRUpstream(r.Context(), target))
}

func probeFHIRUpstream(ctx context.Context, target *url.URL) map[string]any {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	client := &http.Client{Transport: &http.Transport{Proxy: nil}}
	base := strings.TrimSuffix(target.String(), "/")
	result := map[string]any{"url": base, "ok": false}
	get := func(path string, into any) (time.Duration, error) {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, base+path, nil)
		if err != nil {
			return 0, err
		}
		req.Header.Set("Accept", "application/fhir+json")
		start := time.Now()
		resp, err := client.Do(req)
		if err != nil {
			return 0, err
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			return time.Since(start), fmt.Errorf("%s returned HTTP %d", path, resp.StatusCode)
		}
		return time.Since(start), json.NewDecoder(io.LimitReader(resp.Body, 4<<20)).Decode(into)
	}
	var capability struct {
		ResourceType string `json:"resourceType"`
		FHIRVersion  string `json:"fhirVersion"`
		Software     struct {
			Name    string `json:"name"`
			Version string `json:"version"`
		} `json:"software"`
	}
	latency, err := get("/metadata", &capability)
	if err != nil || capability.ResourceType != "CapabilityStatement" {
		result["error"] = "not a FHIR server at this URL"
		if err != nil {
			result["error"] = err.Error()
		}
		return result
	}
	result["software"] = strings.TrimSpace(capability.Software.Name + " " + capability.Software.Version)
	result["fhirVersion"] = capability.FHIRVersion
	result["latencyMs"] = latency.Milliseconds()
	var lookup struct {
		Parameter []struct {
			Name        string `json:"name"`
			ValueString string `json:"valueString"`
		} `json:"parameter"`
	}
	// 138875005 is the SNOMED CT root concept, present in every edition.
	if _, err := get("/CodeSystem/$lookup?system=http://snomed.info/sct&code=138875005", &lookup); err != nil {
		result["snomed"] = false
		result["snomedError"] = err.Error()
	} else {
		result["snomed"] = len(lookup.Parameter) > 0
	}
	result["ok"] = true
	return result
}
