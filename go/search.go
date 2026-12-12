package altengine

import (
	"context"
	"encoding/json"
	"errors"
	"iter"
	"net/url"
	"strconv"
	"sync/atomic"
	"time"
)

// --- wire types (field names are wire-verbatim snake_case) ---

// GeoPoint is a lat/lng pair for geo fields.
type GeoPoint struct {
	Lat float64 `json:"lat"`
	Lng float64 `json:"lng"`
}

// SearchField is one typed document field. Type is one of text, html, atom,
// number, date, geo, tokenprefix, untokenprefix. Prefer the Text/HTML/Atom/
// Number/Date/Geo/TokenPrefix/UntokenPrefix builders.
type SearchField struct {
	Name string `json:"name"`
	Type string `json:"type"`
	// Value is a string for text/html/atom/tokenprefix/untokenprefix, a number
	// for number, an ISO string or epoch ms for date, a GeoPoint for geo.
	Value    any    `json:"value"`
	Language string `json:"language,omitempty"`
}

// Field builders — Text("title", "Blue Shoes") reads better than a struct
// literal and pins the right type string.

// Text builds a full-text field.
func Text(name, value string) SearchField { return SearchField{Name: name, Type: "text", Value: value} }

// HTML builds an html field (tags stripped for matching).
func HTML(name, value string) SearchField { return SearchField{Name: name, Type: "html", Value: value} }

// Atom builds an exact-match atom field.
func Atom(name, value string) SearchField { return SearchField{Name: name, Type: "atom", Value: value} }

// Number builds a numeric field.
func Number(name string, value float64) SearchField {
	return SearchField{Name: name, Type: "number", Value: value}
}

// Date builds a date field from a time.Time.
func Date(name string, value time.Time) SearchField {
	return SearchField{Name: name, Type: "date", Value: value.UTC().Format(time.RFC3339)}
}

// Geo builds a geo field.
func Geo(name string, lat, lng float64) SearchField {
	return SearchField{Name: name, Type: "geo", Value: GeoPoint{Lat: lat, Lng: lng}}
}

// TokenPrefix builds a tokenized prefix-match field.
func TokenPrefix(name, value string) SearchField {
	return SearchField{Name: name, Type: "tokenprefix", Value: value}
}

// UntokenPrefix builds an untokenized prefix-match field.
func UntokenPrefix(name, value string) SearchField {
	return SearchField{Name: name, Type: "untokenprefix", Value: value}
}

// SearchFacet is one document facet; Type is "atom" or "number". Prefer the
// AtomFacet/NumberFacet builders.
type SearchFacet struct {
	Name  string `json:"name"`
	Type  string `json:"type"`
	Value any    `json:"value"`
}

// AtomFacet builds an atom facet.
func AtomFacet(name, value string) SearchFacet {
	return SearchFacet{Name: name, Type: "atom", Value: value}
}

// NumberFacet builds a number facet.
func NumberFacet(name string, value float64) SearchFacet {
	return SearchFacet{Name: name, Type: "number", Value: value}
}

// SearchDocument is one search document.
type SearchDocument struct {
	// ID is server-assigned when empty (returned from Put).
	ID string `json:"id,omitempty"`
	// Rank is the sort/tiebreak rank; defaults to seconds since 2011-01-01.
	Rank   int           `json:"rank,omitempty"`
	Lang   string        `json:"lang,omitempty"`
	Fields []SearchField `json:"fields"`
	Facets []SearchFacet `json:"facets,omitempty"`
}

// SortSpec is one sort clause. Expr is a number, date or atom field name, "rank", or
// "_score".
type SortSpec struct {
	Expr string `json:"expr"`
	// Desc sorts a field descending. "rank" and "_score" sort best-first unless Asc.
	Desc bool `json:"desc,omitempty"`
	// Asc sends `desc: false`, which sorts "rank" lowest-first and "_score"
	// worst-first. A field already sorts ascending without it. Set at most one of
	// Desc and Asc.
	Asc bool `json:"-"`
	// Default is the sort value for documents missing a number or date field.
	Default *float64 `json:"default,omitempty"`
	// DefaultText is the sort value for documents missing an atom field. It is sent as
	// `default`; set at most one of Default and DefaultText.
	DefaultText *string `json:"-"`
}

