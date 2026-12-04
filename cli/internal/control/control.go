// Package control is the emulator's control plane: the registry of service instances
// (search / channel / datastore / auth) and minted API keys for the single local dev org.
// It lives in memory and is persisted to a small JSON file so instances and keys
// survive a restart. Instances auto-create on first
// data-plane use so `altengine dev` followed by a request to /v1/datastore/myapp
// just works with no setup.
package control

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/altlimit/altengine/cli/internal/common"
)

// Instance is one service instance owned by the dev org.
type Instance struct {
	ID        string
	Service   string // search | channel | datastore | auth
	Name      string
	CreatedAt int64
	Secret    string // channel / auth JWT signing secret

	// config is copy-on-write: a change swaps in a new map and never writes into the old one,
	// so a map Config() returned stays valid and unchanging while requests read it — a shared
	// map written by a save would crash the process with a concurrent map read and write.
	config atomic.Pointer[map[string]any]
}

// instanceWire is Instance's JSON shape, on disk and over the admin API.
type instanceWire struct {
	ID        string         `json:"id"`
	Service   string         `json:"service"`
	Name      string         `json:"name"`
	CreatedAt int64          `json:"created_at"`
	Config    map[string]any `json:"config"`
	Secret    string         `json:"secret,omitempty"`
}

func newInstance(service, name string) *Instance {
	in := &Instance{ID: common.UUID(), Service: service, Name: name, CreatedAt: nowMS()}
	in.setConfig(defaultConfig(service))
	if needsSecret(service) {
		in.Secret = common.RandID(32)
	}
	return in
}

// Config returns the instance's current config. It is a snapshot shared with other readers:
// read it freely, never write to it — change config through the Registry.
func (in *Instance) Config() map[string]any {
	if p := in.config.Load(); p != nil {
		return *p
	}
	return nil
}

func (in *Instance) setConfig(m map[string]any) { in.config.Store(&m) }

func (in *Instance) MarshalJSON() ([]byte, error) {
	return json.Marshal(instanceWire{ID: in.ID, Service: in.Service, Name: in.Name, CreatedAt: in.CreatedAt, Config: in.Config(), Secret: in.Secret})
}

func (in *Instance) UnmarshalJSON(b []byte) error {
	var w instanceWire
	if err := json.Unmarshal(b, &w); err != nil {
		return err
	}
	in.ID, in.Service, in.Name, in.CreatedAt, in.Secret = w.ID, w.Service, w.Name, w.CreatedAt, w.Secret
	in.setConfig(w.Config)
	return nil
}

// APIKey is a minted key's metadata. The plaintext is returned once at creation and
// registered with auth.Store; only metadata is retained here.
type APIKey struct {
	ID         string            `json:"id"`
	Name       string            `json:"name"`
	Prefix     string            `json:"prefix"`
	Grants     map[string]string `json:"grants"`
	CreatedAt  int64             `json:"created_at"`
	LastUsedAt *int64            `json:"last_used_at"`
}

type persisted struct {
	Instances []*Instance `json:"instances"`
	Keys      []*APIKey   `json:"api_keys"`
}

// Registry is the control-plane store.
type Registry struct {
	mu    sync.RWMutex
	insts map[string]*Instance // key: service + "/" + name
	keys  map[string]*APIKey   // key: id
	path  string               // persistence file ("" = memory only)
	drops map[string][]func(instanceID string)
	// guards refuse a delete before anything is dropped: a blob instance a mailbox keeps its files in.
	guards map[string][]func(instanceID string) error

	validators map[string][]func(in *Instance, next, before map[string]any) error
	saved      map[string][]func(in *Instance, before map[string]any)
}

func nowMS() int64 { return time.Now().UnixMilli() }

// NowMS returns the current time in unix milliseconds (exported for other packages).
func NowMS() int64 { return nowMS() }

