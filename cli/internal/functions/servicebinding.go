// env.container.request — a function's call to one of a container instance's services.
//
// Hosted, the stub hands the Request to the same forwarder a request to the service's hostname
// goes through, and the service's Response streams back. Here it is dispatched in process into
// the emulator's own route for a service's address (/run/{instance}--{service}/, see
// container/serve.go), marked on its context as a function's — which is what lets it reach a
// service with `public: false`, and nothing a network client sends can carry that mark. So a
// call is woken, answered and refused exactly as the address is: a service that is not up yet
// resolves to its 503 with Retry-After rather than throwing, and the first call to one that has
// never run is what brings it up.
//
// ONE DIFFERENCE, AND IT IS THE RUNTIME'S. Bodies in this emulator's function runtime are
// strings (globals.go): there is no stream to hand a Response. So the service's response is
// BUFFERED, whole, before the function sees it, and bounded — a response over
// maxServiceResponse rejects instead of being cut short, because a truncated body that parses
// is worse than an error. Hosted, the body streams and is not bounded. A function that proxies
// a large download or a server-sent event stream from a service needs a real deploy to test.

package functions

import (
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/altlimit/altengine/cli/internal/common"
	"github.com/dop251/goja"
)

const (
	// maxServiceResponse is the largest service response a function can be handed here.
	maxServiceResponse = 32 << 20
	// serviceRequestDeadline matches the hosted stub's — there on the response headers, here on
	// the whole response, since the whole of it is read before the function continues.
	serviceRequestDeadline = 60 * time.Second
)

func containerServicePath(t target, name string) string {
	return fmt.Sprintf("/v1/container/%s/services/%s", esc(t.instance), esc(name))
}

// serviceRecorder collects a forwarded response, up to the cap.
type serviceRecorder struct {
	header http.Header
	status int
	body   bytes.Buffer
	over   bool
}

func (r *serviceRecorder) Header() http.Header { return r.header }

func (r *serviceRecorder) WriteHeader(code int) {
	// An informational response is not the answer.
	if r.status == 0 && (code < 100 || code > 199) {
		r.status = code
	}
}

func (r *serviceRecorder) Write(p []byte) (int, error) {
	if r.status == 0 {
		r.status = http.StatusOK
	}
	if r.body.Len()+len(p) > maxServiceResponse {
		r.over = true
		return 0, errors.New("response exceeds what the emulator's function runtime can hold")
	}
	return r.body.Write(p)
}

func (r *serviceRecorder) Flush() {}

// containerRequest is env.container.request(target, service, request).
func containerRequest(vm *goja.Runtime, b *bindings, t target, args []goja.Value) (goja.Value, error) {
	name := argStr(args, 1)

	// The service must exist, and its name be one: the lookup `service()` makes, so both
	// methods refuse a bad name and an unknown service with the same sentence. The forwarder
	// could not say it — to a visitor, a missing service and a private one are the same 404.
	if _, err := b.do(http.MethodGet, containerServicePath(t, name), "", nil); err != nil {
		return nil, err
	}

	reqObj, ok := arg(args, 2).(*goja.Object)
	if !ok || reqObj.Get("__isRequest") == nil || !reqObj.Get("__isRequest").ToBoolean() {
		return nil, errors.New("INVALID_ARGUMENT: request must be a Request")
	}

	// Its URL's path and query, its method, headers and body are what the service receives;
	// the host is only what the service is told the request was for.
	u, err := url.Parse(reqObj.Get("url").String())
	if err != nil {
		return nil, errors.New("INVALID_ARGUMENT: request has an invalid url")
	}
	pathAndQuery := u.EscapedPath()
	if pathAndQuery == "" {
		pathAndQuery = "/"
	}
	if u.RawQuery != "" {
		pathAndQuery += "?" + u.RawQuery
	}
	scheme, host := u.Scheme, u.Host
	if scheme != "https" {
		scheme = "http"
	}
	if host == "" {
		host = b.host
	}
	if host == "" {
		host = "localhost"
	}

	var body io.Reader
	if v := reqObj.Get("__body"); v != nil && !goja.IsUndefined(v) && !goja.IsNull(v) {
		body = strings.NewReader(v.String())
	}
	method := "GET"
	if v := reqObj.Get("method"); v != nil && !goja.IsUndefined(v) {
		method = strings.ToUpper(v.String())
	}

	ctx, cancel := context.WithTimeout(context.Background(), serviceRequestDeadline)
	defer cancel()
	label := url.PathEscape(t.instance + "--" + name)
	req, err := http.NewRequestWithContext(ctx, method, scheme+"://"+host+"/run/"+label+"/", body)
	if err != nil {
		return nil, fmt.Errorf("INVALID_ARGUMENT: %v", err)
	}
	if ho, ok := reqObj.Get("headers").(*goja.Object); ok {
		src := ho
		if m, ok := ho.Get("__map").(*goja.Object); ok {
			src = m
		}
		for _, k := range src.Keys() {
			req.Header.Set(k, src.Get(k).String())
		}
	}
	if scheme == "https" {
		// How an in-process request says it arrived over TLS; the forwarder reads the scheme
		// it tells the service about from here.
		req.TLS = &tls.ConnectionState{HandshakeComplete: true, ServerName: u.Hostname()}
	}
	req = b.context(req)
	req = req.WithContext(common.WithServicePath(req.Context(), pathAndQuery))

	rec := &serviceRecorder{header: http.Header{}}
	b.mux.ServeHTTP(rec, req)
	if rec.over {
		return nil, fmt.Errorf("the service's response is larger than %d MB, more than the emulator's function runtime can hold — hosted, the body streams", maxServiceResponse>>20)
	}
	if ctx.Err() == context.DeadlineExceeded {
		return nil, fmt.Errorf("container.request timed out after %ds", int(serviceRequestDeadline.Seconds()))
	}
	if rec.status == 0 {
		rec.status = http.StatusOK
	}

	ctor, ok := goja.AssertConstructor(vm.Get("Response"))
	if !ok {
		return nil, errors.New("emulator shim did not define Response")
	}
	headers := map[string]any{}
	for k, vals := range rec.header {
		headers[strings.ToLower(k)] = strings.Join(vals, ", ")
	}
	init := map[string]any{"status": rec.status, "statusText": http.StatusText(rec.status), "headers": headers}
	// A string, as every body in this runtime is: text survives, arbitrary bytes do not — the
	// same limit fetch() has here.
	var respBody goja.Value = goja.Null()
	if rec.body.Len() > 0 {
		respBody = vm.ToValue(rec.body.String())
	}
	return ctor(nil, respBody, vm.ToValue(init))
}
