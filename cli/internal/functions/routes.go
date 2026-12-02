// The functions HTTP surface: the deploy API (identical to hosted) and invocation.
//
// INVOCATION ADDRESSING DIFFERS, and it is the one place it has to.
//
// Hosted, a function is served from its instance's own subdomain —
// `{slug}.altengine.app/{function}/...` — because that is what gives every tenant an
// isolated origin (cookies, CORS, storage). Locally there is no wildcard DNS and no
// certificate, so the emulator serves the same handler under a PATH prefix:
//
//     http://127.0.0.1:9191/fn/{instance}/{function}/...
//
// A stored version has its own address the same way: hosted `{slug}--v{n}-fn`, locally
//
//     http://127.0.0.1:9191/fn/{instance}--v{n}/{function}/...
//
// A function therefore sees a different origin and a different pathname prefix locally.
// Read the path from the request as your router does hosted and it makes no difference;
// hard-code `/{function}/...` offsets and it will.

package functions

import (
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"strconv"
	"strings"

	"github.com/altlimit/altengine/cli/internal/auth"
	"github.com/altlimit/altengine/cli/internal/common"
	"github.com/altlimit/altengine/cli/internal/control"
)

// Handler serves both surfaces.
type Handler struct {
	reg    *control.Registry
	auth   *auth.Store
	store  *Store
	cache  *compileCache
	binder *bindings
	sched  *schedState
}

// NewHandler builds the functions handler. `mux` is the emulator's own router: stub calls
// are dispatched into it in-process, so `env.datastore` behaves exactly as the REST API
// does rather than as a second implementation of it.
func NewHandler(reg *control.Registry, a *auth.Store, store *Store, mux http.Handler) *Handler {
	h := &Handler{
		reg:    reg,
		auth:   a,
		store:  store,
		cache:  newCompileCache(),
		binder: &bindings{mux: mux, token: "emulator-internal"},
		sched:  newSchedState(),
	}
	// Retention is part of the instance config, written by the console and by MCP's
	// patch_instance_config. A bad value is refused at the write; lowering it prunes now.
	reg.OnValidateConfig("functions", ValidateConfig)
	// The default must name a function this instance has deployed, as hosted.
	reg.OnValidateInstanceConfig("functions", func(in *control.Instance, next, _ map[string]any) error {
		if name := DefaultFunction(next); name != "" && h.store.Config(in.ID).Find(name) == nil {
			return common.BadRequest(fmt.Sprintf("config.defaultFunction '%s' is not a deployed function", name))
		}
		return nil
	})
	reg.OnConfigSaved("functions", func(in *control.Instance, before map[string]any) {
		keep := KeepVersions(reg.ConfigSnapshot(in))
		if keep < KeepVersions(before) && h.store.Prune(in.ID, keep) > 0 {
			h.cache.drop(in.ID + ":")
		}
	})
	return h
}

// versionURL is the address that runs one stored version: `/fn/{instance}--v{n}/{fn}`, the local
// form of `{slug}--v{n}-fn.<suffix>/{fn}`.
func versionURL(instance, fn string, version int) string {
	return fmt.Sprintf("/fn/%s--v%d/%s", instance, version, fn)
}

// WithHost tells the bindings where this emulator answers, so a URL minted inside a
// function call (a blob upload or download, a channel subscribe) points somewhere the
// caller can actually reach. See bindings.stampHost.
func (h *Handler) WithHost(addr string) *Handler {
	h.binder.host = addr
	return h
}

