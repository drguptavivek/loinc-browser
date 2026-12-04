# Typesense vs the current LOINC search: assessment (2026-12-04)

Throwaway evaluation. Nothing here changes the browser. Scripts: `scripts/typesense_eval/index.py` (indexer) and
`scripts/typesense_eval/bench.py` (benchmark; `--json FILE` writes every row). Licensed content (the LOINC DB,
the SNOMED synonym cache, the API key) stays out of the repo; the scripts keep them under `$TS_SCRATCH`
(default `/tmp/loinc-typesense-eval`).

## Outcome

**Not adopted.** The current search ranks better (top 3: 47/48 vs 40-43/48) and its typo handling is as good.
Typesense's one clear win was broad filters with no query text: 100-270 ms in Go against 3-9 ms. The same day, the
two SQLite fixes suggested in the Recommendation below closed that gap without a second engine:

- **Presorted order indexes** on `loinc_terms`, matching the usage order of results
  (`idx_loinc_usage_test_order`, `idx_loinc_usage_order_order`, created at store open, followed by
  `analyze loinc_terms`). A broad filter now reads terms in result order and stops after one page.
- **Cached filter-only counts** (no query text), which only change with the release.

| Filter, empty query (p50, `limit=25`) | Before | After |
|---|---|---|
| classType=lab | 280 ms | 0.6 ms |
| classType=clinical | 245 ms | 1.7 ms |
| panels=exclude | 222 ms | 0.5 ms |
| rankedOnly | 82 ms | 0.5 ms |
| universalLabOrders | 103 ms | 0.6 ms |
| radRegion=Chest | 132 ms | 14 ms |
| classType=survey | 234 ms | 36 ms |
| q=glucose & classType=lab | 13.5 ms | 13.4 ms |

The first use of each filter still pays the count once (about 80 ms). Per-query facet counts, the other thing
Typesense gave for free, are not built; add a `GROUP BY` over the match set if the UI needs them. The trial
container and volume were removed. The measurements below are from the trial and are unchanged.

## Setup

- **Current search**: the running browser at `127.0.0.1:9005`, `GET /api/v1/terms/search` and
  `/api/v1/panels/search`. It uses SQLite FTS5 word-prefix matching, `requestSynonyms`, a CLCI prior and name
  pinning, a COMMON_TEST_RANK prior, hides deprecated terms, relaxes words, and has a spelling fallback.
- **Typesense 30.2**: container `loinc-typesense` on `127.0.0.1:8108`, volume `loinc-typesense-data`. One document
  per LOINC term (109,325).
  - **Text fields**: long common name, short name, display name, consumer name, component, related names (split on
    `;`), CLCI general name, and the SNOMED CT synonyms of the COMPONENT part.
  - **SNOMED synonyms**: COMPONENT parts with an `equivalent` map in `PartRelatedCodeMapping.csv` cover 5,253
    concepts. English active synonyms come from the local Snowstorm (MAIN, International 20261101). Dropped: FSNs,
    `, NOS` forms, single letters, generic words, and the term's own names. "Hb - Haemoglobin" is split into "Hb"
    and "Haemoglobin". 19,375 terms got at least one synonym. Cache: `$TS_SCRATCH/snomed-synonyms.json`.
- **Facet/filter fields** (all `facet: true`), each derived the way the Go code or `web/src/lib/domains.ts`
  derives it:

