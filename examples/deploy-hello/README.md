# Hello, world: a Deploy to AltEngine sample

One manifest that creates a static site, a mailbox, a container service, a container job image
and the functions that connect them, each saying hello.

| Instance | What it is |
|---|---|
| `site` | The page. It reads its generated `/altengine.json` to find the functions. |
| `mail` | A mailbox with a `hello` address. Mail to it goes to `fns/onmail`, which replies "Hello, world!". |
| `web` | A container service that answers "Hello, world" over HTTP and sleeps when idle, plus one job image. |
| `fns` | `info` (the mailbox address), `container` (calls the service), `job` (starts a job and reads its output), `onmail`. |

## Try it locally

```bash
altengine dev                                  # in one terminal
altengine dev deploy ./altengine.json          # in this folder
```

The emulator prints each instance's address. Mail to the `hello` name is injected with
`POST /v1/mailbox/hello-world-mail/inject?to=hello`, and the container service runs on your own
Docker.

## Publish it

1. Change anything under `app/`, then run `node build.mjs`. It writes `altengine.json` with every
   file pinned by its sha256.
2. Host this folder on any https origin: `index.html`, `altengine.json` and `app/`. For example, as an
   AltEngine static site.
3. Open `index.html` there and press **Deploy to AltEngine**. The link is
   `https://console.altengine.net/deploy?manifest=<origin>/altengine.json`.

The deploy page shows the mailbox address (you choose it), what the container service and its jobs
may cost, and asks for both to be allowed. Deploying sends no mail and starts nothing: the service
starts on the page's first visit, and a job only when someone presses **Run the job**.

The functions are public: anyone with the page can wake the service and start a job (one at a
time), billed to the organization that deployed it.
