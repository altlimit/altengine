# Changelog

Changes that affect how the CLI, the emulator or an SDK is used. Releases are tagged `vX.Y.Z`
(CLI), `go/vX.Y.Z`, `js/vX.Y.Z`, `php/vX.Y.Z` and `python/vX.Y.Z`.

## Unreleased

### Emulator

- `GET /v1/search/{instance}/ns/{ns}/idx/{index}/stats` and
  `GET /v1/datastore/{instance}/ns/{ns}/stats` report a document count and stored size, with the
  MCP tools `search_get_stats` and `datastore_get_stats`. The size follows the data but is not the
  number of bytes the hosted service reports.
- `GET /v1/search/{instance}/usage` and `GET /v1/datastore/{instance}/usage`, with the MCP tools
  `search_get_usage` and `datastore_get_usage`. The emulator meters nothing, so they answer with
  the hosted response for a month that has no usage.
- Search, index, get, list and delete responses on a search index carry
  `usage: { queries, reads, rows_written }`, as the hosted ones do, in the REST API, `env.search`
  and the MCP tools. The emulator meters nothing, so every count is 0.
- Auth: `passwordEnabled` (default on; off closes `/signin` and password reset, and sign-up
  takes no password and issues a sign-in code instead), `magicLinkEnabled` + `magicLinkUrl`
  (the sign-in link is printed to the log beside the code), and `allowedEmailDomains`
  (sign-up refused outside them with `403 EMAIL_DOMAIN_NOT_ALLOWED`). `auth_create_user`
  takes no `password` for an account that signs in by code.

### SDKs

- Go and JS: a search response carries `facets_exact` / `sort_exact` (`FacetsExact`, `SortExact` in
  Go) when the hosted service estimated the facet counts or sorted only the top matches by rank.
- All SDKs: `stats()` (`Stats` in Go) on a search index and on a datastore client, for its document
  count and stored size.
- All SDKs: `usage()` (`Usage` in Go) on a search and a datastore client, for a month's usage by
  index or namespace.
- All SDKs: what each search index call was billed. A search and a page of documents carry it as
  `usage` (`Usage` in Go). For the calls that return only ids, documents or a count: Go adds it up
  in `WithUsage(ctx, &u)`, JS `put` and `delete` return `usage` and `get` takes `onUsage`, Python
  takes `on_usage`, and PHP sets a by-reference `$usage`.
- JS: `auth.createAccount(fields)` resolves to `signed_in`, `signin_code_sent` or
  `verification_required`. `signUp` rejects, rather than storing an empty session, when the
  sign-up issued no tokens. `AuthConfig.methods` gains `magic_link`.

- JS: a container `Service` has `rollout` (`{ replaced, total, failed }` while a new version
  replaces its copies one at a time, else `null`), and a service log line has `instance`, the
  copy that printed it. The emulator reports `rollout: null`: it replaces its one container at
  once.

- JS, Python and PHP skip automatic retries for datastore puts that contain a server-generated key.
- PHP requires Guzzle 7.15.2 or later in the 7.x series.

- Search sort by an atom field takes a string default: `default?: number | string` in JS, and
  `SortSpec.DefaultText` in Go (sent as `default`; set at most one of it and `Default`).
- Go: `SearchRequest.CountOnly` sends `limit: 0`, and `SortSpec.Asc` sends `desc: false`.
  Neither could be sent before, because a zero `Limit` and a false `Desc` are omitted.
- Python: a `ChannelSocket` can be built outside a running event loop on Python 3.9. Before,
  its message queue was bound to whatever loop existed at construction, so building one after
  an `asyncio.run()` raised "There is no current event loop".

- All SDKs fall back to `ALTENGINE_KEY` after `ALTENGINE_API_KEY`.
- JS: `require()` gets CommonJS type declarations; `ChannelSocket` works on Node 20 with the
  `webSocket` option.
- JS: `verifyWebhook({ secret, body, signature, timestamp, toleranceMs })` checks an automation
  completion webhook's signature and timestamp.
- JS: a channel socket pings at least once a minute; a longer `pingIntervalMs` is capped at
  60000, because the service closes a socket (4408) that goes 15 minutes without one.
- Go, Python and PHP send a `User-Agent`; the Python package ships `py.typed`.
- JS: `ae.mailbox(instance)` — `info`, `list`, `wait`, `get`, `raw`, `attachment`, `markRead`,
  `send`, `reply`, `keep`, `delete` and `addresses.list` / `create` / `disable`. Attachment
  `content` may be base64 text, a `Uint8Array`, an `ArrayBuffer` or a `Blob`.
