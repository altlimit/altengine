// env.container.request and env.container.service, exercised through a real function.
//
// The container behind the service is an HTTP server this test runs; only `docker` is faked
// (container.FakeServiceRunner). So what a function sees here is what the forwarder really
// does — and the forwarder is the same one a service's address is served by.

package functions

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/altlimit/altengine/cli/internal/auth"
	"github.com/altlimit/altengine/cli/internal/container"
	"github.com/altlimit/altengine/cli/internal/control"
)

type serviceServer struct {
	t      *testing.T
	mux    *http.ServeMux
	runner *container.FakeServiceRunner
}

func newServiceServer(t *testing.T, backend http.Handler) *serviceServer {
	t.Helper()
	if backend == nil {
		backend = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			body, _ := io.ReadAll(r.Body)
			headers := map[string]string{}
			for k := range r.Header {
				headers[strings.ToLower(k)] = r.Header.Get(k)
			}
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("X-From-Service", "yes")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"method": r.Method, "path": r.URL.RequestURI(), "headers": headers, "body": string(body),
			})
		})
	}
	srv := httptest.NewServer(backend)
	t.Cleanup(srv.Close)
	_, port, _ := net.SplitHostPort(srv.Listener.Addr().String())
	runner := &container.FakeServiceRunner{}
	fmt.Sscanf(port, "%d", &runner.Port)

	reg, err := control.New("")
	if err != nil {
		t.Fatal(err)
	}
	a := auth.NewStore(true)
	mux := http.NewServeMux()
	svcs := container.NewServices(runner)
	svcs.ReadyPoll = 5 * time.Millisecond
	t.Cleanup(func() {
		if err := svcs.Close(); err != nil {
			t.Errorf("close: %v", err)
		}
	})
	container.NewHandler(reg, a, container.NewStore(nil), mux).WithServices(svcs).Register(mux)
	NewHandler(reg, a, memStore(), mux).Register(mux)
	if err := reg.SaveConfig(reg.GetOrCreate("container", "api"), map[string]any{"allowedImages": []any{"nginx:alpine"}}); err != nil {
		t.Fatal(err)
	}
	return &serviceServer{t: t, mux: mux, runner: runner}
}

func (s *serviceServer) api(method, path string, body any) *httptest.ResponseRecorder {
	s.t.Helper()
	var rd io.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		rd = bytes.NewReader(b)
	}
	req := httptest.NewRequest(method, path, rd)
	req.Header.Set("Authorization", "Bearer dev")
	rec := httptest.NewRecorder()
	s.mux.ServeHTTP(rec, req)
	if rec.Code >= 400 {
		s.t.Fatalf("%s %s: %d %s", method, path, rec.Code, rec.Body.String())
	}
	return rec
}

func (s *serviceServer) deploy(name string, def map[string]any) {
	s.t.Helper()
	def["image"] = "nginx:alpine"
	def["health"] = map[string]any{"path": "/healthz"}
	s.api("PUT", "/v1/container/api/services/"+name, def)
}

