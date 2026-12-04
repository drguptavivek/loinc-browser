package server

import (
	"bytes"
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	stdhtml "html"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"

	"github.com/yuin/goldmark"
	"github.com/yuin/goldmark/extension"
	goldmarkhtml "github.com/yuin/goldmark/renderer/html"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"loinc-browser/internal/fhirhttp"
	"loinc-browser/internal/loinc"
	loincmcp "loinc-browser/internal/mcpserver"
	"loinc-browser/internal/semantic"
	"loinc-browser/internal/version"
	"loinc-browser/pkg/terminology"
)

type Options struct {
	Store              *loinc.Store
	Assets             http.FileSystem
	DBPath             string
	UploadDir          string
	CacheEntries       int
	EnableMCP          bool
	MCPPath            string
	DocsDir            string
	OfficialAPIBaseURL string
	AppKeyPath         string
	KVPath             string
	SearchIndexPath    string
	HTTPClient         *http.Client
	// OfficialDisabled turns off the /api/v1/official/* proxy entirely. OfficialPassphrase, when
	// non-empty, must accompany every official search or credential delete as the
	// X-Loinc-Passphrase header. OfficialEnvCredentials, when complete, take precedence over the
	// saved vault for "use saved credentials" requests.
	OfficialDisabled       bool
	OfficialPassphrase     string
	OfficialEnvCredentials OfficialCredentials
	// EmbeddingURL enables meaning-based search (mode=semantic|hybrid) through an OpenAI-compatible
	// embeddings endpoint such as LM Studio (http://127.0.0.1:1234/v1); empty turns it off.
	EmbeddingURL    string
	EmbeddingModel  string
	EmbeddingAPIKey string
	EmbeddingsPath  string
	// Terminology, when non-nil, receives the pkg/terminology Service New builds for the FHIR
	// routes, so a caller (e.g. cmd/loinc-browser's UDP transport, Mode E) can share the exact
	// same store-getter-backed Service the HTTP handlers use, rather than building a second one
	// that would miss store hot-swaps after an upload import.
	Terminology **terminology.Service
	// AgentDisabled turns off every /api/v1/agent/* route (403), independent of OfficialDisabled.
	AgentDisabled bool
	// AgentLLMBaseURL/_Model/_APIKey seed the agent's OpenAI-compatible chat endpoint settings;
	// a value saved through PUT /api/v1/agent/settings overrides these for the process lifetime.
	AgentLLMBaseURL string
	AgentLLMModel   string
	AgentLLMAPIKey  string
	// AgentLLMLocalOnly refuses a non-loopback/private agent base URL (see internal/agent.CheckBaseURL).
	// Not UI-settable; env only.
	AgentLLMLocalOnly bool
	// AgentLLMThinking is the default reasoning switch; a chat request may override it per call.
	AgentLLMThinking bool
	// FHIRUpstreamURL, when set (e.g. Snowstorm's http://127.0.0.1:8088/fhir), receives /fhir
	// $expand/$validate-code/$lookup requests that name a non-LOINC code system (see
	// fhirhttp.UpstreamRouter). Empty serves every /fhir request locally, as before.
	FHIRUpstreamURL string
}

