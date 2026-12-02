// Serving a container service: the request path.
//
// Hosted, a service answers on a hostname of its own — `{slug}--{name}-run.<suffix>`, and the
// instance's default service also on `{slug}-run.<suffix>` — and the platform's edge forwards
// each request to the service's machine. A local emulator has no wildcard DNS, so the label
// moves from the host into the path, the trade the functions and blob planes already make:
//
//	/run/{instance}--{name}/…   one named service
//	/run/{instance}/…           the instance's default service
//
// The rest of the path, and the query, are what the service receives. Everything the edge does
// to a request and its response (serve.ts) is done here: the headers a client may not send
// through are stripped, the forwarding headers and the origin key are set, a service that
// cannot take the request is answered for with a small 503, and one that has no public address
// is a 404 — indistinguishable from a service that does not exist.
//
// The same forwarder serves a function's `env.container.request`, which is how a service with
// `public: false` is reached at all. That call arrives in process, marked as a function's on
// its context; nothing sent over the network can carry the mark.
//
// WHAT A PATH PREFIX COSTS. A service that emits root-absolute URLs (`/assets/app.js`, a
// redirect to `/login`) has them resolve against the emulator, not against `/run/{label}/`.
// The container's own port on 127.0.0.1 is printed when it starts, for the times that matters
// more than the forwarder's headers do.

package container

import (
	"encoding/json"
	"log"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/altlimit/altengine/cli/internal/common"
	"github.com/altlimit/altengine/cli/internal/control"
)

// ServicePathPrefix is where services answer on the emulator.
const ServicePathPrefix = "/run/"

// ServiceLabel is the path segment that addresses one service of an instance — the local form
// of the `{slug}--{name}` hostname label.
func ServiceLabel(instance, name string) string {
	if name == "" {
		return instance
	}
	return instance + "--" + name
}

var retryAfter = map[string]string{"building": "20", "starting": "5", "idle": "5"}

var notReady = map[string]string{
	"building": "this service's image is being built — try again shortly",
	"starting": "this service is starting — try again shortly",
	"failed":   "this service failed to start",
	"stopped":  "this service is stopped",
}

// writeUnavailable is what a caller gets while a service cannot take the request. Small, and
// JSON: the caller is as likely a program as a browser. Retry-After only where waiting helps.
func writeUnavailable(w http.ResponseWriter, status, message string) {
	h := w.Header()
	h.Set("Content-Type", "application/json; charset=utf-8")
	h.Set("Cache-Control", "no-store")
	if ra := retryAfter[status]; ra != "" {
		h.Set("Retry-After", ra)
	}
	w.WriteHeader(http.StatusServiceUnavailable)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"error": map[string]any{"code": "SERVICE_UNAVAILABLE", "message": message, "status": status},
	})
}

// writeNothingHere is the answer for an unknown label, a service that does not exist and one
// with no public address: all three look the same from outside.
func writeNothingHere(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.WriteHeader(http.StatusNotFound)
	_, _ = w.Write([]byte("Not found"))
}

// scrubbed reports whether a client may not send this header through: ours, the provider's, and
// the forwarding ones the forwarder sets itself.
func scrubbed(name string) bool {
	n := strings.ToLower(name)
	return strings.HasPrefix(n, "x-ae-") || strings.HasPrefix(n, "x-altengine-") || strings.HasPrefix(n, providerHeaderPrefix) ||
		strings.HasPrefix(n, "x-forwarded-") || n == "forwarded"
}

var cookieDomainRe = regexp.MustCompile(`(?i)^\s*domain\s*=`)

// narrowCookie drops a Set-Cookie's Domain attribute, as the edge does: a service is served
// from one address, so a host-only cookie is the only scope it can legitimately want.
func narrowCookie(c string) string {
	parts := strings.Split(c, ";")
	out := parts[:1]
	for _, a := range parts[1:] {
		if !cookieDomainRe.MatchString(a) {
			out = append(out, a)
		}
	}
	return strings.Join(out, ";")
}

// cleanResponse removes the response headers a visitor has no use for and that name what is
// behind the forwarder. A WebSocket upgrade is left exactly as it is.
func cleanResponse(res *http.Response) error {
	if res.StatusCode == http.StatusSwitchingProtocols {
		return nil
	}
	for name := range res.Header {
		n := strings.ToLower(name)
		if strings.HasPrefix(n, providerHeaderPrefix) || n == "server" || n == "via" {
			res.Header.Del(name)
		}
	}
	if cookies := res.Header.Values("Set-Cookie"); len(cookies) > 0 {
		res.Header.Del("Set-Cookie")
		for _, c := range cookies {
			res.Header.Add("Set-Cookie", narrowCookie(c))
		}
	}
	return nil
}