| Field | Derivation |
|---|---|
| class, status, system, scale, property, time_aspect, method, order_obs | `loinc_terms` columns |
| classtype | `Loinc.csv` CLASSTYPE: 1 lab, 2 clinical, 3 attachment, 4 survey (Go `classTypeCodes`) |
| `domains` (string[], overlapping) | domains.ts presets. lab = classType lab. panels = parent in `panel_items` (Go `PanelOnly`, `/api/v1/panels/search`). radiology = class RAD. documents = the 5 DOC classes. forms = classType survey. vitals = 8 `*.ATOM` classes. history = H&P.HX, H&P.HX.LAB, H&P.SURG PROC, EYE.HX, EYE.HX.NEI. exam = H&P.PX, EYE.PX, EYE.PX.NEI. eye = 26 EYE.* classes + PANEL.EYE. clinical = classType clinical. "Conditions" is not a LOINC class; the broad clinical domain (CLASSTYPE 2) covers clinical observations, history and findings. |
| `eye_area` | Owner's grouping of the EYE.* classes: refraction, contact lenses & glasses, history, exam, imaging, electrophysiology, visual field, tonometry, panels, general |
| `specialty`, `obs_type`, `lab_subtype` (string[]) | Class lists read from the generated `web/src/lib/specialties.ts` (SPECIALTIES) and `obstypes.ts` (OBS_TYPES, LAB_SUBTYPES), not re-derived. A class in no list gets none. |
| is_panel | Parent in `panel_items` (Go `panels=only` / `panels=exclude`) |
| is_clci | Code is in the CLCI csv (Go `clci=true`) |
| `top_n` (string[]) | `ranked` (COMMON_TEST_RANK > 0, Go `rankedOnly`), `top200`, `top2000`, `top20000` |
| is_ulo | In `LoincUniversalLabOrdersValueSet` (Go `universalLabOrders`) |
| rad_modality, rad_subtype, rad_region, rad_focus, rad_laterality, rad_contrast (Rad.Timing), rad_view, rad_pharmaceutical (string[]) | RSNA playbook rows by PartTypeName (Go `RadiologyParams`; the pharmaceutical field is extra) |
| hierarchy_nodes / hierarchy_codes / hierarchy_branch (string[]) | Every ancestor occurrence from `hierarchy_subtree_terms` (the Go tree filter `hierarchyNodeId`), its LP code, and its depth-1 branch label |

- **Other index settings**: collection-wide `token_separators` are `. / - + , : ( ) [ ] ^`. Typos are allowed only
  on tokens of 5 or more characters (`min_len_1typo=5`, the same threshold as the Go spelling fallback).
  `infix: true` is set on long_common_name and component.

**Find-filter counts** (non-deprecated terms; printed by index.py):
- `specialty`: research 4062, cardiology 1844, eye 1306, obstetrics 876, pulmonary 846, pathology 818,
  neurology 630, vitals 628, admin 606, oncology 505, intake_output 473, emergency 336, gastro 320, dental 304,
  nutrition 244, devices 224, public_health 211, risk 207, surgery 203, meds_vaccines 181, rehab 90, urology 52,
  audiology 38.
- `obs_type`: lab 63695, assessments 12446, imaging 9006, documents 4775, investigations 2716, physiological 1280,
  history 975, exam 949.
- `lab_subtype`: biochemistry 20883, microbiology 16822, serology 8544, other_lab 7774, haematology 6102,
  molecular 2662, pathology 908.

### How the Go rules were mirrored

| Go rule (internal/loinc/search.go) | Typesense | Fidelity |
|---|---|---|
| A typed LOINC number finds that term, deprecated included | Client side: `filter_by=id:=<code>`, no status filter | exact |
| Deprecated hidden by default | `filter_by=status:!=DEPRECATED` | exact |
| Stop and generic words dropped (`DropStopWords`) | Client side, same word list | exact |
| Leading "S." and "with contrast" rewrites | Client side, same regexes | exact |
| CLCI name pinning (`PinCLCINameMatches`, Jaccard ≥ 0.75 on General Name) | Client-side match, then native `pinned_hits` | exact, with a workaround. **`pinned_hits` ignore `filter_by`**: "hemoglobin blood" filtered to radiology still pinned 718-7. With filters on, the bench checks pins with one extra filtered lookup, as Go does. The client-side match and this extra request are excluded from the Typesense latency figures. |
| bm25 column weights (`ftsColumnWeights`) | `query_by_weights` in the same order (component 6, long name 5, display 4, short 3, CLCI name 3, related names / SNOMED / consumer / system 2, property / scale / method / class 1) | approximate. Typesense does not compute bm25, and the definition field is not indexed. |
| Relevance = bm25 − popularity − CLCI 8 + DISCOURAGED 6 / TRIAL 4 + panel 5, all additive | The priors are precomputed as `prior` and `prior_panel` (the latter when `queryWantsPanel`). `sort_by=_text_match(buckets:5):desc, prior:desc, rank:asc` | **Not expressible.** Typesense cannot add a number to the text score. Text match is cut into 5 buckets of equal result count, and the prior only breaks ties inside a bucket. |
| `blood` demotes non-Bld systems | not ported | missing |
| `requestSynonyms` **replace** the shorthand | One-way synonym set (v30 `/synonym_sets`) for the plain-word entries | partial: the synonym is added, not replacing, so the shorthand still prefix-matches. Measured: `esr` puts ESR1 gene terms at rank 16 of 351, and `pcv` puts penciclovir at rank 34; the top results are right in both cases. `ncct`, `nect`, `cect` and `dc` are AND expressions and were not ported. |
| Word relaxation (drop the most frequent words, never specimen words, cap at 1000) | `drop_tokens_threshold=1` (only when nothing matches, right to left) | weak: no frequency ordering and no specimen protection |
| Spelling fallback (only when nothing matches or words get dropped) | Built-in typo tolerance, always on, for words of 5+ characters | different: typo matches are mixed into every query |
| Prefix on every word | `prefix=true` | Typesense applies prefix only to the last word |
| Class, classType, CLCI, rankedOnly, ULO, rad parts and hierarchy filters | The facet fields above | **exact** (counts below) |
| Case-insensitive rad part match (`collate nocase`) | Typesense `:=` on facets is case-sensitive | the client must send the playbook's spelling |
| Top-N buckets | `top_n` | Go has only `rankedOnly` (rank > 0), so `top2000` has no Go equivalent |
| `/api/facets` = whole-release counts (all statuses, no query, no filters, top 500 per field, cached) | `q=*`, no filter, `max_facet_values=500` | same. Typesense can also count over each query's filtered results; the browser cannot. |

