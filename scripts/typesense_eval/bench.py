#!/usr/bin/env python3
"""Throwaway: compare the LOINC browser's search (127.0.0.1:9005) with Typesense (127.0.0.1:8108).

python3 -I scripts/typesense_eval/bench.py [--json out.json]
Hit = any expected code in the top N; MRR uses the first expected code within the top 10 (0 if absent).
"""
import http.client, json, os, re, statistics, sys, time, urllib.parse

ROOT = os.path.abspath(os.path.join(os.path.dirname(__file__), "..", ".."))
# Key, SNOMED synonym cache and bench output live outside the repo.
SCRATCH = os.environ.get("TS_SCRATCH", "/tmp/loinc-typesense-eval")
KEY = open(os.environ.get("TS_KEY_FILE", f"{SCRATCH}/typesense.key")).read().strip()
REPS = 5

# Query config mirroring the Go search (internal/loinc/search.go): field weights follow ftsColumnWeights
# (loinc_num 10 is handled as an exact-code filter; definition 0.3 is not indexed), plus clci_name and
# snomed_synonyms at related_names weight. Text relevance first (bucketed), then the Go priors
# (popularity + CLCI - DISCOURAGED/TRIAL - panel, see index.py), then COMMON_TEST_RANK.
# Tuned once on non-probe queries (TUNE below): only the bucket count.
TS_PARAMS = {
    "query_by": "component,long_common_name,display_name,short_name,clci_name,related_names,snomed_synonyms,"
                "consumer_name,system,property,scale,method,class",
    "query_by_weights": "6,5,4,3,3,2,2,2,2,1,1,1,1",
    "infix": "fallback,fallback,off,off,off,off,off,off,off,off,off,off,off",
    "prefix": "true",
    "num_typos": "2", "min_len_1typo": "5", "min_len_2typo": "8",  # Go spelling fallback: minCorrectedWordLength 5
    "typo_tokens_threshold": "1", "drop_tokens_threshold": "1",    # Go relaxes only when nothing matches
    "prioritize_exact_match": "true",
    "include_fields": "id,long_common_name",
}
BUCKETS = int(os.environ.get("TS_BUCKETS", "5"))
STOP = set("""an as at by for from in into is of on per the to via with routine examination exam test tests level levels
estimation analysis study assay investigation report""".split())
PANEL_WORDS = {"panel", "pnl", "panels", "battery", "profile", "lft", "rft", "kft"}
TOKEN = re.compile(r"[A-Za-z0-9]+")


def drop_stop(tokens):
    kept = [t for t in tokens if t.lower() not in STOP]
    return kept or tokens


def load_clci():
    import csv
    with open(f"{ROOT}/data/common-lab-codes-for-india-20260629/common-lab-codes-for-india.csv", newline="",
              encoding="utf-8-sig") as f:
        return [(r["LOINC Code"].strip(), {w.lower() for w in drop_stop(TOKEN.findall(r["General Name"]))})
                for r in csv.DictReader(f)]


CLCI_NAMES = load_clci()


def clci_name_matches(q):  # Go clciNameMatches: Jaccard >= 0.75 on stop-word-free word sets
    qw = {w.lower() for w in drop_stop(TOKEN.findall(q))}
    if not qw:
        return []
    scored = [(len(qw & ws) / len(qw | ws), code) for code, ws in CLCI_NAMES if ws and len(qw & ws) / len(qw | ws) >= 0.75]
    out = []
    for _, code in sorted(scored, key=lambda x: -x[0]):
        if code not in out:
            out.append(code)
    return out


TUNE = {"sodium": "2951-2", "albumin": "1751-7", "calcium": "17861-6", "uric acid": "3084-1", "urea": "3091-6",
        "lipid panel": "24331-1", "alkaline phosphatase": "6768-6", "triglycerides": "2571-8",
        "prolactin": "2842-3", "wbc count": "6690-2"}
FACETS = "class,classtype,status,system,scale,property,time_aspect,method,order_obs,is_clci"


