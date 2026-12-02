// Container services: a named, long-lived container that answers HTTP.
//
// A service belongs to a container instance, beside that instance's jobs, and shares its image
// allowlist and blob store. Hosted it is a machine at the hosted provider, kept matching its
// definition by a per-instance control loop; here it is a container on the local Docker daemon,
// started by a goroutine and left running.
//
// # WHAT IS FAITHFUL
//
// The API and every decision made before a container exists: the definition's validation
// (servicedef.go), the declarative deploy (the same definition twice changes nothing, `created`
// says which it was), `maxServices` and the monthly ceiling, the default service, secrets that
// are write-only, and the life of a service as its owner sees it —
//
//	idle      deployed; nothing built, nothing running
//	building  its Dockerfile is being built (only with `build`)
//	starting  its container is being created, or has not passed its check yet
//	running
//	stopped   stopped by its owner; a request does NOT wake it
//	failed    `error` says why
//
// Deploying builds and starts nothing. The first request, an explicit start, or a function's
// first `env.container.request` does. A failed build is tried again only by an explicit start
// or a new deploy, never by traffic.
//
// # WHAT IS NOT, DELIBERATELY
//
//   - Nothing sleeps. `sleep` is validated and echoed, but a local service stays up once
//     started, so `asleep` never occurs and there is no wake-up delay to observe.
//   - Nothing scales. `scale` is validated and echoed, and the monthly ceiling counts its `max`
//     copies as hosted does, but a service is ONE container whatever `max` is: no second copy
//     is started when it is busy. `copies` is 1 while its container exists.
//   - Nothing is billed and nothing expires: `cost_usd` is always 0, and an idle service is
//     kept until it is removed. `monthly_max_usd` and the monthly ceiling are computed, because
//     a deploy refused hosted for its cost must be refused here.
//   - Services live in memory, as jobs do. A restart of the emulator forgets every definition
//     and secret, and its shutdown removes every container — a container that outlives the
//     process is not something a restart should adopt.
//   - A changed definition REPLACES the container: the old one is removed before the new image
//     is built. Hosted keeps the previous revision serving while the new one builds.
//   - A container that exits is not restarted. Hosted retries a few times first; here the
//     service is `failed` the next time a request finds it gone, and `start` brings it back.
//   - It runs on YOUR Docker daemon, exactly as a job does: whatever isolation you have
//     configured, your network, and no size difference beyond `--memory` and `--cpus`.
//   - `blob: "read"` bounds nothing. The service gets the same AE_BLOB_URL and AE_BLOB_TOKEN a
//     job gets (blobjob.go), and this data plane is dev-open: a read-only service can write.

package container

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/altlimit/altengine/cli/internal/common"
)

// ServiceIdent names the instance a call is for: its id (what services are keyed by) and its
// name (what an event and an address carry).
type ServiceIdent struct {
	ID   string
	Name string
}

// ServiceView is a service as every surface reads it.
type ServiceView struct {
	ID      string
	Name    string
	Status  string
	Error   string
	Default bool
	Spec    ServiceSpec
	Desired string // "on" | "stopped"
	// Copies is 1 while the service's one container exists; CopiesRunning is 1 while it runs.
	Copies        int
	CopiesRunning int
	LastRanAt     *int64
	CreatedAt     int64
	UpdatedAt     int64
}

// ServiceEvent is a change of status worth telling the owner about.
type ServiceEvent struct {
	Name           string
	Status         string
	PreviousStatus string
	Reason         string
	At             int64
}

// ServiceRoute is what the forwarder needs to answer a request for one service.
type ServiceRoute struct {
	Name    string
	Public  bool
	Desired string
	Status  string
	// HostPort is where the container answers on 127.0.0.1, or 0 when nothing can take a
	// request.
	HostPort  int
	OriginKey string
	Port      int
}

type service struct {
	id         string
	name       string
	spec       ServiceSpec
	isDefault  bool
	desired    string
	keyVersion int
	status     string
	errMsg     string
	// removing is set while a removal waits on its container, so nothing starts it again.
	removing bool
	// provisioned is "someone asked for this to run": a first request or a start. Until then a
	// deploy, however many times, makes nothing.
	provisioned bool
	// buildFailed marks a failure that was the image's: only a start or a new deploy tries it
	// again, where a failed START is also retried by a changed secret or a rotated key.
	buildFailed bool
	builtNonce  int
	createdAt   int64
	updatedAt   int64
	lastRanAt   int64

	// gen is bumped by everything that makes an in-flight start stale. A worker acts only
	// while the generation it was started for is still current.
	gen       int
	cancel    context.CancelFunc
	container string
	hostPort  int
	originKey string
	logs      *logBuffer
	buildLog  *logBuffer
}

