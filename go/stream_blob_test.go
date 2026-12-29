package altengine_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	altengine "github.com/altlimit/altengine/go"
)

func TestChannelCreateStream(t *testing.T) {
	var gotMethod, gotPath, gotAuth string
	var gotBody map[string]any

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotMethod = r.Method
		gotPath = r.URL.Path
		gotAuth = r.Header.Get("Authorization")
		gotBody = nil
		_ = json.NewDecoder(r.Body).Decode(&gotBody)

		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"stream_id":       "st_abc123",
			"expires_at":      1760000000,
			"max_peers":       4,
			"max_frame_bytes": 524288,
			"max_bytes":       1048576,
			"ws_endpoint":     "wss://api.altengine.net/v1/channel/chat/streams/st_abc123/connect",
			"host_token":      "h.h.h",
			"peer_token":      "p.p.p",
			"host_protocols":  []string{"altengine.v1", "altengine.token.h.h.h"},
			"peer_protocols":  []string{"altengine.v1", "altengine.token.p.p.p"},
		})
	}))
	defer srv.Close()

	ae := altengine.New(altengine.WithBaseURL(srv.URL), altengine.WithAPIKey("ae_test"))
	res, err := ae.Channel("chat").CreateStream(context.Background(), altengine.StreamRequest{
		StreamID:   "st_abc123",
		TTLSeconds: 1800,
		MaxPeers:   4,
		MaxBytes:   1048576,
	})
	if err != nil {
		t.Fatalf("CreateStream: %v", err)
	}
	if gotMethod != "POST" || gotPath != "/v1/channel/chat/streams" || gotAuth != "Bearer ae_test" {
		t.Fatalf("request = %s %s auth=%q", gotMethod, gotPath, gotAuth)
	}
	if gotBody["stream_id"] != "st_abc123" || gotBody["ttl_seconds"].(float64) != 1800 ||
		gotBody["max_peers"].(float64) != 4 || gotBody["max_bytes"].(float64) != 1048576 {
		t.Fatalf("body = %v", gotBody)
	}
	if res.StreamID != "st_abc123" || res.ExpiresAt != 1760000000 ||
		res.MaxPeers != 4 || res.MaxFrameBytes != 524288 || res.MaxBytes != 1048576 {
		t.Fatalf("res = %+v", res)
	}
	if res.HostToken != "h.h.h" || res.PeerToken != "p.p.p" ||
		len(res.HostProtocols) != 2 || res.HostProtocols[1] != "altengine.token.h.h.h" ||
		len(res.PeerProtocols) != 2 || res.PeerProtocols[1] != "altengine.token.p.p.p" {
		t.Fatalf("tokens/protocols = %+v", res)
	}
	if res.WSEndpoint != "wss://api.altengine.net/v1/channel/chat/streams/st_abc123/connect" {
		t.Fatalf("ws_endpoint = %q", res.WSEndpoint)
	}
}

