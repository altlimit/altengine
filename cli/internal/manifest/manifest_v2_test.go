package manifest

// Parity with the hosted parser's tests for container services (test/deploymanifest.test.ts,
// "container services") and manifest v2 (test/deploymanifest-v2.test.ts): the same manifests are
// accepted and refused with the same words.

import (
	"fmt"
	"reflect"
	"sort"
	"strings"
	"testing"
)

var svcIMG = "ghcr.io/acme/api@sha256:" + strings.Repeat("b", 64)

func jobIMG(n int) string {
	return fmt.Sprintf("ghcr.io/acme/job%d@sha256:%s", n, strings.Repeat(fmt.Sprintf("%02d", n), 32))
}

func withAPI(api M, extra M) M {
	m := base(nil)
	c := M{"service": "container", "services": M{"api": api}}
	for k, v := range extra {
		c[k] = v
	}
	m["instances"].(M)["api"] = c
	return m
}

func apiService(t *testing.T, m M) ServiceDecl {
	t.Helper()
	got, _ := parseOK(t, m)
	return got.Instance("api").Services[0]
}

func TestContainerServicesAcceptPinnedImageAndDockerfile(t *testing.T) {
	s := apiService(t, withAPI(M{"image": svcIMG, "port": 3000, "size": "medium", "sleep": "never", "default": true}, nil))
	if s.Image != svcIMG || *s.Port != 3000 || s.Size != "medium" || s.Sleep != "never" || !*s.Default || len(s.Env) != 0 || len(s.Secrets) != 0 {
		t.Fatalf("service = %+v", s)
	}
	s = apiService(t, withAPI(M{"build": M{"dockerfile": M{"url": "./Dockerfile", "sha256": strings.ToUpper(H)}}}, nil))
	if !reflect.DeepEqual(s.Dockerfile, &DockerfileRef{URL: "./Dockerfile", SHA256: H}) {
		t.Fatalf("dockerfile = %+v", s.Dockerfile)
	}
}

func TestContainerServicesScale(t *testing.T) {
	if s := apiService(t, withAPI(M{"image": svcIMG, "sleep": "never", "scale": M{"min": 2, "max": 4}}, nil)); !reflect.DeepEqual(s.Scale, map[string]any{"min": 2.0, "max": 4.0}) {
		t.Fatalf("scale = %v", s.Scale)
	}
	if s := apiService(t, withAPI(M{"image": svcIMG}, nil)); s.Scale != nil {
		t.Fatalf("scale = %v", s.Scale)
	}
	parseErr(t, withAPI(M{"image": svcIMG, "scale": 3}, nil), `scale must be an object`)
	parseErr(t, withAPI(M{"image": svcIMG, "scale": M{"max": 2, "target": 1}}, nil), `scale\.target is not a field of scale`)
	parseErr(t, withAPI(M{"image": svcIMG, "scale": M{"max": "2"}}, nil), `scale\.max must be a number`)
}

func TestContainerServicesRefuseWhatIsNotPinned(t *testing.T) {
	for _, image := range []any{"ghcr.io/acme/api:latest", "nginx", "ghcr.io/acme/api@sha256:abc", 5} {
		parseErr(t, withAPI(M{"image": image}, nil), `pinned by digest`)
	}
	parseErr(t, withAPI(M{"build": M{"dockerfile": M{"url": "./Dockerfile", "sha256": H}, "context": "src/"}}, nil), `build\.context cannot be set by a manifest`)
	parseErr(t, withAPI(M{"build": M{"dockerfile": M{"url": "./Dockerfile"}}}, nil), `sha256`)
	parseErr(t, withAPI(M{"build": M{"dockerfile": "FROM node:22"}}, nil), `must be an object`)
	parseErr(t, withAPI(M{"build": M{"dockerfile": M{"url": "./Dockerfile", "sha256": H}, "args": M{}}}, nil), `build\.args is not a field`)
	parseErr(t, withAPI(M{}, nil), `exactly one of 'image' and 'build'`)
	parseErr(t, withAPI(M{"image": svcIMG, "build": M{"dockerfile": M{"url": "./D", "sha256": H}}}, nil), `exactly one`)
}

