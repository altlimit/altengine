package manifest_test

// A v2 manifest end to end: a mailbox created closed, given its file store and names, and its
// routes turned on after the functions they hand mail to; a container instance's services,
// secrets and job images. Then redeployed: the mailbox's setup does not run again, and what an
// owner changed is kept. The local counterpart of hosted test/deploysetup.test.ts and
// test/deploycontainer.test.ts.

import (
	"encoding/json"
	"net/http"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/altlimit/altengine/cli/internal/manifest"
)

const (
	helloImage = "hashicorp/http-echo@sha256:fcb75f691c8b0414d670ae570240cbf95502cc18a9ba57e982ecac589760a186"
	jobImage   = "busybox@sha256:a7dbc319b1438115a207e11930dc4bb3e643dcb3ec0bdd694bb36cd8fad289ec"
)

const infoCode = `export default { async fetch(request, env) {
  const { addresses } = await env.mailbox.listAddresses({ instance: env.MAILBOX }, { limit: 10 });
  return Response.json({ addresses: addresses.map((a) => a.address) });
} }`

const onmailCode = `export default { async fetch(request) {
  const m = await request.json();
  return Response.json({ got: m.subject });
} }`

func hello(p *project, extra func(M)) string {
	doc := M{
		"altengine": 2,
		"name":      "hello-world",
		"version":   "1.0.0",
		"instances": M{
			"site": M{
				"service":       "static",
				"site":          M{"base": "./site/", "files": M{"/index.html": p.file("site/index.html", "<h1>hello</h1>")}},
				"runtimeConfig": M{"path": "/altengine.json", "expose": []any{"fns", "web"}},
			},
			"files": M{"service": "blob"},
			"fns": M{
				"service": "functions",
				"env":     M{"MAILBOX": "${mail}", "CONTAINER": "${web}"},
				"functions": M{
					"info":   M{"module": M{"url": "./fns/info.mjs", "sha256": p.sha("fns/info.mjs", infoCode)}, "grants": M{"mailbox:${mail}": "read"}},
					"onmail": M{"module": M{"url": "./fns/onmail.mjs", "sha256": p.sha("fns/onmail.mjs", onmailCode)}, "grants": M{"mailbox:${mail}": "write"}},
					"job":    M{"module": M{"url": "./fns/onmail.mjs", "sha256": p.sha("fns/onmail.mjs", onmailCode)}, "grants": M{"container:${web}": "write"}},
				},
			},
			"mail": M{
				"service":   "mailbox",
				"addresses": []any{"hello"},
				"fileStore": "${files}",
				"initialConfig": M{
					"settings": M{"acceptMode": "registered", "sendMode": "reply", "retentionDays": 7},
					"routes":   []any{M{"match": M{"to": "hello"}, "do": []any{M{"function": "${fns}/onmail"}}}},
				},
			},
			"web": M{
				"service": "container",
				"config":  M{"maxConcurrent": 1},
				"secrets": M{"GREETING": M{"description": "what it says"}},
				"services": M{"hello": M{
					"image": helloImage, "cmd": []any{"-listen=:8080", "-text=hi"}, "port": 8080, "sleep": "idle",
					"env": M{"FNS": "${fns:url}"}, "secrets": []any{"GREETING"},
				}},
				"jobImages": []any{jobImage},
			},
		},
	}
	if extra != nil {
		extra(doc)
	}
	return p.manifest(doc)
}

func changesOf(plan *manifest.Plan, key string) string {
	for _, i := range plan.Instances {
		if i.Key == key {
			return strings.Join(i.Changes, " | ")
		}
	}
	return ""
}