func New(options Options) http.Handler {
	var officialVault *OfficialCredentialVault
	if strings.TrimSpace(options.AppKeyPath) != "" && strings.TrimSpace(options.KVPath) != "" {
		vault, err := NewOfficialCredentialVault(options.AppKeyPath, options.KVPath)
		if err == nil {
			officialVault = vault
		}
	}
	app := &app{
		store:              options.Store,
		assets:             options.Assets,
		dbPath:             options.DBPath,
		uploadDir:          options.UploadDir,
		cacheEntries:       options.CacheEntries,
		docsDir:            options.DocsDir,
		officialClient:     newOfficialSearchClient(options.OfficialAPIBaseURL, options.HTTPClient),
		officialVault:      officialVault,
		officialDisabled:   options.OfficialDisabled,
		officialPassphrase: options.OfficialPassphrase,
		officialEnv:        options.OfficialEnvCredentials,
		localSearch:        newLocalSearchService(options.SearchIndexPath),
		autoRebuildSearch:  strings.TrimSpace(options.SearchIndexPath) != "",
		agentDisabled:      options.AgentDisabled,
		agentEnvBaseURL:    strings.TrimSpace(options.AgentLLMBaseURL),
		agentEnvModel:      strings.TrimSpace(options.AgentLLMModel),
		agentEnvAPIKey:     options.AgentLLMAPIKey,
		agentEnvLocalOnly:  options.AgentLLMLocalOnly,
		agentEnvThinking:   options.AgentLLMThinking,
		agentSettings:      newAgentSettingsStore(options.AppKeyPath, options.KVPath),
		fhirUpstream:       newFHIRUpstream(options.FHIRUpstreamURL, options.KVPath),
	}
	if strings.TrimSpace(options.EmbeddingURL) != "" && strings.TrimSpace(options.EmbeddingsPath) != "" {
		app.semantic = semantic.NewService(semantic.NewClient(options.EmbeddingURL, options.EmbeddingModel, options.EmbeddingAPIKey), options.EmbeddingsPath)
	}
	if strings.TrimSpace(options.SearchIndexPath) != "" {
		// Spelling fallback for every word search (UI, /api/v1, FHIR $expand, match, MCP).
		loinc.SetQueryCorrector(app.localSearch.correctWords)
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/health", app.health)
	mux.HandleFunc("GET /api/version", app.version)
	mux.HandleFunc("GET /api/search", app.search)
	mux.HandleFunc("GET /api/terms/{loincNum}", app.term)
	mux.HandleFunc("GET /api/terms/{loincNum}/relationships", app.termRelationships)
	mux.HandleFunc("GET /api/facets", app.facets)
	mux.HandleFunc("GET /api/source-organizations", app.sourceOrganizations)
	mux.HandleFunc("GET /api/accessories", app.accessories)
	mux.HandleFunc("GET /api/hierarchy", app.hierarchy)
	mux.HandleFunc("GET /api/cache", app.cacheStats)
	mux.HandleFunc("POST /api/import/upload", app.uploadImport)
	mux.HandleFunc("GET /api/v1/health", app.health)
	mux.HandleFunc("GET /api/v1/version", app.version)
	mux.HandleFunc("GET /api/v1/terms/search", app.v1TermsSearch)
	mux.HandleFunc("POST /api/v1/terms/match", app.v1TermsMatch)
	mux.HandleFunc("GET /api/v1/terms/top", app.v1TermsTop)
	mux.HandleFunc("GET /api/v1/terms/{loincNum}", app.v1Term)
	mux.HandleFunc("GET /api/v1/terms/{loincNum}/fit", app.v1TermFit)
	mux.HandleFunc("GET /api/v1/terms/{loincNum}/relationships", app.v1TermRelationships)
	mux.HandleFunc("GET /api/v1/terms/{loincNum}/answer-lists", app.v1TermAnswerLists)
	mux.HandleFunc("GET /api/v1/terms/{loincNum}/panel-memberships", app.v1TermPanelMemberships)
	mux.HandleFunc("GET /api/v1/terms/{loincNum}/copyright", app.v1TermCopyright)
	mux.HandleFunc("GET /api/v1/hierarchy/roots", app.v1HierarchyRoots)
	mux.HandleFunc("GET /api/v1/hierarchy/nodes/{nodeId}", app.v1HierarchyNode)
	mux.HandleFunc("GET /api/v1/hierarchy/nodes/{nodeId}/parents", app.v1HierarchyParents)
	mux.HandleFunc("GET /api/v1/hierarchy/nodes/{nodeId}/children", app.v1HierarchyChildren)
	mux.HandleFunc("GET /api/v1/hierarchy/nodes/{nodeId}/terms", app.v1HierarchyTerms)
	mux.HandleFunc("GET /api/v1/panels/search", app.v1PanelsSearch)
	mux.HandleFunc("GET /api/v1/panels/{loincNum}", app.v1Panel)
	mux.HandleFunc("GET /api/v1/panels/{loincNum}/items", app.v1PanelItems)
	mux.HandleFunc("GET /api/v1/answer-lists/search", app.v1AnswerListsSearch)
	mux.HandleFunc("GET /api/v1/answer-lists/{answerListId}", app.v1AnswerList)
	mux.HandleFunc("GET /api/v1/answer-lists/{answerListId}/answers", app.v1AnswerListAnswers)
	mux.HandleFunc("GET /api/v1/answer-lists/{answerListId}/terms", app.v1AnswerListTerms)
	mux.HandleFunc("GET /api/v1/parts/search", app.v1PartsSearch)
	mux.HandleFunc("GET /api/v1/parts/{partNumber}", app.v1Part)
	mux.HandleFunc("GET /api/v1/parts/{partNumber}/terms", app.v1PartTerms)
	mux.HandleFunc("GET /api/v1/groups/search", app.v1GroupsSearch)
	mux.HandleFunc("GET /api/v1/groups/{groupId}", app.v1Group)
	mux.HandleFunc("GET /api/v1/groups/{groupId}/terms", app.v1GroupTerms)
	mux.HandleFunc("GET /api/v1/source-organizations", app.sourceOrganizations)
	mux.HandleFunc("GET /api/v1/source-organizations/{id}", app.v1SourceOrganization)
	mux.HandleFunc("GET /api/v1/accessories", app.accessories)
	mux.HandleFunc("GET /api/v1/official/credentials/status", app.officialCredentialStatus)
	mux.HandleFunc("DELETE /api/v1/official/credentials", csrfGuard(app.officialGuard(app.deleteOfficialCredentials)))
	mux.HandleFunc("POST /api/v1/official/search", csrfGuard(app.officialGuard(app.officialSearch)))
	mux.HandleFunc("GET /api/v1/semantic/status", app.semanticStatus)
	mux.HandleFunc("POST /api/v1/semantic/rebuild", app.semanticRebuild)
	mux.HandleFunc("GET /api/v1/local-search/status", app.localSearchStatus)
	mux.HandleFunc("POST /api/v1/local-search/rebuild", app.rebuildLocalSearch)
	mux.HandleFunc("POST /api/v1/local-search/query", app.localSearchQuery)
	mux.HandleFunc("GET /api/v1/agent/settings", csrfGuard(app.agentDisabledGuard(app.getAgentSettings)))
	mux.HandleFunc("PUT /api/v1/agent/settings", csrfGuard(app.agentGuard(app.putAgentSettings)))
	mux.HandleFunc("GET /api/v1/agent/models", csrfGuard(app.agentGuard(app.agentModels)))
	mux.HandleFunc("POST /api/v1/agent/test", csrfGuard(app.agentGuard(app.agentTest)))
	mux.HandleFunc("POST /api/v1/agent/chat", csrfGuard(app.agentGuard(app.agentChat)))
	mux.HandleFunc("GET /searchapi/{scope}", app.searchAPI)
	mux.HandleFunc("GET /api/docs", app.swaggerDocs)
	mux.HandleFunc("GET /openapi.json", app.openapi)
	mux.HandleFunc("GET /docs/mcp", app.markdownDoc("MCP.md", "docs"))
	mux.HandleFunc("GET /docs/api", app.markdownDoc("API.md", "docs"))
	mux.HandleFunc("GET /docs/local-apis", app.markdownDoc("LOCAL_APIS.md", "docs"))
	mux.HandleFunc("GET /docs/concepts", app.markdownDoc("LOINC_CONCEPTS.md", "agent"))
	mux.HandleFunc("GET /docs/agent-guide", app.markdownDoc("LOINC_AGENT_GUIDE.md", "agent"))
	mux.HandleFunc("GET /docs/{file}", app.markdownDocFile)
	// Built before the MCP server (below) so both fhirhttp and the MCP FHIR-backed tools share the
	// one store-getter-backed Service, rather than the MCP server building a second one that would
	// miss store hot-swaps after an upload import.
	terminologySvc := terminology.NewService(app.currentStore)
	fhirhttp.Register(mux, terminologySvc)
	if options.Terminology != nil {
		*options.Terminology = terminologySvc
	}
	// Built once and shared by the HTTP MCP transport (below, when enabled) and the agent's
	// in-process tool bridge (agent.go), rather than each building its own copy.
	mcpServer := loincmcp.New(loincmcp.Options{
		StoreGetter:  app.currentStore,
		DocsDir:      options.DocsDir,
		OpenAPIJSON:  OpenAPIJSON,
		Terminology:  terminologySvc,
		LuceneSearch: NewLuceneSearchFunc(app.localSearch.path, app.currentStore),
		SemanticSearch: func(ctx context.Context, params loinc.SearchParams, mode string) (loinc.SearchResponse, error) {
			store, err := app.currentStore()
			if err != nil {
				return loinc.SearchResponse{}, err
			}
			return app.searchTerms(ctx, store, params, mode)
		},
	})
	app.agentMCPServer = mcpServer
	if options.EnableMCP {
		mux.Handle(normalizeMCPPath(options.MCPPath), loincmcp.StreamableHTTPHandler(mcpServer))
	}
	mux.HandleFunc("GET /api/v1/fhir-upstream", app.getFHIRUpstream)
	mux.HandleFunc("PUT /api/v1/fhir-upstream", csrfGuard(app.passphraseGuard(app.putFHIRUpstream)))
	mux.HandleFunc("POST /api/v1/fhir-upstream/test", csrfGuard(app.passphraseGuard(app.testFHIRUpstream)))
	mux.HandleFunc("/", app.frontend)
	// FHIR requests naming SNOMED CT, UCUM, ... go to the configured upstream (setup screen or
	// LOINC_FHIR_UPSTREAM_URL); with none set, everything is served locally.
	return fhirhttp.UpstreamRouter(app.fhirUpstream.current, mux)
}

// passphraseGuard requires the server passphrase (X-Loinc-Passphrase, LOINC_OFFICIAL_PASSPHRASE)
// when one is set, for settings that change where the server sends requests.
func (a *app) passphraseGuard(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if a.officialPassphrase != "" && subtle.ConstantTimeCompare([]byte(r.Header.Get(officialPassphraseHeader)), []byte(a.officialPassphrase)) != 1 {
			writeError(w, http.StatusUnauthorized, errors.New("server passphrase is missing or incorrect"))
			return
		}
		next(w, r)
	}
}