// New loads (or initializes) a registry. dir "" means in-memory only.
func New(dir string) (*Registry, error) {
	r := &Registry{
		insts:      map[string]*Instance{},
		keys:       map[string]*APIKey{},
		drops:      map[string][]func(string){},
		guards:     map[string][]func(string) error{},
		validators: map[string][]func(*Instance, map[string]any, map[string]any) error{},
		saved:      map[string][]func(*Instance, map[string]any){},
	}
	if dir == "" {
		return r, nil
	}
	if err := common.PrepareDataDir(dir); err != nil {
		return nil, err
	}
	r.path = filepath.Join(dir, "control.json")
	data, err := os.ReadFile(r.path)
	if errors.Is(err, fs.ErrNotExist) {
		// Written now, not at the first instance: control.json is what marks this directory as
		// the emulator's, and --reset refuses a directory without one. A run that created
		// nothing would otherwise leave a directory the next `--reset` will not touch.
		if err := r.save(); err != nil {
			return nil, err
		}
		return r, nil
	}
	if err != nil {
		return nil, fmt.Errorf("reading %s: %w", r.path, err)
	}
	// It holds signing secrets; a file an older version wrote world-readable is tightened now
	// rather than at the next save.
	_ = os.Chmod(r.path, common.DataFilePerm)
	// A file that does not parse is refused, never treated as empty: the next save would write
	// an empty registry over it, and every instance's data on disk would lose the only record
	// of which instance it belongs to.
	var p persisted
	if err := json.Unmarshal(data, &p); err != nil {
		return nil, fmt.Errorf("%s is not a valid registry (%v); repair it or move it aside to start with an empty one", r.path, err)
	}
	for _, in := range p.Instances {
		in.setConfig(migrateRateLimits(in.Config()))
		r.insts[in.Service+"/"+in.Name] = in
	}
	for _, k := range p.Keys {
		r.keys[k.ID] = k
	}
	return r, nil
}

// save persists the registry under the caller's lock. A failure is logged rather than failing
// the request that triggered it — the change is still live in memory and the next save retries —
// and the write is atomic, so a failure leaves the previous file intact.
func (r *Registry) save() error {
	if r.path == "" {
		return nil
	}
	p := persisted{}
	for _, in := range r.insts {
		p.Instances = append(p.Instances, in)
	}
	for _, k := range r.keys {
		p.Keys = append(p.Keys, k)
	}
	data, err := json.MarshalIndent(p, "", "  ")
	if err == nil {
		err = common.WriteFileAtomic(r.path, data, common.DataFilePerm)
	}
	if err != nil {
		log.Printf("control: saving %s: %v", r.path, err)
	}
	return err
}

// Services is every service the emulator knows how to hold instances for.
//
// It exists so that adding one is a single edit. The dev-open grant map used to carry its own
// copy of this list, and when the container service landed nobody added it there — so every
// container call in the emulator's DEFAULT mode answered 403, which reads as a broken emulator
// rather than a missing line in an auth file. A test asserts dev-open covers all of these.
var Services = []string{"search", "datastore", "channel", "auth", "functions", "blob", "container", "mailbox", "tasks"}

// needsSecret reports whether a service signs tokens with a per-instance secret: channel
// subscriber tokens and auth end-user identity tokens.
func needsSecret(service string) bool { return service == "channel" || service == "auth" }

// rateLimitKeys are the per-instance rate-limit fields. Unset is null, as hosted: a limit is a
// positive integer or absent.
var rateLimitKeys = []string{"rateLimit", "publishRateLimit", "connectRateLimit"}

// migrateRateLimits turns the 0 older emulators stored for "no limit" into null — how the hosted
// service spells it, and the only "unset" the config validation accepts.
func migrateRateLimits(cfg map[string]any) map[string]any {
	out := make(map[string]any, len(cfg))
	for k, v := range cfg {
		out[k] = v
	}
	for _, k := range rateLimitKeys {
		if n, ok := out[k].(float64); ok && n == 0 {
			out[k] = nil
		}
	}
	return out
}

