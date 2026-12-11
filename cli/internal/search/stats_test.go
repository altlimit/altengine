package search

import (
	"errors"
	"fmt"
	"testing"

	"github.com/altlimit/altengine/cli/internal/common"
)

// Every index of a namespace shares one database, so one index's size must leave its
// neighbours out — including ix10, whose table names start with ix1's.
func TestIndexStats(t *testing.T) {
	for _, dir := range []string{"", t.TempDir()} {
		s, err := NewManager(dir).Open("inst", "tenant", true)
		if err != nil {
			t.Fatal(err)
		}
		doc := func(id string) Document {
			return Document{ID: id, Fields: []Field{field("t", "text", "some words "+id)}}
		}
		if _, err := s.Put("small", []Document{doc("a"), doc("b")}); err != nil {
			t.Fatal(err)
		}
		before, err := s.Stats("small")
		if err != nil {
			t.Fatal(err)
		}
		if before.DocumentCount != 2 || before.SizeBytes <= 0 || before.CreatedAt <= 0 || before.Namespace != "tenant" || before.Name != "small" {
			t.Fatalf("stats = %+v", before)
		}
		for i := 0; i < 9; i++ { // the last of these is ix10
			docs := make([]Document, 100)
			for j := range docs {
				docs[j] = doc(fmt.Sprint(j))
			}
			if _, err := s.Put(fmt.Sprintf("other%d", i), docs); err != nil {
				t.Fatal(err)
			}
		}
		after, err := s.Stats("small")
		if err != nil || after.SizeBytes != before.SizeBytes {
			t.Fatalf("size moved from %d to %+v (err %v) when other indexes were written", before.SizeBytes, after, err)
		}
		big, err := s.Stats("other8")
		if err != nil || big.DocumentCount != 100 || big.SizeBytes <= after.SizeBytes {
			t.Fatalf("other8 = %+v (err %v), want 100 documents and more bytes than %d", big, err, after.SizeBytes)
		}
		var apiErr *common.APIError
		if _, err := s.Stats("nope"); !errors.As(err, &apiErr) || apiErr.Status != 404 {
			t.Fatalf("stats of a missing index = %v, want 404", err)
		}
	}
}
