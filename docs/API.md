# LOINC v1 API Guide

This document is the structured reference for the normalized LOINC API used by the local browser and by EMR form-builder clients. The machine-readable OpenAPI 3.1 document is served by the app at `/openapi.json`; this guide explains how to use the routes and how the route groups fit together.

The `/api/v1` routes are the primary API contract. They read normalized SQLite tables directly and avoid compatibility relationship tables, raw JSON fallback columns, and nested relationship payloads in term detail responses.

## API scope

Base URL in development:

```text
http://localhost:9005
```

Common alternate local URL:

```text
http://localhost:18080
```

Primary documentation endpoints:

| Route | Purpose |
| --- | --- |
| `/api/docs` | Swagger UI for interactive API browsing. |
| `/openapi.json` | OpenAPI 3.1 machine-readable contract. |
| `/api/v1/health` | v1 health check. |
| `/api/version` | Application version metadata for the UI, scripts, and release checks. |
| `/api/v1/version` | v1 version metadata endpoint. |
| `/docs/mcp` | Live Markdown MCP guide served from `docs/MCP.md`. |
| `/docs/api` | This guide, served live from `docs/API.md`. |
| `/docs/local-apis` | Live Markdown guide to the local FHIR + Search API clones, served from `docs/LOCAL_APIS.md`. |
| `/docs/concepts` | Live Markdown concept guide served from `docs/agent/LOINC_CONCEPTS.md`. |
| `/docs/agent-guide` | Live Markdown agent guide served from `docs/agent/LOINC_AGENT_GUIDE.md`. |
| `/docs/{file}.md` | Any other top-level file in `docs/`, rendered live (for example `/docs/LOCAL_APIS.md`, `/docs/FHIR_TERMINOLOGY_PLAN.md`). Only a bare top-level filename ending in `.md` resolves; no subdirectories. |

Operational endpoints outside `/api/v1`, such as `/api/import/upload`, may remain for local release loading and development. New API clients should use `/api/v1` for LOINC search, relationships, hierarchy browsing, and form-builder workflows.

Older routes the browser UI still uses (no HATEOAS links except where noted; prefer the `/api/v1` equivalent):

| Route | Returns | Prefer |
| --- | --- | --- |
| `GET /api/health` | `{"ok": true}` | `/api/v1/health` |
| `GET /api/terms/{loincNum}` | Term detail, as `/api/v1/terms/{loincNum}` | `/api/v1/terms/{loincNum}` |
| `GET /api/terms/{loincNum}/relationships` | `outgoingMapTo`, `incomingMapTo`, `sharedConcepts` | `/api/v1/terms/{loincNum}/relationships` |
| `GET /api/facets` | Whole-release value counts for `classes`, `statuses`, `systems`, `timeAspects`, `scales`, `methods`, `properties`, `orderObs` (top 500 per field, all statuses, cached). Not filtered by a query. | — |
| `GET /api/hierarchy?parentNodeId=&q=` | One level of the LOINC hierarchy tree (`results`, `_links`) | `/api/v1/hierarchy/roots`, `/api/v1/hierarchy/nodes/{nodeId}` |
| `GET /api/accessories?kind=&q=` | Paged parts, answer lists, groups and other accessory rows | the `/api/v1` accessory routes |
| `GET /api/source-organizations` | Every source organization (array) | `/api/v1/source-organizations` |
| `GET /api/cache` | Cache hit, miss and entry counts, for diagnostics | — |

## Design principles

- Search and list routes return small paginated summaries.
- Detail routes return one focused resource, not large nested relationship graphs.
- Relationship routes expose direct lightweight relationship records and HATEOAS links to deeper endpoints.
- Shared term-list routes use the same status, usage, rank, sort, and pagination semantics.
- Hierarchy browsing uses `nodeId`, not hierarchy concept code, so duplicate codes can be browsed safely.
- Relationship data is read from normalized tables such as `loinc_map_to`, `loinc_part_links`, `loinc_answer_list_links`, `panel_items`, `group_loinc_terms`, and hierarchy occurrence/subtree tables.

## HATEOAS

Responses include `_links` wherever the client needs a next action. Treat these links as navigational hints rather than hard-coding every follow-up route in UI code.

Typical term summary links:

```json
{
  "_links": {
    "self": "/api/v1/terms/1234-5",
    "fit": "/api/v1/terms/1234-5/fit",
    "relationships": "/api/v1/terms/1234-5/relationships"
  }
}
```

Typical page links:

```json
{
  "_links": {
    "self": "/api/v1/terms/search?q=glucose&limit=25&offset=0",
    "next": "/api/v1/terms/search?q=glucose&limit=25&offset=25",
    "prev": ""
  }
}
```

## Pagination

List responses use a page envelope:

```json
{
  "results": [],
  "total": 0,
  "limit": 25,
  "offset": 0,
  "hasMore": false,
  "_links": {
    "self": "",
    "next": "",
    "prev": ""
  }
}
```

Rules:

- `limit` defaults to `25` for most routes.
- Term-list `limit` is capped at `100`.
- `offset` defaults to `0`.
- Use `_links.next` for paging when present.
- Panel items and answer-list answers default to `limit=100` because they often represent authored form structure.

## Term list defaults

