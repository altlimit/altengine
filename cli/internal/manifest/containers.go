package manifest

// Container instances in a manifest: their secrets, the services they hold, and (v2) the images
// their jobs may run. A port of hosted plan.ts and apply.ts (stepContainerSecrets, stepServices).
//
// What runs is exactly what the manifest declares: its images are added to the instance's
// allowlist and no wider (allowedImages cannot be set through config), and Dockerfile builds are
// switched on only when a service has one. Deploying records a service and starts nothing.
//
// Locally a service runs on the developer's Docker daemon and nothing is billed, so the plan does
// not list costs or ask for them to be confirmed. The instance's own limits (maxServices,
// maxServicesMonthlyUsd) are still checked, as hosted, because the deploy would be refused there.

import (
	"context"
	"fmt"
	"math"
	"net/http"
	"net/url"
	"strings"
	"unicode/utf8"

	"github.com/altlimit/altengine/cli/internal/common"
	"github.com/altlimit/altengine/cli/internal/container"
)

func containerPath(name, suffix string) string {
	return "/v1/container/" + url.PathEscape(name) + suffix
}

// liveServices are an existing container instance's services, by name.
func (d *Deployer) liveServices(ctx context.Context, name string) (map[string]container.PublicService, error) {
	var res struct {
		Services []container.PublicService `json:"services"`
	}
	if err := d.rest(ctx, http.MethodGet, containerPath(name, "/services"), nil, &res); err != nil {
		return nil, err
	}
	out := map[string]container.PublicService{}
	for _, s := range res.Services {
		out[s.Name] = s
	}
	return out, nil
}

// containerSecretNames are the names of an existing container instance's secrets.
func (d *Deployer) containerSecretNames(ctx context.Context, name string) (map[string]bool, error) {
	var res struct {
		Secrets []string `json:"secrets"`
	}
	if err := d.rest(ctx, http.MethodGet, containerPath(name, "/secrets"), nil, &res); err != nil {
		return nil, err
	}
	out := map[string]bool{}
	for _, n := range res.Secrets {
		out[n] = true
	}
	return out, nil
}

// containerConfig is a container instance's config as a map, or the defaults for a new one.
func (d *Deployer) containerConfig(r *row) map[string]any {
	if r != nil {
		if in := d.reg.GetByID("container", r.ID); in != nil {
			if m, ok := Plain(d.reg.ConfigSnapshot(in)).(map[string]any); ok {
				return m
			}
		}
	}
	return map[string]any{}
}

// declaredImages are the images a container instance's services and jobs may run.
func declaredImages(decl InstanceDecl) []string {
	out := []string{}
	for _, s := range decl.Services {
		if s.Image != "" {
			out = append(out, s.Image)
		}
	}
	return append(out, decl.JobImages...)
}

func needsBuild(decl InstanceDecl) bool {
	for _, s := range decl.Services {
		if s.Dockerfile != nil {
			return true
		}
	}
	return false
}

func unionStrings(a, b []string) []string {
	out := append([]string{}, a...)
	for _, s := range b {
		if !isOneOf(s, out) {
			out = append(out, s)
		}
	}
	return out
}

// serviceDef is a service's definition as the deploy route takes it, without image or build.
// env is the service's env with its references resolved.
func serviceDef(s ServiceDecl, env map[string]string) map[string]any {
	def := map[string]any{}
	if s.Cmd != nil {
		def["cmd"] = toAnyList(s.Cmd)
	}
	if s.Port != nil {
		def["port"] = *s.Port
	}
	if s.Size != "" {
		def["size"] = s.Size
	}
	if s.Sleep != "" {
		def["sleep"] = s.Sleep
	}
	if s.Public != nil {
		def["public"] = *s.Public
	}
	if s.Default != nil {
		def["default"] = *s.Default
	}
	if s.Blob != "" {
		def["blob"] = s.Blob
	}
	if s.HealthPath != nil {
		def["health"] = map[string]any{"path": *s.HealthPath}
	}
	if s.Scale != nil {
		def["scale"] = copyMap(s.Scale)
	}
	if len(env) > 0 {
		e := map[string]any{}
		for k, v := range env {
			e[k] = v
		}
		def["env"] = e
	}
	if len(s.Secrets) > 0 {
		def["secrets"] = toAnyList(s.Secrets)
	}
	return def
}

