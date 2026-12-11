/** Wire types for the datastore data plane. Field names are wire-verbatim
 * (snake_case) — they double as the API reference. */

export type Key = string | number;

export interface DatastoreDocument<T = unknown> {
  key: string;
  data: T;
  created: number;
  updated: number;
  /** Joined documents keyed by the query's `join[].as` names. */
  joins?: Record<string, unknown>;
}

export interface PutDocument<T = unknown> {
  /** Omit to use the instance's auto-id strategy. Numeric keys are stored as
   * decimal strings (`5` ≡ `"5"`). */
  key?: Key;
  data: T;
}

export type FilterOp = "=" | "!=" | "<" | "<=" | ">" | ">=" | "in";

export interface Filter {
  /** Dot-path into the document (`a.b.c`, depth ≤ 8) or `__key__` / `__created__`
   * / `__updated__`. */
  field: string;
  op: FilterOp;
  value: unknown;
}

export interface Order {
  field: string;
  dir?: "asc" | "desc";
}

export interface Join {
  /** Name the joined document appears under in `joins`. */
  as: string;
  collection: string;
  /** Field on the queried document whose value is the joined document's key. */
  local_field: string;
}

export interface QueryRequest {
  where?: Filter[];
  order?: Order[];
  /** Default 25, max 500. */
  limit?: number;
  cursor?: string;
  keys_only?: boolean;
  join?: Join[];
}

/** Describes an index the instance auto-created to serve a query (present
 * only on the request that triggered the build). */
export interface AutoIndexInfo {
  fields: string[];
  rows_written: number;
}

export interface QueryResult<T = unknown> {
  documents?: DatastoreDocument<T>[];
  keys?: string[];
  /** Pass back to continue; `null` when exhausted. */
  cursor: string | null;
  /** Present when the instance auto-created an index to serve this query. */
  auto_indexed?: AutoIndexInfo;
}

export type MetricFn = "count" | "sum" | "avg" | "min" | "max";

export interface Metric {
  fn: MetricFn;
  /** Required for all fns except `count`. */
  field?: string;
  /** Result name; defaults to `fn` or `fn_field`. */
  as?: string;
}

export interface AggregateRequest {
  where?: Filter[];
  group?: string[];
  metrics: Metric[];
  order?: Order[];
  limit?: number;
}

export interface AggregateGroup {
  group: Record<string, unknown>;
  metrics: Record<string, number | null>;
}

export interface AggregateResult {
  groups: AggregateGroup[];
  auto_indexed?: AutoIndexInfo;
}

/** One atomic transaction operation. All ops in a transaction apply atomically
 * within a single namespace; a failed `check` aborts with a 409. */
export type TxnOp =
  | { op: "put"; collection: string; key?: Key; data: unknown }
  | { op: "delete"; collection: string; key: Key }
  | {
      op: "mutate";
      collection: string;
      key: Key;
      set?: Record<string, unknown>;
      increment?: Record<string, number>;
      remove?: string[];
      upsert?: boolean;
    }
  | { op: "check"; collection: string; key: Key; exists: boolean };

export interface TransactionResult {
  /** Per-op resulting key; `null` for delete/check ops. */
  keys: (string | null)[];
}

export interface IndexSpec {
  id: number;
  collection: string;
  /** `"field"` or `"field:asc"` / `"field:desc"`, max 8. */
  fields: string[];
  unique: boolean;
}

export interface CreateIndexRequest {
  fields: string[];
  unique?: boolean;
}

export interface NamespaceInfo {
  namespace: string;
  /** When the namespace was created (unix ms). */
  created_at: number;
}

/** What one namespace used in a month, in the units it is billed in. */
export interface NamespaceUsage {
  namespace: string;
  reads: number;
  rows_written: number;
  /** Stored size averaged over the whole month, in units of 10^9 bytes. In the current month it
   *  is what has accrued so far. */
  storage_gb_months: number;
}

export interface DatastoreUsagePage {
  period: string;
  /** When recording began, in epoch milliseconds; null when nothing was recorded. */
  recorded_from: number | null;
  usage: NamespaceUsage[];
  /** Usage tied to no listed namespace. Covers the whole instance, and is the same on every page. */
  unattributed: Omit<NamespaceUsage, "namespace">;
  has_more: boolean;
  cursor: string | null;
}

/** A namespace's current size. */
export interface NamespaceStats {
  namespace: string;
  created_at: number;
  /** Across every collection. Null on a Large capacity instance, which keeps no count; above
   *  10,000 documents it can be a few minutes old. */
  document_count: number | null;
  /** Stored size, indexes included: what stored data is billed on. */
  size_bytes: number;
}

/** One page of an instance's namespaces, newest first. */
export interface NamespacesPage {
  namespaces: NamespaceInfo[];
  has_more: boolean;
  /** Pass back as `cursor` for the next page; null on the last one. */
  cursor?: string | null;
}