func normalizeMCPPath(path string) string {
	path = strings.TrimSpace(path)
	if path == "" {
		return "/mcp"
	}
	if !strings.HasPrefix(path, "/") {
		return "/" + path
	}
	return path
}

type app struct {
	mu                 sync.RWMutex
	store              *loinc.Store
	assets             http.FileSystem
	dbPath             string
	uploadDir          string
	cacheEntries       int
	docsDir            string
	officialClient     *officialSearchClient
	officialVault      *OfficialCredentialVault
	officialDisabled   bool
	officialPassphrase string
	fhirUpstream       *fhirUpstream
	officialEnv        OfficialCredentials
	localSearch        *localSearchService
	semantic           *semantic.Service
	// autoRebuildSearch is set when the caller configured an explicit index path, so tests that
	// leave it empty never write an index into the working directory.
	autoRebuildSearch bool

	// Agentic search (internal/agent, internal/server/agent.go). agentMCPServer is the same MCP
	// server instance the HTTP MCP transport uses, connected to per-request over an in-process
	// transport (see agent.NewToolBridge) rather than a second copy.
	agentDisabled     bool
	agentEnvBaseURL   string
	agentEnvModel     string
	agentEnvAPIKey    string
	agentEnvLocalOnly bool
	agentEnvThinking  bool
	agentSettings     *agentSettingsStore
	agentMCPServer    *mcp.Server
}

func (a *app) health(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (a *app) version(w http.ResponseWriter, r *http.Request) {
	// loincVersion is the loaded release ("2.82"), for FHIR Coding.version; omitted before an import.
	response := struct {
		version.Info
		LOINCVersion string           `json:"loincVersion,omitempty"`
		CommonCodes  *commonCodesInfo `json:"commonCodes,omitempty"`
		Languages    []loinc.Language `json:"languages"`
	}{Info: version.Get(), Languages: []loinc.Language{}}
	if store, err := a.currentStore(); err == nil {
		response.LOINCVersion, _ = store.ReleaseVersion(r.Context())
		if languages, err := store.LinguisticVariantLanguages(r.Context()); err == nil {
			response.Languages = languages
		}
	}
	if label, count := loinc.CommonCodesInfo(); label != "" {
		response.CommonCodes = &commonCodesInfo{Label: label, Count: count}
	}
	writeJSON(w, http.StatusOK, response)
}

// commonCodesInfo is /api/version's summary of the deployment's loaded common-codes list
// (Common Lab Codes for India by default; see docs/agent/LOINC_CLCI.md).
type commonCodesInfo struct {
	Label string `json:"label"`
	Count int    `json:"count"`
}

func (a *app) search(w http.ResponseWriter, r *http.Request) {
	store, err := a.currentStore()
	if err != nil {
		writeError(w, http.StatusServiceUnavailable, err)
		return
	}
	query := r.URL.Query()
	params := loinc.SearchParams{
		Query:          query.Get("q"),
		Class:          query.Get("class"),
		Classes:        queryValues(query, "class"),
		ClassType:      query.Get("classType"),
		Statuses:       queryValues(query, "status"),
		System:         query.Get("system"),
		TimeAspects:    queryValues(query, "timeAspect"),
		Scales:         queryValues(query, "scale"),
		Methods:        queryValues(query, "method"),
		Property:       query.Get("property"),
		OrderObsValues: queryValues(query, "orderObs"),
		RankedOnly:     parseBool(query.Get("rankedOnly")),
		HierarchyCode:  query.Get("hierarchy"),
		Lang:           query.Get("lang"),
		Limit:          parseInt(query.Get("limit"), 25),
		Offset:         parseInt(query.Get("offset"), 0),
	}
	response, err := a.searchTerms(r.Context(), store, params, query.Get("mode"))
	if err != nil {
		writeError(w, searchErrorStatus(err), err)
		return
	}
	writeJSON(w, http.StatusOK, response)
}

func (a *app) term(w http.ResponseWriter, r *http.Request) {
	store, err := a.currentStore()
	if err != nil {
		writeError(w, http.StatusServiceUnavailable, err)
		return
	}
	var term loinc.Term
	term, err = store.Term(r.Context(), r.PathValue("loincNum"))
	if err != nil {
		if errors.Is(err, loinc.ErrNotFound) {
			writeError(w, http.StatusNotFound, err)
			return
		}
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, http.StatusOK, term)
}

func (a *app) termRelationships(w http.ResponseWriter, r *http.Request) {
	store, err := a.currentStore()
	if err != nil {
		writeError(w, http.StatusServiceUnavailable, err)
		return
	}
	graph, err := store.TermRelationships(r.Context(), r.PathValue("loincNum"))
	if err != nil {
		if errors.Is(err, loinc.ErrNotFound) {
			writeError(w, http.StatusNotFound, err)
			return
		}
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, http.StatusOK, graph)
}

func (a *app) facets(w http.ResponseWriter, r *http.Request) {
	store, err := a.currentStore()
	if err != nil {
		writeError(w, http.StatusServiceUnavailable, err)
		return
	}
	facets, err := store.Facets(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, http.StatusOK, facets)
}

func (a *app) cacheStats(w http.ResponseWriter, r *http.Request) {
	store, err := a.currentStore()
	if err != nil {
		writeError(w, http.StatusServiceUnavailable, err)
		return
	}
	writeJSON(w, http.StatusOK, store.CacheStats())
}

func (a *app) sourceOrganizations(w http.ResponseWriter, r *http.Request) {
	store, err := a.currentStore()
	if err != nil {
		writeError(w, http.StatusServiceUnavailable, err)
		return
	}
	items, err := store.SourceOrganizations(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, http.StatusOK, items)
}

// csrfGuard rejects a cross-origin request and, on POST/PUT with a body, requires a JSON content
// type. These routes accept a passphrase header or rely on an app-local session, neither of which
// stops a same-browser cross-site request (no cookie is involved, but a plain HTML form or
// fetch("...", {mode: "no-cors"}) from another origin can still hit them); this closes that gap.
func csrfGuard(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if origin := r.Header.Get("Origin"); origin != "" && !sameOrigin(origin, r.Host) {
			writeError(w, http.StatusForbidden, errors.New("cross-origin request refused"))
			return
		}
		if (r.Method == http.MethodPost || r.Method == http.MethodPut) && r.ContentLength != 0 {
			if ct := r.Header.Get("Content-Type"); !strings.HasPrefix(ct, "application/json") {
				writeError(w, http.StatusUnsupportedMediaType, errors.New("request body must be application/json"))
				return
			}
		}
		next(w, r)
	}
}