// forwardTransport carries every forwarded request. No proxy from the environment — the target
// is always this machine — and no transparent decompression: the service's bytes pass as sent.
var forwardTransport = &http.Transport{
	Proxy:               nil,
	DialContext:         (&net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
	DisableCompression:  true,
	MaxIdleConnsPerHost: 32,
	IdleConnTimeout:     90 * time.Second,
}

// resolveLabel finds the instance and service a label names. Instance names are free-form here
// (hosted, a slug cannot contain `--`), so the named reading wins only when its instance
// exists. Never creates an instance: an unknown label is nothing, not a new instance.
func (h *Handler) resolveLabel(label string) (*control.Instance, string) {
	if at := strings.LastIndex(label, "--"); at > 0 {
		if name := label[at+2:]; IsServiceName(name) {
			if in := h.reg.Get("container", label[:at]); in != nil {
				return in, name
			}
		}
	}
	return h.reg.Get("container", label), ""
}

// servicePath is the path (escaped) and query the service receives: what follows the label, or
// what a function's request named.
func servicePath(r *http.Request, fromFunction bool) (escaped, query string) {
	if fromFunction {
		if p, ok := common.ServicePath(r.Context()); ok {
			escaped, query, _ = strings.Cut(p, "?")
			if !strings.HasPrefix(escaped, "/") {
				escaped = "/" + escaped
			}
			return escaped, query
		}
	}
	rest := strings.TrimPrefix(r.URL.EscapedPath(), ServicePathPrefix)
	if i := strings.IndexByte(rest, '/'); i != -1 {
		return rest[i:], r.URL.RawQuery
	}
	return "/", r.URL.RawQuery
}

// serve answers a request on a service's address, or a function's request to one.
func (h *Handler) serve(w http.ResponseWriter, r *http.Request) {
	// The mark a function's in-process call carries. It is what reaches a service that has no
	// public address, so it is read from the context and from nowhere a client controls.
	fromFunction := common.Caller(r.Context()) == "function"

	inst, name := h.resolveLabel(r.PathValue("label"))
	if inst == nil {
		writeNothingHere(w)
		return
	}
	route, ok := h.services.Route(inst.ID, name)
	if !ok || (!route.Public && !fromFunction) {
		writeNothingHere(w)
		return
	}
	ident := ServiceIdent{ID: inst.ID, Name: inst.Name}
	cfg := ParseConfig(inst.Config())

	// The owner's stop. Not woken by a request: that is what makes it a stop.
	if route.Desired == "stopped" {
		writeUnavailable(w, "stopped", notReady["stopped"])
		return
	}
	if route.HostPort == 0 {
		if route.Status == "idle" {
			// The first request: ask for the service to exist, and answer at once — a build and
			// a start take longer than a request should be held.
			if !h.services.Available() {
				// Not "idle": waiting will not help, so no Retry-After.
				writeUnavailable(w, "unavailable", "container services need a running Docker daemon — start Docker and try again")
				return
			}
			h.services.Provision(ident, cfg, route.Name, false)
			writeUnavailable(w, "starting", notReady["starting"])
			return
		}
		msg := notReady[route.Status]
		if msg == "" {
			msg = notReady["starting"]
		}
		writeUnavailable(w, route.Status, msg)
		return
	}

	escaped, query := servicePath(r, fromFunction)
	path, err := url.PathUnescape(escaped)
	if err != nil {
		path, escaped = "/", "/"
	}
	upstream := net.JoinHostPort("127.0.0.1", strconv.Itoa(route.HostPort))
	scheme := "http"
	if r.TLS != nil {
		scheme = "https"
	}
	proxy := &httputil.ReverseProxy{
		Transport: forwardTransport,
		// Every write is flushed: a streamed response reaches the caller as the service sends it.
		FlushInterval: -1,
		Rewrite: func(pr *httputil.ProxyRequest) {
			out := pr.Out
			out.URL.Scheme, out.URL.Host = "http", upstream
			out.URL.Path, out.URL.RawPath, out.URL.RawQuery = path, escaped, query
			out.Host = upstream
			for name := range out.Header {
				if scrubbed(name) {
					out.Header.Del(name)
				}
			}
			// A function's call has no client address to pass on, as hosted.
			if host, _, err := net.SplitHostPort(r.RemoteAddr); err == nil && !fromFunction {
				out.Header.Set("X-Forwarded-For", host)
			}
			out.Header.Set("X-Forwarded-Proto", scheme)
			out.Header.Set("X-Forwarded-Host", r.Host)
			out.Header.Set("X-Ae-Request-Id", common.UUID())
			out.Header.Set("X-Ae-Origin-Auth", route.OriginKey)
		},
		ModifyResponse: cleanResponse,
		ErrorHandler: func(w http.ResponseWriter, _ *http.Request, err error) {
			log.Printf("[container] forward to service %s of %s failed: %v", route.Name, inst.Name, err)
			// A container that exited is a failed service, not a 502 on every request from now on.
			h.services.MarkDown(ident, cfg, route.Name)
			w.Header().Set("Content-Type", "application/json; charset=utf-8")
			w.Header().Set("Cache-Control", "no-store")
			w.WriteHeader(http.StatusBadGateway)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"error": map[string]any{"code": "BAD_GATEWAY", "message": "the service could not be reached"},
			})
		},
	}
	proxy.ServeHTTP(w, r)
}
