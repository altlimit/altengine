// Do the tools actually RUN?
//
// The parity test next door checks names and argument spellings, which is what stops an agent's
// workflow breaking on deploy. It cannot tell whether a tool works: it drives a Handler with a
// bare mux, so every tool that dispatches into a data plane is unexercised by it. That is how
// 26 tools could be missing and the suite stay green.
//
// So this file wires the real data planes and drives the tools through the actual MCP endpoint.
// One test per service group, following the sequence an agent would: create, write, read back,
// then the destructive one behind its confirm.

package mcp

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/altlimit/altengine/cli/internal/admin"
	"github.com/altlimit/altengine/cli/internal/auth"
	"github.com/altlimit/altengine/cli/internal/blob"
	"github.com/altlimit/altengine/cli/internal/channel"
	"github.com/altlimit/altengine/cli/internal/container"
	"github.com/altlimit/altengine/cli/internal/control"
	"github.com/altlimit/altengine/cli/internal/datastore"
	"github.com/altlimit/altengine/cli/internal/identity"
	"github.com/altlimit/altengine/cli/internal/mailbox"
	"github.com/altlimit/altengine/cli/internal/search"
	"github.com/altlimit/altengine/cli/internal/tasks"
)

// newLiveHandler builds an MCP handler over real, wired data planes — the same objects the
// emulator serves, in the same order.
func newLiveHandler(t *testing.T) *Handler {
	t.Helper()
	reg, err := control.New("")
	if err != nil {
		t.Fatal(err)
	}
	a := auth.NewStore(true)
	mux := http.NewServeMux()
	idMgr := identity.NewManager("")
	idSvc := identity.NewService(reg, idMgr, true)
	hub := channel.NewHub()
	dsMgr := datastore.NewManager("")
	srMgr := search.NewManager("")

	datastore.NewHandler(reg, a, dsMgr).WithIdentity(idSvc).Register(mux)
	search.NewHandler(reg, a, srMgr).Register(mux)
	channel.NewHandler(reg, a, hub).WithIdentity(idSvc).Register(mux)
	identity.NewHandler(reg, idSvc).Register(mux)
	blob.NewHandler(reg, a, blob.NewStore("")).Register(mux)
	container.NewHandler(reg, a, container.NewStore(nil), mux).Register(mux)
	mailSvc := mailbox.NewService(reg, mailbox.NewStore(""), mux, hub, mailbox.Options{})
	mailbox.NewHandler(reg, a, mailSvc).Register(mux)
	reg.OnValidateConfig("mailbox", mailbox.ValidateConfig)
	reg.OnDelete("mailbox", mailSvc.Drop)
	taskSvc := tasks.NewService(reg, tasks.NewStore(""), mux, hub)
	tasks.NewHandler(reg, a, taskSvc).Register(mux)
	reg.OnValidateConfig("tasks", tasks.ValidateConfig)
	reg.OnDelete("tasks", taskSvc.Drop)
	// Admin before MCP, as the real server does: some tools reach an /admin route, and admin's
	// console handler is a catch-all on "/" that would otherwise swallow them.
	admin.NewHandler(reg, a, dsMgr, srMgr, hub).WithIdentity(idMgr).Register(mux)

	// The same teardown wiring the real server does, so a delete here drops data here too.
	reg.OnDelete("datastore", dsMgr.DropInstance)
	reg.OnDelete("search", srMgr.DropInstance)
	reg.OnDelete("auth", idMgr.Drop)

	h := NewHandler(reg, mux, true)
	h.Register(mux)
	return h
}

// runTool calls a tool and fails the test if it errored, returning the decoded payload.
func runTool(t *testing.T, h *Handler, name string, args map[string]any) map[string]any {
	t.Helper()
	text, isErr := toolText(t, h, name, args)
	if isErr {
		t.Fatalf("%s failed: %s", name, text)
	}
	var out map[string]any
	if err := json.Unmarshal([]byte(text), &out); err != nil {
		t.Fatalf("%s returned undecodable content: %s", name, text)
	}
	return out
}