// sameOrigin reports whether the Origin header's host:port matches the request's Host, or both
// name a loopback host (so http://localhost:5173 talking to a proxy on 127.0.0.1:8080, as the
// Vite dev proxy does, is not treated as cross-origin).
func sameOrigin(origin, host string) bool {
	u, err := url.Parse(origin)
	if err != nil {
		return false
	}
	if u.Host == host {
		return true
	}
	return isLoopbackHost(u.Hostname()) && isLoopbackHost(hostOnly(host))
}

func isLoopbackHost(host string) bool {
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

func hostOnly(hostport string) string {
	host, _, err := net.SplitHostPort(hostport)
	if err != nil {
		return hostport
	}
	return host
}

const officialPassphraseHeader = "X-Loinc-Passphrase"

// officialGuard rejects official-API requests when the proxy is disabled, or when a passphrase is
// configured and the request doesn't carry it.
func (a *app) officialGuard(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if a.officialDisabled {
			writeError(w, http.StatusForbidden, errors.New("official LOINC Search API access is disabled on this server"))
			return
		}
		if a.officialPassphrase != "" && subtle.ConstantTimeCompare([]byte(r.Header.Get(officialPassphraseHeader)), []byte(a.officialPassphrase)) != 1 {
			writeError(w, http.StatusUnauthorized, errors.New("official API passphrase is missing or incorrect"))
			return
		}
		next(w, r)
	}
}

func (a *app) officialEnvComplete() bool {
	return a.officialEnv.Username != "" && a.officialEnv.Password != ""
}

func (a *app) officialCredentialStatus(w http.ResponseWriter, r *http.Request) {
	var status OfficialCredentialStatus
	switch {
	case a.officialDisabled:
		status = OfficialCredentialStatus{Message: "official LOINC Search API access is disabled on this server"}
	case a.officialEnvComplete():
		status = OfficialCredentialStatus{Saved: true, Usable: true, MaskedUsername: maskUsername(a.officialEnv.Username), Source: "env", Message: "using LOINC_OFFICIAL_USERNAME/LOINC_OFFICIAL_PASSWORD from the environment"}
	case a.officialVault == nil:
		status = OfficialCredentialStatus{Message: "official API credential storage is not configured"}
	default:
		status, _ = a.officialVault.Status(r.Context())
	}
	status.Disabled = a.officialDisabled
	status.PassphraseRequired = a.officialPassphrase != "" && !a.officialDisabled
	writeJSON(w, http.StatusOK, status)
}

func (a *app) deleteOfficialCredentials(w http.ResponseWriter, r *http.Request) {
	if a.officialVault == nil {
		writeJSON(w, http.StatusOK, OfficialCredentialStatus{Saved: false, Usable: false, Message: "official API credential storage is not configured"})
		return
	}
	if err := a.officialVault.Delete(r.Context()); err != nil {
		writeError(w, http.StatusServiceUnavailable, err)
		return
	}
	writeJSON(w, http.StatusOK, OfficialCredentialStatus{Saved: false, Usable: false, Message: "saved official API credentials deleted"})
}

func (a *app) officialSearch(w http.ResponseWriter, r *http.Request) {
	var request OfficialSearchRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&request); err != nil {
		writeError(w, http.StatusBadRequest, errors.New("invalid official API search request"))
		return
	}
	credentials, status, err := a.officialCredentialsForRequest(r.Context(), request)
	if err != nil {
		writeError(w, status, err)
		return
	}
	if request.Remember {
		if a.officialVault == nil {
			writeError(w, http.StatusServiceUnavailable, errors.New("official API credential storage is not configured"))
			return
		}
		if err := a.officialVault.Save(r.Context(), credentials); err != nil {
			writeError(w, http.StatusServiceUnavailable, err)
			return
		}
	}
	response, status, err := a.officialClient.Search(r.Context(), request, credentials)
	if err != nil {
		writeError(w, status, err)
		return
	}
	a.attachOfficialLocalMatches(r.Context(), &response)
	writeJSON(w, status, response)
}

func (a *app) officialCredentialsForRequest(ctx context.Context, request OfficialSearchRequest) (OfficialCredentials, int, error) {
	if request.UseSavedCredentials {
		if a.officialEnvComplete() {
			return a.officialEnv, http.StatusOK, nil
		}
		if a.officialVault == nil {
			return OfficialCredentials{}, http.StatusServiceUnavailable, errors.New("official API credential storage is not configured")
		}
		credentials, err := a.officialVault.Load(ctx)
		if err != nil {
			return OfficialCredentials{}, http.StatusUnauthorized, err
		}
		return credentials, http.StatusOK, nil
	}
	credentials := OfficialCredentials{
		Username: strings.TrimSpace(request.Username),
		Password: request.Password,
	}
	if credentials.Username == "" || credentials.Password == "" {
		return OfficialCredentials{}, http.StatusUnauthorized, errors.New("official API credentials are required")
	}
	return credentials, http.StatusOK, nil
}