// Register mounts both the deploy API and the invocation prefix.
func (h *Handler) Register(mux *http.ServeMux) {
	p := "/v1/functions/{instance}"
	mux.HandleFunc("GET "+p, common.Wrap(h.list))
	mux.HandleFunc("POST "+p+"/deploy", common.Wrap(h.deploy))
	mux.HandleFunc("GET "+p+"/{fn}/versions", common.Wrap(h.versions))
	mux.HandleFunc("POST "+p+"/{fn}/activate", common.Wrap(h.activate))
	mux.HandleFunc("GET "+p+"/{fn}/versions/{version}/code", common.Wrap(h.code))
	mux.HandleFunc("DELETE "+p+"/{fn}/versions/{version}", common.Wrap(h.deleteVersion))
	mux.HandleFunc("DELETE "+p+"/{fn}", common.Wrap(h.deleteFunction))
	mux.HandleFunc("PUT "+p+"/secrets", common.Wrap(h.setSecrets))
	mux.HandleFunc("GET "+p+"/secrets", common.Wrap(h.listSecrets))
	mux.HandleFunc("PUT "+p+"/settings", common.Wrap(h.setSettings))
	mux.HandleFunc("GET "+p+"/settings", common.Wrap(h.getSettings))

	// Invocation. The trailing slash makes this a subtree so everything under the
	// function name reaches the handler, which is what a function's own router needs.
	mux.HandleFunc("/fn/{instance}/{fn}/", common.Wrap(h.invoke))
	mux.HandleFunc("/fn/{instance}/{fn}", common.Wrap(h.invoke))
	// The instance root, which only a default function answers.
	mux.HandleFunc("/fn/{instance}/{$}", common.Wrap(h.invoke))
	mux.HandleFunc("/fn/{instance}", common.Wrap(h.invoke))
}

// resolve authenticates and finds the addressed instance.
func (h *Handler) resolve(r *http.Request, need auth.Level) (*control.Instance, error) {
	id, err := h.auth.Resolve(r)
	if err != nil {
		return nil, err
	}
	name := r.PathValue("instance")
	if err := auth.Require(id, "functions", name, need); err != nil {
		return nil, err
	}
	// GetOrCreate matches how the other emulator services treat a first reference: naming
	// an instance brings it into being, so local development needs no provisioning step.
	return h.reg.GetOrCreate("functions", name), nil
}

func (h *Handler) list(w http.ResponseWriter, r *http.Request) error {
	in, err := h.resolve(r, auth.Read)
	if err != nil {
		return err
	}
	cfg := h.store.Config(in.ID)
	out := []map[string]any{}
	for _, f := range cfg.Functions {
		// `schedules` was missing from this listing, though the hosted one carries it. So
		// anything reading it — the CLI, the console, an agent over MCP — could deploy a
		// schedule and then have no way to confirm it had stuck. Always a list and never
		// omitted, so "no schedule" reads as none rather than as a server that does not
		// report them.
		schedules := f.Schedules
		if schedules == nil {
			schedules = []string{}
		}
		out = append(out, map[string]any{
			"name":           f.Name,
			"active_version": f.ActiveVersion,
			"grants":         f.Grants,
			"schedules":      schedules,
			"cpu_ms":         f.CPUMs,
			"sub_requests":   f.SubRequests,
			"url":            fmt.Sprintf("/fn/%s/%s", in.Name, f.Name),
		})
	}
	var defaultFn any // null when unset, as hosted
	if name := DefaultFunction(h.reg.ConfigSnapshot(in)); name != "" {
		defaultFn = name
	}
	common.WriteJSON(w, 200, map[string]any{"instance": in.Name, "host": nil, "default_function": defaultFn, "functions": out})
	return nil
}

func (h *Handler) deploy(w http.ResponseWriter, r *http.Request) error {
	// `full`, not `write`: a deploy replaces the code that runs with the instance's
	// granted capabilities, so it is strictly more powerful than writing data through
	// them. Same rule as hosted.
	in, err := h.resolve(r, auth.Full)
	if err != nil {
		return err
	}
	var req DeployRequest
	if err := common.ReadJSON(r, &req); err != nil {
		return err
	}
	res, err := h.store.Deploy(in.ID, req, KeepVersions(h.reg.ConfigSnapshot(in)))
	if err != nil {
		return err
	}
	// A redeploy under a reused version number must not keep serving the old program.
	h.cache.drop(in.ID + ":" + req.Name + ":")
	log.Printf("functions: deployed %s/%s v%v", in.Name, req.Name, res["version"])
	common.WriteJSON(w, 201, res)
	return nil
}

func (h *Handler) versions(w http.ResponseWriter, r *http.Request) error {
	in, err := h.resolve(r, auth.Read)
	if err != nil {
		return err
	}
	name := r.PathValue("fn")
	cfg := h.store.Config(in.ID)
	active := 0
	if f := cfg.Find(name); f != nil {
		active = f.ActiveVersion
	}
	type versionOut struct {
		Version
		URL string `json:"url"`
	}
	versions := []versionOut{}
	for _, v := range h.store.Versions(in.ID, name) {
		versions = append(versions, versionOut{Version: v, URL: versionURL(in.Name, name, v.Version)})
	}
	common.WriteJSON(w, 200, map[string]any{"versions": versions, "active_version": active})
	return nil
}

