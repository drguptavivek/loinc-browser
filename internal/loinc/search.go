package loinc

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"

	_ "modernc.org/sqlite"
)

type Store struct {
	db    *sql.DB
	cache *objectCache

	// readOnly is true when this Store was opened with StoreOptions.ReadOnly, meaning every lazy
	// index-creation path below must skip CREATE INDEX (the connection can't write) rather than
	// fail the request. See readOnlyIndexLogOnce.
	readOnly bool
	// readOnlyIndexLogOnce logs the "skipping lazy index creation" notice at most once per Store,
	// the first time any ensure*Index path is skipped, instead of once per query.
	readOnlyIndexLogOnce sync.Once

	// rawIndexed tracks which raw_csv_* (table, column) pairs already have a covering index, so
	// ensureRawIndex only issues CREATE INDEX once per table per process (see fhir_queries.go).
	rawIndexed sync.Map

	// termSourceCounts/termSourceEmbeds/termSourceExpandLists cache CachedCountTermSource/
	// CachedEmbedTermSource/CachedExpandMembers results per named ValueSet term source (see
	// fhir_valueset_queries.go), bounded LRUs (termsourcecache.go) rather than unbounded maps --
	// implicit `vs/{LP}` sets alone have thousands of possible keys, and all-LOINC is ~109k
	// members. Keyed per *Store, so they are invalidated for free whenever a new release replaces
	// this Store with a new one.
	termSourceCounts     *termSourceCache[int]
	termSourceEmbeds     *termSourceCache[[]FHIRConceptRef]
	termSourceExpandList *termSourceCache[[]FHIRExpandedConcept]

	// linguisticVariantUnion caches the built-once UNION ALL query (and its resolved language
	// order) that FHIRLinguisticVariants runs instead of one query per language table.
	linguisticVariantUnion     linguisticVariantUnionQuery
	linguisticVariantUnionMu   sync.Mutex
	linguisticVariantUnionDone bool

	// variantFTS gates loinc_variant_fts's background build (see localized_search.go); lang word
	// search falls back to English-only matching until it is ready.
	variantFTS variantFTSBuild
}

func OpenStore(dbPath string, options StoreOptions) (*Store, error) {
	if strings.TrimSpace(dbPath) == "" {
		return nil, errors.New("database path is required")
	}
	db, err := sql.Open("sqlite", sqliteDSN(dbPath, options.ReadOnly))
	if err != nil {
		return nil, fmt.Errorf("open database: %w", err)
	}
	if err := configureRuntimePragmas(db, options.ReadOnly); err != nil {
		_ = db.Close()
		return nil, err
	}
	// The store-open indexes below are plain CREATE INDEX (no schema change) and fail on a
	// read-only connection; skip them entirely here and let the per-request ensure*Index paths
	// (fhir_queries.go, fhir_map_queries.go) log and skip too. A fresh DB already carries these
	// from ingest (internal/loinc/ingest.go createPostImportIndexes); only an old DB opened
	// read-only loses the speed-up, not correctness.
	// An empty (not yet imported) database has no tables to index; the store reopen after an
	// import adds them.
	var hasTerms int
	_ = db.QueryRow(`select count(*) from sqlite_master where type = 'table' and name = 'loinc_terms'`).Scan(&hasTerms)
	if !options.ReadOnly && hasTerms > 0 {
		if err := ensureFHIRIndexes(db); err != nil {
			_ = db.Close()
			return nil, err
		}
		if err := ensureFHIRValueSetIndexes(db); err != nil {
			_ = db.Close()
			return nil, err
		}
		if err := ensureSearchOrderIndexes(db); err != nil {
			_ = db.Close()
			return nil, err
		}
	}
	store := &Store{
		db:                   db,
		cache:                newObjectCache(options.CacheEntries),
		readOnly:             options.ReadOnly,
		termSourceCounts:     newTermSourceCache[int](termSourceCacheMaxEntries, 0, nil),
		termSourceEmbeds:     newTermSourceCache(termSourceListMaxEntries, termSourceListMaxTotalMembers, func(v []FHIRConceptRef) int { return len(v) }),
		termSourceExpandList: newTermSourceCache(termSourceListMaxEntries, termSourceListMaxTotalMembers, func(v []FHIRExpandedConcept) int { return len(v) }),
	}
	store.startVariantFTSBuild(hasTerms > 0)
	return store, nil
}

// sqliteDSN builds the modernc.org/sqlite DSN for dbPath, adding the `mode=ro` URI query param
// when readOnly (plan §2 Mode A: a second process reading a WAL-mode database a running server
// already has open).
//
// busy_timeout goes in the DSN, not only in configureRuntimePragmas: database/sql opens more
// connections on demand, and a pragma run through db.Exec reaches just one of them. Without it the
// other connections fail at once with SQLITE_BUSY while the background index build writes.
func sqliteDSN(dbPath string, readOnly bool) string {
	const busy = "_pragma=busy_timeout(5000)"
	if !readOnly {
		return "file:" + dbPath + "?" + busy
	}
	return "file:" + dbPath + "?mode=ro&" + busy
}

func configureRuntimePragmas(db *sql.DB, readOnly bool) error {
	statements := []string{
		`pragma foreign_keys = on`,
		`pragma journal_mode = wal`,
		`pragma synchronous = normal`,
		`pragma temp_store = memory`,
		`pragma busy_timeout = 5000`,
		`pragma mmap_size = 268435456`,
	}
	if !readOnly {
		// optimize runs ANALYZE where needed, writing sqlite_stat1 -- fails on a read-only
		// connection even when the rest of these session-only pragmas succeed.
		statements = append(statements, `pragma optimize`)
	}
	for _, statement := range statements {
		if _, err := db.Exec(statement); err != nil {
			return fmt.Errorf("configure runtime sqlite pragma %q: %w", statement, err)
		}
	}
	return nil
}

func (s *Store) Close() error {
	return s.db.Close()
}

// QueryCorrector maps misspelt query words to the closest words LOINC actually uses, omitting words
// it has no better spelling for. The server installs one backed by the local Bleve index.
type QueryCorrector func(ctx context.Context, words []string) map[string]string

var queryCorrector atomic.Pointer[QueryCorrector]

// SetQueryCorrector installs (or, with nil, removes) the spelling fallback Store.Search uses.
func SetQueryCorrector(fn QueryCorrector) {
	if fn == nil {
		queryCorrector.Store(nil)
		return
	}
	queryCorrector.Store(&fn)
}

// minCorrectedWordLength keeps short words and abbreviations (hb, k, tsh, alt) out of spelling
// correction: one edit turns them into unrelated words.
const minCorrectedWordLength = 5

// Search is word search with a spelling fallback: when the query finds nothing, or only finds terms
// by dropping words, its long unmatched words are corrected (see SetQueryCorrector) and the search
// runs once more. The corrected results are used only if they are better: some hits where there
// were none, or hits that match every word. CorrectedQuery and Notice then say what was searched.
func (s *Store) Search(ctx context.Context, params SearchParams) (SearchResponse, error) {
	response, err := s.searchAsTyped(ctx, params)
	fix := queryCorrector.Load()
	if err != nil || fix == nil || (response.Total > 0 && !response.Relaxed) {
		return response, err
	}
	words := response.DroppedWords
	if response.Total == 0 {
		words = ftsTokenRegexp.FindAllString(strings.ToLower(params.Query), -1)
	}
	var candidates []string
	for _, word := range words {
		if _, isSynonym := requestSynonyms[word]; !isSynonym && len([]rune(word)) >= minCorrectedWordLength {
			candidates = append(candidates, word)
		}
	}
	if len(candidates) == 0 {
		return response, err
	}
	corrections := (*fix)(ctx, candidates)
	corrected := ftsTokenRegexp.ReplaceAllStringFunc(params.Query, func(token string) string {
		if better, ok := corrections[strings.ToLower(token)]; ok {
			return better
		}
		return token
	})
	if corrected == params.Query {
		return response, err
	}
	retryParams := params
	retryParams.Query = corrected
	retry, retryErr := s.searchAsTyped(ctx, retryParams)
	if retryErr != nil || retry.Total == 0 || (retry.Relaxed && response.Total > 0) {
		return response, err
	}
	retry.Query = params.Query
	retry.CorrectedQuery = corrected
	retry.Notice = strings.TrimSpace("Showing results for \"" + corrected + "\". " + retry.Notice)
	return retry, nil
}

func (s *Store) searchAsTyped(ctx context.Context, params SearchParams) (SearchResponse, error) {
	query := params.Query
	trimmed := dropLeadingSerumInitial(query)
	params.Query = withContrastPhrase.ReplaceAllString(trimmed, "wcontrast")
	response, err := s.searchTerms(ctx, params)
	if params.Query != query {
		response.Query = query
	}
	if trimmed != query {
		response.IgnoredWords = append([]string{"s"}, response.IgnoredWords...)
	}
	if err == nil {
		response, err = s.PinCLCINameMatches(ctx, params, response)
	}
	for i := range response.Results {
		entry := mapperGuideEntry(response.Results[i].LOINCNum)
		response.Results[i].ExampleUCUM, response.Results[i].MapperComment = entry.ExampleUCUM, entry.Comment
		response.Results[i].CLCIName = clciName(response.Results[i].LOINCNum)
		response.Results[i].LocalName = localName(response.Results[i].LOINCNum)
	}
	if err == nil && params.Lang != "" && len(response.Results) > 0 {
		codes := make([]string, len(response.Results))
		for i, result := range response.Results {
			codes[i] = result.LOINCNum
		}
		if localizedNames, lerr := s.LocalizedNames(ctx, params.Lang, codes); lerr == nil {
			for i := range response.Results {
				response.Results[i].LocalizedName = localizedNames[response.Results[i].LOINCNum]
			}
		}
	}
	return response, err
}

// PinCLCINameMatches (also applied after meaning-based search merges its lists) puts the terms whose CLCI General Name matches the query first on page one:
// a curated Indian lab name beats word matching, which fails on long names ("Band form
// neutrophils per 100 white blood cells, Blood" matches no term word for word). The pinned terms
// still pass every other filter.
// ponytail: page one only, so a pinned term can show again on a later page; fine for top-k use.
func (s *Store) PinCLCINameMatches(ctx context.Context, params SearchParams, response SearchResponse) (SearchResponse, error) {
	params = NormalizeTermListParams(params)
	if params.Offset > 0 {
		return response, nil
	}
	codes := clciNameMatches(params.Query)
	if len(codes) == 0 {
		return response, nil
	}
	pinned := make([]SearchResult, 0, len(codes))
	seen := map[string]bool{}
	for _, code := range codes {
		probe := params
		probe.Query, probe.Limit, probe.Offset = code, 1, 0
		found, err := s.search(ctx, probe, "")
		if err != nil {
			return response, err
		}
		if len(found.Results) == 1 {
			found.Results[0].CLCIName = clciName(code)
			found.Results[0].LocalName = localName(code)
			pinned = append(pinned, found.Results[0])
			seen[code] = true
		}
	}
	if len(pinned) == 0 {
		return response, nil
	}
	added := len(pinned)
	for _, result := range response.Results {
		if seen[result.LOINCNum] {
			added--
			continue
		}
		pinned = append(pinned, result)
	}
	if len(pinned) > params.Limit {
		pinned = pinned[:params.Limit]
	}
	response.Results = pinned
	response.Total += added // ponytail: pinned terms already counted elsewhere may be missed
	response.CLCIMatches = codes
	return response, nil
}

