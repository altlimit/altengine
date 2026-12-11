<?php

declare(strict_types=1);

namespace AltEngine;

/**
 * Client for one datastore instance, bound to a namespace (default "").
 * All payloads are wire-verbatim arrays.
 */
class Datastore
{
    private string $base;
    private string $ns;

    public function __construct(
        private readonly Http $http,
        public readonly string $instance,
        public readonly string $namespace = '',
    ) {
        $this->base = '/v1/datastore/' . Http::seg($instance);
        $this->ns = $this->base . '/ns/' . Http::nsSeg($namespace);
    }

    /** Same instance, different namespace. */
    public function withNamespace(string $namespace): self
    {
        return new self($this->http, $this->instance, $namespace);
    }

    /**
     * Upsert up to 500 documents (['key' => ..., 'data' => [...]]; omit 'key'
     * for auto-id). Returns their keys in order.
     *
     * @param list<array{key?: string|int, data: mixed}> $documents
     * @return list<string>
     */
    public function put(string $collection, array $documents): array
    {
        $allKeysProvided = true;
        foreach ($documents as $document) {
            if (!isset($document['key'])) {
                $allKeysProvided = false;
                break;
            }
        }
        $res = $this->http->request(
            'POST',
            "{$this->ns}/col/" . Http::seg($collection) . '/documents',
            body: ['documents' => $documents],
            retry: $allKeysProvided,
        );
        return $res['keys'];
    }

    /**
     * Fetch one document (null when missing), or — passed a list of keys — up
     * to 500 documents in one round trip, order-preserving with null
     * placeholders for missing keys (App Engine db.get semantics). Both forms
     * ride the batch endpoint — there is no single-document route on the wire.
     *
     * @param string|int|list<string|int> $key
     */
    public function get(string $collection, string|int|array $key): ?array
    {
        $single = !is_array($key);
        $keys = $single ? [$key] : $key;
        $res = $this->http->request(
            'POST',
            "{$this->ns}/col/" . Http::seg($collection) . '/documents/get',
            body: ['keys' => $keys],
        );
        $byKey = [];
        foreach ($res['documents'] as $doc) {
            $byKey[$doc['key']] = $doc;
        }
        $docs = array_map(static fn ($k) => $byKey[(string) $k] ?? null, $keys);
        return $single ? $docs[0] : $docs;
    }

    /**
     * Delete up to 500 documents by key; missing keys are no-ops. Returns the
     * number actually deleted.
     *
     * @param list<string|int> $keys
     */
    public function delete(string $collection, array $keys): int
    {
        $res = $this->http->request(
            'POST',
            "{$this->ns}/col/" . Http::seg($collection) . '/documents/delete',
            body: ['keys' => $keys],
        );
        return $res['deleted'];
    }

    /**
     * Run one page of an index-served query. $request is the wire request:
     * where, order, limit (default 25, max 500), cursor, keys_only, join.
     */
    public function query(string $collection, array $request = []): array
    {
        return $this->http->request(
            'POST',
            "{$this->ns}/col/" . Http::seg($collection) . '/query',
            body: (object) $request,
        );
    }

    /**
     * Iterate every matching document across pages (cursor handled for you).
     *
     * @return \Generator<int, array>
     */
    public function queryAll(string $collection, array $request = []): \Generator
    {
        unset($request['cursor']);
        $cursor = null;
        do {
            $page = $this->query($collection, $cursor === null ? $request : [...$request, 'cursor' => $cursor]);
            foreach ($page['documents'] ?? [] as $doc) {
                yield $doc;
            }
            $cursor = $page['cursor'] ?? null;
        } while ($cursor);
    }

    /**
     * Grouped metrics over an index-served filter: metrics (count/sum/avg/
     * min/max), group, where, order, limit.
     */
    public function aggregate(string $collection, array $request): array
    {
        return $this->http->request(
            'POST',
            "{$this->ns}/col/" . Http::seg($collection) . '/aggregate',
            body: (object) $request,
        );
    }

    /**
     * Apply up to 500 operations (op: put/delete/mutate/check) atomically
     * within this namespace. NOT retried automatically (increments would
     * double-apply); a failed check throws a 409 AltEngineError. Returns the
     * per-op resulting key, null for delete/check ops.
     *
     * @param list<array> $operations
     * @return list<?string>
     */
    public function transaction(array $operations): array
    {
        $res = $this->http->request(
            'POST',
            "{$this->ns}/transaction",
            body: ['operations' => $operations],
            retry: false,
        );
        return $res['keys'];
    }

    // --- indexes ---

    /** @return list<array> */
    public function listIndexes(string $collection): array
    {
        return $this->http->request(
            'GET',
            "{$this->ns}/col/" . Http::seg($collection) . '/indexes',
        )['indexes'];
    }

    /**
     * Create a secondary index (idempotent). Field entries are "field" or
     * "field:asc" / "field:desc", max 8.
     *
     * @param list<string> $fields
     */
    public function createIndex(string $collection, array $fields, bool $unique = false): array
    {
        $res = $this->http->request(
            'POST',
            "{$this->ns}/col/" . Http::seg($collection) . '/indexes',
            body: ['fields' => $fields, 'unique' => $unique],
        );
        return $res['index'];
    }

    public function deleteIndex(string $collection, int $indexId): bool
    {
        $res = $this->http->request(
            'DELETE',
            "{$this->ns}/col/" . Http::seg($collection) . "/indexes/{$indexId}",
        );
        return $res['deleted'];
    }

    /**
     * This namespace's document_count and size_bytes (the stored size stored
     * data is billed on). document_count is null on a Large capacity instance.
     * A namespace that doesn't exist throws NOT_FOUND.
     */
    public function stats(): array
    {
        return $this->http->request('GET', "{$this->ns}/stats");
    }

    // --- namespaces (instance-wide, not bound to this client's namespace) ---

    /**
     * A page of namespaces, newest first. Pass `cursor` back for the next page.
     *
     * @return array{namespaces: list<array{namespace: string, created_at: int}>, has_more: bool, cursor: ?string}
     */
    public function listNamespaces(?string $q = null, ?int $limit = null, ?string $cursor = null): array
    {
        return $this->http->request('GET', "{$this->base}/ns", ['q' => $q, 'limit' => $limit, 'cursor' => $cursor]);
    }

    /**
     * A month's usage by namespace, in the units it is billed in. $period is a UTC
     * month (YYYY-MM), the current one by default. Instance-wide unless $namespace
     * is given ("" is the default one). Pass `cursor` back while `has_more`
     * before adding anything up.
     *
     * @return array{period: string, recorded_from: ?int, usage: list<array>, unattributed: array, has_more: bool, cursor: ?string}
     */
    public function usage(?string $period = null, ?string $namespace = null, ?int $limit = null, ?string $cursor = null): array
    {
        return $this->http->request('GET', "{$this->base}/usage", [
            'period' => $period,
            'namespace' => $namespace === '' ? '_default' : $namespace,
            'limit' => $limit,
            'cursor' => $cursor,
        ]);
    }

    /** Delete a namespace and everything in it. Requires a `full` grant. */
    public function deleteNamespace(string $namespace): bool
    {
        return $this->http->request('DELETE', "{$this->base}/ns/" . Http::nsSeg($namespace))['deleted'];
    }
}