func TestContainerServicesNamesFieldsAndEnv(t *testing.T) {
	parseErr(t, base(M{"instances": M{"api": M{"service": "container"}}}), `declares services, not jobs`)
	parseErr(t, base(M{"instances": M{"db": M{"service": "datastore", "services": M{"api": M{"image": svcIMG}}}}}), `only for container`)
	for _, name := range []string{"API", "a--b", "3x", strings.Repeat("x", 21)} {
		parseErr(t, base(M{"instances": M{"api": M{"service": "container", "services": M{name: M{"image": svcIMG}}}}}), `lowercase letters`)
	}
	parseErr(t, withAPI(M{"image": svcIMG, "mounts": []any{"/data"}}, nil), `mounts is not a field of a service`)

	s := apiService(t, withAPI(M{"image": svcIMG, "env": M{"DB": "${datastore}", "API": "${functions:url}", "log_level": "debug"}}, nil))
	if !reflect.DeepEqual(s.Env, map[string]string{"DB": "${datastore}", "API": "${functions:url}", "log_level": "debug"}) {
		t.Fatalf("env = %v", s.Env)
	}
	parseErr(t, withAPI(M{"image": svcIMG, "env": M{"DB": "${orders}"}}, nil), `not declared`)
	parseErr(t, withAPI(M{"image": svcIMG, "env": M{"DB": "${datastore:url}"}}, nil), `has no url`)
	parseErr(t, withAPI(M{"image": svcIMG, "cmd": []any{"serve", "${datastore}"}}, nil), `only allowed in reference fields`)
	parseErr(t, withAPI(M{"image": svcIMG, "health": M{"path": "/${datastore}"}}, nil), `only allowed in reference fields`)
}

func TestContainerServicesSecretsAndConfig(t *testing.T) {
	m := withAPI(M{"image": svcIMG, "secrets": []any{"STRIPE_KEY"}}, M{"secrets": M{"STRIPE_KEY": M{"description": "Stripe key"}}})
	got, _ := parseOK(t, m)
	if d := got.Instance("api"); !reflect.DeepEqual(d.Services[0].Secrets, []string{"STRIPE_KEY"}) || !d.Secrets[0].Required || d.Secrets[0].Egress {
		t.Fatalf("secrets = %+v / %+v", d.Services[0].Secrets, d.Secrets)
	}
	parseErr(t, withAPI(M{"image": svcIMG, "secrets": []any{"MISSING"}}, nil), `not declared in the instance's secrets`)
	parseErr(t, withAPI(M{"image": svcIMG}, M{"secrets": M{"K": M{"egress": true, "hosts": []any{"api.example.com"}}}}), `'egress' is for functions`)
	parseErr(t, withAPI(M{"image": svcIMG, "env": M{"K": "1"}, "secrets": []any{"K"}}, M{"secrets": M{"K": M{}}}), `both a secret and an env value`)

	parseErr(t, withAPI(M{"image": svcIMG}, M{"config": M{"allowedImages": []any{"*"}}}), `allowedImages cannot be set by a manifest`)
	parseErr(t, withAPI(M{"image": svcIMG}, M{"initialConfig": M{"allowDockerfiles": true}}), `allowDockerfiles cannot be set by a manifest`)

	m = base(nil)
	m["instances"].(M)["files"] = M{"service": "blob"}
	m["instances"].(M)["api"] = M{"service": "container", "config": M{"blobStore": "${files}", "onServiceChange": "${functions}/hook", "maxServices": 2}, "services": M{"api": M{"image": svcIMG}}}
	_, refs := parseOK(t, m)
	want := []Ref{
		{From: "api", Field: "config.blobStore", Target: "files", Service: "blob", Level: "write"},
		{From: "api", Field: "config.onServiceChange", Target: "functions", Service: "functions", Level: "read"},
	}
	for _, w := range want {
		if !containsRef(refs, w) {
			t.Fatalf("refs %+v lack %+v", refs, w)
		}
	}
	parseErr(t, withAPI(M{"image": svcIMG}, M{"config": M{"blobStore": "my-files"}}), `must be a reference like`)
	parseErr(t, withAPI(M{"image": svcIMG}, M{"config": M{"onComplete": "fns/hook"}}), `must be a reference like`)

	m = withAPI(M{"image": svcIMG, "public": false}, nil)
	inst(m, "functions")["functions"].(M)["web"].(M)["grants"] = M{"container:${api}": "write"}
	_, refs = parseOK(t, m)
	if !containsRef(refs, Ref{From: "functions", Field: "functions.web.grants", Target: "api", Service: "container", Level: "write"}) {
		t.Fatalf("refs = %+v", refs)
	}
}