func TestBlobToolsRoundTrip(t *testing.T) {
	h := newLiveHandler(t)
	mustCreate(t, h, "blob", "files")

	put := runTool(t, h, "blob_put", map[string]any{
		"instance": "files", "name": "readme.md", "content": "# hello", "public": true,
	})
	rec := put["blob"].(map[string]any)
	if rec["status"] != "ready" {
		t.Fatalf("status = %v, want ready — blob_put must return the finished record", rec["status"])
	}
	// The size is measured by whoever received the bytes, not taken from what we sent.
	if rec["size"].(float64) != float64(len("# hello")) {
		t.Fatalf("size = %v", rec["size"])
	}
	if u, _ := rec["url"].(string); u == "" {
		t.Fatal("a public object must come back with its URL")
	}
	id := rec["id"].(string)

	got := runTool(t, h, "blob_get", map[string]any{"instance": "files", "id": id})
	if got["download_url"] == nil {
		t.Fatal("blob_get must include a download URL")
	}

	listed := runTool(t, h, "blob_list", map[string]any{"instance": "files"})
	if n := len(listed["blobs"].([]any)); n != 1 {
		t.Fatalf("listed %d objects, want 1", n)
	}

	mint := runTool(t, h, "blob_upload_url", map[string]any{
		"instance": "files", "name": "big.bin", "size": 4096,
	})
	hdrs := mint["required_headers"].(map[string]any)
	if hdrs["content-length"] != "4096" {
		t.Fatalf("the size must be bound into the URL, got %v", hdrs)
	}

	// Destructive tools refuse without confirm — that is the guard, not a formality.
	if _, isErr := toolText(t, h, "blob_delete", map[string]any{"instance": "files", "ids": []any{id}}); !isErr {
		t.Fatal("blob_delete must refuse without confirm")
	}
	del := runTool(t, h, "blob_delete", map[string]any{"instance": "files", "ids": []any{id}, "confirm": true})
	if del["deleted"].(float64) != 1 {
		t.Fatalf("deleted = %v, want 1", del["deleted"])
	}
}

func TestContainerToolsRefuseHonestly(t *testing.T) {
	// No Docker in CI, so what is checked is that the tools REACH the service and get its real
	// answer rather than a routing error. A 503 "needs Docker" is the correct response and
	// proves the dispatch works; a 404 would mean the path is wrong.
	h := newLiveHandler(t)
	mustCreate(t, h, "container", "jobs")

	jobs := runTool(t, h, "container_list_jobs", map[string]any{"instance": "jobs"})
	if _, ok := jobs["jobs"]; !ok {
		t.Fatalf("container_list_jobs returned %v", jobs)
	}

	text, isErr := toolText(t, h, "container_run", map[string]any{"instance": "jobs", "image": "alpine:3"})
	if !isErr {
		t.Skip("Docker is available; the refusal path is not exercised here")
	}
	// Either "no allowed images" (the empty-allowlist default) or "needs Docker" is a real
	// answer from the service. "no such endpoint" is not.
	if strings.Contains(text, "no such endpoint") {
		t.Fatalf("container_run did not reach the service: %s", text)
	}

	if _, isErr := toolText(t, h, "container_cancel_job", map[string]any{"instance": "jobs", "job_id": "j1"}); !isErr {
		t.Fatal("container_cancel_job must refuse without confirm")
	}
}

// datastore_aggregate groups by `group_by`, orders by `order`, returns at most `limit` groups,
// and says `truncated` when it cut the list — matching hosted.
func TestDatastoreAggregateLimitOrderTruncated(t *testing.T) {
	h := newLiveHandler(t)
	mustCreate(t, h, "datastore", "aggdb")
	// tag a ×3, b ×2, c ×1: three groups with distinct counts.
	var docs []any
	for i, tag := range []string{"a", "a", "a", "b", "b", "c"} {
		docs = append(docs, map[string]any{"key": fmt.Sprintf("d%d", i), "data": map[string]any{"tag": tag}})
	}
	runTool(t, h, "datastore_put", map[string]any{"instance": "aggdb", "collection": "items", "documents": docs})
	runTool(t, h, "datastore_create_index", map[string]any{
		"instance": "aggdb", "collection": "items", "fields": []any{"tag"},
	})

	agg := func(extra map[string]any) map[string]any {
		args := map[string]any{
			"instance": "aggdb", "collection": "items", "group_by": []any{"tag"},
			"metrics": []any{map[string]any{"fn": "count", "as": "n"}},
		}
		for k, v := range extra {
			args[k] = v
		}
		return runTool(t, h, "datastore_aggregate", args)
	}

	all := agg(nil)
	if groups, _ := all["groups"].([]any); len(groups) != 3 || all["truncated"] != false {
		t.Fatalf("default limit: want 3 groups, not truncated; got %v", all)
	}

	cut := agg(map[string]any{"limit": 2, "order": []any{map[string]any{"field": "n", "dir": "desc"}}})
	groups, _ := cut["groups"].([]any)
	if len(groups) != 2 || cut["truncated"] != true {
		t.Fatalf("limit 2: want 2 groups, truncated; got %v", cut)
	}
	first := groups[0].(map[string]any)
	if first["group"].(map[string]any)["tag"] != "a" || first["metrics"].(map[string]any)["n"].(float64) != 3 {
		t.Fatalf("order n desc: want tag a (3) first, got %v", first)
	}

	exact := agg(map[string]any{"limit": 3})
	if groups, _ := exact["groups"].([]any); len(groups) != 3 || exact["truncated"] != false {
		t.Fatalf("limit equal to the group count must not be truncated; got %v", exact)
	}

	for _, bad := range []any{0, -1, "abc", nil} {
		if text, isErr := toolText(t, h, "datastore_aggregate", map[string]any{
			"instance": "aggdb", "collection": "items",
			"metrics": []any{map[string]any{"fn": "count"}}, "limit": bad,
		}); !isErr || !strings.Contains(text, "limit must be a positive number") {
			t.Fatalf("limit %v: want a refusal, got %q", bad, text)
		}
	}
}

