// The capability stubs handed to a function as `env.datastore`, `env.search`,
// `env.auth` and `env.channel`.
//
// HOW THESE WORK, AND WHY IT IS DIFFERENT FROM HOSTED
//
// Hosted, each stub is a direct in-process handle into the service itself: no HTTP, no
// credential, and the scoping (org, grants) is held on the platform's side of the sandbox
// boundary, where function code can neither read nor forge it.
//
// The emulator cannot reproduce that, and imitating it by re-implementing 25 methods
// against the Go managers would mean two implementations of every rule — with the copy
// used by functions being the one nobody exercises. So a stub call is dispatched
// IN-PROCESS against the emulator's own /v1 handlers: a synthetic http.Request served
// straight into the mux, no socket, no network. The behaviour a function sees is
// therefore the behaviour the REST API has, by construction.
//
// What still has to be enforced here, because it is not the HTTP layer's job:
//
//   GRANTS. `requireGrant` runs BEFORE dispatch, with the same ladder as an API key
//   (read < write < full) and the same instance-specific-overrides-service-wide rule. A
//   function granted `datastore:a` must not reach `datastore:b`, and locally that check
//   is the only thing standing between them — the emulator's auth store is dev-open, so
//   the synthetic request would otherwise be allowed anything.

package functions

import (
	"bytes"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"

	"github.com/altlimit/altengine/cli/internal/auth"
	"github.com/altlimit/altengine/cli/internal/common"
	"github.com/dop251/goja"
)

// bindings dispatches stub calls into the emulator's own data planes.
type bindings struct {
	mux http.Handler
	// token is any bearer string: the emulator's auth store is dev-open, so this only
	// has to be present. Grants are enforced before we ever get here.
	token string
	// host is the address this emulator actually answers on, stamped onto every internal
	// request. It matters because several services MINT URLS FROM THE REQUEST'S HOST — a
	// blob upload URL, a blob download URL, a channel subscribe URL — and httptest's
	// default host is `example.com`. A function asking for an upload URL would get one
	// pointing at example.com, which fails at whatever the client is, with no clue as to
	// why. Hosted these are absolute URLs to storage, so this is a difference that only
	// ever shows up locally, and only for the paths that hand a URL to someone else.
	host string
	// depth is the trigger-chain depth of the invocation these stubs belong to: non-zero only for
	// a function a triggered task runs. Every call carries it, so a write the function makes
	// fires its triggers one deeper and a function that writes what triggers it is cut off.
	depth int
}

// forInvocation is the bindings for one invocation: the shared ones, at that invocation's depth.
func (b *bindings) forInvocation(depth int) *bindings {
	c := *b
	c.depth = depth
	return &c
}

// context marks an internal request as a function's, at this invocation's depth.
func (b *bindings) context(req *http.Request) *http.Request {
	ctx := common.WithCaller(req.Context(), "function")
	return req.WithContext(common.WithTriggerDepth(ctx, b.depth))
}

// call is one stub method: the HTTP shape it maps to, and how it reads its arguments.
type call struct {
	method string
	level  auth.Level
	// levelFor overrides `level` when the grant a call needs depends on its ARGUMENTS.
	// Only channel.token does: minting a publish-capable token is a write, minting a
	// subscriber is a read, exactly as POST /tokens decides it. A static level here would
	// make the emulator the MORE PERMISSIVE of the two, which is the one direction of
	// divergence that actually costs something — a function that mints publish tokens
	// locally on a read grant, then 403s in production.
	levelFor func(args []goja.Value) auth.Level
	path     func(t target, args []goja.Value) (string, error)
	body     func(args []goja.Value) (any, error)
	unwrap   string // field to lift out of the response, "" to return the whole object
	minArgs  int
	// custom replaces the single-request path entirely, for the two blob methods that have no
	// REST equivalent because they are binding-only hosted (`put` writes bytes straight to
	// storage; `bytes` reads them back). Expressing them as the PUBLIC calls they are
	// equivalent to keeps the emulator's HTTP surface identical to the hosted one — inventing
	// an endpoint here would be a route that works locally and 404s in production.
	custom func(b *bindings, t target, args []goja.Value) (any, error)
	// customVM is `custom` for the one method whose answer is not data but an object of the
	// runtime's own: container.request resolves to a Response, which only the runtime can build.
	customVM func(vm *goja.Runtime, b *bindings, t target, args []goja.Value) (goja.Value, error)
	// unavailable marks a method that exists hosted and cannot run here, carrying the
	// sentence the caller gets instead. Only automation uses it: its runs happen on
	// enrolled desktops, and there is no local stand-in for an office full of PCs.
	//
	// The method is still DECLARED, with its real grant level, and the grant is still
	// checked before this fires — so the ladder stays shared and a call is refused here
	// for the same reason it would be refused in production. Leaving the service out
	// instead would make `env.automation` undefined locally and defined hosted, which
	// reads as a missing grant and sends the reader after the wrong bug.
	unavailable string
}

type target struct {
	instance  string
	namespace string
}

// stub builds one service's object with a Go function per method.
func (b *bindings) stub(vm *goja.Runtime, service string, grants map[string]string) (*goja.Object, error) {
	methods, ok := serviceMethods[service]
	if !ok {
		return nil, fmt.Errorf("unknown service %q", service)
	}
	obj := vm.NewObject()
	for name, spec := range methods {
		m := spec
		mName := name
		err := obj.Set(mName, func(fnCall goja.FunctionCall) goja.Value {
			v, err := b.invoke(vm, service, mName, m, grants, fnCall.Arguments)
			if err != nil {
				// As hosted: the thrown error carries the API's code and status as properties.
				jsErr := vm.NewGoError(err)
				if code, status, ok := codeOf(err); ok {
					_ = jsErr.Set("code", code)
					_ = jsErr.Set("status", status)
				}
				panic(jsErr)
			}
			// Every stub method is async hosted, so return a resolved promise and code
			// that awaits works identically in both places.
			p, resolveFn, _ := vm.NewPromise()
			_ = resolveFn(v)
			return vm.ToValue(p)
		})
		if err != nil {
			return nil, err
		}
	}
	return obj, nil
}

