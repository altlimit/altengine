# altengine

Developer tooling and SDKs for [altengine](https://console.altengine.net) — managed
**datastore**, **search**, realtime **channels**, end-user **auth**, **functions**,
**blob** storage, **containers**, **static** sites, desktop **automation**, **mailboxes** and
**task queues**, behind one API key.

| Folder | What it is | Install |
|---|---|---|
| [`cli/`](cli/) | Local emulator + admin console (`altengine dev`); deploys functions, sites and automation scripts | `alt install altlimit/altengine` |
| [`docker/`](docker/) | The emulator as a container image, with docker compose samples | `docker pull ghcr.io/altlimit/altengine` |
| [`js/`](js/) | JavaScript/TypeScript SDK (Node, browsers, edge) | `npm install @altenginenet/sdk` · [install instructions](js/README.md) |
| [`go/`](go/) | Go SDK (stdlib HTTP + `coder/websocket`) | `go get github.com/altlimit/altengine/go` |
| [`python/`](python/) | Python SDK (sync + async, `httpx`/`websockets`) | `pip install altengine` · [PyPI](https://pypi.org/project/altengine/) |
| [`php/`](php/) | PHP SDK (Guzzle; channel tokens/publish, no WS) | `composer require altlimit/altengine` · [Packagist](https://packagist.org/packages/altlimit/altengine) |
| [`conformance/`](conformance/) | Cross-SDK conformance scenarios + shared fixtures | — |
| [`examples/`](examples/) | Sample apps, such as a one-click [Deploy to AltEngine](examples/deploy-hello/) app | — |

What each SDK covers today (✓ = a client for that service; functions and static sites are
deployed with the CLI and called over plain HTTP):

| Service | JS | Go | Python | PHP |
|---|---|---|---|---|
| Datastore | ✓ | ✓ | ✓ | ✓ |
| Search | ✓ | ✓ | ✓ | ✓ |
| Channels | ✓ | ✓ | ✓ | tokens + publish (no socket) |
| Auth | ✓ | — | — | — |
| Blob | ✓ | — | — | — |
| Containers | ✓ | — | — | — |
| Automation | ✓ | — | — | — |
| Mailbox | ✓ | — | — | — |
| Tasks | ✓ | — | — | — |

For a service an SDK does not cover, call its REST API directly with the same API key.

Each SDK's README includes its registry package name and source installation instructions.

## Quick start

Run datastore, search, channels, auth, functions, blob and containers locally — one static
binary, no signup (containers need Docker):

```bash
alt install altlimit/altengine     # via https://github.com/altlimit/alt
altengine dev
# → http://127.0.0.1:9191  (admin console + the emulated data planes)
```

Static sites are served from a build directory (`altengine dev --static ./dist`) rather than
deployed locally, and automation has no local stand-in — its runs need enrolled machines, so
those commands talk to the hosted service. [`cli/README.md`](cli/README.md#not-emulated) lists
what else is not emulated.

The emulator is unauthenticated by design and binds localhost for that reason — see
[SECURITY.md](SECURITY.md) before changing `--host`.

Follow [Your first datastore write](js/README.md#your-first-datastore-write) to write and read back a document locally and run the same program against a hosted instance.

Talk to the emulator with the SDK (any non-empty API key works locally):

```ts
import { AltEngine, f } from "@altenginenet/sdk";

const ae = new AltEngine({ dev: true, apiKey: "dev" }); // local emulator

// Datastore: JSON documents with queries, aggregates, transactions
const db = ae.datastore("myapp");
await db.put("todos", [{ data: { title: "ship it", done: false } }]);
const open = await db.query("todos", { where: [{ field: "done", op: "=", value: false }] });

// Search: full-text with facets, snippets, sorting
const idx = ae.search("myapp").index("products");
await idx.put([{ fields: [f.text("title", "Blue Suede Shoes"), f.number("price", 59)] }]);
const hits = await idx.search({ query: "shoes price<100" });

// Channels: realtime pub/sub over WebSocket
const ch = ae.channel("myapp");
const { token } = await ch.createToken({ channels: ["room:1"] });
await ch.publish("room:1", { hello: "world" });
```

Blob stores files, and the bytes never travel through the API. You ask for an upload URL
and PUT to it — locally that URL points back at the emulator, hosted it points at object
storage. Either way the size and content type you declared are enforced by whoever
receives the bytes, so an upload that is refused in production is refused here too:

```ts
const files = ae.blob("myapp");

const rec = await files.put("hello.txt", "hello world", {
  contentType: "text/plain",
  public: true,
});
console.log(rec.url); // http://127.0.0.1:9191/blob/myapp/hello.txt/<id>

const bytes = await files.bytes(rec.id);
for await (const b of files.listAll({ prefix: "invoices/" })) console.log(b.name, b.size);
```

There is no commit step, here or hosted: the row is promoted by the side that received the
bytes, never by the client reporting on itself. Public objects are served from a stable URL
(a `{slug}-blob` hostname in production, a path locally, since there is no wildcard DNS on
your laptop); private ones get a short-lived signed URL from `files.get(id)`. Run
`altengine dev` with a data directory and uploads survive a restart, so a blobkey stored in
a local datastore document still resolves tomorrow.

Containers run a Docker image as a background job, for the work that will not fit in a
function. Locally they run on **your** Docker daemon — unlike everything else here, this
one needs Docker running, and refuses with a clear 503 when it is not. It will not pretend
a job ran:

```ts
// Allow the image first (console → Containers → Settings); an empty allowlist runs nothing.
const jobs = ae.container("myapp");

const job = await jobs.run({ image: "alpine:3", cmd: ["sh", "-c", "echo hi"] });

// `run` returns as soon as the container starts — poll, or have the instance call a function.
const done = await jobs.wait(job.id);
console.log(done.exit_code, (await jobs.logs(job.id)).lines);
```

A container instance also holds **services**: an image run as a long-lived HTTP endpoint instead
of a job. Locally a service is a container on your Docker daemon, started by its first request
and answering at `http://127.0.0.1:9191/run/<instance>--<service>/`:

```ts
const services = ae.container("myapp").services;
await services.deploy("api", { image: "nginx:alpine", port: 80, health: { path: "/" } });
await services.start("api");
const api = await services.waitUntilRunning("api");
console.log(api.url);
```

Drop `dev: true` and the SDK targets production (`https://api.altengine.net`) —
get an API key at [www.altengine.net](https://www.altengine.net). The calls above behave the
same there; what the emulator does not reproduce (billing, plan-level limits, TOTP and passkeys,
email delivery, …) is listed under [Not emulated](cli/README.md#not-emulated).

## Building with an AI agent

The emulator speaks [MCP](https://modelcontextprotocol.io) at `POST /mcp`, with
the hosted service's tools for everything it emulates — create instances, configure
them, read and write data, deploy functions. The automation, desktop and
static-deployment tools are hosted-only ([`conformance/mcp-tools.json`](conformance/mcp-tools.json)
lists them). Point your agent at the local server and
it can build against `altengine dev` rather than doing its experimenting in
production:

```json
{
  "mcpServers": {
    "altengine": {
      "url": "http://127.0.0.1:9191/mcp",
      "headers": { "Authorization": "Bearer dev" }
    }
  }
}
```

Any bearer token works locally; hosted needs a real key with MCP access. Every
tool served here has the hosted tool's name and arguments, so a sequence of calls
that works here works there — parity is checked by the MCP scenarios in
[`conformance/SCENARIOS.md`](conformance/SCENARIOS.md).

The server also publishes `docs://` resources for the search and datastore query
languages, worth reading before the first query: both are App Engine's syntax,
and a model that has not read them will confidently invent Lucene or SQL instead.

## Development

- Go workspace: `go.work` covers `cli/` — `cd cli && go test ./...`
- JS SDK: `cd js && npm ci && npm test` (the test suite builds and spawns the
  emulator automatically, so Go must be installed)
- Every SDK must pass the scenarios in [`conformance/SCENARIOS.md`](conformance/SCENARIOS.md)
  against the emulator; suites are retargetable at a hosted instance via
  `ALTENGINE_CONFORMANCE_URL` / `ALTENGINE_CONFORMANCE_KEY`.

## Releases

- **CLI**: push a `vX.Y.Z` tag (or run the *Release CLI* workflow with a version) to build
  and publish per-platform binaries (installable via [`alt`](https://github.com/altlimit/alt)).
  Each binary carries a signed build-provenance attestation:
  `gh attestation verify altengine_linux_amd64 --repo altlimit/altengine`. The workflow also
  tags `cli/vX.Y.Z`, so `go install github.com/altlimit/altengine/cli/cmd/altengine@latest`
  builds the release and `altengine version` reports it.
- **Go SDK**: push a `go/vX.Y.Z` tag — Go finds a module in a subdirectory by a tag with that
  prefix — and `go get github.com/altlimit/altengine/go@vX.Y.Z` resolves to it.
- **JS SDK**: push a `js/vX.Y.Z` tag matching `js/package.json` to publish
  `@altenginenet/sdk` to npm.
- **Python SDK**: push a `python/vX.Y.Z` tag matching `python/pyproject.toml` to publish to PyPI.
- **PHP SDK**: the standalone Composer distribution is frozen at its existing releases. The SDK source and tests are available in [`php/`](php/).

## Security

The emulator has no authentication by design — see [SECURITY.md](SECURITY.md) for what that
means, how to report a vulnerability, and which divergences from the hosted service count as one.

## License

[MIT](LICENSE).
