package container

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/altlimit/altengine/cli/internal/auth"
	"github.com/altlimit/altengine/cli/internal/common"
	"github.com/altlimit/altengine/cli/internal/control"
)

const dockerTestImage = "nginx:alpine"

func dockerOut(t *testing.T, args ...string) string {
	t.Helper()
	out, err := exec.Command("docker", args...).CombinedOutput()
	if err != nil {
		t.Fatalf("docker %s: %v: %s", strings.Join(args, " "), err, out)
	}
	return strings.TrimSpace(string(out))
}

// The one test that needs a daemon: everything else about a service is exercised with the fake
// runner, and this is what proves the real one does what the fake stands in for — an image
// started detached on a loopback port, a Dockerfile built from its text alone, readiness read
// through Docker's port proxy, logs, and above all that NOTHING IS LEFT RUNNING afterwards.
//
// Skipped without Docker, and without the image already pulled: a test run must not need the
// network.
func TestRealDockerRunsBuildsAndCleansUp(t *testing.T) {
	runner := &DockerServiceRunner{}
	if !runner.Available() {
		t.Skip("no Docker daemon")
	}
	if err := exec.Command("docker", "image", "inspect", dockerTestImage).Run(); err != nil {
		t.Skipf("%s is not pulled; `docker pull %s` to run this test", dockerTestImage, dockerTestImage)
	}

	// A scope of this test's own, so what it checks and clears is only what it started.
	scope := "test-" + strings.ReplaceAll(common.UUID(), "-", "")[:12]
	filter := "label=" + labelScope + "=" + scope
	containers := func() []string { return strings.Fields(dockerOut(t, "ps", "--all", "--quiet", "--filter", filter)) }

	reg, err := control.New("")
	if err != nil {
		t.Fatal(err)
	}
	svcs := NewServices(runner)
	svcs.scope = scope
	svcs.StartupLimit = 60 * time.Second
	closed := false
	t.Cleanup(func() {
		if !closed {
			if err := svcs.Close(); err != nil {
				t.Errorf("close: %v", err)
			}
		}
		// Whatever the assertions above did or did not get to, leave the daemon as it was.
		if err := runner.RemoveScope(context.Background(), scope); err != nil {
			t.Errorf("clearing up: %v", err)
		}
		if left := containers(); len(left) != 0 {
			t.Errorf("containers left behind: %v", left)
		}
		if images := strings.Fields(dockerOut(t, "images", "--quiet", "--filter", filter)); len(images) > 0 {
			dockerOut(t, append([]string{"rmi", "--force"}, images...)...)
		}
	})
	mux := http.NewServeMux()
	h := NewHandler(reg, auth.NewStore(true), NewStore(&fakeRunner{avail: true}), mux).WithServices(svcs)
	h.Register(mux)
	inst := reg.GetOrCreate("container", "api")
	s := &serviceStack{t: t, reg: reg, mux: mux, h: h, svcs: svcs, inst: inst}
	s.config(map[string]any{"allowedImages": []any{dockerTestImage}, "allowDockerfiles": true, "maxServices": 5, "maxServicesMonthlyUsd": 100})
	s.do("PUT", "/v1/container/api/secrets", map[string]any{"set": map[string]any{"API_KEY": "from-the-secret-store"}})

	waitDocker := func(name, want string) map[string]any {
		t.Helper()
		deadline := time.Now().Add(90 * time.Second)
		for {
			got := s.get(name)
			if got["status"] == want {
				return got
			}
			if got["status"] == "failed" && want != "failed" {
				t.Fatalf("service %s failed: %v", name, got["error"])
			}
			if time.Now().After(deadline) {
				t.Fatalf("service %s is %v (%v), want %s", name, got["status"], got["error"], want)
			}
			time.Sleep(100 * time.Millisecond)
		}
	}
	fetch := func(path string) *httptest.ResponseRecorder { return s.do("GET", path, nil) }

	// --- a public image, with a health path ------------------------------------------------
	s.deploy("web", map[string]any{
		"image": dockerTestImage, "port": 80, "health": map[string]any{"path": "/"},
		"env": map[string]any{"GREETING": "hi"}, "secrets": []any{"API_KEY"},
	})
	if n := len(containers()); n != 0 {
		t.Fatalf("deploying must start nothing, %d containers exist", n)
	}
	if rec := fetch("/run/api--web/"); rec.Code != 503 || rec.Header().Get("Retry-After") != "5" {
		t.Fatalf("the first request answers 503 and brings the service up: %d", rec.Code)
	}
	waitDocker("web", "running")
	rec := fetch("/run/api--web/")
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), "nginx") {
		t.Fatalf("the forwarder reaches the container: %d %s", rec.Code, rec.Body.String())
	}
	if rec.Header().Get("Server") != "" {
		t.Errorf("the container's Server header must not pass: %q", rec.Header().Get("Server"))
	}

	names := strings.Fields(dockerOut(t, "ps", "--filter", filter, "--filter", "label="+labelService+"=web", "--format", "{{.Names}}"))
	if len(names) != 1 || !strings.HasPrefix(names[0], "altengine-svc-web-") {
		t.Fatalf("one recognisable container for the service: %v", names)
	}
	// Published on loopback only: the forwarder is the service's address.
	if port := dockerOut(t, "port", names[0], "80/tcp"); !strings.HasPrefix(port, "127.0.0.1:") || strings.Contains(port, "0.0.0.0") || strings.Contains(port, "[::]") {
		t.Fatalf("the port must be published on 127.0.0.1 only: %q", port)
	}
	// Its own environment — the definition's, the secret's and the platform's — and not ours.
	t.Setenv("ALTENGINE_TEST_HOST_ONLY", "must-not-leak")
	env := dockerOut(t, "exec", names[0], "env")
	for _, want := range []string{"GREETING=hi", "API_KEY=from-the-secret-store", "PORT=80", "AE_SERVICE=web", "AE_ORIGIN_AUTH="} {
		if !strings.Contains(env, want) {
			t.Errorf("container env lacks %s:\n%s", want, env)
		}
	}
	if strings.Contains(env, "ALTENGINE_TEST_HOST_ONLY") {
		t.Errorf("the host's environment must not reach the container:\n%s", env)
	}
	// What it printed is readable.
	deadline := time.Now().Add(10 * time.Second)
	for {
		page := decode(t, fetch("/v1/container/api/services/web/logs"))
		if lines, _ := page["lines"].([]any); len(lines) > 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("no logs from a running nginx")
		}
		time.Sleep(100 * time.Millisecond)
	}

	// --- a Dockerfile, built from its text alone, readiness by the port ----------------------
	s.deploy("built", map[string]any{
		"build": map[string]any{"dockerfile": "FROM " + dockerTestImage + "\nRUN echo built-by-the-emulator-test > /usr/share/nginx/html/index.html\n"},
		"port":  80,
	})
	s.start("built")
	waitDocker("built", "running")
	if rec := fetch("/run/api--built/"); rec.Code != 200 || !strings.Contains(rec.Body.String(), "built-by-the-emulator-test") {
		t.Fatalf("the built image is what runs: %d %s", rec.Code, rec.Body.String())
	}
	if page := decode(t, fetch("/v1/container/api/services/built/build-log")); len(page["lines"].([]any)) == 0 {
		t.Fatalf("a build leaves a build log: %v", page)
	}

	// --- one that exits: failed, and nothing left of it ------------------------------------
	s.deploy("dies", map[string]any{"image": dockerTestImage, "port": 80, "cmd": []any{"sh", "-c", "echo going down; exit 3"}})
	s.start("dies")
	failed := waitDocker("dies", "failed")
	if !strings.Contains(fmt.Sprint(failed["error"]), "keeps stopping") {
		t.Fatalf("error: %v", failed["error"])
	}
	if n := len(containers()); n != 2 {
		t.Fatalf("a failed service must not leave its container: %d containers, want the 2 running services'", n)
	}
	// Its container is gone, and what it said on the way down is not.
	if body := fetch("/v1/container/api/services/dies/logs").Body.String(); !strings.Contains(body, "going down") {
		t.Fatalf("the output of a container that exited must still be readable: %s", body)
	}

	// --- a port nothing listens on is not "running" ----------------------------------------
	svcs.StartupLimit = 3 * time.Second
	s.deploy("deaf", map[string]any{"image": dockerTestImage, "port": 9999})
	s.start("deaf")
	if failed := waitDocker("deaf", "failed"); failed["error"] != "nothing is listening on port 9999" {
		t.Fatalf("Docker's port proxy accepts for a container that is not listening — that must not read as ready: %v", failed["error"])
	}

	// --- stop, remove, shut down ------------------------------------------------------------
	s.do("POST", "/v1/container/api/services/web/stop", nil)
	if n := len(containers()); n != 1 {
		t.Fatalf("a stopped service has no container: %d left, want only built's", n)
	}
	if rec := fetch("/run/api--web/"); rec.Code != 503 {
		t.Fatalf("stopped: %d", rec.Code)
	}
	closed = true
	if err := svcs.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
	if left := containers(); len(left) != 0 {
		t.Fatalf("shutting down must remove every service's container, left: %v", left)
	}
}