- JS: `ae.tasks(instance)` — `info`, `queues`, `queue`, `createQueue`, `updateQueue`,
  `pauseQueue`, `resumeQueue`, `purgeQueue`, `deleteQueue`, `add`, `list`, `listAll`, `get`,
  `cancel`, `run`, `lease`, `ack`, `extend` and `release`, with `TaskDelivery` for a target's
  request body. A taken task name comes back as a result, not a throw; an add is retried only
  when every task in it is named, and a lease never. Queues and tasks take `deadlineSeconds`;
  `TaskEnvelope` carries `deadlineAt`.
- JS, Go and Python channel sockets send the token as a subprotocol (`ws_endpoint` +
  `protocols`), not in the URL; a token response with only `ws_url` is still opened as before.
  An explicit `url` / `URL` option now sends the token as a subprotocol too. The token response
  types gain `ws_endpoint` and `protocols`; `ws_url` is deprecated.

## v0.2.44 — 2026-12-06

### CLI

- `altengine dev deploy` reads version 2 manifests (`"altengine": 2`): a mailbox is created with
  its names, file store, settings and routes, once; a container instance may declare job images
  (`jobImages`); a function may be granted a mailbox. Version 1 and 2 manifests may declare a
  container instance's services, with their secrets (`--secret <key>/NAME=value`).
- A new local mailbox starts with `keepRaw: false` and `keepAttachments: true`, as hosted.
- The emulator holds functions to the hosted limits: a request and a response of at most 32 MB
  each (`413` before the run; `500 RESPONSE_TOO_LARGE`), a request body without a
  `Content-Length` of at most 1 MB (`411 LENGTH_REQUIRED`), 60 seconds to answer (`504
  DEADLINE_EXCEEDED`, was 30 s and a `500`), and no WebSocket (`400 UNSUPPORTED`).
- A binding call that fails throws an `Error` that carries `code` and `status`, as hosted.
- Datastore get, query and aggregate check `consistency` (`strong` or `eventual`) and
  `max_stale_ms` (0 to 60000), in the body or the query string, and answer `400
  INVALID_ARGUMENT` for any other value, as hosted. Locally every read is strong, so a valid
  value changes nothing.
- MCP `create_instance` takes `storageClass` (Search and Datastore) and `slug` (mailbox), as
  hosted. A mailbox's address is its instance name locally, so a `slug` must equal the name; a
  different one is refused, naming the instance name to use instead.

## v0.2.43 — 2026-12-02

### Emulator