// MarshalJSON sends DefaultText as the wire `default` and Asc as `desc: false`.
func (s SortSpec) MarshalJSON() ([]byte, error) {
	if s.Default != nil && s.DefaultText != nil {
		return nil, errors.New("altengine: SortSpec sets both Default and DefaultText")
	}
	if s.Desc && s.Asc {
		return nil, errors.New("altengine: SortSpec sets both Desc and Asc")
	}
	type plain SortSpec
	out := struct {
		plain
		Desc    *bool `json:"desc,omitempty"`
		Default any   `json:"default,omitempty"`
	}{plain: plain(s)}
	if s.Desc || s.Asc {
		out.Desc = &s.Desc
	}
	if s.DefaultText != nil {
		out.Default = *s.DefaultText
	} else if s.Default != nil {
		out.Default = *s.Default
	}
	return json.Marshal(out)
}

// FacetRefinement narrows results to an atom facet value or a number range
// (min inclusive, max exclusive).
type FacetRefinement struct {
	Name  string   `json:"name"`
	Value string   `json:"value,omitempty"`
	Min   *float64 `json:"min,omitempty"`
	Max   *float64 `json:"max,omitempty"`
}

// SnippetRequest asks for highlighted extracts of matching fields.
type SnippetRequest struct {
	// Fields lists text/html fields to snippet (at most 20): one snippet per listed field that
	// matched. Omitted, each result gets one snippet, from its best-matching text/html field.
	Fields []string `json:"fields,omitempty"`
	// MaxTokens is a token count (not chars), clamped 1..64.
	MaxTokens int    `json:"max_tokens,omitempty"`
	PreTag    string `json:"pre_tag,omitempty"`
	PostTag   string `json:"post_tag,omitempty"`
	Ellipsis  string `json:"ellipsis,omitempty"`
}

// CollapseRequest keeps the top docs per distinct value of a field.
type CollapseRequest struct {
	// Field is an atom or number field to collapse (distinct) on.
	Field string `json:"field"`
	// Limit is the top docs kept per distinct value, clamped 1..10.
	// Incompatible with sort.
	Limit int `json:"limit,omitempty"`
}

// SearchRequest is a full search request (App Engine Search API parity).
type SearchRequest struct {
	// Query uses the boolean query language: bare terms, field:value,
	// comparisons, AND/OR/NOT, -term, grouping, "phrases", ~stem,
	// distance(loc, geopoint(lat,lng)) < n.
	Query string `json:"query"`
	// Limit defaults to 20, max 1000. A zero Limit is not sent; use CountOnly for
	// `limit: 0`.
	Limit int `json:"limit,omitempty"`
	// CountOnly sends `limit: 0`: total_hits and facets, no results. Leave Limit unset.
	CountOnly bool `json:"-"`
	// Offset max 1000; prefer Cursor for deep paging.
	Offset         int        `json:"offset,omitempty"`
	Cursor         string     `json:"cursor,omitempty"`
	IDsOnly        bool       `json:"ids_only,omitempty"`
	ReturnedFields []string   `json:"returned_fields,omitempty"`
	Sort           []SortSpec `json:"sort,omitempty"`
	// SortLimit sorts only the top N matches by rank (max 10000). Unset, a field sort orders
	// every match; _score, Scorer and Collapse use the top 1000.
	SortLimit int `json:"sort_limit,omitempty"`
	// Scorer is "match" or "rescore".
	Scorer string `json:"scorer,omitempty"`
	// FacetDiscover auto-discovers the top-N facets over matching documents.
	FacetDiscover int `json:"facet_discover,omitempty"`
	// Facets lists explicit facet names to aggregate.
	Facets           []string          `json:"facets,omitempty"`
	FacetValueLimit  int               `json:"facet_value_limit,omitempty"`
	FacetRefinements []FacetRefinement `json:"facet_refinements,omitempty"`
	// FacetDepth counts facets over only the top N matches by rank (max 10000). Unset, every
	// match counts.
	FacetDepth int `json:"facet_depth,omitempty"`
	// TotalHitsAccuracy caps counting cost — total_hits is exact up to this
	// (default 20, max 10000).
	TotalHitsAccuracy int              `json:"total_hits_accuracy,omitempty"`
	Snippet           *SnippetRequest  `json:"snippet,omitempty"`
	Collapse          *CollapseRequest `json:"collapse,omitempty"`
}

