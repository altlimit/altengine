// The container data plane: /v1/container/{instance}. Same paths, same shapes and same
// refusals as hosted, so app code that starts a job locally starts one there unchanged.

package container

import (
	"bytes"
	"encoding/json"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"time"

	"github.com/altlimit/altengine/cli/internal/auth"
	"github.com/altlimit/altengine/cli/internal/common"
	"github.com/altlimit/altengine/cli/internal/control"
)

// Handler serves the container data plane.
type Handler struct {
	reg   *control.Registry
	auth  *auth.Store
	store *Store
	// services holds the instance's long-lived services (services.go).
	services *Services
	// mux is the emulator's own router, used to invoke a completion function in-process —
	// the same technique the functions bindings use, so the callback goes through the real
	// invocation path rather than a second implementation of it.
	mux http.Handler
	// host is the address this emulator listens on, for a service's `url` when the request
	// that asks carries no usable Host (an in-process one).
	host string
}

func NewHandler(reg *control.Registry, a *auth.Store, store *Store, mux http.Handler) *Handler {
	h := &Handler{reg: reg, auth: a, store: store, mux: mux}
	store.OnComplete(h.invokeOnComplete)
	return h.WithServices(NewServices(nil))
}

// WithServices swaps the service store — in tests, for one with a fake runner.
func (h *Handler) WithServices(s *Services) *Handler {
	h.services = s
	s.OnChange(h.invokeOnServiceChange)
	return h
}

// WithHost tells the handler where this emulator answers: the address a service's `url` names,
// the label its containers carry, and the host a service's blob URL is built from.
func (h *Handler) WithHost(addr string) *Handler {
	h.host = addr
	// An address the emulator listens on is not always one a caller can use: bound to every
	// interface, it is reached on this machine at loopback.
	if host, port, err := net.SplitHostPort(addr); err == nil && (host == "" || isUnspecified(host)) {
		h.host = net.JoinHostPort("127.0.0.1", port)
	}
	h.services.WithAddr(addr)
	return h
}

// Drop forgets an instance's jobs and services, stopping whatever of them is running. A
// container that could not be removed is named in the log: there is nobody to return it to.
func (h *Handler) Drop(instanceID string) {
	h.store.Drop(instanceID)
	if err := h.services.Drop(instanceID); err != nil {
		log.Printf("[container] deleting instance %s: a service's container could not be removed and may still be running: %v", instanceID, err)
	}
}

// Close removes every service container the emulator started.
func (h *Handler) Close() error { return h.services.Close() }

func (h *Handler) Register(mux *http.ServeMux) {
	p := "/v1/container/{instance}"
	mux.HandleFunc("POST "+p, common.Wrap(h.launch))
	mux.HandleFunc("GET "+p, common.Wrap(h.list))
	// Before {id}, or "sizes" is read as a job id.
	mux.HandleFunc("GET "+p+"/sizes", common.Wrap(h.sizes))
	mux.HandleFunc("GET "+p+"/{id}", common.Wrap(h.get))
	// `GET /{id}/logs` and `GET /services/{name}` are the same shape, and the router refuses
	// two patterns neither of which is the more specific. So one pattern takes both and tells
	// them apart: no job is called "services".
	mux.HandleFunc("GET "+p+"/{id}/{sub}", common.Wrap(func(w http.ResponseWriter, r *http.Request) error {
		switch {
		case r.PathValue("id") == "services":
			return h.serviceGet(w, r, r.PathValue("sub"))
		case r.PathValue("sub") == "logs":
			return h.logs(w, r)
		}
		return common.NotFound("not found")
	}))
	mux.HandleFunc("POST "+p+"/{id}/cancel", common.Wrap(h.cancel))
	h.registerServices(mux)
}

// resolve authenticates and loads the instance.
//
// ORG API KEYS ONLY, as hosted. There is no identity-token path here and there must not be:
// access rules bound what a user may read and write, and there is no rule language for what a
// user may SPEND. The emulator has no identity wiring for this service at all, which is the
// same answer arrived at by construction.
func (h *Handler) resolve(r *http.Request, need auth.Level) (*control.Instance, Config, error) {
	name := r.PathValue("instance")
	id, err := h.auth.Resolve(r)
	if err != nil {
		return nil, Config{}, err
	}
	if err := auth.Require(id, "container", name, need); err != nil {
		return nil, Config{}, err
	}
	inst := h.reg.GetOrCreate("container", name)
	return inst, ParseConfig(inst.Config()), nil
}

func (h *Handler) launch(w http.ResponseWriter, r *http.Request) error {
	inst, cfg, err := h.resolve(r, auth.Write)
	if err != nil {
		return err
	}
	var req LaunchRequest
	if err := common.ReadJSON(r, &req); err != nil {
		return err
	}
	job, err := h.store.Launch(inst.ID, cfg, req, BlobJobEnv(cfg, r))
	if err != nil {
		return err
	}
	common.WriteJSON(w, http.StatusCreated, map[string]any{"job": job})
	return nil
}

