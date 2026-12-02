/** Wire types for the container data plane — a Docker image run as a background job. */

export type JobStatus = "running" | "done" | "failed" | "canceled";

export interface LaunchRequest {
  /** Must be on the instance's allowed-images list. An empty allowlist runs nothing. */
  image: string;
  /** `small`, `medium` or `large` — ask `sizes()` what this instance offers. */
  size?: string;
  /** Overrides the image's own entrypoint arguments. */
  cmd?: string[];
  /** Variables for the job. Names starting `AE_` are reserved. */
  env?: Record<string, string>;
  /** The job's deadline. Bounded by the instance's own ceiling, and by what one job may cost. */
  timeout_ms?: number;
}

export interface Job {
  id: string;
  status: JobStatus;
  image: string;
  size: string;
  exit_code: number | null;
  timeout_ms: number;
  error: string | null;
  started_at: number;
  ended_at: number | null;
  cost_usd: number;
}

export interface JobPage {
  jobs: Job[];
  /** The `started_at` to feed back as `before`. Null when there is nothing older. */
  cursor: number | null;
}

/** A type alias rather than an interface so it satisfies the query-string record. */
export type JobListQuery = {
  status?: JobStatus;
  limit?: number;
  /** Keyset cursor: the `cursor` from the previous page. */
  before?: number;
};

export interface JobLogLine {
  timestamp: string;
  /** The stream the line came from. */
  level?: string;
  message: string;
  /** On a service's log, which reads every copy at once: the copy that printed it. */
  instance?: string;
}

export interface JobLogPage {
  lines: JobLogLine[];
  cursor: string | number | null;
  /** Why a page is empty, when it is empty for a reason worth showing — logs that have aged
   *  out, a job that never had a machine, a log service that could not be reached. */
  note?: string;
}

export interface ContainerSizes {
  sizes: { name: string; cpus: number; memory_mb: number }[];
  /** Nothing outside this list will launch. */
  allowed_images: string[];
  max_timeout_ms: number;
  max_concurrent: number;
}

// --- services: long-lived HTTP endpoints ---------------------------------------------------------

export type ServiceStatus = "idle" | "building" | "starting" | "running" | "asleep" | "stopped" | "failed";

/** How many copies of a service there may be, and how many are kept running. */
export interface ServiceScale {
  /** Copies kept running whatever the traffic: 0 for a service that sleeps (`sleep: "idle"`),
   *  at least 1 for one that never does. */
  min: number;
  /** Copies the service may have, 1 to 10. Another copy is started when the running ones are
   *  busy, and idle ones are stopped down to `min`. */
  max: number;
}

/** What `services.deploy` sends: the whole definition, every time. */
export interface ServiceDefinition {
  /** A public image on the instance's allowed-images list. Exactly one of `image` and `build`. */
  image?: string;
  build?: {
    /** The Dockerfile's text, at most 64 KB. No build arguments, no secrets. */
    dockerfile: string;
    /** A path prefix in the instance's blob store, used as the build context so `COPY` works.
     *  Such an image is private to the service and is rebuilt only on `rebuild`. */
    context?: string;
  };
  /** Build again even though the Dockerfile is unchanged. */
  rebuild?: boolean;
  /** Overrides the image's own command. */
  cmd?: string[];
  /** The port the service listens on. Default 8080. Also given to it as `PORT`. */
  port?: number;
  /** `small` (default), `medium` or `large`. */
  size?: string;
  /** Plain variables. Not for secrets: `get` returns these. Names starting `AE_`, and `PORT`,
   *  are reserved. */
  env?: Record<string, string>;
  /** Names of the instance's secrets to give the service as environment variables. */
  secrets?: string[];
  /** A path that answers 2xx when the service is ready. */
  health?: { path: string };
  /** `idle` (default) stops it when no request is in flight and wakes it on the next; `never`
   *  keeps it up once started. */
  sleep?: "idle" | "never";
  /** Default true. False gives it no address: only a function can call it. */
  public?: boolean;
  /** Give it a token for the instance's blob store. */
  blob?: "read" | "write";
  /** Make it the service the instance's own address serves. */
  default?: boolean;
  /** Copies. Default one copy, kept running only with `sleep: "never"`. Each running copy is
   *  billed, and the instance's monthly ceiling counts `max` copies. Locally the emulator runs one
   *  container whatever `max` is. */
  scale?: Partial<ServiceScale>;
}

export interface Service {
  name: string;
  status: ServiceStatus;
  /** Why it is failed or stopped, when there is something to say. */
  error: string | null;
  /** Where it answers. Null when it has no public address. */
  url: string | null;
  default: boolean;
  public: boolean;
  /** The image reference, or `"dockerfile"` for a service built from one. */
  image: string;
  size: string;
  port: number;
  sleep: "idle" | "never";
  scale: ServiceScale;
  /** Copies it has: as they are now when one service is read, as the platform last saw them (a
   *  few minutes ago at most) in a list. */
  copies: number;
  /** Of those, how many are running. */
  copies_running: number;
  /** A new version being rolled out one copy at a time, or `null`. `failed`: it did not come up,
   *  and the previous version is still serving (`error` says why). */
  rollout: { replaced: number; total: number; failed: boolean } | null;
  cmd: string[] | null;
  env: Record<string, string>;
  /** Names only. */
  secrets: string[];
  health_path: string | null;
  blob: "read" | "write" | null;
  /** Machine time billed so far this UTC month. */
  cost_usd: number;
  /** What it would cost if every copy it may have ran all month. */
  monthly_max_usd: number;
  last_ran_at: number | null;
  created_at: number;
  updated_at: number;
}