// MarshalJSON sends CountOnly as `limit: 0`.
func (r SearchRequest) MarshalJSON() ([]byte, error) {
	type plain SearchRequest
	if !r.CountOnly {
		return json.Marshal(plain(r))
	}
	if r.Limit != 0 {
		return nil, errors.New("altengine: SearchRequest sets both Limit and CountOnly")
	}
	return json.Marshal(struct {
		plain
		Limit int `json:"limit"`
	}{plain(r), 0})
}

// SearchHit is one result.
type SearchHit struct {
	ID    string   `json:"id"`
	Rank  int      `json:"rank"`
	Score *float64 `json:"score,omitempty"`
	// Document is absent when IDsOnly.
	Document *SearchDocument `json:"document,omitempty"`
	// Snippet maps field name → highlighted HTML.
	Snippet map[string]string `json:"snippet,omitempty"`
}

// FacetValueResult is one facet value with its count (Min/Max for number
// range buckets).
type FacetValueResult struct {
	Value string   `json:"value"`
	Count int      `json:"count"`
	Min   *float64 `json:"min,omitempty"`
	Max   *float64 `json:"max,omitempty"`
}

// FacetResult is the aggregation for one facet name.
type FacetResult struct {
	Name   string             `json:"name"`
	Type   string             `json:"type"`
	Values []FacetValueResult `json:"values"`
}

// CallUsage is what calls to a search index were billed. The emulator reports zeros.
type CallUsage struct {
	Queries     int64 `json:"queries"`
	Reads       int64 `json:"reads"`
	RowsWritten int64 `json:"rows_written"`
}

type callUsageKey struct{}

// WithUsage returns a context that adds to u what each search index call made with it is billed:
// Put, Get, GetMulti, Delete, Search, ListDocuments and the iterators. Calls may run
// concurrently; read u once they have returned. A call that fails adds nothing.
func WithUsage(ctx context.Context, u *CallUsage) context.Context {
	return context.WithValue(ctx, callUsageKey{}, u)
}

func recordUsage(ctx context.Context, used CallUsage) {
	if u, ok := ctx.Value(callUsageKey{}).(*CallUsage); ok && u != nil {
		atomic.AddInt64(&u.Queries, used.Queries)
		atomic.AddInt64(&u.Reads, used.Reads)
		atomic.AddInt64(&u.RowsWritten, used.RowsWritten)
	}
}

// SearchResponse is a search result page.
type SearchResponse struct {
	TotalHits      int         `json:"total_hits"`
	TotalHitsExact bool        `json:"total_hits_exact"`
	Returned       int         `json:"returned"`
	Results        []SearchHit `json:"results"`
	// Cursor is present iff more pages exist.
	Cursor string        `json:"cursor,omitempty"`
	Facets []FacetResult `json:"facets,omitempty"`
	// FacetsExact is set, and false, when the facet counts are estimates scaled up from a sample.
	FacetsExact *bool `json:"facets_exact,omitempty"`
	// SortExact is set, and false, when only the top matches by rank were sorted, not every match.
	SortExact *bool `json:"sort_exact,omitempty"`
	// RuleData is free-form data attached by matching query rules.
	RuleData []any `json:"rule_data,omitempty"`
	// Usage is what this search was billed.
	Usage CallUsage `json:"usage"`
}

