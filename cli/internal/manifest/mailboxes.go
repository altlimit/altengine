package manifest

// v2 mailboxes: created and set up once, as hosted (mailboxSetup.ts). A mailbox the app creates
// is made closed (registered names only, sending off, no routes), then given its file store and
// its names, and its reviewed settings and routes are turned on last, after the functions they
// hand mail to are live. A mailbox that already exists is never set up again: from then on its
// settings, routes and names are its owner's, and a redeploy leaves them as they are.
//
// What the emulator leaves out: the setup operation, its fences and receipts, End setup and
// Review unfinished setup. Hosted, they keep a setup that several people review and resume
// consistent; locally there is one person and one call, and a failed deploy run again finishes
// the setup it began (the keys it created are kept in PendingInitial until a run succeeds).
// The address is the instance's name, as every local mailbox's is.

import (
	"context"
	"fmt"
	"strings"

	"github.com/altlimit/altengine/cli/internal/common"
	"github.com/altlimit/altengine/cli/internal/mailbox"
)

// stagingConfig is a mailbox's config until its setup turns on the reviewed one.
func stagingConfig(region string) map[string]any {
	cfg := mailbox.DefaultConfigMap()
	settings := copyMap(cfg["settings"].(map[string]any))
	settings["region"], settings["acceptMode"], settings["sendMode"] = region, "registered", "off"
	return map[string]any{"settings": settings, "routes": []any{}}
}

// desiredConfig is what a mailbox's setup turns on: the defaults, its initialConfig, the region
// it was created in, routes with their `${key}` resolved. Validated as a save would be.
func desiredConfig(d InstanceDecl, names map[string]string, region string) (map[string]any, error) {
	settings := copyMap(mailbox.DefaultConfigMap()["settings"].(map[string]any))
	if s, ok := d.InitialConfig["settings"].(map[string]any); ok {
		for k, v := range s {
			settings[k] = v
		}
	}
	settings["region"] = region
	routes := any([]any{})
	if raw, ok := d.InitialConfig["routes"]; ok && raw != nil {
		v, err := ResolveRefs(raw, names, nil)
		if err != nil {
			return nil, err
		}
		routes = v
	}
	cfg := map[string]any{"settings": settings, "routes": routes}
	if err := mailbox.ValidateConfig(cfg); err != nil {
		return nil, err
	}
	return cfg, nil
}

// mailboxRegion is the region a mailbox has, or the one it will be created in.
func (d *Deployer) mailboxRegion(decl InstanceDecl, r *row) string {
	if r != nil {
		if in := d.reg.GetByID("mailbox", r.ID); in != nil {
			if cfg, ok := Plain(d.reg.ConfigSnapshot(in)).(map[string]any); ok {
				if s, ok := cfg["settings"].(map[string]any); ok {
					if reg, ok := s["region"].(string); ok && reg != "" {
						return reg
					}
				}
			}
		}
	}
	if decl.Region != "" {
		return decl.Region
	}
	return "auto"
}

// planMailbox adds what a mailbox's setup will do to the plan, and returns its warnings.
func (d *Deployer) planMailbox(decl InstanceDecl, item *PlanInstance, r *row, setup, allBound bool, names map[string]string) []string {
	var warnings []string
	if !setup {
		if r != nil {
			warnings = append(warnings, fmt.Sprintf("%s is set up already: its settings, routes and names are its owner's, and this deploy leaves them as they are.", item.Name))
		}
		return warnings
	}
	if len(decl.Addresses) > 0 {
		item.Changes = append(item.Changes, "register "+strings.Join(decl.Addresses, ", "))
	}
	if decl.FileStore != "" {
		if v, err := ResolveRefs(decl.FileStore, names, nil); err == nil {
			item.Changes = append(item.Changes, "keep its files in "+v.(string))
		}
	}
	if !allBound {
		return warnings
	}
	cfg, err := desiredConfig(decl, names, d.mailboxRegion(decl, r))
	if err != nil {
		item.Problems = append(item.Problems, "initialConfig: "+errMessage(err))
	} else {
		st := cfg["settings"].(map[string]any)
		routes, _ := cfg["routes"].([]any)
		item.Changes = append(item.Changes, fmt.Sprintf("then turn on its settings (accepts %v, sends %v) and %d route(s)", st["acceptMode"], st["sendMode"], len(routes)))
	}
	if mailbox.SlugOf(item.Name) == "" {
		warnings = append(warnings, fmt.Sprintf("%s: this name cannot be a mail address here (3-32 lowercase letters, digits or hyphens), so it receives mail only through inject.", item.Name))
	}
	return warnings
}

