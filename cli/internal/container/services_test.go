package container

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/altlimit/altengine/cli/internal/auth"
	"github.com/altlimit/altengine/cli/internal/common"
	"github.com/altlimit/altengine/cli/internal/control"
)

// Services are tested the way jobs are: with a runner that is not Docker. What stands in for
// the container is an HTTP server the test runs itself, so the readiness check and the
// forwarder are exercised against a real socket and only `docker` is faked.

type serviceStack struct {
	t       *testing.T
	reg     *control.Registry
	mux     *http.ServeMux
	h       *Handler
	svcs    *Services
	runner  *FakeServiceRunner
	backend *httptest.Server
	inst    *control.Instance
}

// echo answers with what it was sent, plus the response headers a forwarder must not pass on.
func echo(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path == "/healthz" {
		w.WriteHeader(204)
		return
	}
	body, _ := io.ReadAll(r.Body)
	headers := map[string]string{}
	for k := range r.Header {
		headers[strings.ToLower(k)] = r.Header.Get(k)
	}
	w.Header().Set("Server", "backend/1")
	w.Header().Set("Via", "1.1 somewhere")
	w.Header().Set(providerHeaderPrefix+"request-id", "abc")
	w.Header().Add("Set-Cookie", "sid=1; Path=/; Domain=example.com; HttpOnly")
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"method": r.Method, "path": r.URL.RequestURI(), "host": r.Host, "headers": headers, "body": string(body),
	})
}

func newServiceStack(t *testing.T, backend http.Handler, auths ...*auth.Store) *serviceStack {
	t.Helper()
	if backend == nil {
		backend = http.HandlerFunc(echo)
	}
	reg, err := control.New("")
	if err != nil {
		t.Fatal(err)
	}
	a := auth.NewStore(true)
	if len(auths) > 0 {
		a = auths[0]
	}
	srv := httptest.NewServer(backend)
	t.Cleanup(srv.Close)
	_, port, _ := net.SplitHostPort(srv.Listener.Addr().String())
	runner := &FakeServiceRunner{}
	fmt.Sscanf(port, "%d", &runner.Port)

	svcs := NewServices(runner)
	svcs.ReadyPoll = 5 * time.Millisecond
	svcs.StartupLimit = 2 * time.Second
	t.Cleanup(func() {
		if err := svcs.Close(); err != nil {
			t.Errorf("close: %v", err)
		}
	})
	mux := http.NewServeMux()
	h := NewHandler(reg, a, NewStore(&fakeRunner{avail: true}), mux).WithServices(svcs)
	h.Register(mux)

	inst := reg.GetOrCreate("container", "api")
	s := &serviceStack{t: t, reg: reg, mux: mux, h: h, svcs: svcs, runner: runner, backend: srv, inst: inst}
	// Room for three: an instance holds ONE service by default, and most of these tests are about
	// what several do to each other. The default itself is TestMaxServicesAndTheMonthlyCeiling's.
	s.config(map[string]any{"allowedImages": []any{"nginx:alpine", "ghcr.io/acme/*"}, "maxServices": 3})
	return s
}

func (s *serviceStack) config(changes map[string]any) {
	s.t.Helper()
	if err := s.reg.SaveConfig(s.inst, changes); err != nil {
		s.t.Fatalf("config: %v", err)
	}
}

func (s *serviceStack) do(method, path string, body any, opts ...func(*http.Request)) *httptest.ResponseRecorder {
	s.t.Helper()
	var rd io.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		rd = bytes.NewReader(b)
	}
	req := httptest.NewRequest(method, path, rd)
	req.Header.Set("Authorization", "Bearer dev")
	for _, o := range opts {
		o(req)
	}
	rec := httptest.NewRecorder()
	s.mux.ServeHTTP(rec, req)
	return rec
}

func decode(t *testing.T, rec *httptest.ResponseRecorder) map[string]any {
	t.Helper()
	var out map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("not JSON (%d): %s", rec.Code, rec.Body.String())
	}
	return out
}

// deploy PUTs a definition and returns the service it answered with.
func (s *serviceStack) deploy(name string, def map[string]any) map[string]any {
	s.t.Helper()
	rec := s.do("PUT", "/v1/container/api/services/"+name, def)
	if rec.Code != 200 && rec.Code != 201 {
		s.t.Fatalf("deploy %s: %d %s", name, rec.Code, rec.Body.String())
	}
	return decode(s.t, rec)["service"].(map[string]any)
}

func (s *serviceStack) get(name string) map[string]any {
	s.t.Helper()
	rec := s.do("GET", "/v1/container/api/services/"+name, nil)
	if rec.Code != 200 {
		s.t.Fatalf("get %s: %d %s", name, rec.Code, rec.Body.String())
	}
	return decode(s.t, rec)["service"].(map[string]any)
}

