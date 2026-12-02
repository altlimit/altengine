// Package server wires the emulator's HTTP surface: the data planes (/v1/search,
// /v1/datastore, /v1/channel, /v1/auth, /v1/functions, /v1/blob, /v1/container, /v1/mailbox,
// /v1/tasks and the public /fn and /blob paths), the control-plane admin API (/admin), MCP, and the embedded
// admin console — mounted in the same order as the hosted platform (data plane, then admin,
// then static assets).
package server

import (
	"context"
	"log"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/altlimit/altengine/cli/internal/admin"
	"github.com/altlimit/altengine/cli/internal/auth"
	"github.com/altlimit/altengine/cli/internal/blob"
	"github.com/altlimit/altengine/cli/internal/channel"
	"github.com/altlimit/altengine/cli/internal/common"
	"github.com/altlimit/altengine/cli/internal/container"
	"github.com/altlimit/altengine/cli/internal/control"
	"github.com/altlimit/altengine/cli/internal/datastore"
	"github.com/altlimit/altengine/cli/internal/devsite"
	"github.com/altlimit/altengine/cli/internal/functions"
	"github.com/altlimit/altengine/cli/internal/identity"
	"github.com/altlimit/altengine/cli/internal/mailbox"
	"github.com/altlimit/altengine/cli/internal/manifest"
	"github.com/altlimit/altengine/cli/internal/mcp"
	"github.com/altlimit/altengine/cli/internal/search"
	"github.com/altlimit/altengine/cli/internal/tasks"
)

// Options configures the emulator.
type Options struct {
	Addr    string
	DataDir string // "" => in-memory
	DevOpen bool

	// StaticDir, when set, serves that build output directory as a site — the local stand-in for
	// a deployment on the hosted static service. It gets its OWN LISTENER rather than a path
	// prefix under the API, because a generator emits root-absolute URLs (/assets/app.js) and a
	// site mounted under a prefix has none of them resolve. Hosted, a site has its own hostname;
	// locally the equivalent is its own port.
	StaticDir  string
	StaticAddr string // defaults to the API port + 1
	StaticSPA  *bool  // nil => detected from the directory

	// AllowOrigins are extra browser origins the data plane may be called from, beyond the
	// loopback ones allowed by default. For the case the default does not cover: a phone or a
	// second machine on the LAN pointed at this emulator.
	AllowOrigins []string

	// AllowHosts are extra hostnames (beyond loopback) the emulator answers to in the Host header.
	// For a container network, where another service calls http://altengine:9191 and the Host is
	// the service name. Each is matched exactly — there is no wildcard, because answering to ANY
	// Host is precisely what DNS rebinding needs (see hostMW).
	AllowHosts []string

	// MailDomain is the domain every mailbox address is on ("" => mail.localhost).
	MailDomain string
	// SMTPAddr, when set, starts an SMTP listener there that delivers into local mailboxes.
	SMTPAddr string
	// SMTPAuthenticated marks mail received over SMTP as coming from an authenticated sender,
	// so a mailbox in `reply` send mode may answer it.
	SMTPAuthenticated bool
}

// Server is the assembled emulator.
type Server struct {
	opts Options
	fn   *functions.Handler
	mux  *http.ServeMux
	reg  *control.Registry
	lim  *limiter
	blob *blob.Store
	mail *mailbox.Service
	smtp *mailbox.SMTPServer
	task *tasks.Service
	ctr  *container.Handler

	site   *devsite.Server
	siteLn net.Listener

	// Manifest deploys (POST /__deploy) and the static sites they publish.
	deployer *manifest.Deployer
	sites    *manifest.SiteHost
}