def go_probes():
    src = open(f"{ROOT}/internal/loinc/ranking_eval_test.go").read()
    body = src[src.index("probes := []struct"):src.index("for _, probe := range probes")]
    return [(q, re.findall(r'"([^"]+)"', codes))
            for q, codes in re.findall(r'\{"([^"]+)", \[\]string\{([^}]*)\}\}', body)]


PROBES = [("ranking", q, w) for q, w in go_probes()] + [
    ("picker", "hemoglobin", ["718-7"]), ("picker", "hb", ["718-7"]),
    ("picker", "hba1c", ["4548-4", "17856-6", "41995-2"]), ("picker", "spo2", ["59408-5"]),
    ("picker", "egfr", ["62238-1", "77147-7", "98979-8", "48642-3", "48643-1"]),
    ("picker", "body weight", ["29463-7", "3141-9"]), ("picker", "phq-8", ["94328-2"]),
    ("picker", "visual acuity", ["98497-1", "28631-0"]),
    ("typo", "hemoglobn", ["718-7"]), ("typo", "potasium", ["2823-3"]), ("typo", "cholestrol", ["2093-3"]),
    ("typo", "bilirubn total", ["1975-2"]), ("typo", "glucose fastng", ["1558-6"]),
    ("typo", "serum potasium", ["2823-3"]), ("typo", "creatinin", ["2160-0"]),
    ("typo", "thyroid stimulating hormon", ["3016-3"]),
    ("infix", "globin", ["718-7"]), ("infix", "vitamin d", ["1989-3", "62292-8"]),
    ("infix", "hydroxyvitamin", ["1989-3"]),
]
CLASSTYPE = {"urine": "lab"}  # as TestRankingAgainstMappingProbe


class Conn:
    def __init__(self, port, headers=None):
        self.c, self.h = http.client.HTTPConnection("127.0.0.1", port, timeout=30), headers or {}

    def get(self, path, params):
        t = time.perf_counter()
        self.c.request("GET", path + "?" + urllib.parse.urlencode(params), headers=self.h)
        r = self.c.getresponse()
        body = r.read()
        assert r.status == 200, (path, params, r.status, body[:300])
        return json.loads(body), (time.perf_counter() - t) * 1000


CUR = Conn(9005)
TSC = Conn(8108, {"X-TYPESENSE-API-KEY": KEY})


def ts_rewrite(q):  # Go Store.searchAsTyped rewrites + DropStopWords, ported client-side
    q = re.sub(r"(?i)^\s*s\.?\s+(\S)", r"\1", q)
    q = re.sub(r"(?i)\bwith\s+(iv\s+)?contrast\b", "w contrast", q)
    words = q.split()
    kept = [w for w in words if not (TOKEN.fullmatch(w) and w.lower() in STOP)]
    return " ".join(kept or words)


def ts_filter(extra=""):
    return " && ".join(f for f in ("status:!=DEPRECATED", extra) if f)


def search_current(q, limit=10, **extra):
    d, ms = CUR.get("/api/v1/terms/search", {"q": q, "limit": limit, **extra})
    return [r["loincNum"] for r in d["results"]], ms, d


