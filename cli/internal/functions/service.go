// Package functions emulates the altengine functions service: sandboxed JavaScript,
// deployed as one bundled ES module and invoked over HTTP, with capability-scoped access
// to the other services and nothing else.
//
// # WHAT IS FAITHFUL, AND WHAT IS NOT
//
// Faithful: the deploy API, the capability model (a function reaches only the services
// and instances its grants name), the two secret exposures, the outbound allowlist and
// its SSRF refusals, CORS, and the shape of `env` and of `export default { fetch }`.
// Code you deploy here runs there.
//
// NOT faithful, and deliberately: this is not a security sandbox. Hosted, tenant code runs
// in a hard sandbox with no ambient capabilities at all. Here it runs in an embedded
// JS interpreter inside the emulator process, because the point of running locally is to
// see your own code work — not to defend the machine against it. Never point this at code
// you would not run yourself, and never expose the emulator beyond localhost.
//
// The interpreter is ES2020-era and single-threaded. Anything relying on a real Workers
// runtime detail (streaming bodies, WebSocket upgrades, precise timer semantics) is worth
// checking against a real deploy before trusting it.
package functions

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/altlimit/altengine/cli/internal/common"
)

// Limits mirror the hosted service so a bundle that is refused there is refused here.
const (
	MaxCodeBytes = 5 << 20 // 5 MiB, same as hosted
	// The biggest REQUEST body a deployed function may receive. Nothing to do with the
	// code limit above, which it used to share — a function that accepts an uploaded file
	// inline is not a function with a big bundle, and reading a request through the code
	// limit truncated it at 1 MiB.
	MaxRequestBytes = 32 << 20 // 32 MiB, same as hosted
	// A request body that does not declare its length is taken up to this, as hosted.
	MaxUndeclaredRequestBytes = 1 << 20
	// The biggest RESPONSE body a function may return, as hosted. Larger files belong in blob
	// storage, handed out by a signed URL.
	MaxResponseBytes = 32 << 20
	// Stored versions kept per function, from the instance's `keepVersions` setting. The active
	// version is always kept on top of it, however old.
	DefaultKeepVersions = 3
	MaxKeepVersions     = 50
	MaxSecrets          = 32
	MaxSecretSize       = 4096
	DefaultCPUMs        = 50
	MaxCPUMs            = 30000
	DefaultSubReq       = 50
	MaxSubReq           = 1000
)