func (b *bindings) invoke(vm *goja.Runtime, service, name string, m call, grants map[string]string, args []goja.Value) (goja.Value, error) {
	if len(args) < m.minArgs {
		return nil, fmt.Errorf("env.%s.%s expects at least %d arguments", service, name, m.minArgs)
	}
	t, err := readTarget(args)
	if err != nil {
		return nil, fmt.Errorf("env.%s.%s: %w", service, name, err)
	}
	// THE blast-radius bound. Same ladder as an API key's grants.
	level := m.level
	if m.levelFor != nil {
		level = m.levelFor(args)
	}
	if err := auth.Require(&auth.Identity{Grants: auth.Grants(grants)}, service, t.instance, level); err != nil {
		return nil, fmt.Errorf("env.%s.%s: %w", service, name, err)
	}

	// After the grant, deliberately: a call the grant would have refused says so here too.
	if m.unavailable != "" {
		return nil, fmt.Errorf("env.%s.%s: %s", service, name, m.unavailable)
	}

	if m.customVM != nil {
		v, err := m.customVM(vm, b, t, args)
		if err != nil {
			return nil, fmt.Errorf("env.%s.%s: %w", service, name, err)
		}
		return v, nil
	}

	if m.custom != nil {
		v, err := m.custom(b, t, args)
		if err != nil {
			return nil, fmt.Errorf("env.%s.%s: %w", service, name, err)
		}
		return vm.ToValue(v), nil
	}

	path, err := m.path(t, args)
	if err != nil {
		return nil, fmt.Errorf("env.%s.%s: %w", service, name, err)
	}
	var payload []byte
	if m.body != nil {
		v, err := m.body(args)
		if err != nil {
			return nil, fmt.Errorf("env.%s.%s: %w", service, name, err)
		}
		if payload, err = json.Marshal(v); err != nil {
			return nil, err
		}
	}

	req := httptest.NewRequest(m.method, path, bytes.NewReader(payload))
	// The bearer is dev-open and holds everything; the function's own grants ride along, for the
	// routes whose outcome depends on the level beyond the one checked above (mailbox keep: only
	// `full` may move an expiry earlier).
	req = req.WithContext(auth.WithOnBehalfGrants(req.Context(), auth.Grants(grants)))
	req = b.context(req)
	b.stampHost(req)
	req.Header.Set("Authorization", "Bearer "+b.token)
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	b.mux.ServeHTTP(rec, req)

	var decoded any
	if rec.Body.Len() > 0 {
		if err := json.Unmarshal(rec.Body.Bytes(), &decoded); err != nil {
			return nil, fmt.Errorf("env.%s.%s: unreadable response", service, name)
		}
	}
	if rec.Code >= 400 {
		return nil, fmt.Errorf("env.%s.%s: %w", service, name, &codedErr{msg: errMessage(decoded, rec.Code), code: errCode(decoded), status: rec.Code})
	}
	if m.unwrap != "" {
		if obj, ok := decoded.(map[string]any); ok {
			if v, ok := obj[m.unwrap]; ok {
				return vm.ToValue(v), nil
			}
		}
	}
	return vm.ToValue(decoded), nil
}

// stampHost points an internal request at the address the emulator is reachable on, so a
// URL minted from it works for whoever is handed it. Left alone when the address is not
// known, which keeps httptest's own default for the unit tests that construct bindings
// directly.
func (b *bindings) stampHost(req *http.Request) {
	if b.host == "" {
		return
	}
	req.Host = b.host
	req.URL.Host = b.host
}

// do makes one in-process request and decodes it, so the custom methods below report errors
// exactly as invoke does. A non-JSON response comes back as raw bytes, which is how `bytes`
// gets a file rather than a parse failure.
func (b *bindings) do(method, path, contentType string, payload []byte, accept ...int) (any, error) {
	req := b.context(httptest.NewRequest(method, path, bytes.NewReader(payload)))
	b.stampHost(req)
	req.Header.Set("Authorization", "Bearer "+b.token)
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	req.ContentLength = int64(len(payload))
	rec := httptest.NewRecorder()
	b.mux.ServeHTTP(rec, req)

	var decoded any
	isJSON := strings.HasPrefix(rec.Header().Get("Content-Type"), "application/json")
	if rec.Body.Len() > 0 && isJSON {
		if err := json.Unmarshal(rec.Body.Bytes(), &decoded); err != nil {
			return nil, fmt.Errorf("unreadable response")
		}
	}
	accepted := false
	for _, c := range accept {
		accepted = accepted || rec.Code == c
	}
	if rec.Code >= 400 && !accepted {
		return nil, &codedErr{msg: errMessage(decoded, rec.Code), code: errCode(decoded), status: rec.Code}
	}
	if !isJSON {
		return rec.Body.Bytes(), nil
	}
	return decoded, nil
}

// codedErr is a binding failure with the code and status the hosted stub gives a function.
// Its text is what the function has always seen; the code and status ride along as properties.
type codedErr struct {
	msg, code string
	status    int
}

func (e *codedErr) Error() string { return e.msg }

// codeOf finds the code and status behind a binding failure, wherever it was wrapped.
func codeOf(err error) (string, int, bool) {
	var ce *codedErr
	if errors.As(err, &ce) && ce.code != "" {
		return ce.code, ce.status, true
	}
	var ae *common.APIError
	if errors.As(err, &ae) {
		return ae.Code, ae.Status, true
	}
	return "", 0, false
}

func errCode(decoded any) string {
	if obj, ok := decoded.(map[string]any); ok {
		if e, ok := obj["error"].(map[string]any); ok {
			code, _ := e["code"].(string)
			return code
		}
	}
	return ""
}

// errMessage lifts the API's error message out, so a function sees the same text the
// REST caller would rather than a bare status.
func errMessage(decoded any, status int) string {
	if obj, ok := decoded.(map[string]any); ok {
		if e, ok := obj["error"].(map[string]any); ok {
			code, _ := e["code"].(string)
			msg, _ := e["message"].(string)
			if msg != "" {
				if code != "" {
					return code + ": " + msg
				}
				return msg
			}
		}
	}
	return fmt.Sprintf("request failed with status %d", status)
}

var errTargetRequired = &codedErr{msg: "target.instance is required", code: "INVALID_ARGUMENT", status: 400}

// readTarget reads the { instance, namespace } first argument every stub method takes.
func readTarget(args []goja.Value) (target, error) {
	if len(args) == 0 {
		return target{}, errTargetRequired
	}
	obj, ok := args[0].(*goja.Object)
	if !ok {
		return target{}, errTargetRequired
	}
	inst := ""
	if v := obj.Get("instance"); v != nil && !goja.IsUndefined(v) {
		inst = v.String()
	}
	if inst == "" {
		return target{}, errTargetRequired
	}
	ns := ""
	if v := obj.Get("namespace"); v != nil && !goja.IsUndefined(v) && !goja.IsNull(v) {
		ns = v.String()
	}
	// `_default` is only the URL spelling of the empty namespace; accept it so someone
	// copying it out of a REST path is not told it is reserved.
	if ns == "_default" {
		ns = ""
	}
	return target{instance: inst, namespace: ns}, nil
}