def search_ts(q, limit=10, filter_by="", **extra):
    q = q.strip()
    if re.fullmatch(r"\d+-\d+", q):  # Go: a typed LOINC number finds that term, deprecated included
        p = {"q": "*", "filter_by": f"id:={q}", "per_page": limit, "include_fields": "id"}
    else:
        wants_panel = any(w.lower() in PANEL_WORDS for w in TOKEN.findall(q))
        p = {**TS_PARAMS, "q": ts_rewrite(q), "per_page": limit, "filter_by": ts_filter(filter_by),
             "sort_by": f"_text_match(buckets:{BUCKETS}):desc,{'prior_panel' if wants_panel else 'prior'}:desc,rank:asc"}
        pins = clci_name_matches(q)[:limit]  # Go PinCLCINameMatches
        if pins and filter_by:  # pinned_hits ignore filter_by; Go pins only terms that pass the filters
            d, _ = TSC.get("/collections/loinc/documents/search", {
                "q": "*", "per_page": len(pins), "include_fields": "id",
                "filter_by": ts_filter(f"id:[{','.join(pins)}] && ({filter_by})")})
            ok = {h["document"]["id"] for h in d["hits"]}
            pins = [c for c in pins if c in ok]
        if pins:
            p["pinned_hits"] = ",".join(f"{c}:{i + 1}" for i, c in enumerate(pins[:limit]))
        p.update(extra)
    d, ms = TSC.get("/collections/loinc/documents/search", p)
    return [h["document"]["id"] for h in d["hits"]], ms, d


def pct(xs, p):
    xs = sorted(xs)
    return xs[min(len(xs) - 1, int(round(p / 100 * (len(xs) - 1))))]


def run_probes():
    rows, lat = [], {"current": {"cold": [], "warm": []}, "typesense": {"cold": [], "warm": []}}
    for group, q, want in PROBES:
        row = {"group": group, "q": q, "want": want}
        for name, fn, kw in (("current", search_current, {"classType": CLASSTYPE[q]} if q in CLASSTYPE else {}),
                             ("typesense", search_ts, {"filter_by": f"classtype:={CLASSTYPE[q]}"} if q in CLASSTYPE else {})):
            codes, ms, _ = fn(q, **kw)
            lat[name]["cold"].append(ms)
            for _ in range(REPS):
                lat[name]["warm"].append(fn(q, **kw)[1])
            pos = next((i + 1 for i, c in enumerate(codes) if c in want), 0)
            row[name] = {"pos": pos, "top3": codes[:3]}
        rows.append(row)
    return rows, lat


def summarize(rows, lat, name, group=None):
    sel = [r for r in rows if group in (None, r["group"])]
    pos = [r[name]["pos"] for r in sel]
    return {"n": len(sel), "top3": sum(0 < p <= 3 for p in pos), "top10": sum(p > 0 for p in pos),
            "mrr": round(sum(1 / p for p in pos if p) / len(sel), 3),
            **({"cold_p50": round(pct(lat[name]["cold"], 50), 1), "cold_p95": round(pct(lat[name]["cold"], 95), 1),
                "warm_p50": round(pct(lat[name]["warm"], 50), 1), "warm_p95": round(pct(lat[name]["warm"], 95), 1)}
               if group is None else {})}


FILTERS = [  # (label, current params, typesense filter_by)
    ("class=CHEM & system=Ser/Plas", {"class": "CHEM", "system": "Ser/Plas"}, "class:=CHEM && system:=`Ser/Plas`"),
    ("classType=lab", {"classType": "lab"}, "classtype:=lab"),
    ("clci=true", {"clci": "true"}, "is_clci:=true"),
    ("status=ACTIVE", {"status": "ACTIVE"}, "status:=ACTIVE"),
]
FACET_QUERIES = ["glucose", "hemoglobin", "creatinine", "cholesterol"]


def timed(fn, n=REPS + 1):
    out = [fn() for _ in range(n)]
    return out[0], [o[1] for o in out[1:]]