All shared term-list routes use the same defaults unless a route says otherwise:

| Parameter | Default | Meaning |
| --- | --- | --- |
| `q` | empty | Full-text search query or exact LOINC number. |
| `status` | not `DEPRECATED` | Repeatable status filter. Use `status=DEPRECATED` to browse deprecated terms, or `status=*` to include all statuses. An exact LOINC number in `q` finds that term whatever its status. |
| `usageType` | `any` | `any`, `observation`, or `order`. |
| `rankMode` | `observation` | Which rank field drives usage sorting and `rankedOnly`. |
| `panels` | both | `only` keeps panels (terms with panel members); `exclude` keeps single items. |
| `sort` | `relevance` when `q` is present, otherwise `usage` | `relevance`, `usage`, or `alpha`. |
| `rankedOnly` | `false` | When true, require a positive rank in the selected `rankMode`. |
| `limit` | `25` | Maximum rows to return. Term-list maximum is `100`. |
| `offset` | `0` | Result offset. |

How `q` matches:

- Every word must match, as a whole word or a prefix (`gluc` finds glucose). A whole-word match,
  for example an abbreviation such as `CRP` or `HBsAg` in LOINC's related names, ranks above a
  prefix-only match.
- Words that never narrow a LOINC search are ignored unless nothing else is left: English
  function words (`for`, `of`, `the`, `in`, …) and generic request words (`routine`,
  `examination`, `exam`, `test`, `level`, `estimation`, `analysis`, `study`, `assay`,
  `investigation`, `report`). "potassium test" searches for potassium.
- Relevance (the default order when `q` is present) blends three things: the text match, weighted
  by field (LOINC number, component, name, and display name most; related names less; the long
  definition least); how commonly the term is used (its common test or order rank, per
  `rankMode`); and demotions for TRIAL and DISCOURAGED terms and for panels, unless the query says
  "panel", "pnl", "battery", or "profile".
- When no term matches every word, the search drops as few words as possible, dropping the most
  common words first so the specific one (usually the analyte) is kept, and never dropping a
  specimen word (blood, urine, serum, plasma, CSF, sputum, stool, fluid, …), and returns
  `"relaxed": true`, `"droppedWords": [...]`, and a `notice`. If only generic words would remain
  (more than 1,000 matches), it returns no results with a `notice` instead. Queries of more than
  six words are not relaxed.