func (s *serviceStack) waitStatus(name, want string) map[string]any {
	s.t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		got := s.get(name)
		if got["status"] == want {
			return got
		}
		if time.Now().After(deadline) {
			s.t.Fatalf("service %s is %v (%v), want %s", name, got["status"], got["error"], want)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func (s *serviceStack) start(name string) {
	s.t.Helper()
	if rec := s.do("POST", "/v1/container/api/services/"+name+"/start", nil); rec.Code != 200 {
		s.t.Fatalf("start %s: %d %s", name, rec.Code, rec.Body.String())
	}
}

// refused asserts an error envelope with this status, this code and this text in its message.
func refused(t *testing.T, rec *httptest.ResponseRecorder, status int, code, text string) {
	t.Helper()
	if rec.Code != status {
		t.Fatalf("status %d, want %d: %s", rec.Code, status, rec.Body.String())
	}
	e, _ := decode(t, rec)["error"].(map[string]any)
	if e["code"] != code || !strings.Contains(fmt.Sprint(e["message"]), text) {
		t.Fatalf("got %v, want code %s and a message containing %q", e, code, text)
	}
}

var healthy = map[string]any{"image": "nginx:alpine", "health": map[string]any{"path": "/healthz"}}

func with(base map[string]any, extra map[string]any) map[string]any {
	out := map[string]any{}
	for k, v := range base {
		out[k] = v
	}
	for k, v := range extra {
		out[k] = v
	}
	return out
}

// --- the definition -----------------------------------------------------------------------

func TestServiceDefinitionDefaults(t *testing.T) {
	s := newServiceStack(t, nil)
	rec := s.do("PUT", "/v1/container/api/services/web", map[string]any{"image": "nginx:alpine"})
	if rec.Code != 201 {
		t.Fatalf("a new service is 201 Created, got %d %s", rec.Code, rec.Body.String())
	}
	out := decode(t, rec)
	if out["created"] != true {
		t.Fatalf("created must be true: %v", out)
	}
	svc := out["service"].(map[string]any)
	want := map[string]any{
		"name": "web", "status": "idle", "error": nil, "default": true, "public": true, "image": "nginx:alpine",
		"size": "small", "port": float64(8080), "sleep": "idle", "cmd": nil, "health_path": nil, "blob": nil,
		"cost_usd": float64(0), "last_ran_at": nil, "url": "http://localhost/run/api--web/",
	}
	for k, v := range want {
		if fmt.Sprint(svc[k]) != fmt.Sprint(v) {
			t.Errorf("%s = %v, want %v", k, svc[k], v)
		}
	}
	// An object and an array, never null — a client reads them without a nil check hosted.
	if _, ok := svc["env"].(map[string]any); !ok {
		t.Errorf("env must be an object, got %#v", svc["env"])
	}
	if _, ok := svc["secrets"].([]any); !ok {
		t.Errorf("secrets must be an array, got %#v", svc["secrets"])
	}
	if got := svc["monthly_max_usd"].(float64); got < 10.5 || got > 10.52 {
		t.Errorf("a small service is $10.51 a month hosted, got %v", got)
	}
	for _, k := range []string{"created_at", "updated_at"} {
		if n, _ := svc[k].(float64); n <= 0 {
			t.Errorf("%s missing: %v", k, svc[k])
		}
	}
}

func TestServiceDefinitionRefusals(t *testing.T) {
	s := newServiceStack(t, nil)
	s.config(map[string]any{"blobStore": nil})
	big := strings.Repeat("#", MaxDockerfileBytes+1)
	cases := []struct {
		why    string
		def    any
		status int
		code   string
		text   string
	}{
		{"not an object", []any{}, 400, "INVALID_ARGUMENT", "the service definition must be an object"},
		{"unknown field", map[string]any{"image": "nginx:alpine", "sleeep": "never"}, 400, "INVALID_ARGUMENT", "unknown field 'sleeep'"},
		{"neither image nor build", map[string]any{}, 400, "INVALID_ARGUMENT", "give exactly one of"},
		{"both image and build", map[string]any{"image": "nginx:alpine", "build": map[string]any{"dockerfile": "FROM scratch"}}, 400, "INVALID_ARGUMENT", "give exactly one of"},
		{"image not a reference", map[string]any{"image": "--privileged"}, 400, "INVALID_ARGUMENT", "image must be a Docker image reference"},
		{"image not allowed", map[string]any{"image": "redis:7"}, 403, "FORBIDDEN", "image 'redis:7' is not in this instance's allowedImages"},
		{"image past the repo boundary", map[string]any{"image": "ghcr.io/acme-evil/x:1"}, 403, "FORBIDDEN", "allowedImages"},
		{"dockerfile not allowed", map[string]any{"build": map[string]any{"dockerfile": "FROM scratch"}}, 403, "FORBIDDEN", "does not allow Dockerfile builds"},
		{"unknown build field", map[string]any{"build": map[string]any{"dockerfile": "FROM scratch", "args": 1}}, 400, "INVALID_ARGUMENT", "unknown field 'build.args'"},
		{"rebuild on an image", map[string]any{"image": "nginx:alpine", "rebuild": true}, 400, "INVALID_ARGUMENT", "rebuild applies to a service built from a Dockerfile"},
		{"cmd not strings", map[string]any{"image": "nginx:alpine", "cmd": []any{1}}, 400, "INVALID_ARGUMENT", "cmd must be an array of strings"},
		{"port out of range", map[string]any{"image": "nginx:alpine", "port": 70000}, 400, "INVALID_ARGUMENT", "port must be an integer from 1 to 65535"},
		{"port not whole", map[string]any{"image": "nginx:alpine", "port": 80.5}, 400, "INVALID_ARGUMENT", "port must be an integer"},
		{"size", map[string]any{"image": "nginx:alpine", "size": "huge"}, 400, "INVALID_ARGUMENT", "size must be small, medium or large"},
		{"env reserved prefix", map[string]any{"image": "nginx:alpine", "env": map[string]any{"AE_X": "1"}}, 400, "INVALID_ARGUMENT", "env var 'AE_X' uses a reserved prefix"},
		{"env provider prefix", map[string]any{"image": "nginx:alpine", "env": map[string]any{providerEnvPrefix + "REGION": "x"}}, 400, "INVALID_ARGUMENT", "uses a reserved prefix"},
		{"env PORT", map[string]any{"image": "nginx:alpine", "env": map[string]any{"PORT": "1"}}, 400, "INVALID_ARGUMENT", "env var 'PORT' is set by the platform"},
		{"env not a string", map[string]any{"image": "nginx:alpine", "env": map[string]any{"N": 1}}, 400, "INVALID_ARGUMENT", "env var 'N' must be a string"},
		{"secret name", map[string]any{"image": "nginx:alpine", "secrets": []any{"lower"}}, 400, "INVALID_ARGUMENT", "a secret name is 1-64 characters"},
		{"secret reserved", map[string]any{"image": "nginx:alpine", "secrets": []any{"PORT"}}, 400, "INVALID_ARGUMENT", "'PORT' is reserved"},
		{"secret and env", map[string]any{"image": "nginx:alpine", "env": map[string]any{"KEY": "v"}, "secrets": []any{"KEY"}}, 400, "INVALID_ARGUMENT", "'KEY' is both an env var and a secret"},
		{"health path", map[string]any{"image": "nginx:alpine", "health": map[string]any{"path": "healthz"}}, 400, "INVALID_ARGUMENT", "health.path must be a path starting with '/'"},
		{"unknown health field", map[string]any{"image": "nginx:alpine", "health": map[string]any{"path": "/", "interval": 5}}, 400, "INVALID_ARGUMENT", "unknown field 'health.interval'"},
		{"sleep", map[string]any{"image": "nginx:alpine", "sleep": "always"}, 400, "INVALID_ARGUMENT", "sleep must be 'idle' or 'never'"},
		{"public", map[string]any{"image": "nginx:alpine", "public": "no"}, 400, "INVALID_ARGUMENT", "public must be true or false"},
		{"blob without a store", map[string]any{"image": "nginx:alpine", "blob": "read"}, 400, "INVALID_ARGUMENT", "blob needs the instance's blobStore to be set"},
		{"default", map[string]any{"image": "nginx:alpine", "default": "yes"}, 400, "INVALID_ARGUMENT", "default must be true or false"},
		{"scale not an object", map[string]any{"image": "nginx:alpine", "scale": 3}, 400, "INVALID_ARGUMENT", "scale must be an object"},
		{"unknown scale field", map[string]any{"image": "nginx:alpine", "scale": map[string]any{"max": 2, "target": 1}}, 400, "INVALID_ARGUMENT", "unknown field 'scale.target'"},
		{"scale max too many", map[string]any{"image": "nginx:alpine", "scale": map[string]any{"max": 11}}, 400, "INVALID_ARGUMENT", "scale.max must be a whole number from 1 to 10"},
		{"scale max zero", map[string]any{"image": "nginx:alpine", "scale": map[string]any{"max": 0}}, 400, "INVALID_ARGUMENT", "scale.max must be a whole number from 1 to 10"},
		{"scale max not whole", map[string]any{"image": "nginx:alpine", "scale": map[string]any{"max": 2.5}}, 400, "INVALID_ARGUMENT", "scale.max must be a whole number from 1 to 10"},
		{"scale min negative", map[string]any{"image": "nginx:alpine", "sleep": "never", "scale": map[string]any{"min": -1, "max": 2}}, 400, "INVALID_ARGUMENT", "scale.min must be a whole number from 0 to 10"},
		{"scale min over max", map[string]any{"image": "nginx:alpine", "sleep": "never", "scale": map[string]any{"min": 3, "max": 2}}, 400, "INVALID_ARGUMENT", "scale.min (3) cannot be more than scale.max (2)"},
		{"scale min while sleeping", map[string]any{"image": "nginx:alpine", "scale": map[string]any{"min": 1, "max": 3}}, 400, "INVALID_ARGUMENT",
			"scale.min must be 0 for a service that sleeps when idle — set sleep to 'never' to keep copies running"},
		{"scale min zero never sleeping", map[string]any{"image": "nginx:alpine", "sleep": "never", "scale": map[string]any{"min": 0, "max": 3}}, 400, "INVALID_ARGUMENT",
			"scale.min must be at least 1 for a service that never sleeps — set sleep to 'idle' to let every copy stop"},
	}
	for _, c := range cases {
		t.Run(c.why, func(t *testing.T) {
			refused(t, s.do("PUT", "/v1/container/api/services/web", c.def), c.status, c.code, c.text)
		})
	}

	s.config(map[string]any{"allowDockerfiles": true, "blobStore": "files"})
	refused(t, s.do("PUT", "/v1/container/api/services/web", map[string]any{"build": map[string]any{"dockerfile": big}}),
		400, "INVALID_ARGUMENT", "build.dockerfile must be at most 64 KB")
	refused(t, s.do("PUT", "/v1/container/api/services/web", map[string]any{"build": map[string]any{"dockerfile": "  "}}),
		400, "INVALID_ARGUMENT", "build.dockerfile must be the Dockerfile's text")
	// A build context is a blob prefix, and the local blob store is not a directory tree:
	// refused as what it is rather than built without the files it asked for.
	refused(t, s.do("PUT", "/v1/container/api/services/web", map[string]any{"build": map[string]any{"dockerfile": "FROM scratch", "context": "src/"}}),
		501, "UNIMPLEMENTED", "build.context is not emulated")

	if len(s.svcs.List(s.inst.ID)) != 0 {
		t.Fatal("a refused definition must not be recorded")
	}
}

func TestServiceNamesAreChecked(t *testing.T) {
	s := newServiceStack(t, nil)
	for _, name := range []string{"Web", "1api", "a--b", "api-", "this-name-is-far-too-long"} {
		refused(t, s.do("PUT", "/v1/container/api/services/"+name, healthy), 400, "INVALID_ARGUMENT", "a service name is 1-20 lowercase letters")
		refused(t, s.do("GET", "/v1/container/api/services/"+name, nil), 400, "INVALID_ARGUMENT", "a service name is")
	}
	refused(t, s.do("GET", "/v1/container/api/services/nope", nil), 404, "NOT_FOUND", "no service 'nope' in this container instance")
	for _, path := range []string{"/start", "/stop", "/rotate-key"} {
		refused(t, s.do("POST", "/v1/container/api/services/nope"+path, nil), 404, "NOT_FOUND", "no service 'nope'")
	}
	refused(t, s.do("DELETE", "/v1/container/api/services/nope", nil), 404, "NOT_FOUND", "no service 'nope'")
	// "logs" is a service name like any other, and must not be read as a job's log route.
	s.deploy("logs", healthy)
	if got := s.get("logs"); got["name"] != "logs" {
		t.Fatalf("a service named logs must be readable: %v", got)
	}
	// And the job routes still answer where they did.
	refused(t, s.do("GET", "/v1/container/api/j123/logs", nil), 404, "NOT_FOUND", "job not found")
}

// --- deploying ----------------------------------------------------------------------------

func TestDeployIsDeclarativeAndStartsNothing(t *testing.T) {
	s := newServiceStack(t, nil)
	first := s.deploy("web", healthy)
	rec := s.do("PUT", "/v1/container/api/services/web", healthy)
	if rec.Code != 200 || decode(t, rec)["created"] != false {
		t.Fatalf("the same definition again is 200 with created false: %d %s", rec.Code, rec.Body.String())
	}
	again := decode(t, rec)["service"].(map[string]any)
	if again["updated_at"] != first["updated_at"] {
		t.Error("an unchanged redeploy must change nothing")
	}
	if again["status"] != "idle" || len(s.runner.Starts()) != 0 || len(s.runner.Builds()) != 0 {
		t.Fatalf("deploying must build and start nothing: %v, %d starts", again["status"], len(s.runner.Starts()))
	}
}

func TestMaxServicesAndTheMonthlyCeiling(t *testing.T) {
	// The defaults: one service, and room in the monthly ceiling for three smalls.
	if d := ParseConfig(map[string]any{}); d.MaxServices != 1 || d.MaxServicesMonthlyUSD != 35 {
		t.Fatalf("defaults: %d services, $%v a month", d.MaxServices, d.MaxServicesMonthlyUSD)
	}
	one := newServiceStack(t, nil)
	one.config(map[string]any{"maxServices": 1})
	one.deploy("a", healthy)
	refused(t, one.do("PUT", "/v1/container/api/services/b", healthy), 403, "QUOTA_EXCEEDED", "this instance may hold 1 service (maxServices)")

	s := newServiceStack(t, nil)
	s.config(map[string]any{"maxServicesMonthlyUsd": 100})
	for _, n := range []string{"a", "b", "c"} {
		s.deploy(n, healthy)
	}
	// One too many for an instance told it may hold three.
	refused(t, s.do("PUT", "/v1/container/api/services/d", healthy), 403, "QUOTA_EXCEEDED", "this instance may hold 3 services (maxServices)")
	// Replacing one that exists is not adding one.
	s.deploy("a", with(healthy, map[string]any{"port": 9000}))

	// Three smalls are $31.54 a month hosted, which the default $35 admits; a fourth is not.
	s2 := newServiceStack(t, nil)
	s2.config(map[string]any{"maxServices": 5})
	for _, n := range []string{"a", "b", "c"} {
		s2.deploy(n, healthy)
	}
	refused(t, s2.do("PUT", "/v1/container/api/services/d", healthy), 403, "QUOTA_EXCEEDED", "above its limit of $35 (maxServicesMonthlyUsd)")
	// And a size that does not fit is refused on its own.
	refused(t, s2.do("PUT", "/v1/container/api/services/a", with(healthy, map[string]any{"size": "medium"})), 403, "QUOTA_EXCEEDED", "$63.07 a month")

	s2.config(map[string]any{"maxServices": 0})
	refused(t, s2.do("PUT", "/v1/container/api/services/z", healthy), 403, "QUOTA_EXCEEDED", "may hold 0 services")
}

func TestScaleIsValidatedPricedAndRunsOneContainer(t *testing.T) {
	s := newServiceStack(t, nil)
	s.config(map[string]any{"maxServicesMonthlyUsd": 100})
	// The defaults: one copy, kept running only by a service that never sleeps.
	if got := fmt.Sprint(s.deploy("idle", healthy)["scale"]); got != "map[max:1 min:0]" {
		t.Errorf("default scale of a sleeper: %s", got)
	}
	never := s.deploy("always", with(healthy, map[string]any{"sleep": "never"}))
	if got := fmt.Sprint(never["scale"]); got != "map[max:1 min:1]" {
		t.Errorf("default scale of an always-on service: %s", got)
	}
	// Priced at every copy it may have, as hosted.
	three := s.deploy("idle", with(healthy, map[string]any{"scale": map[string]any{"max": 3}}))
	if got := fmt.Sprint(three["scale"]); got != "map[max:3 min:0]" {
		t.Errorf("scale: %s", got)
	}
	if got := three["monthly_max_usd"].(float64); got < 31.5 || got > 31.55 {
		t.Errorf("three smalls are $31.54 a month hosted, got %v", got)
	}

	// Admission counts max copies: three smalls fit under $35, four do not.
	s2 := newServiceStack(t, nil)
	s2.deploy("web", with(healthy, map[string]any{"scale": map[string]any{"max": 3}}))
	refused(t, s2.do("PUT", "/v1/container/api/services/web", with(healthy, map[string]any{"scale": map[string]any{"max": 4}})), 403, "QUOTA_EXCEEDED", "$42.05 a month")

	// Started, it is one container whatever max says, and more copies do not replace it.
	s2.start("web")
	s2.waitStatus("web", "running")
	if got := s2.get("web"); got["copies"] != float64(1) || got["copies_running"] != float64(1) {
		t.Fatalf("one container runs locally: %v copies, %v running", got["copies"], got["copies_running"])
	}
	if r, ok := s2.get("web")["rollout"]; !ok || r != nil {
		t.Fatalf("rollout is reported, and null locally: %v (present %v)", r, ok)
	}
	s2.deploy("web", with(healthy, map[string]any{"scale": map[string]any{"max": 2}}))
	if n := len(s2.runner.Starts()); n != 1 {
		t.Fatalf("a new scale alone must not replace the container: %d starts", n)
	}
}

func TestTheFirstServiceIsTheDefault(t *testing.T) {
	s := newServiceStack(t, nil)
	s.config(map[string]any{"maxServicesMonthlyUsd": 100})
	s.deploy("a", healthy)
	if b := s.deploy("b", healthy); b["default"] != false {
		t.Fatal("the second service is not the default")
	}
	if !s.get("a")["default"].(bool) {
		t.Fatal("the first service is the default until another is named")
	}
	if c := s.deploy("c", with(healthy, map[string]any{"default": true})); c["default"] != true {
		t.Fatal("default: true takes the default")
	}
	if s.get("a")["default"].(bool) {
		t.Fatal("there is exactly one default")
	}
	// The default address must not go dark because the default was removed while others remain.
	if rec := s.do("DELETE", "/v1/container/api/services/c", nil); rec.Code != 200 || decode(t, rec)["removed"] != true {
		t.Fatalf("remove: %d %s", rec.Code, rec.Body.String())
	}
	if !s.get("a")["default"].(bool) {
		t.Fatal("removing the default hands it to the oldest that remains")
	}
	list := decode(t, s.do("GET", "/v1/container/api/services", nil))["services"].([]any)
	if len(list) != 2 {
		t.Fatalf("list: %v", list)
	}
}

func TestDeployNeedsDocker(t *testing.T) {
	// Refusing beats pretending, as for a job: the point of a service is that something runs.
	s := newServiceStack(t, nil)
	s.deploy("up", healthy)
	s.runner.Set(func(f *FakeServiceRunner) { f.Unavailable = true })
	refused(t, s.do("PUT", "/v1/container/api/services/web", healthy), 503, "UNAVAILABLE", "need a running Docker daemon")
	refused(t, s.do("POST", "/v1/container/api/services/up/start", nil), 503, "UNAVAILABLE", "need a running Docker daemon")
	// A visitor's request cannot bring it up either, and is not told to wait for something
	// that waiting will not fix.
	rec := s.do("GET", "/run/api--up/", nil)
	if rec.Code != 503 || rec.Header().Get("Retry-After") != "" {
		t.Fatalf("first request without Docker: %d %v", rec.Code, rec.Header())
	}
	// Stopping and removing must always be possible.
	if rec := s.do("POST", "/v1/container/api/services/up/stop", nil); rec.Code != 200 {
		t.Fatalf("stop without Docker: %d %s", rec.Code, rec.Body.String())
	}
	if rec := s.do("DELETE", "/v1/container/api/services/up", nil); rec.Code != 200 {
		t.Fatalf("remove without Docker: %d %s", rec.Code, rec.Body.String())
	}
}

// --- serving ------------------------------------------------------------------------------

func TestTheFirstRequestBringsAServiceUp(t *testing.T) {
	s := newServiceStack(t, nil)
	s.config(map[string]any{"maxServicesMonthlyUsd": 100})
	s.deploy("web", with(healthy, map[string]any{"env": map[string]any{"GREETING": "hi"}, "port": 3000, "size": "medium"}))

	rec := s.do("GET", "/run/api--web/hello", nil)
	if rec.Code != 503 || rec.Header().Get("Retry-After") != "5" || rec.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("the first request answers 503 with Retry-After: %d %v", rec.Code, rec.Header())
	}
	e := decode(t, rec)["error"].(map[string]any)
	if e["code"] != "SERVICE_UNAVAILABLE" || e["status"] != "starting" {
		t.Fatalf("503 body: %v", e)
	}
	got := s.waitStatus("web", "running")
	if got["last_ran_at"] == nil {
		t.Error("a service that ran has last_ran_at")
	}

	starts := s.runner.Starts()
	if len(starts) != 1 {
		t.Fatalf("one container, got %d", len(starts))
	}
	st := starts[0]
	if st.Image != "nginx:alpine" || st.Port != 3000 || st.MemoryMB != 2048 || st.CPUs != 2 {
		t.Errorf("run spec: %+v", st)
	}
	if !strings.HasPrefix(st.Name, "altengine-svc-web-") || st.Labels[labelService] != "web" || st.Labels[labelInstance] != s.inst.ID {
		t.Errorf("a container must be recognisable as a service's: %s %v", st.Name, st.Labels)
	}
	// The definition's env and the platform's, and nothing of the host's.
	if st.Env["GREETING"] != "hi" || st.Env["PORT"] != "3000" || st.Env["AE_SERVICE"] != "web" || st.Env["AE_ORIGIN_AUTH"] == "" {
		t.Errorf("env: %v", st.Env)
	}
	if len(st.Env) != 4 {
		t.Errorf("the container gets its own env only, got %v", st.Env)
	}

	rec = s.do("POST", "/run/api--web/hello/world?x=1&y=2", map[string]any{"a": 1}, func(r *http.Request) {
		r.Host = "localhost:9191"
		r.Header.Set("X-Ae-Origin-Auth", "forged")
		r.Header.Set("X-Ae-Trigger", "cron")
		r.Header.Set("X-Altengine-Anything", "1")
		r.Header.Set("X-Forwarded-For", "6.6.6.6")
		r.Header.Set("X-Forwarded-Host", "evil.example")
		r.Header.Set("Forwarded", "for=6.6.6.6")
		r.Header.Set(providerHeaderPrefix+"client-ip", "6.6.6.6")
		r.Header.Set("X-Mine", "kept")
	})
	if rec.Code != 200 {
		t.Fatalf("forward: %d %s", rec.Code, rec.Body.String())
	}
	seen := decode(t, rec)
	if seen["method"] != "POST" || seen["path"] != "/hello/world?x=1&y=2" || seen["body"] != `{"a":1}` {
		t.Errorf("the service gets the rest of the path, the query and the body: %v", seen)
	}
	h := seen["headers"].(map[string]any)
	if h["x-ae-origin-auth"] != st.Env["AE_ORIGIN_AUTH"] {
		t.Errorf("x-ae-origin-auth must be the value the container was given, got %v", h["x-ae-origin-auth"])
	}
	if h["x-forwarded-host"] != "localhost:9191" || h["x-forwarded-proto"] != "http" || h["x-forwarded-for"] != "192.0.2.1" {
		t.Errorf("forwarding headers: %v", h)
	}
	if h["x-ae-request-id"] == nil || h["x-mine"] != "kept" {
		t.Errorf("request id set and the caller's own header kept: %v", h)
	}
	for _, gone := range []string{"x-ae-trigger", "x-altengine-anything", "forwarded", providerHeaderPrefix + "client-ip"} {
		if _, ok := h[gone]; ok {
			t.Errorf("%s must not reach the service", gone)
		}
	}
	// And on the way back: what names the thing behind the forwarder is dropped, and a cookie
	// is narrowed to the host that set it.
	for _, gone := range []string{"Server", "Via", providerHeaderPrefix + "request-id"} {
		if v := rec.Header().Get(gone); v != "" {
			t.Errorf("response header %s must not reach the caller, got %q", gone, v)
		}
	}
	if c := rec.Header().Get("Set-Cookie"); c != "sid=1; Path=/; HttpOnly" {
		t.Errorf("Set-Cookie must lose its Domain: %q", c)
	}

	// The default service also answers on the instance's own address.
	rec = s.do("GET", "/run/api/x", nil)
	if rec.Code != 200 || decode(t, rec)["path"] != "/x" {
		t.Fatalf("default address: %d %s", rec.Code, rec.Body.String())
	}
	if rec := s.do("GET", "/run/api", nil); rec.Code != 200 || decode(t, rec)["path"] != "/" {
		t.Fatalf("the bare address is the service's root: %d", rec.Code)
	}
}

func TestUnknownAndPrivateAddressesAreTheSame404(t *testing.T) {
	s := newServiceStack(t, nil)
	s.deploy("internal", with(healthy, map[string]any{"public": false}))
	if got := s.get("internal"); got["url"] != nil || got["public"] != false {
		t.Fatalf("a private service has no url: %v", got)
	}
	s.start("internal")
	s.waitStatus("internal", "running")

	for _, path := range []string{"/run/api--internal/", "/run/api--nope/", "/run/nobody/", "/run/nobody--web/", "/run/api/"} {
		rec := s.do("GET", path, nil)
		if rec.Code != 404 || rec.Body.String() != "Not found" {
			t.Errorf("%s: %d %q — must be the plain 404", path, rec.Code, rec.Body.String())
		}
	}
	if s.reg.Get("container", "nobody") != nil {
		t.Fatal("a request to an unknown address must not create an instance")
	}

	// A function's call arrives marked on its context, and that is what reaches it. A header
	// claiming the same thing does not.
	rec := s.do("GET", "/run/api--internal/secret", nil, func(r *http.Request) { r.Header.Set("X-Ae-Caller", "function") })
	if rec.Code != 404 {
		t.Fatalf("a header must not open a private service: %d", rec.Code)
	}
	req := httptest.NewRequest("GET", "/run/api--internal/secret", nil)
	req = req.WithContext(common.WithCaller(req.Context(), "function"))
	out := httptest.NewRecorder()
	s.mux.ServeHTTP(out, req)
	if out.Code != 200 || decode(t, out)["path"] != "/secret" {
		t.Fatalf("a function reaches a private service: %d %s", out.Code, out.Body.String())
	}
	if _, has := decode(t, out)["headers"].(map[string]any)["x-forwarded-for"]; has {
		t.Error("a function's call has no client address to forward")
	}
}

func TestAStoppedServiceIsNotWokenByARequest(t *testing.T) {
	s := newServiceStack(t, nil)
	s.deploy("web", healthy)
	s.start("web")
	s.waitStatus("web", "running")

	rec := s.do("POST", "/v1/container/api/services/web/stop", nil)
	if rec.Code != 200 || decode(t, rec)["service"].(map[string]any)["status"] != "stopped" {
		t.Fatalf("stop: %d %s", rec.Code, rec.Body.String())
	}
	if s.runner.Live() != 0 {
		t.Fatal("a stopped service has no container")
	}
	for i := 0; i < 3; i++ {
		rec = s.do("GET", "/run/api--web/", nil)
		if rec.Code != 503 || rec.Header().Get("Retry-After") != "" {
			t.Fatalf("a stopped service answers 503 with no Retry-After: %d %v", rec.Code, rec.Header())
		}
		if e := decode(t, rec)["error"].(map[string]any); e["status"] != "stopped" || e["message"] != "this service is stopped" {
			t.Fatalf("503 body: %v", e)
		}
	}
	if got := s.get("web"); got["status"] != "stopped" || len(s.runner.Starts()) != 1 {
		t.Fatalf("a request must not wake a stopped service: %v, %d starts", got["status"], len(s.runner.Starts()))
	}
	// Its owner's start does.
	s.start("web")
	s.waitStatus("web", "running")
	if rec := s.do("GET", "/run/api--web/", nil); rec.Code != 200 {
		t.Fatalf("after start: %d", rec.Code)
	}

	// A service stopped before it ever ran is stopped too, and a redeploy turns it back on.
	s.deploy("b", healthy)
	s.do("POST", "/v1/container/api/services/b/stop", nil)
	if rec := s.do("GET", "/run/api--b/", nil); rec.Code != 503 || len(s.runner.Starts()) != 2 {
		t.Fatalf("stopped-before-start woke: %d", rec.Code)
	}
	if got := s.deploy("b", healthy); got["status"] != "idle" {
		t.Fatalf("a redeploy turns a stopped service back on (idle until asked for): %v", got["status"])
	}
}

func TestAFailedStartIsNotRetriedByTraffic(t *testing.T) {
	s := newServiceStack(t, nil)
	s.config(map[string]any{"allowDockerfiles": true})
	s.runner.Set(func(f *FakeServiceRunner) {
		f.BuildErr = errors.New("exit status 1")
		f.BuildOutput = []string{"Step 1/2 : FROM nope", "pull access denied for nope"}
	})
	got := s.deploy("built", map[string]any{"build": map[string]any{"dockerfile": "FROM nope\n"}})
	if got["image"] != "dockerfile" {
		t.Fatalf("a built service's image reads 'dockerfile': %v", got["image"])
	}
	// Nothing was built yet, and the log says why it is empty.
	page := decode(t, s.do("GET", "/v1/container/api/services/built/build-log", nil))
	if !strings.Contains(fmt.Sprint(page["note"]), "has not been built yet") {
		t.Fatalf("build-log before a build: %v", page)
	}

	if rec := s.do("GET", "/run/api--built/", nil); rec.Code != 503 {
		t.Fatalf("first request: %d", rec.Code)
	}
	failed := s.waitStatus("built", "failed")
	if !strings.Contains(fmt.Sprint(failed["error"]), "could not be built") {
		t.Fatalf("error: %v", failed["error"])
	}
	builds := s.runner.Builds()
	if len(builds) != 1 || builds[0].Dockerfile != "FROM nope\n" || builds[0].NoCache {
		t.Fatalf("the Dockerfile's text is what is built: %+v", builds)
	}
	waitFor(t, func() bool {
		page := decode(t, s.do("GET", "/v1/container/api/services/built/build-log", nil))
		lines, _ := page["lines"].([]any)
		return len(lines) == 2 && lines[1].(map[string]any)["message"] == "pull access denied for nope"
	})

	// Traffic does not retry it: anyone who can reach the address could otherwise re-run the
	// build as fast as they can fetch.
	for i := 0; i < 3; i++ {
		rec := s.do("GET", "/run/api--built/", nil)
		if rec.Code != 503 || rec.Header().Get("Retry-After") != "" || decode(t, rec)["error"].(map[string]any)["status"] != "failed" {
			t.Fatalf("a failed service answers 503 failed: %d %s", rec.Code, rec.Body.String())
		}
	}
	// Nor does a changed secret or a rotated key: only a start or a new deploy builds again.
	s.do("POST", "/v1/container/api/services/built/rotate-key", nil)
	time.Sleep(20 * time.Millisecond)
	if n := len(s.runner.Builds()); n != 1 {
		t.Fatalf("a failed build was retried %d times without being asked", n-1)
	}

	s.runner.Set(func(f *FakeServiceRunner) { f.BuildErr = nil })
	s.start("built")
	s.waitStatus("built", "running")
	if n := len(s.runner.Builds()); n != 2 {
		t.Fatalf("start builds again: %d builds", n)
	}
	if img := s.runner.Starts()[0].Image; !strings.HasPrefix(img, "altengine-svc-built:") {
		t.Fatalf("the container runs the image that was built: %s", img)
	}

	// `rebuild` builds without the cache although the text is unchanged.
	s.deploy("built", map[string]any{"build": map[string]any{"dockerfile": "FROM nope\n"}, "rebuild": true})
	waitFor(t, func() bool { return len(s.runner.Builds()) == 3 })
	if !s.runner.Builds()[2].NoCache {
		t.Fatal("rebuild must not use the cache")
	}
	s.waitStatus("built", "running")
	// A public image has no build log.
	s.deploy("plain", healthy)
	if page := decode(t, s.do("GET", "/v1/container/api/services/plain/build-log", nil)); !strings.Contains(fmt.Sprint(page["note"]), "nothing was built") {
		t.Fatalf("build-log of an image: %v", page)
	}
}

func TestReadinessDecidesRunningOrFailed(t *testing.T) {
	ready := make(chan struct{})
	backend := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-ready:
			w.WriteHeader(200)
		default:
			w.WriteHeader(500)
		}
	})
	s := newServiceStack(t, backend)
	s.deploy("web", with(healthy, map[string]any{"health": map[string]any{"path": "/ready"}}))
	s.start("web")
	time.Sleep(40 * time.Millisecond)
	if got := s.get("web"); got["status"] != "starting" {
		t.Fatalf("a service whose check is not 2xx is still starting: %v", got["status"])
	}
	if rec := s.do("GET", "/run/api--web/", nil); rec.Code != 503 || rec.Header().Get("Retry-After") != "5" {
		t.Fatalf("starting answers 503 with Retry-After 5: %d", rec.Code)
	}
	close(ready)
	s.waitStatus("web", "running")

	// One that never passes is failed, and its container does not stay behind.
	s2 := newServiceStack(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(500) }))
	s2.svcs.StartupLimit = 60 * time.Millisecond
	s2.deploy("web", with(healthy, map[string]any{"health": map[string]any{"path": "/ready"}, "port": 3000}))
	s2.start("web")
	failed := s2.waitStatus("web", "failed")
	if failed["error"] != "the service has not answered /ready on port 3000 with a 2xx" {
		t.Fatalf("error: %v", failed["error"])
	}
	if s2.runner.Live() != 0 {
		t.Fatal("a service that failed its check must not leave a container running")
	}

	// One whose container exits is failed at once, not after the whole start-up limit.
	s3 := newServiceStack(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(500) }))
	s3.runner.Set(func(f *FakeServiceRunner) { f.Exited = true })
	s3.deploy("web", with(healthy, map[string]any{"health": map[string]any{"path": "/ready"}}))
	s3.start("web")
	if failed := s3.waitStatus("web", "failed"); !strings.Contains(fmt.Sprint(failed["error"]), "keeps stopping") {
		t.Fatalf("error: %v", failed["error"])
	}

	// A daemon that cannot start it says why.
	s4 := newServiceStack(t, nil)
	s4.runner.Set(func(f *FakeServiceRunner) { f.StartErr = errors.New("docker run: pull access denied") })
	s4.deploy("web", healthy)
	s4.start("web")
	if failed := s4.waitStatus("web", "failed"); failed["error"] != "docker run: pull access denied" {
		t.Fatalf("error: %v", failed["error"])
	}
}

