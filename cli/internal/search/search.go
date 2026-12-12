package search

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"math"
	"strconv"
	"strings"

	"github.com/altlimit/altengine/cli/internal/common"
)

// SortSpec is one sort key. Default is the value for a document without the field: a
// string sorts an atom field, a number a number/date field; omitted, the schema decides.
type SortSpec struct {
	Expr string `json:"expr"`
	// Desc is a pointer because absent and false differ, as hosted: rank sorts
	// descending unless desc is false; a field sorts ascending unless desc is true.
	Desc    *bool `json:"desc"`
	Default any   `json:"default"`
}

// Refinement is a facet refinement (atom value or number range).
type Refinement struct {
	Name  string   `json:"name"`
	Value string   `json:"value"`
	Min   *float64 `json:"min"`
	Max   *float64 `json:"max"`
}

// SnippetReq requests highlighted match context for a result. Mirrors the hosted
// API's `snippet` block: max_tokens is a TOKEN count (not chars), clamped 1..64.
type SnippetReq struct {
	Fields    []string `json:"fields"`
	MaxTokens int      `json:"max_tokens"`
	PreTag    string   `json:"pre_tag"`
	PostTag   string   `json:"post_tag"`
	Ellipsis  string   `json:"ellipsis"`
}

// CollapseReq requests field collapsing (distinct): keep the top `limit` docs per
// distinct value of `field` (an atom or number field). Default limit 1, clamped 1..10.
type CollapseReq struct {
	Field string `json:"field"`
	Limit int    `json:"limit"`
}

// SearchRequest mirrors the hosted search request body.
type SearchRequest struct {
	Query             string       `json:"query"`
	Limit             *int         `json:"limit"` // nil = 20; 0 = counts and facets only
	Offset            int          `json:"offset"`
	Cursor            string       `json:"cursor"`
	IDsOnly           bool         `json:"ids_only"`
	ReturnedFields    []string     `json:"returned_fields"`
	Sort              []SortSpec   `json:"sort"`
	SortLimit         int          `json:"sort_limit"`
	Scorer            string       `json:"scorer"`
	FacetDiscover     int          `json:"facet_discover"`
	FacetValueLimit   int          `json:"facet_value_limit"`
	Facets            []string     `json:"facets"`
	FacetRefinements  []Refinement `json:"facet_refinements"`
	FacetDepth        int          `json:"facet_depth"`
	TotalHitsAccuracy int          `json:"total_hits_accuracy"`
	Snippet           *SnippetReq  `json:"snippet"`
	Collapse          *CollapseReq `json:"collapse"`
}

type SearchResult struct {
	ID       string            `json:"id"`
	Rank     int64             `json:"rank"`
	Document *Document         `json:"document,omitempty"`
	Snippet  map[string]string `json:"snippet,omitempty"`
}

type FacetValue struct {
	Value string   `json:"value"`
	Count int      `json:"count"`
	Min   *float64 `json:"min,omitempty"`
	Max   *float64 `json:"max,omitempty"`
}

type FacetResult struct {
	Name   string       `json:"name"`
	Type   string       `json:"type"`
	Values []FacetValue `json:"values"`
}

type SearchResponse struct {
	TotalHits      int            `json:"total_hits"`
	TotalHitsExact bool           `json:"total_hits_exact"`
	Returned       int            `json:"returned"`
	Results        []SearchResult `json:"results"`
	Cursor         *string        `json:"cursor,omitempty"`
	Facets         []FacetResult  `json:"facets,omitempty"`
	RuleData       []any          `json:"rule_data,omitempty"`
	Usage          CallUsage      `json:"usage"`
}

// CallUsage has the hosted response's fields. The emulator meters nothing, so it is always zero.
type CallUsage struct {
	Queries     int `json:"queries"`
	Reads       int `json:"reads"`
	RowsWritten int `json:"rows_written"`
}

func clamp(v, def, max int) int {
	if v <= 0 {
		return def
	}
	if v > max {
		return max
	}
	return v
}