func arg(args []goja.Value, i int) goja.Value {
	if i < len(args) {
		return args[i]
	}
	return goja.Undefined()
}

func argStr(args []goja.Value, i int) string {
	v := arg(args, i)
	if goja.IsUndefined(v) || goja.IsNull(v) {
		return ""
	}
	return v.String()
}

func argAny(args []goja.Value, i int) any {
	v := arg(args, i)
	if goja.IsUndefined(v) || goja.IsNull(v) {
		return nil
	}
	return v.Export()
}

// txnDeletes reports whether a transaction's operations include a delete.
func txnDeletes(ops any) bool {
	list, ok := ops.([]any)
	if !ok {
		return false
	}
	for _, o := range list {
		if m, ok := o.(map[string]any); ok && m["op"] == "delete" {
			return true
		}
	}
	return false
}

// nsSegment spells the namespace the way the URL does.
func nsSegment(ns string) string {
	if ns == "" {
		return "_default"
	}
	return url.PathEscape(ns)
}

// readBytes turns whatever user code passed into bytes. Strings, ArrayBuffers and typed arrays
// all cross the hosted RPC boundary, so all three have to work here or a function that stores an
// image locally would need different code than the one that stores it in production.
func readBytes(v goja.Value) ([]byte, error) {
	if v == nil || goja.IsUndefined(v) || goja.IsNull(v) {
		return nil, fmt.Errorf("content is required")
	}
	switch x := v.Export().(type) {
	case string:
		return []byte(x), nil
	case []byte:
		return x, nil
	case goja.ArrayBuffer:
		return x.Bytes(), nil
	}
	return nil, fmt.Errorf("content must be a string, an ArrayBuffer, or a typed array")
}

// mailBody is a send or reply's message argument, with each attachment's `content` turned into
// the base64 text the HTTP route takes. A function may hand bytes — an ArrayBuffer, a Uint8Array
// or another typed array (read in the platform's little-endian byte order) — or base64 text, as
// hosted. A DataView carries no bytes across this runtime's export, so it reaches the route as an
// object and is refused there with the hosted message; wrap its buffer in a Uint8Array instead.
func mailBody(v any) map[string]any {
	o, _ := v.(map[string]any)
	if o == nil {
		return map[string]any{}
	}
	list, ok := o["attachments"].([]any)
	if !ok {
		return o
	}
	for _, item := range list {
		a, ok := item.(map[string]any)
		if !ok {
			continue
		}
		var b []byte
		switch x := a["content"].(type) {
		case []byte:
			b = x
		case goja.ArrayBuffer:
			b = x.Bytes()
		case []int8, []uint16, []int16, []uint32, []int32, []float32, []float64, []int64, []uint64:
			var buf bytes.Buffer
			if binary.Write(&buf, binary.LittleEndian, x) != nil {
				continue
			}
			b = buf.Bytes()
		default:
			continue
		}
		a["content"] = base64.StdEncoding.EncodeToString(b)
	}
	return o
}

// optField reads one field out of an options OBJECT argument, or nil when the argument or the
// field is absent. The stubs take named options rather than positional parameters (hosted does
// the same) so a later addition cannot shift an existing caller's arguments.
func optField(args []goja.Value, i int, field string) any {
	m, ok := argAny(args, i).(map[string]any)
	if !ok {
		return nil
	}
	v, ok := m[field]
	if !ok {
		return nil
	}
	return v
}

func esc(s string) string { return url.PathEscape(s) }