func usd(v float64) string {
	if v == math.Trunc(v) {
		return fmt.Sprintf("$%.0f", v)
	}
	return fmt.Sprintf("$%.2f", v)
}

// planContainer adds a container instance's secrets, services and job images to the plan.
// `set` is the manifest's config (and initialConfig on a create), resolved; nil when a binding
// is still missing.
func (d *Deployer) planContainer(ctx context.Context, decl InstanceDecl, item *PlanInstance, r *row, set map[string]any,
	resolveEnv func(map[string]string) (map[string]string, error)) ([]PlanSecret, error) {
	exists := r != nil && item.Action != "conflict"
	live := map[string]container.PublicService{}
	stored := map[string]bool{}
	if exists {
		var err error
		if live, err = d.liveServices(ctx, r.Name); err != nil {
			return nil, err
		}
		if stored, err = d.containerSecretNames(ctx, r.Name); err != nil {
			return nil, err
		}
	}
	secrets := []PlanSecret{}
	for _, s := range decl.Secrets {
		secrets = append(secrets, PlanSecret{Key: decl.Key, Name: s.Name, Description: strp(s.Description), Required: s.Required, Stored: stored[s.Name]})
	}

	// The settings the services will be held to: the instance's own (or the defaults), what the
	// manifest sets, and the allowlist the deploy derives from the images it declares.
	current := d.containerConfig(r)
	before := container.ParseConfig(current)
	merged := current
	if set != nil {
		merged = MergeConfig("container", current, set)
	}
	cfg := container.ParseConfig(merged)
	cfg.AllowedImages = unionStrings(before.AllowedImages, declaredImages(decl))
	cfg.AllowDockerfiles = true

	if len(decl.JobImages) > 0 {
		if n := len(cfg.AllowedImages); n > 50 {
			item.Problems = append(item.Problems, fmt.Sprintf("its jobs and services would need %d allowed images; an instance allows at most 50 (images it already allows count)", n))
		}
		added := 0
		for _, img := range decl.JobImages {
			if !isOneOf(img, before.AllowedImages) {
				added++
			}
		}
		if added > 0 {
			s := "s"
			if added == 1 {
				s = ""
			}
			item.Changes = append(item.Changes, fmt.Sprintf("allow jobs to run %d pinned image%s", added, s))
		}
	}

	declared := map[string]bool{}
	for _, s := range decl.Services {
		declared[s.Name] = true
	}
	monthly := 0.0
	kept := 0
	for name, x := range live {
		if !declared[name] {
			monthly += container.ServiceCeilingUSD(x.Size, x.Scale.Max)
			kept++
		}
	}
	for _, s := range decl.Services {
		var env map[string]string
		if set != nil && len(s.Env) > 0 {
			var err error
			if env, err = resolveEnv(s.Env); err != nil {
				item.Problems = append(item.Problems, "service "+s.Name+": "+errMessage(err))
				continue
			}
		}
		raw := serviceDef(s, env)
		// The Dockerfile itself is fetched and checked when the deploy runs, against the hash
		// pinned here; everything else about the service is checked now.
		if s.Image != "" {
			raw["image"] = s.Image
		} else {
			raw["build"] = map[string]any{"dockerfile": "FROM scratch\n"}
		}
		spec, err := container.ParseServiceSpec(raw, cfg, nil)
		if err != nil {
			item.Problems = append(item.Problems, "service "+s.Name+": "+errMessage(err))
			continue
		}
		monthly += container.ServiceCeilingUSD(spec.Size, spec.Scale.Max)
		what := []string{spec.Size}
		if s.Sleep == "never" {
			what = append(what, "always on")
		} else {
			what = append(what, "sleeps when idle")
		}
		if spec.Scale.Max > 1 {
			c := fmt.Sprintf("up to %d copies", spec.Scale.Max)
			if spec.Scale.Min > 0 {
				c += fmt.Sprintf(", %d always running", spec.Scale.Min)
			}
			what = append(what, c)
		} else if spec.Scale.Min > 1 {
			what = append(what, fmt.Sprintf("%d copies", spec.Scale.Min))
		}
		if s.Public != nil && !*s.Public {
			what = append(what, "no public address")
		}
		if s.Image != "" {
			what = append(what, "from a pinned image")
		} else {
			what = append(what, "built from a Dockerfile")
		}
		verb := "deploy"
		if _, was := live[s.Name]; was {
			verb = "update"
		}
		item.Changes = append(item.Changes, fmt.Sprintf("%s service %s (%s)", verb, s.Name, strings.Join(what, ", ")))
	}
	if n := len(decl.Services); n > 0 && n+kept > cfg.MaxServices {
		item.Problems = append(item.Problems, fmt.Sprintf("this needs %d services and the instance may hold %d (maxServices)", n, cfg.MaxServices))
	}
	if !(monthly <= cfg.MaxServicesMonthlyUSD+1e-9) {
		item.Problems = append(item.Problems, fmt.Sprintf("its services could cost up to %s a month, above the instance's limit of %s (maxServicesMonthlyUsd)", usd(monthly), usd(cfg.MaxServicesMonthlyUSD)))
	}
	return secrets, nil
}

