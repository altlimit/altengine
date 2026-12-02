// What a container service IS: the definition a caller deploys, validated.
//
// This is the hosted service's one validator (serviceDef.ts) ported field for field — the same
// names, bounds, defaults and messages, and the same strictness: an unknown field is refused
// rather than ignored, because a misspelt `sleeep: "never"` that silently became the default is
// a service that behaves differently from what its owner wrote. The /v1 route, the MCP tool and
// the function binding all end here, so a definition refused hosted is refused locally by the
// same sentence.
//
// `scale` is validated exactly as hosted, and admission counts `max` copies as hosted does, but
// locally a service is ONE container whatever `max` says: nothing here starts a second copy when
// the first is busy, or stops one that is idle.
//
// TWO THINGS ARE DELIBERATELY NOT PORTED:
//
//   - The Dockerfile check (dockerfile.ts). Hosted it stands between one tenant's build and
//     another's; here the Dockerfile is the developer's own and is built by their own Docker.
//     Only the 64 KB bound and "image or build, not both" are kept. A Dockerfile that builds
//     here may therefore still be refused hosted — see the README.
//   - `build.context`. It names a prefix in the instance's blob store to use as the build
//     context. The local blob store keeps objects by id, not as a directory tree, so there is
//     nothing to hand `docker build`; it is refused as not emulated rather than built without
//     the files it asked for.

package container

import (
	"encoding/json"
	"fmt"
	"math"
	"regexp"
	"sort"
	"strings"

	"github.com/altlimit/altengine/cli/internal/common"
)

const (
	DefaultMaxServices           = 1
	MaxServicesCeiling           = 10
	DefaultMaxServicesMonthlyUSD = 35.0
	MaxServicesMonthlyUSDCeiling = 2000

	MaxDockerfileBytes = 64 * 1024
	DefaultServicePort = 8080
	// MaxScale is the most copies one service may have.
	MaxScale       = 10
	maxSecretRefs  = 32
	MaxSecrets     = 32
	MaxSecretBytes = 4096

	// Rates, matching the hosted pricing rows, for the same reason the job rates are here: the
	// monthly ceiling is an ADMISSION check, made when a service is deployed. Nothing is billed
	// locally, but a deploy the hosted service would refuse as too expensive has to be refused
	// here too.
	PricePer1000ServiceSeconds = 0.004
	secondsPerMonth            = 730 * 3600
)

// ServiceMonthlyUSD is what one service of this size costs hosted if its machine runs all month.
func ServiceMonthlyUSD(size string) float64 {
	return float64(secondsPerMonth) * float64(Sizes[size].Factor) / 1000 * PricePer1000ServiceSeconds
}

// ServiceCeilingUSD is what a service costs hosted if every copy it may have (its scale.max) runs
// all month: what admission counts.
func ServiceCeilingUSD(size string, copies int) float64 {
	if copies < 1 {
		copies = 1
	}
	return float64(copies) * ServiceMonthlyUSD(size)
}

// ServiceScale is how many copies a service may have (Max) and how many are kept running
// whatever the traffic (Min). Locally one container runs whatever Max is.
type ServiceScale struct {
	Min int `json:"min"`
	Max int `json:"max"`
}

// ServiceBuild is a service built from a Dockerfile.
type ServiceBuild struct {
	Dockerfile string `json:"dockerfile"`
	// Nonce is bumped by `rebuild`, for a build whose inputs changed without the text changing.
	Nonce int `json:"nonce,omitempty"`
}

// ServiceSpec is the part of a definition a caller chooses. Exactly one of Image and Build is
// set.
type ServiceSpec struct {
	Image      string            `json:"image,omitempty"`
	Build      *ServiceBuild     `json:"build,omitempty"`
	Cmd        []string          `json:"cmd,omitempty"`
	Port       int               `json:"port"`
	Size       string            `json:"size"`
	Env        map[string]string `json:"env,omitempty"`
	Secrets    []string          `json:"secrets,omitempty"`
	HealthPath string            `json:"health_path,omitempty"`
	// Sleep is validated and echoed, and changes nothing locally: a local service stays up.
	Sleep  string `json:"sleep"`
	Public bool   `json:"public"`
	Blob   string `json:"blob,omitempty"`
	// Scale is validated, echoed and priced as hosted. Locally one container runs whatever
	// Max is.
	Scale ServiceScale `json:"scale"`
}