// New builds the server and all service handlers.
func New(opts Options) (*Server, error) {
	reg, err := control.New(opts.DataDir)
	if err != nil {
		return nil, err
	}
	a := auth.NewStore(opts.DevOpen)
	mux := http.NewServeMux()

	dsMgr := datastore.NewManager(opts.DataDir)
	srMgr := search.NewManager(opts.DataDir)
	idMgr := identity.NewManager(opts.DataDir)
	hub := channel.NewHub()
	idSvc := identity.NewService(reg, idMgr, opts.DevOpen)

	// Tasks, built first because the datastore, blob and mailbox planes fire triggers into it.
	// Its own routes are mounted after functions, which it dispatches into at delivery time.
	taskSvc := tasks.NewService(reg, tasks.NewStore(opts.DataDir), mux, hub)

	// Data planes first. The datastore and channel planes also accept END-USER identity
	// tokens minted by the auth plane: the datastore enforces row rules on them, and the
	// channel token mint scopes them to the auth instance's channel patterns. The
	// datastore's live bridge publishes committed changes straight into the hub, and its write
	// triggers hand them to a task queue.
	datastore.NewHandler(reg, a, dsMgr).WithIdentity(idSvc).WithLive(hub).WithTriggers(taskSvc).Register(mux)
	search.NewHandler(reg, a, srMgr).Register(mux)
	channel.NewHandler(reg, a, hub).WithIdentity(idSvc).Register(mux)
	identity.NewHandler(reg, idSvc).Register(mux)

	// Blob. With a data directory the objects are files on disk beside the other services'
	// databases — a blobkey stored in a local datastore document has to still resolve after a
	// restart, or the local app breaks in a way the hosted one does not.
	blobStore := blob.NewStore(opts.DataDir)
	blob.NewHandler(reg, a, blobStore).WithTriggers(taskSvc).Register(mux)

	// Functions. The stubs a function gets (env.datastore, env.search, ...) dispatch
	// IN-PROCESS into this same mux, so a call from a function goes through the very
	// handlers the REST API uses rather than a second implementation of them. Registered
	// after the data planes it dispatches into — the mux is shared, so the routes those
	// calls target must already be mounted.
	fnStore, err := functions.NewStore(opts.DataDir)
	if err != nil {
		return nil, err
	}
	fnHandler := functions.NewHandler(reg, a, fnStore, mux).WithHost(opts.Addr)
	fnHandler.Register(mux)

	// Containers, after functions: a job's completion callback is a function invocation
	// dispatched into this same mux, so the route it targets has to be mounted already.
	// Jobs and services live in memory only — a container that outlives the emulator process is
	// not something a restart should adopt, so Close removes the services' containers.
	ctrHandler := container.NewHandler(reg, a, container.NewStore(nil), mux).WithHost(opts.Addr)
	ctrHandler.Register(mux)

	// Mailbox, after functions and channels: a route hands an arriving message to a function
	// (dispatched into this same mux) or publishes it into the hub. Messages and their files live
	// under the data directory like the other services' data.
	mailSvc := mailbox.NewService(reg, mailbox.NewStore(opts.DataDir), mux, hub, mailbox.Options{
		Domain: opts.MailDomain,
		Base:   "http://" + opts.Addr,
	}).WithQueues(taskSvc).WithFiles(blobStore)
	mailbox.NewHandler(reg, a, mailSvc).Register(mux)

	// Tasks, after functions and channels: a queue delivers to a function (dispatched into this
	// same mux), publishes into the hub, or POSTs a signed webhook.
	tasks.NewHandler(reg, a, taskSvc).Register(mux)

	// Deleting an instance drops its data, and each service says how. One teardown path for
	// the console and for MCP's delete_instance — a delete that leaves a database behind is a
	// local disk leak, and worse, an emulator that means something different by "deleted" than
	// the hosted service does.
	// Each service's config check, with the hosted rules: the console's PUT, MCP's patch and
	// auth_set_rules all write through the registry, so a config refused hosted is refused here.
	// (Functions registers its own in its handler.)
	reg.OnValidateConfig("search", search.ValidateConfig)
	reg.OnValidateConfig("datastore", datastore.ValidateConfig)
	reg.OnValidateConfig("channel", channel.ValidateConfig)
	reg.OnValidateConfigChange("auth", identity.ValidateConfigChange)
	reg.OnValidateConfig("blob", blob.ValidateConfig)
	reg.OnValidateConfig("container", container.ValidateConfig)
	reg.OnValidateConfig("mailbox", mailbox.ValidateConfig)
	reg.OnConfigSaved("mailbox", func(in *control.Instance, _ map[string]any) {
		reg.SetConfig(in, mailbox.NormalizedConfigMap(in.Config()))
	})
	reg.OnValidateConfig("tasks", tasks.ValidateConfig)
	// Triggers name a queue, which must exist when the rule is saved — the shape of each list is
	// the tasks service's to check, and so is the queue.
	reg.OnValidateConfig("datastore", taskSvc.ValidateDatastoreConfig)
	reg.OnValidateConfig("blob", taskSvc.ValidateBlobConfig)
	reg.OnValidateConfig("mailbox", taskSvc.ValidateMailboxConfig)
	for _, svc := range []string{"datastore", "blob"} {
		s := svc
		reg.OnConfigSaved(s, func(in *control.Instance, _ map[string]any) {
			if t, ok := tasks.NormalizedTriggers(s, in.Config()); ok {
				reg.SetConfig(in, map[string]any{"triggers": t})
			}
		})
	}

	reg.OnDelete("datastore", dsMgr.DropInstance)
	reg.OnDelete("search", srMgr.DropInstance)
	reg.OnDelete("auth", idMgr.Drop)
	reg.OnDelete("blob", blobStore.Drop)
	reg.OnDelete("container", ctrHandler.Drop)
	// A blob instance a mailbox keeps its files in is refused, as hosted.
	reg.OnBeforeDelete("blob", mailSvc.GuardBlobDelete)
	reg.OnDelete("mailbox", mailSvc.Drop)
	reg.OnDelete("tasks", taskSvc.Drop)

	// Admin before MCP: MCP's tools dispatch into this same mux, and some of them (the
	// datastore collection listing) reach an /admin route, so those must already be mounted.
	// Its console handler is a catch-all on "/", which is also why MCP mounts an explicit
	// "POST /mcp" — an unmatched path here returns the console's HTML, not a 404.
	admin.NewHandler(reg, a, dsMgr, srMgr, hub).WithIdentity(idMgr).Register(mux)

	// MCP: the same agent surface the hosted service exposes, so an AI agent can build
	// against a local server instead of doing its experimenting in production.
	mcp.NewHandler(reg, mux, opts.DevOpen).Register(mux)

	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		common.WriteJSON(w, 200, map[string]any{"ok": true})
	})

	// The static data plane exists hosted and not here, and the console's catch-all on "/" would
	// otherwise answer a deploy attempt with a page of HTML — which reads as a broken URL rather
	// than an unimplemented one. Say what to do instead.
	staticStub := common.Wrap(func(w http.ResponseWriter, r *http.Request) error {
		return common.NewError(http.StatusNotImplemented,
			"the emulator does not store deployments: run `altengine dev --static ./dist` to serve a built site locally, "+
				"and point `altengine static deploy` at the hosted service (ALTENGINE_URL=https://api.altengine.net)",
			"UNIMPLEMENTED")
	})
	mux.HandleFunc("/v1/static", staticStub)
	mux.HandleFunc("/v1/static/", staticStub)

	srv := &Server{opts: opts, mux: mux, fn: fnHandler, reg: reg, lim: newLimiter(), blob: blobStore, mail: mailSvc, task: taskSvc, ctr: ctrHandler}

	// Manifest deploys: the same "Deploy to AltEngine" manifest the hosted deploy page takes,
	// applied through this mux. A static instance is a site served on a port of its own, kept in
	// the install record so its origin is the same after every restart.
	installs, err := manifest.NewStore(opts.DataDir)
	if err != nil {
		return nil, err
	}
	held := map[int]bool{}
	for _, s := range installs.Sites() {
		held[s.Site.Port] = true
	}
	if opts.StaticDir != "" && opts.StaticAddr == "" {
		// --static without --static-port takes the API port + 1 — unless a deployed site was given
		// that port, whose origin is written into config. Then --static moves up instead.
		srv.opts.StaticAddr = srv.freeStaticAddr(held)
	}
	bindHost, urlHost, apiPort := addrParts(opts.Addr)
	first := apiPort + 1
	reserved := []int{apiPort}
	if opts.StaticAddr != "" {
		if _, p, err := net.SplitHostPort(opts.StaticAddr); err == nil {
			if n, err := strconv.Atoi(p); err == nil {
				first = n
			}
		}
	}
	if opts.StaticDir != "" {
		if _, p, err := net.SplitHostPort(srv.staticAddr()); err == nil {
			if n, err := strconv.Atoi(p); err == nil {
				reserved = append(reserved, n)
			}
		}
	}
	srv.sites = manifest.NewSiteHost(bindHost, urlHost, first, reserved)
	srv.deployer = manifest.New(manifest.Options{
		Registry: reg, Mux: mux, Store: installs, Sites: srv.sites, DataDir: opts.DataDir,
		APIBase: "http://" + net.JoinHostPort(urlHost, strconv.Itoa(apiPort)),
	})
	mux.Handle("POST /__deploy", srv.deployer)

	if opts.SMTPAddr != "" {
		// Bound here, like the site listener, so a port in use is a startup error.
		ln, err := mailSvc.ListenSMTP(opts.SMTPAddr, opts.SMTPAuthenticated)
		if err != nil {
			return nil, err
		}
		srv.smtp = ln
	}

	if opts.StaticDir != "" {
		site, err := devsite.New(devsite.Options{
			Dir:       opts.StaticDir,
			SPA:       opts.StaticSPA,
			CleanURLs: true,
			NotFound:  "/404.html",
		})
		if err != nil {
			return nil, err
		}
		// Bound here rather than in ListenAndServe so a port already in use is a startup error
		// with the rest of them, not a goroutine that dies after the banner has printed.
		ln, err := net.Listen("tcp", srv.staticAddr())
		if err != nil {
			return nil, err
		}
		srv.site, srv.siteLn = site, ln
	}

	// Every site an earlier deploy published, on its own port again.
	srv.deployer.ReopenSites()

	return srv, nil
}