**Tuning.** Only the bucket count was tuned, once, on ten queries outside the probe set (sodium, albumin,
calcium, uric acid, urea, lipid panel, alkaline phosphatase, triglycerides, prolactin, wbc count). Buckets 1-3
scored 10/10 in the top 3 there and 10-20 buckets scored 9/10. Five buckets also scored 10/10 and won on a single
query's rank (urea 3 → 1). Field weights were copied from Go, not tuned.

**Bucket sensitivity on the probe set**, measured after the fact and not used for tuning (top 3 / top 10 / MRR):

| Buckets | Top 3 | Top 10 | MRR |
|---|---|---|---|
| 1 | 41 | 43 | 0.803 |
| 2 | 43 | 43 | 0.816 |
| 3 | 43 | 43 | 0.812 |
| 5 (frozen) | 41 | 43 | 0.777 |
| 10 | 38 | 42 | 0.741 |

The best Typesense setting is still behind Go (47/48, MRR 0.844).

## Results: plain search (48 probes; a hit is any expected code; MRR uses the first expected code in the top 10)

| | Current (FTS5) | Typesense |
|---|---|---|
| Top-3 hits | **47/48** | 40-41/48 |
| Top-10 hits | **47/48** | 42-43/48 |
| MRR@10 | **0.844** | 0.756-0.777 |
| Ranking probes (29): top 3 / MRR | **29 / 0.862** | 25 / 0.746 |
| Picker probes (8): top 3 / MRR | 8 / 0.812 | 7 / **0.875** |
| Typo probes (8): top 3 / MRR | **8 / 1.000** | 7 / 0.893 |
| Middle-of-word probes (3): top 3 / MRR | 2 / 0.333 | 2 / 0.500. `globin` is found only with `infix=always`. |
| Latency, first pass p50 / p95 (ms) | 4.4 / 72.8 | **2.7 / 10.6** |
| Latency, warm p50 / p95 (ms, 5 repeats) | 3.5-3.6 / 66-72 | **1.8-1.9 / 5.2-6.0** |
| Index build | existing SQLite (2.2 GB; FTS built at ingest) | 3.8 s to build docs (SQLite + CSVs + cached SNOMED) + 7.5 s import |
| Memory | Go server RSS ≈ 70 MB plus the OS page cache | 565-716 MiB container (all fields, infix on 2) |
| Disk | (same DB) | 1.0 GB volume after 6 drop-and-recreate cycles: 183 MB `db`, 827 MB `state` (raft log and snapshots). A single build of an earlier, smaller schema took 311 MB. |
| Restart | instant | about 30 s until all documents are loaded. Once, after 6 drop-and-recreate cycles (the log showed segment replay), `/health` said ok while `num_documents` was still rising, and searches returned wrong rankings until loading finished. |