def run_facets():
    res = {"filtered": [], "facet": [], "agreement": []}
    for label, cur_p, ts_f in FILTERS:
        lc, lt = [], []
        for q in FACET_QUERIES:
            lc += timed(lambda: search_current(q, **cur_p))[1]
            lt += timed(lambda: search_ts(q, filter_by=ts_f))[1]
        res["filtered"].append({"filter": label, "current_p50": round(pct(lc, 50), 1), "current_p95": round(pct(lc, 95), 1),
                                "ts_p50": round(pct(lt, 50), 1), "ts_p95": round(pct(lt, 95), 1)})
    # Facet latency. The browser's /api/facets is whole-release counts (no query, no filters, deprecated
    # included, top 500 values per field, cached after the first call); Typesense computes counts per search.
    lf = timed(lambda: CUR.get("/api/facets", {}), 20)[1]
    lt = []
    for q in FACET_QUERIES:
        lt += timed(lambda: search_ts(q, facet_by=FACETS, max_facet_values=50))[1]
    star_params = {"q": "*", "per_page": 0, "facet_by": FACETS, "max_facet_values": 500}
    star = timed(lambda: TSC.get("/collections/loinc/documents/search", star_params), 6)[1]
    res["facet"] = {"current_api_facets_p50": round(pct(lf, 50), 1), "current_api_facets_p95": round(pct(lf, 95), 1),
                    "ts_search_plus_facets_p50": round(pct(lt, 50), 1), "ts_search_plus_facets_p95": round(pct(lt, 95), 1),
                    "ts_star_all_facets_p50": round(pct(star, 50), 1), "ts_star_all_facets_p95": round(pct(star, 95), 1)}
    # Agreement 1, same semantics as /api/facets: q=*, no status filter, top 500 per field.
    glob, _ = CUR.get("/api/facets", {})
    tsd, _ = TSC.get("/collections/loinc/documents/search", star_params)
    tsf = {f["field_name"]: {c["value"]: c["count"] for c in f["counts"]} for f in tsd["facet_counts"]}
    pairs = {"classes": "class", "statuses": "status", "systems": "system", "scales": "scale", "properties": "property",
             "timeAspects": "time_aspect", "methods": "method", "orderObs": "order_obs"}
    for gk, tk in pairs.items():
        g = {k: v for k, v in (glob.get(gk) or {}).items() if k}
        t = {k: v for k, v in tsf.get(tk, {}).items() if k}
        if not g:
            res["agreement"].append({"query": "*", "field": tk, "note": f"/api/facets returns null for {gk}",
                                     "typesense_values": len(t)})
            continue
        common = set(g) & set(t)
        res["agreement"].append({"query": "*", "field": tk, "go_values": len(g), "ts_values": len(t),
                                 "same_count": sum(g[k] == t[k] for k in common),
                                 "mismatches": {k: (g.get(k), t.get(k)) for k in sorted(set(g) | set(t))
                                                if g.get(k) != t.get(k)} if len(common) < len(g) or any(g[k] != t[k] for k in common) else {}})
    # Agreement 2, per query (Typesense extra: counts over the query's result set, deprecated hidden) vs the
    # browser's /api/v1/terms/search total with that one filter added. Top 3 values per field.
    for q in FACET_QUERIES:
        _, _, d = search_ts(q, facet_by="class,system,scale,property,status", max_facet_values=3)
        for f in d["facet_counts"]:
            for c in f["counts"]:
                _, _, cd = search_current(q, limit=1, **{f["field_name"]: c["value"]})
                res["agreement"].append({"query": q, "field": f["field_name"], "value": c["value"],
                                         "ts_found": d["found"], "typesense": c["count"], "current": cd["total"]})
    return res


HX = ["H&P.HX", "H&P.HX.LAB", "H&P.SURG PROC", "EYE.HX", "EYE.HX.NEI"]  # domains.ts presets
EXAM = ["H&P.PX", "EYE.PX", "EYE.PX.NEI"]
EYE = """EYE EYE.ANGIO EYE.ANGIO.NEI EYE.CONTACT_LENS EYE.EOG.NEI EYE.ERG EYE.ERG.NEI EYE.GLASSES EYE.HETEROPHORIA EYE.HX
EYE.HX.NEI EYE.LENSOMETRY EYE.OCT EYE.OCT.NEI EYE.PX EYE.PX.NEI EYE.REFRACTION EYE.REFRACTION.NEI EYE.RETINAL_RX
EYE.SLITLAMP.NEI EYE.TONOMETRY EYE.TONOMETRY.NEI EYE.US EYE.VISUAL_FIELD EYE.VISUAL_FIELD.NEI PANEL.EYE""".split() + [
    "EYE.SPECULAR MICROSCOPY"]