// Deploy applies (or, with DryRun, plans) a manifest in process — `altengine dev --deploy`.
func (s *Server) Deploy(ctx context.Context, req manifest.Request) (*manifest.Response, error) {
	resp, ae := s.deployer.Deploy(ctx, req)
	if ae != nil {
		return resp, ae
	}
	return resp, nil
}

// Close stops the listeners New opened (deployed sites, the --static site, SMTP) and removes the
// containers of every container service. For tests, for a clean restart and for the process's
// own exit; ListenAndServe's own server is the caller's to stop.
//
// The error is a service container Docker would not remove: it may still be running, holding
// its port, with nothing left to stop it.
func (s *Server) Close() error {
	if s.sites != nil {
		s.sites.Close()
	}
	if s.siteLn != nil {
		_ = s.siteLn.Close()
	}
	if s.ctr != nil {
		return s.ctr.Close()
	}
	return nil
}

// addrParts splits the API address into the host sites bind to, the host URLs name (loopback for
// an unspecified bind address) and the port.
func addrParts(addr string) (bindHost, urlHost string, port int) {
	host, p, err := net.SplitHostPort(addr)
	if err != nil {
		return "127.0.0.1", "127.0.0.1", 9191
	}
	n, err := strconv.Atoi(p)
	if err != nil || n == 0 {
		n = 9191
	}
	urlHost = host
	if ip := net.ParseIP(host); host == "" || (ip != nil && ip.IsUnspecified()) {
		urlHost = "127.0.0.1"
	}
	if host == "" {
		host = "127.0.0.1"
	}
	return host, urlHost, n
}