func TestWithoutAHealthPathThePortMustReallyBeOpen(t *testing.T) {
	// A port nothing listens on: the probe must not call that ready.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	ln.Close()
	if probeReady(t.Context(), port, "") {
		t.Fatal("a closed port is not ready")
	}
	// What Docker's port proxy does for a container that is not listening yet: accept, then
	// hang up. That is not ready either.
	hangup, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer hangup.Close()
	go func() {
		for {
			c, err := hangup.Accept()
			if err != nil {
				return
			}
			c.Close()
		}
	}()
	if probeReady(t.Context(), hangup.Addr().(*net.TCPAddr).Port, "") {
		t.Fatal("a connection that is accepted and dropped is the proxy's, not the service's")
	}

	s := newServiceStack(t, nil)
	s.deploy("web", map[string]any{"image": "nginx:alpine"})
	s.start("web")
	s.waitStatus("web", "running")
}

// --- secrets, keys, changes ---------------------------------------------------------------

func TestSecretsAreWriteOnlyAndAnUnsetOneFailsTheStart(t *testing.T) {
	s := newServiceStack(t, nil)
	refused(t, s.do("PUT", "/v1/container/api/secrets", map[string]any{}), 400, "INVALID_ARGUMENT", "nothing to set or unset")
	refused(t, s.do("PUT", "/v1/container/api/secrets", map[string]any{"set": map[string]any{"lower": "x"}}), 400, "INVALID_ARGUMENT", "a secret name is")
	refused(t, s.do("PUT", "/v1/container/api/secrets", map[string]any{"set": map[string]any{"AE_KEY": "x"}}), 400, "INVALID_ARGUMENT", "'AE_KEY' is reserved")
	refused(t, s.do("PUT", "/v1/container/api/secrets", map[string]any{"set": map[string]any{"KEY": ""}}), 400, "INVALID_ARGUMENT", "secret 'KEY' must be a non-empty string")
	refused(t, s.do("PUT", "/v1/container/api/secrets", map[string]any{"unset": "KEY"}), 400, "INVALID_ARGUMENT", "unset must be an array")

	s.deploy("web", with(healthy, map[string]any{"secrets": []any{"STRIPE_KEY", "DB_URL"}}))
	s.start("web")
	failed := s.waitStatus("web", "failed")
	if failed["error"] != "secrets not set: DB_URL, STRIPE_KEY" {
		t.Fatalf("an unset secret fails the start by name: %v", failed["error"])
	}
	if len(s.runner.Starts()) != 0 {
		t.Fatal("nothing may start without a secret its definition names")
	}

	rec := s.do("PUT", "/v1/container/api/secrets", map[string]any{"set": map[string]any{"STRIPE_KEY": "sk_live_1", "DB_URL": "postgres://x"}})
	if rec.Code != 200 || fmt.Sprint(decode(t, rec)["secrets"]) != "[DB_URL STRIPE_KEY]" {
		t.Fatalf("set answers with the names: %d %s", rec.Code, rec.Body.String())
	}
	if strings.Contains(rec.Body.String(), "sk_live_1") {
		t.Fatal("a secret's value must never be returned")
	}
	// Setting what was missing is what the service was waiting for.
	s.waitStatus("web", "running")
	if env := s.runner.Starts()[0].Env; env["STRIPE_KEY"] != "sk_live_1" || env["DB_URL"] != "postgres://x" {
		t.Fatalf("the service gets the secrets it names: %v", env)
	}
	for _, path := range []string{"/v1/container/api/secrets", "/v1/container/api/services", "/v1/container/api/services/web"} {
		if body := s.do("GET", path, nil).Body.String(); strings.Contains(body, "sk_live_1") || strings.Contains(body, "postgres://") {
			t.Fatalf("%s returned a secret's value: %s", path, body)
		}
	}

	// A changed value restarts the service that names it; an unchanged one does not.
	s.do("PUT", "/v1/container/api/secrets", map[string]any{"set": map[string]any{"STRIPE_KEY": "sk_live_1"}})
	time.Sleep(20 * time.Millisecond)
	if n := len(s.runner.Starts()); n != 1 {
		t.Fatalf("an unchanged secret restarted the service (%d starts)", n)
	}
	s.do("PUT", "/v1/container/api/secrets", map[string]any{"set": map[string]any{"STRIPE_KEY": "sk_live_2"}})
	waitFor(t, func() bool { return len(s.runner.Starts()) == 2 })
	s.waitStatus("web", "running")
	if env := s.runner.Starts()[1].Env; env["STRIPE_KEY"] != "sk_live_2" {
		t.Fatalf("restart with the new value: %v", env)
	}
	if s.runner.Live() != 1 {
		t.Fatalf("the container it replaced must be gone, %d live", s.runner.Live())
	}

	rec = s.do("PUT", "/v1/container/api/secrets", map[string]any{"unset": []any{"DB_URL"}})
	if fmt.Sprint(decode(t, rec)["secrets"]) != "[STRIPE_KEY]" {
		t.Fatalf("unset: %s", rec.Body.String())
	}
	if got := decode(t, s.do("GET", "/v1/container/api/secrets", nil)); fmt.Sprint(got["secrets"]) != "[STRIPE_KEY]" {
		t.Fatalf("names: %v", got)
	}
}