// Search executes a search request against an index.
func (s *Store) Search(indexName string, req SearchRequest) (*SearchResponse, error) {
	ix, err := s.getIndex(indexName)
	if err != nil {
		return nil, err
	}
	if ix == nil {
		return nil, common.NotFound("index not found")
	}
	set, err := ix.Compile(req.Query)
	if err != nil {
		return nil, err
	}

	// Field collapsing is validated up front (fast 400 on a bad field/combo) and, when
	// present, replaces the page query below with a group-by-value window.
	var collapse *collapsePlan
	if req.Collapse != nil {
		schema, err := ix.schemaTypes()
		if err != nil {
			return nil, err
		}
		collapse, err = planCollapse(&req, schema)
		if err != nil {
			return nil, err
		}
	}

	// Base matched set + args.
	var matchedSQL string
	var matchedArgs []any
	if set == nil {
		matchedSQL = fmt.Sprintf("SELECT doc_id FROM %s_docs", ix.prefix)
	} else {
		matchedSQL = set.sql
		matchedArgs = set.args
	}

	// Facet refinements: same-name OR, different-name AND.
	groups := map[string][]Refinement{}
	var order []string
	for _, r := range req.FacetRefinements {
		if _, ok := groups[r.Name]; !ok {
			order = append(order, r.Name)
		}
		groups[r.Name] = append(groups[r.Name], r)
	}
	for _, name := range order {
		var ors []string
		var args []any
		for _, r := range groups[name] {
			if r.Min != nil || r.Max != nil {
				lo, hi := -1e308, 1e308
				if r.Min != nil {
					lo = *r.Min
				}
				if r.Max != nil {
					hi = *r.Max
				}
				ors = append(ors, "(num_val >= ? AND num_val < ?)")
				args = append(args, lo, hi)
			} else {
				ors = append(ors, "(text_val = ?)")
				args = append(args, r.Value)
			}
		}
		grp := fmt.Sprintf("SELECT doc_id FROM %s_facets WHERE name=? AND (%s)", ix.prefix, strings.Join(ors, " OR "))
		gargs := append([]any{name}, args...)
		matchedSQL = "SELECT doc_id FROM (" + matchedSQL + ") INTERSECT " + grp
		matchedArgs = append(matchedArgs, gargs...)
	}

	// Query rules: hides and pinned ids are removed from the NATURAL set (count, page and
	// facets all see the exclusion — hides disappear entirely, pins are spliced back in at
	// their positions below). Rules match the RAW query, before synonym expansion.
	applied := matchRules(s.rules, req.Query)
	if len(applied.Hide) > 0 || len(applied.Pins) > 0 {
		exclude := append([]string{}, applied.Hide...)
		for _, p := range applied.Pins {
			exclude = append(exclude, p.ID)
		}
		matchedSQL, matchedArgs = excludeIDs(matchedSQL, matchedArgs, exclude)
	}

	// total_hits with accuracy cap.
	accuracy := clamp(req.TotalHitsAccuracy, 20, 10000)
	var counted int
	countSQL := fmt.Sprintf("SELECT count(*) FROM (SELECT doc_id FROM (%s) LIMIT %d)", matchedSQL, accuracy+1)
	if err := s.db.QueryRow(countSQL, matchedArgs...).Scan(&counted); err != nil {
		return nil, err
	}
	total := counted
	exact := true
	if counted > accuracy {
		total = accuracy
		exact = false
	}

	// Pagination: `offset` stays capped at 1000 (App Engine parity), while `cursor`
	// uses v2 keyset pagination with no depth cap.
	limit := 20
	if req.Limit != nil {
		if *req.Limit < 0 {
			return nil, common.BadRequest("limit must be a non-negative number")
		}
		limit = min(*req.Limit, 1000)
	}
	sortLimit := clamp(req.SortLimit, collapseSortLimit, 10000)

	var (
		hasCursor bool
		decoded   *decodedCursor
		pos       int
		prevAfter *keysetAfter
	)
	if req.Cursor != "" {
		var err error
		decoded, err = decodeSearchCursor(req.Cursor)
		if err != nil {
			return nil, err
		}
		hasCursor = true
	} else {
		pos = req.Offset
		if pos < 0 {
			pos = 0
		}
		if pos > 1000 {
			pos = 1000
		}
	}

	// Resolve effective sort plan (and validate sort defaults even when limit == 0).
	var sp *sortPlan
	if collapse != nil {
		sp = &sortPlan{
			effKeys: []effSortKey{{kind: sortKindRank, desc: true}},
		}
	} else {
		var err error
		sp, err = ix.buildSortPlan(req.Sort)
		if err != nil {
			return nil, err
		}
	}

	// Resolve live pins (if any) before deciding natural pagination state.
	var (
		pinResults []SearchResult
		livePins   []RulePin
	)
	if len(applied.Pins) > 0 {
		var err error
		pinResults, livePins, err = ix.fetchPinned(s, applied.Pins)
		if err != nil {
			return nil, err
		}
		// Resolve duplicate pin positions monotonically, matching hosted resolvePositions.
		nextFree := 0
		for i := range livePins {
			if livePins[i].Pos < nextFree {
				livePins[i].Pos = nextFree
			}
			nextFree = livePins[i].Pos + 1
		}
		if req.IDsOnly {
			for i := range pinResults {
				pinResults[i].Document = nil
			}
		}
	}

	hasPins := len(applied.Pins) > 0
	if hasCursor {
		if hasPins {
			if decoded.pos == nil {
				return nil, common.BadRequest("invalid cursor")
			}
			pos = *decoded.pos
			prevAfter = decoded.after
		} else {
			if decoded.after == nil {
				return nil, common.BadRequest("invalid cursor")
			}
			prevAfter = decoded.after
		}
	}
	if prevAfter != nil {
		if err := validateAfterForSort(prevAfter, sp.effKeys); err != nil {
			return nil, err
		}
	}

	// Compute the natural fetch window (taking pinned slots into account when rules pin docs).
	var (
		inWindow     []int // indices into livePins / pinResults
		fetchLimit   = limit
		fetchOffset  = pos
		naturalLimit = limit
	)
	if hasPins {
		before := 0
		for i, p := range livePins {
			if p.Pos < pos {
				before++
			} else if p.Pos < pos+limit {
				inWindow = append(inWindow, i)
			}
		}
		if hasCursor {
			fetchOffset = 0
		} else {
			fetchOffset = max(0, pos-before)
			if fetchOffset > 1000 {
				fetchOffset = 1000
			}
		}
		naturalLimit = max(0, limit-len(inWindow))
		if limit > 0 {
			fetchLimit = max(1, naturalLimit)
		} else {
			fetchLimit = 0
		}
	}

	// `limit: 0` asks for counts and facets only, as hosted: no page query runs.
	var (
		naturalRows []SearchResult
		naturalKeys [][]any
		naturalMore bool
	)
	if fetchLimit > 0 {
		matchAll := set == nil && len(req.FacetRefinements) == 0 && len(applied.Hide) == 0 && len(applied.Pins) == 0
		var err error
		naturalRows, naturalKeys, naturalMore, err = ix.runPageQuery(
			s, matchedSQL, matchedArgs, matchAll, collapse, sp, sortLimit, fetchLimit, fetchOffset, prevAfter, req,
		)
		if err != nil {
			return nil, err
		}
	}

	var results []SearchResult
	var cursor *string
	if hasPins {
		total += len(livePins)
		pinByPos := make(map[int]SearchResult, len(inWindow))
		for _, idx := range inWindow {
			pinByPos[livePins[idx].Pos] = pinResults[idx]
		}
		results = make([]SearchResult, 0, limit)
		emitted := make(map[string]bool, len(inWindow))
		ni := 0
		for k := pos; k < pos+limit; k++ {
			if pr, ok := pinByPos[k]; ok {
				results = append(results, pr)
				emitted[pr.ID] = true
				continue
			}
			if ni < len(naturalRows) {
				results = append(results, naturalRows[ni])
				ni++
				continue
			}
			break
		}
		for _, idx := range inWindow {
			pr := pinResults[idx]
			if !emitted[pr.ID] {
				results = append(results, pr)
			}
		}
		var nextPin *RulePin
		for i := range livePins {
			if livePins[i].Pos >= pos+limit {
				nextPin = &livePins[i]
				break
			}
		}
		morePins := nextPin != nil
		moreNatural := ni < len(naturalRows) || naturalMore
		if limit > 0 && (moreNatural || morePins) {
			lastAfter := prevAfter
			if ni > 0 {
				lastAfter = &keysetAfter{k: naturalKeys[ni-1], id: naturalRows[ni-1].ID}
			}
			nextPos := pos + len(results)
			if !moreNatural && nextPin.Pos > nextPos {
				nextPos = nextPin.Pos
			}
			c := encodeKeysetCursor(lastAfter, &nextPos)
			cursor = &c
		}
	} else {
		results = naturalRows
		if results == nil {
			results = []SearchResult{}
		}
		if naturalMore && limit > 0 && len(results) > 0 {
			last := len(results) - 1
			c := encodeKeysetCursor(&keysetAfter{k: naturalKeys[last], id: results[last].ID}, nil)
			cursor = &c
		}
	}

	// Snippets: highlighted match context for the page's documents. total_hits and the
	// page selection are already fixed; this only decorates the returned rows.
	if req.Snippet != nil && len(results) > 0 {
		ids := make([]string, len(results))
		for i := range results {
			ids[i] = results[i].ID
		}
		snips, err := ix.fetchSnippets(s, ids, req.Query, req.Snippet)
		if err != nil {
			return nil, err
		}
		for i := range results {
			if m := snips[results[i].ID]; len(m) > 0 {
				results[i].Snippet = m
			}
		}
	}

	resp := &SearchResponse{
		TotalHits:      total,
		TotalHitsExact: exact,
		Returned:       len(results),
		Results:        results,
		Cursor:         cursor,
		RuleData:       applied.Data,
	}

	// Facets.
	facets, err := ix.discoverFacets(s, matchedSQL, matchedArgs, req)
	if err != nil {
		return nil, err
	}
	resp.Facets = facets
	return resp, nil
}