func defaultConfig(service string) map[string]any {
	switch service {
	case "search":
		return map[string]any{"rateLimit": nil, "stemming": true}
	case "datastore":
		return map[string]any{"rateLimit": nil, "autoId": "uuid", "autoIndex": true}
	case "channel":
		return map[string]any{"presence": false, "publishRateLimit": nil, "connectRateLimit": nil}
	case "functions":
		// Stored versions kept per function; the active one is always kept on top of this.
		// defaultFunction answers every path no function is named for; nil means those 404.
		return map[string]any{"keepVersions": 3, "defaultFunction": nil}
	case "blob":
		// defaultPublic is FALSE on purpose: the failure mode of getting it wrong in the other
		// direction is publishing something nobody meant to publish.
		return map[string]any{"maxObjectBytes": 104857600, "defaultPublic": false}
	case "container":
		// allowedImages is EMPTY on purpose — a new instance runs nothing until someone says
		// what it may run. See internal/container.
		// The service bounds are seeded too, so reading the config shows what a deploy is held to.
		return map[string]any{
			"allowedImages":         []any{},
			"maxTimeoutMs":          300000,
			"maxConcurrent":         2,
			"maxJobCostUsd":         1,
			"maxServices":           1,
			"maxServicesMonthlyUsd": 35,
			"allowDockerfiles":      false,
		}
	case "tasks":
		// Queues are not config: they are created and changed through their own routes. A finished
		// task's record — and with it its name — is kept seven days.
		return map[string]any{"rateLimit": nil, "region": "auto", "retentionDays": 7}
	case "mailbox":
		// `{settings, routes}`, fully defaulted as hosted returns it (internal/mailbox owns the
		// rules; this is only the seed). Every address is accepted, mail is sent only in reply
		// to authenticated senders, and everything expires after seven days.
		return map[string]any{
			"settings": map[string]any{
				"rateLimit": nil, "region": "auto", "acceptMode": "any", "inboundDailyCap": 5000,
				"retentionDays": 7, "sendMode": "reply", "dailySendCap": nil, "keepRaw": false, "keepAttachments": true,
			},
			"routes": []any{},
		}
	case "auth":
		// The seed blob an auth instance starts with. Every key is optional — the auth
		// service defaults anything missing — so this is what the console pre-populates,
		// not the source of truth for defaults.
		return map[string]any{
			"allowSignup":         true,
			"accessTokenTtl":      3600,
			"refreshTokenTtl":     2592000,
			"passwordlessEnabled": false,
			"passwordlessCodeTtl": 600,
			"passkeysEnabled":     false,
			"totpEnabled":         false,
			"captchaEnabled":      false,
			"signup": map[string]any{
				"identityField": "email",
				"fields":        []any{map[string]any{"key": "email", "type": "email", "required": true}},
			},
			"access": map[string]any{},
		}
	}
	return map[string]any{}
}

// GetOrCreate returns the instance for (service, name), auto-creating it if absent.
func (r *Registry) GetOrCreate(service, name string) *Instance {
	r.mu.Lock()
	defer r.mu.Unlock()
	key := service + "/" + name
	if in, ok := r.insts[key]; ok {
		return in
	}
	in := newInstance(service, name)
	r.insts[key] = in
	r.save()
	return in
}

// Get returns the instance for (service, name), or nil.
func (r *Registry) Get(service, name string) *Instance {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.insts[service+"/"+name]
}

// GetByID returns the instance with the given id, or nil.
func (r *Registry) GetByID(service, id string) *Instance {
	r.mu.RLock()
	defer r.mu.RUnlock()
	for _, in := range r.insts {
		if in.Service == service && in.ID == id {
			return in
		}
	}
	return nil
}

// List returns instances of a service, newest first.
func (r *Registry) List(service string) []*Instance {
	r.mu.RLock()
	defer r.mu.RUnlock()
	var out []*Instance
	for _, in := range r.insts {
		if in.Service == service {
			out = append(out, in)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].CreatedAt > out[j].CreatedAt })
	return out
}

// Create explicitly creates an instance, erroring if the name is taken.
func (r *Registry) Create(service, name string) (*Instance, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	key := service + "/" + name
	if _, ok := r.insts[key]; ok {
		return nil, common.AlreadyExists("instance already exists")
	}
	in := newInstance(service, name)
	r.insts[key] = in
	r.save()
	return in, nil
}

// placedRegion names the services whose region is chosen when the instance is created and
// cannot be changed afterwards — hosted, each such instance's data lives in one place, put
// there at creation (a container's job watcher, by its first job) — and the config field that
// holds it. Locally a region changes nothing; the rule is kept so a config that saves here
// saves there.
var placedRegion = map[string]string{"auth": "settings.region", "blob": "config.region", "container": "config.region", "mailbox": "settings.region", "tasks": "region"}

// RegionAtCreate reports whether service takes its region at creation (and only then).
func RegionAtCreate(service string) bool { return placedRegion[service] != "" }

// regionIn reads the region a service's config holds, "auto" when it holds none. Auth settings
// may sit under `settings` or at the top level, read in that order.
func regionIn(service string, cfg map[string]any) string {
	v := cfg["region"]
	if service == "mailbox" {
		// A mailbox keeps every scalar in `settings`; a top-level region means nothing to it.
		v = nil
	}
	if service == "auth" || service == "mailbox" {
		if s, ok := cfg["settings"].(map[string]any); ok {
			if sv, ok := s["region"]; ok {
				v = sv
			}
		}
	}
	if s, ok := v.(string); ok && s != "" {
		return s
	}
	return "auto"
}