// IndexInfo is one index listing row.
type IndexInfo struct {
	Name      string `json:"name"`
	Namespace string `json:"namespace"`
	CreatedAt int64  `json:"created_at"`
}

// IndexesPage is one page of index listings.
type IndexesPage struct {
	Indexes []IndexInfo `json:"indexes"`
	HasMore bool        `json:"has_more"`
}

// IndexSchema is the union schema of an index: for every field name, the
// types it has been indexed with.
type IndexSchema struct {
	Name      string              `json:"name"`
	Namespace string              `json:"namespace"`
	Fields    map[string][]string `json:"fields"`
}

// IndexUsage is what one index used in a month, in the units it is billed in.
type IndexUsage struct {
	Namespace   string `json:"namespace"`
	Index       string `json:"index"`
	Queries     int64  `json:"queries"`
	Reads       int64  `json:"reads"`
	RowsWritten int64  `json:"rows_written"`
	// StorageGBMonths is stored size averaged over the whole month, in units of 10^9 bytes. In
	// the current month it is what has accrued so far.
	StorageGBMonths float64 `json:"storage_gb_months"`
}

// SearchUsagePage is one page of a search instance's usage by index.
type SearchUsagePage struct {
	Period string `json:"period"`
	// RecordedFrom is when recording began, in epoch milliseconds; nil when nothing was recorded.
	RecordedFrom *int64       `json:"recorded_from"`
	Usage        []IndexUsage `json:"usage"`
	// Unattributed is usage tied to no listed index. It covers the whole instance and is the same
	// on every page.
	Unattributed IndexUsage `json:"unattributed"`
	HasMore      bool       `json:"has_more"`
	Cursor       string     `json:"cursor"`
}

// IndexStats is an index's current size.
type IndexStats struct {
	Name          string `json:"name"`
	Namespace     string `json:"namespace"`
	CreatedAt     int64  `json:"created_at"`
	DocumentCount int64  `json:"document_count"`
	// SizeBytes is the stored size, search structures included — what stored data is billed on.
	SizeBytes int64 `json:"size_bytes"`
}

// ListDocumentsOptions pages through an index's documents in id order
// (keyset pagination).
type ListDocumentsOptions struct {
	// StartID resumes from this document id.
	StartID string
	// ExcludeStart skips StartID itself (the server includes it by default).
	ExcludeStart bool
	Limit        int
	// IDsOnly returns ids without documents.
	IDsOnly bool
}

// DocumentsPage is one page of documents (or ids when IDsOnly).
type DocumentsPage struct {
	Documents []SearchDocument `json:"documents"`
	IDs       []string         `json:"ids"`
	// Usage is what this page was billed.
	Usage CallUsage `json:"usage"`
}

// --- client ---

// Search is a client for one search instance, bound to a namespace (carried in
// the request path, default "").
type Search struct {
	Instance  string
	Namespace string
	http      *transport
	base      string
	nsBase    string
}

// Search binds a client for a search instance in the default namespace.
func (c *Client) Search(instance string) *Search {
	return newSearch(c.http, instance, "")
}

func newSearch(t *transport, instance, namespace string) *Search {
	base := "/v1/search/" + seg(instance)
	return &Search{
		Instance:  instance,
		Namespace: namespace,
		http:      t,
		base:      base,
		nsBase:    base + "/ns/" + nsSeg(namespace),
	}
}

// WithNamespace returns a client for the same instance bound to another
// namespace.
func (s *Search) WithNamespace(namespace string) *Search {
	return newSearch(s.http, s.Instance, namespace)
}

// Index binds operations on one search index.
func (s *Search) Index(name string) *SearchIndex {
	return &SearchIndex{Name: name, s: s, path: s.nsBase + "/idx/" + seg(name)}
}