func TestContainerServicesOneDefaultAtMostTen(t *testing.T) {
	two := func(d bool) M {
		return base(M{"instances": M{"api": M{"service": "container", "services": M{"a": M{"image": svcIMG, "default": true}, "b": M{"image": svcIMG, "default": d}}}}})
	}
	parseErr(t, two(true), `only one service can be the default`)
	parseOK(t, two(false))
	many := M{}
	for i := 0; i < 11; i++ {
		many[fmt.Sprintf("s%d", i)] = M{"image": svcIMG}
	}
	parseErr(t, base(M{"instances": M{"api": M{"service": "container", "services": many}}}), `more than 10`)
}

func containsRef(refs []Ref, w Ref) bool {
	for _, r := range refs {
		if r == w {
			return true
		}
	}
	return false
}

// --- v2 ---------------------------------------------------------------------------------------

func v2(instances M, over M) M {
	m := M{"altengine": 2, "name": "helpdesk", "instances": instances}
	for k, v := range over {
		m[k] = v
	}
	return m
}

func fnDecl(grants M) M { return M{"module": M{"url": "./web.mjs", "sha256": H}, "grants": grants} }

func mailApp(mailbox M, extra M) M {
	mb := M{"service": "mailbox"}
	for k, v := range mailbox {
		mb[k] = v
	}
	inst := M{
		"functions": M{"service": "functions", "functions": M{"inbound": fnDecl(M{}), "web": fnDecl(M{"mailbox:${mailbox}": "write"})}},
		"tasks":     M{"service": "tasks", "queues": M{"mail": M{}}},
		"files":     M{"service": "blob"},
		"mailbox":   mb,
	}
	for k, v := range extra {
		inst[k] = v
	}
	return v2(inst, nil)
}

func TestV2AcceptsAMailboxWithSetup(t *testing.T) {
	m, refs := parseOK(t, mailApp(M{
		"addresses": []any{"Support", "inbox"},
		"fileStore": "${files}",
		"initialConfig": M{
			"settings": M{"acceptMode": "registered", "sendMode": "any", "retentionDays": 14, "keepRaw": true},
			"routes": []any{
				M{"match": M{"to": "support"}, "do": []any{M{"function": "${functions}/inbound"}, M{"queue": "${tasks}/mail"}}},
				M{"match": M{}, "do": []any{M{"channel": "${chat}/mail", "includeText": true}}},
			},
		},
	}, M{"chat": M{"service": "channel"}}))
	if m.Altengine != 2 || !reflect.DeepEqual(m.Instance("mailbox").Addresses, []string{"support", "inbox"}) || m.Instance("mailbox").FileStore != "${files}" {
		t.Fatalf("manifest = %+v", m.Instance("mailbox"))
	}
	var setup []string
	for _, r := range refs {
		if r.Setup {
			setup = append(setup, r.Target+":"+r.Level)
		}
		if r.Target == "mailbox" && (r.From != "functions" || r.Level != "write" || r.Setup) {
			t.Fatalf("mailbox grant ref = %+v", r)
		}
	}
	sort.Strings(setup)
	if !reflect.DeepEqual(setup, []string{"chat:write", "files:write", "functions:read", "tasks:write"}) {
		t.Fatalf("setup refs = %v", setup)
	}
}

func TestV2AcceptsJobOnlyContainersAndABoundMailbox(t *testing.T) {
	m, _ := parseOK(t, v2(M{
		"jobs":      M{"service": "container", "jobImages": []any{jobIMG(1), jobIMG(2)}},
		"web":       M{"service": "container", "services": M{"api": M{"image": jobIMG(3)}}, "jobImages": []any{jobIMG(4)}},
		"functions": M{"service": "functions", "functions": M{"go": fnDecl(M{"container:${jobs}": "write", "mailbox:${desk}": "read"})}},
	}, M{"uses": M{"desk": M{"service": "mailbox", "level": "read"}}}))
	if len(m.Instance("jobs").JobImages) != 2 || len(m.Instance("jobs").Services) != 0 || m.Use("desk").Service != "mailbox" {
		t.Fatalf("manifest = %+v", m)
	}
}