func TestDatastoreAndSearchToolsRoundTrip(t *testing.T) {
	h := newLiveHandler(t)
	mustCreate(t, h, "datastore", "appdb")

	runTool(t, h, "datastore_put", map[string]any{
		"instance": "appdb", "collection": "notes",
		"documents": []any{
			map[string]any{"key": "n1", "data": map[string]any{"title": "one", "done": false}},
			map[string]any{"key": "n2", "data": map[string]any{"title": "two", "done": true}},
		},
	})

	got := runTool(t, h, "datastore_get", map[string]any{
		"instance": "appdb", "collection": "notes", "keys": []any{"n1"},
	})
	docs := got["documents"].([]any)
	if len(docs) != 1 {
		t.Fatalf("datastore_get returned %d documents, want 1", len(docs))
	}

	// Deliberately spelled `op`, the alias — hosted's schema documented `op` while its engine
	// only ever read `fn`, so this exact call returned "unsupported aggregate: undefined" in
	// production until it was fixed. Both spellings must work, and both must count 2.
	for _, key := range []string{"op", "fn"} {
		agg := runTool(t, h, "datastore_aggregate", map[string]any{
			"instance": "appdb", "collection": "notes",
			"metrics": []any{map[string]any{key: "count"}},
		})
		groups, _ := agg["groups"].([]any)
		if len(groups) != 1 {
			t.Fatalf("aggregate with %q returned %v", key, agg)
		}
		metrics := groups[0].(map[string]any)["metrics"].(map[string]any)
		if metrics["m0"].(float64) != 2 {
			t.Fatalf("aggregate with %q counted %v, want 2", key, metrics["m0"])
		}
	}

	if _, isErr := toolText(t, h, "datastore_delete", map[string]any{
		"instance": "appdb", "collection": "notes", "keys": []any{"n1"},
	}); !isErr {
		t.Fatal("datastore_delete must refuse without confirm")
	}
	runTool(t, h, "datastore_delete", map[string]any{
		"instance": "appdb", "collection": "notes", "keys": []any{"n1"}, "confirm": true,
	})
	after := runTool(t, h, "datastore_get", map[string]any{
		"instance": "appdb", "collection": "notes", "keys": []any{"n1"},
	})
	if len(after["documents"].([]any)) != 0 {
		t.Fatal("the document survived a confirmed delete")
	}

	mustCreate(t, h, "search", "idx")
	// The hosted tools report what a call was billed; here it is always zero, but always there.
	wantUsage := func(tool string, out map[string]any) {
		t.Helper()
		u, _ := out["usage"].(map[string]any)
		for _, metric := range []string{"queries", "reads", "rows_written"} {
			if v, ok := u[metric].(float64); !ok || v != 0 {
				t.Fatalf("%s usage = %v, want every metric at 0", tool, out["usage"])
			}
		}
	}
	put := runTool(t, h, "search_put_documents", map[string]any{
		"instance": "idx", "index": "products",
		"documents": []any{map[string]any{"id": "p1", "fields": []any{
			map[string]any{"name": "title", "type": "text", "value": "blue shoes"},
		}}},
	})
	wantUsage("search_put_documents", put)
	wantUsage("search_get_documents", runTool(t, h, "search_get_documents", map[string]any{
		"instance": "idx", "index": "products", "ids": []any{"p1"},
	}))
	// limit 0 reaches the engine as 0 (counts only), not the clamp's floor of 1.
	counts := runTool(t, h, "search_query", map[string]any{
		"instance": "idx", "index": "products", "query": "shoes", "limit": float64(0),
	})
	if res, _ := counts["results"].([]any); len(res) != 0 || counts["total_hits"].(float64) != 1 {
		t.Fatalf("search_query limit 0 = %v, want no results and total_hits 1", counts)
	}
	page := runTool(t, h, "search_query", map[string]any{
		"instance": "idx", "index": "products", "query": "shoes",
	})
	if res, _ := page["results"].([]any); len(res) != 1 {
		t.Fatalf("search_query without a limit = %v, want the match", page)
	}
	wantUsage("search_query", page)
	dsStats := runTool(t, h, "datastore_get_stats", map[string]any{"instance": "appdb"})
	if dsStats["document_count"].(float64) != 1 || dsStats["size_bytes"].(float64) <= 0 {
		t.Fatalf("datastore_get_stats = %v, want 1 document and a size", dsStats)
	}
	srStats := runTool(t, h, "search_get_stats", map[string]any{"instance": "idx", "index": "products"})
	if srStats["document_count"].(float64) != 1 || srStats["size_bytes"].(float64) <= 0 {
		t.Fatalf("search_get_stats = %v, want 1 document and a size", srStats)
	}
	for tool, instance := range map[string]string{"datastore_get_usage": "appdb", "search_get_usage": "idx"} {
		out := runTool(t, h, tool, map[string]any{"instance": instance, "period": "2026-12"})
		if out["period"] != "2026-12" || out["recorded_from"] != nil || len(out["usage"].([]any)) != 0 {
			t.Fatalf("%s = %v, want an empty 2026-12", tool, out)
		}
	}
	if _, isErr := toolText(t, h, "search_delete_documents", map[string]any{
		"instance": "idx", "index": "products", "ids": []any{"p1"},
	}); !isErr {
		t.Fatal("search_delete_documents must refuse without confirm")
	}
	wantUsage("search_delete_documents", runTool(t, h, "search_delete_documents", map[string]any{
		"instance": "idx", "index": "products", "ids": []any{"p1"}, "confirm": true,
	}))
}