- Spelling fallback: when nothing matches, or words had to be dropped, misspelt words of 5 or more
  letters are corrected against the Bleve index (`LOINC_SEARCH_INDEX_PATH`; off without it) and the
  search is retried. A better result is returned with `correctedQuery` and a `notice` ("Showing
  results for cholesterol"); `q=cholestrol` finds 2093-3.
- Other response fields: `ignoredWords` lists stop and generic words skipped ("for", "test",
  "routine"); `synonyms` lists request shorthands rewritten before searching (`usg` → US, `esr` →
  Sed Rat, `egfr` → glomerular filtration rate, `spo2` → oxygen saturation); `clciMatches` lists the
  common-codes list's codes for a matching name (see `clci` below).

Meaning-based search (`mode=semantic` or `mode=hybrid`):

- Off unless `LOINC_EMBEDDING_URL` points at an OpenAI-compatible embeddings endpoint (LM Studio
  `http://127.0.0.1:1234/v1`, Ollama, vLLM, or a hosted API with `LOINC_EMBEDDING_API_KEY`).
  `LOINC_EMBEDDING_MODEL` defaults to `text-embedding-qwen3-embedding-0.6b`.
- `GET /api/v1/semantic/status` reports `disabled`, `missing`, `building` (with `done`/`total`),
  `incomplete`, `stale`, or `ready`. `POST /api/v1/semantic/rebuild` starts a background build
  (202); a stopped build resumes. A full 2.82 build embeds 109,325 terms, about 40 minutes with
  Qwen3-embedding 0.6B in LM Studio.
- All filters (`status`, `class`, `classType`, ...) apply. `semantic` orders by similarity;
  `hybrid` merges the meaning and word rankings (reciprocal rank fusion) and is the better
  default for natural-language requests. Responses carry `"mode"`; `rank` is the score (lower is
  better, comparable within one response only).
- Every query is embedded by the endpoint at search time, so with a hosted endpoint the query
  text leaves the machine.

When the mapper's guide CSV is loaded (see DEPLOYMENT.md), term results and term detail also carry
`exampleUcum` (LOINC's example unit, e.g. `mg/dL` for 2345-7) and `mapperComment` (LOINC's mapping
note, e.g. HbA1c NGSP vs IFCC for 4548-4). Compare `exampleUcum` with the local unit to choose
between mass and molar, activity and mass, or concentration and rate variants.

Additional term filters:

| Parameter | Meaning |
| --- | --- |
| `class` | LOINC class filter; repeat for several (`class=CHEM&class=SERO`). |
| `mode` | `words` (default), `semantic` (nearest terms by meaning), or `hybrid` (meaning and word results merged). The meaning modes need the meaning index (see below); otherwise they return 503. |
| `classType` | LOINC CLASSTYPE: `lab`, `clinical` (includes radiology), `attachment`, or `survey` (or `1`-`4`). Unknown values return 400. |
| `panels` | `only`: panels only (terms that have panel members). `exclude`: single items only. Unset: both. |
| `system` | System axis filter. |
| `timeAspect` | Repeatable time aspect filter. |
| `scale` | Repeatable scale filter. |
| `method` | Repeatable method filter. |
| `property` | Property axis filter. |
| `orderObs` | Repeatable raw `ORDER_OBS` filter. |
| `hierarchyNodeId` | Restrict results to a hierarchy occurrence subtree. |
| `component` | Exact LOINC Component, case-insensitive: every method, scale, property, and specimen variant of one analyte. `/api/v1/terms/search?component=Thyrotropin&system=Ser/Plas` lists TSH 3016-3, 11579-0 (2nd generation), and 11580-8 (3rd generation) first (no `q` sorts by usage); `component=Troponin I.cardiac` lists quantitative, high-sensitivity, point-of-care blood, and qualitative troponin I. Add `scale=Qn` or `scale=Ord` to split quantitative from qualitative. |
| `componentFamily` | With `component`: also match its ratio forms, so the variants a user might mean are listed together. `component=Hemoglobin A1c&componentFamily=true` returns 41995-2 (mass concentration) and 4548-4 (Hemoglobin A1c/Hemoglobin.total, the % form). |
| `contains` | Repeatable. Keep only panels containing every listed LOINC number: `/api/v1/panels/search?contains=5902-2&contains=6301-6` returns the PT panel 34528-0 first (no `q` sorts by usage). Use it to map a combined request ("pt inr") once its tests are known. |
| `universalLabOrders` | `true` keeps only terms in LOINC's Universal Lab Orders value set (orderable lab tests). |
| `clci` | `true` keeps only terms in the deployment's loaded common-codes list — Common Lab Codes for India by default, or any list set via `LOINC_COMMON_CODES_CSV` (400 if none is loaded). `commonCodes=true` is the same filter under its list-agnostic name. When loaded, ranking prefers the listed codes, results carry `localName` (and `clciName` when the list is CLCI), and a query that matches a listed name lists those codes first (response `clciMatches`). See `docs/agent/LOINC_CLCI.md`. |
| `radModality`, `radSubtype`, `radRegion`, `radFocus`, `radLaterality`, `radContrast`, `radView` | Radiology filters on the RSNA playbook parts, matched exactly but case-insensitively: `radModality=CT&radRegion=Head&radContrast=WO` returns 30799-1 (CT Head WO contrast) first. `radContrast` is `W`, `WO`, or `WO & W`. Combine with `q` for anything else in the name. |
| `lang` | A linguistic variant language code from `/api/version`'s `languages` (e.g. `de-DE`). Adds `localizedName` to each result — the term's `LONG_COMMON_NAME` translated into that language, when the release has that translation. It also makes word search match that language's names in addition to English (e.g. `q=Natrium&lang=de-DE` finds Sodium terms), once the background language index has finished building after the release loads; until then it falls back to English-only matching. Localized-only matches are appended after any English matches (or, when English matches nothing, returned on their own, ranked by usage then relevance); every other filter (class, status, clci, ...) still applies. An unrecognised code is ignored, not an error. `GET /api/v1/terms/{loincNum}?lang=` also adds `localizedName` to the term detail. |

Usage filters:

- `usageType=observation` returns terms whose `ORDER_OBS` behaves as observation or both.
- `usageType=order` returns terms whose `ORDER_OBS` behaves as order or both.
- `usageType=any` does not restrict order/observation use.

Rank modes:

- `rankMode=observation` uses `commonTestRank`.
- `rankMode=order` uses `commonOrderRank`.
- Lower positive rank values are better for usage sorting.
- Unranked terms stay searchable unless `rankedOnly=true`.

## Core response shapes

### Term summary

Term-list routes return `TermSummary`-like results. These are intentionally compact:

```json
{
  "loincNum": "1234-5",
  "longCommonName": "Example term",
  "shortName": "Example",
  "displayName": "Example",
  "status": "ACTIVE",
  "orderObs": "Both",
  "usageTypes": ["observation", "order"],
  "commonTestRank": 1,
  "commonOrderRank": 10,
  "system": "Serum",
  "class": "CHEM",
  "scale": "Qn",
  "property": "MCnc",
  "_links": {}
}
```

### Term detail

`GET /api/v1/terms/{loincNum}` returns full term metadata plus links. It does not embed relationship lists. Use the relationship, answer-list, panel, hierarchy, part, and group endpoints for those use cases.

### Term fit

`GET /api/v1/terms/{loincNum}/fit` is a compact suitability view for form builders. It includes:

- status flags: deprecated, discouraged, inactive
- usage flags: order, observation, or both
- `commonTestRank` and `commonOrderRank`
- whether the term has answer lists, panel items, panel memberships, hierarchy membership, or external copyright metadata
- links back to the term and relevant relationship endpoints

## Complete v1 route map

### Health

| Method | Route | Purpose |
| --- | --- | --- |
| GET | `/api/v1/health` | Check that the API server is responding. |

### Version

| Method | Route | Purpose |
| --- | --- | --- |
| GET | `/api/version` | Get app version, build commit, build date when present, Go target platform, `loincVersion` (the loaded LOINC release, e.g. `2.82`; omitted before an import), `commonCodes` (`{"label","count"}` for the loaded common-codes list, omitted when none), and `languages` (`[{"code","label"}]`, the LOINC linguistic variant languages available, e.g. `{"code":"de-DE","label":"German (GERMANY)"}`; `[]` when none). |
| GET | `/api/v1/version` | Same version metadata under the v1 API namespace. |

Example response:

```json
{
  "version": "0.92",
  "commit": "dev",
  "goos": "darwin",
  "goarch": "arm64",
  "loincVersion": "2.82"
}
```

### Terms

| Method | Route | Purpose |
| --- | --- | --- |
| GET | `/api/v1/terms/search` | Search ranked LOINC terms for an EMR field. |
| GET | `/api/v1/terms/top` | Browse top ranked terms without a text query. |
| POST | `/api/v1/terms/match` | Match a batch of local test names (a lab test master) to LOINC in one request. |
| GET | `/api/v1/terms/{loincNum}` | Get one full term detail. |
| GET | `/api/v1/terms/{loincNum}/fit` | Get form-builder suitability metadata. |
| GET | `/api/v1/terms/{loincNum}/relationships` | Get grouped lightweight relationships. |
| GET | `/api/v1/terms/{loincNum}/answer-lists` | List answer lists linked to one term. |
| GET | `/api/v1/terms/{loincNum}/panel-memberships` | List panels that contain one term. |
| GET | `/api/v1/terms/{loincNum}/copyright` | Get copyright/source metadata state for one term. |

### Batch name matching

`POST /api/v1/terms/match` takes `{"names": [...]}` (at most 1,000; more returns 400) and the same filter query parameters as `/api/v1/terms/search` (`classType`, `class`, `clci`, `status`, ...). Each name runs as a word search, with shorthands, the CLCI prior, and the relaxed retry, and returns up to 5 candidates, best first. Matches are returned in input order, each with a `bucket`:

- `confident`: the name is a LOINC number, or the top candidate is a common-codes (CLCI) name match, or the search matched every word and the top candidate is a commonly used term (common test or order rank) well clear of the runner-up. A lone result is never confident on its own. On a 6,761-name hospital test master, a judged sample of confident picks was 98% correct under this rule (80% before).
- `review`: candidates exist, but a person should pick.
- `none`: nothing matched.

```bash
curl -X POST 'http://localhost:9005/api/v1/terms/match?classType=lab' \
  -H 'content-type: application/json' \
  -d '{"names": ["Serum Sodium", "HbA1c", "2345-7", "xyzzy"]}'
```

```json
{
  "matches": [
    {"name": "Serum Sodium", "bucket": "confident", "candidates": [{"loincNum": "2951-2", "...": "..."}]},
    {"name": "HbA1c", "bucket": "review", "candidates": [{"loincNum": "41995-2", "...": "..."}]},
    {"name": "2345-7", "bucket": "confident", "candidates": [{"loincNum": "2345-7", "...": "..."}]},
    {"name": "xyzzy", "bucket": "none", "candidates": []}
  ],
  "total": 4
}
```

The UI's **Map a list** screen sends batches of 200.

### Hierarchy

| Method | Route | Purpose |
| --- | --- | --- |
| GET | `/api/v1/hierarchy/roots` | List root hierarchy nodes. |
| GET | `/api/v1/hierarchy/nodes/{nodeId}` | Get one hierarchy occurrence node. |
| GET | `/api/v1/hierarchy/nodes/{nodeId}/parents` | List parent nodes for breadcrumb navigation. |
| GET | `/api/v1/hierarchy/nodes/{nodeId}/children` | List immediate children. |
| GET | `/api/v1/hierarchy/nodes/{nodeId}/terms` | List terms under a hierarchy subtree. |

Hierarchy node responses include:

| Field | Meaning |
| --- | --- |
| `nodeId` | Stable occurrence identity used for browsing. |
| `code` | Hierarchy concept code. Not unique enough for browse state. |
| `label` | Display label. |
| `pathKey` | Path-preserving key from the imported hierarchy. |
| `parentNodeId` | Parent occurrence identity. |
| `termCount` | Terms under this occurrence. |
| `childCount` | Immediate children. |
| `_links` | Links to self, parents, children, and terms where available. |

### Panels and questionnaire forms

| Method | Route | Purpose |
| --- | --- | --- |
| GET | `/api/v1/panels/search` | Search terms that act as panels or forms. |
| GET | `/api/v1/panels/{loincNum}` | Get panel term detail. |
| GET | `/api/v1/panels/{loincNum}/items` | List panel or questionnaire items in authored sequence. |

Panel item records include:

| Field | Meaning |
| --- | --- |
| `parentLoincNum` | Parent panel/form LOINC number. |
| `childLoincNum` | Child item LOINC number. |
| `sequence` | Authored item order. |
| `displayNameForForm` | Form display label from the panel artifact. |
| `observationRequired` | Whether the observation is required in the panel artifact. |
| `entryType` | Form entry type. |
| `dataTypeInForm` | Authored datatype in the form artifact. |
| `answerListIdOverride` | Optional answer-list override. May be empty. |
| `childTerm` | Compact child term summary. |
| `_links` | Links to child term and answer-list override when present. |

### Answer lists

| Method | Route | Purpose |
| --- | --- | --- |
| GET | `/api/v1/answer-lists/search` | Search answer lists by id, name, or OID. |
| GET | `/api/v1/answer-lists/{answerListId}` | Get answer-list detail. |
| GET | `/api/v1/answer-lists/{answerListId}/answers` | List coded answer choices in sequence. |
| GET | `/api/v1/answer-lists/{answerListId}/terms` | List terms linked to an answer list. |

Answer-list answer rows are ordered by `sequenceNumber` and expose local code fields plus external code fields when available in the imported release.

### Parts

| Method | Route | Purpose |
| --- | --- | --- |
| GET | `/api/v1/parts/search` | Search parts by part number, name, display name, or type. |
| GET | `/api/v1/parts/{partNumber}` | Get part detail. |
| GET | `/api/v1/parts/{partNumber}/terms` | List terms linked to a part. |

Part term lists support the shared term-list parameters. They also support:

| Parameter | Meaning |
| --- | --- |
| `linkSet` | Optional part link-set filter, for example primary or supplementary. |

### Groups

| Method | Route | Purpose |
| --- | --- | --- |
| GET | `/api/v1/groups/search` | Search LOINC groups by id, name, archetype, or parent group. |
| GET | `/api/v1/groups/{groupId}` | Get group detail. |
| GET | `/api/v1/groups/{groupId}/terms` | List terms linked to a group. |

Group term lists support the shared status, usage, rank, sort, and pagination parameters.

### Source organizations and copyright

| Method | Route | Purpose |
| --- | --- | --- |
| GET | `/api/v1/source-organizations` | List imported source organizations. |
| GET | `/api/v1/source-organizations/{id}` | Get source organization detail. |

Use `GET /api/v1/terms/{loincNum}/copyright` for term-level copyright state. If the imported typed schema cannot resolve term-level source organizations, the endpoint returns an explicit empty or unknown state instead of raw JSON.

### Accessories

| Method | Route | Purpose |
| --- | --- | --- |
| GET | `/api/v1/accessories` | Browse lightweight imported accessory records across kinds. |

Supported query parameters:

| Parameter | Meaning |
| --- | --- |
| `kind` | Optional accessory kind filter. |
| `q` | Text query over accessory titles, codes, subtitles, or linked terms. |
| `limit` | Maximum rows to return. Default `50`. |
| `offset` | Result offset. |

This route is useful for generic browse screens. For structured workflows, prefer the focused answer-list, panel, part, group, hierarchy, and relationship endpoints.

### Official LOINC Search API proxy

| Method | Route | Purpose |
| --- | --- | --- |
| GET | `/api/v1/official/credentials/status` | Check whether encrypted official API credentials are saved and usable. |
| DELETE | `/api/v1/official/credentials` | Delete saved official API credentials from the local KV store. |
| POST | `/api/v1/official/search` | Query the official Regenstrief LOINC Search API through the local server. |

The local proxy supports the official Search API scopes `loincs`, `answerlists`, `parts`, and `groups`. It forwards only these official search parameters:

| Parameter | Meaning |
| --- | --- |
| `scope` | One of `loincs`, `answerlists`, `parts`, or `groups`. |
| `query` | Official LOINC Search query string. |
| `rows` | Number of upstream rows requested. |
| `offset` | Upstream result offset. |
| `sortorder` | Official API sort order string. |
| `language` | Official API language value. |
| `includefiltercounts` | Whether to ask the official API for filter counts. |

The local route is `POST` so usernames and passwords never appear in URLs. Use direct credentials for one request:

```bash
curl -X POST 'http://localhost:9005/api/v1/official/search' \
  -H 'content-type: application/json' \
  -d '{"scope":"loincs","query":"Component:glucose System:blood","rows":10,"username":"LOINC_USERNAME","password":"LOINC_PASSWORD"}'
```

To save credentials locally, include `remember=true` with direct credentials. Later searches can use `useSavedCredentials=true`:

```bash
curl -X POST 'http://localhost:9005/api/v1/official/search' \
  -H 'content-type: application/json' \
  -d '{"scope":"parts","query":"Part:glucose","username":"LOINC_USERNAME","password":"LOINC_PASSWORD","remember":true}'

curl -X POST 'http://localhost:9005/api/v1/official/search' \
  -H 'content-type: application/json' \
  -d '{"scope":"parts","query":"Part:glucose","useSavedCredentials":true}'
```

Official API configuration:

| Environment key | Default | Meaning |
| --- | --- | --- |
| `LOINC_OFFICIAL_API_BASE_URL` | `https://loinc.regenstrief.org/searchapi` | Upstream official Search API base URL. |
| `LOINC_APP_KEY_PATH` | `<data dir>/loinc-browser-app.key` | Random 32-byte app key generated on first run. |
| `LOINC_KV_PATH` | `<data dir>/loinc-browser-kv.json` | File-backed JSON KV store for encrypted settings. |
| `LOINC_OFFICIAL_DISABLED` | `false` | `true` (or `--no-official`) makes official search and credential delete return 403. |
| `LOINC_OFFICIAL_PASSPHRASE` | empty | When set, official search and credential delete require it as the `X-Loinc-Passphrase` header (401 otherwise). |
| `LOINC_OFFICIAL_USERNAME` / `LOINC_OFFICIAL_PASSWORD` | empty | Environment credentials, used ahead of the vault when `useSavedCredentials` is true. Status reports `source: "env"`. |

`GET /api/v1/official/credentials/status` stays open and reports `disabled` and `passphraseRequired` so clients know what to send.

The app loads `.env` and then `loinc.env` when either file exists. Keep `loinc.env` local for test credentials.

Saved credentials are encrypted with AES-256-GCM using the app key and a fresh nonce per save. This protects against casual inspection of `loinc-browser-kv.json`, but anyone with both `loinc-browser-app.key` and `loinc-browser-kv.json` can decrypt saved credentials. Delete saved credentials with `DELETE /api/v1/official/credentials`; delete both local files to reset the key and KV state.

The official upstream response shape is intentionally wrapped as a schema-tolerant envelope:

```json
{
  "scope": "loincs",
  "params": {
    "query": "Component:glucose"
  },
  "upstreamStatus": 200,
  "payload": {},
  "local": {
    "available": true,
    "loincNums": ["2000-1", "9999-9"],
    "matched": 1,
    "missing": 1,
    "matches": {
      "2000-1": {
        "loincNum": "2000-1",
        "found": true,
        "localUrl": "/api/v1/terms/2000-1",
        "term": {
          "loincNum": "2000-1",
          "longCommonName": "Cholesterol [Mass/volume] in Serum",
          "status": "ACTIVE"
        }
      },
      "9999-9": {
        "loincNum": "9999-9",
        "found": false
      }
    }
  }
}
```

`local` is derived by extracting LOINC-looking codes from the official payload and checking them against the local SQLite database. If the local database is not loaded, `local.available=false` and the upstream payload is still returned.

Use the official LOINC search syntax pages for the `query` value: [Search API](https://loinc.org/kb/api/search-api/), [Basic Search Syntax](https://loinc.org/kb/search/basic/), [Advanced Search Syntax](https://loinc.org/kb/search/advanced-search-syntax/), [Part Search](https://loinc.org/kb/search/part-search/), and [Answer List Search](https://loinc.org/kb/search/answer-list-search/).

The browser's Official API mode exposes a query builder for all documented official search syntax categories: free text, fielded search, required `+` clauses, excluded `-` clauses, quoted phrases, wildcards, fuzzy terms, proximity, inclusive ranges, and exclusive ranges. The field selector includes the documented advanced LOINC fields, part-search fields, and answer-list fields; the raw query box remains editable for expert syntax.

### Local FHIR + LOINC Search API clones

| Base path | Purpose |
| --- | --- |
| `/fhir/...` | Local, wire-compatible clone of `https://fhir.loinc.org` (FHIR R4: CodeSystem, ValueSet, ConceptMap, Questionnaire). |
| `/searchapi/{scope}` | Local, wire-compatible clone of `https://loinc.regenstrief.org/searchapi/{scope}`. |

Existing clients built against either official service only need to change their base URL;
both are served entirely from the local database, with no network calls. See
[`LOCAL_APIS.md`](LOCAL_APIS.md) for the full route list, curl examples, transports (TCP, Unix
domain socket, UDP), and documented divergences from the official servers.

### Local Advanced Search API

| Method | Route | Purpose |
| --- | --- | --- |
| GET | `/api/v1/local-search/status` | Check whether the generated local advanced-search index is missing, ready, or unavailable. |
| POST | `/api/v1/local-search/rebuild` | Manually rebuild the generated local advanced-search index from SQLite. |
| POST | `/api/v1/local-search/query` | Search the generated local advanced-search index and hydrate results from SQLite. |

Local advanced search uses the generated Bleve index documented in [`LOCAL_LUCENE_SEARCH.md`](LOCAL_LUCENE_SEARCH.md). The index path defaults to `./data/loinc-search.bleve/` and can be overridden with `LOINC_SEARCH_INDEX_PATH`.

The index lifecycle is manual: check status, rebuild after ingest or re-ingest, then query:

```bash
curl 'http://localhost:9005/api/v1/local-search/status'

curl -X POST 'http://localhost:9005/api/v1/local-search/rebuild'

curl -X POST 'http://localhost:9005/api/v1/local-search/query' \
  -H 'content-type: application/json' \
  -d '{"scope":"loincs","query":"Component:morphine AND System:urine","limit":25,"offset":0}'
```

Supported local scopes are `loincs`, `answerlists`, `parts`, and `groups`.

Supported query syntax includes:

| Syntax | Example |
| --- | --- |
| plain terms and implicit `AND` | `morphine cutoff` |
| quoted phrases | `"virus A"` |
| explicit boolean operators | `morphine AND cutoff`, `influenza OR parainfluenza`, `influenza NOT equine` |
| required and excluded terms | `+morphine -equine` |
| fielded clauses | `Component:morphine`, `System:urine`, `Class:DRUG\\/TOX` |
| wildcards | `LOINC:80619-?`, `AnswerCode:LA*` |
| parentheses grouping | `(morphine OR codeine) AND System:Urine` |
| field grouping | `Component:(morphine OR codeine)` |
| fuzzy search | `morfine~` |
| proximity syntax | `"morphine cutoff"~1` |
| inclusive ranges | `Rank:[1 TO 100]` |
| exclusive ranges | `Rank:{1 TO 100}` |
| escaped special characters | `Class:DRUG\\/TOX` |

Unsupported or planned fields are returned as warnings in the local-search response.

### FHIR upstream (SNOMED CT and other code systems)

`/fhir` `$expand`, `$validate-code` and `$lookup` requests that name a code system other than LOINC
can be forwarded to another FHIR terminology server, such as Snowstorm. A client like CARE then needs
only this server's URL. The default is `LOINC_FHIR_UPSTREAM_URL` (or `--fhir-upstream`); a value saved
on the setup screen or through this API overrides it and applies at once.

| Method | Path | Purpose |
| --- | --- | --- |
| GET | `/api/v1/fhir-upstream` | Active `url`, `enabled`, `source` (`saved`, `env` or `none`), `envUrl`, `editable`. |
| PUT | `/api/v1/fhir-upstream` | `{"url": "..."}` saves (`""` turns forwarding off); `{"reset": true}` returns to the env value. Guarded by `LOINC_OFFICIAL_PASSPHRASE` when set. |
| POST | `/api/v1/fhir-upstream/test` | `{"url": "..."}` (or `{}` for the active one): software, FHIR version, latency, and whether SNOMED CT answers. Same guard. |

### Agentic search

An in-app chat that lets a configured OpenAI-compatible LLM (LM Studio, Ollama, vLLM, or a
hosted API) call the existing read-only LOINC MCP tools to suggest codes. The model never
invents a code shown to the user: every LOINC number in its final answer is checked against the
tool results from that run and re-verified with `Store.Term` before it reaches the client
(see [`AGENT_CHAT_PLAN.md`](AGENT_CHAT_PLAN.md) for the full design; this is the trimmed phase
A2 of it).

| Method | Route | Purpose |
| --- | --- | --- |
| GET | `/api/v1/agent/settings` | Effective endpoint settings (env, overridden by any saved value). Never returns the API key, only `apiKeySet`. |
| PUT | `/api/v1/agent/settings` | Save `baseUrl`, `model`, `thinking`, and/or `apiKey`/`clearApiKey`. Guarded by `LOINC_OFFICIAL_PASSPHRASE` when set. |
| GET | `/api/v1/agent/models` | List chat-capable model ids from `GET {baseUrl}/models` (or `?baseUrl=` to probe another endpoint first). |
| POST | `/api/v1/agent/test` | One short chat completion with a trivial tool call, to check the endpoint works and supports tools. |
| POST | `/api/v1/agent/chat` | Stream one agent turn as `text/event-stream`. |

`LOINC_AGENT_DISABLED=true` makes every agent route return 403. `LOINC_AGENT_LLM_LOCAL_ONLY`
(default `true`) refuses a base URL that doesn't resolve to loopback or a private address and
blocks link-local/cloud-metadata addresses (e.g. `169.254.169.254`) even at connect time; set it
to `false` to allow a hosted endpoint (whose provider then receives the chat text and, for tool
calls, LOINC term text — never LOINC's own licensed data files, and no upload/CSV content). Every
agent route refuses a cross-origin request (checked against `Origin`, when sent). The saved/env
API key is only ever sent to the saved base URL; an ad-hoc `?baseUrl=` probe on
`GET /api/v1/agent/models` gets no key.

```bash
curl -X PUT 'http://localhost:9005/api/v1/agent/settings' \
  -H 'content-type: application/json' \
  -d '{"baseUrl":"http://127.0.0.1:1234/v1","model":"qwen3-8b","thinking":false}'

curl 'http://localhost:9005/api/v1/agent/models'

curl -X POST 'http://localhost:9005/api/v1/agent/test'

curl -N -X POST 'http://localhost:9005/api/v1/agent/chat' \
  -H 'content-type: application/json' \
  -d '{"messages":[{"role":"user","content":"serum sodium in mmol/L"}],"thinking":false}'
```

The chat stream's `data:` payloads are the flat event body — `{"text":"..."}`,
`{"id":"...","name":"...","args":"..."}`, `{"codes":[{"loincNum":"2951-2","longCommonName":"...","status":"ACTIVE"}]}`,
`{"rounds":3,"model":"qwen3-8b","elapsedMs":4210}` — framed as
`event: <type>\ndata: <json>\n\n`, one event type per line: `thinking`, `text`, `tool-start`,
`tool-end`, `codes` (once, at the end), `unverified` (only if the model mentioned a code that
never showed up in a tool result), `done`, `error`.

## EMR form-builder workflows

### 1. Find a term for a field

```bash
curl 'http://localhost:9005/api/v1/terms/search?q=glucose&usageType=observation&rankMode=observation&sort=relevance&limit=25'
```

Recommended UI behavior:

- Display `longCommonName`, `status`, `orderObs`, `usageTypes`, and rank values.
- Default to all non-deprecated terms.
- Let users explicitly browse deprecated terms with `status=DEPRECATED`, or include every status with `status=*`.
- Show the `notice` when a response is `relaxed`, so users know some words were dropped.
- Use `_links.self` for detail and `_links.relationships` for follow-up exploration.

### 2. Browse commonly used terms

```bash
curl 'http://localhost:9005/api/v1/terms/top?rankMode=observation&usageType=observation&rankedOnly=true&limit=25'
curl 'http://localhost:9005/api/v1/terms/top?rankMode=order&usageType=order&rankedOnly=true&limit=25'
```

Use observation rank for result-entry fields and order rank for order-entry fields.

### 3. Check whether a term is suitable

```bash
curl 'http://localhost:9005/api/v1/terms/1234-5/fit'
```

Use this before adding a term to a form field. It gives a compact status and relationship summary without loading all relationships.

### 4. Traverse the hierarchy

```bash
curl 'http://localhost:9005/api/v1/hierarchy/roots'
curl 'http://localhost:9005/api/v1/hierarchy/nodes/6729/children'
curl 'http://localhost:9005/api/v1/hierarchy/nodes/6729/terms?sort=usage&limit=25'
```

Use `nodeId` for UI state. Do not use hierarchy `code` as a tree key because the same code can occur under multiple paths.

### 5. Inspect relationships for a candidate term

```bash
curl 'http://localhost:9005/api/v1/terms/1234-5/relationships'
```

Relationship groups:

| Group | Meaning |
| --- | --- |
| `mapTo` | Outgoing replacement mappings for a term. |
| `mappedFrom` | Deprecated or alternate terms that map to this term. |
| `parts` | Linked semantic parts. |
| `answerLists` | Linked answer lists. |
| `panelMemberships` | Panels/forms containing the term. |
| `panelItems` | Items contained by the term when the term is a panel/form. |
| `groups` | Linked LOINC groups. |
| `hierarchy` | Hierarchy occurrences involving the term. |

### 6. Build a questionnaire or panel

```bash
curl 'http://localhost:9005/api/v1/panels/search?q=screening&limit=25'
curl 'http://localhost:9005/api/v1/panels/1234-5/items?limit=100'
```

Use `sequence` as the default sort for panel items. If an item has `answerListIdOverride`, follow its link or call the answer-list endpoint to load answer choices.

### 7. Load coded answer choices

```bash
curl 'http://localhost:9005/api/v1/terms/1234-5/answer-lists'
curl 'http://localhost:9005/api/v1/answer-lists/LL1234-5/answers?limit=100'
curl 'http://localhost:9005/api/v1/answer-lists/LL1234-5/terms?status=*&limit=25'
```

Use answer-list answer rows for coded choice controls. Use linked terms to find which LOINC terms use an answer list.

### 8. Explore parts and groups for alternatives

```bash
curl 'http://localhost:9005/api/v1/parts/search?q=glucose'
curl 'http://localhost:9005/api/v1/parts/LP12345-6/terms?linkSet=primary&sort=usage'
curl 'http://localhost:9005/api/v1/groups/search?q=chemistry'
curl 'http://localhost:9005/api/v1/groups/LG1234-5/terms?sort=usage'
```

Use parts to find terms sharing semantic axes. Use groups to find curated related term sets.

### 9. Check copyright and source metadata

```bash
curl 'http://localhost:9005/api/v1/terms/1234-5/copyright'
curl 'http://localhost:9005/api/v1/source-organizations'
curl 'http://localhost:9005/api/v1/source-organizations/1'
```

Use this before surfacing terms from externally copyrighted scales or source-controlled content.

## Efficient client pattern

For a form-builder UI, use this sequence:

1. Search or browse top terms with `/api/v1/terms/search` or `/api/v1/terms/top`.
2. Show compact `TermSummary` fields in the result list.
3. On selection, call `/api/v1/terms/{loincNum}` for full metadata.
4. Call `/api/v1/terms/{loincNum}/fit` for suitability flags.
5. Load relationships only when the user opens a relationship panel.
6. Use focused endpoints for answer lists, panels, hierarchy terms, part terms, and group terms.
7. Page every list route and follow `_links.next` when present.

This avoids N+1 relationship expansion and keeps default search fast.

## Errors and status codes

| Status | Meaning |
| --- | --- |
| `200` | Request succeeded. |
| `400` | Invalid input for routes that validate body or uploaded data. |
| `404` | Term, hierarchy node, answer list, part, group, or source organization was not found. |
| `503` | API server has no open store. |
| `500` | Unexpected database or server error. |

Error response shape:

```json
{
  "error": "message"
}
```

## Storage mapping for API users

| API area | Normalized tables used |
| --- | --- |
| Term search/detail | `loinc_terms`, `loinc_terms_fts` |
| Replacement mappings | `loinc_map_to` |
| Parts | `parts`, `loinc_part_links` |
| Answer lists | `answer_lists`, `answer_list_answers`, `loinc_answer_list_links` |
| Panels/forms | `panel_items` |
| Groups | `parent_groups`, `loinc_groups`, `group_loinc_terms` |
| Hierarchy | `hierarchy_concepts`, `hierarchy_occurrences`, `hierarchy_edges`, `hierarchy_closure`, `hierarchy_subtree_terms` |
| Source metadata | `source_organizations` |

See `ERD.md` for the database relationship diagram.
