# LOINC batch-match evaluation — Indian HMIS lab/radiology test master

> **Status (2026-09-24):** this evaluation led to the stricter `confident` rule in
> `internal/loinc/match.go` (commit 43ec0a2). A lone search result no longer counts as
> confident, and the score-gap rule needs a commonly used term. On the same judged confident
> sample, precision rose from **80%** (below) to **98%** (39 correct, 1 wrong). The bucket
> counts below are from before that change. The raw JSON/CSV outputs are not kept in the repo.


Data: `Revised_test_subtest.csv` (15,112 rows). Local name = `sub_test_name` (fallback `testname`
when blank). 15,099 rows had a usable name; **6,761 unique (name, lab/rad) pairs** after
case-insensitive/trim dedupe — 5,635 lab, 1,126 radiology.

Server: prebuilt snapshot binary, `POST /api/v1/terms/match`, batches of 1000 names,
`classType=lab` for lab rows (not radio_yn=='Y') and `class=RAD` for `radio_yn=='Y'` rows.

## 1. Bucket counts and timing

| Bucket | Overall | Lab | Rad |
|---|---|---|---|
| confident | 805 (11.9%) | 728 (12.9%) | 77 (6.8%) |
| review | 4,679 (69.2%) | 3,763 (66.8%) | 916 (81.3%) |
| none | 1,277 (18.9%) | 1,144 (20.3%) | 133 (11.8%) |
| **total** | 6,761 | 5,635 | 1,126 |

Timing: lab batch 5,635 names in 430.1s → **13.1 names/sec**; rad batch 1,126 names in 52.3s →
**21.5 names/sec** (rad has a much smaller candidate space, so faster per name).

Radiology has a far higher "review" share (81%) and lower "confident" share than lab —
radiology free text is compound (view + laterality + contrast + modality) and rarely produces
a single dominant candidate.

## 2. Agreement with the external (unverified) mapper

Row-level join on `(test_id, sub_test_id)` against `Revised_test_subtest_coded.csv`
(15,099/15,099 rows matched to a bucket).

Cross-tab of our bucket x mapper certainty (row counts):

| Our bucket | EXACT | HIGH | MEDIUM | LOW | UNMAPPED | UNKNOWN |
|---|---|---|---|---|---|---|
| confident | 128 | 206 | 661 | 786 | 401 | 0 |
| review | 216 | 825 | 4,573 | 4,185 | 752 | 2 |
| none | 14 | 60 | 1,217 | 682 | 391 | 0 |

For the 1,449 rows where the mapper called EXACT/HIGH: we bucketed 334 of them as confident
(196 + 138). Of those, our top-1 LOINC **equalled the mapper's code 196/334 = 58.7%** of the
time — the gap is not evidence either tool is wrong, since the mapper's own certainty labels
are automatic, not human-verified (see section 3 for judged precision instead). 1,041 of the
mapper's EXACT/HIGH rows fell into our "review" bucket (we were more conservative than the
mapper on the majority of its high-certainty calls) and 74 fell into "none".

## 3. Precision on a judged random sample (seed=42)

Sampled 80 confident + 40 review names (stratified from the 6,761 unique, lab+rad combined),
judged by hand against LOINC axes (component/property/timing/system/scale/method), the unit
column, and specimen cues in the name; a few ambiguous cases were verified against
`GET /api/v1/terms/{code}`. Full judged rows: `sample_judged.csv` / `sample_judged.json`.

**Confident bucket** (n=80, 4 unjudgeable — bare category placeholders with no true target):

| Judgment | Count |
|---|---|
| correct | 53 |
| acceptable-alternative | 8 |
| wrong | 15 |
| unjudgeable | 4 |

**Confident precision = (53+8)/76 = 80.3%**

**Review bucket** (n=40, 2 unjudgeable — billing line items, not tests): right LOINC code
present somewhere among the 5 candidates in **17/38 = 44.7%** of judged cases.

Uncertainty note: several "correct" calls on compound Indian-lab naming style (e.g. generic
"Sputum", "Ascitic Fluid for X") were judged correct/acceptable on the most plausible reading;
a hospital domain expert could reasonably disagree on a handful of these (estimate: precision
solid to within about +/-5 points).

## 4. Failure patterns

### A. Confident bucket — wrong (15/80, all examples from the judged sample)

