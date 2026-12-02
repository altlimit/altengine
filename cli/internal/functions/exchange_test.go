package functions

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// A function is a request and a response, as hosted: no WebSocket, a response of at most 32 MB,
// and 60 seconds to answer. Binding errors carry their code and status.

func TestWebSocketIsRefusedBeforeTheFunctionRuns(t *testing.T) {
	mux := newTestServer(t)
	deployFn(t, mux, "hello", `export default { async fetch() { return new Response("RAN"); } };`, nil)
	rec := invoke(t, mux, "/fn/main/hello", func(r *http.Request) { r.Header.Set("Upgrade", "websocket") })
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "UNSUPPORTED") || !strings.Contains(rec.Body.String(), "channel") {
		t.Fatalf("a WebSocket must be refused, pointing at channels: %d %s", rec.Code, rec.Body.String())
	}
}

func TestResponseOverTheLimitIsRefused(t *testing.T) {
	old := maxResponseBytes
	maxResponseBytes = 1024
	defer func() { maxResponseBytes = old }()
	mux := newTestServer(t)
	deployFn(t, mux, "big", `export default { async fetch() { return new Response("a".repeat(2048)); } };`, nil)
	deployFn(t, mux, "small", `export default { async fetch() { return new Response("a".repeat(1000)); } };`, nil)
	rec := invoke(t, mux, "/fn/main/big")
	if rec.Code != 500 || !strings.Contains(rec.Body.String(), "RESPONSE_TOO_LARGE") || !strings.Contains(rec.Body.String(), "blob storage") {
		t.Fatalf("a response over the limit must be refused: %d %s", rec.Code, rec.Body.String())
	}
	if rec := invoke(t, mux, "/fn/main/small"); rec.Code != 200 || rec.Body.Len() != 1000 {
		t.Fatalf("a response within the limit must arrive whole: %d %d", rec.Code, rec.Body.Len())
	}
}

func TestFunctionPastTheDeadlineIsA504(t *testing.T) {
	old := invocationTimeout
	invocationTimeout = 200 * time.Millisecond
	defer func() { invocationTimeout = old }()
	mux := newTestServer(t)
	deployFn(t, mux, "spin", `export default { async fetch() { for (;;) {} } };`, nil)
	rec := invoke(t, mux, "/fn/main/spin")
	if rec.Code != http.StatusGatewayTimeout || !strings.Contains(rec.Body.String(), "DEADLINE_EXCEEDED") {
		t.Fatalf("a function past the deadline must be a 504: %d %s", rec.Code, rec.Body.String())
	}
}

func TestBindingErrorCarriesCodeAndStatus(t *testing.T) {
	mux := newTestServer(t)
	report := `return Response.json({ isError: e instanceof Error, code: e.code, status: e.status, message: e.message });`
	deployFn(t, mux, "denied", `export default { async fetch(request, env) {
		try { await env.datastore.get({ instance: "otherdb" }, "notes", ["k"]); return new Response("REACHED"); }
		catch (e) { `+report+` }
	} };`, map[string]string{"datastore:maindb": "full"})
	deployFn(t, mux, "badarg", `export default { async fetch(request, env) {
		try { await env.datastore.get(undefined, "notes", ["k"]); return new Response("REACHED"); }
		catch (e) { `+report+` }
	} };`, map[string]string{"datastore:maindb": "full"})

	for path, want := range map[string]struct {
		code   string
		status float64
	}{"/fn/main/denied": {"PERMISSION_DENIED", 403}, "/fn/main/badarg": {"INVALID_ARGUMENT", 400}} {
		rec := invoke(t, mux, path)
		var got map[string]any
		if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
			t.Fatalf("%s: %s", path, rec.Body.String())
		}
		if got["isError"] != true || got["code"] != want.code || got["status"] != want.status {
			t.Fatalf("%s: the thrown error must carry its code and status: %v", path, got)
		}
	}
}

func TestUndeclaredBodyIsTakenUpToOneMB(t *testing.T) {
	small := httptest.NewRequest("POST", "/", io.NopCloser(bytes.NewReader(make([]byte, 1000))))
	small.ContentLength = -1
	if got, err := readBody(small); err != nil || len(got) != 1000 {
		t.Fatalf("a small undeclared body must be read whole: %d %v", len(got), err)
	}
	big := httptest.NewRequest("POST", "/", io.NopCloser(bytes.NewReader(make([]byte, MaxUndeclaredRequestBytes+1))))
	big.ContentLength = -1
	if _, err := readBody(big); !errors.Is(err, ErrLengthRequired) {
		t.Fatalf("an undeclared body over 1 MB must ask for its length, got %v", err)
	}
}