The current engine's p95 comes from relaxed and spelling-fallback queries, which run several extra FTS queries.
All latencies were measured from one Python client on keep-alive connections, wall clock. Typesense times exclude
the client-side Go-rule code. Typesense's numbers are a range because `vitamin d` flips between rank 1 and
not-found across reindexes: its candidates tie on text bucket and the ordering of ties isn't stable. Two runs on
the same schema, with a reindex between them, were identical. Runs on other schemas (more facet fields) scored
40/48.

**Variant `infix=always`:** top 3 37/48, top 10 43/48, MRR 0.730. `globin` reaches hemoglobin, but glucose fasting,
ldl cholesterol calculated, dengue igm and phq-8 fall out of the top 3. A trial with `piratory` in vitals:
`fallback` returned 3 "respiratory" terms but missed 9279-1 Respiratory rate; `always` found it.

### Disagreements, plain search (rank of the first expected code; 0 = not in the top 10)

| Probe | Current | Typesense | Why |
|---|---|---|---|
| blood group | 2 | 0 | Likely cause: the `blood → serum, plasma` synonym broadens the match set (961 hits), and the blood-system demotion isn't ported. Meningococcal serogroup terms come first. |
| eGFR / egfr | 2 | **1** | Typesense ranks CKD-EPI first |
| potassium serum, serum potasium | **1** | 7 | HEDIS "Serum Potassium" value sets match the component field exactly and fill the top text bucket. Their −11 prior can't cross a bucket. |
| tc dc esr | **1** | 0 | `dc` (an AND expression) isn't ported. Cholesterol ratio terms win, likely through "tc" (total cholesterol) in their related names. |
| protein s | **1** | 2 | bucket tie-break |
| ncct neck | **1** | 0 | `ncct` (an AND expression) isn't ported |
| body weight, phq-8 | 2 | **1** | exact short names win; the hyphen separator helps phq-8 |
| visual acuity (unfiltered) | **1** | 0 | ranked Snellen terms outrank the unranked panel and study terms the probe expects |
| vitamin d | 2 | **1** | |

## Results: facets and filters

**Filter derivation is exact.** With an empty query, every one of the 17 Go-comparable filters returns the same
count in both engines:

| Filter | Count (both) | Go p50 ms (empty q / "glucose") | Typesense p50 ms (empty q / "glucose"), with 9 facet fields |
|---|---|---|---|
| domain lab | 63,702 | 269.7 / 13.9 | 5.7 / 5.7 |
| domain panels | 4,996 | 22.8 / 19.3 | 4.6 / 3.0 |
| domain radiology | 7,114 | 11.4 / 15.9 | 4.5 / 3.9 |
| domain documents | 4,222 | 8.2 / 6.9 | 4.6 / 2.6 |
| domain forms | 12,446 | 227.8 / 18.0 | 4.9 / 3.1 |
| domain vitals | 102 | 0.5 / 15.7 | 3.0 / 2.7 |
| domain history | 975 | 2.2 / 7.4 | 3.8 / 2.4 |
| domain exam | 622 | 1.2 / 15.9 | 2.7 / 2.8 |
| domain eye | 1,306 | 2.7 / 16.0 | 3.1 / 2.8 |
| domain clinical | 27,674 | 237.0 / 10.0 | 7.2 / 3.1 |
| clci | 1,473 | 8.3 / 8.4 | 3.7 / 2.9 |
| rankedOnly / top_n:=ranked | 19,978 | 87.9 / 8.5 | 6.8 / 5.4 |
| universalLabOrders | 1,519 | 98.8 / 7.5 | 3.2 / 2.6 |
| radRegion=Chest | 1,118 | 126.1 / 15.9 | 3.5 / 3.4 |
| radModality=CT & radContrast=W | 318 | 125.2 / 18.8 | 3.4 / 2.9 |
| hierarchy node 41154 (Potassium) | 63 | 0.3 / 15.1 | 3.3 / 3.3 |
| hierarchy node 65051 (Hemoglobin) | 66 | 0.4 / 14.9 | 2.6 / 2.6 |
| hierarchy node 21880 (Chemistry non-challenge) | 10,106 | 41.3 / 7.9 | 5.8 / 4.3 |
| hierarchy by LP code (`hierarchy_codes:=`) | LP15098-4: 63 = node 63. LP7786-9: 10,106 = node 10,106. **LP14449-0: 71 vs node 66** | | |
| top2000 (no Go filter) | 1,996 (Typesense only) | – | 4.6 / 2.8 |