var (
	serviceNameRe = regexp.MustCompile(`^[a-z](?:[a-z0-9-]{0,18}[a-z0-9])?$`)
	secretNameRe  = regexp.MustCompile(`^[A-Z][A-Z0-9_]{0,63}$`)
	healthPathRe  = regexp.MustCompile(`^/[\x21-\x7e]{0,199}$`)
	// `[registry[:port]/]path[:tag][@sha256:digest]`, lowercase, as a registry itself requires.
	serviceImageRe = regexp.MustCompile(`^(?:[a-z0-9](?:[a-z0-9.-]*[a-z0-9])?(?::\d{1,5})?/)?[a-z0-9]+(?:[._-]+[a-z0-9]+)*(?:/[a-z0-9]+(?:[._-]+[a-z0-9]+)*)*(?::[A-Za-z0-9_][A-Za-z0-9_.-]{0,127})?(?:@sha256:[a-f0-9]{64})?$`)
	ipv4Re         = regexp.MustCompile(`^\d{1,3}(?:\.\d{1,3}){3}$`)
	controlCharRe  = regexp.MustCompile(`[\x00-\x1f\x7f]`)
)

// Ours and the provider's. A variable named one of these would shadow what the platform injects.
var serviceReservedPrefixes = []string{"AE_", providerEnvPrefix}

// Set by the platform to the service's port, so an image that reads PORT needs no configuring.
const reservedPortVar = "PORT"

// IsServiceName reports whether v is a service name: 1–20 lowercase letters, digits or hyphens,
// starting with a letter, with no `--` (the separator in an address) and no trailing hyphen.
func IsServiceName(v string) bool {
	return serviceNameRe.MatchString(v) && !strings.Contains(v, "--")
}

// AssertServiceName returns the name, or the hosted refusal.
func AssertServiceName(name string) (string, error) {
	if !IsServiceName(name) {
		return "", common.BadRequest("a service name is 1-20 lowercase letters, digits or hyphens, starting with a letter and not ending in a hyphen")
	}
	return name, nil
}

// AssertSecretName returns the name, or the hosted refusal.
func AssertSecretName(v any) (string, error) {
	name, ok := v.(string)
	if !ok || !secretNameRe.MatchString(name) {
		return "", common.BadRequest("a secret name is 1-64 characters of A-Z, 0-9 and _, starting with a letter")
	}
	if reservedEnv(name) || name == reservedPortVar {
		return "", common.BadRequest(fmt.Sprintf("'%s' is reserved", name))
	}
	return name, nil
}

func reservedEnv(name string) bool {
	for _, p := range serviceReservedPrefixes {
		if strings.HasPrefix(name, p) {
			return true
		}
	}
	return false
}

func forbidden(msg string) error { return common.NewError(403, msg, "FORBIDDEN") }

// imageRegistry is the registry an image reference names, or "" for the default one.
func imageRegistry(image string) string {
	slash := strings.Index(image, "/")
	if slash == -1 {
		return ""
	}
	first := image[:slash]
	// Docker's own rule: the first component is a host only if it could not be a path segment.
	if !strings.ContainsAny(first, ".:") && first != "localhost" {
		return ""
	}
	if i := strings.LastIndex(first, ":"); i != -1 {
		first = first[:i]
	}
	return first
}

// ServiceImageRefusal is why this image may not run as a service on ANY instance, or "" if the
// allowlist is what decides. The hosted rule, kept whole: a reference that is not a reference is
// refused before it reaches anything that might read it as something else, and so are the
// registries no tenant image is served from. `localhost/…` is one of them, which matters here
// more than it reads: a service that works locally from a localhost registry cannot deploy.
func ServiceImageRefusal(image string) string {
	if len(image) > 512 || !serviceImageRe.MatchString(image) {
		return "image must be a Docker image reference such as 'alpine:3' or 'ghcr.io/you/worker:v2' (lowercase, no spaces)"
	}
	reg := imageRegistry(image)
	refused := reg == "localhost" || ipv4Re.MatchString(reg) || reg == providerRegistry || strings.HasSuffix(reg, ".internal")
	for _, sfx := range providerRegistrySuffixes {
		refused = refused || strings.HasSuffix(reg, sfx)
	}
	if refused {
		return fmt.Sprintf("images from '%s' cannot be run here", reg)
	}
	return ""
}

