// /v1/container/{instance}/services and /secrets — the service half of the data plane.
//
// The same paths, verbs, access levels, status codes and JSON shapes as hosted (routes.v1.ts).
// Every route is a few lines over the store (services.go), which is the one implementation the
// MCP tools and the function binding reach too: both dispatch into these routes in process.
//
// Every call answers at once. Deploying records a definition and builds nothing; a service is
// built and started by its first request, or by /start. Nothing here waits on a container.

package container

import (
	"encoding/json"
	"net/http"
	"net/url"
	"strconv"

	"github.com/altlimit/altengine/cli/internal/auth"
	"github.com/altlimit/altengine/cli/internal/common"
	"github.com/altlimit/altengine/cli/internal/control"
)

// PublicService is a service as a caller sees it — field for field the hosted shape.
type PublicService struct {
	Name   string  `json:"name"`
	Status string  `json:"status"`
	Error  *string `json:"error"`
	// URL is where it answers, or null when it has no public address.
	URL     *string `json:"url"`
	Default bool    `json:"default"`
	Public  bool    `json:"public"`
	// Image is the image reference, or "dockerfile" for a service built from one.
	Image string       `json:"image"`
	Size  string       `json:"size"`
	Port  int          `json:"port"`
	Sleep string       `json:"sleep"`
	Scale ServiceScale `json:"scale"`
	// Copies is 1 while the service's one local container exists, whatever scale.max says.
	Copies        int `json:"copies"`
	CopiesRunning int `json:"copies_running"`
	// Rollout is always null locally: a changed definition replaces the one container at once.
	// Hosted, it reports a new version rolling out copy by copy.
	Rollout    *ServiceRollout   `json:"rollout"`
	Cmd        []string          `json:"cmd"`
	Env        map[string]string `json:"env"`
	Secrets    []string          `json:"secrets"`
	HealthPath *string           `json:"health_path"`
	Blob       *string           `json:"blob"`
	// CostUSD is always 0 here: nothing is billed locally.
	CostUSD       float64 `json:"cost_usd"`
	MonthlyMaxUSD float64 `json:"monthly_max_usd"`
	LastRanAt     *int64  `json:"last_ran_at"`
	CreatedAt     int64   `json:"created_at"`
	UpdatedAt     int64   `json:"updated_at"`
}

