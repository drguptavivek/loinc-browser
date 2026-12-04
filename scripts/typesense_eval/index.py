#!/usr/bin/env python3
"""Throwaway: index LOINC terms into a local Typesense for the search evaluation (docs/TYPESENSE_ASSESSMENT.md).

Reads data/loinc-normalized.sqlite read-only, Loinc.csv (CLASSTYPE), the CLCI csv, and SNOMED CT synonyms
of each term's COMPONENT part (equivalent maps only) from the local Snowstorm. The SNOMED cache and the API
key live outside the repo (TS_KEY_FILE, SNOMED_CACHE); licensed content never goes into git.
"""
import csv, json, os, re, sqlite3, sys, time, urllib.request

ROOT = os.path.abspath(os.path.join(os.path.dirname(__file__), "..", ".."))
# Key, SNOMED synonym cache and bench output live outside the repo.
SCRATCH = os.environ.get("TS_SCRATCH", "/tmp/loinc-typesense-eval")
KEY = open(os.environ.get("TS_KEY_FILE", f"{SCRATCH}/typesense.key")).read().strip()
TS = os.environ.get("TS_URL", "http://127.0.0.1:8108")
SNOWSTORM = os.environ.get("SNOWSTORM_URL", "http://127.0.0.1:8088")
SNOMED_CACHE = os.environ.get("SNOMED_CACHE", f"{SCRATCH}/snomed-synonyms.json")
DB = f"{ROOT}/data/loinc-normalized.sqlite"
RELEASE = f"{ROOT}/Loinc_2.82"
CLCI = f"{ROOT}/data/common-lab-codes-for-india-20260629/common-lab-codes-for-india.csv"
COLL, SYNSET = "loinc", "loinc-request-synonyms"
CLASSTYPE = {"1": "lab", "2": "clinical", "3": "attachment", "4": "survey"}
UNRANKED = 1_000_000
# web/src/lib/domains.ts presets (panels = parent in panel_items, as Go PanelOnly); "clinical" = CLASSTYPE 2.
DOCUMENT_CLASSES = {"DOC.ONTOLOGY", "DOC.MISC", "DOC.REF", "DOC.ADMIN", "DOCUMENT.REGULATORY"}
VITAL_CLASSES = {"BP.ATOM", "HRTRATE.ATOM", "RESP.ATOM", "BDYWGT.ATOM", "BDYHGT.ATOM", "BDYTMP.ATOM", "BDYCRC.ATOM",
                 "BDYSURF.ATOM"}
# Go RadiologyParams (PartTypeName per filter) plus the contrast substance, as facet fields.
RAD_PARTS = {"rad_modality": "Rad.Modality.Modality Type", "rad_subtype": "Rad.Modality.Modality Subtype",
             "rad_region": "Rad.Anatomic Location.Region Imaged", "rad_focus": "Rad.Anatomic Location.Imaging Focus",
             "rad_laterality": "Rad.Anatomic Location.Laterality", "rad_contrast": "Rad.Timing",
             "rad_view": "Rad.View.View Type", "rad_pharmaceutical": "Rad.Pharmaceutical.Substance Given"}
TOP_N = (200, 2000, 20000)


HISTORY_CLASSES = {"H&P.HX", "H&P.HX.LAB", "H&P.SURG PROC", "EYE.HX", "EYE.HX.NEI"}
EXAM_CLASSES = {"H&P.PX", "EYE.PX", "EYE.PX.NEI"}


# Find-filter class lists, generated into the web app by scripts/gen-find-filters.py; read, not re-derived.
def ts_facets(path, const):
    src = open(f"{ROOT}/web/src/lib/{path}", encoding="utf-8").read()
    body = src[src.index(f"export const {const}"):]
    body = body[:body.index("];")]
    out = {}
    for fid, classes in re.findall(r"\{ id: '([^']+)'.*?classes: \[([^\]]*)\]", body):
        for cls in re.findall(r"'([^']*)'", classes):
            out.setdefault(cls, []).append(fid)
    return out


OBS_TYPES = ts_facets("obstypes.ts", "OBS_TYPES")
LAB_SUBTYPES = ts_facets("obstypes.ts", "LAB_SUBTYPES")
SPECIALTIES = ts_facets("specialties.ts", "SPECIALTIES")