// freeStaticAddr is --static's default address: the API port + 1, or the next port up that no
// deployed site holds.
func (s *Server) freeStaticAddr(held map[int]bool) string {
	def := s.staticAddr()
	host, p, err := net.SplitHostPort(def)
	if err != nil {
		return def
	}
	n, err := strconv.Atoi(p)
	if err != nil {
		return def
	}
	for held[n] {
		n++
	}
	return net.JoinHostPort(host, strconv.Itoa(n))
}

// staticAddr is the site's listen address: the flag if given, otherwise the API port + 1.
func (s *Server) staticAddr() string {
	if s.opts.StaticAddr != "" {
		return s.opts.StaticAddr
	}
	host, port, err := net.SplitHostPort(s.opts.Addr)
	if err != nil {
		return s.opts.Addr
	}
	n, err := strconv.Atoi(port)
	if err != nil {
		return s.opts.Addr
	}
	return net.JoinHostPort(host, strconv.Itoa(n+1))
}

// Handler returns the root http.Handler (host guard, CSRF-ish origin guard, CORS, per-instance
// rate limits, request log).
func (s *Server) Handler() http.Handler {
	return logMW(hostMW(s.opts.AllowHosts, originMW(corsMW(rateMW(s.reg, s.lim, s.mux), s.opts.DevOpen, s.opts.AllowOrigins))))
}