func TestRotateKeyChangesTheOriginKey(t *testing.T) {
	s := newServiceStack(t, nil)
	s.deploy("web", healthy)
	s.start("web")
	s.waitStatus("web", "running")
	before := s.runner.Starts()[0].Env["AE_ORIGIN_AUTH"]

	if rec := s.do("POST", "/v1/container/api/services/web/rotate-key", nil); rec.Code != 200 {
		t.Fatalf("rotate: %d %s", rec.Code, rec.Body.String())
	}
	waitFor(t, func() bool { return len(s.runner.Starts()) == 2 })
	s.waitStatus("web", "running")
	after := s.runner.Starts()[1].Env["AE_ORIGIN_AUTH"]
	if after == "" || after == before {
		t.Fatalf("the key must change on a rotate: %q -> %q", before, after)
	}
	seen := decode(t, s.do("GET", "/run/api--web/", nil))
	if seen["headers"].(map[string]any)["x-ae-origin-auth"] != after {
		t.Fatal("the forwarder must send the rotated key")
	}
	if s.runner.Live() != 1 {
		t.Fatalf("the old container must be gone, %d live", s.runner.Live())
	}
}

func TestAChangedDefinitionReplacesTheContainerAndPublicDoesNot(t *testing.T) {
	s := newServiceStack(t, nil)
	s.deploy("web", healthy)
	s.start("web")
	s.waitStatus("web", "running")

	// `public` is decided at the forwarder: flipping it must not restart anything.
	s.deploy("web", with(healthy, map[string]any{"public": false}))
	time.Sleep(20 * time.Millisecond)
	if got := s.get("web"); got["status"] != "running" || len(s.runner.Starts()) != 1 {
		t.Fatalf("flipping public restarted the service: %v, %d starts", got["status"], len(s.runner.Starts()))
	}
	if rec := s.do("GET", "/run/api--web/", nil); rec.Code != 404 {
		t.Fatalf("no longer public: %d", rec.Code)
	}

	s.deploy("web", with(healthy, map[string]any{"env": map[string]any{"V": "2"}}))
	waitFor(t, func() bool { return len(s.runner.Starts()) == 2 })
	s.waitStatus("web", "running")
	if s.runner.Starts()[1].Env["V"] != "2" || s.runner.Live() != 1 {
		t.Fatalf("a changed definition replaces the container: %v, %d live", s.runner.Starts()[1].Env, s.runner.Live())
	}
}

