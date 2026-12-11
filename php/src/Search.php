<?php

declare(strict_types=1);

namespace AltEngine;

/**
 * Client for one search instance, bound to a namespace (carried in the request
 * path, default "").
 */
class Search
{
    private string $base;
    private string $ns;

    public function __construct(
        private readonly Http $http,
        public readonly string $instance,
        public readonly string $namespace = '',
    ) {
        $this->base = '/v1/search/' . Http::seg($instance);
        $this->ns = $this->base . '/ns/' . Http::nsSeg($namespace);
    }

    /** Same instance, different namespace. */
    public function withNamespace(string $namespace): self
    {
        return new self($this->http, $this->instance, $namespace);
    }

    public function index(string $name): SearchIndex
    {
        return new SearchIndex($this->http, $this->ns, $name);
    }

    /** Indexes in this client's namespace. @return array{indexes: list<array>, has_more: bool} */
    public function listIndexes(?string $q = null, ?int $limit = null): array
    {
        return $this->http->request('GET', "{$this->ns}/idx", ['q' => $q, 'limit' => $limit]);
    }

    /**
     * Distinct namespaces with live indexes — alphabetical, $q substring
     * search, $limit default 50 (max 100). Instance-wide; the default
     * namespace appears as "".
     *
     * @return array{namespaces: list<string>, has_more: bool}
     */
    public function listNamespaces(?string $q = null, ?int $limit = null): array
    {
        return $this->http->request('GET', "{$this->base}/ns", ['q' => $q, 'limit' => $limit]);
    }

    /**
     * A month's usage by index, in the units it is billed in. $period is a UTC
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

    /** Delete an index and all its documents. Requires a `full` grant. */
    public function deleteIndex(string $name): bool
    {
        $res = $this->http->request('DELETE', "{$this->ns}/idx/" . Http::seg($name));
        return $res['deleted'];
    }
}