func asObject(v any, what string) (map[string]any, error) {
	o, ok := v.(map[string]any)
	if !ok {
		return nil, common.BadRequest(what + " must be an object")
	}
	return o, nil
}

func sortedAnyKeys(m map[string]any) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

var knownServiceFields = map[string]bool{
	"image": true, "build": true, "cmd": true, "port": true, "size": true, "env": true, "secrets": true,
	"health": true, "sleep": true, "public": true, "blob": true, "default": true, "rebuild": true,
	"scale": true,
}

// parseScale is `scale`, checked against `sleep`, in the hosted words (serviceDef.ts): a service
// that sleeps keeps no copy running, one that never sleeps keeps at least one.
func parseScale(v any, sleep string) (ServiceScale, error) {
	floor := 0
	if sleep == "never" {
		floor = 1
	}
	if v == nil {
		return ServiceScale{Min: floor, Max: 1}, nil
	}
	o, err := asObject(v, "scale")
	if err != nil {
		return ServiceScale{}, err
	}
	for _, k := range sortedAnyKeys(o) {
		if k != "min" && k != "max" {
			return ServiceScale{}, common.BadRequest(fmt.Sprintf("unknown field 'scale.%s'", trunc(k, 40)))
		}
	}
	whole := func(x any, lo, hi int) (int, bool) {
		n, ok := x.(float64)
		if !ok || n != math.Trunc(n) || n < float64(lo) || n > float64(hi) {
			return 0, false
		}
		return int(n), true
	}
	max := 1
	if x := o["max"]; x != nil {
		n, ok := whole(x, 1, MaxScale)
		if !ok {
			return ServiceScale{}, common.BadRequest(fmt.Sprintf("scale.max must be a whole number from 1 to %d", MaxScale))
		}
		max = n
	}
	min := floor
	if x := o["min"]; x != nil {
		n, ok := whole(x, 0, MaxScale)
		if !ok {
			return ServiceScale{}, common.BadRequest(fmt.Sprintf("scale.min must be a whole number from 0 to %d", MaxScale))
		}
		min = n
	}
	if min > max {
		return ServiceScale{}, common.BadRequest(fmt.Sprintf("scale.min (%d) cannot be more than scale.max (%d)", min, max))
	}
	if sleep == "idle" && min != 0 {
		return ServiceScale{}, common.BadRequest("scale.min must be 0 for a service that sleeps when idle — set sleep to 'never' to keep copies running")
	}
	if sleep == "never" && min < 1 {
		return ServiceScale{}, common.BadRequest("scale.min must be at least 1 for a service that never sleeps — set sleep to 'idle' to let every copy stop")
	}
	return ServiceScale{Min: min, Max: max}, nil
}

// serviceCmd is the job launcher's cmd check, applied to an untyped value.
func serviceCmd(raw any) ([]string, error) {
	if raw == nil {
		return nil, nil
	}
	list, ok := raw.([]any)
	if !ok {
		return nil, common.BadRequest("cmd must be an array of strings")
	}
	if len(list) > MaxCmdArgs {
		return nil, common.BadRequest(fmt.Sprintf("cmd may have at most %d arguments", MaxCmdArgs))
	}
	out := make([]string, 0, len(list))
	for _, a := range list {
		s, ok := a.(string)
		if !ok {
			return nil, common.BadRequest("cmd must be an array of strings")
		}
		if len(s) > MaxCmdArgLen {
			return nil, common.BadRequest("cmd argument too long")
		}
		out = append(out, s)
	}
	return out, nil
}