func TestChannelTools(t *testing.T) {
	h := newLiveHandler(t)
	mustCreate(t, h, "channel", "live")

	// Publishing to a channel nobody is listening on is legal and delivers to nobody. That is
	// worth pinning: an agent seeing 0 recipients should not read it as a failure.
	runTool(t, h, "channel_publish", map[string]any{
		"instance": "live", "channel": "room:1", "data": map[string]any{"hello": "world"},
	})

	rooms := runTool(t, h, "channel_list_rooms", map[string]any{"instance": "live"})
	// Nothing is subscribed, so there are no live rooms — an empty list, not an error.
	if n := len(rooms["rooms"].([]any)); n != 0 {
		t.Fatalf("expected no live rooms with nothing subscribed, got %d", n)
	}
}

func TestAuthTools(t *testing.T) {
	h := newLiveHandler(t)
	mustCreate(t, h, "auth", "users")

	created := runTool(t, h, "auth_create_user", map[string]any{
		"instance": "users",
		"fields":   map[string]any{"email": "ada@example.com"},
		"password": "correct horse battery staple",
	})
	uid, _ := created["uid"].(string)
	if uid == "" || created["instance"] != "users" || created["identifier"] != "ada@example.com" {
		t.Fatalf("auth_create_user returned %v", created)
	}

	listed := runTool(t, h, "auth_list_users", map[string]any{"instance": "users"})
	if n := len(listed["users"].([]any)); n != 1 {
		t.Fatalf("listed %d users, want 1", n)
	}

	runTool(t, h, "auth_set_user_claims", map[string]any{
		"instance": "users", "uid": uid, "claims": map[string]any{"role": "admin"},
	})

	// Disabling is reversible and is the action to prefer over deletion.
	dis := runTool(t, h, "auth_disable_user", map[string]any{"instance": "users", "uid": uid})
	if dis["disabled"] != true {
		t.Fatalf("auth_disable_user returned %v", dis)
	}
	back := runTool(t, h, "auth_disable_user", map[string]any{"instance": "users", "uid": uid, "disabled": false})
	if back["disabled"] != false {
		t.Fatalf("re-enabling failed: %v", back)
	}

	// Rules: read, then write the whole object back. The description says as much, because a
	// partial write silently drops every rule not repeated.
	rules := runTool(t, h, "auth_get_rules", map[string]any{"instance": "users"})
	if rules["access"] == nil {
		t.Fatal("auth_get_rules must always return an access object, even when empty")
	}
	set := runTool(t, h, "auth_set_rules", map[string]any{
		"instance": "users",
		"access": map[string]any{
			"datastore": map[string]any{"notes": map[string]any{"read": map[string]any{"match": "true"}}},
		},
	})
	if set["access"] == nil {
		t.Fatalf("auth_set_rules returned %v", set)
	}
	again := runTool(t, h, "auth_get_rules", map[string]any{"instance": "users"})
	if again["access"].(map[string]any)["datastore"] == nil {
		t.Fatal("the rules did not survive a write followed by a read")
	}

	if _, isErr := toolText(t, h, "auth_delete_user", map[string]any{"instance": "users", "uid": uid}); !isErr {
		t.Fatal("auth_delete_user must refuse without confirm")
	}
	runTool(t, h, "auth_delete_user", map[string]any{"instance": "users", "uid": uid, "confirm": true})
}