// ListenAndServe starts the HTTP server.
//
// The function scheduler starts HERE rather than in New, so building a server in a test
// does not spawn a ticker goroutine that outlives the test.
func (s *Server) ListenAndServe() error {
	s.fn.StartScheduler(context.Background())
	s.blob.StartReaper(context.Background())
	s.mail.Run(context.Background())
	s.task.Run(context.Background())
	log.Printf("altengine listening on http://%s", s.opts.Addr)
	log.Printf("  admin console:  http://%s/", s.opts.Addr)
	log.Printf("  data:           %s", dataLabel(s.opts.DataDir))
	log.Printf("  api keys:       dev-open (any 'Authorization: Bearer <token>' works)")
	log.Printf("  auth service:   /v1/auth/{instance} — one-time codes are printed here")
	log.Printf("  functions:      /fn/{instance}/{function} — console.log lands here")
	log.Printf("  blob:           /v1/blob/{instance} — public objects at /blob/{instance}/{name}/{id}")
	log.Printf("  containers:     /v1/container/{instance} — jobs and services run on your local Docker daemon")
	log.Printf("                  a service answers at /run/{instance}--{service}/ (the default one at /run/{instance}/)")
	log.Printf("  mailbox:        /v1/mailbox/{instance} — addresses <instance>[.<name>]@%s; nothing sent leaves the emulator", s.mail.Domain())
	log.Printf("  tasks:          /v1/tasks/{instance} — queues deliver to functions, channels and webhooks; each attempt is logged here")
	if s.smtp != nil {
		log.Printf("  smtp:           %s — delivers into local mailboxes", s.smtp.Addr())
		go s.smtp.Serve()
	}
	log.Printf("  scheduler:      on, ticking each minute (UTC) for functions with a schedule")
	log.Printf("  mcp:            POST http://%s/mcp — point an AI agent here (any bearer token)", s.opts.Addr)
	log.Printf("  deploy:         altengine dev deploy <manifest> (POST /__deploy) — a Deploy to AltEngine manifest, applied here")
	s.serveSite()
	return newHTTPServer(s.opts.Addr, s.Handler()).ListenAndServe()
}

// newHTTPServer bounds what a client can hold open without sending anything: a request's headers
// must arrive within ReadHeaderTimeout and an idle keep-alive connection is closed. There is no
// ReadTimeout or WriteTimeout — a channel WebSocket and a large upload legitimately stay open.
func newHTTPServer(addr string, h http.Handler) *http.Server {
	return &http.Server{
		Addr:              addr,
		Handler:           h,
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       2 * time.Minute,
		MaxHeaderBytes:    1 << 20,
	}
}