func TestBlobAccessIsWhatAJobGets(t *testing.T) {
	s := newServiceStack(t, nil)
	s.config(map[string]any{"blobStore": "files"})
	s.svcs.WithAddr("127.0.0.1:9191")
	s.deploy("web", with(healthy, map[string]any{"blob": "write"}))
	s.start("web")
	s.waitStatus("web", "running")
	env := s.runner.Starts()[0].Env
	// Loopback is the container's own: the emulator is named the way a container reaches it.
	if env["AE_BLOB_URL"] != "http://host.docker.internal:9191/v1/blob/files" || env["AE_BLOB_TOKEN"] == "" {
		t.Fatalf("blob env: %v", env)
	}
	if got := s.get("web"); got["blob"] != "write" {
		t.Fatalf("blob is echoed: %v", got["blob"])
	}
}

// --- logs, events, teardown ---------------------------------------------------------------

func TestServiceLogs(t *testing.T) {
	s := newServiceStack(t, nil)
	s.runner.Set(func(f *FakeServiceRunner) { f.Output = []string{"listening on :8080", "GET / 200"} })
	s.deploy("web", healthy)
	page := decode(t, s.do("GET", "/v1/container/api/services/web/logs", nil))
	if !strings.Contains(fmt.Sprint(page["note"]), "no machine yet") || len(page["lines"].([]any)) != 0 {
		t.Fatalf("logs before a start: %v", page)
	}
	s.start("web")
	s.waitStatus("web", "running")
	waitFor(t, func() bool {
		lines, _ := decode(t, s.do("GET", "/v1/container/api/services/web/logs", nil))["lines"].([]any)
		return len(lines) == 2 && lines[0].(map[string]any)["message"] == "listening on :8080"
	})
}