1. Wrong component/organism substituted for a similar-looking one.
   - "Measles PCR (Qualitative) Plasma" -> top-1 is Rubella virus RNA (60274-8), not measles.
   - "Wound swab" -> top-1 is a Streptococcus pneumoniae nanA gene molecular test (76572-7).
   - "Ear swab for Culture" -> top-1 is a Streptococcus agalactiae (GBS) vaginal/rectal screen (72607-5).
   - Fix: when the local name names a specific organism/analyte, require it (or a synonym) to
     appear in the candidate's component; don't let a generic swab/culture phrase alone drive
     a confident bucket to an organism-specific code.

2. Radiology modality/procedure mismatch.
   - "RIGHT LOWER LIMB" (testname = PLAIN X-RAY) -> top-1 is RF Guidance for orthopaedic pinning
     (106831-1), a fluoroscopy procedure, not a plain film.
   - "BARIUM SWALLOW" (testname = BARIUM GASTRO INTESTINAL...) -> top-1 is a videofluoroscopic
     speech/swallow-function study (86395-1) rather than the standard esophagram.
   - "FOR CHILDREN BELOW 12 YEARS" (testname = NMR/MRI) -> top-1 is XR Bone age, an X-ray code
     under an MRI test line.
   - Fix: bias candidate ranking using the testname/section modality keyword (X-RAY->XR, CTSCAN->CT,
     NMR/MRI->MR, USG->US) and down-rank cross-modality candidates.

3. Method mismatch (culture vs. molecular vs. stain).
   - "Throat swab for Culture" -> top-1 is a Streptococcus pyogenes rRNA by Probe test (68954-7),
     not a culture.
   - Fix: extract method keywords from the name (Culture / PCR / Gene Xpert / NAA / Gram stain /
     ELISA) and require rough method-family agreement with the candidate's method field.

4. Over-specific panel/qualifier not supported by the name.
   - "OGTT fasting" -> top-1 is a gestational 2-hour OGTT panel (81324-6) with no pregnancy
     indication in the name.
   - "HCO3 S" -> top-1 is Bicarbonate --post dialysis (48631-6), an unwarranted qualifier.
   - "BONE MARROW ASPIRATE" (bare procedure name) -> top-1 is an unrelated Leishmania sp DNA
     bone-marrow test (88917-0).
   - Fix: penalize candidates carrying an extra qualifier (--post X, --gestational, organism
     name) that has no textual support in the input name.