func TestV1StaysExactlyV1(t *testing.T) {
	v1 := func(instances M, over M) M {
		m := M{"altengine": 1, "name": "helpdesk", "instances": instances}
		for k, v := range over {
			m[k] = v
		}
		return m
	}
	parseErr(t, v1(M{"mailbox": M{"service": "mailbox"}}, nil), `must be one of .*container \(got 'mailbox'\)`)
	parseErr(t, v1(M{"jobs": M{"service": "container", "services": M{}}}, nil), `no services — a manifest declares services, not jobs`)
	parseErr(t, v1(M{"jobs": M{"service": "container", "services": M{"a": M{"image": jobIMG(1)}}, "jobImages": []any{jobIMG(2)}}}, nil), `needs a version 2 manifest`)
	parseErr(t, v1(M{"b": M{"service": "blob", "fileStore": "${b}"}}, nil), `needs a version 2 manifest`)
	parseErr(t, v1(M{"b": M{"service": "blob", "addresses": []any{"a"}}}, nil), `needs a version 2 manifest`)
	parseErr(t, v1(M{"b": M{"service": "blob"}}, M{"uses": M{"m": M{"service": "mailbox", "level": "read"}}}), `uses.m.service`)
	parseOK(t, v1(M{"b": M{"service": "blob", "someday": 1}}, nil))
}

func TestV2RefusesWrongVersionsFieldsAndServices(t *testing.T) {
	parseErr(t, v2(M{"b": M{"service": "blob"}}, M{"altengine": 3}), `must be 1 or 2`)
	parseErr(t, v2(M{"b": M{"service": "blob", "someday": 1}}, nil), `someday is not a field`)
	parseErr(t, v2(M{"b": M{"service": "blob", "jobImages": []any{jobIMG(1)}}}, nil), `only for container`)
	parseErr(t, v2(M{"b": M{"service": "blob", "addresses": []any{"a"}}}, nil), `only for mailbox`)
	parseErr(t, v2(M{"m": M{"service": "mailbox", "secrets": M{"A": M{}}}}, nil), `secrets is only for`)
	parseErr(t, v2(M{"m": M{"service": "mailbox", "config": M{"settings": M{"sendMode": "any"}}}}, nil), `set up once, when the app creates it`)
	parseErr(t, v2(M{"mailbox": M{"service": "blob"}}, nil), `named after the mailbox service`)
}

func TestV2RefusesBadReferencesInSetup(t *testing.T) {
	routes := func(action M) M {
		return mailApp(M{"initialConfig": M{"routes": []any{M{"match": M{}, "do": []any{action}}}}}, nil)
	}
	parseErr(t, routes(M{"function": "helpdesk-functions/inbound"}), `must be a reference like`)
	parseErr(t, routes(M{"function": "${nope}/inbound"}), `not declared`)
	parseErr(t, routes(M{"queue": "${functions}/mail"}), `is a functions instance, not tasks`)
	parseErr(t, routes(M{"webhook": "https://example.test/hook"}), `webhook is added by the mailbox's owner`)
	parseErr(t, routes(M{"function": "${functions}/inbound", "queue": "${tasks}/mail"}), `exactly one of`)
	parseErr(t, routes(M{"function": "${functions}/inbound", "extra": 1}), `extra is not a field`)
	parseErr(t, mailApp(M{"initialConfig": M{"routes": []any{M{"match": M{"to": "${files}"}, "do": []any{M{"function": "${functions}/inbound"}}}}}}, nil), `only allowed in reference fields`)
	parseErr(t, mailApp(M{"fileStore": "files"}, nil), `must be a reference like`)
	parseErr(t, mailApp(M{"fileStore": "${tasks}"}, nil), `is a tasks instance, not blob`)
	parseErr(t, mailApp(M{"initialConfig": M{"settings": M{"sendMode": "${files}"}}}, nil), `only allowed in reference fields`)
}

func TestV2RefusesMailboxSettingsWithTheMailboxsWords(t *testing.T) {
	set := func(s M) M { return mailApp(M{"initialConfig": M{"settings": s}}, nil) }
	parseErr(t, set(M{"region": "eu"}), `set region on the instance`)
	parseErr(t, set(M{"smtpPassword": "x"}), `smtpPassword cannot be set`)
	parseErr(t, set(M{"sendMode": "everyone"}), `sendMode must be one of`)
	parseErr(t, set(M{"retentionDays": 91}), `retentionDays must be an integer from 1 to 90`)
	parseErr(t, mailApp(M{"initialConfig": M{"secrets": M{}}}, nil), `secrets is not something a manifest sets`)
	parseErr(t, set(M{"acceptMode": "registered"}), `list them in addresses`)
	parseErr(t, mailApp(M{"initialConfig": M{"routes": []any{M{"match": M{"to": " "}, "do": []any{M{"function": "${functions}/inbound"}}}}}}, nil), `is blank`)
}