func TestOnServiceChangeIsToldReadyFailedAndStopped(t *testing.T) {
	s := newServiceStack(t, nil)
	got := make(chan map[string]any, 8)
	s.mux.HandleFunc("POST /fn/hooks/changed", func(w http.ResponseWriter, r *http.Request) {
		if common.Trigger(r) != "container" {
			t.Errorf("the callback must carry the container trigger, got %q", common.Trigger(r))
		}
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		got <- body
	})
	s.config(map[string]any{"onServiceChange": "hooks/changed"})
	next := func() map[string]any {
		t.Helper()
		select {
		case ev := <-got:
			return ev
		case <-time.After(3 * time.Second):
			t.Fatal("no event")
			return nil
		}
	}

	s.deploy("web", healthy)
	s.start("web")
	ev := next()
	if ev["name"] != "web" || ev["status"] != "running" || ev["previous_status"] != "starting" || ev["reason"] != nil ||
		ev["instance"] != "api" || !strings.HasSuffix(fmt.Sprint(ev["url"]), "/run/api--web/") {
		t.Fatalf("ready event: %v", ev)
	}
	s.do("POST", "/v1/container/api/services/web/stop", nil)
	if ev := next(); ev["status"] != "stopped" || ev["previous_status"] != "running" {
		t.Fatalf("stopped event: %v", ev)
	}
	s.runner.Set(func(f *FakeServiceRunner) { f.StartErr = errors.New("docker run: no such image") })
	s.start("web")
	if ev := next(); ev["status"] != "failed" || ev["reason"] != "docker run: no such image" {
		t.Fatalf("failed event: %v", ev)
	}
	select {
	case ev := <-got:
		t.Fatalf("building and starting are not events: %v", ev)
	case <-time.After(30 * time.Millisecond):
	}
}