func (h *Handler) activate(w http.ResponseWriter, r *http.Request) error {
	in, err := h.resolve(r, auth.Full)
	if err != nil {
		return err
	}
	var body struct {
		Version int `json:"version"`
	}
	if err := common.ReadJSON(r, &body); err != nil {
		return err
	}
	name := r.PathValue("fn")
	previous, err := h.store.Activate(in.ID, name, body.Version)
	if err != nil {
		return err
	}
	h.cache.drop(in.ID + ":" + name + ":")
	common.WriteJSON(w, 200, map[string]any{"name": name, "active_version": body.Version, "previous_version": previous})
	return nil
}

func (h *Handler) deleteVersion(w http.ResponseWriter, r *http.Request) error {
	in, err := h.resolve(r, auth.Full)
	if err != nil {
		return err
	}
	v, err := strconv.Atoi(r.PathValue("version"))
	if err != nil || v < 1 {
		return common.BadRequest("version must be a positive integer")
	}
	name := r.PathValue("fn")
	if err := h.store.DeleteVersion(in.ID, name, v); err != nil {
		return err
	}
	common.WriteJSON(w, 200, map[string]any{"name": name, "version": v, "deleted": true})
	return nil
}

func (h *Handler) deleteFunction(w http.ResponseWriter, r *http.Request) error {
	in, err := h.resolve(r, auth.Full)
	if err != nil {
		return err
	}
	name := r.PathValue("fn")
	removed, err := h.store.DeleteFunction(in.ID, name)
	if err != nil {
		return err
	}
	h.cache.drop(in.ID + ":" + name + ":")
	// A default naming a deleted function would come back to life on the next deploy of that name.
	if DefaultFunction(h.reg.ConfigSnapshot(in)) == name {
		if err := h.reg.SaveConfig(in, map[string]any{"defaultFunction": nil}); err != nil {
			return err
		}
	}
	common.WriteJSON(w, 200, map[string]any{"name": name, "deleted": true, "versions_removed": removed})
	return nil
}

func (h *Handler) code(w http.ResponseWriter, r *http.Request) error {
	in, err := h.resolve(r, auth.Read)
	if err != nil {
		return err
	}
	v, err := strconv.Atoi(r.PathValue("version"))
	if err != nil {
		return common.BadRequest("version must be a number")
	}
	src, ok := h.store.Code(in.ID, r.PathValue("fn"), v)
	if !ok {
		return common.NotFound("no code for that version")
	}
	common.WriteJSON(w, 200, map[string]any{"code": src})
	return nil
}

func (h *Handler) listSecrets(w http.ResponseWriter, r *http.Request) error {
	in, err := h.resolve(r, auth.Full)
	if err != nil {
		return err
	}
	// Names and exposure, never values — the same contract as hosted, where a value
	// cannot be read back once written.
	common.WriteJSON(w, 200, map[string]any{"secrets": h.store.Config(in.ID).SecretNames()})
	return nil
}

func (h *Handler) setSecrets(w http.ResponseWriter, r *http.Request) error {
	in, err := h.resolve(r, auth.Full)
	if err != nil {
		return err
	}
	var body struct {
		Secrets map[string]json.RawMessage `json:"secrets"`
	}
	if err := common.ReadJSON(r, &body); err != nil {
		return err
	}
	if _, err := h.store.SetSecrets(in.ID, body.Secrets); err != nil {
		return err
	}
	common.WriteJSON(w, 200, map[string]any{"secrets": h.store.Config(in.ID).SecretNames()})
	return nil
}

// getSettings reads the outbound allowlist and CORS origins — what a caller that merges into them
// (a manifest deploy adding its site's origin to corsOrigins) needs before its PUT replaces both.
func (h *Handler) getSettings(w http.ResponseWriter, r *http.Request) error {
	in, err := h.resolve(r, auth.Read)
	if err != nil {
		return err
	}
	cfg := h.store.Config(in.ID)
	common.WriteJSON(w, 200, map[string]any{"allowedHosts": cfg.AllowedHosts, "corsOrigins": cfg.CORSOrigins})
	return nil
}

