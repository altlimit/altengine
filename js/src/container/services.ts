import { Http, seg } from "../http.js";
import { sleep } from "../poll.js";
import type { JobLogPage, Service, ServiceDefinition } from "./types.js";

const POLL_START_MS = 2_000;
const POLL_MAX_MS = 10_000;

/** Statuses a service is passing through on its way up. */
const COMING_UP = new Set<string>(["idle", "building", "starting"]);

/**
 * The long-lived services of one container instance: an HTTP endpoint in any language, at its
 * own address.
 *
 * DEPLOYING BUILDS AND STARTS NOTHING. `deploy` records a definition; the service is `idle`, and
 * free, until its first request — or until `start`. Reach it at `service.url`, or from a function
 * with `env.container.request`.
 *
 * ORGANIZATION API KEY ONLY, as for jobs.
 */
export class ContainerServices {
  private readonly http: Http;
  private readonly base: string;

  constructor(http: Http, instance: string) {
    this.http = http;
    this.base = `/v1/container/${seg(instance)}`;
  }

  /**
   * Create or replace a service by name. Declarative: send the whole definition. The same
   * definition again changes nothing, and a changed one restarts the service.
   *
   * Give exactly one of `image` (a public image the instance allows) and `build` (a Dockerfile's
   * text). A build must be stateless: an image may be deleted and rebuilt from the same text at
   * any time, and nothing written inside a running container survives.
   */
  async deploy(name: string, definition: ServiceDefinition): Promise<{ service: Service; created: boolean }> {
    return this.http.request("PUT", `${this.base}/services/${seg(name)}`, { body: definition });
  }

  /** Every service in the instance. An instance holds at most ten, so this is the whole list. */
  async list(): Promise<Service[]> {
    const { services } = await this.http.request<{ services: Service[] }>("GET", `${this.base}/services`);
    return services;
  }

  /** One service: its status, its address, what it has cost this month. */
  async get(name: string): Promise<Service> {
    const { service } = await this.http.request<{ service: Service }>("GET", `${this.base}/services/${seg(name)}`);
    return service;
  }

  /**
   * Build (if needed) and start a service now, rather than on its first request — and turn a
   * stopped or failed one back on. Returns at once; a build takes minutes. See `waitUntilRunning`.
   */
  async start(name: string): Promise<Service> {
    const { service } = await this.http.request<{ service: Service }>("POST", `${this.base}/services/${seg(name)}/start`);
    return service;
  }

  /** Stop a service: its machine is destroyed and billing stops. Its definition and address stay. */
  async stop(name: string): Promise<Service> {
    const { service } = await this.http.request<{ service: Service }>("POST", `${this.base}/services/${seg(name)}/stop`);
    return service;
  }

  /** Remove a service and everything made for it. Billing ends. */
  async remove(name: string): Promise<void> {
    await this.http.request("DELETE", `${this.base}/services/${seg(name)}`);
  }

  /** Rotate the service's origin key (`AE_ORIGIN_AUTH`) and blob token. It restarts with new ones. */
  async rotateKey(name: string): Promise<Service> {
    const { service } = await this.http.request<{ service: Service }>("POST", `${this.base}/services/${seg(name)}/rotate-key`);
    return service;
  }

  /** What the service's machine printed, oldest first. Best effort, like a job's logs. */
  async logs(name: string, query: { cursor?: string } = {}): Promise<JobLogPage> {
    return this.http.request("GET", `${this.base}/services/${seg(name)}/logs`, { query });
  }

  /** What the build of the service's image printed: where to look when it failed to build. */
  async buildLog(name: string, query: { cursor?: string } = {}): Promise<JobLogPage> {
    return this.http.request("GET", `${this.base}/services/${seg(name)}/build-log`, { query });
  }

  /** The names of the instance's secrets. There is no call that returns a value. */
  async secrets(): Promise<string[]> {
    const { secrets } = await this.http.request<{ secrets: string[] }>("GET", `${this.base}/secrets`);
    return secrets;
  }

  /**
   * Set and delete secrets on the instance. A service receives the ones its definition names, as
   * environment variables, and restarts when one of them changes. Returns the names that now exist.
   */
  async setSecrets(change: { set?: Record<string, string>; unset?: string[] }): Promise<string[]> {
    const { secrets } = await this.http.request<{ secrets: string[] }>("PUT", `${this.base}/secrets`, { body: change });
    return secrets;
  }

  /**
   * Poll until a service is running (or asleep, which is a service that has run and will wake).
   *
   * Throws when it fails or is stopped, with the service's own `error`. `timeoutMs` bounds the
   * WAIT, not the service: giving up here leaves it building or starting.
   */
  async waitUntilRunning(name: string, opts: { timeoutMs?: number; signal?: AbortSignal; onPoll?: (service: Service) => void } = {}): Promise<Service> {
    const deadline = opts.timeoutMs ? Date.now() + opts.timeoutMs : 0;
    let delay = POLL_START_MS;
    for (;;) {
      const service = await this.get(name);
      opts.onPoll?.(service);
      if (service.status === "running" || service.status === "asleep") return service;
      if (!COMING_UP.has(service.status)) {
        throw new Error(`service ${name} is ${service.status}${service.error ? `: ${service.error}` : ""}`);
      }
      if (deadline && Date.now() >= deadline) {
        throw new Error(`service ${name} was still ${service.status} after ${opts.timeoutMs}ms`);
      }
      let ms = delay;
      if (deadline) ms = Math.min(ms, Math.max(0, deadline - Date.now()));
      await sleep(ms, opts.signal);
      delay = Math.min(delay * 2, POLL_MAX_MS);
    }
  }
}