// mustCreate makes an instance through the tool an agent would use, so instance creation is
// itself covered for every service.
func mustCreate(t *testing.T, h *Handler, service, name string) {
	t.Helper()
	runTool(t, h, "create_instance", map[string]any{"service": service, "name": name})
}

// auth_create_user is the console's create, not a signup, as hosted: it works with public
// signup off, sends nothing, issues no session, and does not mark the account verify-pending.
// So under the email-verification gate its password sign-in is refused until the address is
// verified, and turning the gate off and on again grandfathers it like any account that
// predates the gate — which a gated signup never is.
func TestAuthCreateUserUnderVerifyGate(t *testing.T) {
	h := newLiveHandler(t)
	mustCreate(t, h, "auth", "gated")
	in := h.reg.Get("auth", "gated")
	setGate := func(on bool) {
		t.Helper()
		if err := h.reg.SaveConfig(in, map[string]any{"settings": map[string]any{"requireEmailVerification": on, "allowSignup": false}}); err != nil {
			t.Fatal(err)
		}
	}
	setGate(true)

	created := runTool(t, h, "auth_create_user", map[string]any{
		"instance": "gated",
		"fields":   map[string]any{"email": "ada@example.com"},
		"password": "correct horse battery staple",
	})
	if len(created) != 5 || created["uid"] == "" || created["identifier"] != "ada@example.com" {
		t.Fatalf("auth_create_user returned %v; want only instance, uid, identifier, profile, claims", created)
	}

	signin := func() error {
		_, err := h.serveInternal(httptest.NewRequest("POST", "/", nil), http.MethodPost, "/v1/auth/gated/signin",
			map[string]any{"identifier": "ada@example.com", "password": "correct horse battery staple"})
		return err
	}
	if err := signin(); err == nil || !strings.Contains(err.Error(), "EMAIL_UNVERIFIED") {
		t.Fatalf("sign-in under the gate = %v, want EMAIL_UNVERIFIED", err)
	}
	setGate(false)
	setGate(true)
	if err := signin(); err != nil {
		t.Fatalf("an admin-created account was not grandfathered when the gate came back on: %v", err)
	}

	if text, isErr := toolText(t, h, "auth_create_user", map[string]any{
		"instance": "gated", "fields": map[string]any{"email": "bob@example.com"}, "password": "short",
	}); !isErr || !strings.Contains(text, "at least 8") {
		t.Fatalf("a short password = %s", text)
	}
}

// With password sign-in off, auth_create_user takes no password, and the account signs in by
// emailed code — as hosted.
func TestAuthCreateUserWithoutPassword(t *testing.T) {
	h := newLiveHandler(t)
	mustCreate(t, h, "auth", "nopw")
	in := h.reg.Get("auth", "nopw")
	if err := h.reg.SaveConfig(in, map[string]any{"settings": map[string]any{"passwordEnabled": false, "passwordlessEnabled": true}}); err != nil {
		t.Fatal(err)
	}
	created := runTool(t, h, "auth_create_user", map[string]any{"instance": "nopw", "fields": map[string]any{"email": "ada@example.com"}})
	if created["identifier"] != "ada@example.com" {
		t.Fatalf("auth_create_user without a password returned %v", created)
	}
	start, err := h.serveInternal(httptest.NewRequest("POST", "/", nil), http.MethodPost, "/v1/auth/nopw/passwordless/start",
		map[string]any{"identifier": "ada@example.com"})
	if err != nil {
		t.Fatal(err)
	}
	code, _ := start["dev_code"].(string)
	if _, err := h.serveInternal(httptest.NewRequest("POST", "/", nil), http.MethodPost, "/v1/auth/nopw/passwordless/verify",
		map[string]any{"identifier": "ada@example.com", "code": code}); err != nil {
		t.Fatalf("the account could not sign in by code: %v", err)
	}
}