func TestRemoveDropAndCloseLeaveNoContainer(t *testing.T) {
	s := newServiceStack(t, nil)
	s.config(map[string]any{"maxServicesMonthlyUsd": 100})
	for _, n := range []string{"a", "b", "c"} {
		s.deploy(n, healthy)
		s.start(n)
		s.waitStatus(n, "running")
	}
	if s.runner.Live() != 3 {
		t.Fatalf("%d live", s.runner.Live())
	}
	if rec := s.do("DELETE", "/v1/container/api/services/a", nil); rec.Code != 200 {
		t.Fatalf("remove: %d", rec.Code)
	}
	if s.runner.Live() != 2 {
		t.Fatal("removing a service removes its container")
	}
	if rec := s.do("GET", "/run/api--a/", nil); rec.Code != 404 {
		t.Fatalf("a removed service's address: %d", rec.Code)
	}

	// Deleting the instance takes its services with it.
	s.h.Drop(s.inst.ID)
	if s.runner.Live() != 0 || len(s.svcs.List(s.inst.ID)) != 0 {
		t.Fatalf("Drop left %d containers", s.runner.Live())
	}

	// And so does the emulator stopping.
	s2 := newServiceStack(t, nil)
	s2.deploy("web", healthy)
	s2.start("web")
	s2.waitStatus("web", "running")
	if err := s2.svcs.Close(); err != nil {
		t.Fatal(err)
	}
	if s2.runner.Live() != 0 {
		t.Fatal("Close left a container running")
	}
	// Nothing starts after that.
	s2.start("web")
	time.Sleep(20 * time.Millisecond)
	if s2.runner.Live() != 0 {
		t.Fatal("a closed store must not start containers")
	}
}

func TestARemovalThatFailsIsReportedAndKeepsTheRecord(t *testing.T) {
	s := newServiceStack(t, nil)
	s.deploy("web", healthy)
	s.start("web")
	s.waitStatus("web", "running")
	s.runner.Set(func(f *FakeServiceRunner) { f.RemoveErr = errors.New("daemon not responding") })

	refused(t, s.do("DELETE", "/v1/container/api/services/web", nil), 500, "INTERNAL", "may still be running")
	if len(s.svcs.List(s.inst.ID)) != 1 {
		t.Fatal("a service whose container could not be removed must keep its record: it is the only handle on it")
	}
	refused(t, s.do("POST", "/v1/container/api/services/web/stop", nil), 500, "INTERNAL", "may still be running")

	s.runner.Set(func(f *FakeServiceRunner) { f.RemoveErr = nil })
	if rec := s.do("DELETE", "/v1/container/api/services/web", nil); rec.Code != 200 || s.runner.Live() != 0 {
		t.Fatalf("the retry removes it: %d, %d live", rec.Code, s.runner.Live())
	}
}

func TestAContainerThatDiedIsAFailedService(t *testing.T) {
	s := newServiceStack(t, nil)
	s.deploy("web", healthy)
	s.start("web")
	s.waitStatus("web", "running")
	// The container is gone and nothing answers on its port any more.
	s.backend.Close()
	s.runner.Set(func(f *FakeServiceRunner) { f.Exited = true })

	rec := s.do("GET", "/run/api--web/", nil)
	if rec.Code != 502 || decode(t, rec)["error"].(map[string]any)["code"] != "BAD_GATEWAY" {
		t.Fatalf("an unreachable service is a 502: %d %s", rec.Code, rec.Body.String())
	}
	if got := s.get("web"); got["status"] != "failed" || !strings.Contains(fmt.Sprint(got["error"]), "keeps stopping") {
		t.Fatalf("it is failed from then on: %v %v", got["status"], got["error"])
	}
	if rec := s.do("GET", "/run/api--web/", nil); rec.Code != 503 {
		t.Fatalf("and says so: %d", rec.Code)
	}
}

