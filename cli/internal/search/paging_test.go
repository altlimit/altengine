package search

import (
	"encoding/base64"
	"errors"
	"fmt"
	"slices"
	"testing"

	"github.com/altlimit/altengine/cli/internal/common"
)

func ptr[T any](v T) *T { return &v }

func seedRanked(t *testing.T, s *Store, n int) {
	t.Helper()
	var docs []Document
	for i := 0; i < n; i++ {
		rank := int64(100 - i) // w0 ranks highest
		docs = append(docs, Document{ID: "w" + string(rune('0'+i)), Rank: &rank, Fields: []Field{field("body", "text", "widget")}})
	}
	promo := int64(1)
	docs = append(docs, Document{ID: "promo", Rank: &promo, Fields: []Field{field("body", "text", "unrelated")}})
	if _, err := s.Put("pg", docs); err != nil {
		t.Fatal(err)
	}
}

func hitIDs(res *SearchResponse) []string {
	out := []string{}
	for _, r := range res.Results {
		out = append(out, r.ID)
	}
	return out
}

// limit, as hosted: absent is 20, 0 is counts and facets only (no results, no cursor),
// negative is a 400, and anything over 1000 is 1000.
func TestSearchLimitZero(t *testing.T) {
	s := openTest(t)
	seedRanked(t, s, 5)
	res, err := s.Search("pg", SearchRequest{Query: "widget", Limit: ptr(0), Sort: []SortSpec{{Expr: "rank"}}})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Results) != 0 || res.Cursor != nil || res.TotalHits != 5 {
		t.Fatalf("limit 0: results=%v cursor=%v total=%d", hitIDs(res), res.Cursor, res.TotalHits)
	}
	if res, _ := s.Search("pg", SearchRequest{Query: "widget"}); len(res.Results) != 5 {
		t.Fatalf("absent limit: got %v", hitIDs(res))
	}
	_, err = s.Search("pg", SearchRequest{Limit: ptr(-1)})
	var ae *common.APIError
	if !errors.As(err, &ae) || ae.Status != 400 || ae.Message != "limit must be a non-negative number" {
		t.Fatalf("negative limit: err=%#v", err)
	}
	// A bad sort default is still a 400 with limit 0.
	if _, err := s.Search("pg", SearchRequest{Limit: ptr(0), Sort: []SortSpec{{Expr: "x", Default: true}}}); err == nil {
		t.Fatal("limit 0 must still validate the sort")
	}
}

// rank sorts descending unless desc is explicitly false; a field ascending unless desc is true.
func TestSortRankDirection(t *testing.T) {
	s := openTest(t)
	seedRanked(t, s, 3)
	for _, c := range []struct {
		desc *bool
		want []string
	}{
		{nil, []string{"w0", "w1", "w2"}},
		{ptr(true), []string{"w0", "w1", "w2"}},
		{ptr(false), []string{"w2", "w1", "w0"}},
	} {
		res, err := s.Search("pg", SearchRequest{Query: "widget", Sort: []SortSpec{{Expr: "rank", Desc: c.desc}}})
		if err != nil || !slices.Equal(hitIDs(res), c.want) {
			t.Errorf("desc=%v: got %v err=%v, want %v", c.desc, hitIDs(res), err, c.want)
		}
	}
}

// A page that pins fill entirely still carries a cursor to the natural results, and
// walking the cursor returns every document once with the pins in place.
func TestPinnedPagesPage(t *testing.T) {
	s := openTest(t)
	seedRanked(t, s, 5)
	s.ApplyConfig(map[string]any{"rules": jsonVal(t, `[
		{"when":{"query":"widget","match":"is"},"then":{"pin":[{"id":"promo","pos":0},{"id":"w4","pos":1}]}}
	]`)})
	var seen []string
	cursor := ""
	for pages := 0; pages < 20; pages++ {
		res, err := s.Search("pg", SearchRequest{Query: "widget", Limit: ptr(2), Cursor: cursor, IDsOnly: true})
		if err != nil {
			t.Fatal(err)
		}
		if pages == 0 && res.Cursor == nil {
			t.Fatal("a fully pinned first page must carry a cursor")
		}
		seen = append(seen, hitIDs(res)...)
		if res.Cursor == nil {
			break
		}
		cursor = *res.Cursor
	}
	if want := []string{"promo", "w4", "w0", "w1", "w2", "w3"}; !slices.Equal(seen, want) {
		t.Fatalf("got %v, want %v", seen, want)
	}
	res, _ := s.Search("pg", SearchRequest{Query: "widget", Limit: ptr(0)})
	if len(res.Results) != 0 || res.Cursor != nil || res.TotalHits != 6 {
		t.Fatalf("limit 0 with pins: results=%v cursor=%v total=%d", hitIDs(res), res.Cursor, res.TotalHits)
	}
}