**Find filter axes** (obstypes.ts / specialties.ts; Go: `class=…` with the same classes, and `panels=only|exclude`).
Empty-query counts are identical for all 18:

| Filter | Count (both) | Go p50 ms (empty q / "glucose") | Typesense p50 ms (empty q / "glucose") |
|---|---|---|---|
| obs_type history | 975 | 2.1 / 6.5 | 3.5 / 2.2 |
| obs_type exam | 949 | 1.8 / 13.2 | 2.9 / 2.7 |
| obs_type imaging | 9,006 | 18.9 / 14.8 | 5.0 / 3.8 |
| obs_type physiological | 1,280 | 4.4 / 15.0 | 4.2 / 2.9 |
| obs_type investigations | 2,716 | 6.9 / 15.0 | 4.1 / 2.6 |
| obs_type lab | 63,695 | 203.7 / 10.2 | 6.8 / 5.7 |
| obs_type assessments | 12,446 | 29.3 / 16.1 | 4.8 / 3.0 |
| obs_type documents | 4,775 | 10.4 / 6.7 | 4.7 / 2.8 |
| lab_subtype biochemistry | 20,883 | 52.5 / 7.5 | 6.7 / 5.1 |
| lab_subtype haematology | 6,102 | 17.4 / 6.6 | 5.2 / 2.4 |
| lab_subtype microbiology | 16,822 | 46.1 / 6.5 | 6.1 / 3.7 |
| lab_subtype serology | 8,544 | 20.7 / 14.0 | 5.6 / 3.5 |
| lab_subtype molecular | 2,662 | 7.3 / 6.9 | 4.2 / 2.3 |
| lab_subtype pathology | 908 | 1.9 / 15.0 | 2.9 / 2.5 |
| lab_subtype other_lab | 7,774 | 17.1 / 9.2 | 5.4 / 4.1 |
| is_panel true (panels=only) | 4,996 | 21.1 / 17.2 | 4.4 / 3.5 |
| is_panel false (panels=exclude) | 99,338 | 220.8 / 11.0 | 7.3 / 4.6 |
| lab + haematology + not panel | 5,895 | 23.5 / 7.3 | 9.2 / 7.6 |

The Typesense column includes 12 facet fields computed with each search (obs_type, lab_subtype, is_panel,
specialty, domains, class, system, top_n, is_clci, is_ulo, rad_region, hierarchy_branch). The Go column is the search alone.

With the text query "glucose", the counts differ by 0-10 (for example, lab 994 vs 1,020; panels 37 vs 47). The cause
is matching, not filters: Go prefix-matches every word and also searches the definition, system and class columns.
For radiology, Typesense found 8 and Go 0: Typesense's fuzzy match picked up "glucoheptonate" nuclear-medicine
studies.

**Hierarchy by code is not the same filter as hierarchy by node.** An LP code can sit at several places in the tree
(Hemoglobin LP14449-0 has more than one occurrence), so filtering on the code is broader than Go's node filter. To
reproduce the tree filter, use `hierarchy_nodes`. Exact filters on values containing `-` work, as the LP-code
filters show.

**Older measurements** (class=CHEM & system=Ser/Plas, classType, clci, status, with the query set): Go p50 7-13 ms,
p95 11-22 ms; Typesense p50 2.6-4.5 ms, p95 3.2-7.4 ms.

**Facet latency:**
- The browser's `/api/facets` takes 0.5 ms, but it is cached and global (no query, no filters).
- Typesense search plus 10 facet fields: p50 3.3 ms, p95 3.7 ms.
- Typesense whole-release, 10 fields, top 500: p50 9.6 ms.

**Facet-count agreement.** With the same semantics as `/api/facets` (q=\*, all statuses, top 500):

| Field | Agree |
|---|---|
| class | 435/435 |
| status | 4/4 |
| order_obs | 4/4 |
| property | 230/230 (Go also has `-`, 5,667 terms) |
| scale | 9/9 (Go also has `-`, 7,465, and `*`, 1) |
| system | 491/500 (ties at count 10 cut at the limit, plus `*` and `-`) |
| time_aspect, method | The running build's `/api/facets` returned `null`; not comparable (the Go source is being edited concurrently) |