// searchTerms runs the English-word search pipeline, then, when params.Lang asks for a linguistic
// variant language, merges in that language's word matches (mergeLocalizedTerms) so a query typed
// in that language ("Natrium") finds terms English search alone would miss.
func (s *Store) searchTerms(ctx context.Context, params SearchParams) (SearchResponse, error) {
	response, err := s.englishSearchTerms(ctx, params)
	if err != nil {
		return response, err
	}
	return s.mergeLocalizedTerms(ctx, params, response)
}

func (s *Store) englishSearchTerms(ctx context.Context, params SearchParams) (SearchResponse, error) {
	params = NormalizeTermListParams(params)
	query := strings.TrimSpace(params.Query)
	if loincNumberRegexp.MatchString(query) {
		// A typed LOINC number finds that term whatever its status, deprecated included.
		if _, explicit := normalizedStatusValues(params.Status, params.Statuses); !explicit {
			params.Status = "*"
		}
	}
	response, err := s.search(ctx, params, makeFTSQuery(query))
	ignored := ignoredWords(query)
	synonyms := synonymsUsed(query)
	response.IgnoredWords, response.Synonyms = ignored, synonyms
	if err != nil || response.Total > 0 {
		return response, err
	}
	// Every word is required, so one extra word can empty the result. Drop as few words as
	// possible, dropping the most common words first: a rare word is usually the analyte ("hba1c
	// fasting" keeps hba1c, drops fasting).
	// Specimen words (blood, urine, serum, ...) are never dropped. A word LOINC never uses (widal, a typo) can't be kept
	// by any matching subset, so it is always dropped, and maxRelaxedTotal rejects the result
	// when only generic words remain.
	terms := ftsTerms(query)
	words := DropStopWords(ftsTokenRegexp.FindAllString(strings.ToLower(query), -1))
	if len(terms) < 2 || len(terms) > maxRelaxedWords {
		return response, nil
	}
	countParams := params
	countParams.Limit, countParams.Offset = 1, 0
	frequency := make([]int, len(terms))
	for i := range terms {
		probe, err := s.search(ctx, countParams, terms[i])
		if err != nil {
			return response, err
		}
		frequency[i] = probe.Total
	}
	for keep := len(terms) - 1; keep >= 1; keep-- {
		best, bestTotal, bestDropped := []int(nil), 0, -1
		for _, subset := range combinations(len(terms), keep) {
			probe, err := s.search(ctx, countParams, joinFTSTerms(terms, subset))
			if err != nil {
				return response, err
			}
			if probe.Total == 0 || dropsSpecimen(words, subset) {
				continue
			}
			dropped := droppedFrequency(frequency, subset)
			if dropped > bestDropped || (dropped == bestDropped && probe.Total > bestTotal) {
				best, bestTotal, bestDropped = subset, probe.Total, dropped
			}
		}
		if best == nil {
			continue
		}
		if bestTotal > maxRelaxedTotal {
			// What is left is too generic ("widal test" -> "test"): an empty answer beats
			// thousands of unrelated terms.
			response.Notice = "No term matched every word, and dropping words left only common ones; try another word for the missing one."
			return response, nil
		}
		relaxed, err := s.search(ctx, params, joinFTSTerms(terms, best))
		if err != nil {
			return response, err
		}
		relaxed.Relaxed = true
		relaxed.IgnoredWords, relaxed.Synonyms = ignored, synonyms
		relaxed.DroppedWords = droppedWords(words, best)
		relaxed.Notice = "No term matched every word; dropped: " + strings.Join(relaxed.DroppedWords, ", ") + "."
		return relaxed, nil
	}
	return response, nil
}

// maxRelaxedTotal rejects a relaxed query that matches more terms than this: the dropped word was
// the specific one and only generic words remain.
const maxRelaxedTotal = 1000

// maxRelaxedWords caps the drop-a-word retry: n words cost at most 2^n small count queries.
const maxRelaxedWords = 6

// specimenWords name the sample; the relaxed retry never drops them, because a result for the
// wrong specimen is worse than no result ("glucose urine xyz" must not become glucose in blood).
var specimenWords = map[string]bool{
	"blood": true, "bld": true, "urine": true, "ur": true, "serum": true, "ser": true,
	"plasma": true, "plas": true, "serpl": true, "csf": true, "sputum": true, "spt": true,
	"stool": true, "stl": true, "feces": true, "faeces": true, "fecal": true, "saliva": true,
	"tissue": true, "swab": true, "fluid": true, "fld": true, "pleural": true, "peritoneal": true,
	"ascitic": true, "synovial": true, "semen": true, "vitreous": true, "amniotic": true,
	"marrow": true, "nasopharyngeal": true, "throat": true, "wound": true, "pus": true,
	"bal": true, "breath": true, "hair": true, "nail": true, "tears": true, "cord": true,
}

// dropsSpecimen reports whether keeping only kept would leave out a specimen word.
func dropsSpecimen(words []string, kept []int) bool {
	keep := map[int]bool{}
	for _, i := range kept {
		keep[i] = true
	}
	for i, word := range words {
		if !keep[i] && specimenWords[word] {
			return true
		}
	}
	return false
}

// droppedFrequency sums how many terms each word left out of kept matches on its own.
func droppedFrequency(frequency []int, kept []int) int {
	keep := map[int]bool{}
	for _, i := range kept {
		keep[i] = true
	}
	total := 0
	for i, count := range frequency {
		if !keep[i] {
			total += count
		}
	}
	return total
}

func joinFTSTerms(terms []string, indexes []int) string {
	kept := make([]string, 0, len(indexes))
	for _, i := range indexes {
		kept = append(kept, terms[i])
	}
	return strings.Join(kept, " AND ")
}

func droppedWords(words []string, kept []int) []string {
	keep := map[int]bool{}
	for _, i := range kept {
		keep[i] = true
	}
	dropped := []string{}
	for i, word := range words {
		if !keep[i] {
			dropped = append(dropped, word)
		}
	}
	return dropped
}

// combinations returns every k-element subset of 0..n-1, in lexicographic order.
func combinations(n, k int) [][]int {
	var out [][]int
	var walk func(start int, picked []int)
	walk = func(start int, picked []int) {
		if len(picked) == k {
			out = append(out, append([]int(nil), picked...))
			return
		}
		for i := start; i < n; i++ {
			walk(i+1, append(picked, i))
		}
	}
	walk(0, nil)
	return out
}