// serviceEnv is the hosted env check: names a shell accepts, string values, the same bounds as
// a job's, and — unlike a job locally — both reserved prefixes and PORT.
func serviceEnv(raw any) (map[string]string, error) {
	out := map[string]string{}
	if raw == nil {
		return out, nil
	}
	o, ok := raw.(map[string]any)
	if !ok {
		return nil, common.BadRequest("env must be an object of string values")
	}
	if len(o) > MaxEnvVars {
		return nil, common.BadRequest(fmt.Sprintf("at most %d env vars", MaxEnvVars))
	}
	bytes := 0
	for _, k := range sortedAnyKeys(o) {
		if !envNameRe.MatchString(k) {
			return nil, common.BadRequest(fmt.Sprintf("invalid env var name '%s'", trunc(k, 40)))
		}
		if reservedEnv(k) {
			return nil, common.BadRequest(fmt.Sprintf("env var '%s' uses a reserved prefix", k))
		}
		v, ok := o[k].(string)
		if !ok {
			return nil, common.BadRequest(fmt.Sprintf("env var '%s' must be a string", k))
		}
		bytes += len(k) + len(v)
		out[k] = v
	}
	if bytes > MaxEnvBytes {
		return nil, common.BadRequest(fmt.Sprintf("env must be under %d bytes", MaxEnvBytes))
	}
	if _, ok := out[reservedPortVar]; ok {
		return nil, common.BadRequest(fmt.Sprintf("env var '%s' is set by the platform", reservedPortVar))
	}
	return out, nil
}