func (v *service) view() ServiceView {
	out := ServiceView{
		ID: v.id, Name: v.name, Status: v.status, Error: v.errMsg, Default: v.isDefault,
		Spec: v.spec, Desired: v.desired, CreatedAt: v.createdAt, UpdatedAt: v.updatedAt,
	}
	if v.container != "" {
		out.Copies = 1
		if v.status == "running" {
			out.CopiesRunning = 1
		}
	}
	if v.lastRanAt != 0 {
		t := v.lastRanAt
		out.LastRanAt = &t
	}
	return out
}

type instanceServices struct {
	services []*service // oldest first
	secrets  map[string]string
}

func (is *instanceServices) find(name string) *service {
	for _, v := range is.services {
		if v.name == name {
			return v
		}
	}
	return nil
}

// Services holds every instance's services and runs them.
type Services struct {
	mu     sync.Mutex
	insts  map[string]*instanceServices
	runner ServiceRunner
	closed bool
	wg     sync.WaitGroup
	// used is whether a container was ever asked of the runner, so a shutdown that started
	// nothing does not call Docker at all.
	used  bool
	sweep sync.Once

	// key derives each service's origin key. Per process: nothing here outlives it.
	key []byte
	// scope labels this emulator's containers. The listen address when known.
	scope string
	// origin is this emulator's address as a container reaches it, for AE_BLOB_URL.
	origin string

	onChange func(inst ServiceIdent, cfg Config, ev ServiceEvent)

	// ReadyPoll is how often a starting service is checked; StartupLimit how long it may take
	// to pass before it is called failed — the hosted five minutes.
	ReadyPoll    time.Duration
	StartupLimit time.Duration
}

// NewServices builds the service store. A nil runner means the local Docker daemon.
func NewServices(runner ServiceRunner) *Services {
	if runner == nil {
		runner = &DockerServiceRunner{}
	}
	key := make([]byte, 32)
	if _, err := rand.Read(key); err != nil {
		panic(err)
	}
	return &Services{
		insts:        map[string]*instanceServices{},
		runner:       runner,
		key:          key,
		scope:        "emulator-" + common.RandID(12),
		ReadyPoll:    250 * time.Millisecond,
		StartupLimit: 5 * time.Minute,
	}
}

// WithAddr tells the store where this emulator listens: the label its containers carry, and the
// address a service's blob URL names.
func (s *Services) WithAddr(addr string) *Services {
	if addr != "" {
		s.scope = addr
		s.origin = "http://" + containerHost(addr)
	}
	return s
}

// OnChange registers what is told when a service becomes ready, fails or is stopped.
func (s *Services) OnChange(fn func(inst ServiceIdent, cfg Config, ev ServiceEvent)) { s.onChange = fn }

// Available reports whether the runner can run anything.
func (s *Services) Available() bool { return s.runner.Available() }

func servicesUnavailable() error {
	return common.NewError(503,
		"container services need a running Docker daemon — start Docker and try again", "UNAVAILABLE")
}

func noService(name string) error {
	return common.NotFound(fmt.Sprintf("no service '%s' in this container instance", name))
}

func quota(msg string) error { return common.NewError(403, msg, "QUOTA_EXCEEDED") }

func (s *Services) instance(id string) *instanceServices {
	is := s.insts[id]
	if is == nil {
		is = &instanceServices{secrets: map[string]string{}}
		s.insts[id] = is
	}
	return is
}

// originAuth is the value a service is started with as AE_ORIGIN_AUTH and the forwarder sends
// as x-ae-origin-auth: stable for a service, different after a rotate. Hosted it is an HMAC
// under a platform key; here the key lives as long as the process, which is as long as the
// service does.
func (s *Services) originAuth(serviceID string, keyVersion int) string {
	m := hmac.New(sha256.New, s.key)
	fmt.Fprintf(m, "%s\n%d", serviceID, keyVersion)
	return base64.RawURLEncoding.EncodeToString(m.Sum(nil))
}

// isNotable reports whether a change of status is worth an event: ready, failed, stopped.
func isNotable(prev, next string) bool {
	if prev == next {
		return false
	}
	return next == "running" || next == "failed" || next == "stopped"
}

// setStatus changes a service's status under the lock and returns the event it is owed, if any.
func (s *Services) setStatus(v *service, status, errMsg string) *ServiceEvent {
	if v.status == status && v.errMsg == errMsg {
		return nil
	}
	prev := v.status
	now := time.Now().UnixMilli()
	v.status, v.errMsg, v.updatedAt = status, errMsg, now
	if !isNotable(prev, status) {
		return nil
	}
	return &ServiceEvent{Name: v.name, Status: status, PreviousStatus: prev, Reason: errMsg, At: now}
}

func (s *Services) emit(inst ServiceIdent, cfg Config, ev *ServiceEvent) {
	if ev == nil || s.onChange == nil || cfg.OnServiceChange == "" {
		return
	}
	// Off the caller's goroutine: the function it invokes may call straight back into this
	// store, and an event is a courtesy about a status that is already true.
	go s.onChange(inst, cfg, *ev)
}

// --- the writes ---------------------------------------------------------------------------