// serveSite starts the static site listener, if one was configured.
//
// The site is a DIFFERENT ORIGIN from the API here, exactly as it is deployed (a site host and
// api.altengine.net are different origins too). So the app's fetches go to the API's absolute
// URL and are subject to CORS — which the emulator allows on /v1/* — rather than working
// same-origin locally and failing the first time they are deployed.
func (s *Server) serveSite() {
	if s.site == nil {
		return
	}
	log.Printf("  static site:    http://%s/ — serving %s", s.siteLn.Addr(), s.site.Dir())
	for _, line := range s.site.Summary() {
		log.Printf("                  %s", line)
	}
	log.Printf("                  read from disk on every request — rebuild and reload, no deploy step")
	log.Printf("                  served no-cache locally; deployed, fingerprinted files get a year")
	go func() {
		if err := newHTTPServer("", siteLogMW(s.site)).Serve(s.siteLn); err != nil {
			log.Printf("static site server stopped: %v", err)
		}
	}()
}

func dataLabel(d string) string {
	if d == "" {
		return "in-memory (nothing persisted)"
	}
	return d
}

// isLoopbackHost reports whether a host[:port] names this machine.
func isLoopbackHost(hostport string) bool {
	host := hostport
	if h, _, err := net.SplitHostPort(hostport); err == nil {
		host = h
	}
	host = strings.Trim(host, "[]")
	if host == "localhost" || strings.HasSuffix(host, ".localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// hostOnly is the lowercased host of a host[:port], without IPv6 brackets.
func hostOnly(hostport string) string {
	host := hostport
	if h, _, err := net.SplitHostPort(hostport); err == nil {
		host = h
	}
	return strings.ToLower(strings.Trim(host, "[]"))
}

// originAllowed reports whether a browser Origin may call the data plane in dev-open mode.
func originAllowed(origin string, allowed []string) bool {
	for _, a := range allowed {
		if a == "*" || strings.EqualFold(strings.TrimSpace(a), origin) {
			return true
		}
	}
	u, err := url.Parse(origin)
	if err != nil || u.Host == "" {
		return false
	}
	return isLoopbackHost(u.Host)
}

// hostMW refuses a request whose Host header does not name this machine.
//
// DNS REBINDING. A browser will happily resolve attacker.example to 127.0.0.1 and then treat
// http://attacker.example:9191 as SAME-ORIGIN with itself — so every same-origin protection
// (including the Origin check below) is bypassed, and the page can drive /admin and /mcp in
// full. The Host header is what distinguishes that request from a real local one, and it is the
// only thing that does.
//
// allowed names hosts to answer to as well, each matched exactly (case-insensitively, port
// ignored). A rebinding attack needs a name the attacker controls; a container service name such
// as "altengine" is not one, so listing it reopens nothing.
func hostMW(allowed []string, next http.Handler) http.Handler {
	extra := map[string]bool{}
	for _, h := range allowed {
		if h = strings.ToLower(strings.TrimSpace(h)); h != "" {
			extra[h] = true
		}
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Host != "" && !isLoopbackHost(r.Host) && !extra[hostOnly(r.Host)] {
			http.Error(w, "this emulator only answers on localhost", http.StatusForbidden)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// originMW is the emulator's CSRF check for the planes a browser reaches without one.
//
// /admin and /mcp are same-origin surfaces: the console is served from this same server, and an
// agent posts to /mcp from a terminal. Neither is meant to be driven by another website — but a
// form or a no-cors fetch from any page could POST to them, and the response being unreadable
// does not undo the write. A cross-site request always carries an Origin, so requiring it to be
// absent (a real client) or loopback (the console) is the whole check.
func originMW(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		guarded := strings.HasPrefix(r.URL.Path, "/admin") || strings.HasPrefix(r.URL.Path, "/mcp")
		origin := r.Header.Get("Origin")
		if guarded && origin != "" && !originAllowed(origin, nil) {
			http.Error(w, "cross-origin requests are not allowed here", http.StatusForbidden)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// corsMW makes the data plane reachable from a browser app served on another origin — the
// normal local setup (a Vite dev server on :5173 talking to the emulator on :9191), and the
// whole point of the auth service. It mirrors the hosted behavior: the request Origin is
// REFLECTED (with `Vary: Origin`) rather than a blanket "*", and credentials are deliberately
// NOT allowed. That is safe because these endpoints carry no cookies — they authenticate with
// a Bearer token that JS must attach explicitly, so a foreign page has no ambient credential
// to ride.
//
// Scoped to /v1/* and /_blob/* on purpose. The admin plane is same-origin (the console is served
// from this same server) and, hosted, is cookie-authed with a CSRF Origin check — giving it CORS
// here would teach a habit the hosted service does not allow.
//
// /_blob is where a browser PUTs an upload's bytes. Hosted that PUT goes to object storage on
// another origin entirely, where CORS is configured on the bucket; without the same allowance
// here, an upload that works in production would fail from a Vite dev server and look like an
// emulator bug. PUT is in the method list for that reason and no other.
//
// WITH ONE DIFFERENCE FROM HOSTED, and it is the difference that matters. Hosted, the reflection
// is safe because the endpoints carry no ambient credential: a Bearer token is required and a
// foreign page does not have one. In dev-open mode ANY bearer works, so a foreign page can
// simply send one — and reflecting its origin would hand every website the developer visits a
// complete API client for their local data. So in dev-open mode only LOOPBACK origins are
// reflected (a Vite dev server is exactly that); --allow-origin widens it for a phone on the LAN.
func corsMW(next http.Handler, devOpen bool, allowed []string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasPrefix(r.URL.Path, "/v1/") && !strings.HasPrefix(r.URL.Path, "/_blob/") {
			next.ServeHTTP(w, r)
			return
		}
		origin := r.Header.Get("Origin")
		if origin == "" {
			origin = "*"
		} else if devOpen && !originAllowed(origin, allowed) {
			// No CORS headers: the browser refuses the response, which is the same answer it
			// would give for a host that was never allowed.
			if r.Method == http.MethodOptions {
				w.WriteHeader(http.StatusNoContent)
				return
			}
			next.ServeHTTP(w, r)
			return
		}
		h := w.Header()
		h.Set("Access-Control-Allow-Origin", origin)
		h.Set("Access-Control-Allow-Methods", "GET,PUT,POST,DELETE,OPTIONS")
		h.Set("Access-Control-Allow-Headers", "Authorization,Content-Type")
		h.Set("Access-Control-Expose-Headers", "ETag")
		h.Set("Access-Control-Max-Age", "86400")
		h.Add("Vary", "Origin")
		// Preflight never reaches a route.
		if r.Method == http.MethodOptions {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func logMW(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		next.ServeHTTP(w, r)
		if r.URL.Path != "/" && r.Method != "OPTIONS" {
			log.Printf("%s %s", r.Method, r.URL.Path)
		}
	})
}

// siteLogMW logs the site's requests WITH their status, and does not skip "/" the way the API's
// logger does — on a website the homepage is the request you most want to see, and a 404 that
// looks identical to a 200 in the log is the thing you are usually there to find.
func siteLogMW(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rec := &statusRecorder{ResponseWriter: w, status: http.StatusOK}
		next.ServeHTTP(rec, r)
		log.Printf("site %d %s %s", rec.status, r.Method, r.URL.Path)
	})
}

type statusRecorder struct {
	http.ResponseWriter
	status int
}

func (s *statusRecorder) WriteHeader(code int) {
	s.status = code
	s.ResponseWriter.WriteHeader(code)
}