func strOrNil(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

// serviceURL is where a public service answers on this emulator.
func serviceURL(host, instance, name string) string {
	return "http://" + host + ServicePathPrefix + url.PathEscape(ServiceLabel(instance, name)) + "/"
}

// hostFor is the host a service's url names: the one the caller reached the emulator on, or the
// listen address when the request is an in-process one with no host of its own.
func (h *Handler) hostFor(r *http.Request) string {
	if r != nil && r.Host != "" && r.Host != "example.com" {
		return r.Host
	}
	if h.host != "" {
		return h.host
	}
	return "localhost"
}

// ServiceRollout is a new version rolling out one copy at a time, as the hosted service reports it.
type ServiceRollout struct {
	Replaced int  `json:"replaced"`
	Total    int  `json:"total"`
	Failed   bool `json:"failed"`
}

func (h *Handler) publicService(r *http.Request, inst *control.Instance, v ServiceView) PublicService {
	out := PublicService{
		Name: v.Name, Status: v.Status, Error: strOrNil(v.Error), Default: v.Default, Public: v.Spec.Public,
		Image: v.Spec.Image, Size: v.Spec.Size, Port: v.Spec.Port, Sleep: v.Spec.Sleep, Cmd: v.Spec.Cmd,
		Env: v.Spec.Env, Secrets: v.Spec.Secrets, HealthPath: strOrNil(v.Spec.HealthPath), Blob: strOrNil(v.Spec.Blob),
		Scale: v.Spec.Scale, Copies: v.Copies, CopiesRunning: v.CopiesRunning,
		MonthlyMaxUSD: ServiceCeilingUSD(v.Spec.Size, v.Spec.Scale.Max), LastRanAt: v.LastRanAt, CreatedAt: v.CreatedAt, UpdatedAt: v.UpdatedAt,
	}
	if v.Spec.Public {
		u := serviceURL(h.hostFor(r), inst.Name, v.Name)
		out.URL = &u
	}
	if v.Spec.Build != nil {
		out.Image = "dockerfile"
	}
	// An object and an array, never null: hosted always sends them.
	if out.Env == nil {
		out.Env = map[string]string{}
	}
	if out.Secrets == nil {
		out.Secrets = []string{}
	}
	return out
}

func (h *Handler) registerServices(mux *http.ServeMux) {
	p := "/v1/container/{instance}"
	mux.HandleFunc("GET "+p+"/services", common.Wrap(h.serviceList))
	// GET /services/{name} is dispatched from the job routes' `/{id}/{sub}` — see Register.
	mux.HandleFunc("PUT "+p+"/services/{name}", common.Wrap(h.serviceDeploy))
	mux.HandleFunc("DELETE "+p+"/services/{name}", common.Wrap(h.serviceRemove))
	mux.HandleFunc("POST "+p+"/services/{name}/start", common.Wrap(h.serviceStart))
	mux.HandleFunc("POST "+p+"/services/{name}/stop", common.Wrap(h.serviceStop))
	mux.HandleFunc("POST "+p+"/services/{name}/rotate-key", common.Wrap(h.serviceRotateKey))
	mux.HandleFunc("GET "+p+"/services/{name}/logs", common.Wrap(h.serviceLogs))
	mux.HandleFunc("GET "+p+"/services/{name}/build-log", common.Wrap(h.serviceBuildLog))
	mux.HandleFunc("GET "+p+"/secrets", common.Wrap(h.secretsList))
	mux.HandleFunc("PUT "+p+"/secrets", common.Wrap(h.secretsSave))

	// Where a service answers: the local form of its hostname (serve.go). Every method, and
	// the whole subtree, because both are the service's to interpret.
	mux.HandleFunc(ServicePathPrefix+"{label}/", h.serve)
	mux.HandleFunc(ServicePathPrefix+"{label}", h.serve)
}

func identOf(inst *control.Instance) ServiceIdent {
	return ServiceIdent{ID: inst.ID, Name: inst.Name}
}

func (h *Handler) serviceList(w http.ResponseWriter, r *http.Request) error {
	inst, _, err := h.resolve(r, auth.Read)
	if err != nil {
		return err
	}
	out := []PublicService{}
	for _, v := range h.services.List(inst.ID) {
		out = append(out, h.publicService(r, inst, v))
	}
	common.WriteJSON(w, http.StatusOK, map[string]any{"services": out})
	return nil
}

func (h *Handler) serviceGet(w http.ResponseWriter, r *http.Request, name string) error {
	inst, _, err := h.resolve(r, auth.Read)
	if err != nil {
		return err
	}
	v, err := h.services.Get(inst.ID, name)
	if err != nil {
		return err
	}
	common.WriteJSON(w, http.StatusOK, map[string]any{"service": h.publicService(r, inst, v)})
	return nil
}

// serviceDeploy is declarative: PUT the whole definition under a name, any number of times.
// `full`, because a definition decides what image runs and what it can reach.
func (h *Handler) serviceDeploy(w http.ResponseWriter, r *http.Request) error {
	inst, cfg, err := h.resolve(r, auth.Full)
	if err != nil {
		return err
	}
	var raw any
	if err := common.ReadJSON(r, &raw); err != nil {
		return err
	}
	v, created, err := h.services.Deploy(identOf(inst), cfg, r.PathValue("name"), raw)
	if err != nil {
		return err
	}
	status := http.StatusOK
	if created {
		status = http.StatusCreated
	}
	common.WriteJSON(w, status, map[string]any{"service": h.publicService(r, inst, v), "created": created})
	return nil
}

func (h *Handler) serviceStart(w http.ResponseWriter, r *http.Request) error {
	inst, cfg, err := h.resolve(r, auth.Write)
	if err != nil {
		return err
	}
	v, err := h.services.Start(identOf(inst), cfg, r.PathValue("name"))
	if err != nil {
		return err
	}
	common.WriteJSON(w, http.StatusOK, map[string]any{"service": h.publicService(r, inst, v)})
	return nil
}

func (h *Handler) serviceStop(w http.ResponseWriter, r *http.Request) error {
	inst, cfg, err := h.resolve(r, auth.Write)
	if err != nil {
		return err
	}
	v, err := h.services.Stop(identOf(inst), cfg, r.PathValue("name"))
	if err != nil {
		return err
	}
	common.WriteJSON(w, http.StatusOK, map[string]any{"service": h.publicService(r, inst, v)})
	return nil
}

func (h *Handler) serviceRotateKey(w http.ResponseWriter, r *http.Request) error {
	inst, cfg, err := h.resolve(r, auth.Full)
	if err != nil {
		return err
	}
	v, err := h.services.RotateKey(identOf(inst), cfg, r.PathValue("name"))
	if err != nil {
		return err
	}
	common.WriteJSON(w, http.StatusOK, map[string]any{"service": h.publicService(r, inst, v)})
	return nil
}

func (h *Handler) serviceRemove(w http.ResponseWriter, r *http.Request) error {
	inst, _, err := h.resolve(r, auth.Full)
	if err != nil {
		return err
	}
	if err := h.services.Remove(identOf(inst), r.PathValue("name")); err != nil {
		return err
	}
	common.WriteJSON(w, http.StatusOK, map[string]any{"removed": true})
	return nil
}

func (h *Handler) serviceLogs(w http.ResponseWriter, r *http.Request) error {
	return h.serviceLogPage(w, r, h.services.Logs)
}

func (h *Handler) serviceBuildLog(w http.ResponseWriter, r *http.Request) error {
	return h.serviceLogPage(w, r, h.services.BuildLog)
}

func (h *Handler) serviceLogPage(w http.ResponseWriter, r *http.Request, read func(instanceID, name string, from int) (LogPage, error)) error {
	inst, _, err := h.resolve(r, auth.Read)
	if err != nil {
		return err
	}
	from, _ := strconv.Atoi(r.URL.Query().Get("cursor"))
	page, err := read(inst.ID, r.PathValue("name"), from)
	if err != nil {
		return err
	}
	common.WriteJSON(w, http.StatusOK, page)
	return nil
}

// Secrets are write-only: the names can be read, a value never.
func (h *Handler) secretsList(w http.ResponseWriter, r *http.Request) error {
	inst, _, err := h.resolve(r, auth.Read)
	if err != nil {
		return err
	}
	common.WriteJSON(w, http.StatusOK, map[string]any{"secrets": h.services.SecretNames(inst.ID)})
	return nil
}

func (h *Handler) secretsSave(w http.ResponseWriter, r *http.Request) error {
	inst, cfg, err := h.resolve(r, auth.Full)
	if err != nil {
		return err
	}
	var body map[string]any
	if err := common.ReadJSON(r, &body); err != nil {
		return err
	}
	names, err := h.services.SaveSecrets(identOf(inst), cfg, body["set"], body["unset"])
	if err != nil {
		return err
	}
	common.WriteJSON(w, http.StatusOK, map[string]any{"secrets": names})
	return nil
}

// invokeOnServiceChange tells the instance's `onServiceChange` function that one of its
// services changed status — what `onComplete` is to a job, delivered the same way.
//
// Once, with no retry: hosted tries a failed delivery a few more times, and an event is a
// courtesy about a status that is already true either way.
func (h *Handler) invokeOnServiceChange(inst ServiceIdent, cfg Config, ev ServiceEvent) {
	if h.mux == nil {
		return
	}
	fnInstance, fnName, ok := splitOnComplete(cfg.OnServiceChange)
	if !ok {
		return
	}
	var serviceAddr *string
	if v, err := h.services.Get(inst.ID, ev.Name); err == nil && v.Spec.Public {
		u := serviceURL(h.hostFor(nil), inst.Name, ev.Name)
		serviceAddr = &u
	}
	payload, _ := json.Marshal(map[string]any{
		"name":            ev.Name,
		"status":          ev.Status,
		"previous_status": ev.PreviousStatus,
		"reason":          strOrNil(ev.Reason),
		"instance":        inst.Name,
		"at":              ev.At,
		"url":             serviceAddr,
	})
	h.invokeFunction(fnInstance, fnName, payload, "onServiceChange function "+cfg.OnServiceChange, "service "+ev.Name)
}