func (s *Store) search(ctx context.Context, params SearchParams, ftsQuery string) (SearchResponse, error) {
	limit := params.Limit
	offset := params.Offset

	where, args := filterClauses(params, "t")
	if classType := strings.ToLower(strings.TrimSpace(params.ClassType)); classType != "" {
		code, ok := classTypeCodes[classType]
		if !ok {
			return SearchResponse{}, fmt.Errorf("%w: classType %q (use lab, clinical, attachment, or survey)", ErrInvalidParam, params.ClassType)
		}
		table, ok := s.RawTable(ctx, loincCSVRelPath)
		if !ok {
			return SearchResponse{}, fmt.Errorf("%w: classType needs the raw Loinc.csv table; re-import the release", ErrInvalidParam)
		}
		if err := s.ensureRawIndex(ctx, table, "LOINC_NUM"); err != nil {
			return SearchResponse{}, err
		}
		where = append(where, `exists (select 1 from `+quoteIdentifier(table)+` ct where ct."LOINC_NUM" = t.loinc_num and ct."CLASSTYPE" = ?)`)
		args = append(args, code)
	}
	if params.UniversalLabOrders {
		table, ok := s.RawTable(ctx, universalLabOrdersRelPath)
		if !ok {
			return SearchResponse{}, fmt.Errorf("%w: universalLabOrders needs the Universal Lab Orders file; re-import the release", ErrInvalidParam)
		}
		if err := s.ensureRawIndex(ctx, table, "LOINC_NUM"); err != nil {
			return SearchResponse{}, err
		}
		where = append(where, `exists (select 1 from `+quoteIdentifier(table)+` ulo where ulo."LOINC_NUM" = t.loinc_num)`)
	}
	if params.CLCI {
		list := clciInList()
		if list == "" {
			return SearchResponse{}, fmt.Errorf("%w: clci needs the Common Lab Codes for India CSV (see docs/agent/LOINC_CLCI.md)", ErrInvalidParam)
		}
		where = append(where, "t.loinc_num in "+list)
	}
	if len(params.RadParts) > 0 {
		table, ok := s.RawTable(ctx, radiologyPlaybookRelPath)
		if !ok {
			return SearchResponse{}, fmt.Errorf("%w: radiology filters need the RSNA radiology playbook file; re-import the release", ErrInvalidParam)
		}
		if err := s.ensureRawIndex(ctx, table, "LoincNumber"); err != nil {
			return SearchResponse{}, err
		}
		partTypes := make([]string, 0, len(params.RadParts))
		for partType := range params.RadParts {
			partTypes = append(partTypes, partType)
		}
		sort.Strings(partTypes)
		for _, partType := range partTypes {
			where = append(where, `exists (select 1 from `+quoteIdentifier(table)+` pb where pb."LoincNumber" = t.loinc_num and pb."PartTypeName" = ? and pb."PartName" = ? collate nocase)`)
			args = append(args, partType, strings.TrimSpace(params.RadParts[partType]))
		}
	}
	query := strings.TrimSpace(params.Query)
	exactLOINC := loincNumberRegexp.MatchString(query)
	if exactLOINC {
		where = append(where, "t.loinc_num = ? collate nocase")
		args = append(args, query)
		ftsQuery = ""
	} else if ftsQuery != "" {
		where = append(where, "loinc_terms_fts match ?")
		args = append(args, ftsQuery)
	}
	rankColumn := termRankColumn(params.RankMode)
	if params.RankedOnly {
		where = append(where, "t."+rankColumn+" > 0")
	}

	base := `from loinc_terms t`
	baseArgs := []any{}
	if hierarchyNodeID := firstNonBlank(params.HierarchyNodeID, params.HierarchyCode); hierarchyNodeID != "" {
		base += ` join hierarchy_subtree_terms hst on hst.loinc_num = t.loinc_num and hst.node_id = ?`
		baseArgs = append(baseArgs, hierarchyNodeID)
	}
	if partNumber := strings.TrimSpace(params.PartNumber); partNumber != "" {
		base += ` join loinc_part_links scope_part on scope_part.loinc_num = t.loinc_num and scope_part.part_number = ? collate nocase`
		baseArgs = append(baseArgs, partNumber)
		if linkSet := strings.TrimSpace(params.PartLinkSet); linkSet != "" {
			base += ` and scope_part.link_set = ?`
			baseArgs = append(baseArgs, strings.ToLower(linkSet))
		}
	}
	if groupID := strings.TrimSpace(params.GroupID); groupID != "" {
		base += ` join group_loinc_terms scope_group on scope_group.loinc_num = t.loinc_num and scope_group.group_id = ? collate nocase`
		baseArgs = append(baseArgs, groupID)
	}
	if answerListID := strings.TrimSpace(params.AnswerListID); answerListID != "" {
		base += ` join loinc_answer_list_links scope_answer on scope_answer.loinc_num = t.loinc_num and scope_answer.answer_list_id = ? collate nocase`
		baseArgs = append(baseArgs, answerListID)
	}
	if panelParent := strings.TrimSpace(params.PanelParent); panelParent != "" {
		base += ` join panel_items scope_panel on scope_panel.child_loinc_num = t.loinc_num and scope_panel.parent_loinc_num = ? collate nocase`
		baseArgs = append(baseArgs, panelParent)
	}
	if params.PanelOnly {
		base += ` join (select distinct parent_loinc_num from panel_items) scope_panels on scope_panels.parent_loinc_num = t.loinc_num`
	}
	if params.ExcludePanels && !params.PanelOnly {
		where = append(where, `not exists (select 1 from panel_items xp where xp.parent_loinc_num = t.loinc_num)`)
	}
	if ftsQuery != "" {
		base += ` join loinc_terms_fts on loinc_terms_fts.loinc_num = t.loinc_num`
	}
	if len(where) > 0 {
		base += ` where ` + strings.Join(where, " and ")
	}

	countQuery := `select count(distinct t.loinc_num) ` + base
	var total int
	countArgs := append(baseArgs, args...)
	// Filter-only counts (no query text) scan every matching term, up to 100k rows and ~80 ms, and
	// only change with the release, so they are cached. Text-query counts are fast and not cached.
	countKey := ""
	if ftsQuery == "" {
		countKey = fmt.Sprintf("search-count\x00%s\x00%q", countQuery, countArgs)
	}
	if cached, ok := s.termSourceCounts.get(countKey); ok && countKey != "" {
		total = cached
	} else {
		if err := s.db.QueryRowContext(ctx, countQuery, countArgs...).Scan(&total); err != nil {
			return SearchResponse{}, fmt.Errorf("count search results: %w", err)
		}
		if countKey != "" {
			s.termSourceCounts.set(countKey, total)
		}
	}

	order := termOrderClause(params.Sort, rankColumn, ftsQuery != "")
	selectRank := `0.0 as rank`
	if ftsQuery != "" {
		selectRank = relevanceRankExpr(rankColumn, queryWantsPanel(query), queryHasWord(query, "blood")) + ` as rank`
	}

	searchQuery := `select distinct
		t.loinc_num, t.long_common_name, t.short_name, t.component, t.property, t.time_aspect,
		t.system, t.scale, t.method, t.class, t.status, t.order_obs, t.common_test_rank,
		t.common_order_rank, ` + selectRank + ` ` + base + ` ` + order + ` limit ? offset ?`
	searchArgs := append(append(baseArgs, args...), limit, offset)
	rows, err := s.db.QueryContext(ctx, searchQuery, searchArgs...)
	if err != nil {
		return SearchResponse{}, fmt.Errorf("search LOINC terms: %w", err)
	}
	defer rows.Close()

	results := make([]SearchResult, 0, limit)
	for rows.Next() {
		var result SearchResult
		if err := rows.Scan(
			&result.LOINCNum,
			&result.LongCommonName,
			&result.ShortName,
			&result.Component,
			&result.Property,
			&result.TimeAspect,
			&result.System,
			&result.Scale,
			&result.Method,
			&result.Class,
			&result.Status,
			&result.OrderObs,
			&result.CommonTestRank,
			&result.CommonOrderRank,
			&result.Rank,
		); err != nil {
			return SearchResponse{}, fmt.Errorf("scan search result: %w", err)
		}
		result.UsageTypes = usageTypes(result.OrderObs)
		result.Links = termLinks(result.LOINCNum)
		results = append(results, result)
	}
	if err := rows.Err(); err != nil {
		return SearchResponse{}, fmt.Errorf("iterate search results: %w", err)
	}

	return SearchResponse{
		Results: results,
		Total:   total,
		Limit:   limit,
		Offset:  offset,
		HasMore: offset+limit < total,
		Query:   query,
		Links:   termListPageLinks("/api/v1/terms/search", params, total),
	}, nil
}

func (s *Store) Term(ctx context.Context, loincNum string) (Term, error) {
	return withMapperGuide(s.term(ctx, loincNum, false))
}

func (s *Store) TermWithAccessories(ctx context.Context, loincNum string) (Term, error) {
	return withMapperGuide(s.term(ctx, loincNum, true))
}

func withMapperGuide(term Term, err error) (Term, error) {
	entry := mapperGuideEntry(term.LOINCNum)
	term.ExampleUCUM, term.MapperComment = entry.ExampleUCUM, entry.Comment
	term.CLCIName = clciName(term.LOINCNum)
	term.LocalName = localName(term.LOINCNum)
	return term, err
}

func (s *Store) term(ctx context.Context, loincNum string, includeAccessories bool) (Term, error) {
	key := strings.ToUpper(strings.TrimSpace(loincNum))
	if key == "" {
		return Term{}, errors.New("LOINC number is required")
	}
	cacheKey := key
	if includeAccessories {
		cacheKey += ":REL"
	}
	if term, ok := s.cache.getTerm(cacheKey); ok {
		return term, nil
	}

	row := s.db.QueryRowContext(ctx, `select
		loinc_num, long_common_name, short_name, component, property, time_aspect,
		system, scale, method, class, status, definition, consumer_name, related_names,
		order_obs, display_name, common_test_rank, common_order_rank
		from loinc_terms where loinc_num = ? collate nocase`, key)

	var term Term
	if err := row.Scan(
		&term.LOINCNum,
		&term.LongCommonName,
		&term.ShortName,
		&term.Component,
		&term.Property,
		&term.TimeAspect,
		&term.System,
		&term.Scale,
		&term.Method,
		&term.Class,
		&term.Status,
		&term.Definition,
		&term.ConsumerName,
		&term.RelatedNames,
		&term.OrderObs,
		&term.DisplayName,
		&term.CommonTestRank,
		&term.CommonOrderRank,
	); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return Term{}, ErrNotFound
		}
		return Term{}, fmt.Errorf("load term %s: %w", key, err)
	}
	term.UsageTypes = usageTypes(term.OrderObs)
	term.Links = termLinks(term.LOINCNum)
	term.Fields = termFields(term)
	if includeAccessories {
		if err := s.loadTermAccessories(ctx, &term); err != nil {
			return Term{}, err
		}
	} else {
		term.MapTo = []MapTo{}
		term.Parts = []TermAccessory{}
		term.AnswerLists = []TermAccessory{}
		term.Panels = []TermAccessory{}
		term.Groups = []TermAccessory{}
		term.Hierarchy = []TermAccessory{}
	}

	s.cache.setTerm(cacheKey, term)
	return term, nil
}

func termFields(term Term) map[string]string {
	return map[string]string{
		"LOINC_NUM":             term.LOINCNum,
		"COMPONENT":             term.Component,
		"PROPERTY":              term.Property,
		"TIME_ASPCT":            term.TimeAspect,
		"SYSTEM":                term.System,
		"SCALE_TYP":             term.Scale,
		"METHOD_TYP":            term.Method,
		"CLASS":                 term.Class,
		"STATUS":                term.Status,
		"CONSUMER_NAME":         term.ConsumerName,
		"RELATEDNAMES2":         term.RelatedNames,
		"SHORTNAME":             term.ShortName,
		"ORDER_OBS":             term.OrderObs,
		"LONG_COMMON_NAME":      term.LongCommonName,
		"DefinitionDescription": term.Definition,
		"DisplayName":           term.DisplayName,
		"COMMON_TEST_RANK":      strconv.Itoa(term.CommonTestRank),
		"COMMON_ORDER_RANK":     strconv.Itoa(term.CommonOrderRank),
	}
}