5. Bucket rule too permissive on near-empty/administrative text.
   - "Haematology", "CV Miscellaneous", "In-vitro culture", "LIH" are bare category words or
     unclear local abbreviations, yet the endpoint returned a confident bucket with an
     oddly specific, unrelated top candidate (e.g. "In-vitro culture" -> induced in vitro yeast
     conversion 97939-3). This happens because a short/sparse query against a large corpus can
     spuriously produce a big relevance gap between rank 1 and rank 2, which the "confident"
     rule (relevance >=4 better than #2, or single result) reads as high confidence.
   - Fix: add a minimum informativeness/length gate before the relaxed-search confident rule can
     fire (e.g. >=2 non-stopword tokens overlapping between name and candidate component), or a
     stoplist of bare category/admin words (Miscellaneous, Others, Haematology, Charges) that
     forces review/none regardless of relevance-gap.

### B. "none" bucket — top 30 most frequent names (dedup, ranked by row frequency in master)

| Name | Family | Rows |
|---|---|---|
| TRUS | rad | 10 |
| POC | rad | 7 |
| GENITOGRAM | rad | 7 |
| EXTREMITIES | rad | 6 |
| PANORAX | rad | 6 |
| TOTAL CHOLESTROL | lab | 5 |
| AADO2 | lab | 5 |
| TVS for follicular count | rad | 5 |
| L.S SPINE (WT.BEARING)AP/LAT | rad | 5 |
| INFANTOGRAM | rad | 5 |
| INVERTOGRAM | rad | 5 |
| COCHLEAR VIEW | rad | 5 |
| T.M.JOINT B/L OBL (OPEN/CLOSE MOUTH) | rad | 5 |
| TFT | lab | 5 |
| Histopathological | lab | 5 |
| SINOGRAM | rad | 5 |
| TT CHOLANGIOGRAPHY | lab | 4 |
| ERCP | lab | 4 |
| HOST CORNEAL TISSUE FOR BACTERIAL CULTURE AND SENSITIVITY (mojibake) LEFT EYE | lab | 4 |
| HOST CORNEAL TISSUE FOR GRAM STAIN LEFT EYE | lab | 4 |
| HOST CORNEAL TISSUE FOR (mojibake) DFA FOR CHLAMYDIA ANTIGEN LEFT EYE | lab | 4 |
| UL VENOUS DOPPLER FOR AV FISTULA WORK UP | rad | 4 |
| TOOTH(INTRAORAL) | rad | 4 |
| ABDOMINAL X RAY SUPINE VS ERECT VIEW | rad | 4 |
| PNS OM VIEW ( X-RAY ) | rad | 4 |
| B/L HIP JOINTS AP/LAT -3 PLATE (X-RAY) | rad | 4 |
| GENTAGRAM | rad | 4 |
| NEPHRAM | rad | 4 |
| BMFT | rad | 4 |
| GASTROFFIN TEST | rad | 4 |

(Full list: `top30_none.json`; full raw results: `lab_results.json` / `rad_results.json`.)

Patterns in "none":
- Unrecognized Indian-hospital abbreviations: TRUS (trans-rectal ultrasound), TFT (thyroid
  function test panel), AADO2 (alveolar-arterial O2 gradient, a calculated blood-gas value),
  POC (likely a local shorthand, ambiguous), PANORAX (dental panoramic X-ray/OPG).
- Uncommon/mis-transliterated procedure names: GENITOGRAM, INFANTOGRAM, INVERTOGRAM,
  SINOGRAM, GENTAGRAM/NEPHRAM (the last two look like OCR/typo variants of
  "genitogram"/"nephrostogram") have no LOINC synonym coverage.
- Misspellings: "TOTAL CHOLESTROL" (should be CHOLESTEROL) gets no fuzzy match.
- Encoding artifacts: several corneal-tissue microbiology names carry mojibake byte sequences
  from a bad Latin-1/UTF-8 round-trip, which breaks tokenization entirely.
- Compound radiology descriptions with plate counts / weight-bearing / open-closed-mouth
  qualifiers (L.S SPINE WT.BEARING, T.M.JOINT B/L OBL OPEN/CLOSE MOUTH, B/L HIP -3 PLATE) that
  LOINC's RSNA-style playbook names don't phrase the same way.

## 5. Top 5 recommended fixes

1. Normalize input text before matching: fix common mojibake (bad Latin-1/UTF-8 byte
   sequences, stray "A-circumflex" characters) and run a small typo-correction pass
   (edit-distance <=2 against a lab/rad term dictionary) - directly recovers cases like
   "HOST CORNEAL TISSUE...LEFT EYE" and "TOTAL CHOLESTROL".
2. Add a synonym table for Indian-HMIS-specific abbreviations/procedure names: TRUS, TFT,
   AADO2, PANORAX, INFANTOGRAM, INVERTOGRAM, SINOGRAM, GENITOGRAM (+ its OCR variants) - this
   alone would resolve most of the top-30 "none" list.
3. Add a modality/method/organism consistency check before allowing "confident": require
   overlap between (a) the section's implied modality (X-RAY/CT/MRI/US/RF) and the candidate's
   method, and (b) any named organism/analyte in the local name and the candidate's component.
   This alone would have prevented ~9 of the 15 wrong confident cases (measles/rubella,
   wound/pneumoniae, ear/GBS, limb-Xray/RF-pinning, barium-swallow/speech-study, culture/probe).
4. Gate the "confident" bucket on query informativeness: require >=2 shared non-stopword
   tokens (or a minimum name length) between the input and the top candidate before the
   single-result / relevance-gap rule can promote to confident - stops bare category or
   near-empty strings ("Haematology", "In-vitro culture", "CV Miscellaneous", "LIH") from
   confidently landing on an unrelated, overly specific code.
5. Filter out administrative/billing line items ("...CHARGES", "PER EXTRA...", "TEST
   CHARGES") before they enter LOINC matching at all - they are not clinical tests and should
   be excluded/flagged rather than scored.

## Files in this directory

- `run_match.py`, `agreement.py`, `sample.py`, `judgments.py`, `none_analysis.py` - scripts
- `lab_results.json`, `rad_results.json` - raw match results for all 6,761 unique names
- `timing.json` - throughput numbers
- `agreement.json` - mapper cross-tab / agreement stats
- `sample_to_judge.json/.csv` - the 120-row sample before judging
- `sample_judged.json/.csv` - the same sample with judgment + notes filled in (deliverable CSV)
- `precision_summary.json` - precision/recall-style summary numbers
- `top30_none.json` - most frequent "none" names