// Reproduces the reported 1,500-doc cursor paging bug across distinct ranks, identical
// ranks, and ranks shared in batches of 200, plus rank ASC, field sorts, collapse, pins,
// mutation stability, and invalid/legacy cursor 400s.
func TestCursorReachesEveryMatch(t *testing.T) {
	walkAll := func(t *testing.T, s *Store, idx string, req SearchRequest) []string {
		t.Helper()
		var ids []string
		seenCursors := map[string]bool{}
		cursor := ""
		for pages := 0; pages < 100; pages++ {
			r := req
			r.Cursor = cursor
			res, err := s.Search(idx, r)
			if err != nil {
				t.Fatalf("page %d (cursor=%q): %v", pages, cursor, err)
			}
			if res.Cursor != nil {
				if *res.Cursor == cursor {
					t.Fatalf("page %d repeated cursor %q", pages, cursor)
				}
				if seenCursors[*res.Cursor] {
					t.Fatalf("page %d cycled back to cursor %q", pages, *res.Cursor)
				}
				seenCursors[*res.Cursor] = true
			}
			ids = append(ids, hitIDs(res)...)
			if res.Cursor == nil {
				return ids
			}
			cursor = *res.Cursor
		}
		t.Fatal("cursor pagination did not terminate within 100 pages")
		return nil
	}

	seed1500 := func(t *testing.T, s *Store, idx string, rankFn func(i int) int64) {
		t.Helper()
		for start := 0; start < 1500; start += 200 {
			end := min(start+200, 1500)
			batch := make([]Document, 0, end-start)
			for i := start; i < end; i++ {
				rk := rankFn(i)
				batch = append(batch, Document{
					ID:   fmt.Sprintf("d%04d", i),
					Rank: &rk,
					Fields: []Field{
						field("title", "text", "catalog item"),
						field("group", "atom", fmt.Sprintf("g%d", i)),
						field("price", "number", float64(1500-i)),
					},
				})
			}
			if _, err := s.Put(idx, batch); err != nil {
				t.Fatal(err)
			}
		}
	}

	for _, tc := range []struct {
		name   string
		rankFn func(i int) int64
	}{
		{"distinct", func(i int) int64 { return int64(i + 1) }},
		{"identical", func(int) int64 { return 42 }},
		{"batched_200", func(i int) int64 { return int64(i/200 + 1) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := openTest(t)
			seed1500(t, s, "idx", tc.rankFn)

			for _, limit := range []int{100, 50} {
				ids := walkAll(t, s, "idx", SearchRequest{Query: "", IDsOnly: true, Limit: ptr(limit)})
				if len(ids) != 1500 {
					t.Fatalf("limit=%d: got %d docs, want 1500", limit, len(ids))
				}
				uniq := map[string]bool{}
				for _, id := range ids {
					uniq[id] = true
				}
				if len(uniq) != 1500 {
					t.Fatalf("limit=%d: got %d unique docs, want 1500", limit, len(uniq))
				}
			}

			// Explicit rank ASC past 1,000
			asc := walkAll(t, s, "idx", SearchRequest{
				Query:   "",
				Sort:    []SortSpec{{Expr: "rank", Desc: ptr(false)}},
				IDsOnly: true,
				Limit:   ptr(100),
			})
			if len(asc) != 1500 {
				t.Fatalf("rank ASC: got %d docs, want 1500", len(asc))
			}
			if tc.name == "distinct" && (asc[0] != "d0000" || asc[1499] != "d1499") {
				t.Fatalf("rank ASC endpoints: first=%s last=%s", asc[0], asc[1499])
			}
		})
	}

	t.Run("field_sort_collapse_pins_and_validation", func(t *testing.T) {
		s := openTest(t)
		seed1500(t, s, "idx", func(i int) int64 { return int64(i + 1) })

		// Numeric field sort past 1,000
		byPrice := walkAll(t, s, "idx", SearchRequest{
			Query:   "",
			Sort:    []SortSpec{{Expr: "price", Desc: ptr(false)}},
			IDsOnly: true,
			Limit:   ptr(100),
		})
		if len(byPrice) != 1500 || byPrice[0] != "d1499" || byPrice[1499] != "d0000" {
			t.Fatalf("field sort: len=%d first=%s last=%s", len(byPrice), byPrice[0], byPrice[len(byPrice)-1])
		}

		// Collapse with sort_limit: 1500
		collapsed := walkAll(t, s, "idx", SearchRequest{
			Query:     "",
			Collapse:  &CollapseReq{Field: "group", Limit: 1},
			SortLimit: 1500,
			IDsOnly:   true,
			Limit:     ptr(100),
		})
		if len(collapsed) != 1500 {
			t.Fatalf("collapse: got %d, want 1500", len(collapsed))
		}

		// Pinned rule + paging past 1,000
		s.ApplyConfig(map[string]any{"rules": jsonVal(t, `[
			{"when":{"query":"catalog","match":"is"},"then":{"pin":[{"id":"d0000","pos":0},{"id":"d0001","pos":1}]}}
		]`)})
		pinned := walkAll(t, s, "idx", SearchRequest{Query: "catalog", IDsOnly: true, Limit: ptr(100)})
		if len(pinned) != 1500 || pinned[0] != "d0000" || pinned[1] != "d0001" {
			t.Fatalf("pinned: len=%d head=%v", len(pinned), pinned[:min(2, len(pinned))])
		}

		// Legacy {"o":100} cursor rejected with 400
		legacy := base64.RawURLEncoding.EncodeToString([]byte(`{"o":100}`))
		_, err := s.Search("idx", SearchRequest{Query: "", Cursor: legacy})
		var ae *common.APIError
		if !errors.As(err, &ae) || ae.Status != 400 {
			t.Fatalf("legacy cursor: expected 400, got %#v", err)
		}

		// Mismatched sort cursor rejected with 400
		p1, err := s.Search("idx", SearchRequest{Query: "", Limit: ptr(10), IDsOnly: true})
		if err != nil || p1.Cursor == nil {
			t.Fatalf("page 1: err=%v cursor=%v", err, p1.Cursor)
		}
		_, err = s.Search("idx", SearchRequest{
			Query:  "",
			Sort:   []SortSpec{{Expr: "price"}, {Expr: "rank"}},
			Cursor: *p1.Cursor,
		})
		if !errors.As(err, &ae) || ae.Status != 400 {
			t.Fatalf("mismatched sort cursor: expected 400, got %#v", err)
		}
	})

	t.Run("mutation_stability", func(t *testing.T) {
		s := openTest(t)
		seedRanked(t, s, 8)
		p1, err := s.Search("pg", SearchRequest{Query: "widget", Limit: ptr(3), IDsOnly: true})
		if err != nil || p1.Cursor == nil {
			t.Fatalf("page 1: err=%v cursor=%v", err, p1.Cursor)
		}
		if want := []string{"w0", "w1", "w2"}; !slices.Equal(hitIDs(p1), want) {
			t.Fatalf("page 1: got %v, want %v", hitIDs(p1), want)
		}
		// Insert two higher-ranked docs before fetching page 2
		r1, r2 := int64(500), int64(499)
		if _, err := s.Put("pg", []Document{
			{ID: "new1", Rank: &r1, Fields: []Field{field("body", "text", "widget")}},
			{ID: "new2", Rank: &r2, Fields: []Field{field("body", "text", "widget")}},
		}); err != nil {
			t.Fatal(err)
		}
		p2, err := s.Search("pg", SearchRequest{Query: "widget", Limit: ptr(3), IDsOnly: true, Cursor: *p1.Cursor})
		if err != nil {
			t.Fatal(err)
		}
		if want := []string{"w3", "w4", "w5"}; !slices.Equal(hitIDs(p2), want) {
			t.Fatalf("page 2 after inserts: got %v, want %v", hitIDs(p2), want)
		}
	})
}