func (s *Store) loadTermAccessories(ctx context.Context, term *Term) error {
	term.MapTo = []MapTo{}
	term.Parts = []TermAccessory{}
	term.AnswerLists = []TermAccessory{}
	term.Panels = []TermAccessory{}
	term.Groups = []TermAccessory{}
	term.Hierarchy = []TermAccessory{}

	mapRows, err := s.db.QueryContext(ctx, `select loinc_num, target_loinc_num, comment from loinc_map_to where loinc_num = ? collate nocase order by target_loinc_num`, term.LOINCNum)
	if err != nil {
		return fmt.Errorf("load MapTo rows for %s: %w", term.LOINCNum, err)
	}
	defer mapRows.Close()
	for mapRows.Next() {
		var item MapTo
		if err := mapRows.Scan(&item.LOINC, &item.MapTo, &item.Comment); err != nil {
			return fmt.Errorf("scan MapTo row for %s: %w", term.LOINCNum, err)
		}
		term.MapTo = append(term.MapTo, item)
	}
	if err := mapRows.Err(); err != nil {
		return fmt.Errorf("iterate MapTo rows for %s: %w", term.LOINCNum, err)
	}

	partRows, err := s.db.QueryContext(ctx, `
		select l.link_set, l.part_number,
			coalesce(nullif(p.part_display_name, ''), nullif(l.part_name, ''), p.part_name) as title,
			coalesce(nullif(p.part_type_name, ''), l.part_type_name) as subtitle,
			l.part_name, l.part_code_system, l.part_type_name, l.link_type_name, l.property
		from loinc_part_links l
		left join parts p on p.part_number = l.part_number
		where l.loinc_num = ? collate nocase
		order by l.link_set, subtitle, l.part_number`, term.LOINCNum)
	if err != nil {
		return fmt.Errorf("load normalized part rows for %s: %w", term.LOINCNum, err)
	}
	defer partRows.Close()
	for partRows.Next() {
		var item TermAccessory
		var linkSet, partName, partCodeSystem, partTypeName, linkTypeName, property string
		if err := partRows.Scan(&linkSet, &item.Code, &item.Title, &item.Subtitle, &partName, &partCodeSystem, &partTypeName, &linkTypeName, &property); err != nil {
			return fmt.Errorf("scan normalized part row for %s: %w", term.LOINCNum, err)
		}
		item.Kind = "part-" + linkSet
		item.Fields = map[string]string{
			"linkSet":        linkSet,
			"partName":       partName,
			"partCodeSystem": partCodeSystem,
			"partTypeName":   partTypeName,
			"linkTypeName":   linkTypeName,
			"property":       property,
		}
		term.Parts = append(term.Parts, item)
	}
	if err := partRows.Err(); err != nil {
		return fmt.Errorf("iterate normalized part rows for %s: %w", term.LOINCNum, err)
	}

	answerRows, err := s.db.QueryContext(ctx, `
		select l.answer_list_id,
			coalesce(nullif(a.answer_list_name, ''), l.answer_list_name) as title,
			a.answer_list_oid, l.answer_list_link_type, l.applicable_context
		from loinc_answer_list_links l
		left join answer_lists a on a.answer_list_id = l.answer_list_id
		where l.loinc_num = ? collate nocase
		order by title, l.answer_list_id`, term.LOINCNum)
	if err != nil {
		return fmt.Errorf("load normalized answer list rows for %s: %w", term.LOINCNum, err)
	}
	defer answerRows.Close()
	for answerRows.Next() {
		var item TermAccessory
		var answerListOID, linkType, applicableContext string
		if err := answerRows.Scan(&item.Code, &item.Title, &answerListOID, &linkType, &applicableContext); err != nil {
			return fmt.Errorf("scan normalized answer list row for %s: %w", term.LOINCNum, err)
		}
		item.Kind = "answer-list"
		item.Subtitle = answerListOID
		item.Fields = map[string]string{
			"answerListId":       item.Code,
			"answerListOID":      answerListOID,
			"answerListLinkType": linkType,
			"applicableContext":  applicableContext,
		}
		term.AnswerLists = append(term.AnswerLists, item)
	}
	if err := answerRows.Err(); err != nil {
		return fmt.Errorf("iterate normalized answer list rows for %s: %w", term.LOINCNum, err)
	}

	panelMembershipRows, err := s.db.QueryContext(ctx, `
		select p.parent_loinc_num, coalesce(nullif(parent.long_common_name, ''), p.parent_name), p.parent_name, p.sequence, p.item_id, p.entry_type, p.data_type_in_form, coalesce(p.answer_list_id_override, ''),
			coalesce(parent.common_test_rank, 0), coalesce(parent.common_order_rank, 0),
			case
				when coalesce(parent.common_test_rank, 0) > 0 and coalesce(parent.common_order_rank, 0) > 0
					then min(parent.common_test_rank, parent.common_order_rank)
				when coalesce(parent.common_test_rank, 0) > 0 then parent.common_test_rank
				when coalesce(parent.common_order_rank, 0) > 0 then parent.common_order_rank
				else 0
			end as parent_rank
		from panel_items p
		left join loinc_terms parent on parent.loinc_num = p.parent_loinc_num
		where p.child_loinc_num = ? collate nocase
		order by case when parent_rank > 0 then 0 else 1 end, parent_rank, p.parent_name, p.parent_loinc_num, p.sequence`, term.LOINCNum)
	if err != nil {
		return fmt.Errorf("load normalized panel memberships for %s: %w", term.LOINCNum, err)
	}
	defer panelMembershipRows.Close()
	for panelMembershipRows.Next() {
		var item TermAccessory
		var sequence, parentCommonTestRank, parentCommonOrderRank, parentRank int
		var itemID, entryType, dataTypeInForm, answerListIDOverride, panelDisplayName string
		if err := panelMembershipRows.Scan(&item.Code, &item.Title, &panelDisplayName, &sequence, &itemID, &entryType, &dataTypeInForm, &answerListIDOverride, &parentCommonTestRank, &parentCommonOrderRank, &parentRank); err != nil {
			return fmt.Errorf("scan normalized panel membership for %s: %w", term.LOINCNum, err)
		}
		item.Kind = "panel-membership"
		item.Subtitle = entryType
		item.Fields = map[string]string{
			"sequence":              strconv.Itoa(sequence),
			"itemId":                itemID,
			"entryType":             entryType,
			"dataTypeInForm":        dataTypeInForm,
			"answerListIdOverride":  answerListIDOverride,
			"parentCommonTestRank":  strconv.Itoa(parentCommonTestRank),
			"parentCommonOrderRank": strconv.Itoa(parentCommonOrderRank),
			"parentRank":            strconv.Itoa(parentRank),
			"panelDisplayName":      panelDisplayName,
		}
		term.Panels = append(term.Panels, item)
	}
	if err := panelMembershipRows.Err(); err != nil {
		return fmt.Errorf("iterate normalized panel memberships for %s: %w", term.LOINCNum, err)
	}

	panelItemRows, err := s.db.QueryContext(ctx, `
		select p.child_loinc_num, coalesce(nullif(child.long_common_name, ''), p.child_name), p.child_name, p.sequence, p.item_id, p.entry_type, p.data_type_in_form, coalesce(p.answer_list_id_override, '')
		from panel_items p
		left join loinc_terms child on child.loinc_num = p.child_loinc_num
		where p.parent_loinc_num = ? collate nocase
		order by p.sequence, p.child_name, p.child_loinc_num`, term.LOINCNum)
	if err != nil {
		return fmt.Errorf("load normalized panel items for %s: %w", term.LOINCNum, err)
	}
	defer panelItemRows.Close()
	for panelItemRows.Next() {
		var item TermAccessory
		var sequence int
		var itemID, entryType, dataTypeInForm, answerListIDOverride, panelDisplayName string
		if err := panelItemRows.Scan(&item.Code, &item.Title, &panelDisplayName, &sequence, &itemID, &entryType, &dataTypeInForm, &answerListIDOverride); err != nil {
			return fmt.Errorf("scan normalized panel item for %s: %w", term.LOINCNum, err)
		}
		item.Kind = "panel-child"
		item.Subtitle = entryType
		item.Fields = map[string]string{
			"sequence":             strconv.Itoa(sequence),
			"itemId":               itemID,
			"entryType":            entryType,
			"dataTypeInForm":       dataTypeInForm,
			"answerListIdOverride": answerListIDOverride,
			"panelDisplayName":     panelDisplayName,
		}
		term.Panels = append(term.Panels, item)
	}
	if err := panelItemRows.Err(); err != nil {
		return fmt.Errorf("iterate normalized panel items for %s: %w", term.LOINCNum, err)
	}

	groupRows, err := s.db.QueryContext(ctx, `
		select g.group_id, g.group_name, g.archetype, gt.category, pg.parent_group_id, pg.parent_group
		from group_loinc_terms gt
		join loinc_groups g on g.group_id = gt.group_id
		left join parent_groups pg on pg.parent_group_id = g.parent_group_id
		where gt.loinc_num = ? collate nocase
		order by g.group_name, g.group_id`, term.LOINCNum)
	if err != nil {
		return fmt.Errorf("load normalized group rows for %s: %w", term.LOINCNum, err)
	}
	defer groupRows.Close()
	for groupRows.Next() {
		var item TermAccessory
		var category, parentGroupID, parentGroup string
		if err := groupRows.Scan(&item.Code, &item.Title, &item.Subtitle, &category, &parentGroupID, &parentGroup); err != nil {
			return fmt.Errorf("scan normalized group row for %s: %w", term.LOINCNum, err)
		}
		item.Kind = "group"
		item.Fields = map[string]string{
			"groupId":       item.Code,
			"category":      category,
			"archetype":     item.Subtitle,
			"parentGroupId": parentGroupID,
			"parentGroup":   parentGroup,
		}
		term.Groups = append(term.Groups, item)
	}
	if err := groupRows.Err(); err != nil {
		return fmt.Errorf("iterate normalized group rows for %s: %w", term.LOINCNum, err)
	}

	hierarchyRows, err := s.db.QueryContext(ctx, `
		select cast(n.node_id as text), n.path_key, c.code, c.label, coalesce(cast(n.parent_node_id as text), ''), n.depth, n.subtree_term_count
		from hierarchy_occurrences n
		join hierarchy_concepts c on c.code = n.code
		where c.loinc_num = ? collate nocase
		order by n.path_key`, term.LOINCNum)
	if err != nil {
		return fmt.Errorf("load normalized hierarchy rows for %s: %w", term.LOINCNum, err)
	}
	defer hierarchyRows.Close()
	for hierarchyRows.Next() {
		var item TermAccessory
		var nodeID, conceptCode, parentNodeID string
		var depth, subtreeTermCount int
		if err := hierarchyRows.Scan(&nodeID, &item.Code, &conceptCode, &item.Title, &parentNodeID, &depth, &subtreeTermCount); err != nil {
			return fmt.Errorf("scan normalized hierarchy row for %s: %w", term.LOINCNum, err)
		}
		item.Kind = "hierarchy"
		item.Subtitle = conceptCode
		item.Fields = map[string]string{
			"nodeId":           nodeID,
			"pathKey":          item.Code,
			"conceptCode":      conceptCode,
			"parentNodeId":     parentNodeID,
			"depth":            strconv.Itoa(depth),
			"subtreeTermCount": strconv.Itoa(subtreeTermCount),
		}
		term.Hierarchy = append(term.Hierarchy, item)
	}
	if err := hierarchyRows.Err(); err != nil {
		return fmt.Errorf("iterate normalized hierarchy rows for %s: %w", term.LOINCNum, err)
	}
	return nil
}

func (s *Store) TermRelationships(ctx context.Context, loincNum string) (TermRelationshipGraph, error) {
	key := strings.ToUpper(strings.TrimSpace(loincNum))
	if key == "" {
		return TermRelationshipGraph{}, errors.New("LOINC number is required")
	}
	if graph, ok := s.cache.getGraph(key); ok {
		return graph, nil
	}
	if _, err := s.Term(ctx, key); err != nil {
		return TermRelationshipGraph{}, err
	}

	graph := TermRelationshipGraph{
		LOINCNum:       key,
		OutgoingMapTo:  []MapTo{},
		IncomingMapTo:  []MapTo{},
		SharedConcepts: []RelationshipConcept{},
	}
	outRows, err := s.db.QueryContext(ctx, `select loinc_num, target_loinc_num, comment from loinc_map_to where loinc_num = ? collate nocase order by target_loinc_num`, key)
	if err != nil {
		return TermRelationshipGraph{}, fmt.Errorf("load outgoing MapTo rows for %s: %w", key, err)
	}
	defer outRows.Close()
	for outRows.Next() {
		var item MapTo
		if err := outRows.Scan(&item.LOINC, &item.MapTo, &item.Comment); err != nil {
			return TermRelationshipGraph{}, fmt.Errorf("scan outgoing MapTo row for %s: %w", key, err)
		}
		graph.OutgoingMapTo = append(graph.OutgoingMapTo, item)
	}
	if err := outRows.Err(); err != nil {
		return TermRelationshipGraph{}, fmt.Errorf("iterate outgoing MapTo rows for %s: %w", key, err)
	}

	inRows, err := s.db.QueryContext(ctx, `select loinc_num, target_loinc_num, comment from loinc_map_to where target_loinc_num = ? collate nocase order by loinc_num`, key)
	if err != nil {
		return TermRelationshipGraph{}, fmt.Errorf("load incoming MapTo rows for %s: %w", key, err)
	}
	defer inRows.Close()
	for inRows.Next() {
		var item MapTo
		if err := inRows.Scan(&item.LOINC, &item.MapTo, &item.Comment); err != nil {
			return TermRelationshipGraph{}, fmt.Errorf("scan incoming MapTo row for %s: %w", key, err)
		}
		graph.IncomingMapTo = append(graph.IncomingMapTo, item)
	}
	if err := inRows.Err(); err != nil {
		return TermRelationshipGraph{}, fmt.Errorf("iterate incoming MapTo rows for %s: %w", key, err)
	}

	conceptRows, err := s.db.QueryContext(ctx, `
		select distinct 'part-' || l.link_set as kind, l.part_number,
			coalesce(nullif(p.part_display_name, ''), nullif(l.part_name, ''), p.part_name) as title,
			coalesce(nullif(p.part_type_name, ''), l.part_type_name) as subtitle,
			l.link_set, l.part_type_name, l.property
		from loinc_part_links l
		left join parts p on p.part_number = l.part_number
		where l.loinc_num = ? collate nocase
		order by kind, title, l.part_number
		limit 100`, key)
	if err != nil {
		return TermRelationshipGraph{}, fmt.Errorf("load relationship concepts for %s: %w", key, err)
	}
	defer conceptRows.Close()
	seen := map[string]bool{}
	for conceptRows.Next() {
		var concept RelationshipConcept
		var linkSet, partTypeName, property string
		if err := conceptRows.Scan(&concept.Kind, &concept.Code, &concept.Title, &concept.Subtitle, &linkSet, &partTypeName, &property); err != nil {
			return TermRelationshipGraph{}, fmt.Errorf("scan relationship concept for %s: %w", key, err)
		}
		identity := concept.Kind + "\x00" + concept.Code
		if seen[identity] {
			continue
		}
		seen[identity] = true
		if concept.Code == "" {
			continue
		}
		concept.Fields = map[string]string{
			"linkSet":      linkSet,
			"partTypeName": partTypeName,
			"property":     property,
		}
		if err := s.loadConceptNeighbors(ctx, key, &concept); err != nil {
			return TermRelationshipGraph{}, err
		}
		graph.SharedConcepts = append(graph.SharedConcepts, concept)
	}
	if err := conceptRows.Err(); err != nil {
		return TermRelationshipGraph{}, fmt.Errorf("iterate relationship concepts for %s: %w", key, err)
	}
	s.cache.setGraph(key, graph)
	return graph, nil
}