func projectFields(d Document, keep []string) Document {
	set := map[string]bool{}
	for _, k := range keep {
		set[k] = true
	}
	var out []Field
	for _, f := range d.Fields {
		if set[f.Name] {
			out = append(out, f)
		}
	}
	d.Fields = out
	return d
}

// sortDefault validates a sort default as hosted: absent, a finite number, or a string no
// longer than an atom value can be.
func sortDefault(v any) (any, error) {
	switch d := v.(type) {
	case nil:
		return nil, nil
	case string:
		if len(d) > maxAtomBytes {
			return nil, common.BadRequest(fmt.Sprintf("sort default exceeds %d bytes", maxAtomBytes))
		}
		return d, nil
	case float64:
		if math.IsNaN(d) || math.IsInf(d, 0) {
			return nil, common.BadRequest("sort default must be a finite number")
		}
		return d, nil
	}
	return nil, common.BadRequest("sort default must be a number or a string")
}

type sortKeyKind int

const (
	sortKindRank sortKeyKind = iota
	sortKindNumber
	sortKindAtom
)

type effSortKey struct {
	kind sortKeyKind
	desc bool
}

type sortPlan struct {
	effKeys      []effSortKey
	selectCols   string // projected k0, k1, ...
	outerOrderBy string
	directOrder  string
	joins        string
	joinArgs     []any
	selectArgs   []any
	hasField     bool
}