// Auth and blob take their region at creation and never after; every other service sets it
// through config, so create_instance refuses one for them.
func TestCreateInstanceRegion(t *testing.T) {
	h := newLiveHandler(t)

	out := runTool(t, h, "create_instance", map[string]any{"service": "blob", "name": "files", "region": "weur"})
	if out["region"] != "weur" {
		t.Fatalf("create = %v", out)
	}
	cfg := runTool(t, h, "get_instance_config", map[string]any{"service": "blob", "instance": "files"})["config"].(map[string]any)
	if cfg["region"] != "weur" {
		t.Fatalf("config = %v", cfg)
	}
	if text, isErr := toolText(t, h, "patch_instance_config", map[string]any{
		"service": "blob", "instance": "files", "changes": map[string]any{"region": "enam"},
	}); !isErr || !strings.Contains(text, "cannot be changed") {
		t.Fatalf("a region patch was not refused: %s", text)
	}
	// Any other change keeps the region and saves.
	runTool(t, h, "patch_instance_config", map[string]any{"service": "blob", "instance": "files", "changes": map[string]any{"defaultPublic": true}})

	if out := runTool(t, h, "create_instance", map[string]any{"service": "auth", "name": "users", "region": "apac"}); out["region"] != "apac" {
		t.Fatalf("auth create = %v", out)
	}
	if out := runTool(t, h, "create_instance", map[string]any{"service": "auth", "name": "people"}); out["region"] != "auto" {
		t.Fatalf("auth create without a region = %v", out)
	}
	// From auto to a region is a change too.
	if _, isErr := toolText(t, h, "patch_instance_config", map[string]any{
		"service": "auth", "instance": "people", "changes": map[string]any{"region": "weur"},
	}); !isErr {
		t.Fatal("an auto auth instance was moved to a region")
	}

	// Container takes its region at creation too, and keeps it.
	if out := runTool(t, h, "create_instance", map[string]any{"service": "container", "name": "jobs", "region": "weur"}); out["region"] != "weur" {
		t.Fatalf("container create = %v", out)
	}
	if text, isErr := toolText(t, h, "patch_instance_config", map[string]any{
		"service": "container", "instance": "jobs", "changes": map[string]any{"region": "enam"},
	}); !isErr || !strings.Contains(text, "cannot be changed") {
		t.Fatalf("a container region patch was not refused: %s", text)
	}
	runTool(t, h, "patch_instance_config", map[string]any{"service": "container", "instance": "jobs", "changes": map[string]any{"maxConcurrent": 2}})
	if _, isErr := toolText(t, h, "create_instance", map[string]any{"service": "container", "name": "bad", "region": "mars"}); !isErr {
		t.Fatal("an unknown container region was accepted")
	}

	if text, isErr := toolText(t, h, "create_instance", map[string]any{"service": "datastore", "name": "db", "region": "weur"}); !isErr || !strings.Contains(text, "patch_instance_config") {
		t.Fatalf("a datastore region at create was accepted: %s", text)
	}
	if _, isErr := toolText(t, h, "create_instance", map[string]any{"service": "blob", "name": "bad", "region": "mars"}); !isErr {
		t.Fatal("an unknown region was accepted")
	}
	// Datastore still takes its region through config.
	runTool(t, h, "create_instance", map[string]any{"service": "datastore", "name": "db"})
	runTool(t, h, "patch_instance_config", map[string]any{"service": "datastore", "instance": "db", "changes": map[string]any{"region": "weur"}})
}