func (s *Store) loadConceptNeighbors(ctx context.Context, loincNum string, concept *RelationshipConcept) error {
	concept.RelatedTerms = []TermSummary{}
	linkSet := strings.TrimPrefix(concept.Kind, "part-")
	if concept.Kind == linkSet || linkSet == "" {
		return nil
	}
	if err := s.db.QueryRowContext(ctx, `select count(distinct loinc_num)
		from loinc_part_links
		where link_set = ? and part_number = ? collate nocase and loinc_num <> ? collate nocase`,
		linkSet, concept.Code, loincNum).Scan(&concept.RelatedTotal); err != nil {
		return fmt.Errorf("count related terms for %s %s: %w", concept.Kind, concept.Code, err)
	}
	rows, err := s.db.QueryContext(ctx, `select distinct
			t.loinc_num, t.long_common_name, t.short_name, t.display_name, t.status, t.order_obs,
			t.common_test_rank, t.common_order_rank, t.system, t.class, t.scale, t.property
		from loinc_part_links l
		join loinc_terms t on t.loinc_num = l.loinc_num
		where l.link_set = ? and l.part_number = ? collate nocase and l.loinc_num <> ? collate nocase
		order by case when t.common_test_rank > 0 then 0 else 1 end, t.common_test_rank, t.long_common_name
		limit 20`, linkSet, concept.Code, loincNum)
	if err != nil {
		return fmt.Errorf("load related terms for %s %s: %w", concept.Kind, concept.Code, err)
	}
	defer rows.Close()
	for rows.Next() {
		var term TermSummary
		if err := rows.Scan(
			&term.LOINCNum,
			&term.LongCommonName,
			&term.ShortName,
			&term.DisplayName,
			&term.Status,
			&term.OrderObs,
			&term.CommonTestRank,
			&term.CommonOrderRank,
			&term.System,
			&term.Class,
			&term.Scale,
			&term.Property,
		); err != nil {
			return fmt.Errorf("scan related term for %s %s: %w", concept.Kind, concept.Code, err)
		}
		term.UsageTypes = usageTypes(term.OrderObs)
		term.Links = termLinks(term.LOINCNum)
		concept.RelatedTerms = append(concept.RelatedTerms, term)
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("iterate related terms for %s %s: %w", concept.Kind, concept.Code, err)
	}
	return nil
}

var ErrNotFound = errors.New("not found")

// ErrInvalidParam marks a caller error in search parameters (HTTP 400, not 500).
var ErrInvalidParam = errors.New("invalid parameter")

// classTypeCodes maps LOINC CLASSTYPE names to the release's numeric codes.
var classTypeCodes = map[string]string{
	"1": "1", "lab": "1", "laboratory": "1",
	"2": "2", "clinical": "2",
	"3": "3", "attachment": "3", "attachments": "3", "claims": "3",
	"4": "4", "survey": "4", "surveys": "4",
}

// loincCSVRelPath is the release file whose raw copy keeps CLASSTYPE, which the normalized
// loinc_terms table does not store.
const (
	loincCSVRelPath           = "LoincTable/Loinc.csv"
	universalLabOrdersRelPath = "AccessoryFiles/LoincUniversalLabOrdersValueSet/LoincUniversalLabOrdersValueSet.csv"
	radiologyPlaybookRelPath  = "AccessoryFiles/LoincRsnaRadiologyPlaybook/LoincRsnaRadiologyPlaybook.csv"
)

// RadiologyParams maps the radiology filter parameters to RSNA playbook PartTypeNames. Contrast
// is the playbook's Rad.Timing: W, WO, or "WO & W".
var RadiologyParams = map[string]string{
	"radModality":   "Rad.Modality.Modality Type",
	"radSubtype":    "Rad.Modality.Modality Subtype",
	"radRegion":     "Rad.Anatomic Location.Region Imaged",
	"radFocus":      "Rad.Anatomic Location.Imaging Focus",
	"radLaterality": "Rad.Anatomic Location.Laterality",
	"radContrast":   "Rad.Timing",
	"radView":       "Rad.View.View Type",
}

// RadParts collects the radiology filter parameters that get returns into SearchParams.RadParts.
func RadParts(get func(param string) string) map[string]string {
	var parts map[string]string
	for param, partType := range RadiologyParams {
		if value := strings.TrimSpace(get(param)); value != "" {
			if parts == nil {
				parts = map[string]string{}
			}
			parts[partType] = value
		}
	}
	return parts
}

func (s *Store) Facets(ctx context.Context) (Facets, error) {
	if facets, ok := s.cache.getFacets(); ok {
		return facets, nil
	}
	facets := Facets{
		Classes:     map[string]int{},
		Statuses:    map[string]int{},
		Systems:     map[string]int{},
		TimeAspects: map[string]int{},
		Scales:      map[string]int{},
		Methods:     map[string]int{},
		Properties:  map[string]int{},
		OrderObs:    map[string]int{},
	}
	queries := []struct {
		column string
		target map[string]int
	}{
		{"class", facets.Classes},
		{"status", facets.Statuses},
		{"system", facets.Systems},
		{"time_aspect", facets.TimeAspects},
		{"scale", facets.Scales},
		{"method", facets.Methods},
		{"property", facets.Properties},
		{"order_obs", facets.OrderObs},
	}
	for _, query := range queries {
		if err := s.loadFacet(ctx, query.column, query.target); err != nil {
			return Facets{}, err
		}
	}
	s.cache.setFacets(facets)
	return facets, nil
}

func (s *Store) CacheStats() CacheStats {
	return s.cache.stats()
}

func (s *Store) SourceOrganizations(ctx context.Context) ([]SourceOrganization, error) {
	rows, err := s.db.QueryContext(ctx, `select id, copyright_id, name, copyright, terms_of_use, url from source_organizations order by name`)
	if err != nil {
		return nil, fmt.Errorf("load source organizations: %w", err)
	}
	defer rows.Close()
	var items []SourceOrganization
	for rows.Next() {
		var item SourceOrganization
		if err := rows.Scan(&item.ID, &item.CopyrightID, &item.Name, &item.Copyright, &item.TermsOfUse, &item.URL); err != nil {
			return nil, fmt.Errorf("scan source organization: %w", err)
		}
		item.Fields = sourceOrganizationFields(item)
		items = append(items, item)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate source organizations: %w", err)
	}
	return items, nil
}

func sourceOrganizationFields(item SourceOrganization) map[string]string {
	return map[string]string{
		"ID":           item.ID,
		"COPYRIGHT_ID": item.CopyrightID,
		"NAME":         item.Name,
		"COPYRIGHT":    item.Copyright,
		"TERMS_OF_USE": item.TermsOfUse,
		"URL":          item.URL,
	}
}

func (s *Store) BrowseAccessories(ctx context.Context, params AccessoryBrowseParams) (AccessoryBrowseResponse, error) {
	limit := params.Limit
	if limit <= 0 || limit > 100 {
		limit = 50
	}
	offset := params.Offset
	if offset < 0 {
		offset = 0
	}
	kind := strings.TrimSpace(params.Kind)
	query := strings.TrimSpace(params.Query)
	cacheKey := fmt.Sprintf("kind=%s\x00q=%s\x00limit=%d\x00offset=%d", kind, query, limit, offset)
	if response, ok := s.cache.getAccessory(cacheKey); ok {
		return response, nil
	}

	var base string
	var selectSQL string
	var orderBy string
	var args []any
	switch {
	case kind == "" || strings.HasPrefix(kind, "part-"):
		base, selectSQL, orderBy, args = normalizedPartBrowseSQL(kind, query)
	case kind == "answer-list":
		base, selectSQL, orderBy, args = normalizedAnswerListBrowseSQL(query)
	case kind == "group":
		base, selectSQL, orderBy, args = normalizedGroupBrowseSQL(query)
	case kind == "panel-membership":
		base, selectSQL, orderBy, args = normalizedPanelMembershipBrowseSQL(query)
	case kind == "panel-child":
		base, selectSQL, orderBy, args = normalizedPanelChildBrowseSQL(query)
	case kind == "hierarchy":
		base, selectSQL, orderBy, args = normalizedHierarchyBrowseSQL(query)
	default:
		response := AccessoryBrowseResponse{Results: []AccessoryRecord{}, Total: 0, Limit: limit, Offset: offset, HasMore: false, Query: query, Kind: kind, Links: accessoryPageLinks(kind, query, limit, offset, 0)}
		s.cache.setAccessory(cacheKey, response)
		return response, nil
	}

	var total int
	if err := s.db.QueryRowContext(ctx, "select count(*) "+base, args...).Scan(&total); err != nil {
		return AccessoryBrowseResponse{}, fmt.Errorf("count accessory rows: %w", err)
	}
	rows, err := s.db.QueryContext(ctx, selectSQL+" "+base+" "+orderBy+" limit ? offset ?", append(args, limit, offset)...)
	if err != nil {
		return AccessoryBrowseResponse{}, fmt.Errorf("browse accessory rows: %w", err)
	}
	defer rows.Close()
	results := make([]AccessoryRecord, 0, limit)
	for rows.Next() {
		var item AccessoryRecord
		if err := rows.Scan(&item.Kind, &item.LOINCNum, &item.LongCommonName, &item.ShortName, &item.Status, &item.Code, &item.Title, &item.Subtitle); err != nil {
			return AccessoryBrowseResponse{}, fmt.Errorf("scan accessory row: %w", err)
		}
		item.Fields = map[string]string{}
		results = append(results, item)
	}
	if err := rows.Err(); err != nil {
		return AccessoryBrowseResponse{}, fmt.Errorf("iterate accessory rows: %w", err)
	}
	response := AccessoryBrowseResponse{
		Results: results,
		Total:   total,
		Limit:   limit,
		Offset:  offset,
		HasMore: offset+limit < total,
		Query:   query,
		Kind:    kind,
		Links:   accessoryPageLinks(kind, query, limit, offset, total),
	}
	s.cache.setAccessory(cacheKey, response)
	return response, nil
}

