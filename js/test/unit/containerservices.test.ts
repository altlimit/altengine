import { describe, expect, it, vi, afterEach } from "vitest";
import { AltEngine, type Service } from "../../src/index.js";

// The services client is thin over REST except for `waitUntilRunning`. What is worth asserting
// is the shape each call puts on the wire, and that waiting ends on the right statuses: a
// service that is asleep has run and will wake, and one that failed is not still coming up.

const json = (status: number, body: unknown) =>
  new Response(JSON.stringify(body), { status, headers: { "content-type": "application/json" } });

function client(fetchImpl: typeof fetch) {
  return new AltEngine({ baseUrl: "http://test.local", apiKey: "k", fetch: fetchImpl });
}

const service = (over: Partial<Service> = {}): Service => ({
  name: "api",
  status: "idle",
  error: null,
  url: "https://shop--api-run.altengine.app/",
  default: true,
  public: true,
  image: "nginx:1",
  size: "small",
  port: 8080,
  sleep: "idle",
  scale: { min: 0, max: 1 },
  copies: 0,
  copies_running: 0,
  rollout: null,
  cmd: null,
  env: {},
  secrets: [],
  health_path: null,
  blob: null,
  cost_usd: 0,
  monthly_max_usd: 10.51,
  last_ran_at: null,
  created_at: 1,
  updated_at: 1,
  ...over,
});

type Call = { method: string; url: string; body: unknown };
function recorder(answer: (c: Call) => Response) {
  const calls: Call[] = [];
  const fetchMock = vi.fn(async (url: any, init: any = {}) => {
    const c: Call = { method: init.method ?? "GET", url: String(url), body: init.body ? JSON.parse(init.body) : undefined };
    calls.push(c);
    return answer(c);
  });
  return { calls, services: client(fetchMock as never).container("shop").services };
}

afterEach(() => {
  vi.useRealTimers();
});

describe("deploying a service", () => {
  it("PUTs the whole definition under its name", async () => {
    const r = recorder(() => json(201, { service: service(), created: true }));
    const out = await r.services.deploy("api", { image: "nginx:1", port: 3000, sleep: "never", secrets: ["DB_URL"] });
    expect(out.created).toBe(true);
    expect(out.service.status).toBe("idle");
    expect(r.calls).toEqual([
      { method: "PUT", url: "http://test.local/v1/container/shop/services/api", body: { image: "nginx:1", port: 3000, sleep: "never", secrets: ["DB_URL"] } },
    ]);
  });

  it("sends a Dockerfile as text", async () => {
    const r = recorder(() => json(200, { service: service({ image: "dockerfile" }), created: false }));
    await r.services.deploy("api", { build: { dockerfile: "FROM node:22\n", context: "src/" }, rebuild: true });
    expect(r.calls[0]!.body).toEqual({ build: { dockerfile: "FROM node:22\n", context: "src/" }, rebuild: true });
  });

  it("sends scale as part of the definition, and reads it back with the copies", async () => {
    const r = recorder(() =>
      json(201, { service: service({ sleep: "never", scale: { min: 2, max: 4 }, copies: 4, copies_running: 2, monthly_max_usd: 42.05 }), created: true })
    );
    const out = await r.services.deploy("api", { image: "nginx:1", sleep: "never", scale: { min: 2, max: 4 } });
    expect(r.calls[0]!.body).toEqual({ image: "nginx:1", sleep: "never", scale: { min: 2, max: 4 } });
    expect(out.service.scale).toEqual({ min: 2, max: 4 });
    expect([out.service.copies, out.service.copies_running]).toEqual([4, 2]);
    // Either bound alone is a definition the type accepts: the other is the platform's default.
    await r.services.deploy("api", { image: "nginx:1", scale: { max: 3 } });
    expect(r.calls[1]!.body).toEqual({ image: "nginx:1", scale: { max: 3 } });
  });

  it("surfaces a refusal with its code", async () => {
    const r = recorder(() => json(403, { error: { code: "QUOTA_EXCEEDED", message: "too many services" } }));
    await expect(r.services.deploy("api", { image: "nginx:1" })).rejects.toMatchObject({ status: 403, code: "QUOTA_EXCEEDED" });
  });
});