// stepMailboxStage closes a mailbox this deploy just created until its setup is done.
func (r *run) stepMailboxStage(d InstanceDecl, name string) error {
	_, err := r.d.tool(r.ctx, "patch_instance_config", map[string]any{"service": "mailbox", "instance": name, "changes": stagingConfig(r.d.mailboxRegion(d, &row{ID: r.owned[d.Key], Name: name}))})
	return err
}

// stepMailboxStore attaches the file store the manifest names.
func (r *run) stepMailboxStore(d InstanceDecl) error {
	v, err := r.resolve(d.FileStore)
	if err != nil {
		return err
	}
	_, err = r.d.tool(r.ctx, "mailbox_set_file_store", map[string]any{"instance": r.p.names[d.Key], "blob": v})
	return err
}

// stepMailboxAddresses registers the manifest's names. Registering a name again changes nothing.
func (r *run) stepMailboxAddresses(d InstanceDecl) error {
	for _, local := range d.Addresses {
		if _, err := r.d.tool(r.ctx, "mailbox_create_address", map[string]any{"instance": r.p.names[d.Key], "local": local}); err != nil {
			return fmt.Errorf("name %s: %w", local, err)
		}
	}
	return nil
}

// stepMailboxActivate turns on the reviewed settings and routes, after checking every target a
// route names exists now.
func (r *run) stepMailboxActivate(d InstanceDecl) error {
	name := r.p.names[d.Key]
	cfg, err := desiredConfig(d, r.p.names, r.d.mailboxRegion(d, &row{ID: r.owned[d.Key], Name: name}))
	if err != nil {
		return err
	}
	if err := r.d.assertRouteTargets(r.ctx, cfg["routes"]); err != nil {
		return err
	}
	_, err = r.d.tool(r.ctx, "patch_instance_config", map[string]any{"service": "mailbox", "instance": name, "changes": cfg})
	return err
}

// assertRouteTargets: every function, queue and channel instance a route hands mail to exists.
func (d *Deployer) assertRouteTargets(ctx context.Context, routes any) error {
	list, _ := routes.([]any)
	stale := func(msg string) error { return common.NewError(409, msg, "PLAN_STALE") }
	seen := map[string]bool{}
	fns := map[string]map[string]*liveFunction{}
	for _, rt := range list {
		ro, _ := rt.(map[string]any)
		do, _ := ro["do"].([]any)
		for _, a := range do {
			ao, _ := a.(map[string]any)
			for _, t := range routeTargets {
				target, ok := ao[t.kind].(string)
				if !ok || seen[t.kind+":"+target] {
					continue
				}
				seen[t.kind+":"+target] = true
				inst, what := mailbox.SplitTarget(target)
				if d.reg.Get(t.service, inst) == nil {
					return stale(fmt.Sprintf("a route names %s %s, whose instance does not exist", t.kind, target))
				}
				switch t.kind {
				case "function":
					if fns[inst] == nil {
						live, err := d.liveFunctions(ctx, inst)
						if err != nil {
							return err
						}
						fns[inst] = live
					}
					if fns[inst][what] == nil {
						return stale(fmt.Sprintf("a route names the function %s, which does not exist", target))
					}
				case "queue":
					out, err := d.tool(ctx, "tasks_list_queues", map[string]any{"instance": inst})
					if err != nil {
						return err
					}
					found := false
					qs, _ := out["queues"].([]any)
					for _, q := range qs {
						if m, ok := q.(map[string]any); ok && m["name"] == what {
							found = true
						}
					}
					if !found {
						return stale(fmt.Sprintf("a route names the queue %s, which does not exist", target))
					}
				}
			}
		}
	}
	return nil
}
