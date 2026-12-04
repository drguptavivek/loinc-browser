#!/usr/bin/env python3
"""Generate the Find screen's class-list filters from the LOINC release database.

Writes web/src/lib/specialties.ts (Specialty dropdown) and web/src/lib/obstypes.ts (observation-type
chips and the lab sub-filter). Each filter is the list of LOINC CLASS values matching its rule, so the
browser sends exact `class=` filters. Rerun after importing a new LOINC release:

    python3 -I scripts/gen-find-filters.py [path/to/loinc-normalized.sqlite]

The database is opened read-only.
"""
import re
import sqlite3
import sys
from pathlib import Path

ROOT = Path(__file__).resolve().parent.parent
DB = Path(sys.argv[1]) if len(sys.argv) > 1 else ROOT / "data" / "loinc-normalized.sqlite"

# Specialty: first matching rule wins (so CARD.RISK is risk, not cardiology; RESP.* is vitals).
SPECIALTY_RULES = [
    ("risk", "Risk & safety", r"^(CLIN\.RISK|CARD\.RISK|PATIENT SAFETY|PANEL\.CLIN\.RISK|PANEL\.PATIENT)"),
    ("eye", "Ophthalmology / Eye", r"^(EYE|PANEL\.EYE)"),
    ("cardiology", "Cardiology", r"^(CARD|EKG|HEMODYN|PANEL\.CARDIAC|PANEL\.CV|CARDIO-PULM)"),
    ("pulmonary", "Pulmonary", r"^(PULM|ENDO\.PULM|PANEL\.PULM)"),
    ("obstetrics", "Obstetrics, gynaecology & neonatal", r"^(OB|OBGYN|NEONAT|PANEL\.OB|PANEL\.NEONAT)"),
    ("neurology", "Neurology & cognition", r"^(NEURO|NIH\.|UPDRS|PANEL\.NEURO|PANEL\.NIH|PANEL\.UPDRS)"),
    ("gastro", "Gastro / endoscopy", r"^(ENDO\.GI|GI$)"),
    ("dental", "Dental", r"^DENTAL"),
    ("audiology", "Audiology", r"^AUDIO"),
    ("urology", "Urology ultrasound", r"^(US\.URO|PANEL\.US\.URO)"),
    ("oncology", "Oncology / tumour registry", r"^(TUMRRGT|ONCOLOGY|PANEL\.TUMRRGT|PANEL\.ONCO)"),
    ("pathology", "Pathology", r"^PATH"),
    ("nutrition", "Nutrition", r"^(NUTRITION|PANEL\.NUTRITION)"),
    ("intake_output", "Intake / output & fluids", r"^(IO|PANEL\.IO)"),
    ("emergency", "Emergency, trauma & ambulance", r"^(ED$|TRAUMA|NEMSIS|PANEL\.ED|PANEL\.TRAUMA|PANEL\.NEMSIS)"),
    ("surgery", "Surgery & procedures", r"^(SURG|H&P\.SURG|PANEL\.SURG|ART|PANEL\.ART|TRNSPLNT)"),
    ("rehab", "Rehab & function", r"^(APTA|FUNCTION|PANEL\.APTA|PANEL\.FUNCTION)"),
    ("meds_vaccines", "Medications & vaccines", r"^(MEDS|VACCIN|PANEL\.MEDS|PANEL\.VACCIN)"),
    ("devices", "Devices", r"^(DEVICES|PANEL\.DEVICES|IEEE|PANEL\.IEEE)"),
    ("public_health", "Public health", r"^(PUBLICHEALTH|DOC\.PUBLICHEALTH)"),
    ("vitals", "Vitals (incl. device series)", r"^(BP|HRTRATE|RESP|BDYWGT|BDYHGT|BDYTMP|BDYCRC|BDYSURF|SKNFLD|VOLUME)\.|^PANEL\.(VITALS|BP|BDYTMP)$"),
    ("admin", "Admin & demographics", r"^(ADMIN|PANEL\.ADMIN)"),
    ("research", "Research instruments (PhenX)", r"^(PHENX|PANEL\.PHENX)"),
]

# Observation type: first matching rule wins. classtype is LOINC CLASSTYPE (1 lab, 2 clinical,
# 3 attachment, 4 survey). Lab rules are the lab sub-filter; "lab" is all of them together.
def hx(c, t): return re.search(r"(^|\.)HX(\.|$)", c) or c == "H&P.SURG PROC"
# Visual acuity is an exam finding; LOINC files it under these eye classes (refraction shares them).
def px(c, t): return re.search(r"(^|\.)PX(\.|$)", c) or c in (
    "EYE.SLITLAMP.NEI", "DENTAL", "EYE", "EYE.REFRACTION", "EYE.REFRACTION.NEI", "EYE.GLASSES", "EYE.CONTACT_LENS")
def imaging(c, t): return c.startswith("RAD") or c == "PANEL.RAD" or re.search(r"(^|\.)US(\.|$)", c) or c in (
    "EYE.OCT", "EYE.OCT.NEI", "EYE.ANGIO", "EYE.ANGIO.NEI", "CARD.US.DICOM")
def physio(c, t): return re.match(r"^(BP|HRTRATE|RESP|BDYWGT|BDYHGT|BDYTMP|BDYCRC|BDYSURF|SKNFLD|VOLUME|HEMODYN|IO)", c) or c in (
    "PANEL.VITALS", "PANEL.BP", "PANEL.BDYTMP", "PANEL.IO")
def investigation(c, t): return re.match(
    r"^(EKG|CARD\.PROC|PULM|ENDO|PANEL\.PULM|AUDIO|CARDIO-PULM|GI$|EYE\.(LENSOMETRY|RETINAL_RX|HETEROPHORIA|TONOMETRY|VISUAL_FIELD|ERG|EOG|SPECULAR))", c)

