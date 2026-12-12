package altengine

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

// usageServer bills every index call differently, so a mix-up between them shows.
func usageServer(t *testing.T) *SearchIndex {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/search"):
			fmt.Fprint(w, `{"results":[{"id":"a"}],"usage":{"queries":1,"reads":3,"rows_written":0}}`)
		case strings.HasSuffix(r.URL.Path, "/documents/get"):
			fmt.Fprint(w, `{"documents":[{"id":"a"}],"usage":{"queries":0,"reads":2,"rows_written":0}}`)
		case strings.HasSuffix(r.URL.Path, "/documents/delete"):
			fmt.Fprint(w, `{"deleted":1,"usage":{"queries":0,"reads":0,"rows_written":20}}`)
		case r.Method == http.MethodGet:
			fmt.Fprint(w, `{"ids":["a"],"usage":{"queries":0,"reads":5,"rows_written":0}}`)
		default:
			fmt.Fprint(w, `{"ids":["a"],"usage":{"queries":0,"reads":0,"rows_written":40}}`)
		}
	}))
	t.Cleanup(srv.Close)
	return New(WithBaseURL(srv.URL), WithAPIKey("k")).Search("s").Index("i")
}

func TestWithUsageAddsUpEveryCall(t *testing.T) {
	idx := usageServer(t)
	var used CallUsage
	ctx := WithUsage(context.Background(), &used)
	if ids, err := idx.Put(ctx, []SearchDocument{{ID: "a"}}); err != nil || len(ids) != 1 {
		t.Fatalf("put = %v, %v", ids, err)
	}
	if _, err := idx.Get(ctx, "a"); err != nil {
		t.Fatal(err)
	}
	if n, err := idx.Delete(ctx, []string{"a"}); err != nil || n != 1 {
		t.Fatalf("delete = %v, %v", n, err)
	}
	res, err := idx.Search(ctx, SearchRequest{Query: "x"})
	if err != nil || res.Usage != (CallUsage{Queries: 1, Reads: 3}) {
		t.Fatalf("search usage = %+v, %v", res, err)
	}
	page, err := idx.ListDocuments(ctx, ListDocumentsOptions{IDsOnly: true})
	if err != nil || page.Usage != (CallUsage{Reads: 5}) {
		t.Fatalf("list usage = %+v, %v", page, err)
	}
	if want := (CallUsage{Queries: 1, Reads: 10, RowsWritten: 60}); used != want {
		t.Fatalf("used = %+v, want %+v", used, want)
	}
}

func TestWithUsageConcurrentCalls(t *testing.T) {
	idx := usageServer(t)
	var used CallUsage
	ctx := WithUsage(context.Background(), &used)
	var wg sync.WaitGroup
	for range 20 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := idx.Put(ctx, []SearchDocument{{ID: "a"}}); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	if used.RowsWritten != 20*40 {
		t.Fatalf("rows written = %d, want %d", used.RowsWritten, 20*40)
	}
}