// storageClass and slug are refused where hosted refuses them. A valid storageClass creates the
// instance (locally there is one kind of storage); a mailbox slug must be the instance's name,
// because locally that is its address, and a different one is refused rather than ignored.
func TestCreateInstanceStorageClassAndSlug(t *testing.T) {
	h := newLiveHandler(t)

	if out := runTool(t, h, "create_instance", map[string]any{"service": "datastore", "name": "big", "storageClass": "large"}); out["name"] != "big" {
		t.Fatalf("datastore large = %v", out)
	}
	runTool(t, h, "create_instance", map[string]any{"service": "search", "name": "docs", "storageClass": "standard"})
	for _, c := range []struct {
		args map[string]any
		want string
	}{
		{map[string]any{"service": "datastore", "name": "huge", "storageClass": "huge"}, "'standard' or 'large'"},
		{map[string]any{"service": "blob", "name": "files", "storageClass": "large"}, "only supported for Search and Datastore"},
		{map[string]any{"service": "auth", "name": "users", "slug": "users"}, "only be chosen at creation for a mailbox"},
		{map[string]any{"service": "mailbox", "name": "inbox", "slug": "-x"}, "3–32 characters"},
		{map[string]any{"service": "mailbox", "name": "inbox", "slug": "support"}, "name the instance 'support'"},
	} {
		text, isErr := toolText(t, h, "create_instance", c.args)
		if !isErr || !strings.Contains(text, c.want) {
			t.Errorf("%v -> %q (isErr %v), want an error naming %q", c.args, text, isErr, c.want)
		}
	}
	// Nothing was created by a refused call.
	if text, isErr := toolText(t, h, "get_instance_config", map[string]any{"service": "mailbox", "instance": "inbox"}); !isErr {
		t.Fatalf("a refused create left an instance behind: %s", text)
	}

	out := runTool(t, h, "create_instance", map[string]any{"service": "mailbox", "name": "support", "slug": "Support"})
	if out["slug"] != "support" {
		t.Fatalf("mailbox create = %v, want slug 'support'", out)
	}
	if out := runTool(t, h, "create_instance", map[string]any{"service": "mailbox", "name": "orders"}); out["slug"] != "orders" {
		t.Fatalf("mailbox create without a slug = %v", out)
	}
}

// The six tools that closed the see-but-cannot-reach gaps. Registered is not the same as
// working: the parity test only checks NAMES, and a tool whose path or body is wrong passes it
// while failing every real call. So each one is actually executed against a live data plane.
func TestSurfaceToolsExecute(t *testing.T) {
	h := newLiveHandler(t)

	t.Run("datastore indexes: list, create, list again", func(t *testing.T) {
		mustCreate(t, h, "datastore", "idxdb")
		runTool(t, h, "datastore_put", map[string]any{
			"instance": "idxdb", "collection": "tasks",
			"documents": []any{map[string]any{"key": "t1", "data": map[string]any{"owner": "amy", "due": 3}}},
		})

		before := runTool(t, h, "datastore_list_indexes", map[string]any{
			"instance": "idxdb", "collection": "tasks",
		})
		start := len(indexList(before))

		// Equality field first, range/sort field second — the order the description insists on.
		runTool(t, h, "datastore_create_index", map[string]any{
			"instance": "idxdb", "collection": "tasks", "fields": []any{"owner", "due"},
		})

		after := runTool(t, h, "datastore_list_indexes", map[string]any{
			"instance": "idxdb", "collection": "tasks",
		})
		if len(indexList(after)) != start+1 {
			t.Fatalf("index count went %d -> %d, want +1 (%v)", start, len(indexList(after)), after)
		}
	})

	t.Run("search schema and get-by-id", func(t *testing.T) {
		mustCreate(t, h, "search", "cat")
		runTool(t, h, "search_put_documents", map[string]any{
			"instance": "cat", "index": "items",
			"documents": []any{map[string]any{"id": "i1", "fields": []any{
				map[string]any{"name": "title", "type": "text", "value": "red hat"},
				map[string]any{"name": "price", "type": "number", "value": 12},
			}}},
		})

		// The schema is the thing an agent needs before it can write a query at all: `price`
		// takes range operators only because it was indexed as a number.
		schema := runTool(t, h, "search_get_schema", map[string]any{"instance": "cat", "index": "items"})
		// `fields` is name -> list of types, matching hosted's SchemaResult: one field name can
		// legitimately carry more than one type across documents, which is why it is a list.
		fields, _ := schema["fields"].(map[string]any)
		if !hasFieldType(fields, "title", "text") || !hasFieldType(fields, "price", "number") {
			t.Fatalf("schema did not report both field types: %v", schema)
		}

		got := runTool(t, h, "search_get_documents", map[string]any{
			"instance": "cat", "index": "items", "ids": []any{"i1"},
		})
		if len(got["documents"].([]any)) != 1 {
			t.Fatalf("search_get_documents returned %v", got)
		}
		// A miss is an absence, not an error — the description promises exactly this.
		miss := runTool(t, h, "search_get_documents", map[string]any{
			"instance": "cat", "index": "items", "ids": []any{"nope"},
		})
		if len(miss["documents"].([]any)) != 0 {
			t.Fatalf("an unknown id should return no documents, got %v", miss)
		}
	})

	t.Run("channel presence reports whether it is enabled", func(t *testing.T) {
		mustCreate(t, h, "channel", "pres")
		// Presence is off by default, and the tool must SAY so rather than return an empty
		// roster — "nobody here" and "we never tracked" are different answers.
		txt, isErr := toolText(t, h, "channel_presence", map[string]any{
			"instance": "pres", "channel": "room:1",
		})
		if !isErr {
			t.Fatalf("presence disabled should be reported as an error, got %s", txt)
		}
		if !strings.Contains(txt, "presence") {
			t.Fatalf("the refusal should name presence, got %s", txt)
		}
	})

	t.Run("container sizes lists what run will accept", func(t *testing.T) {
		mustCreate(t, h, "container", "jobs")
		got := runTool(t, h, "container_sizes", map[string]any{"instance": "jobs"})
		sizes, _ := got["sizes"].([]any)
		if len(sizes) == 0 {
			t.Fatalf("container_sizes returned no sizes: %v", got)
		}
		// The point of the tool: container_run's `size` argument must be one of these.
		names := map[string]bool{}
		for _, s := range sizes {
			if m, ok := s.(map[string]any); ok {
				names[fmt.Sprint(m["name"])] = true
			}
		}
		if !names["small"] {
			t.Fatalf("expected a 'small' size among %v", names)
		}
	})
}