// buildSortPlan resolves each sort key as hosted: a string default sorts as atom (by the
// lowercased value, so atoms order case-insensitively, as they match), a number as
// numeric; with no default the field's schema decides, numeric unless the field is atom
// only. A default whose type the field never has is a 400.
func (ix *Index) buildSortPlan(sorts []SortSpec) (*sortPlan, error) {
	if len(sorts) == 0 {
		return &sortPlan{
			effKeys:      []effSortKey{{kind: sortKindRank, desc: true}},
			selectCols:   "d.rank AS k0",
			outerOrderBy: "k0 DESC, doc_id ASC",
			directOrder:  "d.rank DESC, d.doc_id ASC",
		}, nil
	}
	var schema map[string]map[string]bool
	var effKeys []effSortKey
	var selectParts, directParts, outerParts, joinParts []string
	var joinArgs, selectArgs []any
	hasField := false
	ji := 0
	for i, s := range sorts {
		expr := strings.TrimSpace(s.Expr)
		alias := fmt.Sprintf("k%d", i)
		switch expr {
		case "rank", "_rank", "":
			desc := s.Desc == nil || *s.Desc
			dir := "ASC"
			if desc {
				dir = "DESC"
			}
			effKeys = append(effKeys, effSortKey{kind: sortKindRank, desc: desc})
			selectParts = append(selectParts, "d.rank AS "+alias)
			directParts = append(directParts, "d.rank "+dir)
			outerParts = append(outerParts, alias+" "+dir)
		case "_score":
			// no bm25 in the emulator; fall back to rank DESC (matching hosted no-text behavior)
			effKeys = append(effKeys, effSortKey{kind: sortKindRank, desc: true})
			selectParts = append(selectParts, "d.rank AS "+alias)
			directParts = append(directParts, "d.rank DESC")
			outerParts = append(outerParts, alias+" DESC")
		default:
			hasField = true
			def, err := sortDefault(s.Default)
			if err != nil {
				return nil, err
			}
			if schema == nil {
				if schema, err = ix.schemaTypes(); err != nil {
					return nil, err
				}
			}
			types := schema[expr]
			atom := types["atom"]
			numeric := types["number"] || types["date"]
			asAtom := false
			switch d := def.(type) {
			case string:
				if numeric && !atom {
					return nil, common.BadRequest(fmt.Sprintf("sort default for number field '%s' must be a number", expr))
				}
				asAtom, def = true, strings.ToLower(d)
			case float64:
				if atom && !numeric {
					return nil, common.BadRequest(fmt.Sprintf("sort default for atom field '%s' must be a string", expr))
				}
			default:
				asAtom = atom && !numeric
				if asAtom {
					def = ""
				} else {
					def = float64(0)
				}
			}
			key := "MIN(num_val) mv FROM %s_fields WHERE name=? AND type IN ('number','date')"
			kind := sortKindNumber
			if asAtom {
				key = "MIN(text_lc) mv FROM %s_fields WHERE name=? AND type='atom'"
				kind = sortKindAtom
			}
			aliasJoin := fmt.Sprintf("sf%d", ji)
			ji++
			joinParts = append(joinParts, fmt.Sprintf(
				`LEFT JOIN (SELECT doc_id, `+key+` GROUP BY doc_id) %s ON %s.doc_id=d.doc_id`,
				ix.prefix, aliasJoin, aliasJoin))
			joinArgs = append(joinArgs, expr)
			desc := s.Desc != nil && *s.Desc
			dir := "ASC"
			if desc {
				dir = "DESC"
			}
			effKeys = append(effKeys, effSortKey{kind: kind, desc: desc})
			selectParts = append(selectParts, fmt.Sprintf("COALESCE(%s.mv, ?) AS %s", aliasJoin, alias))
			directParts = append(directParts, fmt.Sprintf("COALESCE(%s.mv, ?) %s", aliasJoin, dir))
			outerParts = append(outerParts, alias+" "+dir)
			selectArgs = append(selectArgs, def)
		}
	}
	directParts = append(directParts, "d.doc_id ASC")
	outerParts = append(outerParts, "doc_id ASC")
	return &sortPlan{
		effKeys:      effKeys,
		selectCols:   strings.Join(selectParts, ", "),
		outerOrderBy: strings.Join(outerParts, ", "),
		directOrder:  strings.Join(directParts, ", "),
		joins:        strings.Join(joinParts, "\n"),
		joinArgs:     joinArgs,
		selectArgs:   selectArgs,
		hasField:     hasField,
	}, nil
}