func TestBlobClientOperations(t *testing.T) {
	stored := map[string][]byte{}
	records := map[string]altengine.BlobRecord{}
	var storageAuthSeen string
	var listQuery string
	var deletedIDs []string

	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == "POST" && r.URL.Path == "/v1/blob/files/uploads":
			if r.Header.Get("Authorization") != "Bearer ae_blob" {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			var req altengine.BlobUploadRequest
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				t.Errorf("decode upload req: %v", err)
			}
			ct := req.ContentType
			if ct == "" {
				ct = "application/octet-stream"
			}
			isPub := req.Public != nil && *req.Public
			id := "blob_1"
			records[id] = altengine.BlobRecord{
				ID:          id,
				Name:        req.Name,
				Size:        req.Size,
				ContentType: ct,
				ETag:        `"etag1"`,
				Status:      "pending",
				Public:      isPub,
				Created:     1700000000000,
				Updated:     1700000000000,
				Meta:        req.Meta,
				BlobKey:     "blob:inst1:" + id,
			}
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":         id,
				"blobkey":    "blob:inst1:" + id,
				"upload_url": srv.URL + "/_blob/inst1/" + id + "?sig=put",
				"expires_at": 1700000900000,
				"required_headers": map[string]string{
					"content-length": "11",
					"content-type":   ct,
				},
				"method": "PUT",
			})

		case r.Method == "PUT" && r.URL.Path == "/_blob/inst1/blob_1":
			storageAuthSeen = r.Header.Get("Authorization")
			data, err := io.ReadAll(r.Body)
			if err != nil {
				t.Errorf("read put body: %v", err)
			}
			stored["blob_1"] = data
			rec := records["blob_1"]
			rec.Status = "ready"
			rec.Size = int64(len(data))
			rec.ContentType = r.Header.Get("Content-Type")
			records["blob_1"] = rec
			w.WriteHeader(http.StatusOK)

		case r.Method == "GET" && r.URL.Path == "/v1/blob/files/blob_1":
			if r.Header.Get("Authorization") != "Bearer ae_blob" {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			rec, ok := records["blob_1"]
			if !ok {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusNotFound)
				_, _ = w.Write([]byte(`{"error":{"code":"NOT_FOUND","message":"blob not found"}}`))
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"blob":         rec,
				"download_url": srv.URL + "/_blob/inst1/blob_1?sig=get",
				"expires_at":   1700000300000,
			})

		case r.Method == "GET" && r.URL.Path == "/_blob/inst1/blob_1":
			storageAuthSeen = r.Header.Get("Authorization")
			w.Header().Set("Content-Type", records["blob_1"].ContentType)
			_, _ = w.Write(stored["blob_1"])

		case r.Method == "GET" && r.URL.Path == "/v1/blob/files":
			if r.Header.Get("Authorization") != "Bearer ae_blob" {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			listQuery = r.URL.RawQuery
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"blobs":  []altengine.BlobRecord{records["blob_1"]},
				"cursor": "next_cur",
			})

		case r.Method == "POST" && r.URL.Path == "/v1/blob/files/delete":
			if r.Header.Get("Authorization") != "Bearer ae_blob" {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			var body struct {
				IDs []string `json:"ids"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			deletedIDs = body.IDs
			deleted := 0
			for _, id := range body.IDs {
				if _, ok := records[id]; ok {
					delete(records, id)
					delete(stored, id)
					deleted++
				}
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{"deleted": deleted})

		default:
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"error":{"code":"NOT_FOUND","message":"not found"}}`))
		}
	}))
	defer srv.Close()

	ae := altengine.New(altengine.WithBaseURL(srv.URL), altengine.WithAPIKey("ae_blob"))
	blobs := ae.Blob("files")
	ctx := context.Background()

	// CreateUpload directly.
	minted, err := blobs.CreateUpload(ctx, altengine.BlobUploadRequest{
		Name:        "hello.txt",
		Size:        11,
		ContentType: "text/plain",
	})
	if err != nil {
		t.Fatalf("CreateUpload: %v", err)
	}
	if minted.ID != "blob_1" || minted.Method != "PUT" || minted.UploadURL == "" || minted.RequiredHeaders["content-type"] != "text/plain" {
		t.Fatalf("minted = %+v", minted)
	}

	// Put (two-step reserve + PUT bytes + metadata read).
	payload := []byte("hello world")
	pub := true
	rec, err := blobs.Put(ctx, "hello.txt", payload, altengine.BlobPutOptions{
		ContentType: "text/plain",
		Public:      &pub,
		Meta:        map[string]any{"author": "ada"},
	})
	if err != nil {
		t.Fatalf("Put: %v", err)
	}
	if storageAuthSeen != "" {
		t.Fatalf("API key leaked to presigned PUT URL: %q", storageAuthSeen)
	}
	if rec.ID != "blob_1" || rec.Name != "hello.txt" || rec.Size != 11 || rec.Status != "ready" || !rec.Public || rec.ContentType != "text/plain" {
		t.Fatalf("rec = %+v", rec)
	}

	// Get metadata + signed download URL.
	dl, err := blobs.Get(ctx, "blob_1")
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if dl.Blob.ID != "blob_1" || dl.DownloadURL == "" || dl.ExpiresAt != 1700000300000 {
		t.Fatalf("dl = %+v", dl)
	}

	// Bytes downloads the object bytes without sending the API key to storage.
	gotBytes, err := blobs.Bytes(ctx, "blob_1")
	if err != nil {
		t.Fatalf("Bytes: %v", err)
	}
	if storageAuthSeen != "" {
		t.Fatalf("API key leaked to presigned GET URL: %q", storageAuthSeen)
	}
	if !bytes.Equal(gotBytes, payload) {
		t.Fatalf("Bytes = %q, want %q", gotBytes, payload)
	}

	// List with options.
	page, err := blobs.List(ctx, altengine.BlobListOptions{Prefix: "hello", Limit: 10, Cursor: "c0"})
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if listQuery != "cursor=c0&limit=10&prefix=hello" {
		t.Fatalf("listQuery = %q", listQuery)
	}
	if len(page.Blobs) != 1 || page.Blobs[0].ID != "blob_1" || page.Cursor != "next_cur" {
		t.Fatalf("page = %+v", page)
	}

	// Delete.
	n, err := blobs.Delete(ctx, []string{"blob_1", "missing"})
	if err != nil {
		t.Fatalf("Delete: %v", err)
	}
	if n != 1 || len(deletedIDs) != 2 || deletedIDs[0] != "blob_1" {
		t.Fatalf("deleted=%d ids=%v", n, deletedIDs)
	}

	// Get after delete returns structured 404 *APIError.
	_, err = blobs.Get(ctx, "blob_1")
	var apiErr *altengine.APIError
	if !errors.As(err, &apiErr) || apiErr.Status != http.StatusNotFound || apiErr.Code != "NOT_FOUND" {
		t.Fatalf("expected 404 APIError, got %v", err)
	}
}