// CreatePlaced is Create with a region. Only a service that takes its region at creation
// accepts one other than "auto"; every other service sets region through its config.
func (r *Registry) CreatePlaced(service, name string, region any) (*Instance, error) {
	reg := "auto"
	if region != nil {
		if err := common.CheckRegion(map[string]any{"region": region}); err != nil {
			return nil, common.BadRequest("region must be one of: " + strings.Join(common.Regions, ", "))
		}
		reg = region.(string)
	}
	if reg != "auto" && !RegionAtCreate(service) {
		return nil, common.BadRequest(fmt.Sprintf("region is not set at creation for %s — set it afterwards with patch_instance_config", service))
	}
	in, err := r.Create(service, name)
	if err != nil || reg == "auto" {
		return in, err
	}
	cfg := r.ConfigSnapshot(in)
	if s, ok := cfg["settings"].(map[string]any); ok && (service == "auth" || service == "mailbox") {
		ns := make(map[string]any, len(s)+1)
		for k, v := range s {
			ns[k] = v
		}
		ns["region"] = reg
		cfg["settings"] = ns
	} else {
		cfg["region"] = reg
	}
	r.mu.Lock()
	in.setConfig(cfg)
	r.save()
	r.mu.Unlock()
	return in, nil
}

// SetConfig replaces an instance's config (shallow merge of provided keys). The merge is built
// in a new map and swapped in: readers holding the old one keep a consistent snapshot.
func (r *Registry) SetConfig(in *Instance, cfg map[string]any) {
	r.mu.Lock()
	defer r.mu.Unlock()
	cur := in.Config()
	next := make(map[string]any, len(cur)+len(cfg))
	for k, v := range cur {
		next[k] = v
	}
	for k, v := range cfg {
		next[k] = v
	}
	in.setConfig(next)
	r.save()
}

// OnDelete registers what drops one instance's DATA for a service — its databases, its files —
// called by DeleteInstance before the instance row goes.
//
// Services register their own because only they know where their data lives, and it is a hook
// rather than a switch in DeleteInstance so that a service is torn down by the package that
// created it. A service with nothing on disk registers nothing.
func (r *Registry) OnDelete(service string, drop func(instanceID string)) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.drops[service] = append(r.drops[service], drop)
}

// OnBeforeDelete registers a check that can refuse deleting one of a service's instances — one
// another service still depends on. Checked by DeleteInstanceChecked, before anything is dropped.
func (r *Registry) OnBeforeDelete(service string, check func(instanceID string) error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.guards[service] = append(r.guards[service], check)
}

// DeleteInstanceChecked is DeleteInstance after every OnBeforeDelete check has passed. Every
// surface that deletes an instance calls this one.
func (r *Registry) DeleteInstanceChecked(service, id string) (bool, error) {
	r.mu.RLock()
	guards := append([]func(string) error{}, r.guards[service]...)
	r.mu.RUnlock()
	for _, g := range guards {
		if err := g(id); err != nil {
			return false, err
		}
	}
	return r.DeleteInstance(service, id), nil
}

// ConfigSnapshot returns a shallow copy of an instance's config, which — unlike Config() — the
// caller may write to.
func (r *Registry) ConfigSnapshot(in *Instance) map[string]any {
	cur := in.Config()
	out := make(map[string]any, len(cur))
	for k, v := range cur {
		out[k] = v
	}
	return out
}

// OnValidateConfig registers a check a service's config must pass before SaveConfig writes it.
func (r *Registry) OnValidateConfig(service string, check func(cfg map[string]any) error) {
	r.OnValidateConfigChange(service, func(next, _ map[string]any) error { return check(next) })
}

// OnValidateConfigChange registers a check that also sees the config being replaced (`before`),
// for a rule that holds only what a save changes — auth's grandfathered rule filters.
func (r *Registry) OnValidateConfigChange(service string, check func(next, before map[string]any) error) {
	r.OnValidateInstanceConfig(service, func(_ *Instance, next, before map[string]any) error { return check(next, before) })
}

// OnValidateInstanceConfig registers a check that needs to know WHICH instance is being saved —
// a functions `defaultFunction` must name a function that instance has deployed.
func (r *Registry) OnValidateInstanceConfig(service string, check func(in *Instance, next, before map[string]any) error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.validators[service] = append(r.validators[service], check)
}