VITALS = ["BP.ATOM", "HRTRATE.ATOM", "RESP.ATOM", "BDYWGT.ATOM", "BDYHGT.ATOM", "BDYTMP.ATOM", "BDYCRC.ATOM", "BDYSURF.ATOM"]
DOCS = ["DOC.ONTOLOGY", "DOC.MISC", "DOC.REF", "DOC.ADMIN", "DOCUMENT.REGULATORY"]
# (label, Go /api/v1/terms/search params, Typesense filter_by). Go "panels" uses /api/v1/panels/search.
BROWSER_FILTERS = [
    ("domain lab", {"classType": "lab"}, "domains:=lab"),
    ("domain panels", {"_panels": True}, "domains:=panels"),
    ("domain radiology", {"class": "RAD"}, "domains:=radiology"),
    ("domain documents", {"class": DOCS}, "domains:=documents"),
    ("domain forms", {"classType": "survey"}, "domains:=forms"),
    ("domain vitals", {"class": VITALS}, "domains:=vitals"),
    ("domain clinical", {"classType": "clinical"}, "domains:=clinical"),
    ("domain history", {"class": HX}, "domains:=history"),
    ("domain exam", {"class": EXAM}, "domains:=exam"),
    ("domain eye", {"class": EYE}, "domains:=eye"),
    ("clci", {"clci": "true"}, "is_clci:=true"),
    ("rankedOnly", {"rankedOnly": "true"}, "top_n:=ranked"),
    ("top2000 (no Go filter)", None, "top_n:=top2000"),
    ("universalLabOrders", {"universalLabOrders": "true"}, "is_ulo:=true"),
    ("radRegion=Chest", {"radRegion": "Chest"}, "rad_region:=Chest"),
    ("radModality=CT & radContrast=W", {"radModality": "CT", "radContrast": "W"}, "rad_modality:=CT && rad_contrast:=W"),
    ("hierarchy node 41154 (Potassium)", {"hierarchyNodeId": "41154"}, "hierarchy_nodes:=41154"),
    ("hierarchy node 65051 (Hemoglobin)", {"hierarchyNodeId": "65051"}, "hierarchy_nodes:=65051"),
    ("hierarchy node 21880 (Chemistry non-challenge)", {"hierarchyNodeId": "21880"}, "hierarchy_nodes:=21880"),
]
# Find filter axes (web/src/lib/obstypes.ts, specialties.ts; Go: class=... and panels=only|exclude).
FIND_AXES = [(f"obs_type {t}", f"obs_type:{t}", f"obs_type:={t}") for t in
             ("history", "exam", "imaging", "physiological", "investigations", "lab", "assessments", "documents")] + [
    (f"lab_subtype {t}", f"lab_subtype:{t}", f"lab_subtype:={t}") for t in
    ("biochemistry", "haematology", "microbiology", "serology", "molecular", "pathology", "other_lab")] + [
    ("is_panel true (panels=only)", {"panels": "only"}, "is_panel:=true"),
    ("is_panel false (panels=exclude)", {"panels": "exclude"}, "is_panel:=false"),
    ("obs_type lab & lab_subtype haematology & not panel", "lab_subtype:haematology", "obs_type:=lab && lab_subtype:=haematology && is_panel:=false"),
]
FILTER_FACETS = "obs_type,lab_subtype,is_panel,specialty,domains,class,system,top_n,is_clci,is_ulo,rad_region,hierarchy_branch"


def go_filtered(q, go, limit=10):
    go = dict(go)
    path = "/api/v1/panels/search" if go.pop("_panels", False) else "/api/v1/terms/search"
    d, ms = CUR.get(path, [("q", q), ("limit", limit)] + [(k, x) for k, v in go.items()
                                                          for x in (v if isinstance(v, list) else [v])])
    return [r["loincNum"] for r in d["results"]], ms, d