func (a *app) accessories(w http.ResponseWriter, r *http.Request) {
	store, err := a.currentStore()
	if err != nil {
		writeError(w, http.StatusServiceUnavailable, err)
		return
	}
	query := r.URL.Query()
	response, err := store.BrowseAccessories(r.Context(), loinc.AccessoryBrowseParams{
		Kind:   query.Get("kind"),
		Query:  query.Get("q"),
		Limit:  parseInt(query.Get("limit"), 50),
		Offset: parseInt(query.Get("offset"), 0),
	})
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, http.StatusOK, response)
}

func (a *app) hierarchy(w http.ResponseWriter, r *http.Request) {
	store, err := a.currentStore()
	if err != nil {
		writeError(w, http.StatusServiceUnavailable, err)
		return
	}
	query := r.URL.Query()
	response, err := store.HierarchyChildren(r.Context(), query.Get("parent"), query.Get("q"), query.Get("navOnly") == "true" || query.Get("navOnly") == "1")
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, http.StatusOK, response)
}

// searchErrorStatus is 400 for a bad search parameter (e.g. an unknown classType), 503 when
// meaning-based search isn't available, else 500.
func searchErrorStatus(err error) int {
	switch {
	case errors.Is(err, loinc.ErrInvalidParam):
		return http.StatusBadRequest
	case errors.Is(err, semantic.ErrNotReady):
		return http.StatusServiceUnavailable
	}
	return http.StatusInternalServerError
}

// searchTerms runs word search (mode "" or "words") or meaning-based search ("semantic",
// "hybrid") with the same filters.
func (a *app) searchTerms(ctx context.Context, store *loinc.Store, params loinc.SearchParams, mode string) (loinc.SearchResponse, error) {
	switch mode = strings.ToLower(strings.TrimSpace(mode)); mode {
	case "", "words":
		return store.Search(ctx, params)
	case "semantic", "hybrid":
		if a.semantic == nil {
			return loinc.SearchResponse{}, fmt.Errorf("%w: set LOINC_EMBEDDING_URL to an OpenAI-compatible embeddings endpoint", semantic.ErrNotReady)
		}
		response, err := a.semantic.Search(ctx, store, params, mode)
		if err != nil {
			return response, err
		}
		return store.PinCLCINameMatches(ctx, params, response)
	default:
		return loinc.SearchResponse{}, fmt.Errorf("%w: mode %q (use words, semantic, or hybrid)", loinc.ErrInvalidParam, mode)
	}
}

func (a *app) semanticStatus(w http.ResponseWriter, r *http.Request) {
	if a.semantic == nil {
		writeJSON(w, http.StatusOK, semantic.Status{State: "disabled", Message: "meaning-based search is off; set LOINC_EMBEDDING_URL (e.g. http://127.0.0.1:1234/v1) and LOINC_EMBEDDING_MODEL"})
		return
	}
	store, _ := a.currentStore()
	writeJSON(w, http.StatusOK, a.semantic.Status(r.Context(), store))
}

func (a *app) semanticRebuild(w http.ResponseWriter, r *http.Request) {
	if a.semantic == nil {
		writeError(w, http.StatusServiceUnavailable, errors.New("meaning-based search is off; set LOINC_EMBEDDING_URL"))
		return
	}
	store, err := a.currentStore()
	if err != nil {
		writeError(w, http.StatusServiceUnavailable, err)
		return
	}
	if err := a.semantic.Rebuild(store); err != nil {
		writeError(w, http.StatusConflict, err)
		return
	}
	writeJSON(w, http.StatusAccepted, a.semantic.Status(r.Context(), store))
}

func (a *app) v1TermsSearch(w http.ResponseWriter, r *http.Request) {
	store, err := a.currentStore()
	if err != nil {
		writeError(w, http.StatusServiceUnavailable, err)
		return
	}
	response, err := a.searchTerms(r.Context(), store, termListParamsFromRequest(r), r.URL.Query().Get("mode"))
	if err != nil {
		writeError(w, searchErrorStatus(err), err)
		return
	}
	writeJSON(w, http.StatusOK, response)
}

// maxMatchNames caps a batch name-match request: each name runs its own term search, so an
// unbounded batch is an unbounded number of queries per request.
const maxMatchNames = 1000

type namesMatchRequest struct {
	Names []string `json:"names"`
}

// v1TermsMatch maps a batch of lab test master names (e.g. an uploaded order set) to LOINC term
// candidates, one word search per name with the same list filters as v1TermsSearch.
func (a *app) v1TermsMatch(w http.ResponseWriter, r *http.Request) {
	store, err := a.currentStore()
	if err != nil {
		writeError(w, http.StatusServiceUnavailable, err)
		return
	}
	var request namesMatchRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 2<<20)).Decode(&request); err != nil {
		writeError(w, http.StatusBadRequest, errors.New("invalid name match request"))
		return
	}
	if len(request.Names) > maxMatchNames {
		writeError(w, http.StatusBadRequest, fmt.Errorf("too many names: max %d", maxMatchNames))
		return
	}
	matches, err := store.MatchNames(r.Context(), request.Names, termListParamsFromRequest(r))
	if err != nil {
		writeError(w, searchErrorStatus(err), err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"matches": matches, "total": len(matches)})
}

func (a *app) v1TermsTop(w http.ResponseWriter, r *http.Request) {
	store, err := a.currentStore()
	if err != nil {
		writeError(w, http.StatusServiceUnavailable, err)
		return
	}
	params := termListParamsFromRequest(r)
	params.Query = ""
	if strings.TrimSpace(params.Sort) == "" || params.Sort == "relevance" {
		params.Sort = "usage"
	}
	response, err := store.Search(r.Context(), params)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, http.StatusOK, response)
}

func (a *app) v1Term(w http.ResponseWriter, r *http.Request) {
	store, err := a.currentStore()
	if err != nil {
		writeError(w, http.StatusServiceUnavailable, err)
		return
	}
	term, err := store.Term(r.Context(), r.PathValue("loincNum"))
	if err != nil {
		writeStoreError(w, err)
		return
	}
	if lang := r.URL.Query().Get("lang"); lang != "" {
		if names, lerr := store.LocalizedNames(r.Context(), lang, []string{term.LOINCNum}); lerr == nil {
			term.LocalizedName = names[term.LOINCNum]
		}
	}
	writeJSON(w, http.StatusOK, term)
}

func (a *app) v1TermFit(w http.ResponseWriter, r *http.Request) {
	store, err := a.currentStore()
	if err != nil {
		writeError(w, http.StatusServiceUnavailable, err)
		return
	}
	fit, err := store.TermFit(r.Context(), r.PathValue("loincNum"))
	if err != nil {
		writeStoreError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, fit)
}