func buildKeysetWhere(effKeys []effSortKey, vals []any, lastID string) (string, []any) {
	expr := "doc_id > ?"
	args := []any{lastID}
	for i := len(effKeys) - 1; i >= 0; i-- {
		col := fmt.Sprintf("k%d", i)
		cmp := ">"
		if effKeys[i].desc {
			cmp = "<"
		}
		expr = fmt.Sprintf("(%s %s ? OR (%s = ? AND %s))", col, cmp, col, expr)
		args = append([]any{vals[i], vals[i]}, args...)
	}
	return expr, args
}

func (ix *Index) runPageQuery(
	s *Store,
	matchedSQL string,
	matchedArgs []any,
	matchAll bool,
	collapse *collapsePlan,
	sp *sortPlan,
	sortLimit, limit, offset int,
	after *keysetAfter,
	req SearchRequest,
) ([]SearchResult, [][]any, bool, error) {
	scanRows := func(query string, args []any, extraKeys int, maxTake int) ([]SearchResult, [][]any, bool, error) {
		rows, err := s.db.Query(query, args...)
		if err != nil {
			return nil, nil, false, err
		}
		defer rows.Close()
		var out []SearchResult
		var keys [][]any
		more := false
		for rows.Next() {
			if len(out) >= maxTake {
				more = true
				break
			}
			var id, body string
			var rank int64
			dest := make([]any, 3+extraKeys)
			dest[0], dest[1], dest[2] = &id, &rank, &body
			rawKeys := make([]any, extraKeys)
			for i := 0; i < extraKeys; i++ {
				dest[3+i] = &rawKeys[i]
			}
			if err := rows.Scan(dest...); err != nil {
				return nil, nil, false, err
			}
			res := SearchResult{ID: id, Rank: rank}
			if !req.IDsOnly {
				var d Document
				json.Unmarshal([]byte(body), &d)
				if len(req.ReturnedFields) > 0 {
					d = projectFields(d, req.ReturnedFields)
				}
				res.Document = &d
			}
			var k []any
			if extraKeys > 0 {
				k = make([]any, extraKeys)
				for i := 0; i < extraKeys; i++ {
					switch sp.effKeys[i].kind {
					case sortKindRank:
						k[i] = rank
					case sortKindAtom:
						switch v := rawKeys[i].(type) {
						case string:
							k[i] = v
						case []byte:
							k[i] = string(v)
						default:
							k[i] = ""
						}
					case sortKindNumber:
						switch v := rawKeys[i].(type) {
						case float64:
							k[i] = v
						case int64:
							k[i] = float64(v)
						default:
							k[i] = float64(0)
						}
					}
				}
			} else {
				k = make([]any, len(sp.effKeys))
				for i := range k {
					k[i] = rank
				}
			}
			out = append(out, res)
			keys = append(keys, k)
		}
		if err := rows.Err(); err != nil {
			return nil, nil, false, err
		}
		return out, keys, more, nil
	}

	if collapse != nil {
		q, args := ix.collapseQuery(matchedSQL, matchedArgs, collapse, sortLimit, limit, offset, after)
		return scanRows(q, args, 0, limit)
	}

	if sp.hasField {
		// CTE bind order: matchedArgs (in JOIN) -> selectArgs (in SELECT COALESCE) -> joinArgs (in LEFT JOIN) -> keysetArgs (in WHERE).
		// Wrap matched in a CTE so args follow SQL text cleanly:
		// WITH m AS (matchedSQL), sorted AS (SELECT d.doc_id, d.rank, d.body, <selectCols> FROM docs d JOIN m ... <joins>)
		// Note: <selectCols> appears BEFORE <joins> in SQL text!
		args := append([]any{}, matchedArgs...)
		args = append(args, sp.selectArgs...)
		args = append(args, sp.joinArgs...)
		where := ""
		offsetClause := fmt.Sprintf(" OFFSET %d", offset)
		if after != nil {
			kw, kargs := buildKeysetWhere(sp.effKeys, after.k, after.id)
			where = " WHERE " + kw
			args = append(args, kargs...)
			offsetClause = ""
		}
		q := fmt.Sprintf(`WITH m AS (%s),
			sorted AS (SELECT d.doc_id, d.rank, d.body, %s FROM %s_docs d JOIN m ON m.doc_id = d.doc_id %s)
			SELECT * FROM sorted%s ORDER BY %s LIMIT %d%s`,
			matchedSQL, sp.selectCols, ix.prefix, sp.joins, where, sp.outerOrderBy, limit+1, offsetClause)
		return scanRows(q, args, len(sp.effKeys), limit)
	}

	// Pure rank sort (rank DESC or rank ASC).
	if after != nil {
		desc := sp.effKeys[0].desc
		dir := "ASC"
		op := ">"
		if desc {
			dir = "DESC"
			op = "<"
		}
		lastRank := after.k[0].(int64)
		extraWhere := ""
		if !matchAll {
			extraWhere = fmt.Sprintf(" AND d.doc_id IN (%s)", matchedSQL)
		}
		args1 := []any{lastRank, after.id}
		if !matchAll {
			args1 = append(args1, matchedArgs...)
		}
		q1 := fmt.Sprintf(`SELECT d.doc_id, d.rank, d.body FROM %s_docs d
			WHERE d.rank = ? AND d.doc_id > ?%s
			ORDER BY d.rank %s, d.doc_id ASC LIMIT %d`,
			ix.prefix, extraWhere, dir, limit+1)
		out1, keys1, more1, err := scanRows(q1, args1, 0, limit)
		if err != nil {
			return nil, nil, false, err
		}
		if more1 || (desc && lastRank == 0) {
			return out1, keys1, more1, nil
		}
		rem := limit - len(out1)
		args2 := []any{lastRank}
		if !matchAll {
			args2 = append(args2, matchedArgs...)
		}
		q2 := fmt.Sprintf(`SELECT d.doc_id, d.rank, d.body FROM %s_docs d
			WHERE d.rank %s ?%s
			ORDER BY d.rank %s, d.doc_id ASC LIMIT %d`,
			ix.prefix, op, extraWhere, dir, rem+1)
		out2, keys2, more2, err := scanRows(q2, args2, 0, rem)
		if err != nil {
			return nil, nil, false, err
		}
		return append(out1, out2...), append(keys1, keys2...), more2, nil
	}

	// Pure rank sort, first page or explicit offset.
	var q string
	var args []any
	if matchAll {
		q = fmt.Sprintf(`SELECT d.doc_id, d.rank, d.body FROM %s_docs d ORDER BY %s LIMIT %d OFFSET %d`,
			ix.prefix, sp.directOrder, limit+1, offset)
	} else {
		q = fmt.Sprintf(`SELECT d.doc_id, d.rank, d.body FROM %s_docs d
			JOIN (%s) m ON m.doc_id = d.doc_id
			ORDER BY %s LIMIT %d OFFSET %d`,
			ix.prefix, matchedSQL, sp.directOrder, limit+1, offset)
		args = matchedArgs
	}
	return scanRows(q, args, 0, limit)
}