func (h *Handler) list(w http.ResponseWriter, r *http.Request) error {
	inst, _, err := h.resolve(r, auth.Read)
	if err != nil {
		return err
	}
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	before, _ := strconv.ParseInt(r.URL.Query().Get("before"), 10, 64)
	jobs, cursor := h.store.List(inst.ID, r.URL.Query().Get("status"), limit, before)
	common.WriteJSON(w, http.StatusOK, map[string]any{"jobs": jobs, "cursor": cursor})
	return nil
}

func (h *Handler) sizes(w http.ResponseWriter, r *http.Request) error {
	_, cfg, err := h.resolve(r, auth.Read)
	if err != nil {
		return err
	}
	out := []map[string]any{}
	for _, name := range []string{"small", "medium", "large"} {
		s := Sizes[name]
		out = append(out, map[string]any{"name": name, "cpus": s.CPUs, "memory_mb": s.MemoryMB})
	}
	common.WriteJSON(w, http.StatusOK, map[string]any{
		"sizes":          out,
		"allowed_images": cfg.AllowedImages,
		"max_timeout_ms": cfg.MaxTimeoutMS,
		"max_concurrent": cfg.MaxConcurrent,
	})
	return nil
}

func (h *Handler) get(w http.ResponseWriter, r *http.Request) error {
	inst, _, err := h.resolve(r, auth.Read)
	if err != nil {
		return err
	}
	job, ok := h.store.Get(inst.ID, r.PathValue("id"))
	if !ok {
		return common.NotFound("job not found")
	}
	common.WriteJSON(w, http.StatusOK, map[string]any{"job": job})
	return nil
}

// logs serves what the job printed. The container's stdout and stderr are captured into a
// bounded per-job buffer; before this they went to /dev/null, so a local `echo` vanished.
func (h *Handler) logs(w http.ResponseWriter, r *http.Request) error {
	inst, _, err := h.resolve(r, auth.Read)
	if err != nil {
		return err
	}
	from, _ := strconv.Atoi(r.URL.Query().Get("cursor"))
	page, ok := h.store.Logs(inst.ID, r.PathValue("id"), from)
	if !ok {
		return common.NotFound("job not found")
	}
	common.WriteJSON(w, http.StatusOK, page)
	return nil
}

func (h *Handler) cancel(w http.ResponseWriter, r *http.Request) error {
	inst, cfg, err := h.resolve(r, auth.Write)
	if err != nil {
		return err
	}
	job, canceled := h.store.Cancel(inst.ID, cfg, r.PathValue("id"))
	if job == nil {
		return common.NotFound("job not found")
	}
	common.WriteJSON(w, http.StatusOK, map[string]any{"job": job, "canceled": canceled})
	return nil
}

// invokeOnComplete calls the instance's completion function, in-process through the
// emulator's own router. Fire-and-forget from the job's point of view: the job is already
// recorded, so a callback that fails cannot lose the result or re-run it.
func (h *Handler) invokeOnComplete(instanceID string, cfg Config, job *Job) {
	if h.mux == nil {
		return
	}
	fnInstance, fnName, ok := splitOnComplete(cfg.OnComplete)
	if !ok {
		return
	}
	payload, _ := json.Marshal(map[string]any{
		"job_id":     job.ID,
		"instance":   instanceID,
		"status":     job.Status,
		"exit_code":  job.ExitCode,
		"image":      job.Image,
		"size":       job.Size,
		"started_at": job.StartedAt,
		"ended_at":   job.EndedAt,
		"cost_usd":   job.CostUSD,
		"error":      job.Error,
	})
	h.invokeFunction(fnInstance, fnName, payload, "completion function "+cfg.OnComplete, "job "+job.ID)
}

// invokeFunction calls one of the org's functions with the `container` trigger, in-process
// through the emulator's own router — what a job's completion and a service's change of status
// both do. Bounded: the caller is a goroutine with other work, awaiting the tenant's code.
func (h *Handler) invokeFunction(fnInstance, fnName string, payload []byte, what, about string) {
	// Marked as a trigger: a call addressed to a function that no longer exists must 404,
	// not reach the instance's default function.
	req := common.WithTrigger(httptest.NewRequest(http.MethodPost, "/fn/"+fnInstance+"/"+fnName, bytes.NewReader(payload)), "container")
	req.Header.Set("content-type", "application/json")
	req.Header.Set("authorization", "Bearer emulator-internal")
	req.Header.Set("user-agent", "altengine-container")
	rec := httptest.NewRecorder()
	done := make(chan struct{})
	go func() {
		defer close(done)
		h.mux.ServeHTTP(rec, req)
	}()
	select {
	case <-done:
		if rec.Code >= 400 {
			log.Printf("[container] %s returned %d for %s", what, rec.Code, about)
		}
	case <-time.After(30 * time.Second):
		log.Printf("[container] %s timed out for %s", what, about)
	}
}

func splitOnComplete(s string) (string, string, bool) {
	for i := 0; i < len(s); i++ {
		if s[i] == '/' && i > 0 && i < len(s)-1 {
			return s[:i], s[i+1:], true
		}
	}
	return "", "", false
}