// --- access -------------------------------------------------------------------------------

func TestServiceRoutesHoldTheHostedLevels(t *testing.T) {
	a := auth.NewStore(false)
	a.AddKey("k-read", auth.Grants{"container:api": "read"})
	a.AddKey("k-write", auth.Grants{"container:api": "write"})
	a.AddKey("k-full", auth.Grants{"container:api": "full"})
	a.AddKey("k-other", auth.Grants{"container:other": "full"})
	s := newServiceStack(t, nil, a)
	as := func(key string) func(*http.Request) {
		return func(r *http.Request) { r.Header.Set("Authorization", "Bearer "+key) }
	}
	code := func(key, method, path string, body any) int {
		return s.do(method, path, body, as(key)).Code
	}

	if c := code("k-write", "PUT", "/v1/container/api/services/web", healthy); c != 403 {
		t.Fatalf("deploy needs full, write got %d", c)
	}
	if c := code("k-full", "PUT", "/v1/container/api/services/web", healthy); c != 201 {
		t.Fatalf("deploy with full: %d", c)
	}
	if c := code("k-other", "GET", "/v1/container/api/services", nil); c != 403 {
		t.Fatalf("a grant on another instance reaches nothing here: %d", c)
	}
	for _, r := range []struct {
		method, path string
		body         any
		need         string
	}{
		{"GET", "/v1/container/api/services", nil, "read"},
		{"GET", "/v1/container/api/services/web", nil, "read"},
		{"GET", "/v1/container/api/services/web/logs", nil, "read"},
		{"GET", "/v1/container/api/services/web/build-log", nil, "read"},
		{"GET", "/v1/container/api/secrets", nil, "read"},
		{"POST", "/v1/container/api/services/web/start", nil, "write"},
		{"POST", "/v1/container/api/services/web/stop", nil, "write"},
		{"POST", "/v1/container/api/services/web/rotate-key", nil, "full"},
		{"PUT", "/v1/container/api/secrets", map[string]any{"set": map[string]any{"K": "v"}}, "full"},
		{"DELETE", "/v1/container/api/services/web", nil, "full"},
	} {
		order := []string{"read", "write", "full"}
		for i, level := range order {
			allowed := false
			for _, ok := range order[:i+1] {
				allowed = allowed || ok == r.need
			}
			got := code("k-"+level, r.method, r.path, r.body)
			if allowed && got == 403 {
				t.Errorf("%s %s: %s must be enough, got 403", r.method, r.path, level)
			}
			if !allowed && got != 403 {
				t.Errorf("%s %s needs %s: %s got %d", r.method, r.path, r.need, level, got)
			}
		}
	}
	// With no key at all the API is closed, and the service's own address is not: that is
	// what makes it a public address.
	if c := s.do("GET", "/v1/container/api/services", nil, func(r *http.Request) { r.Header.Del("Authorization") }).Code; c != 401 {
		t.Fatalf("no key: %d", c)
	}
}

// --- streaming and upgrades ---------------------------------------------------------------

func TestAStreamedResponsePassesAsItIsSent(t *testing.T) {
	release := make(chan struct{})
	backend := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/healthz" {
			return
		}
		w.Header().Set("Content-Type", "text/plain")
		fmt.Fprint(w, "first\n")
		w.(http.Flusher).Flush()
		<-release
		fmt.Fprint(w, "second\n")
	})
	s := newServiceStack(t, backend)
	front := httptest.NewServer(s.mux)
	defer front.Close()
	defer close(release)
	s.deploy("web", healthy)
	s.start("web")
	s.waitStatus("web", "running")

	res, err := http.Get(front.URL + "/run/api--web/stream")
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	line := make(chan string, 1)
	go func() {
		l, _ := bufio.NewReader(res.Body).ReadString('\n')
		line <- l
	}()
	select {
	case l := <-line:
		if l != "first\n" {
			t.Fatalf("got %q", l)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("the first chunk was held back until the response finished: the body is being buffered")
	}
}

func TestAnUpgradePassesThrough(t *testing.T) {
	backend := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/healthz" {
			return
		}
		if !strings.EqualFold(r.Header.Get("Upgrade"), "echo") {
			http.Error(w, "expected an upgrade", 400)
			return
		}
		conn, rw, err := w.(http.Hijacker).Hijack()
		if err != nil {
			return
		}
		defer conn.Close()
		fmt.Fprint(rw, "HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: echo\r\n\r\n")
		rw.Flush()
		for {
			l, err := rw.ReadString('\n')
			if err != nil {
				return
			}
			fmt.Fprint(rw, "echo:"+l)
			rw.Flush()
		}
	})
	s := newServiceStack(t, backend)
	front := httptest.NewServer(s.mux)
	defer front.Close()
	s.deploy("web", healthy)
	s.start("web")
	s.waitStatus("web", "running")

	conn, err := net.Dial("tcp", front.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
	fmt.Fprintf(conn, "GET /run/api--web/socket HTTP/1.1\r\nHost: %s\r\nConnection: Upgrade\r\nUpgrade: echo\r\n\r\n", front.Listener.Addr())
	br := bufio.NewReader(conn)
	res, err := http.ReadResponse(br, nil)
	if err != nil || res.StatusCode != 101 {
		t.Fatalf("upgrade: %v %v", res, err)
	}
	fmt.Fprint(conn, "ping\n")
	if l, err := br.ReadString('\n'); err != nil || l != "echo:ping\n" {
		t.Fatalf("after the upgrade the connection is the service's: %q %v", l, err)
	}
}

// --- config -------------------------------------------------------------------------------

func TestServiceSettingsAreValidatedAndClamped(t *testing.T) {
	d := ParseConfig(nil)
	if d.MaxServices != 1 || d.MaxServicesMonthlyUSD != 35 || d.AllowDockerfiles || d.OnServiceChange != "" {
		t.Fatalf("defaults: %+v", d)
	}
	c := ParseConfig(map[string]any{"maxServices": 99.0, "maxServicesMonthlyUsd": 1e9, "allowDockerfiles": "yes", "onServiceChange": "not a ref"})
	if c.MaxServices != MaxServicesCeiling || c.MaxServicesMonthlyUSD != MaxServicesMonthlyUSDCeiling || c.AllowDockerfiles || c.OnServiceChange != "" {
		t.Fatalf("a stored value out of range is clamped, never trusted: %+v", c)
	}
	for _, bad := range []map[string]any{
		{"maxServices": 11.0}, {"maxServices": 1.5}, {"maxServices": -1.0},
		{"maxServicesMonthlyUsd": 2001.0}, {"maxServicesMonthlyUsd": -1.0},
		{"allowDockerfiles": "yes"}, {"onServiceChange": "nofunction"},
	} {
		if err := ValidateConfig(bad); err == nil {
			t.Errorf("%v must be refused on a write", bad)
		}
	}
	if err := ValidateConfig(map[string]any{"maxServices": 10.0, "maxServicesMonthlyUsd": 0.0, "allowDockerfiles": true, "onServiceChange": "fns/hook"}); err != nil {
		t.Fatalf("a valid config: %v", err)
	}
}

func TestAServiceURLNamesAnAddressACallerCanUse(t *testing.T) {
	s := newServiceStack(t, nil)
	s.deploy("web", healthy)
	// The host the caller reached the emulator on, when the request has one.
	rec := s.do("GET", "/v1/container/api/services/web", nil, func(r *http.Request) { r.Host = "altengine:9191" })
	if got := decode(t, rec)["service"].(map[string]any)["url"]; got != "http://altengine:9191/run/api--web/" {
		t.Fatalf("url from the request's host: %v", got)
	}
	// An in-process call has none, so the listen address — and "every interface" is not an
	// address anyone can open.
	s.h.WithHost("0.0.0.0:9191")
	if got := s.get("web")["url"]; got != "http://127.0.0.1:9191/run/api--web/" {
		t.Fatalf("url from the listen address: %v", got)
	}
}