func TestV2BoundsNamesRoutesAndJobImages(t *testing.T) {
	names := func(n int) []any {
		out := []any{}
		for i := 0; i < n; i++ {
			out = append(out, fmt.Sprintf("n%d", i))
		}
		return out
	}
	parseOK(t, mailApp(M{"addresses": names(32)}, nil))
	parseErr(t, mailApp(M{"addresses": names(33)}, nil), `more than 32 names`)
	parseErr(t, mailApp(M{"addresses": []any{"a", "A"}}, nil), `listed twice`)
	parseErr(t, mailApp(M{"addresses": []any{"sales+eu"}}, nil), `no '\+'`)
	parseErr(t, mailApp(M{"addresses": []any{strings.Repeat("x", 65)}}, nil), `1-64`)
	parseErr(t, mailApp(M{"addresses": "support"}, nil), `list of names`)

	route := func(n int) M {
		do := []any{}
		for i := 0; i < n; i++ {
			do = append(do, M{"function": "${functions}/inbound"})
		}
		return M{"match": M{}, "do": do}
	}
	routes := func(n, actions int) []any {
		out := []any{}
		for i := 0; i < n; i++ {
			out = append(out, route(actions))
		}
		return out
	}
	parseOK(t, mailApp(M{"initialConfig": M{"routes": routes(20, 3)}}, nil))
	parseErr(t, mailApp(M{"initialConfig": M{"routes": routes(21, 1)}}, nil), `more than 20 routes`)
	parseErr(t, mailApp(M{"initialConfig": M{"routes": routes(1, 4)}}, nil), `more than 3 actions`)
	parseErr(t, mailApp(M{"initialConfig": M{"routes": routes(1, 0)}}, nil), `non-empty list`)

	c := func(images any) M { return v2(M{"jobs": M{"service": "container", "jobImages": images}}, nil) }
	imgs := func(n int) []any {
		out := []any{}
		for i := 0; i < n; i++ {
			out = append(out, jobIMG(i))
		}
		return out
	}
	parseOK(t, c(imgs(50)))
	parseErr(t, c(imgs(51)), `more than 50 images`)
	parseErr(t, c([]any{}), `1 to 50 images`)
	parseErr(t, c([]any{"ghcr.io/acme/job:latest"}), `pinned by digest`)
	parseErr(t, c([]any{"ghcr.io/acme/*"}), `pinned by digest`)
	parseErr(t, c([]any{"localhost:5000/job@sha256:" + H}), `cannot be run here`)
	parseErr(t, c([]any{"10.0.0.1/job@sha256:" + H}), `cannot be run here`)
	parseErr(t, c([]any{"https://user:pw@ghcr.io/job@sha256:" + H}), `Docker image reference|cannot be run`)
	parseErr(t, c([]any{"ghcr.io/" + strings.Repeat("a", 500) + "@sha256:" + H}), `at most 512 characters`)
	parseErr(t, c([]any{jobIMG(1), jobIMG(1)}), `listed twice`)
	parseErr(t, v2(M{"jobs": M{"service": "container"}}, nil), `no services and no jobImages`)
	parseErr(t, v2(M{"jobs": M{"service": "container", "jobImages": []any{jobIMG(1)}, "config": M{"allowedImages": []any{"*"}}}}, nil), `allowedImages cannot be set`)
}

func TestV2KeepsTheOverallLimits(t *testing.T) {
	many := M{}
	for i := 0; i < 13; i++ {
		many[fmt.Sprintf("b%d", i)] = M{"service": "blob"}
	}
	parseErr(t, v2(many, nil), `more than 12 entries`)
	parseErr(t, v2(M{"mailbox": M{"service": "mailbox"}}, M{"uses": M{"mailbox": M{"service": "mailbox", "level": "read"}}}), `declared in both`)
}

func TestStorageClassOnlyOnSearchAndDatastore(t *testing.T) {
	m, _ := parseOK(t, base(M{"instances": M{"datastore": M{"service": "datastore", "storageClass": "large"}}}))
	if m.Instance("datastore").StorageClass != "large" {
		t.Fatalf("storageClass = %q", m.Instance("datastore").StorageClass)
	}
	parseErr(t, base(M{"instances": M{"b": M{"service": "blob", "storageClass": "large"}}}), `expected standard or large on Search or Datastore`)
	parseErr(t, base(M{"instances": M{"datastore": M{"service": "datastore", "storageClass": "huge"}}}), `expected standard or large`)
}