// indexList lifts the index array out however the route spells it, so the test asserts on the
// COUNT changing rather than on a shape it would then be pinning by accident.
func indexList(res map[string]any) []any {
	for _, k := range []string{"indexes", "index", "items"} {
		if v, ok := res[k].([]any); ok {
			return v
		}
	}
	return nil
}

func hasFieldType(fields map[string]any, name, typ string) bool {
	types, ok := fields[name].([]any)
	if !ok {
		return false
	}
	for _, v := range types {
		if fmt.Sprint(v) == typ {
			return true
		}
	}
	return false
}

// An agent that can create an instance but cannot remove one leaves every experiment it ever ran
// standing — locally that is disk, hosted it is a bill. Deleting works in both places, so a
// clean-up sequence worked out here runs unchanged against the hosted service.
func TestDeleteInstanceRemovesItAndItsData(t *testing.T) {
	h := newLiveHandler(t)
	mustCreate(t, h, "datastore", "scratch")
	runTool(t, h, "datastore_put", map[string]any{
		"instance": "scratch", "collection": "notes",
		"documents": []any{map[string]any{"key": "n1", "data": map[string]any{"body": "hello"}}},
	})

	out := runTool(t, h, "delete_instance", map[string]any{"service": "datastore", "instance": "scratch", "confirm": true})
	if out["deleted"] != true {
		t.Fatalf("delete_instance did not report a delete: %v", out)
	}

	listed := runTool(t, h, "list_instances", map[string]any{"service": "datastore"})
	if rows, _ := listed["datastore"].([]any); len(rows) != 0 {
		t.Errorf("the instance is still listed after being deleted: %v", rows)
	}
	// And it is unreachable by name, rather than answering from a store that outlived it.
	if _, isErr := toolText(t, h, "datastore_get", map[string]any{
		"instance": "scratch", "collection": "notes", "keys": []any{"n1"},
	}); !isErr {
		t.Error("a deleted instance still answered a data-plane call")
	}
}

// datastore_list_collections returns a page and a cursor for the next one.
func TestListCollectionsPages(t *testing.T) {
	h := newLiveHandler(t)
	mustCreate(t, h, "datastore", "appdb")
	for i := 0; i < 201; i++ {
		runTool(t, h, "datastore_put", map[string]any{
			"instance": "appdb", "collection": fmt.Sprintf("c%03d", i),
			"documents": []any{map[string]any{"key": "k", "data": map[string]any{"x": 1}}},
		})
	}
	first := runTool(t, h, "datastore_list_collections", map[string]any{"instance": "appdb"})
	if n := len(first["collections"].([]any)); n != 200 || first["cursor"] != "c199" {
		t.Fatalf("first page: %d collections, cursor %v", n, first["cursor"])
	}
	next := runTool(t, h, "datastore_list_collections", map[string]any{"instance": "appdb", "cursor": first["cursor"]})
	if cols := next["collections"].([]any); len(cols) != 1 || cols[0] != "c200" || next["cursor"] != nil {
		t.Fatalf("second page: %v", next)
	}
}