describe("the other calls", () => {
  it("go to the paths the service exposes", async () => {
    const r = recorder((c) => {
      if (c.url.endsWith("/services") && c.method === "GET") return json(200, { services: [service(), service({ name: "admin" })] });
      if (c.url.endsWith("/secrets")) return json(200, { secrets: ["DB_URL"] });
      if (c.url.includes("log")) return json(200, { lines: [{ timestamp: "t", message: "hi" }], cursor: null });
      if (c.method === "DELETE") return json(200, { removed: true });
      return json(200, { service: service({ status: "starting" }) });
    });
    expect((await r.services.list()).map((s) => s.name)).toEqual(["api", "admin"]);
    expect((await r.services.get("api")).name).toBe("api");
    expect((await r.services.start("api")).status).toBe("starting");
    await r.services.stop("api");
    await r.services.rotateKey("api");
    await r.services.remove("api");
    expect((await r.services.logs("api", { cursor: "c1" })).lines[0]!.message).toBe("hi");
    await r.services.buildLog("api");
    expect(await r.services.secrets()).toEqual(["DB_URL"]);
    expect(await r.services.setSecrets({ set: { A: "1" }, unset: ["B"] })).toEqual(["DB_URL"]);
    expect(r.calls.map((c) => `${c.method} ${c.url.replace("http://test.local/v1/container/shop", "")}`)).toEqual([
      "GET /services",
      "GET /services/api",
      "POST /services/api/start",
      "POST /services/api/stop",
      "POST /services/api/rotate-key",
      "DELETE /services/api",
      "GET /services/api/logs?cursor=c1",
      "GET /services/api/build-log",
      "GET /secrets",
      "PUT /secrets",
    ]);
    expect(r.calls.at(-1)!.body).toEqual({ set: { A: "1" }, unset: ["B"] });
  });

  it("encodes a name that needs it", async () => {
    const r = recorder(() => json(200, { service: service() }));
    await r.services.get("a/b");
    expect(r.calls[0]!.url).toBe("http://test.local/v1/container/shop/services/a%2Fb");
  });
});

describe("waiting for a service to run", () => {
  it("polls through building and starting, and returns when it runs", async () => {
    vi.useFakeTimers();
    const statuses = ["building", "building", "starting", "running"];
    const seen: string[] = [];
    const r = recorder(() => json(200, { service: service({ status: statuses.shift() as never }) }));
    const p = r.services.waitUntilRunning("api", { onPoll: (s) => seen.push(s.status) });
    await vi.runAllTimersAsync();
    expect((await p).status).toBe("running");
    expect(seen).toEqual(["building", "building", "starting", "running"]);
  });

  it("treats asleep as up: it has run, and the next request wakes it", async () => {
    const r = recorder(() => json(200, { service: service({ status: "asleep" }) }));
    expect((await r.services.waitUntilRunning("api")).status).toBe("asleep");
    expect(r.calls).toHaveLength(1);
  });

  it("stops waiting on a service that failed or was stopped, with its own reason", async () => {
    const failed = recorder(() => json(200, { service: service({ status: "failed", error: "the build failed — see the build log" }) }));
    await expect(failed.services.waitUntilRunning("api")).rejects.toThrow("service api is failed: the build failed — see the build log");
    const stopped = recorder(() => json(200, { service: service({ status: "stopped" }) }));
    await expect(stopped.services.waitUntilRunning("api")).rejects.toThrow("service api is stopped");
  });

  it("gives up after its timeout, saying where the service had got to", async () => {
    vi.useFakeTimers();
    const r = recorder(() => json(200, { service: service({ status: "building" }) }));
    const p = r.services.waitUntilRunning("api", { timeoutMs: 5_000 });
    const settled = p.catch((e: Error) => e.message);
    await vi.advanceTimersByTimeAsync(6_000);
    expect(await settled).toBe("service api was still building after 5000ms");
  });
});