// ListIndexes lists the indexes in this client's namespace.
func (s *Search) ListIndexes(ctx context.Context, opts ListOptions) (*IndexesPage, error) {
	var out IndexesPage
	err := s.http.do(ctx, request{method: "GET", path: s.nsBase + "/idx", query: opts.query()}, &out)
	if err != nil {
		return nil, err
	}
	return &out, nil
}

// ListNamespaces lists distinct namespaces with live indexes — alphabetical,
// Q substring search, Limit default 50 (max 100). Instance-wide (not bound to
// this client's namespace); the default namespace appears as "".
func (s *Search) ListNamespaces(ctx context.Context, opts ListOptions) (*NamespacesPage, error) {
	var out NamespacesPage
	err := s.http.do(ctx, request{method: "GET", path: s.base + "/ns", query: opts.query()}, &out)
	if err != nil {
		return nil, err
	}
	return &out, nil
}

// Usage returns a month's usage by index (instance-wide, not bound to this client's
// namespace). Follow Cursor while HasMore before adding anything up.
func (s *Search) Usage(ctx context.Context, opts UsageOptions) (*SearchUsagePage, error) {
	var out SearchUsagePage
	err := s.http.do(ctx, request{method: "GET", path: s.base + "/usage", query: opts.query()}, &out)
	if err != nil {
		return nil, err
	}
	return &out, nil
}

// DeleteIndex deletes an index and all its documents. Requires a full grant.
func (s *Search) DeleteIndex(ctx context.Context, name string) (bool, error) {
	var out struct {
		Deleted bool `json:"deleted"`
	}
	err := s.http.do(ctx, request{
		method: "DELETE",
		path:   s.nsBase + "/idx/" + seg(name),
	}, &out)
	return out.Deleted, err
}

// SearchIndex is operations on one search index.
type SearchIndex struct {
	Name string
	s    *Search
	path string
}

// Put upserts up to 200 documents; returns their ids in order
// (server-assigned when a document omits ID).
func (i *SearchIndex) Put(ctx context.Context, documents []SearchDocument) ([]string, error) {
	var out struct {
		IDs   []string  `json:"ids"`
		Usage CallUsage `json:"usage"`
	}
	err := i.s.http.do(ctx, request{
		method: "POST",
		path:   i.path + "/documents",
		body:   map[string]any{"documents": documents},
	}, &out)
	if err != nil {
		return nil, err
	}
	recordUsage(ctx, out.Usage)
	return out.IDs, nil
}

// Get fetches one document, or nil (with a nil error) when it doesn't exist.
// Rides the batch endpoint — there is no single-document route on the wire.
func (i *SearchIndex) Get(ctx context.Context, id string) (*SearchDocument, error) {
	docs, err := i.GetMulti(ctx, []string{id})
	if err != nil {
		return nil, err
	}
	return docs[0], nil
}

// GetMulti fetches up to 200 documents by id in one round trip, order-preserving
// with nil placeholders for missing ids.
func (i *SearchIndex) GetMulti(ctx context.Context, ids []string) ([]*SearchDocument, error) {
	var out struct {
		Documents []*SearchDocument `json:"documents"`
		Usage     CallUsage         `json:"usage"`
	}
	err := i.s.http.do(ctx, request{
		method: "POST",
		path:   i.path + "/documents/get",
		body:   map[string]any{"ids": ids},
	}, &out)
	if err != nil {
		return nil, err
	}
	recordUsage(ctx, out.Usage)
	// The wire response omits missing ids; rebuild positional correspondence.
	byID := make(map[string]*SearchDocument, len(out.Documents))
	for _, doc := range out.Documents {
		byID[doc.ID] = doc
	}
	docs := make([]*SearchDocument, len(ids))
	for n, id := range ids {
		docs[n] = byID[id]
	}
	return docs, nil
}