**Gotcha:** Typesense drops the facet values `-` and `*`, which are made only of symbols. Typesense probably strips
symbols during indexing (`*` is not one of the token separators). An adopter would need a sentinel value such as
`(none)`.

Per query, Typesense facet counts (top 3 values per field, over each query's results) match the browser's
filtered `total` in 0-2 of 3 values per field for glucose, hemoglobin, creatinine and cholesterol. They usually
differ by 1-5%; the outlier is cholesterol, system `^Patient` (11 vs 25). The cause is the same matching
difference.

### Typo and middle-of-word probes under filters (rank / result count / p50 ms)

| Kind | Query, filter → expected | Current | Typesense |
|---|---|---|---|
| typo + domain | hemoglobn, lab → 718-7 | **1** / 500 / 19.9 (corrected) | **1** / 466 / 4.3 |
| typo + domain | potasium, lab → 2823-3 | **1** / 137 / 16.1 (corrected) | **1** / 139 / 4.6 |
| typo + CLCI | creatinin, clci → 2160-0 | **1** / 28 / 11.7 | **1** / 28 / 2.6 |
| typo + top N | cholestrol; Go rankedOnly, Typesense top2000 → 2093-3 | **1** / 88 / 14.2 | 5 / 20 / 3.5 (different filters) |
| typo + radiology | ct chst, RAD + region Chest → 24627-2, 24628-0, 29252-4 | 0 / 1 / 3.9 | 0 / 1 / 3.1 ("chst" is under 5 characters, so neither engine corrects it) |
| typo + radiology | ct abdomn, RAD + region Abdomen → 41806-1, 79103-8 | **1** / 252 / 109.3 | 5 / 250 / 6.0 |
| infix + domain | globin, lab → 718-7 | 0 / 36 / 2.4 | 0 / 32 / 3.6 (`always`: found) |
| infix + CLCI | vitamin d, clci → 1989-3, 62292-8 | 2 / 2 / 4.9 | **1** / 6 / 13.9 |
| infix + domain | hydroxyvitamin, lab → 1989-3, 62292-8 | **1** / 28 / 2.5 | **1** / 28 / 3.1 |
| typo + hierarchy | potasium, node 41154 → 2823-3 | **1** / 63 / 15.1 | **1** / 63 / 3.6 |
| typo + history | smoking histry, history → 72166-2, 11367-0, 81229-7 | **1** / 12 / 44.9 | 7 / 11 / 4.6 |
| eye | visual acuity, eye → Snellen/best-corrected VA, VA panel/study | 10 / **68** / 2.8 | **1** / **68** / 3.0 |
| typo + vitals | blood pressur, vitals → 8480-6, 8462-4 | **1** / 20 / 10.2 | **1** / 20 / 4.9 |
| infix + vitals | piratory, vitals → 9279-1 | 0 / 0 / 10.0 | 0 / 3 / 5.6 (`always`: found) |
| specialty | ejection fraction, cardiology → 18043-0, 10230-1, 8806-2 | **1** / 62 / 4.1 | **1** / 61 / 2.8 |
| specialty | apgar, obstetrics → 9274-2, 9272-6, 9271-8 | **1** / 22 / 2.2 | **1** / 22 / 2.6 |

Notes on the table:
- The facet counts each Typesense probe returned (class, system, domains, eye_area, specialty) are in the
  `filtered_probes` rows of `bench.py --json` output.
- The Go side of the specialty probes uses the same classes as `class=…`, because Go has no specialty filter.
- 85354-9 (BP panel) is in class PANEL.VITALS, which is outside the vitals domain, so it was not an expected code.
- "visual acuity" in eye returns `eye_area` refraction 47, contact lenses & glasses 18, general 2, panels 1, and
  `domains` eye 68, clinical 68, panels 1. Go's eye domain also totals 68.
- **Typo and correct spellings facet identically** in Typesense: hemoglobn/hemoglobin in lab (466/466), potasium/
  potassium (139/139), cholestrol/cholesterol (197/197). The Go totals also match each other (500/500, 137/137,
  216/216).

## What Typesense did better or worse

- **Relevance: worse** for lab mapping: 25/29 vs 29/29 in the top 3, and no bucket setting reached Go overall. The Go ranker adds priors to bm25, and
  Typesense can only sort after bucketing, which can't be configured away. It is slightly better for picker
  queries.
- **Typos: about the same** (both 8/8 in the top 10). Go ranks better (MRR 1.0, and 1 vs 5-7 on
  cholestrol/abdomn/histry under filters) because it corrects the whole query, while Typesense mixes typo matches
  into a lower-ranked bucket.
- **Middle-of-word: no default win.** `fallback` rarely fires, and `always` costs relevance. It would work as an
  explicit "contains" mode.
- **Synonyms:** they can't replace a word or express AND. SNOMED synonyms are a real addition, but they could as
  easily go into the FTS related-names column.
- **Facets and filters: clearly better.** Filter derivation matches Go exactly. Filtered and faceted searches take
  2.5-7 ms, against Go's 100-270 ms for broad filters with an empty query (lab, clinical, forms, rad parts, ULO,
  rankedOnly). Typesense also returns per-query facet counts (domains, specialty, eye_area, hierarchy branch) in the
  same call; the browser has nothing like that today.
