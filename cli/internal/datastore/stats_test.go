package datastore

import (
	"encoding/json"
	"errors"
	"testing"

	"github.com/altlimit/altengine/cli/internal/common"
)

func TestNamespaceStats(t *testing.T) {
	for _, dir := range []string{"", t.TempDir()} {
		m := NewManager(dir)
		s, err := m.Open("inst", "tenant", "uuid")
		if err != nil {
			t.Fatal(err)
		}
		for _, col := range []string{"users", "orders"} {
			if _, _, err := s.Put(col, []PutDoc{{Key: "a", Data: json.RawMessage(`{"x":1}`)}}); err != nil {
				t.Fatal(err)
			}
		}
		st, err := m.Stats("inst", "tenant")
		if err != nil {
			t.Fatal(err)
		}
		if st.DocumentCount != 2 || st.SizeBytes <= 0 || st.CreatedAt <= 0 || st.Namespace != "tenant" {
			t.Fatalf("stats = %+v", st)
		}
		var apiErr *common.APIError
		if _, err := m.Stats("inst", "nope"); !errors.As(err, &apiErr) || apiErr.Status != 404 {
			t.Fatalf("stats of a missing namespace = %v, want 404", err)
		}
		if ns := m.Namespaces("inst"); len(ns) != 1 {
			t.Fatalf("asking about a missing namespace created it: %q", ns)
		}
	}
}