def run_browser_filters():
    out = []
    for label, go, tsf in BROWSER_FILTERS + FIND_AXES:
        if isinstance(go, str):
            go = {"class": specialty_classes(go.split(":")[1], go.split(":")[0]),
                  **({"panels": "exclude"} if "is_panel:=false" in tsf else {})}
        row = {"filter": label}
        for q in ("", "glucose"):  # empty query = filter derivation only; "glucose" = with text search
            _, tms, td = search_ts(q or "*", filter_by=tsf, facet_by=FILTER_FACETS, max_facet_values=5)
            row[f"ts_found[{q or '*'}]"] = td["found"]
            lt = timed(lambda: search_ts(q or "*", filter_by=tsf, facet_by=FILTER_FACETS, max_facet_values=5))[1]
            row[f"ts_ms_p50[{q or '*'}]"] = round(pct(lt, 50), 1)
            if go is not None:
                _, _, gd = go_filtered(q, go, 1)
                lg = timed(lambda: go_filtered(q, go))[1]
                row[f"go_total[{q or '*'}]"] = gd["total"]
                row[f"go_ms_p50[{q or '*'}]"] = round(pct(lg, 50), 1)
        out.append(row)
    return out


# Typo / infix probes under filters: (kind, query, Go params, Typesense filter_by, expected codes).
FILTERED_PROBES = [
    ("typo+domain", "hemoglobn", {"classType": "lab"}, "domains:=lab", ["718-7"]),
    ("typo+domain", "potasium", {"classType": "lab"}, "domains:=lab", ["2823-3"]),
    ("typo+clci", "creatinin", {"clci": "true"}, "is_clci:=true", ["2160-0"]),
    ("typo+top2000", "cholestrol", {"rankedOnly": "true"}, "top_n:=top2000", ["2093-3"]),
    ("typo+radiology", "ct chst", {"class": "RAD", "radRegion": "Chest"}, "domains:=radiology && rad_region:=Chest",
     ["24627-2", "24628-0", "29252-4"]),
    ("typo+radiology", "ct abdomn", {"class": "RAD", "radRegion": "Abdomen"}, "domains:=radiology && rad_region:=Abdomen",
     ["41806-1", "79103-8"]),
    ("infix+domain", "globin", {"classType": "lab"}, "domains:=lab", ["718-7"]),
    ("infix+clci", "vitamin d", {"clci": "true"}, "is_clci:=true", ["1989-3", "62292-8"]),
    ("infix+domain", "hydroxyvitamin", {"classType": "lab"}, "domains:=lab", ["1989-3", "62292-8"]),
    ("typo+hierarchy", "potasium", {"hierarchyNodeId": "41154"}, "hierarchy_nodes:=41154", ["2823-3"]),
    ("typo+history", "smoking histry", {"class": HX}, "domains:=history",
     ["72166-2", "11367-0", "81229-7"]),
    ("eye", "visual acuity", {"class": EYE}, "domains:=eye",
     ["79883-5", "79882-7", "65893-0", "65897-1", "98497-1", "28631-0"]),
    ("typo+vitals", "blood pressur", {"class": VITALS}, "domains:=vitals", ["8480-6", "8462-4"]),
    ("infix+vitals", "piratory", {"class": VITALS}, "domains:=vitals", ["9279-1"]),
    ("specialty", "ejection fraction", "specialty:cardiology", "specialty:=cardiology", ["18043-0", "10230-1", "8806-2"]),
    ("specialty", "apgar", "specialty:obstetrics", "specialty:=obstetrics", ["9274-2", "9272-6", "9271-8"]),
]


def specialty_classes(name, field="specialty"):  # Go filters these by class=...: the same classes, read from the index
    d, _ = TSC.get("/collections/loinc/documents/search", {"q": "*", "per_page": 0, "filter_by": f"{field}:={name}",
                                                           "facet_by": "class", "max_facet_values": 500})
    return [c["value"] for c in d["facet_counts"][0]["counts"]]