def eye_area(cls):  # owner's grouping of the EYE.* classes (domains.ts EYE_CLASSES)
    if cls == "PANEL.EYE":
        return "panels"
    if not cls.startswith("EYE"):
        return ""
    for area, prefixes in (("refraction", ("EYE.REFRACTION", "EYE.LENSOMETRY", "EYE.RETINAL_RX", "EYE.HETEROPHORIA")),
                           ("contact lenses & glasses", ("EYE.CONTACT_LENS", "EYE.GLASSES")),
                           ("history", ("EYE.HX",)), ("exam", ("EYE.PX", "EYE.SLITLAMP.NEI")),
                           ("imaging", ("EYE.OCT", "EYE.ANGIO", "EYE.US", "EYE.SPECULAR MICROSCOPY")),
                           ("electrophysiology", ("EYE.ERG", "EYE.EOG.NEI")), ("visual field", ("EYE.VISUAL_FIELD",)),
                           ("tonometry", ("EYE.TONOMETRY",))):
        if cls.startswith(prefixes):
            return area
    return "general" if cls == "EYE" else "unmapped"


def domains_of(cls, ctype, is_panel):  # overlapping on purpose, as domains.ts
    return [d for d, ok in (("lab", ctype == "lab"), ("panels", is_panel), ("radiology", cls == "RAD"),
                            ("documents", cls in DOCUMENT_CLASSES), ("forms", ctype == "survey"),
                            ("vitals", cls in VITAL_CLASSES), ("history", cls in HISTORY_CLASSES),
                            ("exam", cls in EXAM_CLASSES), ("eye", cls.startswith("EYE") or cls == "PANEL.EYE"),
                            ("clinical", ctype == "clinical")) if ok]  # common_test_rank 0 = unranked, sorts last

# Plain-word ports of internal/loinc/search.go requestSynonyms (one-way: root -> LOINC wording).
# Not ported (FTS AND-expressions): ncct, nect, cect ("ct AND wo/w contrast"), dc ("differential AND count"),
# wcontrast (a rewrite; bench.py applies the "with contrast" and leading "S." rewrites client-side).
SYNONYMS = {
    "usg": ["us"], "blood": ["serum", "plasma"], "esr": ["sed rate", "sedimentation rate"],
    "pcv": ["hematocrit"], "mp": ["malaria parasite", "plasmodium"],
    "lft": ["liver function", "hepatic function"], "rft": ["renal function"], "kft": ["renal function"],
    "widal": ["salmonella typhi", "salmonella paratyphi"], "fungal": ["fungus"], "sugar": ["glucose"],
    "phosphorus": ["phosphate"], "ict": ["indirect antiglobulin"], "lgm": ["igm"],
    "ada": ["adenosine deaminase"], "dct": ["direct antiglobulin"],
    "egfr": ["glomerular filtration rate"], "spo2": ["oxygen saturation"],
}

# SNOMED synonyms that say nothing about the analyte.
GENERIC = {"substance", "chemical", "protein", "antibody", "antigen", "measurement", "test", "level", "finding",
           "procedure", "observation", "body", "product", "agent", "drug", "organism", "cell", "hormone"}


def ts(method, path, body=None, ctype="application/json"):
    data = body.encode() if isinstance(body, str) else (json.dumps(body).encode() if body is not None else None)
    req = urllib.request.Request(TS + path, data=data, method=method,
                                 headers={"X-TYPESENSE-API-KEY": KEY, "Content-Type": ctype})
    try:
        with urllib.request.urlopen(req, timeout=600) as r:
            return r.status, r.read().decode()
    except urllib.error.HTTPError as e:
        return e.code, e.read().decode()


def snomed_synonyms(concept_ids):
    cache = json.load(open(SNOMED_CACHE)) if os.path.exists(SNOMED_CACHE) else {}
    todo = sorted(set(concept_ids) - cache.keys())
    for i in range(0, len(todo), 100):
        batch = todo[i:i + 100]
        qs = "&".join(f"conceptIds={c}" for c in batch)
        with urllib.request.urlopen(f"{SNOWSTORM}/MAIN/descriptions?{qs}&active=true&limit=10000", timeout=120) as r:
            items = json.load(r)["items"]
        for c in batch:
            cache[c] = []
        for d in items:
            if d["lang"] == "en" and d["type"] == "SYNONYM":
                cache[d["conceptId"]].append(d["term"])
        print(f"  snowstorm {min(i + 100, len(todo))}/{len(todo)}", file=sys.stderr)
    if todo:
        with open(os.open(SNOMED_CACHE, os.O_WRONLY | os.O_CREAT | os.O_TRUNC, 0o600), "w") as f:
            json.dump(cache, f)
    return cache


def clean_synonyms(terms, own_names):
    out = set()
    for term in terms:
        for part in term.split(" - "):  # "Hb - Haemoglobin" -> "Hb", "Haemoglobin"
            part = re.sub(r",?\s*NOS$", "", part.strip())
            low = part.lower()
            if len(part) < 2 or low in GENERIC or low in own_names:
                continue
            out.add(part)
    return sorted(out)