// Deploy creates or replaces a service's definition. Declarative: the same call any number of
// times leaves the same service, and one that changes nothing restarts nothing.
//
// It BUILDS NOTHING AND STARTS NOTHING for a service nobody has asked to run.
func (s *Services) Deploy(inst ServiceIdent, cfg Config, rawName string, raw any) (ServiceView, bool, error) {
	name, err := AssertServiceName(rawName)
	if err != nil {
		return ServiceView{}, false, err
	}
	// The local form of "this deployment can run services at all", checked where hosted checks
	// it: on a deploy and a start, never on a stop or a removal.
	if !s.runner.Available() {
		return ServiceView{}, false, servicesUnavailable()
	}

	s.mu.Lock()
	is := s.instance(inst.ID)
	existing := is.find(name)
	var current *ServiceSpec
	if existing != nil {
		c := existing.spec
		current = &c
	}
	spec, err := ParseServiceSpec(raw, cfg, current)
	if err != nil {
		s.mu.Unlock()
		return ServiceView{}, false, err
	}
	makeDefault := false
	if o, ok := raw.(map[string]any); ok {
		makeDefault = o["default"] == true
	}

	if existing == nil && len(is.services) >= cfg.MaxServices {
		s.mu.Unlock()
		plural := "s"
		if cfg.MaxServices == 1 {
			plural = ""
		}
		return ServiceView{}, false, quota(fmt.Sprintf("this instance may hold %d service%s (maxServices)", cfg.MaxServices, plural))
	}
	// Admission by what every service would cost hosted if every copy of it ran all month —
	// `scale.max` copies, although one container runs here.
	monthly := ServiceCeilingUSD(spec.Size, spec.Scale.Max)
	for _, v := range is.services {
		if v != existing {
			monthly += ServiceCeilingUSD(v.spec.Size, v.spec.Scale.Max)
		}
	}
	if !(monthly <= cfg.MaxServicesMonthlyUSD+1e-9) {
		s.mu.Unlock()
		return ServiceView{}, false, quota(fmt.Sprintf(
			"this instance's services would cost up to $%.2f a month if always running, above its limit of $%s (maxServicesMonthlyUsd)",
			monthly, strconv.FormatFloat(cfg.MaxServicesMonthlyUSD, 'f', -1, 64)))
	}

	now := time.Now().UnixMilli()
	var v *service
	if existing != nil {
		v = existing
		changed := !sameSpec(v.spec, spec)
		replace := !sameMachine(v.spec, spec)
		wasStopped := v.desired != "on"
		if changed || wasStopped {
			v.spec = spec
			// A redeploy turns a stopped service back on: deploying it is asking for it.
			v.desired = "on"
			v.updatedAt = now
			switch {
			case !v.provisioned:
				v.status, v.errMsg = "idle", ""
			case replace || wasStopped:
				s.kick(inst, cfg, v)
			}
		}
	} else {
		v = &service{
			id: common.UUID(), name: name, spec: spec, desired: "on", keyVersion: 1,
			status: "idle", createdAt: now, updatedAt: now,
		}
		is.services = append(is.services, v)
	}

	// Exactly one default once there is any service: the first one, until another is named.
	hasDefault := false
	for _, o := range is.services {
		hasDefault = hasDefault || o.isDefault
	}
	if makeDefault || !hasDefault {
		for _, o := range is.services {
			o.isDefault = o == v
		}
	}
	out := v.view()
	s.mu.Unlock()
	return out, existing == nil, nil
}

// Start provisions a service now, as its first request would: for a caller who wants it up
// before traffic arrives, and what turns a stopped or failed one back on.
func (s *Services) Start(inst ServiceIdent, cfg Config, rawName string) (ServiceView, error) {
	name, err := AssertServiceName(rawName)
	if err != nil {
		return ServiceView{}, err
	}
	if !s.runner.Available() {
		return ServiceView{}, servicesUnavailable()
	}
	v, ok := s.Provision(inst, cfg, name, true)
	if !ok {
		return ServiceView{}, noService(name)
	}
	return v, nil
}

// Provision asks for the service to run: what its first request does, and what Start does.
//
// Idempotent and cheap, because an unauthenticated request can reach it. Without force it only
// ever moves an idle service forward; a failed one is not retried on every request — that
// would let anyone who can reach the address re-run a build as fast as they can fetch.
func (s *Services) Provision(inst ServiceIdent, cfg Config, name string, force bool) (ServiceView, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	v := s.instance(inst.ID).find(name)
	if v == nil {
		return ServiceView{}, false
	}
	if (v.desired == "stopped" || v.provisioned) && !force {
		return v.view(), true
	}
	was := v.provisioned
	v.provisioned = true
	v.desired = "on"
	// Already up, or on its way: a second start has nothing to add.
	if was && (v.status == "running" || v.status == "building" || v.status == "starting") {
		return v.view(), true
	}
	s.kick(inst, cfg, v)
	return v.view(), true
}

