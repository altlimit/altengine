// Package search emulates the altengine search data plane — an App Engine Search API
// feature-parity service. It uses one SQLite database per instance+namespace with
// per-index table prefixes (FTS5 for text plus a typed EAV table for range/sort/facet
// values) so the boolean query language, facets, sorting and pagination behave the
// same as the hosted service.
package search

import (
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/altlimit/altengine/cli/internal/common"
	_ "modernc.org/sqlite"
)

const (
	maxDocsPerBatch = 200
	maxIDsPerDelete = 200
	maxAtomBytes    = 500
	maxDocBytes     = 1 << 20 // one document's JSON (App Engine parity: 1 MB)
	// rank default epoch: seconds since 2011-01-01Z.
	rankEpoch = 1293840000
)

var (
	fieldNameRe = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_]*$`)
	docIDRe     = regexp.MustCompile(`^[\x20-\x7e]{1,500}$`)
	indexNameRe = regexp.MustCompile(`^[\x20-\x7e]{1,100}$`)
	reservedRe  = regexp.MustCompile(`^__.*__$`)
)

// Manager owns the per-(instance,namespace) SQLite databases.
type Manager struct {
	mu     sync.Mutex
	dbs    map[string]*sql.DB
	seen   map[string]map[string]bool // instanceID -> namespaces opened
	dir    string
	memory bool
}

func NewManager(dir string) *Manager {
	return &Manager{dbs: map[string]*sql.DB{}, seen: map[string]map[string]bool{}, dir: dir, memory: dir == ""}
}

// Namespaces lists namespaces known for an instance (opened this session, plus, in
// file mode, any *.db already on disk). Mirrors the hosted service's
// GET /v1/search/{instance}/namespaces (registry of namespaces with live indexes).
func (m *Manager) Namespaces(instanceID string) []string {
	m.mu.Lock()
	set := map[string]bool{}
	for ns := range m.seen[instanceID] {
		set[ns] = true
	}
	m.mu.Unlock()
	if !m.memory {
		instDir := filepath.Join(m.dir, "search", sanitize(instanceID))
		if entries, err := os.ReadDir(instDir); err == nil {
			for _, e := range entries {
				stem, isDB := strings.CutSuffix(e.Name(), ".db")
				if !isDB {
					continue
				}
				if stem == common.NamespaceDefaultSegment {
					set[""] = true
				} else if ns, ok := common.NamespaceFromFileName(stem); ok && common.ValidateNamespace(ns) == nil {
					set[ns] = true
				}
			}
		}
	}
	// Only namespaces that hold an index, as hosted lists them: reading a namespace opens its
	// database, so an empty file stands for no more than a lookup that found nothing.
	out := make([]string, 0, len(set))
	for ns := range set {
		db, err := m.handle(instanceID, ns)
		if err != nil {
			continue
		}
		var has bool
		if db.QueryRow(`SELECT EXISTS(SELECT 1 FROM _indexes)`).Scan(&has) == nil && has {
			out = append(out, ns)
		}
	}
	sort.Strings(out)
	return out
}

// DropInstance closes and removes every namespace database an instance owns (used when the
// instance is deleted). Best effort per namespace: one file that will not go must not leave the
// rest behind.
func (m *Manager) DropInstance(instanceID string) {
	m.mu.Lock()
	prefix := instanceID + "\x00"
	for key, db := range m.dbs {
		if strings.HasPrefix(key, prefix) {
			_ = db.Close() // in memory mode this destroys the shared-cache database
			delete(m.dbs, key)
		}
	}
	delete(m.seen, instanceID)
	m.mu.Unlock()
	if !m.memory {
		_ = os.RemoveAll(filepath.Join(m.dir, "search", sanitize(instanceID)))
	}
}

var sanitizeRe = regexp.MustCompile(`[^A-Za-z0-9_.-]`)

func sanitize(s string) string { return sanitizeRe.ReplaceAllString(s, "_") }

// nsFileName is the stem of a namespace's database file. The default namespace is stored as
// "_default", which no valid namespace can be.
func nsFileName(ns string) string {
	if ns == "" {
		return common.NamespaceDefaultSegment
	}
	return common.NamespaceFileName(ns)
}

// handle opens a namespace's database. The namespace is validated here, where it becomes a file
// name, so no caller — data plane, console or MCP — can open one the hosted service refuses.
func (m *Manager) handle(instanceID, namespace string) (*sql.DB, error) {
	if err := common.ValidateNamespace(namespace); err != nil {
		return nil, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	key := instanceID + "\x00" + namespace
	if m.seen[instanceID] == nil {
		m.seen[instanceID] = map[string]bool{}
	}
	m.seen[instanceID][namespace] = true
	if db, ok := m.dbs[key]; ok {
		return db, nil
	}
	var dsn string
	if m.memory {
		dsn = "file:s_" + hex.EncodeToString([]byte(key)) + "?mode=memory&cache=shared"
	} else {
		instDir := filepath.Join(m.dir, "search", sanitize(instanceID))
		if err := os.MkdirAll(instDir, common.DataDirPerm); err != nil {
			return nil, err
		}
		dsn = "file:" + common.NamespaceFile(instDir, namespace, nsFileName(namespace))
	}
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	if _, err := db.Exec(`CREATE TABLE IF NOT EXISTS _indexes (
		id INTEGER PRIMARY KEY AUTOINCREMENT, name TEXT UNIQUE NOT NULL, created INTEGER NOT NULL)`); err != nil {
		return nil, err
	}
	m.dbs[key] = db
	return db, nil
}

func nowMS() int64 { return time.Now().UnixMilli() }

// Index is a handle to one search index.
type Index struct {
	db       *sql.DB
	id       int64
	name     string
	prefix   string
	stemming bool
	// Instance-level query-time config (see routes.go resolve): the synonym dictionary
	// (incl. computed numerals) applied during term compilation.
	syn     *SynonymConfig
	synDict map[string][]string
}

// Store scopes index operations to one (instance, namespace).
type Store struct {
	db        *sql.DB
	namespace string
	stemming  bool
	// Instance-level query-time config, set by the route layer after Open (same package).
	syn     *SynonymConfig
	synDict map[string][]string
	rules   []SearchRule
}

func (m *Manager) Open(instanceID, namespace string, stemming bool) (*Store, error) {
	db, err := m.handle(instanceID, namespace)
	if err != nil {
		return nil, err
	}
	return &Store{db: db, namespace: namespace, stemming: stemming}, nil
}

// ApplyConfig threads the instance's query-time config (the synonym dictionary incl.
// computed numerals, and the query rules) into this store. This is the SINGLE entry
// point — the data plane (routes.go) and the admin browser (admin/browsers.go) both call
// it, so neither path can drift into silently ignoring instance config. Tolerant parse:
// malformed config degrades to none.
func (s *Store) ApplyConfig(cfg map[string]any) {
	if cfg == nil {
		return
	}
	s.syn = parseSynonyms(cfg["synonyms"])
	s.synDict = buildSynDict(s.syn)
	s.rules = parseRules(cfg["rules"])
}

func validateIndexName(name string) error {
	if !indexNameRe.MatchString(name) || strings.HasPrefix(name, "!") || reservedRe.MatchString(name) {
		return common.BadRequest("invalid index name")
	}
	return nil
}

// ensureIndex creates the index (lazily) and returns a handle.
func (s *Store) ensureIndex(name string) (*Index, error) {
	if err := validateIndexName(name); err != nil {
		return nil, err
	}
	var id int64
	err := s.db.QueryRow(`SELECT id FROM _indexes WHERE name=?`, name).Scan(&id)
	if err == sql.ErrNoRows {
		res, err := s.db.Exec(`INSERT INTO _indexes(name, created) VALUES(?,?)`, name, nowMS())
		if err != nil {
			return nil, err
		}
		id, _ = res.LastInsertId()
		if err := s.createTables(id); err != nil {
			return nil, err
		}
	} else if err != nil {
		return nil, err
	}
	return &Index{db: s.db, id: id, name: name, prefix: fmt.Sprintf("ix%d", id), stemming: s.stemming, syn: s.syn, synDict: s.synDict}, nil
}

// getIndex returns an existing index handle or nil (no creation).
func (s *Store) getIndex(name string) (*Index, error) {
	var id int64
	err := s.db.QueryRow(`SELECT id FROM _indexes WHERE name=?`, name).Scan(&id)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &Index{db: s.db, id: id, name: name, prefix: fmt.Sprintf("ix%d", id), stemming: s.stemming, syn: s.syn, synDict: s.synDict}, nil
}

func (s *Store) createTables(id int64) error {
	p := fmt.Sprintf("ix%d", id)
	stmts := []string{
		fmt.Sprintf(`CREATE TABLE %s_docs (doc_id TEXT PRIMARY KEY, rank INTEGER NOT NULL, lang TEXT, body TEXT NOT NULL)`, p),
		fmt.Sprintf(`CREATE INDEX %s_docs_rank ON %s_docs(rank DESC, doc_id)`, p, p),
		fmt.Sprintf(`CREATE TABLE %s_fields (doc_id TEXT, name TEXT, type TEXT, text_lc TEXT, num_val REAL, lat REAL, lng REAL)`, p),
		fmt.Sprintf(`CREATE INDEX %s_fields_dn ON %s_fields(name, type)`, p, p),
		fmt.Sprintf(`CREATE INDEX %s_fields_doc ON %s_fields(doc_id)`, p, p),
		fmt.Sprintf(`CREATE VIRTUAL TABLE %s_fts USING fts5(content, doc_id UNINDEXED, name UNINDEXED, tokenize='unicode61')`, p),
		fmt.Sprintf(`CREATE TABLE %s_facets (doc_id TEXT, name TEXT, kind INTEGER, text_val TEXT, num_val REAL)`, p),
		fmt.Sprintf(`CREATE INDEX %s_facets_n ON %s_facets(name)`, p, p),
		fmt.Sprintf(`CREATE TABLE %s_schema (name TEXT, type TEXT, PRIMARY KEY(name, type))`, p),
	}
	if s.stemming {
		stmts = append(stmts, fmt.Sprintf(`CREATE VIRTUAL TABLE %s_fts_stem USING fts5(content, doc_id UNINDEXED, name UNINDEXED, tokenize='porter unicode61')`, p))
	}
	for _, st := range stmts {
		if _, err := s.db.Exec(st); err != nil {
			return err
		}
	}
	return nil
}

// ListIndexes returns index registry rows matching q (name substring), newest first.
//
// `cursor` is the position handed back by the previous page. The keyset predicate and the
// (created DESC, name) order match the hosted API, so a client that follows cursors here
// follows them there: every index is reachable, and none comes back twice while others are
// being created and dropped underneath the pager.
func (s *Store) ListIndexes(q string, limit int, cursor string) ([]map[string]any, bool, string, error) {
	if limit <= 0 || limit > 100 {
		limit = 20
	}
	where := "name LIKE ?"
	args := []any{"%" + q + "%"}
	if created, name, ok := common.DecodeListCursor(cursor); ok {
		where += " AND (created < ? OR (created = ? AND name > ?))"
		args = append(args, created, created, name)
	}
	args = append(args, limit+1)
	rows, err := s.db.Query(`SELECT name, created FROM _indexes WHERE `+where+` ORDER BY created DESC, name LIMIT ?`, args...)
	if err != nil {
		return nil, false, "", err
	}
	defer rows.Close()
	var out []map[string]any
	var names []string
	var createds []int64
	for rows.Next() {
		var name string
		var created int64
		if err := rows.Scan(&name, &created); err != nil {
			return nil, false, "", err
		}
		out = append(out, map[string]any{"name": name, "namespace": s.namespace, "created_at": created})
		names = append(names, name)
		createds = append(createds, created)
	}
	hasMore := len(out) > limit
	next := ""
	if hasMore {
		out = out[:limit]
		next = common.EncodeListCursor(createds[limit-1], names[limit-1])
	}
	if out == nil {
		out = []map[string]any{}
	}
	return out, hasMore, next, nil
}

// DropIndex removes an index and its tables. Returns whether it existed.
func (s *Store) DropIndex(name string) (bool, error) {
	ix, err := s.getIndex(name)
	if err != nil || ix == nil {
		return false, err
	}
	p := ix.prefix
	for _, t := range []string{"_docs", "_fields", "_fts", "_facets", "_schema", "_fts_stem"} {
		s.db.Exec(fmt.Sprintf(`DROP TABLE IF EXISTS %s%s`, p, t))
	}
	s.db.Exec(`DELETE FROM _indexes WHERE id=?`, ix.id)
	return true, nil
}

// IndexStats is one index's document count and stored size — the hosted response's shape.
type IndexStats struct {
	Name          string `json:"name"`
	Namespace     string `json:"namespace"`
	CreatedAt     int64  `json:"created_at"`
	DocumentCount int64  `json:"document_count"`
	SizeBytes     int64  `json:"size_bytes"`
}

// Stats reports an index's documents and the bytes its tables take. The emulator keeps every
// index of a namespace in one database, so the size is summed over this index's own pages. It
// follows the data the way the hosted figure does, but is not the same number of bytes.
func (s *Store) Stats(name string) (*IndexStats, error) {
	if err := validateIndexName(name); err != nil {
		return nil, err
	}
	ix, err := s.getIndex(name)
	if err != nil {
		return nil, err
	}
	if ix == nil {
		return nil, common.NotFound("index not found")
	}
	out := &IndexStats{Name: name, Namespace: s.namespace}
	if err := s.db.QueryRow(`SELECT created FROM _indexes WHERE id=?`, ix.id).Scan(&out.CreatedAt); err != nil {
		return nil, err
	}
	if err := s.db.QueryRow(fmt.Sprintf(`SELECT COUNT(*) FROM %s_docs`, ix.prefix)).Scan(&out.DocumentCount); err != nil {
		return nil, err
	}
	// The escaped underscore keeps ix1 from matching ix10's tables.
	own := ix.prefix + `\_%`
	err = s.db.QueryRow(`SELECT COALESCE(SUM(pgsize), 0) FROM dbstat WHERE name LIKE ? ESCAPE '\' OR name LIKE ? ESCAPE '\'`,
		own, `sqlite\_autoindex\_`+own).Scan(&out.SizeBytes)
	if err != nil {
		return nil, err
	}
	return out, nil
}

// Schema returns the union field schema (name -> list of types).
func (s *Store) Schema(name string) (map[string][]string, error) {
	ix, err := s.getIndex(name)
	if err != nil {
		return nil, err
	}
	if ix == nil {
		return nil, common.NotFound("index not found")
	}
	rows, err := s.db.Query(fmt.Sprintf(`SELECT name, type FROM %s_schema ORDER BY name`, ix.prefix))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string][]string{}
	for rows.Next() {
		var n, t string
		if err := rows.Scan(&n, &t); err != nil {
			return nil, err
		}
		out[n] = append(out[n], t)
	}
	return out, nil
}

// schemaTypes loads the field->types map for query planning.
func (ix *Index) schemaTypes() (map[string]map[string]bool, error) {
	rows, err := ix.db.Query(fmt.Sprintf(`SELECT name, type FROM %s_schema`, ix.prefix))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]map[string]bool{}
	for rows.Next() {
		var n, t string
		if err := rows.Scan(&n, &t); err != nil {
			return nil, err
		}
		if out[n] == nil {
			out[n] = map[string]bool{}
		}
		out[n][t] = true
	}
	return out, nil
}

var _ = json.Marshal
var _ = strconv.Itoa
