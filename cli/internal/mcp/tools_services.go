// Container service tools: long-lived HTTP endpoints in a container instance.
//
// The same eight tools the hosted server has, with the same names and arguments. Each one is
// the /v1 call it maps to, dispatched in process — so a deploy an agent makes here is validated
// by the one validator the REST route uses, and a service it starts is the same service.
//
// What differs locally is said in each description rather than left to be discovered: services
// run on the developer's own Docker daemon, nothing sleeps, and nothing is billed.

package mcp

import (
	"fmt"
	"net/http"
	"net/url"

	"github.com/altlimit/altengine/cli/internal/container"
)

var containerServiceArg = map[string]any{"type": "string", "description": "Service name: 1-20 lowercase letters, digits or hyphens, starting with a letter."}

const serviceNote = "A service's `status` is one of: idle (deployed, nothing built or running), building, starting, running, " +
	"asleep (hosted only: stopped for want of traffic; the next request wakes it), stopped, failed (`error` says why). " +
	"`url` is where it answers."

// servicePath is the /v1 path of one service of an instance, plus a suffix.
func (h *Handler) servicePath(args map[string]any, suffix string) (string, string, error) {
	in, err := h.instanceOf("container", argString(args, "instance"))
	if err != nil {
		return "", "", err
	}
	if argString(args, "name") == "" {
		return "", "", fmt.Errorf("name is required")
	}
	return in.Name, "/v1/container/" + url.PathEscape(in.Name) + "/services/" + url.PathEscape(argString(args, "name")) + suffix, nil
}

// withInstance names the instance in a tool's answer, as hosted does.
func withInstance(instance string, out map[string]any) map[string]any {
	res := map[string]any{"instance": instance}
	for k, v := range out {
		res[k] = v
	}
	return res
}