// stepContainerSecrets saves what the person typed into the instance's own secret store.
func (r *run) stepContainerSecrets(d InstanceDecl) error {
	name := r.p.names[d.Key]
	stored, err := r.d.containerSecretNames(r.ctx, name)
	if err != nil {
		return err
	}
	given := r.secrets[d.Key]
	set := map[string]any{}
	var missing []string
	for _, s := range d.Secrets {
		if v := given[s.Name]; v != "" {
			set[s.Name] = v
		} else if !stored[s.Name] && s.Required {
			missing = append(missing, s.Name)
		}
	}
	if len(missing) > 0 {
		return common.NewError(400, "enter a value for "+strings.Join(missing, ", "), "SECRETS_REQUIRED").WithDetails(map[string]any{"missing": missing})
	}
	if len(set) == 0 {
		return nil
	}
	return r.d.rest(r.ctx, http.MethodPut, containerPath(name, "/secrets"), map[string]any{"set": set}, nil)
}

// stepServices records a container instance's services. Declarative, like the call it ends in: a
// service whose definition did not change is left exactly as it is, running or not. A service no
// longer in the manifest is kept.
func (r *run) stepServices(d InstanceDecl) error {
	name := r.p.names[d.Key]
	cfg := container.ParseConfig(r.d.containerConfig(&row{ID: r.owned[d.Key], Name: name}))
	allowed := unionStrings(cfg.AllowedImages, declaredImages(d))
	build := needsBuild(d)
	if len(allowed) != len(cfg.AllowedImages) || (build && !cfg.AllowDockerfiles) {
		changes := map[string]any{"allowedImages": toAnyList(allowed), "allowDockerfiles": cfg.AllowDockerfiles || build}
		if _, err := r.d.tool(r.ctx, "patch_instance_config", map[string]any{"service": "container", "instance": name, "changes": changes}); err != nil {
			return err
		}
	}
	for _, s := range d.Services {
		var env map[string]string
		if len(s.Env) > 0 {
			v, err := r.resolve(s.Env)
			if err != nil {
				return err
			}
			env = v.(map[string]string)
		}
		def := serviceDef(s, env)
		if s.Image != "" {
			def["image"] = s.Image
		} else {
			text, err := r.d.readDockerfile(r.ctx, r.p.src, s.Name, *s.Dockerfile)
			if err != nil {
				return err
			}
			def["build"] = map[string]any{"dockerfile": text}
		}
		if err := r.d.rest(r.ctx, http.MethodPut, containerPath(name, "/services/"+url.PathEscape(s.Name)), def, nil); err != nil {
			return fmt.Errorf("service %s: %w", s.Name, err)
		}
	}
	return nil
}

// maxDockerfileBytes is the deploy route's own cap on a Dockerfile's text.
const maxDockerfileBytes = 64 * 1024

// readDockerfile reads a service's Dockerfile and checks it against the manifest.
func (d *Deployer) readDockerfile(ctx context.Context, s *Source, service string, f DockerfileRef) (string, error) {
	loc, err := s.locate(f.URL)
	if err != nil {
		return "", err
	}
	b, err := d.read(ctx, loc, maxDockerfileBytes)
	if err != nil {
		return "", err
	}
	if sha256Hex(b) != f.SHA256 {
		return "", hashMismatch(fmt.Sprintf("service %s: %s does not match the sha256 in the manifest", service, loc))
	}
	if !utf8.Valid(b) {
		return "", common.NewError(422, fmt.Sprintf("service %s: %s is not UTF-8 text", service, loc), "INVALID_MODULE")
	}
	return string(b), nil
}