// Delete removes up to 200 documents by id; missing ids are no-ops. Requires
// a full grant. Returns the number actually deleted.
func (i *SearchIndex) Delete(ctx context.Context, ids []string) (int, error) {
	var out struct {
		Deleted int       `json:"deleted"`
		Usage   CallUsage `json:"usage"`
	}
	err := i.s.http.do(ctx, request{
		method: "POST",
		path:   i.path + "/documents/delete",
		body:   map[string]any{"ids": ids},
	}, &out)
	if err != nil {
		return 0, err
	}
	recordUsage(ctx, out.Usage)
	return out.Deleted, nil
}

// Search runs a search request.
func (i *SearchIndex) Search(ctx context.Context, req SearchRequest) (*SearchResponse, error) {
	var out SearchResponse
	err := i.s.http.do(ctx, request{
		method: "POST",
		path:   i.path + "/search",
		body:   req,
	}, &out)
	if err != nil {
		return nil, err
	}
	recordUsage(ctx, out.Usage)
	return &out, nil
}

// SearchAll iterates every hit across cursor pages. Iteration stops at the
// first error (yielded as the second value), when no cursor is returned, or if
// a server repeats a cursor without advancing.
func (i *SearchIndex) SearchAll(ctx context.Context, req SearchRequest) iter.Seq2[*SearchHit, error] {
	return func(yield func(*SearchHit, error) bool) {
		req.Offset = 0
		seen := map[string]bool{}
		for {
			page, err := i.Search(ctx, req)
			if err != nil {
				yield(nil, err)
				return
			}
			for n := range page.Results {
				if !yield(&page.Results[n], nil) {
					return
				}
			}
			if page.Cursor == "" || page.Cursor == req.Cursor || seen[page.Cursor] || len(page.Results) == 0 {
				return
			}
			seen[page.Cursor] = true
			req.Cursor = page.Cursor
		}
	}
}

// ListDocuments returns one page of documents in id order (keyset pagination
// via StartID).
func (i *SearchIndex) ListDocuments(ctx context.Context, opts ListDocumentsOptions) (*DocumentsPage, error) {
	q := url.Values{}
	if opts.StartID != "" {
		q.Set("start_id", opts.StartID)
	}
	if opts.ExcludeStart {
		q.Set("include_start", "false")
	}
	if opts.Limit > 0 {
		q.Set("limit", strconv.Itoa(opts.Limit))
	}
	if opts.IDsOnly {
		q.Set("ids_only", "true")
	}
	var out DocumentsPage
	err := i.s.http.do(ctx, request{
		method: "GET",
		path:   i.path + "/documents",
		query:  q,
	}, &out)
	if err != nil {
		return nil, err
	}
	recordUsage(ctx, out.Usage)
	return &out, nil
}

// ListAllDocuments iterates every document in the index (keyset pagination
// handled for you). Iteration stops at the first error, yielded as the
// second value.
func (i *SearchIndex) ListAllDocuments(ctx context.Context, limit int) iter.Seq2[*SearchDocument, error] {
	return func(yield func(*SearchDocument, error) bool) {
		opts := ListDocumentsOptions{Limit: limit}
		for {
			page, err := i.ListDocuments(ctx, opts)
			if err != nil {
				yield(nil, err)
				return
			}
			if len(page.Documents) == 0 {
				return
			}
			for n := range page.Documents {
				if !yield(&page.Documents[n], nil) {
					return
				}
			}
			opts.StartID = page.Documents[len(page.Documents)-1].ID
			opts.ExcludeStart = true
		}
	}
}

// Stats returns the index's document count and stored size. An index that does
// not exist is a NOT_FOUND error.
func (i *SearchIndex) Stats(ctx context.Context) (*IndexStats, error) {
	var out IndexStats
	if err := i.s.http.do(ctx, request{method: "GET", path: i.path + "/stats"}, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// Schema returns the index's union field schema.
func (i *SearchIndex) Schema(ctx context.Context) (*IndexSchema, error) {
	var out IndexSchema
	err := i.s.http.do(ctx, request{method: "GET", path: i.path + "/schema"}, &out)
	if err != nil {
		return nil, err
	}
	return &out, nil
}