func (a *app) v1TermRelationships(w http.ResponseWriter, r *http.Request) {
	store, err := a.currentStore()
	if err != nil {
		writeError(w, http.StatusServiceUnavailable, err)
		return
	}
	relationships, err := store.TermRelationshipGroups(r.Context(), r.PathValue("loincNum"))
	if err != nil {
		writeStoreError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, relationships)
}

func (a *app) v1TermAnswerLists(w http.ResponseWriter, r *http.Request) {
	store, err := a.currentStore()
	if err != nil {
		writeError(w, http.StatusServiceUnavailable, err)
		return
	}
	response, err := store.TermAnswerLists(r.Context(), r.PathValue("loincNum"), parseInt(r.URL.Query().Get("limit"), 25), parseInt(r.URL.Query().Get("offset"), 0))
	if err != nil {
		writeStoreError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, response)
}

func (a *app) v1TermPanelMemberships(w http.ResponseWriter, r *http.Request) {
	store, err := a.currentStore()
	if err != nil {
		writeError(w, http.StatusServiceUnavailable, err)
		return
	}
	relationships, err := store.TermRelationshipGroups(r.Context(), r.PathValue("loincNum"))
	if err != nil {
		writeStoreError(w, err)
		return
	}
	results := relationships.PanelMemberships
	writeJSON(w, http.StatusOK, loinc.Page[loinc.TermAccessory]{
		Results: results,
		Total:   len(results),
		Limit:   len(results),
		Offset:  0,
		HasMore: false,
	})
}

func (a *app) v1TermCopyright(w http.ResponseWriter, r *http.Request) {
	store, err := a.currentStore()
	if err != nil {
		writeError(w, http.StatusServiceUnavailable, err)
		return
	}
	item, err := store.TermCopyright(r.Context(), r.PathValue("loincNum"))
	if err != nil {
		writeStoreError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, item)
}

func (a *app) v1HierarchyRoots(w http.ResponseWriter, r *http.Request) {
	store, err := a.currentStore()
	if err != nil {
		writeError(w, http.StatusServiceUnavailable, err)
		return
	}
	response, err := store.HierarchyChildren(r.Context(), "", r.URL.Query().Get("q"), true)
	if err != nil {
		writeStoreError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, response)
}

func (a *app) v1HierarchyNode(w http.ResponseWriter, r *http.Request) {
	store, err := a.currentStore()
	if err != nil {
		writeError(w, http.StatusServiceUnavailable, err)
		return
	}
	node, err := store.HierarchyNode(r.Context(), r.PathValue("nodeId"))
	if err != nil {
		writeStoreError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, node)
}

func (a *app) v1HierarchyParents(w http.ResponseWriter, r *http.Request) {
	store, err := a.currentStore()
	if err != nil {
		writeError(w, http.StatusServiceUnavailable, err)
		return
	}
	nodes, err := store.HierarchyParents(r.Context(), r.PathValue("nodeId"))
	if err != nil {
		writeStoreError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, loinc.Page[loinc.HierarchyNode]{Results: nodes, Total: len(nodes), Limit: len(nodes), Offset: 0, HasMore: false})
}

func (a *app) v1HierarchyChildren(w http.ResponseWriter, r *http.Request) {
	store, err := a.currentStore()
	if err != nil {
		writeError(w, http.StatusServiceUnavailable, err)
		return
	}
	response, err := store.HierarchyChildren(r.Context(), r.PathValue("nodeId"), r.URL.Query().Get("q"), true)
	if err != nil {
		writeStoreError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, response)
}

func (a *app) v1HierarchyTerms(w http.ResponseWriter, r *http.Request) {
	store, err := a.currentStore()
	if err != nil {
		writeError(w, http.StatusServiceUnavailable, err)
		return
	}
	params := termListParamsFromRequest(r)
	params.HierarchyNodeID = r.PathValue("nodeId")
	response, err := store.Search(r.Context(), params)
	if err != nil {
		writeStoreError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, response)
}

func (a *app) v1PanelsSearch(w http.ResponseWriter, r *http.Request) {
	store, err := a.currentStore()
	if err != nil {
		writeError(w, http.StatusServiceUnavailable, err)
		return
	}
	response, err := store.SearchPanels(r.Context(), termListParamsFromRequest(r))
	if err != nil {
		writeStoreError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, response)
}

func (a *app) v1Panel(w http.ResponseWriter, r *http.Request) {
	a.v1Term(w, r)
}

func (a *app) v1PanelItems(w http.ResponseWriter, r *http.Request) {
	store, err := a.currentStore()
	if err != nil {
		writeError(w, http.StatusServiceUnavailable, err)
		return
	}
	response, err := store.PanelItems(r.Context(), r.PathValue("loincNum"), parseInt(r.URL.Query().Get("limit"), 100), parseInt(r.URL.Query().Get("offset"), 0))
	if err != nil {
		writeStoreError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, response)
}

func (a *app) v1AnswerListsSearch(w http.ResponseWriter, r *http.Request) {
	store, err := a.currentStore()
	if err != nil {
		writeError(w, http.StatusServiceUnavailable, err)
		return
	}
	response, err := store.SearchAnswerLists(r.Context(), r.URL.Query().Get("q"), parseInt(r.URL.Query().Get("limit"), 25), parseInt(r.URL.Query().Get("offset"), 0))
	if err != nil {
		writeStoreError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, response)
}

func (a *app) v1AnswerList(w http.ResponseWriter, r *http.Request) {
	store, err := a.currentStore()
	if err != nil {
		writeError(w, http.StatusServiceUnavailable, err)
		return
	}
	item, err := store.AnswerList(r.Context(), r.PathValue("answerListId"))
	if err != nil {
		writeStoreError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, item)
}

func (a *app) v1AnswerListAnswers(w http.ResponseWriter, r *http.Request) {
	store, err := a.currentStore()
	if err != nil {
		writeError(w, http.StatusServiceUnavailable, err)
		return
	}
	response, err := store.AnswerListAnswers(r.Context(), r.PathValue("answerListId"), parseInt(r.URL.Query().Get("limit"), 100), parseInt(r.URL.Query().Get("offset"), 0))
	if err != nil {
		writeStoreError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, response)
}

func (a *app) v1AnswerListTerms(w http.ResponseWriter, r *http.Request) {
	store, err := a.currentStore()
	if err != nil {
		writeError(w, http.StatusServiceUnavailable, err)
		return
	}
	params := termListParamsFromRequest(r)
	params.AnswerListID = r.PathValue("answerListId")
	response, err := store.Search(r.Context(), params)
	if err != nil {
		writeStoreError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, response)
}