def run_filtered_probes():
    out = []
    for kind, q, go, tsf, want in FILTERED_PROBES:
        if isinstance(go, str):
            go = {"class": specialty_classes(go.split(":")[1], go.split(":")[0])}
        row = {"kind": kind, "q": q, "want": want}
        for name, fn in (("current", lambda: go_filtered(q, go)),
                         ("typesense", lambda: search_ts(q, filter_by=tsf, facet_by="class,system,domains,eye_area,specialty", max_facet_values=10))):
            first, lat = timed(fn)
            codes, _, d = first
            pos = next((i + 1 for i, c in enumerate(codes) if c in want), 0)
            row[name] = {"pos": pos, "count": d.get("total", d.get("found")), "p50_ms": round(pct(lat, 50), 1),
                         "top3": codes[:3]}
            if name == "current" and d.get("correctedQuery"):
                row[name]["corrected"] = d["correctedQuery"]
            if name == "typesense":
                row[name]["facets"] = {f["field_name"]: {c["value"]: c["count"] for c in f["counts"]} for f in d["facet_counts"]}
        out.append(row)
    # Typo vs correct spelling should facet the same.
    same = []
    for typo, right, go, tsf in (("hemoglobn", "hemoglobin", {"classType": "lab"}, "domains:=lab"),
                                 ("potasium", "potassium", {"classType": "lab"}, "domains:=lab"),
                                 ("cholestrol", "cholesterol", {}, "")):
        fac = lambda q: {f["field_name"]: {c["value"]: c["count"] for c in f["counts"]} for f in
                         search_ts(q, filter_by=tsf, facet_by="class,system,scale", max_facet_values=5)[2]["facet_counts"]}
        found = lambda q: search_ts(q, filter_by=tsf)[2]["found"]
        same.append({"typo": typo, "right": right, "ts_found": [found(typo), found(right)],
                     "ts_facets_equal": fac(typo) == fac(right),
                     "go_total": [go_filtered(typo, go, 1)[2]["total"], go_filtered(right, go, 1)[2]["total"]]})
    return out, same


def infix_always():  # same config, infix=always on the two name fields: what infix costs and buys
    always = {"infix": "always,always" + ",off" * 11}
    rows = []
    for group, q, want in PROBES:
        kw = {"filter_by": f"classtype:={CLASSTYPE[q]}"} if q in CLASSTYPE else {}
        codes, ms, _ = search_ts(q, **kw, **always)
        rows.append((group, q, next((i + 1 for i, c in enumerate(codes) if c in want), 0), ms))
    pos = [r[2] for r in rows]
    return {"top3": sum(0 < p <= 3 for p in pos), "top10": sum(p > 0 for p in pos),
            "mrr": round(sum(1 / p for p in pos if p) / len(pos), 3),
            "p50_ms": round(pct([r[3] for r in rows], 50), 1), "p95_ms": round(pct([r[3] for r in rows], 95), 1),
            "not_top3": [(q, p) for _, q, p, _ in rows if not 0 < p <= 3]}


def main():
    rows, lat = run_probes()
    out = {"overall": {e: summarize(rows, lat, e) for e in ("current", "typesense")},
           "by_group": {g: {e: summarize(rows, lat, e, g) for e in ("current", "typesense")}
                        for g in ("ranking", "picker", "typo", "infix")},
           "disagreements": [r for r in rows if (0 < r["current"]["pos"] <= 3) != (0 < r["typesense"]["pos"] <= 3)
                             or r["current"]["pos"] != r["typesense"]["pos"]],
           "facets": run_facets(),
           "variant_infix_always": infix_always(),
           "browser_filters": run_browser_filters(),
           "filtered_probes": run_filtered_probes()}
    print(json.dumps(out, indent=1))
    if len(sys.argv) > 2 and sys.argv[1] == "--json":
        json.dump({**out, "rows": rows}, open(sys.argv[2], "w"), indent=1)


if __name__ == "__main__":
    main()