// ParseServiceSpec validates what a caller sent for one service against the instance's own
// settings. `current` is the definition being replaced, whose build nonce a `rebuild` bumps.
func ParseServiceSpec(raw any, cfg Config, current *ServiceSpec) (ServiceSpec, error) {
	bad := func(m string) (ServiceSpec, error) { return ServiceSpec{}, common.BadRequest(m) }

	o, err := asObject(raw, "the service definition")
	if err != nil {
		return ServiceSpec{}, err
	}
	for _, k := range sortedAnyKeys(o) {
		if !knownServiceFields[k] {
			return bad(fmt.Sprintf("unknown field '%s'", trunc(k, 40)))
		}
	}

	hasImage := o["image"] != nil && o["image"] != ""
	hasBuild := o["build"] != nil
	if hasImage == hasBuild {
		return bad("give exactly one of 'image' (a public image) and 'build' (a Dockerfile)")
	}

	spec := ServiceSpec{Port: DefaultServicePort, Size: DefaultSize, Sleep: "idle", Public: true}

	if hasImage {
		s, ok := o["image"].(string)
		if !ok {
			return bad("image must be a string")
		}
		image := strings.TrimSpace(s)
		if refusal := ServiceImageRefusal(image); refusal != "" {
			return bad(refusal)
		}
		if !ImageAllowed(cfg, image) {
			return ServiceSpec{}, forbidden(fmt.Sprintf("image '%s' is not in this instance's allowedImages", image))
		}
		spec.Image = image
	} else {
		b, err := asObject(o["build"], "build")
		if err != nil {
			return ServiceSpec{}, err
		}
		for _, k := range sortedAnyKeys(b) {
			if k != "dockerfile" && k != "context" {
				return bad(fmt.Sprintf("unknown field 'build.%s'", trunc(k, 40)))
			}
		}
		if !cfg.AllowDockerfiles {
			return ServiceSpec{}, forbidden("this instance does not allow Dockerfile builds — turn on allowDockerfiles in its settings")
		}
		df, ok := b["dockerfile"].(string)
		if !ok || strings.TrimSpace(df) == "" {
			return bad("build.dockerfile must be the Dockerfile's text")
		}
		if len(df) > MaxDockerfileBytes {
			return bad(fmt.Sprintf("build.dockerfile must be at most %d KB", MaxDockerfileBytes/1024))
		}
		spec.Build = &ServiceBuild{Dockerfile: df}
		if c := b["context"]; c != nil && c != "" {
			cs, ok := c.(string)
			if !ok || len(cs) > 256 || controlCharRe.MatchString(cs) || strings.Contains(cs, "..") {
				return bad("build.context must be a path prefix in the instance's blob store")
			}
			if cfg.BlobStore == "" {
				return bad("build.context needs the instance's blobStore to be set")
			}
			return ServiceSpec{}, common.NewError(501,
				"build.context is not emulated: the emulator builds from the Dockerfile's text alone, with no build context — "+
					"fetch what the image needs in a RUN step, or deploy to the hosted service to build with blob files",
				"UNIMPLEMENTED")
		}
		if current != nil && current.Build != nil {
			spec.Build.Nonce = current.Build.Nonce
		}
		if o["rebuild"] == true {
			spec.Build.Nonce++
		}
	}
	if v := o["rebuild"]; v != nil {
		if _, ok := v.(bool); !ok {
			return bad("rebuild must be true or false")
		}
		if v == true && spec.Build == nil {
			return bad("rebuild applies to a service built from a Dockerfile")
		}
	}

	cmd, err := serviceCmd(o["cmd"])
	if err != nil {
		return ServiceSpec{}, err
	}
	if len(cmd) > 0 {
		spec.Cmd = cmd
	}

	if v := o["port"]; v != nil {
		n, ok := v.(float64)
		if !ok || n != math.Trunc(n) || n < 1 || n > 65535 {
			return bad("port must be an integer from 1 to 65535")
		}
		spec.Port = int(n)
	}
	if v := o["size"]; v != nil {
		s, ok := v.(string)
		if _, known := Sizes[s]; !ok || !known {
			return bad("size must be small, medium or large")
		}
		spec.Size = s
	}

	env, err := serviceEnv(o["env"])
	if err != nil {
		return ServiceSpec{}, err
	}
	if len(env) > 0 {
		spec.Env = env
	}

	if v := o["secrets"]; v != nil {
		list, ok := v.([]any)
		if !ok {
			return bad("secrets must be an array of secret names")
		}
		if len(list) > maxSecretRefs {
			return bad(fmt.Sprintf("at most %d secrets", maxSecretRefs))
		}
		seen := map[string]bool{}
		var names []string
		for _, item := range list {
			n, err := AssertSecretName(item)
			if err != nil {
				return ServiceSpec{}, err
			}
			if !seen[n] {
				seen[n] = true
				names = append(names, n)
			}
		}
		sort.Strings(names)
		for _, n := range names {
			if _, clash := env[n]; clash {
				return bad(fmt.Sprintf("'%s' is both an env var and a secret", n))
			}
		}
		spec.Secrets = names
	}

	if v := o["health"]; v != nil {
		h, err := asObject(v, "health")
		if err != nil {
			return ServiceSpec{}, err
		}
		for _, k := range sortedAnyKeys(h) {
			if k != "path" {
				return bad(fmt.Sprintf("unknown field 'health.%s'", trunc(k, 40)))
			}
		}
		p, ok := h["path"].(string)
		if !ok || !healthPathRe.MatchString(p) {
			return bad("health.path must be a path starting with '/', at most 200 characters, with no spaces")
		}
		spec.HealthPath = p
	}

	if v := o["sleep"]; v != nil {
		if v != "never" && v != "idle" {
			return bad("sleep must be 'idle' or 'never'")
		}
		spec.Sleep = v.(string)
	}
	if v := o["public"]; v != nil {
		b, ok := v.(bool)
		if !ok {
			return bad("public must be true or false")
		}
		spec.Public = b
	}
	if v := o["blob"]; v != nil {
		if v != "read" && v != "write" {
			return bad("blob must be 'read' or 'write'")
		}
		if cfg.BlobStore == "" {
			return bad("blob needs the instance's blobStore to be set")
		}
		spec.Blob = v.(string)
	}
	if v := o["default"]; v != nil {
		if _, ok := v.(bool); !ok {
			return bad("default must be true or false")
		}
	}
	// After `sleep`: what scale may be depends on it.
	scale, err := parseScale(o["scale"], spec.Sleep)
	if err != nil {
		return ServiceSpec{}, err
	}
	spec.Scale = scale
	return spec, nil
}

// sameSpec reports whether two specs are the same definition, so an unchanged redeploy changes
// nothing. Marshalling is the canonical form: struct fields in order, map keys sorted.
func sameSpec(a, b ServiceSpec) bool {
	ja, _ := json.Marshal(a)
	jb, _ := json.Marshal(b)
	return string(ja) == string(jb)
}

// sameMachine reports whether a container has to be replaced to go from a to b. `public` does
// not: it is decided at the forwarder, so flipping it must not restart a running service. Nor
// does `scale`: locally there is one container whatever it says.
func sameMachine(a, b ServiceSpec) bool {
	a.Public, b.Public = true, true
	a.Scale, b.Scale = ServiceScale{}, ServiceScale{}
	return sameSpec(a, b)
}