var (
	fnNameRe     = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,62}$`)
	secretNameRe = regexp.MustCompile(`^[A-Z][A-Z0-9_]{0,63}$`)
	// A hostname, optionally with a leading "*." for subdomains. No scheme, no path.
	hostRe = regexp.MustCompile(`^(\*\.)?[a-z0-9]([a-z0-9-]*[a-z0-9])?(\.[a-z0-9]([a-z0-9-]*[a-z0-9])?)+$`)
)

// Function is one deployed entry point.
type Function struct {
	Name          string            `json:"name"`
	Grants        map[string]string `json:"grants"`
	ActiveVersion int               `json:"activeVersion"`
	CPUMs         int               `json:"cpuMs"`
	SubRequests   int               `json:"subRequests"`
	// Five-field UTC cron expressions. A LIST because one expression cannot express every
	// schedule: hour and day-of-week are ANDed within an expression, so "09:00 weekdays
	// AND 12:00 Saturday" is genuinely two.
	Schedules []string `json:"schedules,omitempty"`
}

// Version is one immutable deploy of one function.
type Version struct {
	Version   int    `json:"version"`
	SizeBytes int    `json:"size_bytes"`
	SHA256    string `json:"sha256"`
	CreatedAt int64  `json:"created_at"`
}

// Secret carries its exposure. Hosted, an `egress` secret exists ONLY inside the outbound
// proxy and never enters the sandbox; the same split is enforced here so a function that
// works locally is not relying on a value it will not be given in production.
//
// An egress secret also says where it may go: Hosts (allowlist syntax) and, optionally, the
// one QueryParam it may be placed in. Hosts is nil only on a secret stored before binding
// existed, which keeps expanding into headers toward any allowlisted host until it is bound.
type Secret struct {
	Value      string   `json:"value"`
	Egress     bool     `json:"egress"`
	Hosts      []string `json:"hosts,omitempty"`
	QueryParam string   `json:"queryParam,omitempty"`
}

// MaxSecretHosts caps the hosts one egress secret may name, as hosted.
const MaxSecretHosts = 10

var queryParamRe = regexp.MustCompile(`^[A-Za-z0-9_.\-]{1,64}$`)

// Config is the per-instance settings blob, mirroring the hosted `instance_config` rows.
type Config struct {
	Functions    []*Function          `json:"functions"`
	AllowedHosts []string             `json:"allowedHosts"`
	CORSOrigins  []string             `json:"corsOrigins"`
	Secrets      map[string]Secret    `json:"secrets"`
	Versions     map[string][]Version `json:"versions"` // fn name -> history, newest last
}

// Store holds deployed code and per-instance config. Code lives on disk when the emulator
// was given a data dir, so a restart does not lose a deploy; in memory otherwise.
type Store struct {
	mu      sync.RWMutex
	dataDir string
	configs map[string]*Config           // instance id -> config
	code    map[string]map[string]string // instance id -> "fn@version" -> source
}

// NewStore builds the store, loading anything previously persisted. It fails rather than start
// empty when the persisted state exists but cannot be read.
func NewStore(dataDir string) (*Store, error) {
	s := &Store{dataDir: dataDir, configs: map[string]*Config{}, code: map[string]map[string]string{}}
	if dataDir != "" {
		if err := os.MkdirAll(s.dir(), common.DataDirPerm); err != nil {
			return nil, err
		}
		if err := s.load(); err != nil {
			return nil, err
		}
	}
	return s, nil
}

func (s *Store) dir() string { return filepath.Join(s.dataDir, "functions") }

func (s *Store) statePath() string { return filepath.Join(s.dir(), "state.json") }

func (s *Store) load() error {
	b, err := os.ReadFile(s.statePath())
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("reading %s: %w", s.statePath(), err)
	}
	var st struct {
		Configs map[string]*Config           `json:"configs"`
		Code    map[string]map[string]string `json:"code"`
	}
	// Refused, not treated as empty: the first deploy after starting empty would save over it
	// and every function, version and secret in it would be gone.
	if err := json.Unmarshal(b, &st); err != nil {
		return fmt.Errorf("%s is not valid functions state (%v); repair it or move it aside to start with none", s.statePath(), err)
	}
	if st.Configs != nil {
		s.configs = st.Configs
	}
	if st.Code != nil {
		s.code = st.Code
	}
	return nil
}

// save persists under the caller's lock. A failure is logged, not returned: a local emulator
// losing a deploy on a disk error is an annoyance, not a reason to fail the request that
// triggered it. The write is atomic, so a failure leaves the previous state intact.
func (s *Store) save() error {
	if s.dataDir == "" {
		return nil
	}
	b, err := json.MarshalIndent(map[string]any{"configs": s.configs, "code": s.code}, "", "  ")
	if err == nil {
		err = common.WriteFileAtomic(s.statePath(), b, 0o600)
	}
	if err != nil {
		log.Printf("functions: saving %s: %v", s.statePath(), err)
	}
	return err
}

// Config returns a COPY of an instance's config, so callers cannot mutate shared state.
func (s *Store) Config(instanceID string) *Config {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return cloneConfig(s.configs[instanceID])
}

func cloneConfig(c *Config) *Config {
	out := &Config{Functions: []*Function{}, AllowedHosts: []string{}, CORSOrigins: []string{},
		Secrets: map[string]Secret{}, Versions: map[string][]Version{}}
	if c == nil {
		return out
	}
	for _, f := range c.Functions {
		cp := *f
		cp.Grants = map[string]string{}
		for k, v := range f.Grants {
			cp.Grants[k] = v
		}
		out.Functions = append(out.Functions, &cp)
	}
	out.AllowedHosts = append(out.AllowedHosts, c.AllowedHosts...)
	out.CORSOrigins = append(out.CORSOrigins, c.CORSOrigins...)
	for k, v := range c.Secrets {
		out.Secrets[k] = v
	}
	for k, v := range c.Versions {
		out.Versions[k] = append([]Version{}, v...)
	}
	return out
}

// Find returns the named function from a config, or nil.
func (c *Config) Find(name string) *Function {
	for _, f := range c.Functions {
		if f.Name == name {
			return f
		}
	}
	return nil
}

// EnvSecrets are the values the sandbox may read as env.NAME.
func (c *Config) EnvSecrets() map[string]string {
	out := map[string]string{}
	for k, v := range c.Secrets {
		if !v.Egress {
			out[k] = v.Value
		}
	}
	return out
}

// EgressSecrets are the secrets only the outbound proxy may see, for {{NAME}} expansion,
// with where each may be sent.
func (c *Config) EgressSecrets() map[string]Secret {
	out := map[string]Secret{}
	for k, v := range c.Secrets {
		if v.Egress {
			out[k] = v
		}
	}
	return out
}

// validateSecretHosts checks one secret's submitted hosts, in allowlist syntax.
func validateSecretHosts(name string, raw json.RawMessage) ([]string, error) {
	var in []any
	if json.Unmarshal(raw, &in) != nil {
		return nil, common.BadRequest(fmt.Sprintf("secret '%s' hosts: must be an array of hostnames", name))
	}
	out := []string{}
	for _, e := range in {
		s, ok := e.(string)
		if !ok {
			return nil, common.BadRequest(fmt.Sprintf("secret '%s' hosts: entries must be strings", name))
		}
		h := strings.TrimSuffix(strings.ToLower(strings.TrimSpace(s)), ".")
		if h == "" {
			continue
		}
		if strings.ContainsAny(h, "/:") {
			return nil, common.BadRequest(fmt.Sprintf("secret '%s' hosts: entry '%s' must be a bare hostname, with no scheme, port or path", name, s))
		}
		if !hostRe.MatchString(h) {
			return nil, common.BadRequest(fmt.Sprintf("secret '%s' hosts: entry '%s' is not a valid hostname", name, s))
		}
		dup := false
		for _, o := range out {
			dup = dup || o == h
		}
		if !dup {
			out = append(out, h)
		}
	}
	if len(out) == 0 {
		return nil, common.BadRequest(fmt.Sprintf("secret '%s' hosts must name at least one host", name))
	}
	if len(out) > MaxSecretHosts {
		return nil, common.BadRequest(fmt.Sprintf("secret '%s' may name at most %d hosts", name, MaxSecretHosts))
	}
	return out, nil
}

// DeployRequest is the body of POST /v1/functions/{instance}/deploy.
type DeployRequest struct {
	Name   string            `json:"name"`
	Code   string            `json:"code"`
	Grants map[string]string `json:"grants"`
	// Pointers, so an omitted field inherits while an explicit 0 subrequests is kept: a
	// function may be allowed no outbound calls at all.
	CPUMs       *int `json:"cpuMs"`
	SubRequests *int `json:"subRequests"`
	// json.RawMessage, not []string: an ABSENT field must inherit the deployed schedules
	// while an explicit null clears them, and both decode to a nil slice. Only the raw
	// bytes tell the two apart. Accepts a list or one newline-separated string.
	Schedules json.RawMessage `json:"schedules"`
	// Alias, from before one expression turned out not to be enough.
	Schedule json.RawMessage `json:"schedule"`
	Activate *bool           `json:"activate"`
}

// Deploy stores a new version and (by default) activates it.
//
// Mirrors the hosted pipeline including the parts that are easy to get wrong: an omitted
// field INHERITS from the existing function rather than resetting it, so redeploying code
// does not silently drop the grants the function needs.
//
// keep is the instance's retention setting (see KeepVersions); history beyond it is pruned after
// the deploy, never including the version the function serves.
func (s *Store) Deploy(instanceID string, req DeployRequest, keep int) (map[string]any, error) {
	if !fnNameRe.MatchString(req.Name) {
		return nil, common.BadRequest("name must be 1-63 chars of [a-z0-9_-], starting alphanumeric")
	}
	if req.Code == "" {
		return nil, common.BadRequest("code is required")
	}
	if len(req.Code) > MaxCodeBytes {
		return nil, common.BadRequest(fmt.Sprintf("code exceeds %d bytes", MaxCodeBytes))
	}
	for k, v := range req.Grants {
		if v != "read" && v != "write" && v != "full" {
			return nil, common.BadRequest(fmt.Sprintf("grant '%s' must be read, write or full", k))
		}
		if strings.TrimSpace(strings.SplitN(k, ":", 2)[0]) == "" {
			return nil, common.BadRequest("grant key must name a service")
		}
	}
	if req.CPUMs != nil && (*req.CPUMs < 1 || *req.CPUMs > MaxCPUMs) {
		return nil, common.BadRequest(fmt.Sprintf("function.cpuMs must be an integer in 1..%d", MaxCPUMs))
	}
	if req.SubRequests != nil && (*req.SubRequests < 0 || *req.SubRequests > MaxSubReq) {
		return nil, common.BadRequest(fmt.Sprintf("function.subRequests must be an integer in 0..%d", MaxSubReq))
	}
	// Validated BEFORE anything is written, so a bad expression never stores a version.
	schedules, err := decodeSchedules(req.Schedules, req.Schedule)
	if err != nil {
		return nil, common.BadRequest(err.Error())
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	cfg := s.configs[instanceID]
	if cfg == nil {
		cfg = &Config{Secrets: map[string]Secret{}, Versions: map[string][]Version{}}
		s.configs[instanceID] = cfg
	}
	if cfg.Versions == nil {
		cfg.Versions = map[string][]Version{}
	}

	existing := cfg.Find(req.Name)
	next := 1
	if hist := cfg.Versions[req.Name]; len(hist) > 0 {
		next = hist[len(hist)-1].Version + 1
	}
	v := Version{Version: next, SizeBytes: len(req.Code), SHA256: sha256Hex(req.Code), CreatedAt: time.Now().UnixMilli()}
	cfg.Versions[req.Name] = append(cfg.Versions[req.Name], v)

	if s.code[instanceID] == nil {
		s.code[instanceID] = map[string]string{}
	}
	s.code[instanceID][codeKey(req.Name, next)] = req.Code

	activate := req.Activate == nil || *req.Activate
	fn := existing
	if fn == nil {
		fn = &Function{Name: req.Name, Grants: map[string]string{}, CPUMs: DefaultCPUMs, SubRequests: DefaultSubReq}
		cfg.Functions = append(cfg.Functions, fn)
	}
	// Omitted fields INHERIT. Resetting them here is the bug that silently strips a
	// function's grants on a code-only redeploy.
	if req.Grants != nil {
		fn.Grants = req.Grants
	}
	if req.CPUMs != nil {
		fn.CPUMs = *req.CPUMs
	}
	if req.SubRequests != nil {
		fn.SubRequests = *req.SubRequests
	}
	if schedules != nil {
		fn.Schedules = *schedules
	}
	if activate {
		fn.ActiveVersion = next
	}
	// After the pointer moves, so "the active version" is the one this deploy leaves live — the
	// new one, or whatever was serving before an activate:false.
	s.pruneLocked(instanceID, cfg, req.Name, keep)
	s.save()

	return map[string]any{"name": req.Name, "version": next, "size_bytes": v.SizeBytes, "active": activate}, nil
}

// Prune applies a retention setting to every function in an instance, returning how many versions
// were removed. Called when the setting is lowered, so it takes effect now rather than at each
// function's next deploy.
func (s *Store) Prune(instanceID string, keep int) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	cfg := s.configs[instanceID]
	if cfg == nil {
		return 0
	}
	removed := 0
	for name := range cfg.Versions {
		removed += s.pruneLocked(instanceID, cfg, name, keep)
	}
	if removed > 0 {
		s.save()
	}
	return removed
}

// pruneLocked keeps one function's newest `keep` versions plus the active one when it is older,
// deleting the rest with their code. It never deletes the version being served: a function rolled
// back to v1 that then stages v11 with activate:false is still serving v1.
func (s *Store) pruneLocked(instanceID string, cfg *Config, name string, keep int) int {
	if keep < 1 {
		keep = 1
	}
	hist := cfg.Versions[name] // oldest first
	if len(hist) <= keep {
		return 0
	}
	active := 0
	if fn := cfg.Find(name); fn != nil {
		active = fn.ActiveVersion
	}
	cut := len(hist) - keep
	kept := make([]Version, 0, keep+1)
	removed := 0
	for i, v := range hist {
		if i >= cut || v.Version == active {
			kept = append(kept, v)
			continue
		}
		delete(s.code[instanceID], codeKey(name, v.Version))
		removed++
	}
	cfg.Versions[name] = kept
	return removed
}

// KeepVersions reads the retention setting from an instance's config. A missing or malformed
// value reads as the default, exactly as hosted parses a stored setting.
func KeepVersions(cfg map[string]any) int {
	if n, ok := keepValue(cfg["keepVersions"]); ok {
		return n
	}
	return DefaultKeepVersions
}

// DefaultFunction reads the function that answers every path no function is named for, or ""
// for none. A value that is not a string reads as none, as hosted parses a stored setting.
func DefaultFunction(cfg map[string]any) string {
	s, _ := cfg["defaultFunction"].(string)
	return s
}

// consoleCallSegments are the first path segments the default function never receives. They are
// the prefixes the hosted console calls with relative URLs, and the emulator refuses them too so
// a site developed here does not depend on a path it can never have when deployed.
var consoleCallSegments = map[string]bool{"api": true, "admin": true, "v1": true}

// Route picks the function a request answers to: the one its first path segment names, else the
// default function — never for a console prefix, and never when allowDefault is false (a platform
// trigger names its function exactly, and must not reach a different one).
func (c *Config) Route(segment, defaultFn string, allowDefault bool) *Function {
	if segment != "" {
		if f := c.Find(segment); f != nil {
			return f
		}
		if consoleCallSegments[segment] {
			return nil
		}
	}
	if !allowDefault || defaultFn == "" {
		return nil
	}
	return c.Find(defaultFn)
}

// ValidateConfig refuses a functions config whose `keepVersions` is not an integer in 1..50, or
// whose rate limit or region the hosted service would refuse.
func ValidateConfig(cfg map[string]any) error {
	if raw, present := cfg["keepVersions"]; present && raw != nil {
		if _, ok := keepValue(raw); !ok {
			return common.BadRequest(fmt.Sprintf("config.keepVersions must be an integer in 1..%d", MaxKeepVersions))
		}
	}
	if raw := cfg["defaultFunction"]; raw != nil {
		if _, ok := raw.(string); !ok {
			return common.BadRequest("config.defaultFunction must be a function name or null")
		}
	}
	return common.FirstErr(common.CheckRateLimit(cfg, "rateLimit"), common.CheckRegion(cfg))
}

func keepValue(raw any) (int, bool) {
	var f float64
	switch v := raw.(type) {
	case float64:
		f = v
	case int:
		f = float64(v)
	case int64:
		f = float64(v)
	case json.Number:
		p, err := v.Float64()
		if err != nil {
			return 0, false
		}
		f = p
	default:
		return 0, false
	}
	if f < 1 || f > MaxKeepVersions || f != math.Trunc(f) {
		return 0, false
	}
	return int(f), true
}

// Activate points a function at an existing version (rollback), returning the version it
// was serving before.
func (s *Store) Activate(instanceID, name string, version int) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	cfg := s.configs[instanceID]
	if cfg == nil {
		return 0, common.NotFound("function '" + name + "' not found")
	}
	fn := cfg.Find(name)
	if fn == nil {
		return 0, common.NotFound("function '" + name + "' not found")
	}
	if _, ok := s.code[instanceID][codeKey(name, version)]; !ok {
		return 0, common.NotFound(fmt.Sprintf("function '%s' has no version %d", name, version))
	}
	previous := fn.ActiveVersion
	fn.ActiveVersion = version
	s.save()
	return previous, nil
}

// DeleteVersion removes one stored version. Refuses the version being served, as hosted
// does: removing it would leave the function pointing at code that no longer exists.
func (s *Store) DeleteVersion(instanceID, name string, version int) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	cfg := s.configs[instanceID]
	if cfg != nil {
		if fn := cfg.Find(name); fn != nil && fn.ActiveVersion == version {
			return common.Precondition(fmt.Sprintf("v%d of '%s' is being served; activate another version first", version, name))
		}
	}
	if _, ok := s.code[instanceID][codeKey(name, version)]; !ok || cfg == nil {
		return common.NotFound(fmt.Sprintf("function '%s' has no version %d", name, version))
	}
	hist := cfg.Versions[name]
	kept := make([]Version, 0, len(hist))
	for _, v := range hist {
		if v.Version != version {
			kept = append(kept, v)
		}
	}
	cfg.Versions[name] = kept
	delete(s.code[instanceID], codeKey(name, version))
	s.save()
	return nil
}

// DeleteFunction removes a function, its schedules, and every stored version. Returns how
// many versions were removed.
func (s *Store) DeleteFunction(instanceID, name string) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	cfg := s.configs[instanceID]
	if cfg == nil || (cfg.Find(name) == nil && len(cfg.Versions[name]) == 0) {
		return 0, common.NotFound("function '" + name + "' not found")
	}
	kept := cfg.Functions[:0]
	for _, f := range cfg.Functions {
		if f.Name != name {
			kept = append(kept, f)
		}
	}
	cfg.Functions = kept
	removed := len(cfg.Versions[name])
	for _, v := range cfg.Versions[name] {
		delete(s.code[instanceID], codeKey(name, v.Version))
	}
	delete(cfg.Versions, name)
	s.save()
	return removed, nil
}

// Code returns one version's source.
func (s *Store) Code(instanceID, name string, version int) (string, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	src, ok := s.code[instanceID][codeKey(name, version)]
	return src, ok
}

// Versions returns the deploy history for one function, newest first.
func (s *Store) Versions(instanceID, name string) []Version {
	s.mu.RLock()
	defer s.mu.RUnlock()
	cfg := s.configs[instanceID]
	if cfg == nil {
		return nil
	}
	hist := cfg.Versions[name]
	out := make([]Version, 0, len(hist))
	for i := len(hist) - 1; i >= 0; i-- {
		out = append(out, hist[i])
	}
	return out
}

// SetSecrets replaces the whole secret map, resolving keep-existing entries.
//
// A submitted entry may omit its value to mean "keep the stored one" — hosted, values are
// write-only and cannot be read back, so without this an editor could not change one
// secret's exposure without re-typing every other credential.
func (s *Store) SetSecrets(instanceID string, in map[string]json.RawMessage) (map[string]Secret, error) {
	if len(in) > MaxSecrets {
		return nil, common.BadRequest(fmt.Sprintf("at most %d secrets per instance", MaxSecrets))
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	cfg := s.configs[instanceID]
	if cfg == nil {
		cfg = &Config{Secrets: map[string]Secret{}, Versions: map[string][]Version{}}
		s.configs[instanceID] = cfg
	}
	out := map[string]Secret{}
	for name, raw := range in {
		if !secretNameRe.MatchString(name) {
			return nil, common.BadRequest(fmt.Sprintf("secret name '%s' must be 1-64 chars of A-Z, 0-9 and _, starting with a letter", name))
		}
		var str string
		if json.Unmarshal(raw, &str) == nil {
			out[name] = Secret{Value: str}
			continue
		}
		var obj struct {
			Value      *string         `json:"value"`
			Egress     *bool           `json:"egress"`
			Hosts      json.RawMessage `json:"hosts"`
			QueryParam json.RawMessage `json:"queryParam"`
		}
		if json.Unmarshal(raw, &obj) != nil {
			return nil, common.BadRequest(fmt.Sprintf("secret '%s' must be a string, or { value, egress, hosts }", name))
		}
		prev, had := cfg.Secrets[name]
		var entry Secret
		kept := false
		switch {
		case obj.Value != nil:
			entry = Secret{Value: *obj.Value, Egress: obj.Egress != nil && *obj.Egress}
		case had:
			eg := prev.Egress
			if obj.Egress != nil {
				eg = *obj.Egress
			}
			entry = Secret{Value: prev.Value, Egress: eg}
			kept = true
		default:
			return nil, common.BadRequest(fmt.Sprintf("secret '%s' has no value and does not exist", name))
		}
		if len(entry.Value) > MaxSecretSize {
			return nil, common.BadRequest(fmt.Sprintf("secret '%s' exceeds %d bytes", name, MaxSecretSize))
		}
		hostsGiven := len(obj.Hosts) > 0
		qpGiven := len(obj.QueryParam) > 0
		if !entry.Egress {
			if hostsGiven || qpGiven {
				return nil, common.BadRequest(fmt.Sprintf("secret '%s' is exposed in env; hosts and queryParam apply only to egress secrets", name))
			}
		} else {
			// Binding carries over like the value does: omitted means "as stored". Only a
			// secret that was already egress-only before binding existed may stay unbound — a
			// NEW egress secret (or one switching over from env) has to say where it may go.
			wasEgress := had && prev.Egress
			switch {
			case hostsGiven:
				hosts, err := validateSecretHosts(name, obj.Hosts)
				if err != nil {
					return nil, err
				}
				entry.Hosts = hosts
			case wasEgress && prev.Hosts != nil:
				entry.Hosts = prev.Hosts
			case !wasEgress:
				return nil, common.BadRequest(fmt.Sprintf(`secret '%s' is egress-only, so it must name the hosts it may be sent to, e.g. { value, egress: true, hosts: ["api.example.com"] }`, name))
			}
			if qpGiven {
				if string(obj.QueryParam) != "null" {
					var qp string
					if json.Unmarshal(obj.QueryParam, &qp) != nil || !queryParamRe.MatchString(qp) {
						return nil, common.BadRequest(fmt.Sprintf("secret '%s' queryParam must be a query parameter name like 'key', or null", name))
					}
					entry.QueryParam = qp
				}
			} else if wasEgress {
				entry.QueryParam = prev.QueryParam
			}
			if entry.QueryParam != "" && entry.Hosts == nil {
				return nil, common.BadRequest(fmt.Sprintf("secret '%s' must name its hosts before it can be sent in a query parameter", name))
			}
		}
		// Keeping the stored value is allowed only for a change that does not WIDEN where it
		// can reach — otherwise an editor who was never shown the value could redirect it to
		// somewhere they can read it. Such a change has to re-send the value.
		if kept {
			if widened := secretWidening(prev, entry); widened != "" {
				return nil, common.BadRequest(fmt.Sprintf("secret '%s': %s needs its value re-sent", name, widened))
			}
		}
		out[name] = entry
	}
	cfg.Secrets = out
	s.save()
	return out, nil
}

// secretWidening names what about next lets the value reach somewhere prev did not, or "".
func secretWidening(prev, next Secret) string {
	if !prev.Egress {
		return "" // env is the widest exposure there is; anything else narrows it
	}
	if !next.Egress {
		return "exposing an outbound-only secret in env"
	}
	// An unbound egress secret already goes to every allowlisted host, so binding it narrows.
	if prev.Hosts != nil && next.Hosts != nil {
		for _, h := range next.Hosts {
			if !patternCovered(h, prev.Hosts) {
				return fmt.Sprintf("sending it to '%s'", h)
			}
		}
	}
	if next.QueryParam != "" && next.QueryParam != prev.QueryParam {
		return fmt.Sprintf("sending it in the '%s' query parameter", next.QueryParam)
	}
	return ""
}

// patternCovered reports whether every host pattern matches is matched by one of within
// (allowlist syntax). `*.b` covers `x.b` and `*.x.b`, but not `b` itself.
func patternCovered(pattern string, within []string) bool {
	p := strings.ToLower(pattern)
	for _, raw := range within {
		w := strings.ToLower(raw)
		if w == p {
			return true
		}
		if !strings.HasPrefix(w, "*.") {
			continue
		}
		base := w[2:]
		if strings.HasPrefix(p, "*.") {
			host := p[2:]
			if host == base || strings.HasSuffix(host, "."+base) {
				return true
			}
		} else if strings.HasSuffix(p, "."+base) {
			return true
		}
	}
	return false
}

// SetSettings replaces the outbound allowlist and CORS origins.
func (s *Store) SetSettings(instanceID string, allowedHosts, corsOrigins []string) error {
	for _, h := range allowedHosts {
		n := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(h), "."))
		if strings.ContainsAny(n, "/:") || !hostRe.MatchString(n) {
			return common.BadRequest(fmt.Sprintf("allowedHosts entry '%s' must be a bare hostname", h))
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	cfg := s.configs[instanceID]
	if cfg == nil {
		cfg = &Config{Secrets: map[string]Secret{}, Versions: map[string][]Version{}}
		s.configs[instanceID] = cfg
	}
	cfg.AllowedHosts = normalizeAll(allowedHosts)
	cfg.CORSOrigins = normalizeAll(corsOrigins)
	s.save()
	return nil
}

// SecretNames lists names and exposure, never values — the same contract as hosted, where
// a value cannot be read back once written.
func (c *Config) SecretNames() []map[string]any {
	names := make([]string, 0, len(c.Secrets))
	for n := range c.Secrets {
		names = append(names, n)
	}
	sort.Strings(names)
	out := make([]map[string]any, 0, len(names))
	for _, n := range names {
		s := c.Secrets[n]
		if !s.Egress {
			out = append(out, map[string]any{"name": n, "egress": false})
			continue
		}
		// Egress only: where it may be sent, or null for a secret stored before binding.
		var hosts, qp any
		if s.Hosts != nil {
			hosts = s.Hosts
		}
		if s.QueryParam != "" {
			qp = s.QueryParam
		}
		out = append(out, map[string]any{"name": n, "egress": true, "hosts": hosts, "queryParam": qp})
	}
	return out
}

func normalizeAll(in []string) []string {
	out := []string{}
	seen := map[string]bool{}
	for _, s := range in {
		n := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(s), "."))
		if n == "" || seen[n] {
			continue
		}
		seen[n] = true
		out = append(out, n)
	}
	return out
}

func codeKey(name string, version int) string { return fmt.Sprintf("%s@%d", name, version) }