func (ix *Index) discoverFacets(s *Store, matchedSQL string, matchedArgs []any, req SearchRequest) ([]FacetResult, error) {
	valueLimit := clamp(req.FacetValueLimit, 10, 1000)
	names := map[string]bool{}
	for _, n := range req.Facets {
		names[n] = true
	}
	discover := req.FacetDiscover > 0
	if !discover && len(names) == 0 {
		return nil, nil
	}

	// Restrict facet counting to matched docs.
	base := fmt.Sprintf("SELECT doc_id FROM (%s)", matchedSQL)

	// Discover atom facets: group by (name, text_val) over matched.
	q := fmt.Sprintf(`SELECT name, text_val, count(*) c FROM %s_facets
		WHERE kind=1 AND doc_id IN (%s)`, ix.prefix, base)
	args := append([]any{}, matchedArgs...)
	if !discover && len(names) > 0 {
		ph := make([]string, 0, len(names))
		for n := range names {
			ph = append(ph, "?")
			args = append(args, n)
		}
		q += " AND name IN (" + strings.Join(ph, ",") + ")"
	}
	q += " GROUP BY name, text_val ORDER BY name, c DESC"
	rows, err := s.db.Query(q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	byName := map[string]*FacetResult{}
	var orderNames []string
	for rows.Next() {
		var name, val string
		var c int
		if err := rows.Scan(&name, &val, &c); err != nil {
			return nil, err
		}
		fr := byName[name]
		if fr == nil {
			fr = &FacetResult{Name: name, Type: "atom"}
			byName[name] = fr
			orderNames = append(orderNames, name)
		}
		if len(fr.Values) < valueLimit {
			fr.Values = append(fr.Values, FacetValue{Value: val, Count: c})
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	// Number facets: one [min, max) range + count per name, as hosted.
	nq := fmt.Sprintf(`SELECT name, MIN(num_val), MAX(num_val), count(*) c FROM %s_facets
		WHERE kind=2 AND doc_id IN (%s)`, ix.prefix, base)
	nargs := append([]any{}, matchedArgs...)
	if !discover && len(names) > 0 {
		ph := make([]string, 0, len(names))
		for n := range names {
			ph = append(ph, "?")
			nargs = append(nargs, n)
		}
		nq += " AND name IN (" + strings.Join(ph, ",") + ")"
	}
	nq += " GROUP BY name ORDER BY name"
	nrows, err := s.db.Query(nq, nargs...)
	if err != nil {
		return nil, err
	}
	defer nrows.Close()
	for nrows.Next() {
		var name string
		var lo, hi float64
		var c int
		if err := nrows.Scan(&name, &lo, &hi, &c); err != nil {
			return nil, err
		}
		if byName[name] != nil {
			continue
		}
		max := numberFacetMax(hi)
		byName[name] = &FacetResult{Name: name, Type: "number", Values: []FacetValue{{
			Value: jsNumber(lo) + "-" + jsNumber(hi), Count: c, Min: &lo, Max: &max,
		}}}
		orderNames = append(orderNames, name)
	}
	if err := nrows.Err(); err != nil {
		return nil, err
	}

	var out []FacetResult
	discoverLimit := req.FacetDiscover
	for _, name := range orderNames {
		if discover && !names[name] && discoverLimit <= 0 {
			continue
		}
		if discover && !names[name] {
			discoverLimit--
		}
		out = append(out, *byName[name])
	}
	return out, nil
}

// numberFacetMax is the `max` of a number facet's range: one past the top value. A
// refinement is half-open [min, max), so max must sit strictly above the top value or
// refining on the range drops every document AT it; hi+1 admits nothing the count did not.
// Past 2^53 hi+1 == hi, so the next double is taken instead.
func numberFacetMax(hi float64) float64 {
	if hi+1 > hi {
		return hi + 1
	}
	return math.Nextafter(hi, math.Inf(1))
}

// jsNumber formats a number the way the hosted service's runtime prints one.
func jsNumber(f float64) string {
	if a := math.Abs(f); a != 0 && (a >= 1e21 || a < 1e-6) {
		s := strconv.FormatFloat(f, 'e', -1, 64)
		return strings.Replace(strings.Replace(s, "e+0", "e+", 1), "e-0", "e-", 1)
	}
	return strconv.FormatFloat(f, 'f', -1, 64)
}

const (
	cursorVersion  = 2
	maxCursorBytes = 4096
	maxDocIDBytes  = 500
	maxRankValue   = (1 << 31) - 1
)

type keysetAfter struct {
	k  []any
	id string
}

type decodedCursor struct {
	after *keysetAfter
	pos   *int
}

type cursorWire struct {
	V  int    `json:"v"`
	K  []any  `json:"k,omitempty"`
	ID string `json:"id,omitempty"`
	P  *int   `json:"p,omitempty"`
}

func encodeKeysetCursor(after *keysetAfter, pos *int) string {
	w := cursorWire{V: cursorVersion, P: pos}
	if after != nil {
		w.K = after.k
		w.ID = after.id
	}
	b, _ := json.Marshal(w)
	return base64.RawURLEncoding.EncodeToString(b)
}

func decodeSearchCursor(s string) (*decodedCursor, error) {
	if len(s) == 0 || len(s) > maxCursorBytes {
		return nil, common.BadRequest("invalid cursor")
	}
	raw, err := base64.RawURLEncoding.DecodeString(s)
	if err != nil {
		raw, err = base64.URLEncoding.DecodeString(s)
		if err != nil {
			return nil, common.BadRequest("invalid cursor")
		}
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var m map[string]any
	if err := dec.Decode(&m); err != nil || m == nil {
		return nil, common.BadRequest("invalid cursor")
	}
	vNum, ok := m["v"].(json.Number)
	if !ok {
		return nil, common.BadRequest("invalid cursor")
	}
	vInt, err := vNum.Int64()
	if err != nil || vInt != cursorVersion {
		return nil, common.BadRequest("invalid cursor")
	}

	var pos *int
	if pRaw, exists := m["p"]; exists {
		pNum, ok := pRaw.(json.Number)
		if !ok {
			return nil, common.BadRequest("invalid cursor")
		}
		pInt, err := pNum.Int64()
		if err != nil || pInt < 0 || pInt > math.MaxInt {
			return nil, common.BadRequest("invalid cursor")
		}
		pv := int(pInt)
		pos = &pv
	}

	kRaw, hasK := m["k"]
	idRaw, hasID := m["id"]
	if hasK != hasID {
		return nil, common.BadRequest("invalid cursor")
	}
	if !hasK {
		if pos == nil {
			return nil, common.BadRequest("invalid cursor")
		}
		return &decodedCursor{pos: pos}, nil
	}

	arr, ok := kRaw.([]any)
	if !ok || len(arr) == 0 || len(arr) > 32 {
		return nil, common.BadRequest("invalid cursor")
	}
	k := make([]any, len(arr))
	for i, item := range arr {
		switch v := item.(type) {
		case nil:
			k[i] = nil
		case json.Number:
			if iv, err := v.Int64(); err == nil {
				k[i] = iv
			} else if fv, err := v.Float64(); err == nil && !math.IsNaN(fv) && !math.IsInf(fv, 0) {
				k[i] = fv
			} else {
				return nil, common.BadRequest("invalid cursor")
			}
		case string:
			if len(v) > maxAtomBytes {
				return nil, common.BadRequest("invalid cursor")
			}
			k[i] = v
		default:
			return nil, common.BadRequest("invalid cursor")
		}
	}

	idStr, ok := idRaw.(string)
	if !ok || len(idStr) == 0 || len(idStr) > maxDocIDBytes {
		return nil, common.BadRequest("invalid cursor")
	}
	return &decodedCursor{after: &keysetAfter{k: k, id: idStr}, pos: pos}, nil
}

func validateAfterForSort(after *keysetAfter, effKeys []effSortKey) error {
	if len(after.k) != len(effKeys) {
		return common.BadRequest("cursor does not match sort order")
	}
	for i, sk := range effKeys {
		switch sk.kind {
		case sortKindRank:
			switch v := after.k[i].(type) {
			case int64:
				if v < 0 || v > maxRankValue {
					return common.BadRequest("cursor does not match sort order")
				}
			case float64:
				if math.IsNaN(v) || math.IsInf(v, 0) || math.Trunc(v) != v || v < 0 || v > maxRankValue {
					return common.BadRequest("cursor does not match sort order")
				}
				after.k[i] = int64(v)
			default:
				return common.BadRequest("cursor does not match sort order")
			}
		case sortKindNumber:
			switch v := after.k[i].(type) {
			case float64:
				if math.IsNaN(v) || math.IsInf(v, 0) {
					return common.BadRequest("cursor does not match sort order")
				}
			case int64:
				after.k[i] = float64(v)
			default:
				return common.BadRequest("cursor does not match sort order")
			}
		case sortKindAtom:
			if _, ok := after.k[i].(string); !ok {
				return common.BadRequest("cursor does not match sort order")
			}
		}
	}
	return nil
}