func TestV2MailboxAndContainerDeploy(t *testing.T) {
	e := startEmu(t, "")
	p := newProject(t)
	path := hello(p, nil)

	// The secret is asked for before anything is created.
	resp, err := e.deploy(manifest.Request{Manifest: path})
	if err == nil || !strings.Contains(err.Error(), "GREETING") {
		t.Fatalf("deploy without the secret: %v", err)
	}
	if c := changesOf(resp.Plan, "mail"); !strings.Contains(c, "register hello") || !strings.Contains(c, "keep its files in hello-world-files") ||
		!strings.Contains(c, "accepts registered, sends reply") {
		t.Fatalf("mail changes = %q", c)
	}
	if c := changesOf(resp.Plan, "web"); !strings.Contains(c, "allow jobs to run 1 pinned image") || !strings.Contains(c, "deploy service hello (small, sleeps when idle, from a pinned image)") {
		t.Fatalf("web changes = %q", c)
	}

	resp = e.mustDeploy(manifest.Request{Manifest: path, Secrets: map[string]map[string]string{"web": {"GREETING": "hi"}}})

	// The mailbox: its names, its file store, and its reviewed settings and routes, on.
	cfg := e.config("mailbox", "hello-world-mail")
	st := cfg["settings"].(M)
	if st["acceptMode"] != "registered" || st["sendMode"] != "reply" || st["retentionDays"] != 7.0 {
		t.Fatalf("mailbox settings = %v", st)
	}
	if r := cfg["routes"].([]any); len(r) != 1 || r[0].(M)["do"].([]any)[0].(M)["function"] != "hello-world-fns/onmail" {
		t.Fatalf("routes = %v", r)
	}
	addrs := e.mcp("mailbox_list_addresses", M{"instance": "hello-world-mail"})
	if b, _ := json.Marshal(addrs); !strings.Contains(string(b), `"hello"`) {
		t.Fatalf("addresses = %s", b)
	}
	if fs := e.mcp("mailbox_info", M{"instance": "hello-world-mail"}); !strings.Contains(mustJSON(fs), "hello-world-files") {
		t.Fatalf("mailbox info = %s", mustJSON(fs))
	}

	// A function granted the mailbox reads it; mail to the name reaches the routed function.
	if code, body := get(t, e.base+"/fn/hello-world-fns/info"); code != 200 || !strings.Contains(body, "hello-world-mail.hello@") {
		t.Fatalf("info = %d %s", code, body)
	}
	req, _ := http.NewRequest("POST", e.base+"/v1/mailbox/hello-world-mail/inject?to=hello", strings.NewReader("From: jane@example.com\r\nSubject: Hi there\r\n\r\nhello"))
	req.Header.Set("Authorization", "Bearer test")
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	var injected struct {
		Message struct {
			ID string `json:"id"`
		} `json:"message"`
	}
	_ = json.NewDecoder(res.Body).Decode(&injected)
	res.Body.Close()
	if res.StatusCode != 201 || injected.Message.ID == "" {
		t.Fatalf("inject = %d", res.StatusCode)
	}
	var deliveries string
	for i := 0; i < 50; i++ {
		msg := e.mcp("mailbox_get_message", M{"instance": "hello-world-mail", "id": injected.Message.ID})
		deliveries = mustJSON(msg["deliveries"])
		if strings.Contains(deliveries, "ok") {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	if !strings.Contains(deliveries, "function:hello-world-fns/onmail") || !strings.Contains(deliveries, "ok") {
		t.Fatalf("deliveries = %s", deliveries)
	}

	// The container: exactly the declared images allowed, its secret stored, the service idle.
	ccfg := e.config("container", "hello-world-web")
	if !reflect.DeepEqual(ccfg["allowedImages"], []any{helloImage, jobImage}) || ccfg["allowDockerfiles"] == true || ccfg["maxConcurrent"] != 1.0 {
		t.Fatalf("container config = %v", ccfg)
	}
	svc := e.getJSON("/v1/container/hello-world-web/services")["services"].([]any)[0].(M)
	if svc["name"] != "hello" || svc["image"] != helloImage || svc["status"] != "idle" ||
		svc["env"].(M)["FNS"] != e.base+"/fn/hello-world-fns/" || !reflect.DeepEqual(svc["secrets"], []any{"GREETING"}) {
		t.Fatalf("service = %v", svc)
	}
	if s := e.getJSON("/v1/container/hello-world-web/secrets")["secrets"]; !reflect.DeepEqual(s, []any{"GREETING"}) {
		t.Fatalf("secrets = %v", s)
	}
	if u := instanceURL(resp, "web"); u != e.base+"/run/hello-world-web/" {
		t.Fatalf("web url = %q", u)
	}

	// An owner changes the mailbox; the app is deployed again.
	e.mcp("patch_instance_config", M{"service": "mailbox", "instance": "hello-world-mail", "changes": M{"routes": []any{}}})
	again := e.mustDeploy(manifest.Request{Manifest: path})
	if c := changesOf(again.Plan, "mail"); strings.Contains(c, "register") || strings.Contains(c, "turn on") {
		t.Fatalf("redeploy mail changes = %q", c)
	}
	if !strings.Contains(strings.Join(again.Plan.Warnings, " "), "hello-world-mail is set up already") {
		t.Fatalf("warnings = %v", again.Plan.Warnings)
	}
	if r := e.config("mailbox", "hello-world-mail")["routes"].([]any); len(r) != 0 {
		t.Fatalf("the redeploy put the owner's routes back: %v", r)
	}
	if c := changesOf(again.Plan, "web"); strings.Contains(c, "allow jobs") || !strings.Contains(c, "update service hello") {
		t.Fatalf("redeploy web changes = %q", c)
	}
}

func TestV2MailboxSetupFinishesOnTheRunAfterAFailure(t *testing.T) {
	e := startEmu(t, "")
	p := newProject(t)
	// The route names a function the manifest does not deploy: the setup stops at its last step.
	path := hello(p, func(doc M) {
		mail := doc["instances"].(M)["mail"].(M)
		mail["initialConfig"].(M)["routes"] = []any{M{"match": M{}, "do": []any{M{"function": "${fns}/missing"}}}}
	})
	secrets := map[string]map[string]string{"web": {"GREETING": "hi"}}
	if _, err := e.deploy(manifest.Request{Manifest: path, Secrets: secrets}); err == nil || !strings.Contains(err.Error(), "hello-world-fns/missing, which does not exist") {
		t.Fatalf("deploy = %v", err)
	}
	// Created, and closed: registered names only, sending off, no routes.
	st := e.config("mailbox", "hello-world-mail")["settings"].(M)
	if st["acceptMode"] != "registered" || st["sendMode"] != "off" {
		t.Fatalf("a half-set-up mailbox is open: %v", st)
	}
	// Fixed and run again: the setup it began is finished.
	path = hello(p, nil)
	e.mustDeploy(manifest.Request{Manifest: path, Secrets: secrets})
	cfg := e.config("mailbox", "hello-world-mail")
	if cfg["settings"].(M)["sendMode"] != "reply" || len(cfg["routes"].([]any)) != 1 {
		t.Fatalf("mailbox after the retry = %v", cfg)
	}
}

func mustJSON(v any) string {
	b, _ := json.Marshal(v)
	return string(b)
}