func normalizedPartBrowseSQL(kind string, query string) (string, string, string, []any) {
	linkSet := strings.TrimPrefix(kind, "part-")
	where := []string{}
	args := []any{}
	if kind != "" && linkSet != kind {
		where = append(where, "l.link_set = ?")
		args = append(args, strings.ToLower(linkSet))
	}
	if query != "" {
		like := "%" + query + "%"
		where = append(where, `(t.loinc_num like ? collate nocase or t.long_common_name like ? collate nocase or l.part_number like ? collate nocase or l.part_name like ? collate nocase or p.part_display_name like ? collate nocase)`)
		args = append(args, like, like, like, like, like)
	}
	base := `from loinc_part_links l
		join loinc_terms t on t.loinc_num = l.loinc_num
		left join parts p on p.part_number = l.part_number`
	if len(where) > 0 {
		base += " where " + strings.Join(where, " and ")
	}
	selectSQL := `select 'part-' || l.link_set, t.loinc_num, t.long_common_name, t.short_name, t.status,
		l.part_number, coalesce(nullif(p.part_display_name, ''), nullif(l.part_name, ''), p.part_name),
		coalesce(nullif(p.part_type_name, ''), l.part_type_name)`
	return base, selectSQL, `order by l.link_set, l.part_number, t.long_common_name`, args
}

func normalizedAnswerListBrowseSQL(query string) (string, string, string, []any) {
	where, args := accessoryLikeWhere(query, "t.loinc_num", "t.long_common_name", "l.answer_list_id", "a.answer_list_name", "a.answer_list_oid")
	base := `from loinc_answer_list_links l
		join loinc_terms t on t.loinc_num = l.loinc_num
		left join answer_lists a on a.answer_list_id = l.answer_list_id`
	if len(where) > 0 {
		base += " where " + strings.Join(where, " and ")
	}
	selectSQL := `select 'answer-list', t.loinc_num, t.long_common_name, t.short_name, t.status,
		l.answer_list_id, coalesce(nullif(a.answer_list_name, ''), l.answer_list_name), a.answer_list_oid`
	return base, selectSQL, `order by a.answer_list_name, l.answer_list_id, t.long_common_name`, args
}

func normalizedGroupBrowseSQL(query string) (string, string, string, []any) {
	where, args := accessoryLikeWhere(query, "t.loinc_num", "t.long_common_name", "g.group_id", "g.group_name", "g.archetype")
	base := `from group_loinc_terms gt
		join loinc_terms t on t.loinc_num = gt.loinc_num
		join loinc_groups g on g.group_id = gt.group_id`
	if len(where) > 0 {
		base += " where " + strings.Join(where, " and ")
	}
	selectSQL := `select 'group', t.loinc_num, t.long_common_name, t.short_name, t.status,
		g.group_id, g.group_name, g.archetype`
	return base, selectSQL, `order by g.group_name, g.group_id, t.long_common_name`, args
}

func normalizedPanelMembershipBrowseSQL(query string) (string, string, string, []any) {
	where, args := accessoryLikeWhere(query, "child.loinc_num", "child.long_common_name", "parent.loinc_num", "parent.long_common_name", "p.parent_name")
	base := `from panel_items p
		join loinc_terms child on child.loinc_num = p.child_loinc_num
		join loinc_terms parent on parent.loinc_num = p.parent_loinc_num`
	if len(where) > 0 {
		base += " where " + strings.Join(where, " and ")
	}
	selectSQL := `select 'panel-membership', child.loinc_num, child.long_common_name, child.short_name, child.status,
		parent.loinc_num, coalesce(nullif(parent.long_common_name, ''), p.parent_name), p.entry_type`
	return base, selectSQL, `order by p.parent_name, p.sequence, child.long_common_name`, args
}

func normalizedPanelChildBrowseSQL(query string) (string, string, string, []any) {
	where, args := accessoryLikeWhere(query, "parent.loinc_num", "parent.long_common_name", "child.loinc_num", "child.long_common_name", "p.child_name")
	base := `from panel_items p
		join loinc_terms parent on parent.loinc_num = p.parent_loinc_num
		join loinc_terms child on child.loinc_num = p.child_loinc_num`
	if len(where) > 0 {
		base += " where " + strings.Join(where, " and ")
	}
	selectSQL := `select 'panel-child', parent.loinc_num, parent.long_common_name, parent.short_name, parent.status,
		child.loinc_num, coalesce(nullif(child.long_common_name, ''), p.child_name), p.entry_type`
	return base, selectSQL, `order by parent.long_common_name, p.sequence, child.long_common_name`, args
}

func normalizedHierarchyBrowseSQL(query string) (string, string, string, []any) {
	where, args := accessoryLikeWhere(query, "t.loinc_num", "t.long_common_name", "c.code", "c.label", "n.path_key")
	base := `from hierarchy_occurrences n
		join hierarchy_concepts c on c.code = n.code
		join loinc_terms t on t.loinc_num = c.loinc_num`
	if len(where) > 0 {
		base += " where " + strings.Join(where, " and ")
	}
	selectSQL := `select 'hierarchy', t.loinc_num, t.long_common_name, t.short_name, t.status,
		n.path_key, c.label, c.code`
	return base, selectSQL, `order by n.path_key, t.long_common_name`, args
}

func accessoryLikeWhere(query string, columns ...string) ([]string, []any) {
	query = strings.TrimSpace(query)
	if query == "" {
		return nil, nil
	}
	clauses := make([]string, 0, len(columns))
	args := make([]any, 0, len(columns))
	like := "%" + query + "%"
	for _, column := range columns {
		clauses = append(clauses, column+" like ? collate nocase")
		args = append(args, like)
	}
	return []string{"(" + strings.Join(clauses, " or ") + ")"}, args
}

func (s *Store) HierarchyChildren(ctx context.Context, parentCode string, query string, navOnly bool) (HierarchyChildrenResponse, error) {
	parentCode = strings.TrimSpace(parentCode)
	query = strings.TrimSpace(query)
	var rows *sql.Rows
	var err error
	if query != "" {
		like := "%" + query + "%"
		rows, err = s.db.QueryContext(ctx, `
			select cast(n.node_id as text), c.code, c.label, coalesce(cast(n.parent_node_id as text), ''),
				n.path_key, n.subtree_term_count, case when c.node_kind = 'term' then 1 else 0 end,
				(select count(*) from hierarchy_edges e where e.parent_node_id = n.node_id) as child_count
			from hierarchy_occurrences n
			join hierarchy_concepts c on c.code = n.code
			where c.label like ? collate nocase or c.code like ? collate nocase or n.path_key like ? collate nocase
			order by n.subtree_term_count desc, c.label, n.path_key
			limit 100`, like, like, like)
	} else if parentCode == "" {
		rows, err = s.db.QueryContext(ctx, `
			select cast(n.node_id as text), c.code, c.label, coalesce(cast(n.parent_node_id as text), ''),
				n.path_key, n.subtree_term_count, case when c.node_kind = 'term' then 1 else 0 end,
				(select count(*) from hierarchy_edges e where e.parent_node_id = n.node_id) as child_count
			from hierarchy_occurrences n
			join hierarchy_concepts c on c.code = n.code
			where n.parent_node_id is null
			order by n.sequence, n.subtree_term_count desc, c.label
			limit 500`)
	} else {
		parentNodeID, resolveErr := s.resolveHierarchyNodeID(ctx, parentCode)
		if resolveErr != nil {
			return HierarchyChildrenResponse{}, resolveErr
		}
		rows, err = s.db.QueryContext(ctx, `
			select cast(n.node_id as text), c.code, c.label, coalesce(cast(n.parent_node_id as text), ''),
				n.path_key, n.subtree_term_count, case when c.node_kind = 'term' then 1 else 0 end,
				(select count(*) from hierarchy_edges child_edge where child_edge.parent_node_id = n.node_id) as child_count
			from hierarchy_edges edge
			join hierarchy_occurrences n on n.node_id = edge.child_node_id
			join hierarchy_concepts c on c.code = n.code
			where edge.parent_node_id = ?
			order by edge.sequence, n.subtree_term_count desc, c.label
			limit 500`, parentNodeID)
	}
	if err != nil {
		return HierarchyChildrenResponse{}, fmt.Errorf("load hierarchy children: %w", err)
	}
	defer rows.Close()
	items, err := scanHierarchyNodes(rows)
	if err != nil {
		return HierarchyChildrenResponse{}, err
	}
	return HierarchyChildrenResponse{
		ParentNodeID: parentCode,
		ParentCode:   parentCode,
		Query:        query,
		Results:      items,
		Links:        hierarchyChildrenLinks(parentCode),
	}, nil
}

func scanHierarchyNodes(rows *sql.Rows) ([]HierarchyNode, error) {
	items := []HierarchyNode{}
	for rows.Next() {
		var item HierarchyNode
		var isTerm int
		if err := rows.Scan(&item.NodeID, &item.Code, &item.Label, &item.ParentNodeID, &item.PathKey, &item.TermCount, &isTerm, &item.ChildCount); err != nil {
			return nil, fmt.Errorf("scan hierarchy child: %w", err)
		}
		item.ParentCode = item.ParentNodeID
		item.Path = item.PathKey
		item.IsTerm = isTerm != 0
		item.HasChildren = item.ChildCount > 0
		item.Links = hierarchyNodeLinks(item.NodeID)
		items = append(items, item)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate hierarchy children: %w", err)
	}
	return items, nil
}

func (s *Store) resolveHierarchyNodeID(ctx context.Context, key string) (string, error) {
	key = strings.TrimSpace(key)
	if key == "" {
		return "", nil
	}
	if _, err := strconv.Atoi(key); err == nil {
		return key, nil
	}
	var nodeID string
	err := s.db.QueryRowContext(ctx, `
		select cast(n.node_id as text)
		from hierarchy_occurrences n
		where n.path_key = ? collate nocase or n.code = ? collate nocase
		order by n.depth, n.path_key
		limit 1`, key, key).Scan(&nodeID)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return "", ErrNotFound
		}
		return "", fmt.Errorf("resolve hierarchy node %s: %w", key, err)
	}
	return nodeID, nil
}