LAB_RULES = [
    ("biochemistry", "Biochemistry", lambda c, t: t == "1" and re.match(r"^(CHEM|DRUG/TOX|UA|PANEL\.CHEM|PANEL\.UA|PANEL\.DRUG|SPEC|BLDGAS|STOOL)", c)),
    ("haematology", "Haematology & blood bank", lambda c, t: t == "1" and re.match(r"^(HEM|COAG|BLDBK|PANEL\.HEM|PANEL\.COAG|PANEL\.BLDBK|PANEL\.BC|CELLMARK|PANEL\.CELLMARK)", c)),
    ("microbiology", "Microbiology", lambda c, t: t == "1" and re.match(r"^(MICRO|ABXBACT|PANEL\.MICRO|PANEL\.ABXBACT)", c)),
    ("serology", "Serology & immunology", lambda c, t: t == "1" and re.match(r"^(SERO|ALLERGY|HLA|PANEL\.SERO|PANEL\.ALLERGY|PANEL\.HLA)", c)),
    ("molecular", "Molecular & genetics", lambda c, t: t == "1" and re.match(r"^(MOLPATH|GEN|PANEL\.MOLPATH|PANEL\.GEN|CYTOGEN)", c)),
    ("pathology", "Pathology & cytology", lambda c, t: re.match(r"^(PATH|CYTO|PANEL\.PATH)", c)),
    ("other_lab", "Other lab", lambda c, t: t == "1"),
]

TYPE_RULES = [
    ("history", "History", "e.g. smoking history, past surgery, family history", hx),
    ("exam", "Examination", "e.g. abdomen exam, visual acuity, pupil reaction", px),
    ("imaging", "Radiology & imaging", "e.g. CT chest with contrast, USG abdomen, OCT", imaging),
    ("physiological", "Physiological", "e.g. blood pressure, heart rate, urine output", physio),
    ("investigations", "Investigations", "e.g. ECG, spirometry, tonometry, endoscopy", investigation),
    ("lab", "Lab tests", "e.g. S. creatinine, HbA1c, TSH", None),  # union of LAB_RULES
    ("assessments", "Assessments & scores", "e.g. PHQ-9, GAD-7, MMSE", lambda c, t: t == "4"),
    ("documents", "Documents", "e.g. discharge summary, consult note", lambda c, t: c.startswith("DOC") or t == "3"),
]


def main():
    db = sqlite3.connect(f"file:{DB}?mode=ro", uri=True)
    raw = db.execute("select name from sqlite_master where type='table' and name like 'raw_csv_loinctable_loinc_%'").fetchone()[0]
    classes = db.execute(
        f'select t.class, max(r."CLASSTYPE") from loinc_terms t join "{raw}" r on r."LOINC_NUM" = t.loinc_num '
        "where t.class <> '' group by t.class order by t.class").fetchall()

    specialties, seen = [], set()
    for sid, label, pattern in SPECIALTY_RULES:
        members = [c for c, _ in classes if re.match(pattern, c) and c not in seen]
        seen.update(members)
        specialties.append((sid, label, members))

    types, lab_subtypes, seen = {}, {}, set()
    for c, t in classes:
        for tid, _, _, rule in TYPE_RULES:
            if rule and rule(c, t):
                types.setdefault(tid, []).append(c)
                break
        else:
            for sid, _, rule in LAB_RULES:
                if rule(c, t):
                    lab_subtypes.setdefault(sid, []).append(c)
                    types.setdefault("lab", []).append(c)
                    break

    q = lambda s: "'" + s.replace("\\", "\\\\").replace("'", "\\'") + "'"
    arr = lambda xs: "[" + ", ".join(q(x) for x in xs) + "]"
    header = "// GENERATED by scripts/gen-find-filters.py from the LOINC release database. Do not edit by hand:\n// change the rules there and rerun it.\n"

    (ROOT / "web/src/lib/specialties.ts").write_text(
        header + "import type { Facet } from './obstypes';\n\n"
        "// Specialty dropdown: every class whose name matches the specialty's prefix rule.\n"
        "export const SPECIALTIES: Facet[] = [\n"
        + "".join(f"\t{{ id: {q(i)}, label: {q(l)}, classes: {arr(m)} }},\n" for i, l, m in sorted(specialties, key=lambda s: s[1].lower()))
        + "];\n")

    (ROOT / "web/src/lib/obstypes.ts").write_text(
        header + "\nexport type Facet = { id: string; label: string; classes: string[]; hint?: string };\n\n"
        "// Observation-type chips. Terms whose class fits no type (admin, PhenX, other clinical) are\n"
        "// reachable through Everything.\n"
        "export const OBS_TYPES: Facet[] = [\n"
        + "".join(f"\t{{ id: {q(i)}, label: {q(l)}, hint: {q(h)}, classes: {arr(types.get(i, []))} }},\n" for i, l, h, _ in TYPE_RULES)
        + "];\n\n// Lab sub-filter, shown when Lab tests is selected.\nexport const LAB_SUBTYPES: Facet[] = [\n"
        + "".join(f"\t{{ id: {q(i)}, label: {q(l)}, classes: {arr(lab_subtypes.get(i, []))} }},\n" for i, l, _ in LAB_RULES)
        + "];\n")

    for tid, label, _, _ in TYPE_RULES:
        print(f"{label:24} {len(types.get(tid, [])):4} classes")
    for sid, label, _ in LAB_RULES:
        print(f"  lab: {label:24} {len(lab_subtypes.get(sid, [])):4} classes")
    print(f"specialties: {len(specialties)}")


if __name__ == "__main__":
    main()