// Stop is the owner's stop. The container goes; the definition and the address stay, and a
// request no longer wakes it. Not gated on Docker being available: stopping must always work.
func (s *Services) Stop(inst ServiceIdent, cfg Config, rawName string) (ServiceView, error) {
	name, err := AssertServiceName(rawName)
	if err != nil {
		return ServiceView{}, err
	}
	s.mu.Lock()
	v := s.instance(inst.ID).find(name)
	if v == nil {
		s.mu.Unlock()
		return ServiceView{}, noService(name)
	}
	v.desired = "stopped"
	var ev *ServiceEvent
	if !v.provisioned {
		v.status, v.errMsg, v.updatedAt = "stopped", "", time.Now().UnixMilli()
	} else {
		if v.status == "running" {
			v.lastRanAt = time.Now().UnixMilli()
		}
		ev = s.setStatus(v, "stopped", "")
	}
	take := s.detach(v)
	out := v.view()
	s.mu.Unlock()

	s.emit(inst, cfg, ev)
	if err := take(); err != nil {
		return ServiceView{}, removalFailed(name, err)
	}
	return out, nil
}

// Remove deletes a service: its container, its definition and its address.
func (s *Services) Remove(inst ServiceIdent, rawName string) error {
	name, err := AssertServiceName(rawName)
	if err != nil {
		return err
	}
	s.mu.Lock()
	is := s.instance(inst.ID)
	v := is.find(name)
	if v == nil {
		s.mu.Unlock()
		return noService(name)
	}
	v.removing = true
	take := s.detach(v)
	s.mu.Unlock()

	// The container first, the definition second: a service whose container could not be
	// removed is kept, because its record is the only handle anything has on that container.
	if err := take(); err != nil {
		s.mu.Lock()
		v.removing = false
		s.mu.Unlock()
		return removalFailed(name, err)
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	for i, o := range is.services {
		if o == v {
			is.services = append(is.services[:i], is.services[i+1:]...)
			break
		}
	}
	// The default address must not go dark because the default was removed while others remain.
	if v.isDefault && len(is.services) > 0 {
		is.services[0].isDefault = true
	}
	return nil
}

// RotateKey rotates a service's origin key. A running container restarts with the new one.
func (s *Services) RotateKey(inst ServiceIdent, cfg Config, rawName string) (ServiceView, error) {
	name, err := AssertServiceName(rawName)
	if err != nil {
		return ServiceView{}, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	v := s.instance(inst.ID).find(name)
	if v == nil {
		return ServiceView{}, noService(name)
	}
	v.keyVersion++
	v.updatedAt = time.Now().UnixMilli()
	s.restart(inst, cfg, v)
	return v.view(), nil
}

// restart replaces the container of a service that should be up, so it picks up something its
// environment is made from. A service nobody has started stays as it is, and so does one whose
// image failed to build: that is retried by a start or a deploy, not as a side effect.
func (s *Services) restart(inst ServiceIdent, cfg Config, v *service) {
	if v.provisioned && v.desired == "on" && !v.buildFailed && s.runner.Available() {
		s.kick(inst, cfg, v)
	}
}

func removalFailed(name string, err error) error {
	return common.NewError(500, fmt.Sprintf(
		"service '%s': its container could not be removed and may still be running: %s", name, trunc(err.Error(), 300)),
		"INTERNAL")
}

// detach makes whatever is running for a service stale, under the lock, and returns what
// removes its container once the lock is released. The container's name is forgotten only when
// its removal succeeded, so a failed one can be tried again.
func (s *Services) detach(v *service) func() error {
	v.gen++
	cancel := v.cancel
	v.cancel = nil
	name := v.container
	v.hostPort = 0
	return func() error {
		if cancel != nil {
			cancel()
		}
		if name == "" {
			return nil
		}
		if err := s.runner.Remove(context.Background(), name); err != nil {
			return err
		}
		s.mu.Lock()
		if v.container == name {
			v.container = ""
		}
		s.mu.Unlock()
		return nil
	}
}

// --- the reads ----------------------------------------------------------------------------

// List returns an instance's services, oldest first.
func (s *Services) List(instanceID string) []ServiceView {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := []ServiceView{}
	if is := s.insts[instanceID]; is != nil {
		for _, v := range is.services {
			out = append(out, v.view())
		}
	}
	return out
}

// Get returns one service.
func (s *Services) Get(instanceID, rawName string) (ServiceView, error) {
	name, err := AssertServiceName(rawName)
	if err != nil {
		return ServiceView{}, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if is := s.insts[instanceID]; is != nil {
		if v := is.find(name); v != nil {
			return v.view(), nil
		}
	}
	return ServiceView{}, noService(name)
}

// Route is what the forwarder needs for one service; name "" is the instance's default.
func (s *Services) Route(instanceID, name string) (ServiceRoute, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	is := s.insts[instanceID]
	if is == nil {
		return ServiceRoute{}, false
	}
	for _, v := range is.services {
		if (name == "" && v.isDefault) || (name != "" && v.name == name) {
			r := ServiceRoute{Name: v.name, Public: v.spec.Public, Desired: v.desired, Status: v.status, Port: v.spec.Port}
			if v.status == "running" && v.desired == "on" {
				r.HostPort, r.OriginKey = v.hostPort, v.originKey
			}
			return r, true
		}
	}
	return ServiceRoute{}, false
}

// Logs is one page of what a service's container printed, oldest first. Best effort, as a
// job's log is: a service with no container yet gets an empty page and a note.
func (s *Services) Logs(instanceID, rawName string, from int) (LogPage, error) {
	return s.logPage(instanceID, rawName, from, false)
}

// BuildLog is one page of what the build of a service's image printed.
func (s *Services) BuildLog(instanceID, rawName string, from int) (LogPage, error) {
	return s.logPage(instanceID, rawName, from, true)
}

func (s *Services) logPage(instanceID, rawName string, from int, build bool) (LogPage, error) {
	name, err := AssertServiceName(rawName)
	if err != nil {
		return LogPage{}, err
	}
	s.mu.Lock()
	var v *service
	if is := s.insts[instanceID]; is != nil {
		v = is.find(name)
	}
	if v == nil {
		s.mu.Unlock()
		return LogPage{}, noService(name)
	}
	buf, isBuild := v.logs, v.spec.Build != nil
	if build {
		buf = v.buildLog
	}
	s.mu.Unlock()

	switch {
	case build && !isBuild:
		return LogPage{Lines: []LogLine{}, Note: "this service runs a public image, so nothing was built"}, nil
	case build && buf == nil:
		return LogPage{Lines: []LogLine{}, Note: "this service's image has not been built yet — it is built on its first request"}, nil
	case buf == nil:
		return LogPage{Lines: []LogLine{}, Note: "this service has no machine yet, so it has produced no logs"}, nil
	}
	return buf.page(from), nil
}

// --- secrets ------------------------------------------------------------------------------

// SecretNames lists the names of an instance's secrets. Nothing returns a value.
func (s *Services) SecretNames(instanceID string) []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := []string{}
	if is := s.insts[instanceID]; is != nil {
		for k := range is.secrets {
			out = append(out, k)
		}
	}
	sort.Strings(out)
	return out
}

// SaveSecrets sets and deletes secrets on the instance. `set` maps a name to its value; `unset`
// lists names to delete. Write-only: the answer is the names that now exist. A running service
// naming a changed secret restarts with the new value.
func (s *Services) SaveSecrets(inst ServiceIdent, cfg Config, rawSet, rawUnset any) ([]string, error) {
	set := map[string]string{}
	if rawSet != nil {
		o, ok := rawSet.(map[string]any)
		if !ok {
			return nil, common.BadRequest("set must be an object of secret values")
		}
		for _, k := range sortedAnyKeys(o) {
			if _, err := AssertSecretName(k); err != nil {
				return nil, err
			}
			val, ok := o[k].(string)
			if !ok || val == "" {
				return nil, common.BadRequest(fmt.Sprintf("secret '%s' must be a non-empty string", k))
			}
			if len(val) > MaxSecretBytes {
				return nil, common.BadRequest(fmt.Sprintf("secret '%s' is larger than %d bytes", k, MaxSecretBytes))
			}
			set[k] = val
		}
	}
	var unset []string
	if rawUnset != nil {
		list, ok := rawUnset.([]any)
		if !ok {
			return nil, common.BadRequest("unset must be an array of secret names")
		}
		for _, item := range list {
			n, err := AssertSecretName(item)
			if err != nil {
				return nil, err
			}
			unset = append(unset, n)
		}
	}
	if len(set) == 0 && len(unset) == 0 {
		return nil, common.BadRequest("nothing to set or unset")
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	is := s.instance(inst.ID)
	after := map[string]bool{}
	for k := range is.secrets {
		after[k] = true
	}
	for _, k := range unset {
		delete(after, k)
	}
	for k := range set {
		after[k] = true
	}
	if len(after) > MaxSecrets {
		return nil, common.BadRequest(fmt.Sprintf("an instance may hold at most %d secrets", MaxSecrets))
	}

	changed := map[string]bool{}
	for k, val := range set {
		if old, ok := is.secrets[k]; !ok || old != val {
			changed[k] = true
		}
		is.secrets[k] = val
	}
	for _, k := range unset {
		if _, ok := is.secrets[k]; ok {
			changed[k] = true
		}
		delete(is.secrets, k)
	}
	for _, v := range is.services {
		for _, n := range v.spec.Secrets {
			if changed[n] {
				v.updatedAt = time.Now().UnixMilli()
				s.restart(inst, cfg, v)
				break
			}
		}
	}
	out := make([]string, 0, len(is.secrets))
	for k := range is.secrets {
		out = append(out, k)
	}
	sort.Strings(out)
	return out, nil
}

// --- running one --------------------------------------------------------------------------

// startPlan is everything a worker needs, read under the lock when it was started.
type startPlan struct {
	inst       ServiceIdent
	cfg        Config
	v          *service
	gen        int
	id         string
	name       string
	spec       ServiceSpec
	keyVersion int
	noCache    bool
	// old is the container this start replaces, removed before anything else.
	old string
}

// kick starts (or restarts) a service's container, under the lock. Whatever was in flight for
// it is made stale; the status says `starting` at once, so the requests that follow are told so
// rather than each asking again.
func (s *Services) kick(inst ServiceIdent, cfg Config, v *service) {
	if s.closed || v.removing {
		return
	}
	v.gen++
	if v.cancel != nil {
		v.cancel()
	}
	ctx, cancel := context.WithCancel(context.Background())
	v.cancel = cancel
	p := startPlan{
		inst: inst, cfg: cfg, v: v, gen: v.gen, id: v.id, name: v.name, spec: v.spec, keyVersion: v.keyVersion,
		old: v.container,
	}
	if v.spec.Build != nil {
		p.noCache = v.spec.Build.Nonce != v.builtNonce
	}
	v.hostPort = 0
	v.buildFailed = false
	// Not through setStatus: starting is never an event, and a retry must clear the old error.
	v.status, v.errMsg, v.updatedAt = "starting", "", time.Now().UnixMilli()
	s.used = true
	s.wg.Add(1)
	go s.run(ctx, p)
}

// advance moves a worker's service to a status, unless the worker has been superseded.
func (s *Services) advance(p startPlan, status, errMsg string) bool {
	s.mu.Lock()
	if p.v.gen != p.gen {
		s.mu.Unlock()
		return false
	}
	ev := s.setStatus(p.v, status, errMsg)
	if status == "running" {
		p.v.lastRanAt = time.Now().UnixMilli()
	}
	s.mu.Unlock()
	s.emit(p.inst, p.cfg, ev)
	return true
}

func (s *Services) labels(p startPlan) map[string]string {
	return map[string]string{labelService: p.name, labelInstance: p.inst.ID, labelScope: s.scope}
}

// machineEnv is what a service's container is started with: the definition's env, the secrets
// it names, and the platform's last so nothing of the caller's can shadow them. The host's own
// environment is never part of it.
func (s *Services) machineEnv(p startPlan, originKey string) (map[string]string, error) {
	env := map[string]string{}
	for k, val := range p.spec.Env {
		env[k] = val
	}
	if len(p.spec.Secrets) > 0 {
		s.mu.Lock()
		var secrets map[string]string
		if is := s.insts[p.inst.ID]; is != nil {
			secrets = is.secrets
		}
		var missing []string
		for _, n := range p.spec.Secrets {
			val, ok := secrets[n]
			if !ok {
				missing = append(missing, n)
				continue
			}
			env[n] = val
		}
		s.mu.Unlock()
		if len(missing) > 0 {
			plural := "s"
			if len(missing) == 1 {
				plural = ""
			}
			return nil, fmt.Errorf("secret%s not set: %s", plural, strings.Join(missing, ", "))
		}
	}
	if p.spec.Blob != "" {
		store := strings.TrimSpace(p.cfg.BlobStore)
		if store == "" {
			return nil, errors.New("this service has blob access but the instance's blobStore is not set")
		}
		// The two variables a job gets (blobjob.go), and as there the token bounds nothing:
		// this data plane is dev-open, so `read` and `write` are the same access locally.
		env["AE_BLOB_TOKEN"] = "dev-service-token"
		if s.origin != "" {
			env["AE_BLOB_URL"] = s.origin + "/v1/blob/" + url.PathEscape(store)
		}
	}
	env[reservedPortVar] = strconv.Itoa(p.spec.Port)
	env["AE_SERVICE"] = p.name
	env["AE_ORIGIN_AUTH"] = originKey
	return env, nil
}

// run brings one service up: remove what it replaces, build if it is built, start, and wait for
// it to be ready. Every step checks that this is still the start that is wanted.
func (s *Services) run(ctx context.Context, p startPlan) {
	defer s.wg.Done()
	bg := context.Background()

	// Once per process, before the first container: an emulator that was killed could not
	// remove its services, and they are still holding their names and ports.
	s.sweep.Do(func() {
		if err := s.runner.RemoveScope(bg, s.scope); err != nil {
			log.Printf("[container] could not clear services left by an earlier run: %v", err)
		}
	})

	if p.old != "" {
		if err := s.runner.Remove(bg, p.old); err != nil {
			s.advance(p, "failed", "the previous container could not be removed: "+trunc(err.Error(), 300))
			return
		}
		s.mu.Lock()
		if p.v.container == p.old {
			p.v.container = ""
		}
		s.mu.Unlock()
	}

	image := p.spec.Image
	if p.spec.Build != nil {
		if !s.advance(p, "building", "") {
			return
		}
		buf := newLogBuffer()
		buf.what = "build"
		s.mu.Lock()
		if p.v.gen == p.gen {
			p.v.buildLog = buf
		}
		s.mu.Unlock()
		image = serviceContainerPrefix + p.name + ":" + strings.ReplaceAll(p.id, "-", "")[:12]
		out := buf.writer("stdout")
		err := s.runner.Build(ctx, ServiceBuildSpec{
			Tag: image, Dockerfile: p.spec.Build.Dockerfile, NoCache: p.noCache, Labels: s.labels(p), Out: out,
		})
		closeWriter(out)
		if ctx.Err() != nil {
			return
		}
		if err != nil {
			s.mu.Lock()
			if p.v.gen == p.gen {
				p.v.buildFailed = true
			}
			s.mu.Unlock()
			s.advance(p, "failed", "the image could not be built ("+trunc(err.Error(), 200)+") — see its build log")
			return
		}
		s.mu.Lock()
		if p.v.gen == p.gen {
			p.v.builtNonce = p.spec.Build.Nonce
		}
		s.mu.Unlock()
	}

	originKey := s.originAuth(p.id, p.keyVersion)
	env, err := s.machineEnv(p, originKey)
	if err != nil {
		s.advance(p, "failed", err.Error())
		return
	}
	if !s.advance(p, "starting", "") {
		return
	}

	size := Sizes[p.spec.Size]
	cname := serviceContainerPrefix + p.name + "-" + strings.ReplaceAll(common.UUID(), "-", "")[:10]
	port, err := s.runner.Start(ctx, ServiceRunSpec{
		Name: cname, Image: image, Cmd: p.spec.Cmd, Env: env, Port: p.spec.Port,
		MemoryMB: size.MemoryMB, CPUs: size.CPUs, Labels: s.labels(p),
	})
	if err != nil {
		if ctx.Err() == nil {
			s.advance(p, "failed", trunc(err.Error(), 300))
		} else if !errors.Is(err, context.Canceled) {
			// Superseded, and the runner could not clean up after itself: nobody is waiting
			// on this start any more, so the log is the only place left to say so.
			log.Printf("[container] service %s: %v", p.name, err)
		}
		return
	}

	logs := newLogBuffer()
	logs.what = "service"
	s.mu.Lock()
	if p.v.gen != p.gen {
		s.mu.Unlock()
		// Superseded while docker was starting it: this container is nobody's.
		if err := s.runner.Remove(bg, cname); err != nil {
			log.Printf("[container] service %s: container %s could not be removed and may still be running: %v", p.name, cname, err)
		}
		return
	}
	p.v.container, p.v.originKey, p.v.logs = cname, originKey, logs
	s.mu.Unlock()

	logsDone := make(chan struct{})
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		defer close(logsDone)
		stdout, stderr := logs.writer("stdout"), logs.writer("stderr")
		defer closeWriter(stdout)
		defer closeWriter(stderr)
		if err := s.runner.Logs(ctx, cname, stdout, stderr); err != nil {
			logs.add("stderr", "[emulator] log capture stopped: "+trunc(err.Error(), 200))
		}
	}()

	reason, exited := s.awaitReady(ctx, p, cname, port)
	if ctx.Err() != nil {
		return
	}
	if reason != "" {
		// Not left running: a container that failed its check is removed, and its output is
		// kept in the log buffer, which is where the reason is.
		s.mu.Lock()
		current := p.v.gen == p.gen
		s.mu.Unlock()
		if !current {
			return
		}
		if exited {
			// What it printed on the way down is the whole explanation, and it goes with the
			// container: let the capture finish reading before removing it.
			select {
			case <-logsDone:
			case <-time.After(3 * time.Second):
			}
		}
		if err := s.runner.Remove(bg, cname); err != nil {
			reason += " (and its container could not be removed: " + trunc(err.Error(), 200) + ")"
		} else {
			s.mu.Lock()
			if p.v.container == cname {
				p.v.container = ""
			}
			s.mu.Unlock()
		}
		s.advance(p, "failed", reason)
		return
	}

	s.mu.Lock()
	if p.v.gen == p.gen {
		p.v.hostPort = port
	}
	s.mu.Unlock()
	if s.advance(p, "running", "") {
		log.Printf("[container] service %s of %s is running — container %s on 127.0.0.1:%d", p.name, p.inst.Name, cname, port)
	}
}

// awaitReady waits for a started container to take requests: `health.path` answering 2xx, or
// without one its port accepting a connection. It returns "" when ready, or why it is not, and
// whether that is because the container exited.
func (s *Services) awaitReady(ctx context.Context, p startPlan, cname string, port int) (reason string, exited bool) {
	deadline := time.Now().Add(s.StartupLimit)
	for {
		// Port 0 is a container that was gone before its port could be read.
		if port > 0 && probeReady(ctx, port, p.spec.HealthPath) {
			return "", false
		}
		if ctx.Err() != nil {
			return "", false
		}
		if running, err := s.runner.Running(ctx, cname); err == nil && !running {
			return fmt.Sprintf("the machine keeps stopping — check that the image starts a server on port %d and stays running", p.spec.Port), true
		}
		if time.Now().After(deadline) {
			if p.spec.HealthPath != "" {
				return fmt.Sprintf("the service has not answered %s on port %d with a 2xx", p.spec.HealthPath, p.spec.Port), false
			}
			return fmt.Sprintf("nothing is listening on port %d", p.spec.Port), false
		}
		select {
		case <-ctx.Done():
			return "", false
		case <-time.After(s.ReadyPoll):
		}
	}
}

var probeClient = &http.Client{
	Timeout: 3 * time.Second,
	// A redirect is not a 2xx, and following one could leave the container.
	CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
}

// probeReady makes one readiness check against a container's published port.
//
// WITHOUT A HEALTH PATH THE CHECK IS "THE PORT ACCEPTS A CONNECTION", AND THAT NEEDS CARE HERE.
// Docker publishes a port through a proxy that accepts the connection itself and only then
// dials the container — so a connect succeeds the instant the container exists, listening or
// not, and the proxy hangs up a moment later. A connection that is still open after a short
// wait is one the container itself accepted.
func probeReady(ctx context.Context, port int, healthPath string) bool {
	addr := net.JoinHostPort("127.0.0.1", strconv.Itoa(port))
	if healthPath != "" {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+addr+healthPath, nil)
		if err != nil {
			return false
		}
		res, err := probeClient.Do(req)
		if err != nil {
			return false
		}
		_, _ = io.Copy(io.Discard, io.LimitReader(res.Body, 64*1024))
		res.Body.Close()
		return res.StatusCode >= 200 && res.StatusCode < 300
	}
	d := net.Dialer{Timeout: 2 * time.Second}
	conn, err := d.DialContext(ctx, "tcp", addr)
	if err != nil {
		return false
	}
	defer conn.Close()
	_ = conn.SetReadDeadline(time.Now().Add(250 * time.Millisecond))
	var one [1]byte
	_, err = conn.Read(one[:])
	if err == nil {
		return true // it spoke first
	}
	var ne net.Error
	return errors.As(err, &ne) && ne.Timeout()
}

// MarkDown is called when a request could not reach a running service. If its container is
// gone the service is failed, so the next caller is told so instead of getting a 502 each time.
func (s *Services) MarkDown(inst ServiceIdent, cfg Config, name string) {
	s.mu.Lock()
	var v *service
	if is := s.insts[inst.ID]; is != nil {
		v = is.find(name)
	}
	if v == nil || v.status != "running" || v.container == "" {
		s.mu.Unlock()
		return
	}
	cname, gen, port := v.container, v.gen, v.spec.Port
	s.mu.Unlock()

	running, err := s.runner.Running(context.Background(), cname)
	if err != nil || running {
		return
	}
	s.mu.Lock()
	if v.gen != gen {
		s.mu.Unlock()
		return
	}
	v.lastRanAt = time.Now().UnixMilli()
	ev := s.setStatus(v, "failed", fmt.Sprintf("the machine keeps stopping — check that the image starts a server on port %d and stays running", port))
	take := s.detach(v)
	s.mu.Unlock()
	s.emit(inst, cfg, ev)
	if err := take(); err != nil {
		log.Printf("[container] service %s: its exited container %s could not be removed: %v", name, cname, err)
	}
}

// --- teardown -----------------------------------------------------------------------------

// Drop removes an instance's services and their containers — the local equivalent of deleting
// an instance, where the hosted service destroys the machines first.
func (s *Services) Drop(instanceID string) error {
	s.mu.Lock()
	is := s.insts[instanceID]
	delete(s.insts, instanceID)
	var takes []func() error
	if is != nil {
		for _, v := range is.services {
			takes = append(takes, s.detach(v))
		}
	}
	s.mu.Unlock()
	var errs []error
	for _, take := range takes {
		if err := take(); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// Close removes every container this store started. Called when the emulator stops: a service
// that outlived the process would hold its port with nothing left to forward to it or stop it.
func (s *Services) Close() error {
	s.mu.Lock()
	s.closed = true
	used := s.used
	var takes []func() error
	for _, is := range s.insts {
		for _, v := range is.services {
			takes = append(takes, s.detach(v))
		}
	}
	s.mu.Unlock()
	var errs []error
	for _, take := range takes {
		if err := take(); err != nil {
			errs = append(errs, err)
		}
	}
	// Workers that were mid-start end here, each removing what it had started.
	s.wg.Wait()
	if used {
		// The last word: anything a start left behind in the instant it was interrupted.
		if err := s.runner.RemoveScope(context.Background(), s.scope); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

func closeWriter(w io.Writer) {
	if c, ok := w.(io.Closer); ok {
		_ = c.Close()
	}
}