// OnConfigSaved registers what a service does after its config changes — `before` is the config
// as it was. Pruning versions when retention is lowered is the case it exists for.
func (r *Registry) OnConfigSaved(service string, fn func(in *Instance, before map[string]any)) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.saved[service] = append(r.saved[service], fn)
}

// SaveConfig is MCP's patch: it merges `changes` onto the instance's config (top level only, as
// hosted) and writes the result through ReplaceConfig.
func (r *Registry) SaveConfig(in *Instance, changes map[string]any) error {
	merged := r.ConfigSnapshot(in)
	for k, v := range changes {
		merged[k] = v
	}
	return r.ReplaceConfig(in, merged)
}

// ReplaceConfig is the one config write every surface ends in, and the console's PUT calls it
// directly: `cfg` becomes the whole config, as it does hosted — a key it leaves out is gone, and
// the service reads its default. A result a service's validator rejects writes nothing; after a
// write, the service's after-save hooks run.
func (r *Registry) ReplaceConfig(in *Instance, cfg map[string]any) error {
	if cfg == nil {
		return common.BadRequest("config must be an object")
	}
	before := r.ConfigSnapshot(in)
	r.mu.RLock()
	checks := append([]func(*Instance, map[string]any, map[string]any) error{}, r.validators[in.Service]...)
	hooks := append([]func(*Instance, map[string]any){}, r.saved[in.Service]...)
	r.mu.RUnlock()

	next := make(map[string]any, len(cfg))
	for k, v := range cfg {
		next[k] = v
	}
	for _, check := range checks {
		if err := check(in, next, before); err != nil {
			return err
		}
	}
	if field := placedRegion[in.Service]; field != "" {
		if was := regionIn(in.Service, before); regionIn(in.Service, next) != was {
			return common.BadRequest(fmt.Sprintf("%s is chosen when the instance is created and cannot be changed (it is '%s')", field, was))
		}
	}
	r.mu.Lock()
	in.setConfig(next)
	r.save()
	r.mu.Unlock()
	for _, hook := range hooks {
		hook(in, before)
	}
	return nil
}

// ResolveAddressed finds the instance a public address names, and the version it asks for (0 for
// the live one). `label` is the instance segment of a public path — the local stand-in for a
// tenant hostname — so `myapp--v3` is version 3 of `myapp`. Hosted no slug may contain `--`; here
// instance names are free-form, so the versioned reading wins only when its base instance exists.
func (r *Registry) ResolveAddressed(service, label string) (*Instance, int) {
	if base, v, ok := common.ParseVersionedName(label); ok {
		if in := r.Get(service, base); in != nil {
			return in, v
		}
	}
	return r.Get(service, label), 0
}

// DeleteInstance removes an instance AND the data it holds. The console and the MCP tool both
// call this, so "deleted" means the same thing whichever surface asked.
//
// Data first, identity last: the instance row is the only handle on where that data lives, so a
// failure part-way leaves files an operator can still find rather than orphans nothing names.
func (r *Registry) DeleteInstance(service, id string) bool {
	r.mu.RLock()
	var found *Instance
	for _, in := range r.insts {
		if in.Service == service && in.ID == id {
			found = in
			break
		}
	}
	drops := append([]func(string){}, r.drops[service]...)
	r.mu.RUnlock()
	if found == nil {
		return false
	}
	for _, drop := range drops {
		drop(found.ID)
	}
	return r.Delete(service, id)
}

// Delete removes an instance by service+id, leaving its data alone. Returns whether it existed.
// Prefer DeleteInstance — this is the identity half of it.
func (r *Registry) Delete(service, id string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	for key, in := range r.insts {
		if in.Service == service && in.ID == id {
			delete(r.insts, key)
			r.save()
			return true
		}
	}
	return false
}

// --- API keys ---

// AddKey stores minted key metadata.
func (r *Registry) AddKey(k *APIKey) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.keys[k.ID] = k
	r.save()
}

// ListKeys returns all key metadata, newest first.
func (r *Registry) ListKeys() []*APIKey {
	r.mu.RLock()
	defer r.mu.RUnlock()
	var out []*APIKey
	for _, k := range r.keys {
		out = append(out, k)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].CreatedAt > out[j].CreatedAt })
	return out
}

// DeleteKey removes key metadata by id, returning it (for auth revocation) or nil.
func (r *Registry) DeleteKey(id string) *APIKey {
	r.mu.Lock()
	defer r.mu.Unlock()
	k := r.keys[id]
	if k != nil {
		delete(r.keys, id)
		r.save()
	}
	return k
}