func (s *serviceServer) waitRunning(name string) {
	s.t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		svc := jsonBody(s.t, s.api("GET", "/v1/container/api/services/"+name, nil).Body.String())["service"].(map[string]any)
		if svc["status"] == "running" {
			return
		}
		if time.Now().After(deadline) {
			s.t.Fatalf("service %s is %v (%v)", name, svc["status"], svc["error"])
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// callsService is a function that sends one request to a service and reports what came back —
// or what was thrown.
const callsService = `export default { async fetch(request, env) {
	const url = new URL(request.url);
	const name = url.searchParams.get("svc") || "internal";
	try {
		const res = await env.container.request({ instance: "api" }, name,
			new Request("https://orders.internal/hello/world?x=1", {
				method: "POST",
				headers: { "content-type": "application/json", "x-mine": "kept", "x-ae-origin-auth": "forged" },
				body: JSON.stringify({ a: 1 }),
			}));
		const text = await res.text();
		return Response.json({
			isResponse: res instanceof Response, status: res.status, ok: res.ok,
			retryAfter: res.headers.get("retry-after"), fromService: res.headers.get("x-from-service"),
			contentType: res.headers.get("content-type"), text,
		});
	} catch (e) {
		return Response.json({ threw: String(e && e.message || e) });
	}
} };`

func TestContainerRequestReachesAPrivateServiceAndReturnsAResponse(t *testing.T) {
	s := newServiceServer(t, nil)
	s.deploy("internal", map[string]any{"public": false})
	deployFn(t, s.mux, "caller", callsService, map[string]string{"container:api": "write"})

	// The first call to a service that has never run is what brings it up, and it resolves to
	// the same 503 its address would give — a Response, not a throw.
	out := jsonBody(t, invoke(t, s.mux, "/fn/main/caller").Body.String())
	if out["isResponse"] != true || out["status"] != float64(503) || out["ok"] != false || out["retryAfter"] != "5" {
		t.Fatalf("the first call answers 503 with Retry-After: %v", out)
	}
	if !strings.Contains(fmt.Sprint(out["text"]), `"status":"starting"`) {
		t.Fatalf("503 body: %v", out["text"])
	}
	s.waitRunning("internal")

	out = jsonBody(t, invoke(t, s.mux, "/fn/main/caller").Body.String())
	if out["isResponse"] != true || out["status"] != float64(200) || out["ok"] != true || out["fromService"] != "yes" {
		t.Fatalf("a real Response from the service: %v", out)
	}
	seen := jsonBody(t, fmt.Sprint(out["text"]))
	if seen["method"] != "POST" || seen["path"] != "/hello/world?x=1" || seen["body"] != `{"a":1}` {
		t.Fatalf("the service gets the Request's method, path, query and body: %v", seen)
	}
	h := seen["headers"].(map[string]any)
	key := s.runner.Starts()[0].Env["AE_ORIGIN_AUTH"]
	if h["x-ae-origin-auth"] != key || h["x-mine"] != "kept" {
		t.Fatalf("the forwarder's origin key, not the caller's: %v", h)
	}
	// The Request's host is what the service is told the request was for; there is no client
	// address to forward.
	if h["x-forwarded-host"] != "orders.internal" || h["x-forwarded-proto"] != "https" {
		t.Fatalf("forwarding headers: %v", h)
	}
	if _, has := h["x-forwarded-for"]; has {
		t.Fatalf("a function's call forwards no client address: %v", h)
	}

	// The binding is the ONLY way in: the service has no address.
	if rec := invoke(t, s.mux, "/run/api--internal/hello"); rec.Code != 404 {
		t.Fatalf("a private service's address must be 404, got %d", rec.Code)
	}
}

func TestContainerRequestNeedsWriteAndServiceNeedsRead(t *testing.T) {
	s := newServiceServer(t, nil)
	s.deploy("internal", map[string]any{"public": false})
	deployFn(t, s.mux, "reader", callsService, map[string]string{"container:api": "read"})
	out := jsonBody(t, invoke(t, s.mux, "/fn/main/reader").Body.String())
	if !strings.Contains(fmt.Sprint(out["threw"]), "env.container.request") || !strings.Contains(fmt.Sprint(out["threw"]), "insufficient grant") {
		t.Fatalf("request on a read grant must be refused: %v", out)
	}
	if len(s.runner.Starts()) != 0 {
		t.Fatal("a refused call must not have started the service")
	}
	// A grant on a different instance reaches nothing here.
	deployFn(t, s.mux, "elsewhere", callsService, map[string]string{"container:other": "full"})
	if out := jsonBody(t, invoke(t, s.mux, "/fn/main/elsewhere").Body.String()); !strings.Contains(fmt.Sprint(out["threw"]), "insufficient grant") {
		t.Fatalf("a grant on another instance must be refused: %v", out)
	}

	// `service` is a read, and returns the service as the API does.
	deployFn(t, s.mux, "looks", `export default { async fetch(request, env) {
		const svc = await env.container.service({ instance: "api" }, "internal");
		let missing = "";
		try { await env.container.service({ instance: "api" }, "nope"); } catch (e) { missing = String(e.message || e); }
		return Response.json({ svc, missing });
	} };`, map[string]string{"container:api": "read"})
	got := jsonBody(t, invoke(t, s.mux, "/fn/main/looks").Body.String())
	svc, _ := got["svc"].(map[string]any)
	if svc["name"] != "internal" || svc["status"] != "idle" || svc["public"] != false || svc["url"] != nil || svc["image"] != "nginx:alpine" {
		t.Fatalf("service(): %v", got)
	}
	if !strings.Contains(fmt.Sprint(got["missing"]), "no service 'nope' in this container instance") {
		t.Fatalf("an unknown service: %v", got["missing"])
	}
}

func TestContainerRequestRefusals(t *testing.T) {
	s := newServiceServer(t, nil)
	s.deploy("internal", map[string]any{"public": false})
	deployFn(t, s.mux, "caller", callsService, map[string]string{"container": "write"})

	out := jsonBody(t, invoke(t, s.mux, "/fn/main/caller?svc=nope").Body.String())
	if !strings.Contains(fmt.Sprint(out["threw"]), "no service 'nope'") {
		t.Fatalf("an unknown service throws, as hosted: %v", out)
	}
	out = jsonBody(t, invoke(t, s.mux, "/fn/main/caller?svc=Not-A-Name").Body.String())
	if !strings.Contains(fmt.Sprint(out["threw"]), "a service name is") {
		t.Fatalf("a bad name: %v", out)
	}

	deployFn(t, s.mux, "sloppy", `export default { async fetch(request, env) {
		try { await env.container.request({ instance: "api" }, "internal", "/just/a/path"); }
		catch (e) { return new Response(String(e.message || e)); }
		return new Response("no error");
	} };`, map[string]string{"container": "write"})
	if body := invoke(t, s.mux, "/fn/main/sloppy").Body.String(); !strings.Contains(body, "request must be a Request") {
		t.Fatalf("anything but a Request is refused: %s", body)
	}

	// A stopped service is not woken through the binding either.
	s.api("POST", "/v1/container/api/services/internal/stop", nil)
	out = jsonBody(t, invoke(t, s.mux, "/fn/main/caller").Body.String())
	if out["status"] != float64(503) || out["retryAfter"] != nil || !strings.Contains(fmt.Sprint(out["text"]), `"status":"stopped"`) {
		t.Fatalf("a stopped service answers 503 stopped: %v", out)
	}
	if len(s.runner.Starts()) != 0 {
		t.Fatal("a stopped service must not be started by a function's call")
	}
}

func TestContainerRequestRefusesAResponseItCannotHold(t *testing.T) {
	chunk := bytes.Repeat([]byte("x"), 1<<20)
	s := newServiceServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/healthz" {
			return
		}
		for i := 0; i < (maxServiceResponse>>20)+1; i++ {
			if _, err := w.Write(chunk); err != nil {
				return
			}
		}
	}))
	s.deploy("big", map[string]any{})
	s.api("POST", "/v1/container/api/services/big/start", nil)
	s.waitRunning("big")
	deployFn(t, s.mux, "caller", callsService, map[string]string{"container": "write"})
	out := jsonBody(t, invoke(t, s.mux, "/fn/main/caller?svc=big").Body.String())
	// Said, not trimmed: a body cut short that still parses is worse than an error.
	if !strings.Contains(fmt.Sprint(out["threw"]), "larger than 32 MB") {
		t.Fatalf("an oversized response must be refused, not truncated: %v", out["threw"])
	}
}
