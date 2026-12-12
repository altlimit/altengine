# @altenginenet/sdk

Official JavaScript/TypeScript SDK for [altengine](https://www.altengine.net) —
managed **datastore**, **search**, realtime **channels**, **blob** storage,
**containers**, **mailboxes** and **task queues** behind one API key. Zero dependencies, fetch-based, works in
Node ≥20, browsers, and edge runtimes.

Install the SDK in your project:

```bash
npm install @altenginenet/sdk
```

To install from the development checkout, run

```bash
git clone https://github.com/altlimit/altengine
cd altengine/js && npm install && npm run build
```

## Your first datastore write

From a checkout, build the SDK as shown above and start the emulator with
`altengine dev` in a second terminal. Run the example from the `js` directory:

```bash
ALTENGINE_URL=http://127.0.0.1:9191 ALTENGINE_API_KEY=dev ALTENGINE_DATASTORE=demo node examples/first-write.mjs
```

It prints `first-write Hello from AltEngine` after reading back the document.
Rerunning it updates the same key in the `sdk-quickstart` namespace.

To run against hosted AltEngine, create a datastore instance and grant a project
API key read and write access to it. Set `ALTENGINE_DATASTORE` to the instance
name and supply `ALTENGINE_API_KEY` through your server's secret configuration.
Leave `ALTENGINE_URL` unset to use the production endpoint. From a server-side
Node project with the release installed, run the same program:

```bash
node node_modules/@altenginenet/sdk/examples/first-write.mjs
```

## Setup

```ts
import { AltEngine } from "@altenginenet/sdk";

const ae = new AltEngine({ apiKey: "ae_..." });   // production: https://api.altengine.net
```

Everything is overridable, nothing is required:

- `apiKey` — falls back to the `ALTENGINE_API_KEY` env var
- `dev: true` — target the [local emulator](https://github.com/altlimit/altengine)
  at `http://127.0.0.1:9191` (`altengine dev`)
- `baseUrl` — explicit origin; also settable via the `ALTENGINE_URL` env var
  (resolution: `baseUrl` → `dev` → `ALTENGINE_URL` → production)

```ts
const local = new AltEngine({ dev: true, apiKey: "dev" });        // emulator
// ALTENGINE_URL=http://127.0.0.1:9191 node app.js                 // same, via env
```

Retryable failures (429 with `Retry-After`, 502/503/504, network errors) are retried
up to 3 times with jittered backoff — except transactions, publishes and datastore puts with server-generated keys, which are
never auto-retried. Errors throw `AltEngineError` with `code`, `status`, `details`,
and `retryAfter`.

## Datastore

JSON documents in collections, per-namespace, with index-served queries,
aggregates, and atomic transactions.

```ts
const db = ae.datastore("myapp", { namespace: "prod" });

const { keys } = await db.put("todos", [{ data: { title: "ship SDK", done: false } }]);
const doc = await db.get("todos", keys[0]);         // null when missing
const docs = await db.get("todos", keys);           // array in → array out, nulls for missing
await db.delete("todos", keys);                     // missing keys are no-ops

// Queries (cursor pagination handled by queryAll)
const page = await db.query("todos", {
  where: [{ field: "done", op: "=", value: false }],
  order: [{ field: "priority", dir: "desc" }],
  limit: 100,
});
for await (const d of db.queryAll("todos", { where: [{ field: "owner", op: "=", value: "ana" }] })) {
  // …
}

// Aggregates
const { groups } = await db.aggregate("todos", {
  group: ["owner"],
  metrics: [{ fn: "count", as: "n" }, { fn: "sum", field: "priority", as: "total" }],
});

// Transactions (atomic within a namespace; failed check throws 409)
await db.transaction([
  { op: "check", collection: "users", key: "u1", exists: true },
  { op: "mutate", collection: "counters", key: "todos", increment: { total: 1 }, upsert: true },
]);

// Indexes
await db.indexes.create("todos", { fields: ["owner", "created:desc"] });
```

## Search

Full-text search with typed fields, facets, snippets, sorting, and cursors.

```ts
import { f, facet } from "@altenginenet/sdk";

const idx = ae.search("myapp").index("products");

await idx.put([{
  id: "p1",
  fields: [
    f.text("title", "Blue Suede Shoes"),
    f.atom("sku", "BS-001"),
    f.number("price", 59),
    f.date("added", new Date()),
    f.geo("store", { lat: 37.77, lng: -122.41 }),
  ],
  facets: [facet.atom("category", "shoes"), facet.number("price", 59)],
}]);

const doc = await idx.get("p1");                 // null when missing
const docs = await idx.get(["p1", "nope"]);      // array in → array out, nulls for missing

const res = await idx.search({
  query: 'shoes price<100',
  facets: ["category"],
  snippet: { fields: ["title"] },
  sort: [{ expr: "price" }],
  limit: 20,
});

for await (const hit of idx.searchAll({ query: "shoes" })) { /* cursor-paged */ }
```

`put`, `delete`, `search` and `listDocuments` return `usage`, what the call was billed:
`{ queries, reads, rows_written }`. `get` returns only documents, so it takes a callback:
`idx.get("p1", { onUsage: (usage) => … })`. The emulator reports zeros.

## Channels

Server side — mint subscriber tokens, publish, read presence:

```ts
const ch = ae.channel("myapp");
const tok = await ch.createToken({ channels: ["room:1"], ttl_seconds: 3600, presence_id: "u42" });
await ch.publish("room:1", { hello: "world" });
const roster = await ch.presence("room:1");
```

Browser side — hand the page a token from your backend and subscribe over
WebSocket (auto-reconnect, resubscribe, keepalive):

```ts
import { ChannelSocket } from "@altenginenet/sdk/channel";

const sock = new ChannelSocket({
  getToken: () => fetch("/api/channel-token").then((r) => r.json()), // the token response: { token, ws_endpoint, protocols, … }
});
sock.on("message", ({ channel, data }) => render(data));
await sock.connect();
await sock.subscribe(["room:2"]);
```

The `@altenginenet/sdk/channel` subpath contains no API-key code — safe to bundle
into client apps.

## Automation

Run scripts on your own Windows machines — driving desktop applications and
internal endpoints nothing on the internet can reach. Scripts are deployed with
the CLI (`altengine automation deploy`); this starts them and reads what they
produced.

```ts
const auto = ae.automation("fleet");

// Start and wait. The run is finished when its OUTPUT has landed, not when the
// script returned — so a `done` here always has its files, with live links.
const { run, artifacts } = await auto.run(
  { script: "nightly-export", params: { date: "2026-08-30" }, labels: ["site-dallas"] },
  { onPoll: (r) => console.log(r.status, r.phase ?? "") },
);
for (const a of artifacts) console.log(a.name, a.size_bytes, a.url);

// Or start and come back later.
const started = await auto.start({ script: "nightly-export" });
const page = await auto.logs(started.id);
await auto.cancel(started.id);
```

A `queued` run is not a failure: no matching machine is online yet, and an office
PC being asleep is the ordinary case. `wait`'s `timeoutMs` bounds the WAIT, not
the run — giving up leaves the job running on the machine, so call `cancel` if
that is what you meant.

A run's completion webhook is signed with the instance's webhook signing secret
(`whsec_…`, shown to an organization owner). Verify it against the raw body:

```ts
import { verifyWebhook } from "@altenginenet/sdk";

const ok = await verifyWebhook({
  secret: process.env.ALTENGINE_WEBHOOK_SECRET!,
  body: await request.text(), // the raw body, not a re-serialised parse
  signature: request.headers.get("x-altengine-signature"),
  timestamp: request.headers.get("x-altengine-timestamp"),
  // toleranceMs: 5 * 60 * 1000 (the default)
});
```

Organization API key only. End-user identity tokens are refused here as they are
for containers: a run spends time on hardware you own, and access rules bound
what a user may read, not what they may spend.

## Blob

Files, stored and served. **The bytes never travel through the API**: every
upload and download goes to a presigned URL, straight to storage.

```ts
const files = ae.blob("assets");

// `put` picks the transfer — one PUT, or a multipart upload for a Blob/File
// bigger than storage takes in a single request.
const rec = await files.put("invoice.pdf", pdfBytes, { contentType: "application/pdf" });
rec.blobkey;   // blob:<instance>:<id> — the handle to store in a document
rec.url;       // the public URL, or null when the object is private

const { download_url, expires_at } = await files.get(rec.id);   // signed, minutes
const bytes = await files.bytes(rec.id);

for await (const b of files.listAll({ prefix: "invoices/" })) console.log(b.name, b.size);
await files.setPublic(rec.id);
await files.delete([rec.id]);
```

For a browser upload, your backend decides whether this user may upload and how
big the file may be, then hands over a URL that does exactly that:

```ts
const minted = await files.uploadUrl({ name, size, content_type: type });
// the page PUTs the bytes to minted.upload_url with that content-type
```

The size is signed into the URL, so it is the real bound on what whoever holds it
can make you store. There is no commit step — the row is promoted by the side
that received the bytes, so a `get` straight after an upload reads `ready`.

A container job that was given a store reads it from its own environment:

```ts
import { blobFromJobEnv } from "@altenginenet/sdk";

const out = blobFromJobEnv();          // AE_BLOB_URL + AE_BLOB_TOKEN
await out.put("result.csv", csv, { contentType: "text/csv" });
```

That token puts and gets. It cannot `list` the store, cannot publish (`setPublic`,
or `public: true` on an upload) and cannot delete — each a 403 naming what was
refused, never a quiet downgrade.

## Containers

A Docker image run as a background job, for work that will not fit in a function.

```ts
const jobs = ae.container("batch");

const job = await jobs.run({
  image: "ghcr.io/me/worker:1",
  cmd: ["./run", "--period", "2026-08"],
  size: "medium",
});
const done = await jobs.wait(job.id, { onPoll: (j) => console.log(j.status) });
console.log(done.exit_code, done.cost_usd);

const { lines, cursor } = await jobs.logs(job.id);
await jobs.cancel(job.id);
const { sizes, allowed_images, max_timeout_ms } = await jobs.sizes();
```

Only images on the instance's allowlist launch; an empty allowlist runs nothing.
`run` returns as soon as the machine exists — a job's output goes to blob or to a
completion function, not back through this call. `wait`'s `timeoutMs` bounds the
wait, not the job: giving up leaves the machine running and billing, so call
`cancel` if that is what you meant.

`list` is keyset-paged and its `cursor` feeds back as `before`; `listAll` walks
the pages for you.

Organization API key only, like automation.

### Services

An image run as an HTTP endpoint at its own address, instead of as a job.

```ts
const services = ae.container("shop").services;

await services.setSecrets({ set: { DATABASE_URL: "postgres://…" } });
await services.deploy("api", {
  image: "ghcr.io/me/api:3",
  port: 8080,
  health: { path: "/healthz" },
  secrets: ["DATABASE_URL"],
});

await services.start("api");
const api = await services.waitUntilRunning("api", { timeoutMs: 600_000 });
console.log(api.url);

const { lines } = await services.logs("api");
await services.stop("api");
await services.remove("api");
```

`deploy` only records the definition: nothing is built, started or billed until
the service's first request or a `start`. Give `build: { dockerfile: "<text>" }`
instead of `image` to have it built; `buildLog` reads the build's output. A build
must be stateless: an image nothing has run for 30 days is deleted and built
again from the same text.

`deploy`, `remove`, `rotateKey` and `setSecrets` take full access; `start` and
`stop` take write. `secrets()` returns names, never values.

## Mailbox

Email addresses an app or agent owns. Any name works: `<slug>.<anything>@<domain>`
receives mail with no call needed.

```ts
const mb = ae.mailbox("acme");

// Start waiting BEFORE handing the address out, so older mail is not mistaken for it.
const { messages } = await mb.wait({ after: "now", to: "signup", timeoutSeconds: 30 });
const msg = await mb.get(messages[0].id);

await mb.reply(msg.id, {
  text: "Invoice attached.",
  attachments: [{ filename: "invoice.pdf", contentType: "application/pdf", content: pdfBytes }],
});
await mb.send({ from: "billing", to: ["jane@example.com"], subject: "Receipt", text: "…" });

const { url } = await mb.attachment(msg.id, 0); // short-lived; no key needed to fetch it
await mb.keep(msg.id, 90);                      // 1–90 days from now
await mb.markRead(msg.id);

const page = await mb.list({ direction: "in", unread: true, limit: 25 }); // pass page.cursor back
await mb.addresses.create({ local: "billing", label: "receipts" });
```

`content` is base64 text, or a `Uint8Array`, `ArrayBuffer` or `Blob` that the SDK
encodes. Up to 32 attachments; the whole message must stay under 5 MB once encoded
(about 3.6 MB of files), or the send fails with 413. `send` and `reply` are never
retried. In the default `reply` send mode, a recipient must have written to the
mailbox first, in authenticated mail.

`wait` returns `{ messages, cursor }` and is empty on timeout; call it again from
`cursor`. Organization API key only.

## Tasks

Queues of work. A push queue delivers each task to a function, a channel or a signed
webhook, retrying with backoff until it is accepted; a pull queue holds tasks for workers.

```ts
const tq = ae.tasks("jobs");

await tq.createQueue("emails", { target: { function: "app/send-email" }, ratePerSecond: 5 });
await tq.add("emails", { name: "welcome-42", payload: { userId: 42 }, delay: 60 });

// A pull queue: lease, work, ack — or give it back.
await tq.createQueue("reports", { mode: "pull" });
for (const t of await tq.lease("reports", { count: 10, leaseSeconds: 120 })) {
  try {
    await tq.ack(t.id, t.leaseId, await build(t.payload));
  } catch (e) {
    await tq.release(t.id, t.leaseId, { error: String(e), delaySeconds: 30 });
  }
}

for await (const t of tq.listAll("emails", { state: "failed" })) await tq.run(t.id); // retry
```

A task with a `name` is added once: a name already taken comes back as `{ ok: false,
code: "TASK_EXISTS" }`, not a throw, while the finished task's record is kept (the
instance's `retentionDays`). An add is retried on a transient failure only when every task
in it is named.

A function or webhook target receives `TaskDelivery` — `{ task, payload }` — and must
answer 2xx before `task.deadlineAt` — the queue's `deadlineSeconds` (15–840, default 600),
or the task's own. A timeout, 408, 429 or 5xx is retried; any other 4xx fails the task at
once. A target past its deadline is not stopped, so delivery is at least once, so handle `task.id` idempotently. The answer may steer the
retry with `Retry-After`, `x-task-retry: never | retry | defer` and
`x-task-max-attempts` (`TASK_RETRY_HEADER` and friends). Webhook deliveries are signed
like automation's: check them with `verifyWebhook`. Organization API key only.

### Levels

A grant level is a ceiling, and they are cumulative: `read` < `write` < `full`.

| Level | Blob | Container | Mailbox | Tasks |
|---|---|---|---|---|
| `read` | `get`, `bytes`, `list` | `get`, `list`, `logs`, `sizes` | `info`, `list`, `wait`, `get`, `raw`, `attachment`, `addresses.list` | `info`, `queues`, `queue`, `list`, `get` |
| `write` | `put`, `uploadUrl`, `setPublic` | `run`, `cancel` | `send`, `reply`, `markRead`, `keep` (later date only), `addresses.create`, `addresses.disable` | `add`, `run`, `cancel`, `lease`, `ack`, `extend`, `release` |
| `full` | `delete` | — | `delete`, `keep` to an earlier date | `createQueue`, `updateQueue`, `pauseQueue`, `resumeQueue`, `purgeQueue`, `deleteQueue` |

A channel target is a publish: naming one, on a queue or a task, also takes `write` on
that channel instance.

## Auth

Auth gives your **end users** accounts and identity tokens, so a browser app can
talk to Datastore and Channel **directly — with no backend of your own**. Access
rules on the auth instance decide what each user may read and write, which is what
makes it safe to hold that token in a browser.

```ts
import { AuthClient } from "@altenginenet/sdk/auth";
import { AltEngine } from "@altenginenet/sdk";

const auth = new AuthClient({ instance: "myapp-auth" });

// Render a sign-in form that matches the instance's configured fields.
const cfg = await auth.config(); // { identity_field, fields, methods, ... }

const res = await auth.signIn("alice@example.com", "hunter2");
if (res.status === "mfa_required") {
  await auth.verifyMfa(res.mfaToken, promptForCode());
}

// Hand the client to the SDK — every request now carries the user's id_token,
// refreshed automatically before it expires.
const ae = new AltEngine({ auth });
const { documents } = await ae.datastore("myapp").query("posts", { limit: 20 });
```

Also available: `signUp`, `createAccount` (sign-up that also reports when no session
was issued: password sign-in off, so a code was emailed, or email verification required),
`passwordlessStart`/`passwordlessVerify` (emailed one-time code or magic link), `passwordResetStart`/`passwordResetVerify`, `me`, `refresh`, and
`signOut`. `auth.onChange(fn)` fires on sign-in/sign-out so your UI can react, and
`auth.user` / `auth.isSignedIn` survive a page reload.

The session persists in `localStorage` by default; pass `storage: memoryStorage()`
(or your own `TokenStorage`) to change that. Like the channel subpath,
`@altenginenet/sdk/auth` contains no API-key code.

> An org API key is a **backend** credential — never ship one to a browser. That
> is why passing `auth` takes precedence over `apiKey`.

## Local development

Run the [altengine emulator](https://github.com/altlimit/altengine) and construct
the client with `dev: true` (or set `ALTENGINE_URL`) — any non-empty API key works:

```bash
alt install altlimit/altengine && altengine dev
```

Get an API key and instances for production at [www.altengine.net](https://www.altengine.net).
