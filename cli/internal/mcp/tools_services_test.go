// The container service tools, run for real.
//
// Driven through the MCP endpoint against the real container data plane, with only `docker`
// faked: the "container" is an HTTP server this test runs. So what is proven is that each tool
// reaches the one store the /v1 routes use — an agent's deploy is validated by the same
// validator, and the service it starts is the service the address serves.

package mcp

import (
	"fmt"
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

func newServiceToolHandler(t *testing.T) (*Handler, *http.ServeMux, *container.FakeServiceRunner) {
	t.Helper()
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, "hello from the service")
	}))
	t.Cleanup(backend.Close)
	_, port, _ := net.SplitHostPort(backend.Listener.Addr().String())
	runner := &container.FakeServiceRunner{Output: []string{"listening"}, BuildOutput: []string{"Step 1/1 : FROM scratch"}}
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
	reg.OnValidateConfig("container", container.ValidateConfig)
	h := NewHandler(reg, mux, true)
	h.Register(mux)
	if err := reg.SaveConfig(reg.GetOrCreate("container", "api"), map[string]any{"allowedImages": []any{"nginx:alpine"}}); err != nil {
		t.Fatal(err)
	}
	return h, mux, runner
}

func waitToolStatus(t *testing.T, h *Handler, name, want string) map[string]any {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		svc := runTool(t, h, "container_service_get", map[string]any{"instance": "api", "name": name})["service"].(map[string]any)
		if svc["status"] == want {
			return svc
		}
		if time.Now().After(deadline) {
			t.Fatalf("service %s is %v (%v), want %s", name, svc["status"], svc["error"], want)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestContainerServiceToolsRoundTrip(t *testing.T) {
	h, mux, runner := newServiceToolHandler(t)

	out := runTool(t, h, "container_secrets_set", map[string]any{"instance": "api", "set": map[string]any{"API_KEY": "s3cret"}})
	if out["instance"] != "api" || fmt.Sprint(out["secrets"]) != "[API_KEY]" {
		t.Fatalf("container_secrets_set: %v", out)
	}

	out = runTool(t, h, "container_service_deploy", map[string]any{
		"instance": "api", "name": "web", "image": "nginx:alpine", "port": 3000,
		"health_path": "/healthz", "env": map[string]any{"MODE": "dev"}, "secrets": []any{"API_KEY"}, "sleep": "never",
	})
	svc := out["service"].(map[string]any)
	if out["instance"] != "api" || out["created"] != true || svc["status"] != "idle" || svc["health_path"] != "/healthz" ||
		svc["port"] != float64(3000) || svc["sleep"] != "never" {
		t.Fatalf("container_service_deploy: %v", out)
	}
	if len(runner.Starts()) != 0 {
		t.Fatal("deploying must start nothing")
	}
	// The same definition again is the same service.
	if again := runTool(t, h, "container_service_deploy", map[string]any{
		"instance": "api", "name": "web", "image": "nginx:alpine", "port": 3000,
		"health_path": "/healthz", "env": map[string]any{"MODE": "dev"}, "secrets": []any{"API_KEY"}, "sleep": "never",
	}); again["created"] != false {
		t.Fatalf("a repeated deploy must not be a create: %v", again)
	}

	// scale_min and scale_max are the definition's scale, as hosted.
	scaled := runTool(t, h, "container_service_deploy", map[string]any{
		"instance": "api", "name": "web", "image": "nginx:alpine", "port": 3000,
		"health_path": "/healthz", "env": map[string]any{"MODE": "dev"}, "secrets": []any{"API_KEY"}, "sleep": "never",
		"scale_min": 1, "scale_max": 2,
	})
	if got := fmt.Sprint(scaled["service"].(map[string]any)["scale"]); got != "map[max:2 min:1]" {
		t.Fatalf("scale_min and scale_max: %s", got)
	}

	list := runTool(t, h, "container_service_list", map[string]any{"instance": "api"})
	if services, _ := list["services"].([]any); len(services) != 1 || fmt.Sprint(list["secrets"]) != "[API_KEY]" || list["instance"] != "api" {
		t.Fatalf("container_service_list: %v", list)
	}
	if strings.Contains(fmt.Sprint(list), "s3cret") {
		t.Fatal("no tool may return a secret's value")
	}

	logs := runTool(t, h, "container_service_logs", map[string]any{"instance": "api", "name": "web"})
	if !strings.Contains(fmt.Sprint(logs["note"]), "no machine yet") || logs["instance"] != "api" {
		t.Fatalf("logs before a start: %v", logs)
	}

	started := runTool(t, h, "container_service_start", map[string]any{"instance": "api", "name": "web"})
	if started["service"].(map[string]any)["status"] != "starting" {
		t.Fatalf("start answers at once with 'starting': %v", started)
	}
	running := waitToolStatus(t, h, "web", "running")
	if env := runner.Starts()[0].Env; env["API_KEY"] != "s3cret" || env["MODE"] != "dev" || env["PORT"] != "3000" {
		t.Fatalf("the service an agent deployed is started with its definition: %v", env)
	}
	// The tool and the address are the same service.
	u := fmt.Sprint(running["url"])
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest("GET", u[strings.Index(u, "/run/"):], nil))
	if rec.Code != 200 || rec.Body.String() != "hello from the service" {
		t.Fatalf("the service's url answers: %d %s", rec.Code, rec.Body.String())
	}

	// Stop and remove take a live endpoint down, so each waits for confirm.
	for _, tool := range []string{"container_service_stop", "container_service_remove"} {
		text, isErr := toolText(t, h, tool, map[string]any{"instance": "api", "name": "web"})
		if !isErr || !strings.Contains(text, "confirm") {
			t.Fatalf("%s must refuse without confirm: %s", tool, text)
		}
		text, isErr = toolText(t, h, tool, map[string]any{"instance": "api", "name": "web", "confirm": false})
		if !isErr {
			t.Fatalf("%s must refuse confirm: false: %s", tool, text)
		}
	}
	if svc := waitToolStatus(t, h, "web", "running"); svc["status"] != "running" || runner.Live() != 1 {
		t.Fatal("a refused stop must have stopped nothing")
	}

	stopped := runTool(t, h, "container_service_stop", map[string]any{"instance": "api", "name": "web", "confirm": true})
	if stopped["service"].(map[string]any)["status"] != "stopped" || runner.Live() != 0 {
		t.Fatalf("container_service_stop: %v", stopped)
	}
	removed := runTool(t, h, "container_service_remove", map[string]any{"instance": "api", "name": "web", "confirm": true})
	if removed["removed"] != true || removed["instance"] != "api" {
		t.Fatalf("container_service_remove: %v", removed)
	}
	if text, isErr := toolText(t, h, "container_service_get", map[string]any{"instance": "api", "name": "web"}); !isErr || !strings.Contains(text, "no service 'web'") {
		t.Fatalf("a removed service is gone: %s", text)
	}
}

func TestContainerServiceToolsRefuseWhatTheAPIRefuses(t *testing.T) {
	h, _, runner := newServiceToolHandler(t)
	refuses := func(why string, args map[string]any, want string) {
		t.Helper()
		args["instance"] = "api"
		if _, ok := args["name"]; !ok {
			args["name"] = "web"
		}
		text, isErr := toolText(t, h, "container_service_deploy", args)
		if !isErr || !strings.Contains(text, want) {
			t.Errorf("%s: got %q, want an error containing %q", why, text, want)
		}
	}
	refuses("image not allowed", map[string]any{"image": "redis:7"}, "is not in this instance's allowedImages")
	refuses("dockerfile not allowed", map[string]any{"dockerfile": "FROM scratch"}, "does not allow Dockerfile builds")
	refuses("both", map[string]any{"image": "nginx:alpine", "dockerfile": "FROM scratch"}, "give exactly one of")
	refuses("context without a dockerfile", map[string]any{"image": "nginx:alpine", "context": "src/"}, "context applies to a service built from a dockerfile")
	refuses("bad name", map[string]any{"image": "nginx:alpine", "name": "Not_A_Name"}, "a service name is")
	refuses("bad port", map[string]any{"image": "nginx:alpine", "port": 0}, "port must be an integer")
	refuses("scale_min while sleeping", map[string]any{"image": "nginx:alpine", "scale_min": 1}, "scale.min must be 0 for a service that sleeps when idle")
	refuses("scale_max too many", map[string]any{"image": "nginx:alpine", "scale_max": 11}, "scale.max must be a whole number from 1 to 10")
	// An argument the tool does not take is refused before anything runs.
	refuses("unknown argument", map[string]any{"image": "nginx:alpine", "healthPath": "/x"}, "unknown argument")

	if text, isErr := toolText(t, h, "container_service_get", map[string]any{"instance": "nope", "name": "web"}); !isErr || !strings.Contains(text, "container instance 'nope' not found") {
		t.Fatalf("an unknown instance: %s", text)
	}

	// A Dockerfile is built from its text, and the build log is where a failure is read.
	runTool(t, h, "patch_instance_config", map[string]any{"service": "container", "instance": "api", "changes": map[string]any{"allowDockerfiles": true}})
	out := runTool(t, h, "container_service_deploy", map[string]any{"instance": "api", "name": "built", "dockerfile": "FROM scratch\n"})
	if out["service"].(map[string]any)["image"] != "dockerfile" {
		t.Fatalf("a built service: %v", out)
	}
	runTool(t, h, "container_service_start", map[string]any{"instance": "api", "name": "built"})
	waitToolStatus(t, h, "built", "running")
	if b := runner.Builds(); len(b) != 1 || b[0].Dockerfile != "FROM scratch\n" {
		t.Fatalf("builds: %+v", b)
	}
	deadline := time.Now().Add(3 * time.Second)
	for {
		page := runTool(t, h, "container_service_logs", map[string]any{"instance": "api", "name": "built", "build": true})
		if lines, _ := page["lines"].([]any); len(lines) == 1 && lines[0].(map[string]any)["message"] == "Step 1/1 : FROM scratch" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("build log: %v", page)
		}
		time.Sleep(5 * time.Millisecond)
	}
	refuses("a build context is not emulated", map[string]any{"name": "ctx", "dockerfile": "FROM scratch", "context": "src/"}, "build.context")

	// One too many, by the instance's own limit.
	runTool(t, h, "patch_instance_config", map[string]any{"service": "container", "instance": "api", "changes": map[string]any{"maxServices": 1}})
	refuses("one service too many", map[string]any{"name": "second", "image": "nginx:alpine"}, "may hold 1 service (maxServices)")
}
