package altengine

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
)

const defaultBlobContentType = "application/octet-stream"

// BlobRecord is one stored blob object.
type BlobRecord struct {
	ID          string         `json:"id"`
	Name        string         `json:"name"`
	Size        int64          `json:"size"`
	ContentType string         `json:"content_type"`
	ETag        string         `json:"etag"`
	Status      string         `json:"status"`
	Public      bool           `json:"public"`
	Created     int64          `json:"created"`
	Updated     int64          `json:"updated"`
	Meta        map[string]any `json:"meta,omitempty"`
	BlobKey     string         `json:"blobkey"`
	// URL is the stable public URL when Public is true, or empty when private.
	URL string `json:"url"`
}

// BlobUploadRequest reserves an object id and mints a presigned PUT URL.
type BlobUploadRequest struct {
	Name string `json:"name,omitempty"`
	// Size is the exact byte length to upload (required, signed into the URL).
	Size int64 `json:"size"`
	// ContentType defaults to "application/octet-stream".
	ContentType string `json:"content_type,omitempty"`
	// Public omits to take the instance's default.
	Public *bool          `json:"public,omitempty"`
	Meta   map[string]any `json:"meta,omitempty"`
}

// BlobUploadResponse is a minted presigned upload reservation.
type BlobUploadResponse struct {
	ID              string            `json:"id"`
	BlobKey         string            `json:"blobkey"`
	UploadURL       string            `json:"upload_url"`
	ExpiresAt       int64             `json:"expires_at"`
	RequiredHeaders map[string]string `json:"required_headers"`
	Method          string            `json:"method"`
}

// BlobPutOptions configures BlobClient.Put.
type BlobPutOptions struct {
	// ContentType defaults to "application/octet-stream".
	ContentType string
	// Public omits to take the instance's default.
	Public *bool
	Meta   map[string]any
}

// BlobDownload is an object's metadata plus a short-lived signed download URL.
type BlobDownload struct {
	Blob        BlobRecord `json:"blob"`
	DownloadURL string     `json:"download_url"`
	ExpiresAt   int64      `json:"expires_at"`
}

// BlobListOptions filters and paginates BlobClient.List.
type BlobListOptions struct {
	Prefix string
	Limit  int
	Cursor string
}

// BlobPage is one page of stored blob objects.
type BlobPage struct {
	Blobs  []BlobRecord `json:"blobs"`
	Cursor string       `json:"cursor"`
}

// BlobClient is the client for one blob instance (/v1/blob/{instance}).
type BlobClient struct {
	Instance string
	http     *transport
	base     string
}

// Blob binds a client for a blob instance.
func (c *Client) Blob(instance string) *BlobClient {
	return &BlobClient{Instance: instance, http: c.http, base: "/v1/blob/" + seg(instance)}
}

// CreateUpload reserves a blob id and mints a presigned upload URL.
// Not retried automatically so retries do not create orphan reservations.
func (c *BlobClient) CreateUpload(ctx context.Context, req BlobUploadRequest) (*BlobUploadResponse, error) {
	var out BlobUploadResponse
	err := c.http.do(ctx, request{
		method:  "POST",
		path:    c.base + "/uploads",
		body:    req,
		noRetry: true,
	}, &out)
	if err != nil {
		return nil, err
	}
	return &out, nil
}