func init() {
	register(
		tool{
			name:  "container_service_deploy",
			title: "Deploy a container service",
			description: "Create or replace a long-lived HTTP service in a container instance, by name. Declarative: send the whole definition; " +
				"the same definition again changes nothing, and a changed one restarts the service. Give either `image` (an image the instance allows) " +
				"or `dockerfile` (the Dockerfile's text; the instance must allow Dockerfile builds). Deploying builds and starts NOTHING: the service is " +
				"`idle` until its first request, or until container_service_start. Locally it runs on your Docker daemon, never sleeps and is not billed; " +
				"`context` is not emulated. " + serviceNote,
			required: []string{"instance", "name"},
			props: map[string]any{
				"instance":    instanceArg,
				"name":        containerServiceArg,
				"image":       map[string]any{"type": "string", "description": "A public Docker image, e.g. 'ghcr.io/acme/api:2'. Must be in the instance's allowed images."},
				"dockerfile":  map[string]any{"type": "string", "description": "A Dockerfile's text, at most 64 KB, instead of `image`. No build arguments or secrets; fetch files in a RUN step."},
				"context":     map[string]any{"type": "string", "description": "With `dockerfile`: a path prefix in the instance's blob store to use as the build context. Hosted only — refused here as not emulated."},
				"rebuild":     map[string]any{"type": "boolean", "description": "With `dockerfile`: build again even though the text is unchanged."},
				"cmd":         map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "Command to run, overriding the image's own."},
				"port":        map[string]any{"type": "number", "description": "The port the service listens on. Default 8080. Also given to it as PORT."},
				"size":        map[string]any{"type": "string", "enum": []string{"small", "medium", "large"}, "description": "Machine size. small = 1 cpu / 512 MB, medium = 2 cpu / 2048 MB, large = 4 cpu / 8192 MB. Default small."},
				"env":         map[string]any{"type": "object", "description": "Plain environment variables. Not for secrets: these are returned by container_service_get. Names starting AE_ (or the hosting provider's own prefix), and PORT, are reserved."},
				"secrets":     map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "Names of the instance's secrets (container_secrets_set) to give the service as environment variables."},
				"health_path": map[string]any{"type": "string", "description": "A path that answers 2xx when the service is ready, e.g. '/healthz'. Without one, readiness is the port accepting connections."},
				"sleep":       map[string]any{"type": "string", "enum": []string{"idle", "never"}, "description": "'idle' (default): hosted, stops when no request is in flight and wakes on the next one. 'never': stays up once started. Recorded here, but a local service always stays up."},
				"public":      map[string]any{"type": "boolean", "description": "Default true. False gives it no address: it is reachable only from a function, through env.container.request."},
				"blob":        map[string]any{"type": "string", "enum": []string{"read", "write"}, "description": "Give the service a token for the instance's blob store (its blobStore setting)."},
				"default":     map[string]any{"type": "boolean", "description": "Make this the service the instance's own address serves. The first service deployed is the default."},
				"scale_min":   map[string]any{"type": "number", "description": "Copies kept running whatever the traffic. Must be 0 with sleep 'idle' (the default) and at least 1 with sleep 'never', which is also its default."},
				"scale_max":   map[string]any{"type": "number", "description": fmt.Sprintf("Copies the service may have, 1 to %d (default 1). Hosted, another copy is started when the running ones are busy and idle ones are stopped down to scale_min; the monthly ceiling counts every copy. Locally ONE container runs whatever this is.", container.MaxScale)},
			},
			annotations: map[string]any{"readOnlyHint": false, "destructiveHint": false, "idempotentHint": true},
			run: func(h *Handler, r *http.Request, args map[string]any) (any, error) {
				// The one shape every surface sends: only what was given, so "not given" stays the default.
				def := map[string]any{}
				for _, k := range []string{"image", "cmd", "port", "size", "env", "secrets", "sleep", "public", "blob", "default", "rebuild"} {
					if v, ok := args[k]; ok {
						def[k] = v
					}
				}
				if df, ok := args["dockerfile"]; ok {
					build := map[string]any{"dockerfile": df}
					if c, ok := args["context"]; ok {
						build["context"] = c
					}
					def["build"] = build
				} else if _, ok := args["context"]; ok {
					return nil, fmt.Errorf("context applies to a service built from a dockerfile")
				}
				if hp, ok := args["health_path"]; ok {
					def["health"] = map[string]any{"path": hp}
				}
				scale := map[string]any{}
				if v, ok := args["scale_min"]; ok {
					scale["min"] = v
				}
				if v, ok := args["scale_max"]; ok {
					scale["max"] = v
				}
				if len(scale) > 0 {
					def["scale"] = scale
				}
				instance, p, err := h.servicePath(args, "")
				if err != nil {
					return nil, err
				}
				out, err := h.serveInternal(r, http.MethodPut, p, def)
				if err != nil {
					return nil, err
				}
				return withInstance(instance, out), nil
			},
		},
		tool{
			name:  "container_service_list",
			title: "List container services",
			description: "Every service in a container instance, with its status, address and size, and the names of the instance's secrets. " +
				"An instance holds at most ten, so this is the whole list. " + serviceNote,
			required:    []string{"instance"},
			props:       map[string]any{"instance": instanceArg},
			annotations: readOnly,
			run: func(h *Handler, r *http.Request, args map[string]any) (any, error) {
				base, err := h.containerPath(args, "")
				if err != nil {
					return nil, err
				}
				in, _ := h.instanceOf("container", argString(args, "instance"))
				services, err := h.serveInternal(r, http.MethodGet, base+"/services", nil)
				if err != nil {
					return nil, err
				}
				secrets, err := h.serveInternal(r, http.MethodGet, base+"/secrets", nil)
				if err != nil {
					return nil, err
				}
				return map[string]any{"instance": in.Name, "services": services["services"], "secrets": secrets["secrets"]}, nil
			},
		},
		tool{
			name:  "container_service_get",
			title: "Check a container service",
			description: "One service: its status, address and definition. Poll this after container_service_start, or after its first request, " +
				"to see it go from building or starting to running. " + serviceNote,
			required:    []string{"instance", "name"},
			props:       map[string]any{"instance": instanceArg, "name": containerServiceArg},
			annotations: readOnly,
			run: func(h *Handler, r *http.Request, args map[string]any) (any, error) {
				instance, p, err := h.servicePath(args, "")
				if err != nil {
					return nil, err
				}
				out, err := h.serveInternal(r, http.MethodGet, p, nil)
				if err != nil {
					return nil, err
				}
				return withInstance(instance, out), nil
			},
		},
		tool{
			name:  "container_service_start",
			title: "Start a container service",
			description: "Build (if needed) and start a service now, rather than on its first request — and turn a stopped or failed one back on. " +
				"Returns at once with status 'starting'; a build can take minutes. Poll container_service_get.",
			required:    []string{"instance", "name"},
			props:       map[string]any{"instance": instanceArg, "name": containerServiceArg},
			annotations: map[string]any{"readOnlyHint": false, "destructiveHint": false, "idempotentHint": true},
			run: func(h *Handler, r *http.Request, args map[string]any) (any, error) {
				instance, p, err := h.servicePath(args, "/start")
				if err != nil {
					return nil, err
				}
				out, err := h.serveInternal(r, http.MethodPost, p, nil)
				if err != nil {
					return nil, err
				}
				return withInstance(instance, out), nil
			},
		},
		tool{
			name:  "container_service_stop",
			title: "Stop a container service",
			description: "Stop a service: its container is removed. Its definition and address are kept, requests answer 503, and " +
				"container_service_start (or deploying it again) brings it back. Requests in flight are cut off. Requires confirm: true.",
			required: []string{"instance", "name", "confirm"},
			props: map[string]any{
				"instance": instanceArg,
				"name":     containerServiceArg,
				"confirm":  map[string]any{"type": "boolean", "description": "Must be true: this takes a live endpoint down."},
			},
			annotations: map[string]any{"readOnlyHint": false, "destructiveHint": true, "idempotentHint": true},
			confirmable: true,
			run: func(h *Handler, r *http.Request, args map[string]any) (any, error) {
				instance, p, err := h.servicePath(args, "/stop")
				if err != nil {
					return nil, err
				}
				out, err := h.serveInternal(r, http.MethodPost, p, nil)
				if err != nil {
					return nil, err
				}
				return withInstance(instance, out), nil
			},
		},
		tool{
			name:  "container_service_remove",
			title: "Remove a container service",
			description: "Delete a service: its container and its definition are removed and its address stops answering. " +
				"Cannot be undone except by deploying it again. Requires confirm: true.",
			required: []string{"instance", "name", "confirm"},
			props: map[string]any{
				"instance": instanceArg,
				"name":     containerServiceArg,
				"confirm":  map[string]any{"type": "boolean", "description": "Must be true."},
			},
			annotations: map[string]any{"readOnlyHint": false, "destructiveHint": true, "idempotentHint": true},
			confirmable: true,
			run: func(h *Handler, r *http.Request, args map[string]any) (any, error) {
				instance, p, err := h.servicePath(args, "")
				if err != nil {
					return nil, err
				}
				out, err := h.serveInternal(r, http.MethodDelete, p, nil)
				if err != nil {
					return nil, err
				}
				return withInstance(instance, out), nil
			},
		},
		tool{
			name:  "container_service_logs",
			title: "Read a container service's logs",
			description: "What a service's container printed, oldest first, in pages of up to 500 lines; pass the returned cursor for the next page. " +
				"Best effort: an empty page comes with a `note` saying why. This is where to look when a service is 'failed' or does not answer.",
			required: []string{"instance", "name"},
			props: map[string]any{
				"instance": instanceArg,
				"name":     containerServiceArg,
				"build":    map[string]any{"type": "boolean", "description": "Read the log of the service's image BUILD instead of its container. Where to look when status is 'failed' with a build error."},
				"cursor":   map[string]any{"type": "string", "description": "Cursor from a previous page."},
			},
			annotations: readOnly,
			run: func(h *Handler, r *http.Request, args map[string]any) (any, error) {
				suffix := "/logs"
				if args["build"] == true {
					suffix = "/build-log"
				}
				q := url.Values{}
				if v := argString(args, "cursor"); v != "" {
					q.Set("cursor", v)
				}
				instance, p, err := h.servicePath(args, suffix+"?"+q.Encode())
				if err != nil {
					return nil, err
				}
				out, err := h.serveInternal(r, http.MethodGet, p, nil)
				if err != nil {
					return nil, err
				}
				return withInstance(instance, out), nil
			},
		},
		tool{
			name:  "container_secrets_set",
			title: "Set a container instance's secrets",
			description: "Set or delete secrets on a container instance. A service receives the ones its definition names (`secrets`) as environment " +
				"variables. Write-only: this returns the names that now exist, and no tool returns a value. A running service that names a changed " +
				"secret restarts with the new value. Names are A-Z, 0-9 and _, starting with a letter. Locally they are kept in memory and are gone " +
				"when the emulator restarts.",
			required: []string{"instance"},
			props: map[string]any{
				"instance": instanceArg,
				"set":      map[string]any{"type": "object", "description": "Secrets to set: { NAME: value }."},
				"unset":    map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "Names of secrets to delete."},
			},
			annotations: map[string]any{"readOnlyHint": false, "destructiveHint": false, "idempotentHint": true},
			run: func(h *Handler, r *http.Request, args map[string]any) (any, error) {
				p, err := h.containerPath(args, "/secrets")
				if err != nil {
					return nil, err
				}
				in, _ := h.instanceOf("container", argString(args, "instance"))
				body := map[string]any{}
				for _, k := range []string{"set", "unset"} {
					if v, ok := args[k]; ok {
						body[k] = v
					}
				}
				out, err := h.serveInternal(r, http.MethodPut, p, body)
				if err != nil {
					return nil, err
				}
				return withInstance(in.Name, out), nil
			},
		},
	)
}