def build_docs():
    db = sqlite3.connect(f"file:{DB}?mode=ro", uri=True)
    csv.field_size_limit(10**9)
    with open(f"{RELEASE}/LoincTable/Loinc.csv", newline="", encoding="utf-8") as f:
        classtype = {r["LOINC_NUM"]: CLASSTYPE.get(r["CLASSTYPE"], "") for r in csv.DictReader(f)}
    with open(CLCI, newline="", encoding="utf-8-sig") as f:
        clci = {r["LOINC Code"].strip(): r["General Name"].strip() for r in csv.DictReader(f)}
    pf = f"{RELEASE}/AccessoryFiles/PartFile"
    with open(f"{pf}/PartRelatedCodeMapping.csv", newline="", encoding="utf-8") as f:
        part_sct = {}
        for r in csv.DictReader(f):
            if r["PartTypeName"] == "COMPONENT" and r["Equivalence"] == "equivalent" and "snomed" in r["ExtCodeSystem"]:
                part_sct.setdefault(r["PartNumber"], []).append(r["ExtCodeId"])
    with open(f"{pf}/LoincPartLink_Primary.csv", newline="", encoding="utf-8") as f:
        term_parts = {}
        for r in csv.DictReader(f):
            if r["PartTypeName"] == "COMPONENT" and r["PartNumber"] in part_sct:
                term_parts.setdefault(r["LoincNumber"], []).extend(part_sct[r["PartNumber"]])
    syn = snomed_synonyms({c for cs in term_parts.values() for c in cs})

    cols = ("loinc_num component property time_aspect system scale method class status consumer_name "
            "related_names short_name order_obs long_common_name display_name common_test_rank").split()
    panels = {r[0] for r in db.execute("select distinct parent_loinc_num from panel_items")}
    raw = lambda prefix: db.execute("select name from sqlite_master where name like ?", (prefix + "%",)).fetchone()[0]
    ulo = {r[0] for r in db.execute(f'select "LOINC_NUM" from {raw("raw_csv_accessoryfiles_loincuniversallabordersvalueset_")}')}
    rad = {}
    by_type = {v: k for k, v in RAD_PARTS.items()}
    for code, ptype, pname in db.execute(
            f'select "LoincNumber","PartTypeName","PartName" from {raw("raw_csv_accessoryfiles_loincrsnaradiologyplaybook_")}'):
        if ptype in by_type:
            vals = rad.setdefault(code, {}).setdefault(by_type[ptype], [])
            if pname not in vals:
                vals.append(pname)
    # Multi-axial hierarchy: every ancestor occurrence (Go filter: hierarchy_subtree_terms.node_id) and its code.
    hier = {}
    for code, node, lp, depth, label in db.execute(
            "select st.loinc_num, st.node_id, o.code, o.depth, c.label from hierarchy_subtree_terms st "
            "join hierarchy_occurrences o on o.node_id = st.node_id left join hierarchy_concepts c on c.code = o.code"):
        h = hier.setdefault(code, {"nodes": set(), "codes": set(), "branch": set()})
        h["nodes"].add(str(node))
        h["codes"].add(lp)
        if depth == 1:
            h["branch"].add(label or lp)
    docs = []
    for row in db.execute(f"select {','.join(cols)} from loinc_terms"):
        t = dict(zip(cols, row))
        # Go relevanceRankExpr priors (bm25 units, x100 as ints): popularity, CLCI, DISCOURAGED/TRIAL, panel.
        rank = t["common_test_rank"] or 0
        prior = (8.0 / (1.0 + rank / 200.0) if rank > 0 else 0) + (8.0 if t["loinc_num"] in clci else 0) \
            - {"DISCOURAGED": 6.0, "TRIAL": 4.0}.get(t["status"], 0)
        is_panel = t["loinc_num"] in panels
        own = {(t[k] or "").lower() for k in ("component", "long_common_name", "short_name", "display_name")}
        docs.append({
            "id": t["loinc_num"],
            "long_common_name": t["long_common_name"] or "",
            "short_name": t["short_name"] or "",
            "display_name": t["display_name"] or "",
            "consumer_name": t["consumer_name"] or "",
            "component": t["component"] or "",
            "related_names": [s.strip() for s in (t["related_names"] or "").split(";") if s.strip()],
            "clci_name": clci.get(t["loinc_num"], ""),
            "is_clci": t["loinc_num"] in clci,
            "snomed_synonyms": clean_synonyms(
                [s for c in term_parts.get(t["loinc_num"], []) for s in syn.get(c, [])], own),
            "rank": t["common_test_rank"] or UNRANKED,
            "prior": round(100 * (prior - (5.0 if is_panel else 0))),  # query does not ask for a panel
            "prior_panel": round(100 * prior),  # query asks for a panel (Go queryWantsPanel)
            "class": t["class"] or "", "classtype": classtype.get(t["loinc_num"], ""),
            "status": t["status"] or "", "system": t["system"] or "", "scale": t["scale"] or "",
            "property": t["property"] or "", "time_aspect": t["time_aspect"] or "",
            "method": t["method"] or "", "order_obs": t["order_obs"] or "",
            "domains": domains_of(t["class"] or "", classtype.get(t["loinc_num"], ""), is_panel),
            "eye_area": eye_area(t["class"] or ""),
            "specialty": SPECIALTIES.get(t["class"] or "", []),
            "obs_type": OBS_TYPES.get(t["class"] or "", []),
            "lab_subtype": LAB_SUBTYPES.get(t["class"] or "", []),
            "is_panel": is_panel,
            "top_n": (["ranked"] + [f"top{n}" for n in TOP_N if rank <= n]) if rank > 0 else [],
            "is_ulo": t["loinc_num"] in ulo,
            **{k: rad.get(t["loinc_num"], {}).get(k, []) for k in RAD_PARTS},
            "hierarchy_nodes": sorted(hier.get(t["loinc_num"], {}).get("nodes", [])),
            "hierarchy_codes": sorted(hier.get(t["loinc_num"], {}).get("codes", [])),
            "hierarchy_branch": sorted(hier.get(t["loinc_num"], {}).get("branch", [])),
        })
    return docs