// Put stores bytes via the two-step presigned upload flow (reserve + PUT bytes)
// and returns the committed object metadata.
func (c *BlobClient) Put(ctx context.Context, name string, data []byte, opts ...BlobPutOptions) (*BlobRecord, error) {
	var opt BlobPutOptions
	if len(opts) > 0 {
		opt = opts[0]
	}
	contentType := strings.TrimSpace(opt.ContentType)
	if contentType == "" {
		contentType = defaultBlobContentType
	}
	minted, err := c.CreateUpload(ctx, BlobUploadRequest{
		Name:        name,
		Size:        int64(len(data)),
		ContentType: contentType,
		Public:      opt.Public,
		Meta:        opt.Meta,
	})
	if err != nil {
		return nil, err
	}

	method := minted.Method
	if method == "" {
		method = http.MethodPut
	}
	reqCtx, cancel := c.transferContext(ctx)
	defer cancel()

	hr, err := http.NewRequestWithContext(reqCtx, method, minted.UploadURL, bytes.NewReader(data))
	if err != nil {
		return nil, err
	}
	hr.ContentLength = int64(len(data))
	hr.Header.Set("User-Agent", UserAgent)
	for k, v := range minted.RequiredHeaders {
		if strings.EqualFold(k, "content-length") {
			continue
		}
		hr.Header.Set(k, v)
	}
	if hr.Header.Get("Content-Type") == "" {
		hr.Header.Set("Content-Type", contentType)
	}

	res, err := c.http.client.Do(hr)
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()
	if res.StatusCode < 200 || res.StatusCode > 299 {
		return nil, toAPIError(res)
	}
	_, _ = io.Copy(io.Discard, res.Body)

	dl, err := c.Get(ctx, minted.ID)
	if err != nil {
		return nil, err
	}
	return &dl.Blob, nil
}

// Get returns a blob's metadata and a short-lived signed download URL.
func (c *BlobClient) Get(ctx context.Context, id string) (*BlobDownload, error) {
	var out BlobDownload
	err := c.http.do(ctx, request{
		method: "GET",
		path:   c.base + "/" + seg(id),
	}, &out)
	if err != nil {
		return nil, err
	}
	return &out, nil
}

// Bytes fetches a blob's signed download URL and downloads its raw bytes.
func (c *BlobClient) Bytes(ctx context.Context, id string) ([]byte, error) {
	dl, err := c.Get(ctx, id)
	if err != nil {
		return nil, err
	}
	reqCtx, cancel := c.transferContext(ctx)
	defer cancel()

	hr, err := http.NewRequestWithContext(reqCtx, http.MethodGet, dl.DownloadURL, nil)
	if err != nil {
		return nil, err
	}
	hr.Header.Set("User-Agent", UserAgent)

	res, err := c.http.client.Do(hr)
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()
	if res.StatusCode < 200 || res.StatusCode > 299 {
		return nil, toAPIError(res)
	}
	return io.ReadAll(res.Body)
}

// List returns one page of stored blobs, newest first.
func (c *BlobClient) List(ctx context.Context, opts ...BlobListOptions) (*BlobPage, error) {
	q := url.Values{}
	if len(opts) > 0 {
		o := opts[0]
		if o.Prefix != "" {
			q.Set("prefix", o.Prefix)
		}
		if o.Limit > 0 {
			q.Set("limit", strconv.Itoa(o.Limit))
		}
		if o.Cursor != "" {
			q.Set("cursor", o.Cursor)
		}
	}
	var out BlobPage
	err := c.http.do(ctx, request{
		method: "GET",
		path:   c.base,
		query:  q,
	}, &out)
	if err != nil {
		return nil, err
	}
	return &out, nil
}

// Delete removes up to 200 blobs by id; missing ids are ignored.
// Requires a full grant. Returns the number actually deleted.
func (c *BlobClient) Delete(ctx context.Context, ids []string) (int, error) {
	var out struct {
		Deleted int `json:"deleted"`
	}
	err := c.http.do(ctx, request{
		method:  "POST",
		path:    c.base + "/delete",
		body:    map[string]any{"ids": ids},
		noRetry: true,
	}, &out)
	if err != nil {
		return 0, err
	}
	return out.Deleted, nil
}

func (c *BlobClient) transferContext(ctx context.Context) (context.Context, context.CancelFunc) {
	if _, hasDeadline := ctx.Deadline(); hasDeadline {
		return ctx, func() {}
	}
	return context.WithTimeout(ctx, c.http.timeout)
}