func (s *Store) loadFacet(ctx context.Context, column string, target map[string]int) error {
	rows, err := s.db.QueryContext(ctx, fmt.Sprintf(
		`select %s, count(*) from loinc_terms where %s <> '' group by %s order by count(*) desc, %s limit 500`,
		column,
		column,
		column,
		column,
	))
	if err != nil {
		return fmt.Errorf("load facet %s: %w", column, err)
	}
	defer rows.Close()
	for rows.Next() {
		var value string
		var count int
		if err := rows.Scan(&value, &count); err != nil {
			return fmt.Errorf("scan facet %s: %w", column, err)
		}
		target[value] = count
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("iterate facet %s: %w", column, err)
	}
	return nil
}

func filterClauses(params SearchParams, alias string) ([]string, []any) {
	var where []string
	var args []any
	add := func(column string, value string) {
		value = strings.TrimSpace(value)
		if value == "" {
			return
		}
		where = append(where, fmt.Sprintf("%s.%s = ?", alias, column))
		args = append(args, value)
	}
	addMany := func(column string, single string, values []string) {
		seen := map[string]bool{}
		filtered := make([]string, 0, len(values)+1)
		for _, value := range append([]string{single}, values...) {
			value = strings.TrimSpace(value)
			if value == "" || seen[value] {
				continue
			}
			seen[value] = true
			filtered = append(filtered, value)
		}
		if len(filtered) == 0 {
			return
		}
		if len(filtered) == 1 {
			add(column, filtered[0])
			return
		}
		placeholders := strings.TrimRight(strings.Repeat("?,", len(filtered)), ",")
		where = append(where, fmt.Sprintf("%s.%s in (%s)", alias, column, placeholders))
		for _, value := range filtered {
			args = append(args, value)
		}
	}
	addMany("class", params.Class, params.Classes)
	if component := strings.TrimSpace(params.Component); component != "" {
		if params.ComponentFamily {
			where = append(where, fmt.Sprintf("(%[1]s.component = ? collate nocase or substr(%[1]s.component, 1, ?) = ? collate nocase)", alias))
			args = append(args, component, len([]rune(component))+1, component+"/")
		} else {
			where = append(where, alias+".component = ? collate nocase")
			args = append(args, component)
		}
	}
	for _, num := range params.PanelContains {
		if num = strings.TrimSpace(num); num != "" {
			where = append(where, fmt.Sprintf("exists (select 1 from panel_items pc where pc.parent_loinc_num = %s.loinc_num and pc.child_loinc_num = ? collate nocase)", alias))
			args = append(args, num)
		}
	}
	if len(params.LOINCNums) > 0 {
		placeholders := strings.TrimRight(strings.Repeat("?,", len(params.LOINCNums)), ",")
		where = append(where, fmt.Sprintf("%s.loinc_num in (%s)", alias, placeholders))
		for _, num := range params.LOINCNums {
			args = append(args, num)
		}
	}
	add("system", params.System)
	add("property", params.Property)
	statusValues, explicitStatus := normalizedStatusValues(params.Status, params.Statuses)
	if !explicitStatus {
		// Hide deprecated (and legacy INACTIVE) terms unless a status is asked for, e.g.
		// status=DEPRECATED or status=*.
		where = append(where, fmt.Sprintf("%s.status not in (?, ?)", alias))
		args = append(args, "DEPRECATED", "INACTIVE")
	} else if len(statusValues) == 1 {
		where = append(where, fmt.Sprintf("%s.status = ?", alias))
		args = append(args, statusValues[0])
	} else if len(statusValues) > 1 {
		placeholders := strings.TrimRight(strings.Repeat("?,", len(statusValues)), ",")
		where = append(where, fmt.Sprintf("%s.status in (%s)", alias, placeholders))
		for _, value := range statusValues {
			args = append(args, value)
		}
	}
	addMany("time_aspect", params.TimeAspect, params.TimeAspects)
	addMany("scale", params.Scale, params.Scales)
	addMany("method", params.Method, params.Methods)
	addMany("order_obs", params.OrderObs, params.OrderObsValues)
	switch strings.ToLower(strings.TrimSpace(params.UsageType)) {
	case "observation", "test":
		where = append(where, fmt.Sprintf("%s.order_obs in ('Observation', 'Both')", alias))
	case "order":
		where = append(where, fmt.Sprintf("%s.order_obs in ('Order', 'Both')", alias))
	}
	return where, args
}

func normalizedStatusValues(single string, values []string) ([]string, bool) {
	seen := map[string]bool{}
	filtered := make([]string, 0, len(values)+1)
	for _, value := range append([]string{single}, values...) {
		value = strings.ToUpper(strings.TrimSpace(value))
		if value == "" {
			continue
		}
		if value == "*" {
			return nil, true
		}
		if seen[value] {
			continue
		}
		seen[value] = true
		filtered = append(filtered, value)
	}
	if len(filtered) == 0 {
		return nil, false
	}
	return filtered, true
}

func NormalizeTermListParams(params SearchParams) SearchParams {
	params.Query = strings.TrimSpace(params.Query)
	params.UsageType = normalizeChoice(params.UsageType, "any")
	params.RankMode = normalizeRankMode(params.RankMode)
	if strings.TrimSpace(params.Sort) == "" {
		if params.Query != "" {
			params.Sort = "relevance"
		} else {
			params.Sort = "usage"
		}
	} else {
		params.Sort = normalizeChoice(params.Sort, "relevance")
	}
	switch params.Sort {
	case "relevance", "usage", "alpha":
	default:
		params.Sort = "relevance"
	}
	if params.Limit <= 0 {
		params.Limit = 25
	}
	maxLimit := 100
	if params.MaxLimit > maxLimit {
		maxLimit = params.MaxLimit
	}
	if params.Limit > maxLimit {
		params.Limit = maxLimit
	}
	if params.Offset < 0 {
		params.Offset = 0
	}
	return params
}

func normalizeChoice(value string, fallback string) string {
	value = strings.ToLower(strings.TrimSpace(value))
	if value == "" {
		return fallback
	}
	return value
}

func normalizeRankMode(value string) string {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "order", "orders":
		return "order"
	case "observation", "test", "tests":
		return "observation"
	default:
		return "observation"
	}
}

func termRankColumn(rankMode string) string {
	if normalizeRankMode(rankMode) == "order" {
		return "common_order_rank"
	}
	return "common_test_rank"
}

func termOrderClause(sortMode string, rankColumn string, hasFTS bool) string {
	usageOrder := fmt.Sprintf("case when t.%s > 0 then 0 else 1 end, t.%s, t.long_common_name, t.loinc_num", rankColumn, rankColumn)
	switch strings.ToLower(strings.TrimSpace(sortMode)) {
	case "alpha":
		return "order by t.long_common_name, t.loinc_num"
	case "usage":
		return "order by " + usageOrder
	case "relevance":
		if hasFTS {
			return "order by rank, " + usageOrder
		}
		return "order by " + usageOrder
	default:
		return "order by " + usageOrder
	}
}

func usageTypes(orderObs string) []string {
	switch strings.ToLower(strings.TrimSpace(orderObs)) {
	case "both":
		return []string{"order", "observation"}
	case "order":
		return []string{"order"}
	case "observation":
		return []string{"observation"}
	default:
		return []string{}
	}
}

func termLinks(loincNum string) Links {
	escaped := url.PathEscape(loincNum)
	return Links{
		"self":             "/api/v1/terms/" + escaped,
		"fit":              "/api/v1/terms/" + escaped + "/fit",
		"relationships":    "/api/v1/terms/" + escaped + "/relationships",
		"answerLists":      "/api/v1/terms/" + escaped + "/answer-lists",
		"panelMemberships": "/api/v1/terms/" + escaped + "/panel-memberships",
		"copyright":        "/api/v1/terms/" + escaped + "/copyright",
	}
}

func hierarchyNodeLinks(nodeID string) Links {
	escaped := url.PathEscape(nodeID)
	return Links{
		"self":     "/api/v1/hierarchy/nodes/" + escaped,
		"parents":  "/api/v1/hierarchy/nodes/" + escaped + "/parents",
		"children": "/api/v1/hierarchy/nodes/" + escaped + "/children",
		"terms":    "/api/v1/hierarchy/nodes/" + escaped + "/terms",
	}
}

func hierarchyChildrenLinks(parentNodeID string) Links {
	if strings.TrimSpace(parentNodeID) == "" {
		return Links{"self": "/api/v1/hierarchy/roots"}
	}
	return Links{"self": "/api/v1/hierarchy/nodes/" + url.PathEscape(parentNodeID) + "/children"}
}

func termListPageLinks(path string, params SearchParams, total int) Links {
	params = NormalizeTermListParams(params)
	links := Links{"self": termListURL(path, params, params.Offset)}
	if params.Offset+params.Limit < total {
		links["next"] = termListURL(path, params, params.Offset+params.Limit)
	}
	if params.Offset > 0 {
		prev := params.Offset - params.Limit
		if prev < 0 {
			prev = 0
		}
		links["prev"] = termListURL(path, params, prev)
	}
	return links
}

func termListURL(path string, params SearchParams, offset int) string {
	values := url.Values{}
	if params.Query != "" {
		values.Set("q", params.Query)
	}
	if params.Class != "" {
		values.Set("class", params.Class)
	}
	for _, status := range append([]string{params.Status}, params.Statuses...) {
		if strings.TrimSpace(status) != "" {
			values.Add("status", status)
		}
	}
	if params.UsageType != "" && params.UsageType != "any" {
		values.Set("usageType", params.UsageType)
	}
	if params.RankMode != "" {
		values.Set("rankMode", params.RankMode)
	}
	if params.Sort != "" {
		values.Set("sort", params.Sort)
	}
	if params.System != "" {
		values.Set("system", params.System)
	}
	if params.Property != "" {
		values.Set("property", params.Property)
	}
	if params.RankedOnly {
		values.Set("rankedOnly", "true")
	}
	if params.HierarchyNodeID != "" {
		values.Set("hierarchyNodeId", params.HierarchyNodeID)
	}
	values.Set("limit", strconv.Itoa(params.Limit))
	values.Set("offset", strconv.Itoa(offset))
	if encoded := values.Encode(); encoded != "" {
		return path + "?" + encoded
	}
	return path
}

func accessoryPageLinks(kind string, query string, limit int, offset int, total int) Links {
	values := url.Values{}
	if kind != "" {
		values.Set("kind", kind)
	}
	if query != "" {
		values.Set("q", query)
	}
	values.Set("limit", strconv.Itoa(limit))
	values.Set("offset", strconv.Itoa(offset))
	self := "/api/v1/accessories?" + values.Encode()
	links := Links{"self": self}
	if offset+limit < total {
		values.Set("offset", strconv.Itoa(offset+limit))
		links["next"] = "/api/v1/accessories?" + values.Encode()
	}
	return links
}

func firstNonBlank(values ...string) string {
	for _, value := range values {
		if strings.TrimSpace(value) != "" {
			return strings.TrimSpace(value)
		}
	}
	return ""
}