- **Plain-search latency: better** (warm p50 2.0 vs 3.5 ms, p95 5.8 vs 72 ms), but both are far below what a
  user notices.
- **Ops cost: higher.**
  - An extra service with about 0.6-0.7 GB of RAM and a volume that grows with rebuilds (1 GB after 8).
  - An API key to manage.
  - About 30 s to reload on restart, with partial results possible during that window.
  - A reindex on every LOINC, CLCI or SNOMED release (about 11 s).
  - The Go-only rules (pinning, rewrites, exact-code lookup, pins under filters) would live on in Go in front of
    Typesense, so ranking logic would be split across two systems.

## Recommendation

**Stay with the current search for ranking, and improve it.** Typesense is not worth adopting as the main engine:
its relevance on the mapping probes is lower: MRR 0.76-0.78 frozen, and at best 0.82 with 2 buckets, against Go's 0.84, and it can't express the additive priors or the
replacing synonyms.

The one place it wins clearly is **facet counts and broad filters**, if the owner wants live per-query facets
(domains, specialty, eye area, hierarchy). Before adding a second engine for that, try SQLite first:
- precomputed `domains`, `specialty` and `top_n` columns with indexes;
- a `GROUP BY` over the FTS match set;
- caching the empty-query filtered counts, which are what take 100-270 ms in Go today.

If that can't reach about 20 ms, "Typesense for facets/browse only" is the fallback, with the Go search still
ranking results.

Worth porting into the current search from this evaluation:
1. SNOMED CT COMPONENT synonyms in the FTS related-names column.
2. A trigram side index for an explicit "contains" mode.
3. Splitting hyphenated tokens such as `phq-8`.
4. Checking why `/api/facets` returned `null` for timeAspects and methods on the running build.
5. The `specialty` and `eye_area` groupings as SQL columns.

## Rerun

The trial container was removed. To repeat the trial:

```bash
export TS_SCRATCH=/tmp/loinc-typesense-eval && mkdir -p "$TS_SCRATCH"
(umask 077; openssl rand -hex 24 > "$TS_SCRATCH/typesense.key")
docker run -d --name loinc-typesense -p 127.0.0.1:8108:8108 -v loinc-typesense-data:/data \
  typesense/typesense:30.2 --data-dir /data --api-key="$(cat "$TS_SCRATCH/typesense.key")"
# Search (key in $TS_SCRATCH/typesense.key)
curl -s -H "X-TYPESENSE-API-KEY: $(cat $TS_SCRATCH/typesense.key)" \
  'http://127.0.0.1:8108/collections/loinc/documents/search?q=visual%20acuity&query_by=component,long_common_name&filter_by=domains:=eye&facet_by=eye_area,specialty'
python3 -I scripts/typesense_eval/index.py                          # build the collection (about 11 s)
python3 -I scripts/typesense_eval/bench.py --json "$TS_SCRATCH/bench.json"   # needs :9005 running

# Stop / remove
docker stop loinc-typesense && docker rm loinc-typesense
docker volume rm loinc-typesense-data
```