func (h *Handler) setSettings(w http.ResponseWriter, r *http.Request) error {
	in, err := h.resolve(r, auth.Full)
	if err != nil {
		return err
	}
	var body struct {
		AllowedHosts []string `json:"allowedHosts"`
		CORSOrigins  []string `json:"corsOrigins"`
	}
	if err := common.ReadJSON(r, &body); err != nil {
		return err
	}
	if err := h.store.SetSettings(in.ID, body.AllowedHosts, body.CORSOrigins); err != nil {
		return err
	}
	cfg := h.store.Config(in.ID)
	common.WriteJSON(w, 200, map[string]any{"allowedHosts": cfg.AllowedHosts, "corsOrigins": cfg.CORSOrigins})
	return nil
}

// invoke runs a deployed function. NO AUTH: a function URL is public hosted, which is the
// entire point of the service, so requiring a key here would hide the fact that anything
// a function does not check itself is reachable by anyone.
func (h *Handler) invoke(w http.ResponseWriter, r *http.Request) error {
	instName := r.PathValue("instance")
	fnName := r.PathValue("fn")
	// `/fn/{instance}--v{n}/...` runs stored version n — the local form of a `{slug}--v{n}-fn` host.
	in, version := h.reg.ResolveAddressed("functions", instName)
	if in == nil {
		return common.NotFound(fmt.Sprintf("no functions instance '%s'", instName))
	}
	cfg := h.store.Config(in.ID)
	// The first segment names the function; anything else goes to the default function, for
	// public HTTP only (see Config.Route).
	trigger := common.Trigger(r)
	fn := cfg.Route(fnName, DefaultFunction(h.reg.ConfigSnapshot(in)), trigger == "http")
	if fn == nil {
		if fnName == "" {
			return common.NotFound("no function in path (expected /<function>)")
		}
		return common.NotFound(fmt.Sprintf("function '%s' not found", fnName))
	}
	fnName = fn.Name
	var src string
	if version != 0 && version != fn.ActiveVersion {
		// A stored version other than the live one. Only the code is the old one: it runs with the
		// function's CURRENT grants, limits and secrets. A pruned or deleted version is gone.
		stored, ok := h.store.Code(in.ID, fnName, version)
		if !ok {
			return common.NotFound(fmt.Sprintf("function '%s' has no version %d", fnName, version))
		}
		src = stored
		pinned := *fn
		pinned.ActiveVersion = version
		fn = &pinned
	} else {
		stored, ok := h.store.Code(in.ID, fnName, fn.ActiveVersion)
		if !ok {
			return common.NewError(500, fmt.Sprintf("function '%s' has no deployed code for version %d", fnName, fn.ActiveVersion), "INTERNAL")
		}
		src = stored
	}

	origin := r.Header.Get("Origin")
	// Preflight is answered without running the function: an OPTIONS should not cost an
	// invocation, and user code has nothing useful to say about it.
	if r.Method == http.MethodOptions {
		if allow := allowOrigin(cfg.CORSOrigins, origin); allow != "" {
			writeCORS(w, allow, r.Header.Get("Access-Control-Request-Headers"))
			w.WriteHeader(http.StatusNoContent)
			return nil
		}
		w.WriteHeader(http.StatusNoContent)
		return nil
	}

	// A function answers a request: no WebSocket, as hosted. Live updates are what channels are for.
	if strings.EqualFold(r.Header.Get("Upgrade"), "websocket") {
		return common.NewError(http.StatusBadRequest,
			"functions do not take WebSocket connections: use a channel for live updates", "UNSUPPORTED")
	}

	body, err := readBody(r)
	if errors.Is(err, ErrLengthRequired) {
		return common.NewError(http.StatusLengthRequired,
			"a request body over 1 MB must declare its Content-Length (up to 32 MB): upload large files to blob storage", "LENGTH_REQUIRED")
	}
	if errors.Is(err, ErrBodyTooLarge) {
		// Said out loud, because the alternative was a truncated body and a confusing
		// parse error from inside the function.
		return common.NewError(http.StatusRequestEntityTooLarge,
			fmt.Sprintf("request body is larger than %d MiB", MaxRequestBytes>>20), "PAYLOAD_TOO_LARGE")
	}
	if err != nil {
		return common.BadRequest("could not read request body")
	}
	// Strip every inbound x-ae-* header so a caller cannot forge our trusted context,
	// then set the ones the runtime guarantees. Same as hosted.
	scrubbed := r.Clone(r.Context())
	for name := range r.Header {
		if strings.HasPrefix(strings.ToLower(name), "x-ae-") {
			scrubbed.Header.Del(name)
		}
	}
	requestID := common.UUID()
	scrubbed.Header.Set("x-ae-trigger", trigger)
	scrubbed.Header.Set("x-ae-request-id", requestID)
	scrubbed.Header.Set("x-ae-fn", fnName)
	scrubbed.Header.Set("x-ae-version", strconv.Itoa(fn.ActiveVersion))

	status, header, out, err := h.run(&invocation{
		instanceName: in.Name,
		fn:           fn,
		cfg:          cfg,
		source:       src,
		cacheKey:     fmt.Sprintf("%s:%s:%d", in.ID, fnName, fn.ActiveVersion),
		req:          scrubbed,
		body:         body,
		// A function a triggered task runs carries the task's depth into every call it makes.
		bindings: h.binder.forInvocation(common.TriggerDepth(r.Context())),
		logf: func(level, msg string) {
			// The local equivalent of the hosted live tail. Hosted this is streamed to
			// the console only while someone is watching, and never stored.
			log.Printf("[%s/%s] %s: %s", in.Name, fnName, level, msg)
		},
	})
	if err == nil && len(out) > maxResponseBytes {
		err = errResponseTooLarge
	}
	if err != nil {
		log.Printf("[%s/%s] failed: %v", in.Name, fnName, err)
		if allow := allowOrigin(cfg.CORSOrigins, origin); allow != "" {
			writeCORS(w, allow, "")
		}
		status, code, msg := 500, "FUNCTION_ERROR", fmt.Sprintf("function '%s' failed: %v", fnName, err)
		switch {
		case errors.Is(err, ErrDeadline):
			status, code, msg = http.StatusGatewayTimeout, "DEADLINE_EXCEEDED", fmt.Sprintf("function '%s' did not answer within 60 seconds: run long work as a task", fnName)
		case errors.Is(err, errResponseTooLarge):
			code, msg = "RESPONSE_TOO_LARGE", fmt.Sprintf("function '%s' returned a body larger than %d MB: serve large files from blob storage with a signed URL", fnName, MaxResponseBytes>>20)
		}
		common.WriteJSON(w, status, map[string]any{"error": map[string]any{"code": code, "message": msg, "request_id": requestID}})
		return nil
	}

	for k, vals := range header {
		for _, v := range vals {
			w.Header().Add(k, v)
		}
	}
	if allow := allowOrigin(cfg.CORSOrigins, origin); allow != "" {
		writeCORS(w, allow, "")
	}
	w.WriteHeader(status)
	_, _ = w.Write(out)
	return nil
}