func containsValue(values []string, needle string) bool {
	for _, value := range values {
		if strings.EqualFold(strings.TrimSpace(value), needle) {
			return true
		}
	}
	return false
}

var ftsTokenRegexp = regexp.MustCompile(`[[:alnum:]]+`)
var loincNumberRegexp = regexp.MustCompile(`^\d+-\d+$`)

// stopWords never narrow a LOINC search. Every search term is ANDed, so "glucose for blood" would
// otherwise require "for", and "potassium test" would match only the odd terms that say "test".
// Two kinds: English function words, and generic request words that name no analyte, specimen,
// or method ("routine", "examination", "test", "level"). Deliberately excludes "a" (Hepatitis
// A), "no" (an answer value), and the Lucene operators "and"/"or"/"not".
var stopWords = map[string]bool{
	"an": true, "as": true, "at": true, "by": true, "for": true, "from": true, "in": true,
	"into": true, "is": true, "of": true, "on": true, "per": true, "the": true, "to": true,
	"via": true, "with": true,
	"routine": true, "examination": true, "exam": true, "test": true, "tests": true,
	"level": true, "levels": true, "estimation": true, "analysis": true, "study": true,
	"assay": true, "investigation": true, "report": true,
}

// IsStopWord reports whether word is dropped from free-text searches.
func IsStopWord(word string) bool {
	return stopWords[strings.ToLower(word)]
}

// requestSynonyms replace shorthand that clinical requests use but LOINC's names and related
// names don't with an FTS5 expression for the LOINC wording. The shorthand is replaced, not kept
// as an alternative: its own prefix matches are the problem ("esr*" hits the ESR1 gene, "pcv*"
// penciclovir, "dc*" dozens of unrelated terms). Entries were checked against the 2.82 release by
// a lab-compendium mapping run. Left out: "tlc" (thin-layer chromatography in LOINC), "ast"
// (asthma), "dlc" (dLCX).
var requestSynonyms = map[string]string{
	"usg":        `us`,                                           // ultrasound: LOINC says "US"
	"blood":      `blood OR blood* OR serum OR plasma`,           // Indian labs say "Blood" for serum tests; ranked below true blood terms
	"ncct":       `ct AND "wo contrast"`,                         // non-contrast CT ("wo contrast" skips "WO and W contrast")
	"nect":       `ct AND "wo contrast"`,                         // non-enhanced CT
	"cect":       `ct AND "w contrast"`,                          // contrast-enhanced CT
	"wcontrast":  `"w contrast"`,                                 // "with contrast", rewritten before tokenizing (withContrastPhrase)
	"esr":        `"sed rat" OR "sedimentation rate"`,            // not the ESR1 gene
	"pcv":        `hematocrit`,                                   // packed cell volume
	"dc":         `differential AND count`,                       // differential (leukocyte) count
	"mp":         `"malaria parasite" OR plasmodium`,             // malaria parasite smear
	"lft":        `"liver function" OR "hepatic function"`,       // liver function panel
	"rft":        `"renal function"`,                             // renal function panel ("kidney function" also hits NM kidney scans)
	"kft":        `"renal function"`,                             // kidney function panel ("kidney function" also hits NM kidney scans)
	"widal":      `"salmonella typhi" OR "salmonella paratyphi"`, // Widal = Salmonella Typhi antibodies, not Rickettsia typhi
	"fungal":     `fungal OR fungal* OR fungus`,                  // LOINC names cultures "Fungus"
	"sugar":      `sugar OR glucose`,                             // "blood sugar"
	"phosphorus": `phosphorus OR phosphate`,                      // LOINC names serum phosphorus "Phosphate"
	"ict":        `"indirect antiglobulin"`,                      // indirect Coombs; "ict*" hits "icteric"
	"lgm":        `igm`,                                          // OCR/typing slip for IgM
	"ada":        `"adenosine deaminase"`,                        // the enzyme (TB effusions), not the ADA gene
	"dct":        `"direct antiglobulin"`,                        // direct Coombs
	"egfr":       `"glomerular filtration rate" OR egfr`,         // estimated GFR (kidney) first; "egfr mutation" still finds the gene
	"spo2":       `"oxygen saturation"`,                          // pulse-oximetry SpO2, not the SpO2 waveform device terms
}

// leadingSerumInitial is the "S." that Indian lab test masters put before serum tests ("S. Creatinine",
// "S Sodium"). As a word, "s*" prefix-matches half of LOINC (GFR ranked above creatinine), so a
// leading lone S is dropped. It is not read as "serum": "S. aureus" and "S. typhi" are organisms,
// and "Protein S" keeps its S because only a leading one is dropped.
var leadingSerumInitial = regexp.MustCompile(`(?i)^\s*s\.?\s+(\S)`)

// withContrastPhrase is "with contrast" in a radiology request: "with" is a stop word, so the bare
// "contrast" left over matched "WO contrast" as well. It becomes the wcontrast synonym ("W contrast").
var withContrastPhrase = regexp.MustCompile(`(?i)\bwith\s+(iv\s+)?contrast\b`)

func dropLeadingSerumInitial(query string) string {
	return leadingSerumInitial.ReplaceAllString(query, "$1")
}

// synonymsUsed reports which requestSynonyms a query triggered, as "usg→us".
func synonymsUsed(query string) []string {
	var used []string
	for _, token := range DropStopWords(ftsTokenRegexp.FindAllString(strings.ToLower(query), -1)) {
		if synonym, ok := requestSynonyms[token]; ok {
			label := token
			if token == "wcontrast" {
				label = "with contrast"
			}
			used = append(used, label+"→"+strings.ReplaceAll(synonym, `"`, ""))
		}
	}
	return used
}

// ignoredWords lists the query's stop and generic words that DropStopWords removes (none when
// nothing else would be left, since they are then kept).
func ignoredWords(query string) []string {
	tokens := ftsTokenRegexp.FindAllString(strings.ToLower(query), -1)
	if len(DropStopWords(tokens)) == len(tokens) {
		return nil
	}
	var ignored []string
	for _, token := range tokens {
		if IsStopWord(token) {
			ignored = append(ignored, token)
		}
	}
	return ignored
}

// DropStopWords removes stop words from tokens unless that would leave none.
func DropStopWords(tokens []string) []string {
	kept := make([]string, 0, len(tokens))
	for _, token := range tokens {
		if !IsStopWord(token) {
			kept = append(kept, token)
		}
	}
	if len(kept) == 0 {
		return tokens
	}
	return kept
}

func makeFTSQuery(query string) string {
	return strings.Join(ftsTerms(query), " AND ")
}

// Relevance blends the text match with how the term is used, so a query finds the common test
// rather than any term sharing its words. Lower is better, like bm25. Each prior is subtracted or
// added in bm25 units:
//   - popularity: up to relevancePopularityWeight for the most-used terms, decaying with the
//     common rank (rank 7 ~ 7.7, rank 69 ~ 5.9, rank 161 ~ 4.4, rank 617 ~ 1.9, unranked 0);
//   - status: DISCOURAGED and TRIAL terms are pushed down (deprecated ones are hidden by default);
//   - panels: a panel ranks below single tests unless the query asks for a panel.
//
// ponytail: weights tuned by hand against the mapper probe queries in ranking_eval_test.go; retune
// there if a labelled query set grows.
const (
	relevancePopularityWeight = 8.0
	relevancePopularityScale  = 200.0
	relevanceDiscouraged      = 6.0
	relevanceTrial            = 4.0
	relevancePanel            = 5.0
	// relevanceCLCI is the Common Lab Codes for India prior: India-curated, so a peer of the
	// US-derived popularity boost.
	relevanceCLCI = 8.0
	// relevanceBloodAlternate pushes Serum/Plasma terms, which "blood" also matches (Indian labs
	// say "Blood" for serum tests), below terms whose system really is blood.
	relevanceBloodAlternate = 4.0
)

// relevanceRankExpr formats every weight with %f: %g would print 200.0 as "200" and make SQLite
// divide integers (161/200 = 0), giving every ranked term the same boost.
func relevanceRankExpr(rankColumn string, wantsPanel, wantsBlood bool) string {
	expr := fmt.Sprintf(`bm25(loinc_terms_fts, %s)
		- %f * (case when t.%s > 0 then 1.0 / (1.0 + t.%s / %f) else 0 end)
		+ (case t.status when 'DISCOURAGED' then %f when 'TRIAL' then %f else 0 end)`,
		ftsColumnWeights, relevancePopularityWeight, rankColumn, rankColumn, relevancePopularityScale,
		relevanceDiscouraged, relevanceTrial)
	if !wantsPanel {
		expr += fmt.Sprintf(`
		+ (case when exists (select 1 from panel_items p where p.parent_loinc_num = t.loinc_num collate nocase) then %f else 0 end)`, relevancePanel)
	}
	if list := clciInList(); list != "" {
		expr += fmt.Sprintf(`
		- (case when t.loinc_num in %s then %f else 0 end)`, list, relevanceCLCI)
	}
	if wantsBlood {
		expr += fmt.Sprintf(`
		+ (case when t.system like '%%bld%%' then 0 else %f end)`, relevanceBloodAlternate)
	}
	return expr
}

// queryHasWord reports whether the query contains word as a whole token.
func queryHasWord(query, word string) bool {
	for _, token := range ftsTokenRegexp.FindAllString(strings.ToLower(query), -1) {
		if token == word {
			return true
		}
	}
	return false
}

// queryWantsPanel reports whether the query asks for a panel, so panels are not demoted.
func queryWantsPanel(query string) bool {
	for _, word := range ftsTokenRegexp.FindAllString(strings.ToLower(query), -1) {
		switch word {
		case "panel", "pnl", "panels", "battery", "profile", "lft", "rft", "kft":
			return true
		}
	}
	return false
}

// ftsColumnWeights weights bm25 per loinc_terms_fts column (loinc_num, long_common_name,
// short_name, component, related_names, consumer_name, definition, display_name, system, property,
// scale, method, class): a word in the name, component, or synonyms outranks one buried in a long
// definition.
// ponytail: hand-picked weights, not tuned against a labelled query set; tune if one appears.
const ftsColumnWeights = `10.0, 5.0, 3.0, 6.0, 2.0, 2.0, 0.3, 4.0, 2.0, 1.0, 1.0, 1.0, 0.5`

func ftsTerms(query string) []string {
	tokens := DropStopWords(ftsTokenRegexp.FindAllString(strings.ToLower(query), -1))
	if len(tokens) == 0 {
		return nil
	}
	parts := make([]string, 0, len(tokens))
	for _, token := range tokens {
		if len(token) == 1 {
			parts = append(parts, token)
			continue
		}
		// The prefix finds longer words ("gluc" -> glucose); the exact token also matching makes a
		// whole-word hit, such as an abbreviation like "crp" in the synonyms, score higher.
		if synonym, ok := requestSynonyms[token]; ok {
			parts = append(parts, "("+synonym+")")
			continue
		}
		parts = append(parts, "("+token+" OR "+token+"*)")
	}
	return parts
}
