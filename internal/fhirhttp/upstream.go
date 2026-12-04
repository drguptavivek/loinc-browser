package fhirhttp

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httputil"
	"net/url"
	"strings"
	"time"
)

// maxRoutedBody caps how much of a POSTed Parameters body UpstreamRouter reads to find its code
// systems. CARE's $expand/$validate-code bodies are a few KB.
const maxRoutedBody = 4 << 20

// routedOperations are the terminology operations whose code system decides where they run.
var routedOperations = map[string]bool{"$expand": true, "$validate-code": true, "$lookup": true}

// UpstreamRouter lets one /fhir base URL serve clients such as CARE that send every code system
// to a single terminology server. $expand, $validate-code and $lookup requests that name any code
// system other than LOINC (SNOMED CT, UCUM, ICD, ...) go to upstream, e.g. Snowstorm's /fhir;
// LOINC-only requests, requests naming no system, and every other route stay local. A value set
// that mixes LOINC with another system goes upstream whole, so upstream needs LOINC too for those.
// upstream is read on every request, so a saved settings change applies at once; when it returns
// nil every request stays local. Cookies and Authorization are not forwarded.
func UpstreamRouter(upstream func() *url.URL, local http.Handler) http.Handler {
	transport := &http.Transport{Proxy: nil, ResponseHeaderTimeout: 60 * time.Second, IdleConnTimeout: 90 * time.Second}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		target := upstream()
		if target == nil || !strings.HasPrefix(r.URL.Path, "/fhir/") || !routedOperations[r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:]] {
			local.ServeHTTP(w, r)
			return
		}
		systems := r.URL.Query()["system"]
		systems = append(systems, systemsFromURLParams(r.URL.Query())...)
		if r.Method == http.MethodPost && r.Body != nil {
			body, err := io.ReadAll(io.LimitReader(r.Body, maxRoutedBody+1))
			if err != nil {
				writeUpstreamError(w, http.StatusBadRequest, "Could not read request body")
				return
			}
			if len(body) > maxRoutedBody {
				writeUpstreamError(w, http.StatusRequestEntityTooLarge, "Request body too large")
				return
			}
			r.Body, r.ContentLength = io.NopCloser(bytes.NewReader(body)), int64(len(body))
			systems = append(systems, systemsFromParameters(body)...)
		}
		for _, system := range systems {
			if !isLOINC(system) {
				proxyTo(target, transport).ServeHTTP(w, r)
				return
			}
		}
		local.ServeHTTP(w, r)
	})
}

// proxyTo forwards a /fhir/... request to the same path under target's base path.
func proxyTo(target *url.URL, transport http.RoundTripper) *httputil.ReverseProxy {
	return &httputil.ReverseProxy{
		Rewrite: func(r *httputil.ProxyRequest) {
			r.Out.URL.Scheme, r.Out.URL.Host = target.Scheme, target.Host
			r.Out.URL.Path = strings.TrimSuffix(target.Path, "/") + strings.TrimPrefix(r.In.URL.Path, "/fhir")
			r.Out.URL.RawPath = ""
			r.Out.Host = target.Host
			r.Out.Header.Del("Cookie")
			r.Out.Header.Del("Authorization")
		},
		Transport: transport,
		ErrorHandler: func(w http.ResponseWriter, _ *http.Request, err error) {
			writeUpstreamError(w, http.StatusBadGateway, "Upstream terminology server unavailable: "+err.Error())
		},
	}
}

func isLOINC(system string) bool {
	system = strings.TrimSpace(system)
	return system == "" || system == loincSystemURL || strings.HasPrefix(system, loincSystemURL+"/")
}

const loincSystemURL = "http://loinc.org"

// systemsFromURLParams reads the systems a GET names: url (a ValueSet or CodeSystem canonical),
// and coding / system-qualified codes written as "system|code".
func systemsFromURLParams(q url.Values) []string {
	var systems []string
	systems = append(systems, q["url"]...)
	for _, coding := range q["coding"] {
		if system, _, ok := strings.Cut(coding, "|"); ok {
			systems = append(systems, system)
		}
	}
	return systems
}

// systemsFromParameters reads the systems a POSTed FHIR Parameters body names: system/url
// parameters, coding/codeableConcept parameters, and an inline valueSet's compose
// include/exclude systems and nested valueSet canonicals. A body that is not JSON names none.
func systemsFromParameters(body []byte) []string {
	type coding struct {
		System string `json:"system"`
	}
	type include struct {
		System   string   `json:"system"`
		ValueSet []string `json:"valueSet"`
	}
	var params struct {
		Parameter []struct {
			Name                 string `json:"name"`
			ValueURI             string `json:"valueUri"`
			ValueCanonical       string `json:"valueCanonical"`
			ValueString          string `json:"valueString"`
			ValueCoding          coding `json:"valueCoding"`
			ValueCodeableConcept struct {
				Coding []coding `json:"coding"`
			} `json:"valueCodeableConcept"`
			Resource struct {
				Compose struct {
					Include []include `json:"include"`
					Exclude []include `json:"exclude"`
				} `json:"compose"`
			} `json:"resource"`
		} `json:"parameter"`
	}
	if json.Unmarshal(body, &params) != nil {
		return nil
	}
	var systems []string
	for _, p := range params.Parameter {
		switch p.Name {
		case "system", "url":
			systems = append(systems, p.ValueURI+p.ValueCanonical+p.ValueString)
		}
		systems = append(systems, p.ValueCoding.System)
		for _, c := range p.ValueCodeableConcept.Coding {
			systems = append(systems, c.System)
		}
		for _, inc := range append(p.Resource.Compose.Include, p.Resource.Compose.Exclude...) {
			systems = append(systems, inc.System)
			systems = append(systems, inc.ValueSet...)
		}
	}
	return systems
}

func writeUpstreamError(w http.ResponseWriter, status int, text string) {
	w.Header().Set("Content-Type", "application/fhir+json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"resourceType": "OperationOutcome",
		"issue":        []map[string]any{{"severity": "error", "code": "exception", "diagnostics": text}},
	})
}