// serviceMethods maps every stub method onto its REST equivalent. The signatures match the
// hosted service's bindings exactly — a function written against the hosted stubs runs here
// unchanged, which is the entire point.
var serviceMethods = map[string]map[string]call{
	"datastore": {
		"put": {
			method: "POST", level: auth.Write, minArgs: 3, unwrap: "",
			path: func(t target, a []goja.Value) (string, error) {
				return fmt.Sprintf("/v1/datastore/%s/ns/%s/col/%s/documents", esc(t.instance), nsSegment(t.namespace), esc(argStr(a, 1))), nil
			},
			body: func(a []goja.Value) (any, error) { return map[string]any{"documents": argAny(a, 2)}, nil },
		},
		"get": {
			method: "POST", level: auth.Read, minArgs: 3,
			path: func(t target, a []goja.Value) (string, error) {
				return fmt.Sprintf("/v1/datastore/%s/ns/%s/col/%s/documents/get", esc(t.instance), nsSegment(t.namespace), esc(argStr(a, 1))), nil
			},
			body: func(a []goja.Value) (any, error) { return map[string]any{"keys": argAny(a, 2)}, nil },
		},
		// `full`, matching the hosted stub. This was `write` and let a function delete
		// locally that would 403 in production — the works-here-fails-there divergence the
		// emulator exists to prevent.
		"delete": {
			method: "POST", level: auth.Full, minArgs: 3,
			path: func(t target, a []goja.Value) (string, error) {
				return fmt.Sprintf("/v1/datastore/%s/ns/%s/col/%s/documents/delete", esc(t.instance), nsSegment(t.namespace), esc(argStr(a, 1))), nil
			},
			body: func(a []goja.Value) (any, error) { return map[string]any{"keys": argAny(a, 2)}, nil },
		},
		"query": {
			method: "POST", level: auth.Read, minArgs: 3,
			path: func(t target, a []goja.Value) (string, error) {
				return fmt.Sprintf("/v1/datastore/%s/ns/%s/col/%s/query", esc(t.instance), nsSegment(t.namespace), esc(argStr(a, 1))), nil
			},
			body: func(a []goja.Value) (any, error) { return argAny(a, 2), nil },
		},
		"aggregate": {
			method: "POST", level: auth.Read, minArgs: 3,
			path: func(t target, a []goja.Value) (string, error) {
				return fmt.Sprintf("/v1/datastore/%s/ns/%s/col/%s/aggregate", esc(t.instance), nsSegment(t.namespace), esc(argStr(a, 1))), nil
			},
			body: func(a []goja.Value) (any, error) { return argAny(a, 2), nil },
		},
		// The headline capability: a cross-collection transaction is exactly what an
		// end-user identity token structurally cannot do, and the reason this service
		// exists at all.
		"transaction": {
			method: "POST", level: auth.Write, minArgs: 2,
			// A transaction that carries a delete op is a delete, and a delete takes `full` —
			// as the hosted stub decides it. Left at `write`, a function would delete locally
			// on a grant that 403s in production.
			levelFor: func(a []goja.Value) auth.Level {
				if txnDeletes(argAny(a, 1)) {
					return auth.Full
				}
				return auth.Write
			},
			path: func(t target, a []goja.Value) (string, error) {
				return fmt.Sprintf("/v1/datastore/%s/ns/%s/transaction", esc(t.instance), nsSegment(t.namespace)), nil
			},
			body: func(a []goja.Value) (any, error) { return map[string]any{"operations": argAny(a, 1)}, nil },
		},
		"listIndexes": {
			method: "GET", level: auth.Read, minArgs: 2,
			path: func(t target, a []goja.Value) (string, error) {
				return fmt.Sprintf("/v1/datastore/%s/ns/%s/col/%s/indexes", esc(t.instance), nsSegment(t.namespace), esc(argStr(a, 1))), nil
			},
		},
		// `write`, matching the hosted stub — this was `full`, so a function correctly
		// granted write could not create an index locally though production allows it.
		"createIndex": {
			method: "POST", level: auth.Write, minArgs: 3,
			path: func(t target, a []goja.Value) (string, error) {
				return fmt.Sprintf("/v1/datastore/%s/ns/%s/col/%s/indexes", esc(t.instance), nsSegment(t.namespace), esc(argStr(a, 1))), nil
			},
			body: func(a []goja.Value) (any, error) {
				unique := false
				if v := arg(a, 3); !goja.IsUndefined(v) {
					unique = v.ToBoolean()
				}
				return map[string]any{"fields": argAny(a, 2), "unique": unique}, nil
			},
		},
		// `full`, not the `write` that creates one: dropping an index un-serves every query
		// that relied on it, which the structural guard then rejects.
		"deleteIndex": {
			method: "DELETE", level: auth.Full, minArgs: 3,
			path: func(t target, a []goja.Value) (string, error) {
				return fmt.Sprintf("/v1/datastore/%s/ns/%s/col/%s/indexes/%v", esc(t.instance), nsSegment(t.namespace), esc(argStr(a, 1)), esc(argStr(a, 2))), nil
			},
		},
	},
	"search": {
		"index": {
			method: "POST", level: auth.Write, minArgs: 3,
			path: func(t target, a []goja.Value) (string, error) {
				return fmt.Sprintf("/v1/search/%s/ns/%s/idx/%s/documents", esc(t.instance), nsSegment(t.namespace), esc(argStr(a, 1))), nil
			},
			body: func(a []goja.Value) (any, error) { return map[string]any{"documents": argAny(a, 2)}, nil },
		},
		"get": {
			method: "POST", level: auth.Read, minArgs: 3,
			path: func(t target, a []goja.Value) (string, error) {
				return fmt.Sprintf("/v1/search/%s/ns/%s/idx/%s/documents/get", esc(t.instance), nsSegment(t.namespace), esc(argStr(a, 1))), nil
			},
			body: func(a []goja.Value) (any, error) { return map[string]any{"ids": argAny(a, 2)}, nil },
		},
		// `full`, matching the hosted stub — same fix as datastore.delete above.
		"delete": {
			method: "POST", level: auth.Full, minArgs: 3,
			path: func(t target, a []goja.Value) (string, error) {
				return fmt.Sprintf("/v1/search/%s/ns/%s/idx/%s/documents/delete", esc(t.instance), nsSegment(t.namespace), esc(argStr(a, 1))), nil
			},
			body: func(a []goja.Value) (any, error) { return map[string]any{"ids": argAny(a, 2)}, nil },
		},
		"search": {
			method: "POST", level: auth.Read, minArgs: 3,
			path: func(t target, a []goja.Value) (string, error) {
				return fmt.Sprintf("/v1/search/%s/ns/%s/idx/%s/search", esc(t.instance), nsSegment(t.namespace), esc(argStr(a, 1))), nil
			},
			body: func(a []goja.Value) (any, error) { return argAny(a, 2), nil },
		},
		"schema": {
			method: "GET", level: auth.Read, minArgs: 2,
			path: func(t target, a []goja.Value) (string, error) {
				return fmt.Sprintf("/v1/search/%s/ns/%s/idx/%s/schema", esc(t.instance), nsSegment(t.namespace), esc(argStr(a, 1))), nil
			},
		},
		"listIndexes": {
			method: "GET", level: auth.Read, minArgs: 1,
			path: func(t target, a []goja.Value) (string, error) {
				q := url.Values{}
				if v := optField(a, 1, "q"); v != nil {
					q.Set("q", fmt.Sprint(v))
				}
				if v := optField(a, 1, "limit"); v != nil {
					q.Set("limit", fmt.Sprintf("%v", v))
				}
				p := fmt.Sprintf("/v1/search/%s/ns/%s/idx", esc(t.instance), nsSegment(t.namespace))
				if len(q) > 0 {
					p += "?" + q.Encode()
				}
				return p, nil
			},
		},
		// `full`, not write: this destroys the whole index, not documents in it.
		"deleteIndex": {
			method: "DELETE", level: auth.Full, minArgs: 2,
			path: func(t target, a []goja.Value) (string, error) {
				return fmt.Sprintf("/v1/search/%s/ns/%s/idx/%s", esc(t.instance), nsSegment(t.namespace), esc(argStr(a, 1))), nil
			},
		},
	},
	"channel": {
		"publish": {
			method: "POST", level: auth.Write, minArgs: 3, unwrap: "",
			path: func(t target, a []goja.Value) (string, error) {
				return fmt.Sprintf("/v1/channel/%s/publish", esc(t.instance)), nil
			},
			body: func(a []goja.Value) (any, error) {
				return map[string]any{"channel": argStr(a, 1), "data": argAny(a, 2)}, nil
			},
		},
		// Mint a subscriber token. The options object is camelCase because that is what the
		// hosted stub takes; the REST body is snake_case. Translating here rather than
		// accepting both is deliberate — a function that works locally with `ttl_seconds`
		// would silently fall back to the default TTL in production, where the field is
		// simply not read.
		"token": {
			method: "POST", level: auth.Read, minArgs: 1,
			levelFor: func(a []goja.Value) auth.Level {
				if pub := optField(a, 1, "publish"); pub != nil && pub != false {
					return auth.Write
				}
				return auth.Read
			},
			path: func(t target, a []goja.Value) (string, error) {
				return fmt.Sprintf("/v1/channel/%s/tokens", esc(t.instance)), nil
			},
			body: func(a []goja.Value) (any, error) {
				out := map[string]any{}
				for stub, rest := range map[string]string{
					"channels": "channels", "ttlSeconds": "ttl_seconds",
					"publish": "publish", "presenceId": "presence_id",
				} {
					if v := optField(a, 1, stub); v != nil {
						out[rest] = v
					}
				}
				return out, nil
			},
		},
		"presence": {
			method: "GET", level: auth.Read, minArgs: 2,
			path: func(t target, a []goja.Value) (string, error) {
				return fmt.Sprintf("/v1/channel/%s/presence?channel=%s", esc(t.instance), url.QueryEscape(argStr(a, 1))), nil
			},
		},
	},
	// Blob. `put` and `bytes` are the only methods here that are not one REST call: hosted they
	// reach storage directly, and there is no public endpoint for either. Rather than invent one
	// — a route that would work locally and 404 in production — they are composed from the calls
	// a REST client would actually make.
	"blob": {
		"put": {
			level: auth.Write, minArgs: 3,
			custom: func(b *bindings, t target, a []goja.Value) (any, error) {
				content, err := readBytes(arg(a, 2))
				if err != nil {
					return nil, err
				}
				opts, _ := argAny(a, 3).(map[string]any)
				mint := map[string]any{"name": argStr(a, 1), "size": len(content)}
				if v, ok := opts["contentType"]; ok {
					mint["content_type"] = v
				}
				for from, to := range map[string]string{"public": "public", "meta": "meta"} {
					if v, ok := opts[from]; ok {
						mint[to] = v
					}
				}
				payload, _ := json.Marshal(mint)
				res, err := b.do("POST", fmt.Sprintf("/v1/blob/%s/uploads", esc(t.instance)), "application/json", payload)
				if err != nil {
					return nil, err
				}
				minted, _ := res.(map[string]any)
				uploadURL, _ := minted["upload_url"].(string)
				headers, _ := minted["required_headers"].(map[string]any)
				ct, _ := headers["content-type"].(string)
				u, err := url.Parse(uploadURL)
				if err != nil || uploadURL == "" {
					return nil, fmt.Errorf("the upload URL was unreadable")
				}
				if _, err := b.do("PUT", u.RequestURI(), ct, content); err != nil {
					return nil, err
				}
				// Read it back, so the caller gets the finished record with its public URL —
				// the same return value the hosted stub gives.
				got, err := b.do("GET", fmt.Sprintf("/v1/blob/%s/%s", esc(t.instance), esc(fmt.Sprint(minted["id"]))), "", nil)
				if err != nil {
					return nil, err
				}
				if obj, ok := got.(map[string]any); ok {
					return obj["blob"], nil
				}
				return got, nil
			},
		},
		"bytes": {
			level: auth.Read, minArgs: 2,
			custom: func(b *bindings, t target, a []goja.Value) (any, error) {
				got, err := b.do("GET", fmt.Sprintf("/v1/blob/%s/%s", esc(t.instance), esc(argStr(a, 1))), "", nil)
				if err != nil {
					return nil, err
				}
				obj, _ := got.(map[string]any)
				dl, _ := obj["download_url"].(string)
				u, err := url.Parse(dl)
				if err != nil || dl == "" {
					return nil, fmt.Errorf("this blob has no download URL")
				}
				raw, err := b.do("GET", u.RequestURI(), "", nil)
				if err != nil {
					return nil, err
				}
				body, _ := raw.([]byte)
				return body, nil
			},
		},
		"uploadUrl": {
			method: "POST", level: auth.Write, minArgs: 2,
			path: func(t target, a []goja.Value) (string, error) {
				return fmt.Sprintf("/v1/blob/%s/uploads", esc(t.instance)), nil
			},
			body: func(a []goja.Value) (any, error) {
				o, _ := argAny(a, 1).(map[string]any)
				out := map[string]any{}
				for from, to := range map[string]string{"name": "name", "size": "size", "contentType": "content_type", "public": "public", "meta": "meta"} {
					if v, ok := o[from]; ok {
						out[to] = v
					}
				}
				return out, nil
			},
		},
		"get": {
			method: "GET", level: auth.Read, minArgs: 2,
			path: func(t target, a []goja.Value) (string, error) {
				return fmt.Sprintf("/v1/blob/%s/%s", esc(t.instance), esc(argStr(a, 1))), nil
			},
		},
		"list": {
			method: "GET", level: auth.Read, minArgs: 1,
			path: func(t target, a []goja.Value) (string, error) {
				o, _ := argAny(a, 1).(map[string]any)
				q := url.Values{}
				for from, to := range map[string]string{"prefix": "prefix", "limit": "limit", "cursor": "cursor"} {
					if v, ok := o[from]; ok && v != nil {
						q.Set(to, fmt.Sprint(v))
					}
				}
				return fmt.Sprintf("/v1/blob/%s?%s", esc(t.instance), q.Encode()), nil
			},
		},
		"setPublic": {
			method: "POST", level: auth.Write, minArgs: 2, unwrap: "blob",
			path: func(t target, a []goja.Value) (string, error) {
				return fmt.Sprintf("/v1/blob/%s/%s/public", esc(t.instance), esc(argStr(a, 1))), nil
			},
			body: func(a []goja.Value) (any, error) {
				pub := true
				if v := arg(a, 2); !goja.IsUndefined(v) && !goja.IsNull(v) {
					pub = v.ToBoolean()
				}
				return map[string]any{"public": pub}, nil
			},
		},
		"delete": {
			method: "POST", level: auth.Full, minArgs: 2,
			path: func(t target, a []goja.Value) (string, error) {
				return fmt.Sprintf("/v1/blob/%s/delete", esc(t.instance)), nil
			},
			body: func(a []goja.Value) (any, error) { return map[string]any{"ids": argAny(a, 1)}, nil },
		},
	},
	// Containers. `run` returns as soon as the container starts — there is nothing to await,
	// which is the same shape hosted and the reason a completion function exists at all.
	"container": {
		"run": {
			method: "POST", level: auth.Write, minArgs: 2, unwrap: "job",
			path: func(t target, a []goja.Value) (string, error) {
				return fmt.Sprintf("/v1/container/%s", esc(t.instance)), nil
			},
			body: func(a []goja.Value) (any, error) { return argAny(a, 1), nil },
		},
		"get": {
			method: "GET", level: auth.Read, minArgs: 2, unwrap: "job",
			path: func(t target, a []goja.Value) (string, error) {
				return fmt.Sprintf("/v1/container/%s/%s", esc(t.instance), esc(argStr(a, 1))), nil
			},
		},
		"list": {
			method: "GET", level: auth.Read, minArgs: 1,
			path: func(t target, a []goja.Value) (string, error) {
				o, _ := argAny(a, 1).(map[string]any)
				q := url.Values{}
				for from, to := range map[string]string{"status": "status", "limit": "limit", "before": "before"} {
					if v, ok := o[from]; ok && v != nil {
						q.Set(to, fmt.Sprint(v))
					}
				}
				return fmt.Sprintf("/v1/container/%s?%s", esc(t.instance), q.Encode()), nil
			},
		},
		"cancel": {
			method: "POST", level: auth.Write, minArgs: 2, unwrap: "job",
			path: func(t target, a []goja.Value) (string, error) {
				return fmt.Sprintf("/v1/container/%s/%s/cancel", esc(t.instance), esc(argStr(a, 1))), nil
			},
		},
		"logs": {
			method: "GET", level: auth.Read, minArgs: 2,
			path: func(t target, a []goja.Value) (string, error) {
				q := url.Values{}
				if c := argStr(a, 2); c != "" {
					q.Set("cursor", c)
				}
				return fmt.Sprintf("/v1/container/%s/%s/logs?%s", esc(t.instance), esc(argStr(a, 1)), q.Encode()), nil
			},
		},
		// Container SERVICES — long-lived endpoints. `request` sends one a Request and resolves
		// to its Response, through the same forwarder its address is served by; it is how a
		// service with `public: false` is reached at all. See servicebinding.go.
		"request": {level: auth.Write, minArgs: 3, customVM: containerRequest},
		"service": {
			method: "GET", level: auth.Read, minArgs: 2, unwrap: "service",
			path: func(t target, a []goja.Value) (string, error) {
				return containerServicePath(t, argStr(a, 1)), nil
			},
		},
	},
	"auth": {
		"verifyToken": {
			method: "POST", level: auth.Read, minArgs: 2,
			path: func(t target, a []goja.Value) (string, error) {
				return fmt.Sprintf("/v1/auth/%s/token/verify", esc(t.instance)), nil
			},
			body: func(a []goja.Value) (any, error) { return map[string]any{"token": argStr(a, 1)}, nil },
		},
		"getUser": {
			method: "GET", level: auth.Read, minArgs: 2,
			path: func(t target, a []goja.Value) (string, error) {
				return fmt.Sprintf("/admin/auth/%s/users/%s", esc(t.instance), esc(argStr(a, 1))), nil
			},
		},
		"listUsers": {
			method: "GET", level: auth.Read, minArgs: 1,
			path: func(t target, a []goja.Value) (string, error) {
				q := url.Values{}
				if o, ok := arg(a, 1).(*goja.Object); ok {
					if v := o.Get("q"); v != nil && !goja.IsUndefined(v) {
						q.Set("q", v.String())
					}
					if v := o.Get("limit"); v != nil && !goja.IsUndefined(v) {
						q.Set("limit", v.String())
					}
				}
				p := fmt.Sprintf("/admin/auth/%s/users", esc(t.instance))
				if len(q) > 0 {
					p += "?" + q.Encode()
				}
				return p, nil
			},
		},
		"setClaims": {
			method: "PUT", level: auth.Write, minArgs: 3,
			path: func(t target, a []goja.Value) (string, error) {
				return fmt.Sprintf("/admin/auth/%s/users/%s/claims", esc(t.instance), esc(argStr(a, 1))), nil
			},
			body: func(a []goja.Value) (any, error) { return map[string]any{"claims": argAny(a, 2)}, nil },
		},
		"setProfile": {
			method: "POST", level: auth.Write, minArgs: 3,
			path: func(t target, a []goja.Value) (string, error) {
				return fmt.Sprintf("/admin/auth/%s/users/%s/profile", esc(t.instance), esc(argStr(a, 1))), nil
			},
			body: func(a []goja.Value) (any, error) { return map[string]any{"profile": argAny(a, 2)}, nil },
		},
		"setDisabled": {
			method: "PUT", level: auth.Write, minArgs: 3,
			path: func(t target, a []goja.Value) (string, error) {
				return fmt.Sprintf("/admin/auth/%s/users/%s/disabled", esc(t.instance), esc(argStr(a, 1))), nil
			},
			body: func(a []goja.Value) (any, error) {
				return map[string]any{"disabled": arg(a, 2).ToBoolean()}, nil
			},
		},
		"deleteUser": {
			method: "DELETE", level: auth.Full, minArgs: 2,
			path: func(t target, a []goja.Value) (string, error) {
				return fmt.Sprintf("/admin/auth/%s/users/%s", esc(t.instance), esc(argStr(a, 1))), nil
			},
		},
		"revokeSessions": {
			method: "POST", level: auth.Write, minArgs: 2,
			path: func(t target, a []goja.Value) (string, error) {
				return fmt.Sprintf("/admin/auth/%s/users/%s/revoke", esc(t.instance), esc(argStr(a, 1))), nil
			},
		},
	},
	// Mailbox. The case it exists for is a route that calls a function: the message arrives as
	// the request body, and the natural next step is to reply. Every method is the /v1 call it
	// maps to, so the send mode, the reply rule and the caps apply exactly as over HTTP.
	"mailbox": {
		// Only the address fields and the send mode, as the hosted stub returns.
		"info": {
			level: auth.Read, minArgs: 1,
			custom: func(b *bindings, t target, a []goja.Value) (any, error) {
				got, err := b.do("GET", "/v1/mailbox/"+esc(t.instance), "", nil)
				if err != nil {
					return nil, err
				}
				obj, _ := got.(map[string]any)
				return map[string]any{"domain": obj["domain"], "address": obj["address"], "pattern": obj["pattern"], "sendMode": obj["sendMode"]}, nil
			},
		},
		"list": {
			method: "GET", level: auth.Read, minArgs: 1,
			path: func(t target, a []goja.Value) (string, error) {
				o, _ := argAny(a, 1).(map[string]any)
				q := url.Values{}
				if v, ok := o["to"].(string); ok && v != "" {
					q.Set("to", v)
				}
				if v, ok := o["direction"].(string); ok && (v == "in" || v == "out") {
					q.Set("direction", v)
				}
				if o["unread"] == true {
					q.Set("unread", "1")
				}
				if v, ok := o["cursor"].(string); ok && v != "" {
					q.Set("cursor", v)
				}
				if v, ok := o["limit"]; ok && v != nil {
					q.Set("limit", fmt.Sprint(v))
				}
				return fmt.Sprintf("/v1/mailbox/%s/messages?%s", esc(t.instance), q.Encode()), nil
			},
		},
		"get": {
			method: "GET", level: auth.Read, minArgs: 2, unwrap: "message",
			path: func(t target, a []goja.Value) (string, error) {
				return fmt.Sprintf("/v1/mailbox/%s/messages/%s", esc(t.instance), esc(argStr(a, 1))), nil
			},
		},
		// A new message: a `replyToMessageId` in it is ignored, as hosted — `reply` is the
		// threaded path.
		"send": {
			method: "POST", level: auth.Write, minArgs: 2, unwrap: "message",
			path: func(t target, a []goja.Value) (string, error) {
				return fmt.Sprintf("/v1/mailbox/%s/send", esc(t.instance)), nil
			},
			body: func(a []goja.Value) (any, error) {
				o := mailBody(argAny(a, 1))
				delete(o, "replyToMessageId")
				return o, nil
			},
		},
		"reply": {
			method: "POST", level: auth.Write, minArgs: 2, unwrap: "message",
			path: func(t target, a []goja.Value) (string, error) {
				return fmt.Sprintf("/v1/mailbox/%s/messages/%s/reply", esc(t.instance), esc(argStr(a, 1))), nil
			},
			body: func(a []goja.Value) (any, error) {
				return mailBody(argAny(a, 2)), nil
			},
		},
		// Keep one message `days` (1–90) from now; returns its summary.
		"keep": {
			method: "POST", level: auth.Write, minArgs: 2, unwrap: "message",
			path: func(t target, a []goja.Value) (string, error) {
				return fmt.Sprintf("/v1/mailbox/%s/messages/%s/keep", esc(t.instance), esc(argStr(a, 1))), nil
			},
			body: func(a []goja.Value) (any, error) {
				return map[string]any{"days": argAny(a, 2)}, nil
			},
		},
		"markRead": {
			method: "POST", level: auth.Write, minArgs: 2,
			path: func(t target, a []goja.Value) (string, error) {
				return fmt.Sprintf("/v1/mailbox/%s/messages/%s/read", esc(t.instance), esc(argStr(a, 1))), nil
			},
		},
		"listAddresses": {
			method: "GET", level: auth.Read, minArgs: 1,
			path: func(t target, a []goja.Value) (string, error) {
				o, _ := argAny(a, 1).(map[string]any)
				q := url.Values{}
				if v, ok := o["cursor"].(string); ok && v != "" {
					q.Set("cursor", v)
				}
				if v, ok := o["limit"]; ok && v != nil {
					q.Set("limit", fmt.Sprint(v))
				}
				return fmt.Sprintf("/v1/mailbox/%s/addresses?%s", esc(t.instance), q.Encode()), nil
			},
		},
		// `local` omitted mints an unguessable name, as hosted.
		"createAddress": {
			method: "POST", level: auth.Write, minArgs: 1,
			path: func(t target, a []goja.Value) (string, error) {
				return fmt.Sprintf("/v1/mailbox/%s/addresses", esc(t.instance)), nil
			},
			body: func(a []goja.Value) (any, error) {
				o, _ := argAny(a, 1).(map[string]any)
				if o == nil {
					o = map[string]any{}
				}
				return o, nil
			},
		},
		"disableAddress": {
			method: "DELETE", level: auth.Write, minArgs: 2,
			path: func(t target, a []goja.Value) (string, error) {
				return fmt.Sprintf("/v1/mailbox/%s/addresses/%s", esc(t.instance), esc(argStr(a, 1))), nil
			},
		},
		"delete": {
			method: "DELETE", level: auth.Full, minArgs: 2,
			path: func(t target, a []goja.Value) (string, error) {
				return fmt.Sprintf("/v1/mailbox/%s/messages/%s", esc(t.instance), esc(argStr(a, 1))), nil
			},
		},
	},
	// Tasks. The cases it exists for: a request that must not wait for slow work ("add a task,
	// answer at once"), a task that schedules the next one, and a pull queue a function drains on a
	// schedule. Reading is `read`, adding and working tasks is `write`, and changing a queue is
	// `full` — whoever receives a queue's tasks runs them with ITS grants. A task added here keeps
	// the invocation's trigger depth: an explicit add is the author's own recursion, allowed, but
	// never a way to reset a trigger chain's count.
	"tasks": {
		"queues": {
			method: "GET", level: auth.Read, minArgs: 1, unwrap: "queues",
			path: func(t target, a []goja.Value) (string, error) {
				return fmt.Sprintf("/v1/tasks/%s/queues", esc(t.instance)), nil
			},
		},
		// Not `queue`: hosted, that name is taken by the entrypoint's own queue handler.
		"getQueue": {
			method: "GET", level: auth.Read, minArgs: 2, unwrap: "queue",
			path: func(t target, a []goja.Value) (string, error) {
				return fmt.Sprintf("/v1/tasks/%s/queues/%s", esc(t.instance), esc(argStr(a, 1))), nil
			},
		},
		"createQueue": {
			method: "POST", level: auth.Full, minArgs: 2, unwrap: "queue",
			path: func(t target, a []goja.Value) (string, error) {
				return fmt.Sprintf("/v1/tasks/%s/queues", esc(t.instance)), nil
			},
			body: func(a []goja.Value) (any, error) {
				out := map[string]any{}
				if o, ok := argAny(a, 2).(map[string]any); ok {
					for k, v := range o {
						out[k] = v
					}
				}
				out["name"] = argStr(a, 1)
				return out, nil
			},
		},
		"updateQueue": {
			method: "PATCH", level: auth.Full, minArgs: 3, unwrap: "queue",
			path: func(t target, a []goja.Value) (string, error) {
				return fmt.Sprintf("/v1/tasks/%s/queues/%s", esc(t.instance), esc(argStr(a, 1))), nil
			},
			body: func(a []goja.Value) (any, error) { return argAny(a, 2), nil },
		},
		"pauseQueue": {
			method: "POST", level: auth.Full, minArgs: 2, unwrap: "queue",
			path: func(t target, a []goja.Value) (string, error) {
				return fmt.Sprintf("/v1/tasks/%s/queues/%s/pause", esc(t.instance), esc(argStr(a, 1))), nil
			},
		},
		"resumeQueue": {
			method: "POST", level: auth.Full, minArgs: 2, unwrap: "queue",
			path: func(t target, a []goja.Value) (string, error) {
				return fmt.Sprintf("/v1/tasks/%s/queues/%s/resume", esc(t.instance), esc(argStr(a, 1))), nil
			},
		},
		"purgeQueue": {
			method: "POST", level: auth.Full, minArgs: 2,
			path: func(t target, a []goja.Value) (string, error) {
				return fmt.Sprintf("/v1/tasks/%s/queues/%s/purge", esc(t.instance), esc(argStr(a, 1))), nil
			},
		},
		"deleteQueue": {
			method: "DELETE", level: auth.Full, minArgs: 2,
			path: func(t target, a []goja.Value) (string, error) {
				return fmt.Sprintf("/v1/tasks/%s/queues/%s", esc(t.instance), esc(argStr(a, 1))), nil
			},
		},
		// One task or an array of up to 100. Each result says whether it was added or its name
		// was already taken — an add where every name was taken answers 409 over HTTP, and the
		// stub still returns the results rather than throwing, as hosted.
		"add": {
			level: auth.Write, minArgs: 3,
			custom: func(b *bindings, t target, a []goja.Value) (any, error) {
				payload, err := json.Marshal(argAny(a, 2))
				if err != nil {
					return nil, err
				}
				res, err := b.do("POST", fmt.Sprintf("/v1/tasks/%s/queues/%s/tasks", esc(t.instance), esc(argStr(a, 1))),
					"application/json", payload, http.StatusConflict)
				if err != nil {
					return nil, err
				}
				obj, _ := res.(map[string]any)
				return obj["tasks"], nil
			},
		},
		"get": {
			method: "GET", level: auth.Read, minArgs: 2, unwrap: "task",
			path: func(t target, a []goja.Value) (string, error) {
				return fmt.Sprintf("/v1/tasks/%s/tasks/%s", esc(t.instance), esc(argStr(a, 1))), nil
			},
		},
		"list": {
			method: "GET", level: auth.Read, minArgs: 2,
			path: func(t target, a []goja.Value) (string, error) {
				o, _ := argAny(a, 2).(map[string]any)
				q := url.Values{}
				for _, k := range []string{"state", "cursor", "limit", "name"} {
					if v, ok := o[k]; ok && v != nil && v != "" {
						q.Set(k, fmt.Sprint(v))
					}
				}
				return fmt.Sprintf("/v1/tasks/%s/queues/%s/tasks?%s", esc(t.instance), esc(argStr(a, 1)), q.Encode()), nil
			},
		},
		"cancel": {
			method: "POST", level: auth.Write, minArgs: 2,
			path: func(t target, a []goja.Value) (string, error) {
				return fmt.Sprintf("/v1/tasks/%s/tasks/cancel", esc(t.instance)), nil
			},
			body: func(a []goja.Value) (any, error) {
				ids, ok := argAny(a, 1).([]any)
				if !ok {
					ids = []any{argStr(a, 1)}
				}
				if len(ids) > 200 {
					ids = ids[:200]
				}
				return map[string]any{"ids": ids}, nil
			},
		},
		"run": {
			method: "POST", level: auth.Write, minArgs: 2, unwrap: "task",
			path: func(t target, a []goja.Value) (string, error) {
				return fmt.Sprintf("/v1/tasks/%s/tasks/%s/run", esc(t.instance), esc(argStr(a, 1))), nil
			},
		},
		"lease": {
			method: "POST", level: auth.Write, minArgs: 2, unwrap: "tasks",
			path: func(t target, a []goja.Value) (string, error) {
				return fmt.Sprintf("/v1/tasks/%s/queues/%s/lease", esc(t.instance), esc(argStr(a, 1))), nil
			},
			body: func(a []goja.Value) (any, error) {
				out := map[string]any{}
				for _, k := range []string{"count", "leaseSeconds"} {
					if v := optField(a, 2, k); v != nil {
						out[k] = v
					}
				}
				return out, nil
			},
		},
		"ack": {
			method: "POST", level: auth.Write, minArgs: 3, unwrap: "task",
			path: func(t target, a []goja.Value) (string, error) {
				return fmt.Sprintf("/v1/tasks/%s/tasks/%s/ack", esc(t.instance), esc(argStr(a, 1))), nil
			},
			body: func(a []goja.Value) (any, error) {
				return map[string]any{"leaseId": argStr(a, 2), "result": argAny(a, 3)}, nil
			},
		},
		"extend": {
			method: "POST", level: auth.Write, minArgs: 3, unwrap: "task",
			path: func(t target, a []goja.Value) (string, error) {
				return fmt.Sprintf("/v1/tasks/%s/tasks/%s/extend", esc(t.instance), esc(argStr(a, 1))), nil
			},
			body: func(a []goja.Value) (any, error) {
				out := map[string]any{"leaseId": argStr(a, 2)}
				if v := argAny(a, 3); v != nil {
					out["leaseSeconds"] = v
				}
				return out, nil
			},
		},
		"release": {
			method: "POST", level: auth.Write, minArgs: 3, unwrap: "task",
			path: func(t target, a []goja.Value) (string, error) {
				return fmt.Sprintf("/v1/tasks/%s/tasks/%s/release", esc(t.instance), esc(argStr(a, 1))), nil
			},
			body: func(a []goja.Value) (any, error) {
				out := map[string]any{"leaseId": argStr(a, 2)}
				for _, k := range []string{"delaySeconds", "error"} {
					if v := optField(a, 3, k); v != nil {
						out[k] = v
					}
				}
				return out, nil
			},
		},
	},
	// Automation. Declared for its GRANT LEVELS, which are shared like every other service's;
	// none of it runs here, because a run is a script driving a real desktop and the emulator
	// has no fleet. See the `unavailable` field for why the stub exists anyway.
	//
	// The levels are not arbitrary. Anything that drives or answers a machine is `write` —
	// starting a run and delivering a value a job is blocked on are both that. Reading what
	// already happened is `read`, and there is nothing at `full`: this service has no method
	// that destroys anything.
	"automation": {
		"deliver":   {level: auth.Write, minArgs: 3, unavailable: noLocalFleet},
		"send":      {level: auth.Write, minArgs: 4, unavailable: noLocalFleet},
		"run":       {level: auth.Write, minArgs: 2, unavailable: noLocalFleet},
		"get":       {level: auth.Read, minArgs: 2, unavailable: noLocalFleet},
		"list":      {level: auth.Read, minArgs: 1, unavailable: noLocalFleet},
		"cancel":    {level: auth.Write, minArgs: 2, unavailable: noLocalFleet},
		"logs":      {level: auth.Read, minArgs: 2, unavailable: noLocalFleet},
		"artifacts": {level: auth.Read, minArgs: 2, unavailable: noLocalFleet},
		"agents":    {level: auth.Read, minArgs: 1, unavailable: noLocalFleet},
	},
}

// What a function calling env.automation locally is told. It names the two things that do
// work, because "not supported" on its own leaves someone with a script to test and nowhere
// to run it.
const noLocalFleet = "automation runs on enrolled machines, which the emulator has none of — " +
	"deploy the function to run this, or drive the fleet with `altengine automation`"

var _ = strings.ToLower