var errResponseTooLarge = errors.New("response body too large")

// maxResponseBytes is MaxResponseBytes, as a variable a test can lower.
var maxResponseBytes = MaxResponseBytes

// allowOrigin mirrors the hosted rule: nothing when unconfigured, "*" when open, and an
// exact match otherwise.
func allowOrigin(origins []string, origin string) string {
	if len(origins) == 0 {
		return ""
	}
	for _, o := range origins {
		if o == "*" {
			return "*"
		}
	}
	for _, o := range origins {
		if origin != "" && strings.EqualFold(o, origin) {
			return origin
		}
	}
	return ""
}

// writeCORS never sets Allow-Credentials. With "*" a browser refuses the pair anyway, and
// with a reflected origin it would turn any allowlisted site into a session-riding vector.
func writeCORS(w http.ResponseWriter, allow, reqHeaders string) {
	h := w.Header()
	h.Set("Access-Control-Allow-Origin", allow)
	h.Add("Vary", "Origin")
	h.Set("Access-Control-Allow-Methods", "GET,POST,PUT,PATCH,DELETE,OPTIONS")
	if reqHeaders != "" {
		h.Set("Access-Control-Allow-Headers", reqHeaders)
	} else {
		h.Set("Access-Control-Allow-Headers", "Authorization,Content-Type")
	}
	h.Set("Access-Control-Max-Age", "86400")
}