- **Container services run locally.** A service is a container on your Docker daemon:
  `PUT /v1/container/{instance}/services/{name}` records a definition (an `image`, or
  `build.dockerfile` with the instance's `allowDockerfiles`), and its first request or a
  `start` builds and starts it. It answers at `/run/{instance}--{service}/` (the default
  service also at `/run/{instance}/`), forwarded with the hosted header handling, and
  `env.container.request` / `env.container.service` reach it from a function. The routes, the
  eight MCP tools (`container_service_*`, `container_secrets_set`) and the binding share one
  implementation. Secrets, `rotate-key`, logs, build logs, `maxServices`,
  `maxServicesMonthlyUsd` and `onServiceChange` work as hosted.
- Local services never sleep and are not billed; definitions and secrets are kept in memory;
  `build.context` answers `501`. See "Not emulated" in `cli/README.md`.
- `altengine dev` removes its service containers on Ctrl-C and `SIGTERM`, and deleting a
  container instance now cancels its running jobs and removes its services.
- A service takes `scale: {min, max}` (MCP `scale_min`, `scale_max`), validated as hosted, and
  `maxServicesMonthlyUsd` counts `max` copies. Locally a service runs one container whatever
  `max` is.
- An instance holds one service by default (`maxServices`), with a `$35` monthly ceiling.

## v0.2.42 — 2026-11-27

### Emulator

- Mailbox keeps attachments and raw messages in a blob instance you choose, its **file store**,
  as hosted. Set it in the console's mailbox Settings (or create `<mailbox>-files` there), with
  `PUT /admin/mailbox/{id}/file-store`, or with the new MCP tool `mailbox_set_file_store`.
  Each file is a private object in that blob instance, named `<mailbox>-<message>…`, and is
  deleted when its message expires or the mailbox is deleted. The blob instance itself stays.
  A blob instance a mailbox keeps its files in cannot be deleted.
- With no file store, attachments are listed (name, type, size, `stored: false`) and not
  stored, and no raw message is kept. A mailbox starts with none.
- `keepRaw` is off by default. The new `keepAttachments` setting is on by default.
- Messages give each stored file's `blobId` (`rawBlobId` for the raw message), so a function
  can read it through `env.blob`. `mailbox_info` reports `fileStore`, `keepAttachments` and
  `keepRaw`.
- Search refuses a put holding a document whose JSON is over 1 MiB, with `400
  DOCUMENT_TOO_LARGE` naming the document's id and position, as hosted. Nothing in that
  request is written.

## v0.2.41 — 2026-11-27

### Emulator

- The console's Search page has a namespace picker. Before, it read only the default
  namespace, so an app that keeps its indexes in namespaces (one per tenant, say) showed an
  empty "pick index" list. It opens on the default namespace if that holds an index, else on
  the first one that does; typing a name opens a new one to insert into.
- Search `GET /namespaces` lists only namespaces that hold an index, as hosted. Before, it also
  listed every namespace that had only been read. Index listings carry their real `namespace`
  instead of `""`.

## v0.2.40 — 2026-11-27

### Emulator

- Search `field:value` with a number or date value matches by each type the field holds, as
  hosted: an atom or untokenprefix by its literal text, full text by its token, a number or
  date numerically. `sku:12345` finds the atom `"12345"` without quotes. Before, any such
  value compared numerically only. Comparisons (`<`, `>=`, `!=`, …) stay numeric only.

## v0.2.39 — 2026-11-26

### Emulator

- Search sorts by an atom field, as hosted: case-insensitively, a multi-valued field by its
  smallest value, and a string `default` (`""` if omitted) for documents without it. Before,
  an atom sort ordered every document as its default. A `default` of the wrong type for the
  field — `default: 0` on an atom field — is now a 400.
- Search `limit: 0` returns counts and facets only, as hosted. Before, the emulator read it as
  the default of 20. A negative `limit` is a 400.
- Search sort `{"expr": "rank", "desc": false}` sorts rank ascending, as hosted. Before, rank
  always sorted descending.
- The MCP `search_query` tool passes `limit: 0` through, as hosted, for counts and facets only.
  Before, it clamped 0 up to 1.
- `github.com/gorilla/websocket` moves to the commit that fixes GO-2026-6278, its weak PRNG for
  WebSocket mask keys, together with `golang.org/x/net` v0.58.0, `x/sys` v0.47.0 and
  `x/term` v0.45.0. These are the newest versions that still build with Go 1.25.

## v0.2.38 — 2026-11-26

### Emulator

- A container image, `ghcr.io/altlimit/altengine` (linux/amd64 and arm64), is pushed with each
  release for docker compose. It is the static binary on `scratch`, runs as a non-root user and
  keeps its data in `/data`. [docker/README.md](docker/README.md) has compose samples.
- `altengine dev --allow-host <name>` (env `ALTENGINE_ALLOW_HOST`) answers to extra hostnames
  besides localhost. A compose service needs this to reach the emulator by its service name.
  Names are matched exactly.
- `altengine health [--port 9191]` exits 0 when the local emulator answers `/healthz`.
- `--reset` empties the data directory instead of deleting it, and keeps its `.gitignore`. In a
  container the directory is a volume's mount point, which cannot be removed.
- `control.json` is written when the emulator first opens a data directory, not when the first
  instance is created. Before, `--reset` refused the directory a run left behind if that run
  created no instance.
- Mailbox waits allow up to 60 s, as the hosted service does.

## v0.2.37 — 2026-11-20

### Emulator

- Deploy to AltEngine manifests: `altengine dev deploy <path|url>` (`--name`, `--var`,
  `--secret key/NAME=value`, `--bind`, `--adopt`, `--confirm-escalation`, `--confirm-source`,
  `--dry-run`, `--json`), `altengine dev --deploy <path|url>` at startup, and `POST /__deploy`
  (loopback only). The hosted parser's rules, limits and messages; create / update / adopt /
  conflict per instance, recorded in `<data>/deploys.json`; the hosted step order, through the
  emulator's MCP tools and REST routes. A static instance is a site served on its own port,
  kept across restarts and redeploys, with its `runtimeConfig` file served from memory.
- `GET /v1/functions/{instance}/settings` returns `allowedHosts` and `corsOrigins`.
- `--static` without `--static-port` moves up a port when a deployed site holds `--port + 1`.
- Prefix grants (`service:prefix*`) resolve as hosted: the exact instance entry, else the longest
  prefix the name starts with, else the service-wide entry; the most specific wins even when it
  is lower.

## v0.2.36 — 2026-10-29

### Emulator

- A task whose delivery outlives its `deadlineSeconds` still records the attempt as a `timeout`
  and schedules its retry, but keeps its concurrency slot until the function or webhook call
  actually returns: `maxConcurrent` is never exceeded, and a task's retry never runs beside its
  own late call. When that call returns, the timed-out attempt's `error` gains "; the target
  answered http:<status> after <N>s" (or `error` when the call failed). Webhook requests are no
  longer cut off at the deadline. The hold lasts at most 14.5 minutes from the attempt's start:
  then the slot is freed, a webhook request is cancelled, and the attempt's `error` gains
  "; still running when this run of the queue ended (<N>s)".

## v0.2.35 — 2026-10-28

### Emulator

- Tasks service: `/v1/tasks/{instance}`, the fourteen `tasks_*` MCP tools, the
  `docs://tasks/guide` resource, `env.tasks` (`queues`, `getQueue`, `createQueue`,
  `updateQueue`, `pauseQueue`, `resumeQueue`, `purgeQueue`, `deleteQueue`, `add`, `get`, `list`,
  `cancel`, `run`, `lease`, `ack`, `extend`, `release`) and a console Tasks tab. Every instance
  has a `default` queue. A push queue delivers to a function (`x-ae-trigger: task`, body
  `{task, payload}`), a channel or a webhook signed with the instance's `whsec_` key, within
  about a second of a task falling due; a pull queue is leased and acked. Retries back off from
  `minBackoffSeconds`, doubling `maxDoublings` times; a timeout, 408, 429 or 5xx is retried and
  any other 4xx or a 3xx fails the task, which is then copied to the queue's `deadLetterQueue`.
  A target's `Retry-After`, `x-task-retry: never | retry | defer` and `x-task-max-attempts`
  steer its retries unless the queue's `targetControl` is off. A `name` makes an add
  idempotent while the finished task's record is kept (`retentionDays`, 1–30, default 7); an
  add that lands nothing answers 409 with the per-task results and an `error`. Naming a channel
  target takes `write` on that channel instance.
- A delivery is waited for the queue's `deadlineSeconds` (15–840, default 600), or a task's own
  `deadlineSeconds`; past it the attempt is a `timeout` ("no answer within the Ns deadline") and
  is retried, while the target keeps running. Functions and webhooks share the one deadline.
  The task sent to a target carries `deadlineAt` (epoch ms), a task record carries its own
  `deadlineSeconds` (null for the queue's), and `tasks_set_queue` takes `targetControl` and
  `deadlineSeconds`.
- Triggers: a datastore or blob instance's `triggers` config, and a mailbox route's
  `{ "queue": "<tasks-instance>/<queue>" }` action, add a task per matching write
  (`datastore.write`, up to 100 events per task), upload or delete (`blob.create` with a
  one-hour download `url`, `blob.delete`) or message. The queue must exist when the rule is
  saved. A write never waits for or fails because of a trigger, and a chain more than 8 deep is
  cut.
- The console's mailbox routes editor offers the `queue` action.

## v0.2.34 — 2026-10-27

### Emulator

- Mailbox sends and replies take `attachments` (up to 32; `{ filename, contentType, content,
  contentId }`, `content` base64 — or bytes from a function) on `/v1`, `env.mailbox.send` /
  `reply`, `mailbox_send` / `mailbox_reply` and the console's new Send tab and Reply form. A
  message over 5 MB once encoded is refused with 413 before it counts against a send cap; a
  send or reply body over 8 MB is 413. The sent message lists its attachments and they
  download like received ones; a send looped back to a local mailbox carries them.
- `POST /v1/mailbox/{instance}/messages/{id}/keep` `{ "days": 1–90 }`, `env.mailbox.keep` and
  the `mailbox_keep_message` tool set one message's expiry. `write` extends; an earlier date
  needs `full`; the MCP tool only extends. The console's message view has a "Deleted after"
  control.
- `GET /v1/mailbox/{instance}` and `mailbox_info` return `sendPaused`, always `null` locally.
- Route matching is checked against `conformance/fixtures/mailbox-routes.json`, the cases the
  hosted service asserts too. A route condition of only spaces is refused instead of saving as
  "match anything".

## v0.2.33 — 2026-10-26

### Emulator

- Mailbox service: `/v1/mailbox/{instance}`, the `mailbox_*` MCP tools and `env.mailbox`
  (`info`, `list`, `get`, `send`, `reply`, `markRead`, `listAddresses`, `createAddress`,
  `disableAddress`, `delete`). Addresses are `<instance>[.<name>]@mail.localhost`
  (`--mail-domain` or `ALTENGINE_MAIL_DOMAIN`). Routes call functions, publish to channels and
  POST signed webhooks. Nothing sent leaves the emulator: sends are recorded, and a send to a
  local address is delivered into that mailbox (console toggle). The console's Mailbox tab
  composes test mail, uploads `.eml` files and replays a message through the current routes.
  `--smtp` starts an SMTP listener on `127.0.0.1:2525` (`--smtp-addr`, `--smtp-auth pass|none`).
- A functions instance's `defaultFunction` answers `/fn/{instance}/` and every path whose first
  segment names no other function, with the full path. A named function still wins, and `/api`,
  `/admin` and `/v1` never reach it. It must name a deployed function, and deleting that function
  clears it. `functions_list` and `GET /v1/functions/{instance}` return `default_function`.
- A function called by a container job's completion sees `x-ae-trigger: container`.

## v0.2.32 — 2026-10-20

### Emulator

- Channel subscribe takes its token from `Sec-WebSocket-Protocol: altengine.v1,
  altengine.token.<token>` (answered with `altengine.v1`) or `Authorization: Bearer`, as hosted.
  `?token=` still works, wins over a header, and is answered with `Deprecation`,
  `Sunset: Sun, 31 Jan 2027` and a `rel="deprecation"` `Link`. Token mints return `ws_endpoint`
  and `protocols` beside `ws_url`.

## v0.2.31 — 2026-10-20

### CLI

- `altengine login` / `altengine logout` save and remove an API key (stdin, no echo; `0600`
  file in the user config directory, `ALTENGINE_CREDENTIALS` overrides the path).
- The API key is read from `ALTENGINE_API_KEY` (documented) or `ALTENGINE_KEY` (still accepted).
- `ALTENGINE_URL` is optional; it defaults to `https://api.altengine.net`. An `http://` URL is
  refused unless it is `localhost`.
- `--json` on deploy, `functions list|versions`, `static deploy|list|rollback|info` and
  `automation deploy|scripts|agents|run|runs`.
- `functions delete [--version n]` and `automation delete`; both ask first, or need `--yes`.
- `functions activate`, `automation rollback` and `static activate` are aliases of the existing
  commands.
- `automation runs --cursor` and `static list --cursor` continue a paged listing.
- `automation send` exits 1 when no job received the value.
- `<group> --help` prints to stdout and exits 0; usage errors go to stderr with exit 1.
- Hosted calls retry 429/503 and connection failures (and 502/504 for GET/PUT/DELETE).
- `dev --reset` refuses a directory without `control.json`, and asks first on a terminal
  (`--yes` skips).
- `altengine version` reports the module version for a `go install` build.
- Release binaries: `windows/arm64` added; each binary has a build-provenance attestation.

### Emulator

- The config `PUT` replaces the whole config, as hosted; a bare config body is saved.
- Config writes (console `PUT`, `patch_instance_config`, `auth_set_rules`) are validated with
  the hosted rules. Unset rate limits are `null`, not `0`.
- Configured `rateLimit` / `publishRateLimit` / `connectRateLimit` are enforced (429
  `RATE_LIMITED`).
- Function `subRequests` and `cpuMs` are validated on deploy; `fetch()` calls past
  `subRequests` throw.
- Datastore index declarations are validated as hosted (1–8 fields, 64 per collection, …).
- The data directory is `0700`, `control.json` `0600`, and a created data directory gets a
  `.gitignore`.
- A JSON body over 8 MiB is a 413; channel frames over 64 KiB close the socket; multipart parts
  are bounded by the reserved size and abandoned uploads are reaped after 6 hours.

## Earlier

Releases before v0.2.31 are on the [releases page](https://github.com/altlimit/altengine/releases),
each with a comparison of the commits it carried.