def schema():
    text = lambda name, infix=False: {"name": name, "type": "string", "infix": infix}
    facet = lambda name: {"name": name, "type": "string", "facet": True}
    return {
        "name": COLL,
        "token_separators": list("./-+,:()[]^"),
        "synonym_sets": [SYNSET],
        "fields": [
            text("long_common_name", True), text("component", True), text("display_name"), text("short_name"),
            text("consumer_name"), text("clci_name"),
            {"name": "related_names", "type": "string[]"}, {"name": "snomed_synonyms", "type": "string[]"},
            {"name": "is_clci", "type": "bool", "facet": True}, {"name": "rank", "type": "int32"},
            {"name": "prior", "type": "int32"}, {"name": "prior_panel", "type": "int32"},
            *[facet(n) for n in ("class", "classtype", "status", "system", "scale", "property", "time_aspect",
                                 "method", "order_obs", "eye_area")],
            {"name": "is_ulo", "type": "bool", "facet": True}, {"name": "is_panel", "type": "bool", "facet": True},
            *[{"name": n, "type": "string[]", "facet": True} for n in
              ("domains", "specialty", "obs_type", "lab_subtype", "top_n", *RAD_PARTS, "hierarchy_nodes", "hierarchy_codes", "hierarchy_branch")],
        ],
        "default_sorting_field": "rank",
    }


def main():
    t0 = time.time()
    docs = build_docs()
    t_docs = time.time() - t0
    items = [{"id": f"syn-{root}", "root": root, "synonyms": syns} for root, syns in SYNONYMS.items()]
    code, body = ts("PUT", f"/synonym_sets/{SYNSET}", {"items": items})
    assert code == 200, body
    ts("DELETE", f"/collections/{COLL}")
    code, body = ts("POST", "/collections", schema())
    assert code == 201, body
    t1 = time.time()
    failed = 0
    for i in range(0, len(docs), 10000):
        code, body = ts("POST", f"/collections/{COLL}/documents/import?action=create",
                        "\n".join(json.dumps(d) for d in docs[i:i + 10000]), "text/plain")
        assert code == 200, body[:500]
        failed += sum(1 for line in body.splitlines() if '"success":false' in line)
    t_index = time.time() - t1
    _, info = ts("GET", f"/collections/{COLL}")
    n = json.loads(info)["num_documents"]
    assert failed == 0 and n == len(docs), (failed, n, len(docs))
    with_syn = sum(1 for d in docs if d["snomed_synonyms"])
    for field in ("specialty", "obs_type", "lab_subtype"):  # non-deprecated counts per value
        counts = {}
        for d in docs:
            if d["status"] != "DEPRECATED":
                for v in d[field]:
                    counts[v] = counts.get(v, 0) + 1
        print(json.dumps({field: dict(sorted(counts.items(), key=lambda kv: -kv[1]))}))
    print(json.dumps({"documents": n, "with_snomed_synonyms": with_syn, "clci": sum(d["is_clci"] for d in docs),
                      "build_docs_s": round(t_docs, 1), "typesense_import_s": round(t_index, 1)}))


if __name__ == "__main__":
    main()
