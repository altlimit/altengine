/** Wire types for the search data plane (App Engine Search API parity).
 * Field names are wire-verbatim (snake_case). */

export type FieldType =
  | "text"
  | "html"
  | "atom"
  | "number"
  | "date"
  | "geo"
  | "tokenprefix"
  | "untokenprefix";

export interface GeoPoint {
  lat: number;
  lng: number;
}

export interface SearchField {
  name: string;
  type: FieldType;
  /** `string` for text/html/atom/tokenprefix/untokenprefix, `number` for number,
   * ISO string or epoch ms for date, `{lat,lng}` for geo. */
  value: unknown;
  language?: string;
}

export type FacetType = "atom" | "number";

export interface SearchFacet {
  name: string;
  type: FacetType;
  value: string | number;
}

export interface SearchDocument {
  /** Omit to have the server assign one (returned from `put`). */
  id?: string;
  /** Sort/tiebreak rank; defaults to seconds since 2011-01-01. */
  rank?: number;
  lang?: string;
  fields: SearchField[];
  facets?: SearchFacet[];
}

export interface SortSpec {
  /** A number, date or atom field name, `"rank"`, or `"_score"`. */
  expr: string;
  desc?: boolean;
  /** Sort value for documents missing the field: a number for a number or date field, a
   *  string for an atom field. */
  default?: number | string;
}

export interface FacetRefinement {
  name: string;
  /** Atom facet value… */
  value?: string;
  /** …or a number range (min inclusive, max exclusive). */
  min?: number;
  max?: number;
}

export interface SnippetRequest {
  /** Text/html fields to snippet (at most 20): one snippet per listed field that matched.
   * Omitted, each result gets one snippet, from its best-matching text/html field. */
  fields?: string[];
  /** Token count (not chars), clamped 1..64. */
  max_tokens?: number;
  pre_tag?: string;
  post_tag?: string;
  ellipsis?: string;
}

export interface CollapseRequest {
  /** Atom or number field to collapse (distinct) on. */
  field: string;
  /** Top docs kept per distinct value, clamped 1..10. Incompatible with `sort`. */
  limit?: number;
}

export interface SearchRequest {
  /** Boolean query language: bare terms, `field:value`, comparisons, AND/OR/NOT,
   * `-term`, grouping, `"phrases"`, `~stem`, `distance(loc, geopoint(lat,lng)) < n`. */
  query: string;
  /** Default 20, max 1000. */
  limit?: number;
  /** Max 1000; prefer `cursor` for deep paging. */
  offset?: number;
  cursor?: string;
  ids_only?: boolean;
  returned_fields?: string[];
  sort?: SortSpec[];
  /** Sort only the top N matches by rank (max 10000). Omitted, a field sort orders every match;
   *  `_score`, `scorer` and `collapse` use the top 1000. */
  sort_limit?: number;
  scorer?: "match" | "rescore";
  /** Auto-discover the top-N facets over matching documents. */
  facet_discover?: number;
  /** Explicit facet names to aggregate. */
  facets?: string[];
  facet_value_limit?: number;
  facet_refinements?: FacetRefinement[];
  /** Count facets over only the top N matches by rank (max 10000). Omitted, every match counts. */
  facet_depth?: number;
  /** Count accuracy cap — `total_hits` is exact up to this (default 20, max 10000). */
  total_hits_accuracy?: number;
  snippet?: SnippetRequest;
  collapse?: CollapseRequest;
}

export interface SearchHit {
  id: string;
  rank: number;
  score?: number;
  /** Absent when `ids_only`. */
  document?: SearchDocument;
  /** Field name → highlighted HTML. */
  snippet?: Record<string, string>;
}

export interface FacetValueResult {
  value: string;
  count: number;
  min?: number;
  max?: number;
}

export interface FacetResult {
  name: string;
  type: FacetType;
  values: FacetValueResult[];
}

/** What a call was billed. The emulator reports zeros. */
export interface SearchCallUsage {
  queries: number;
  reads: number;
  rows_written: number;
}

export interface SearchResponse {
  total_hits: number;
  total_hits_exact: boolean;
  returned: number;
  results: SearchHit[];
  /** Present iff more pages exist. */
  cursor?: string;
  facets?: FacetResult[];
  /** Present, and false, when the facet counts are estimates scaled up from a sample. */
  facets_exact?: false;
  /** Present, and false, when only the top matches by rank were sorted, not every match. */
  sort_exact?: false;
  /** Free-form data attached by matching query rules. */
  rule_data?: unknown[];
  usage: SearchCallUsage;
}

export interface IndexInfo {
  name: string;
  namespace: string;
  created_at: number;
}

export interface IndexesPage {
  indexes: IndexInfo[];
  has_more: boolean;
  /** Send back as `cursor` to get the next page. Null on the last one. */
  cursor?: string | null;
}

export interface ListDocumentsOptions {
  /** Keyset pagination: resume from this document id. */
  start_id?: string;
  /** Include `start_id` itself (default true). */
  include_start?: boolean;
  limit?: number;
}

/** What one index used in a month, in the units it is billed in. */
export interface IndexUsage {
  namespace: string;
  index: string;
  queries: number;
  reads: number;
  rows_written: number;
  /** Stored size averaged over the whole month, in units of 10^9 bytes. In the current month it
   *  is what has accrued so far. */
  storage_gb_months: number;
}

export interface SearchUsagePage {
  period: string;
  /** When recording began, in epoch milliseconds; null when nothing was recorded. */
  recorded_from: number | null;
  usage: IndexUsage[];
  /** Usage tied to no listed index. Covers the whole instance, and is the same on every page. */
  unattributed: Omit<IndexUsage, "namespace" | "index">;
  has_more: boolean;
  cursor: string | null;
}

/** An index's current size. */
export interface IndexStats {
  name: string;
  namespace: string;
  created_at: number;
  document_count: number;
  /** Stored size, search structures included: what stored data is billed on. */
  size_bytes: number;
}

/** The union schema of an index: for every field name, the types it has been
 * indexed with. */
export interface IndexSchema {
  name: string;
  namespace: string;
  fields: Record<string, FieldType[]>;
}
