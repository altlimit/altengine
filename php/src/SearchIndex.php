<?php

declare(strict_types=1);

namespace AltEngine;

/** Operations on one search index. All payloads are wire-verbatim arrays. */
class SearchIndex
{
    private string $path;

    public function __construct(
        private readonly Http $http,
        string $nsBase,
        public readonly string $name,
    ) {
        $this->path = "{$nsBase}/idx/" . Http::seg($name);
    }

    /**
     * Upsert up to 200 documents (see the F field builders). Returns their
     * ids in order (server-assigned when a document omits 'id').
     *
     * $usage is set to what the call was billed (queries, reads, rows_written),
     * here and on get() and delete(); a search or a page of documents carries it
     * as 'usage'.
     *
     * @param list<array> $documents
     * @param-out ?array{queries: int, reads: int, rows_written: int} $usage
     * @return list<string>
     */
    public function put(array $documents, ?array &$usage = null): array
    {
        $res = $this->http->request('POST', "{$this->path}/documents", body: ['documents' => $documents]);
        $usage = $res['usage'] ?? null;
        return $res['ids'];
    }

    /**
     * Fetch one document (null when missing), or — passed a list of ids — up to
     * 200 documents in one round trip, order-preserving with null placeholders
     * for missing ids. Both forms ride the batch endpoint.
     *
     * @param string|list<string> $id
     * @param-out ?array{queries: int, reads: int, rows_written: int} $usage
     */
    public function get(string|array $id, ?array &$usage = null): ?array
    {
        $single = !is_array($id);
        $ids = $single ? [$id] : $id;
        $res = $this->http->request('POST', "{$this->path}/documents/get", body: ['ids' => $ids]);
        $usage = $res['usage'] ?? null;
        $byId = [];
        foreach ($res['documents'] as $doc) {
            $byId[$doc['id']] = $doc;
        }
        $docs = array_map(static fn ($i) => $byId[$i] ?? null, $ids);
        return $single ? $docs[0] : $docs;
    }

    /**
     * Delete up to 200 documents by id; missing ids are no-ops. Requires a
     * `full` grant. Returns the number actually deleted.
     *
     * @param list<string> $ids
     * @param-out ?array{queries: int, reads: int, rows_written: int} $usage
     */
    public function delete(array $ids, ?array &$usage = null): int
    {
        $res = $this->http->request('POST', "{$this->path}/documents/delete", body: ['ids' => $ids]);
        $usage = $res['usage'] ?? null;
        return $res['deleted'];
    }

    /**
     * Run a search request. $query is the boolean query language; $options is
     * the rest of the wire request (limit, cursor, sort, facets, snippet,
     * collapse, ids_only, ...).
     */
    public function search(string $query = '', array $options = []): array
    {
        return $this->http->request('POST', "{$this->path}/search", body: ['query' => $query, ...$options]);
    }

    /**
     * Iterate every hit across cursor pages.
     *
     * @return \Generator<int, array>
     */
    public function searchAll(string $query = '', array $options = []): \Generator
    {
        unset($options['offset'], $options['cursor']);
        $cursor = null;
        $seen = [];
        do {
            $page = $this->search($query, $cursor === null ? $options : [...$options, 'cursor' => $cursor]);
            foreach ($page['results'] as $hit) {
                yield $hit;
            }
            $next = $page['cursor'] ?? null;
            if ($next === null || $next === '' || $next === $cursor || isset($seen[$next]) || empty($page['results'])) {
                return;
            }
            $seen[$next] = true;
            $cursor = $next;
        } while (true);
    }

    /** One page of documents in id order (keyset pagination via start_id). */
    public function listDocuments(
        ?string $startId = null,
        ?bool $includeStart = null,
        ?int $limit = null,
        ?bool $idsOnly = null,
    ): array {
        return $this->http->request('GET', "{$this->path}/documents", [
            'start_id' => $startId,
            'include_start' => $includeStart,
            'limit' => $limit,
            'ids_only' => $idsOnly,
        ]);
    }

    /**
     * Iterate every document in the index (keyset pagination handled for you).
     *
     * @return \Generator<int, array>
     */
    public function listAllDocuments(?int $limit = null): \Generator
    {
        $startId = null;
        while (true) {
            $page = $this->listDocuments($startId, includeStart: $startId === null, limit: $limit);
            $docs = $page['documents'] ?? [];
            if ($docs === []) {
                return;
            }
            foreach ($docs as $doc) {
                yield $doc;
            }
            $startId = $docs[count($docs) - 1]['id'];
        }
    }

    /**
     * The index's union field schema: for every field name, the types it has
     * been indexed with.
     */
    public function schema(): array
    {
        return $this->http->request('GET', "{$this->path}/schema");
    }

    /**
     * The index's document_count and size_bytes (the stored size stored data
     * is billed on). An index that doesn't exist throws NOT_FOUND.
     */
    public function stats(): array
    {
        return $this->http->request('GET', "{$this->path}/stats");
    }
}