func (a *app) v1PartsSearch(w http.ResponseWriter, r *http.Request) {
	store, err := a.currentStore()
	if err != nil {
		writeError(w, http.StatusServiceUnavailable, err)
		return
	}
	response, err := store.SearchParts(r.Context(), r.URL.Query().Get("q"), parseInt(r.URL.Query().Get("limit"), 25), parseInt(r.URL.Query().Get("offset"), 0))
	if err != nil {
		writeStoreError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, response)
}

func (a *app) v1Part(w http.ResponseWriter, r *http.Request) {
	store, err := a.currentStore()
	if err != nil {
		writeError(w, http.StatusServiceUnavailable, err)
		return
	}
	item, err := store.Part(r.Context(), r.PathValue("partNumber"))
	if err != nil {
		writeStoreError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, item)
}

func (a *app) v1PartTerms(w http.ResponseWriter, r *http.Request) {
	store, err := a.currentStore()
	if err != nil {
		writeError(w, http.StatusServiceUnavailable, err)
		return
	}
	params := termListParamsFromRequest(r)
	params.PartNumber = r.PathValue("partNumber")
	params.PartLinkSet = r.URL.Query().Get("linkSet")
	response, err := store.Search(r.Context(), params)
	if err != nil {
		writeStoreError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, response)
}

func (a *app) v1GroupsSearch(w http.ResponseWriter, r *http.Request) {
	store, err := a.currentStore()
	if err != nil {
		writeError(w, http.StatusServiceUnavailable, err)
		return
	}
	response, err := store.SearchGroups(r.Context(), r.URL.Query().Get("q"), parseInt(r.URL.Query().Get("limit"), 25), parseInt(r.URL.Query().Get("offset"), 0))
	if err != nil {
		writeStoreError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, response)
}

func (a *app) v1Group(w http.ResponseWriter, r *http.Request) {
	store, err := a.currentStore()
	if err != nil {
		writeError(w, http.StatusServiceUnavailable, err)
		return
	}
	item, err := store.Group(r.Context(), r.PathValue("groupId"))
	if err != nil {
		writeStoreError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, item)
}

func (a *app) v1GroupTerms(w http.ResponseWriter, r *http.Request) {
	store, err := a.currentStore()
	if err != nil {
		writeError(w, http.StatusServiceUnavailable, err)
		return
	}
	params := termListParamsFromRequest(r)
	params.GroupID = r.PathValue("groupId")
	response, err := store.Search(r.Context(), params)
	if err != nil {
		writeStoreError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, response)
}

func (a *app) v1SourceOrganization(w http.ResponseWriter, r *http.Request) {
	store, err := a.currentStore()
	if err != nil {
		writeError(w, http.StatusServiceUnavailable, err)
		return
	}
	item, err := store.SourceOrganization(r.Context(), r.PathValue("id"))
	if err != nil {
		writeStoreError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, item)
}

func (a *app) openapi(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, openAPISpec)
}

func OpenAPIJSON() string {
	data, err := json.MarshalIndent(openAPISpec, "", "  ")
	if err != nil {
		return "{}"
	}
	return string(data)
}

func (a *app) swaggerDocs(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("content-type", "text/html; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	fmt.Fprint(w, `<!doctype html>
<html lang="en">
<head>
  <meta charset="utf-8">
  <meta name="viewport" content="width=device-width, initial-scale=1">
  <title>LOINC Browser API</title>
  <link rel="stylesheet" href="/vendor/swagger-ui/swagger-ui.css">
  <style>
    body { margin: 0; background: #f8fafc; }
    .swagger-ui .topbar { display: none; }
    .api-title { padding: 16px 24px; border-bottom: 1px solid #e4e4e7; background: white; font: 600 18px system-ui, sans-serif; }
  </style>
</head>
<body>
  <div class="api-title">LOINC Browser API</div>
  <div id="swagger-ui"></div>
  <script src="/vendor/swagger-ui/swagger-ui-bundle.js"></script>
  <script>
    window.ui = SwaggerUIBundle({
      url: "/openapi.json",
      dom_id: "#swagger-ui",
      deepLinking: true,
      presets: [SwaggerUIBundle.presets.apis],
      layout: "BaseLayout"
    });
  </script>
</body>
</html>`)
}

func (a *app) markdownDoc(name string, scope string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		path := ""
		if scope == "agent" {
			path = filepath.Join(a.agentDocsDir(), name)
		} else {
			path = filepath.Join(filepath.Dir(a.agentDocsDir()), name)
		}
		data, err := os.ReadFile(path)
		if err != nil {
			writeError(w, http.StatusNotFound, fmt.Errorf("documentation file not found: %s", path))
			return
		}
		w.Header().Set("content-type", "text/html; charset=utf-8")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(renderMarkdownDocHTML(name, string(data))))
	}
}

// markdownDocFile serves relative cross-links between docs (e.g. API.md -> /docs/API.md).
// Only top-level *.md files in the docs directory; the pattern {file} cannot contain "/".
func (a *app) markdownDocFile(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("file")
	if !strings.HasSuffix(name, ".md") || name != filepath.Base(name) || strings.HasPrefix(name, ".") {
		writeError(w, http.StatusNotFound, fmt.Errorf("documentation file not found: %s", name))
		return
	}
	scope := "docs"
	if _, err := os.Stat(filepath.Join(filepath.Dir(a.agentDocsDir()), name)); err != nil {
		scope = "agent" // e.g. LOINC_CONCEPTS.md lives in docs/agent
	}
	a.markdownDoc(name, scope)(w, r)
}

// relativeDocLink matches rendered hrefs to sibling or parent-directory Markdown files
// (e.g. "LOCAL_APIS.md", "../FHIR_TERMINOLOGY_PLAN.md#x"); they work on GitHub but not under
// /docs/{route}, so the in-app renderer points them at /docs/{file}.md.
var relativeDocLink = regexp.MustCompile(`href="(?:\.\./|\./)*(?:agent/)?([A-Za-z0-9_-]+\.md)(#[^"]*)?"`)

func renderMarkdownDocHTML(name string, markdown string) string {
	title := strings.TrimSuffix(filepath.Base(name), filepath.Ext(name))
	lines := strings.Split(markdown, "\n")
	for _, line := range lines {
		if heading, ok := strings.CutPrefix(strings.TrimSpace(line), "# "); ok {
			title = heading
			break
		}
	}
	var rendered bytes.Buffer
	md := goldmark.New(
		goldmark.WithExtensions(extension.Table, extension.Strikethrough, extension.TaskList),
		goldmark.WithRendererOptions(goldmarkhtml.WithUnsafe()),
	)
	if err := md.Convert([]byte(markdown), &rendered); err != nil {
		rendered.WriteString("<pre>")
		rendered.WriteString(stdhtml.EscapeString(markdown))
		rendered.WriteString("</pre>")
	}
	body := relativeDocLink.ReplaceAll(rendered.Bytes(), []byte(`href="/docs/$1$2"`))
	rendered.Reset()
	rendered.Write(body)
	return fmt.Sprintf(`<!doctype html>
<html lang="en">
<head>
  <meta charset="utf-8">
  <meta name="viewport" content="width=device-width, initial-scale=1">
  <title>%s</title>
  <style>
    :root { color-scheme: light; font-family: Inter, ui-sans-serif, system-ui, -apple-system, BlinkMacSystemFont, "Segoe UI", sans-serif; }
    body { margin: 0; background: #f8fafc; color: #18181b; }
    main { max-width: 920px; margin: 0 auto; padding: 32px 24px 56px; }
    h1 { margin: 0 0 24px; font-size: 32px; line-height: 1.15; letter-spacing: 0; }
    h2 { margin: 32px 0 12px; font-size: 22px; line-height: 1.25; letter-spacing: 0; }
    h3 { margin: 24px 0 10px; font-size: 17px; line-height: 1.35; letter-spacing: 0; }
    p, li { font-size: 15px; line-height: 1.7; }
    ul, ol { padding-left: 24px; }
    code { border-radius: 4px; background: #f4f4f5; padding: 1px 4px; font: 0.92em ui-monospace, SFMono-Regular, Menlo, Monaco, Consolas, "Liberation Mono", monospace; }
    pre { overflow-x: auto; border-radius: 8px; background: #18181b; color: #fafafa; padding: 14px 16px; font: 13px/1.6 ui-monospace, SFMono-Regular, Menlo, Monaco, Consolas, "Liberation Mono", monospace; }
    pre code { background: transparent; padding: 0; color: inherit; }
    table { width: 100%%; border-collapse: collapse; margin: 16px 0; font-size: 14px; }
    th, td { border: 1px solid #e4e4e7; padding: 8px 10px; text-align: left; vertical-align: top; }
    th { background: #f4f4f5; font-weight: 600; }
    a { color: #0369a1; }
  </style>
</head>
<body>
  <main>
    %s
  </main>
</body>
</html>`, stdhtml.EscapeString(title), rendered.String())
}

func (a *app) agentDocsDir() string {
	if strings.TrimSpace(a.docsDir) != "" {
		return a.docsDir
	}
	return filepath.Join(".", "docs", "agent")
}

func (a *app) currentStore() (*loinc.Store, error) {
	a.mu.RLock()
	defer a.mu.RUnlock()
	if a.store == nil {
		return nil, errors.New("LOINC database is not loaded")
	}
	return a.store, nil
}

func (a *app) swapStore(store *loinc.Store) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	old := a.store
	a.store = store
	if old != nil {
		return old.Close()
	}
	return nil
}

func (a *app) frontend(w http.ResponseWriter, r *http.Request) {
	if strings.HasPrefix(r.URL.Path, "/api/") {
		http.NotFound(w, r)
		return
	}
	if a.assets == nil {
		w.Header().Set("content-type", "text/html; charset=utf-8")
		w.WriteHeader(http.StatusOK)
		fmt.Fprint(w, `<html><body><h1>LOINC Browser</h1><p>Frontend assets are not built yet.</p></body></html>`)
		return
	}
	http.FileServer(a.assets).ServeHTTP(w, r)
}

func parseInt(raw string, fallback int) int {
	if raw == "" {
		return fallback
	}
	value, err := strconv.Atoi(raw)
	if err != nil {
		return fallback
	}
	return value
}

func parseBool(raw string) bool {
	raw = strings.TrimSpace(strings.ToLower(raw))
	return raw == "1" || raw == "true" || raw == "yes"
}

func queryValues(values map[string][]string, key string) []string {
	raw := values[key]
	filtered := make([]string, 0, len(raw))
	for _, value := range raw {
		value = strings.TrimSpace(value)
		if value != "" {
			filtered = append(filtered, value)
		}
	}
	return filtered
}

func termListParamsFromRequest(r *http.Request) loinc.SearchParams {
	query := r.URL.Query()
	return loinc.SearchParams{
		Query:              query.Get("q"),
		Class:              query.Get("class"),
		Classes:            queryValues(query, "class"),
		ClassType:          query.Get("classType"),
		Statuses:           queryValues(query, "status"),
		UsageType:          query.Get("usageType"),
		RankMode:           query.Get("rankMode"),
		Sort:               query.Get("sort"),
		System:             query.Get("system"),
		TimeAspects:        queryValues(query, "timeAspect"),
		Scales:             queryValues(query, "scale"),
		Methods:            queryValues(query, "method"),
		Property:           query.Get("property"),
		OrderObsValues:     queryValues(query, "orderObs"),
		RankedOnly:         parseBool(query.Get("rankedOnly")),
		HierarchyNodeID:    firstNonEmpty(query.Get("hierarchyNodeId"), query.Get("hierarchy")),
		Component:          query.Get("component"),
		ComponentFamily:    parseBool(query.Get("componentFamily")),
		PanelContains:      queryValues(query, "contains"),
		UniversalLabOrders: parseBool(query.Get("universalLabOrders")),
		CLCI:               parseBool(query.Get("clci")) || parseBool(query.Get("commonCodes")),
		RadParts:           loinc.RadParts(query.Get),
		Lang:               query.Get("lang"),
		Limit:              parseInt(query.Get("limit"), 25),
		Offset:             parseInt(query.Get("offset"), 0),
		PanelOnly:          query.Get("panels") == "only",
		ExcludePanels:      query.Get("panels") == "exclude",
	}
}

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if strings.TrimSpace(value) != "" {
			return value
		}
	}
	return ""
}

func writeJSON(w http.ResponseWriter, status int, value any) {
	w.Header().Set("content-type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(value)
}

func writeStoreError(w http.ResponseWriter, err error) {
	if errors.Is(err, loinc.ErrNotFound) {
		writeError(w, http.StatusNotFound, err)
		return
	}
	writeError(w, http.StatusInternalServerError, err)
}

func writeError(w http.ResponseWriter, status int, err error) {
	writeJSON(w, status, map[string]any{
		"error": err.Error(),
	})
}
