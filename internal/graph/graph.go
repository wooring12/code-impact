package graph

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"regexp"
	"strconv"
	"strings"

	_ "modernc.org/sqlite"
)

const SchemaSQL = `
CREATE TABLE IF NOT EXISTS nodes(
  id INTEGER PRIMARY KEY,
  kind TEXT NOT NULL,
  name TEXT NOT NULL,
  qname TEXT NOT NULL UNIQUE,
  repo TEXT, path TEXT, start_line INTEGER, end_line INTEGER,
  signature TEXT, doc TEXT, body TEXT,
  parent_id INTEGER REFERENCES nodes(id),
  extra TEXT
);
CREATE INDEX IF NOT EXISTS ix_nodes_name ON nodes(name);
CREATE INDEX IF NOT EXISTS ix_nodes_path ON nodes(repo, path);
CREATE INDEX IF NOT EXISTS ix_nodes_kind ON nodes(kind);
CREATE TABLE IF NOT EXISTS edges(
  src INTEGER NOT NULL REFERENCES nodes(id),
  dst INTEGER NOT NULL REFERENCES nodes(id),
  kind TEXT NOT NULL,
  evidence TEXT,
  PRIMARY KEY(src, dst, kind)
) WITHOUT ROWID;
CREATE INDEX IF NOT EXISTS ix_edges_dst ON edges(dst, kind);
CREATE TABLE IF NOT EXISTS cochange(
  repo TEXT NOT NULL, a TEXT NOT NULL, b TEXT NOT NULL, n INTEGER NOT NULL,
  PRIMARY KEY(repo, a, b)
) WITHOUT ROWID;
CREATE TABLE IF NOT EXISTS file_stats(
  repo TEXT NOT NULL, path TEXT NOT NULL, commits INTEGER NOT NULL,
  PRIMARY KEY(repo, path)
) WITHOUT ROWID;
CREATE TABLE IF NOT EXISTS tests(
  repo TEXT NOT NULL, path TEXT NOT NULL, symbol TEXT NOT NULL,
  PRIMARY KEY(repo, path, symbol)
) WITHOUT ROWID;
CREATE INDEX IF NOT EXISTS ix_tests_symbol ON tests(symbol);
CREATE TABLE IF NOT EXISTS meta(k TEXT PRIMARY KEY, v TEXT);
`

var lookupMethodPattern = regexp.MustCompile(`^([\w$.]+?)[#.](\w+)(\(.*\))?$`)

// Node mirrors a row in the graph SQLite nodes table.
type Node struct {
	ID        int64          `json:"id"`
	Kind      string         `json:"kind"`
	Name      string         `json:"name"`
	QName     string         `json:"qname"`
	Repo      string         `json:"repo"`
	Path      string         `json:"path"`
	StartLine int            `json:"start_line"`
	EndLine   int            `json:"end_line"`
	Signature string         `json:"signature"`
	Doc       string         `json:"doc"`
	Body      string         `json:"body"`
	ParentID  int64          `json:"parent_id"`
	HasParent bool           `json:"-"`
	Extra     map[string]any `json:"extra,omitempty"`
}

// Edge represents a directed relationship between two graph nodes.
type Edge struct {
	Other    int64
	Kind     string
	Evidence string
}

// NodeInput provides optional attributes when inserting a node.
type NodeInput struct {
	Repo      string
	Path      string
	StartLine int
	EndLine   int
	Signature string
	Doc       string
	Body      string
	ParentID  int64
	Extra     map[string]any
}

// Graph wraps the SQLite code graph store.
type Graph struct {
	DB       *sql.DB
	readonly bool
	ids      map[string]int64
	tx       *sql.Tx
}

// Open opens a code graph database at path (or ":memory:").
func Open(path string, readonly bool) (*Graph, error) {
	dsn := path
	if readonly && path != ":memory:" {
		dsn = fmt.Sprintf("file:%s?mode=ro&_pragma=busy_timeout(5000)", path)
	} else if path != ":memory:" {
		dsn = fmt.Sprintf("%s?_pragma=busy_timeout(5000)", path)
	}
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}
	if readonly {
		db.SetMaxOpenConns(4)
	} else {
		db.SetMaxOpenConns(1)
		if _, err := db.Exec(SchemaSQL); err != nil {
			_ = db.Close()
			return nil, err
		}
	}
	return &Graph{
		DB:       db,
		readonly: readonly,
		ids:      make(map[string]int64),
	}, nil
}

// Close closes the underlying database handle.
func (g *Graph) Close() error {
	if g.tx != nil {
		_ = g.tx.Rollback()
		g.tx = nil
	}
	if g.DB != nil {
		return g.DB.Close()
	}
	return nil
}

func (g *Graph) exec(query string, args ...any) (sql.Result, error) {
	if g.tx != nil {
		return g.tx.Exec(query, args...)
	}
	return g.DB.Exec(query, args...)
}

func (g *Graph) query(query string, args ...any) (*sql.Rows, error) {
	if g.tx != nil {
		return g.tx.Query(query, args...)
	}
	return g.DB.Query(query, args...)
}

func (g *Graph) queryRow(query string, args ...any) *sql.Row {
	if g.tx != nil {
		return g.tx.QueryRow(query, args...)
	}
	return g.DB.QueryRow(query, args...)
}

// Exec executes a statement on the active transaction if open, otherwise on DB.
func (g *Graph) Exec(query string, args ...any) (sql.Result, error) {
	return g.exec(query, args...)
}

// Query executes a query on the active transaction if open, otherwise on DB.
func (g *Graph) Query(query string, args ...any) (*sql.Rows, error) {
	return g.query(query, args...)
}

// QueryRow executes a single-row query on the active transaction if open, otherwise on DB.
func (g *Graph) QueryRow(query string, args ...any) *sql.Row {
	return g.queryRow(query, args...)
}

// Begin starts a write transaction if one is not already active.
func (g *Graph) Begin() error {
	if g.readonly || g.tx != nil {
		return nil
	}
	tx, err := g.DB.Begin()
	if err != nil {
		return err
	}
	g.tx = tx
	return nil
}

// Commit commits any active transaction.
func (g *Graph) Commit() error {
	if g.tx == nil {
		return nil
	}
	err := g.tx.Commit()
	g.tx = nil
	return err
}

// AddNode inserts a node idempotently by qname and returns its integer ID.
func (g *Graph) AddNode(kind, name, qname string, in NodeInput) (int64, error) {
	if id, ok := g.ids[qname]; ok {
		return id, nil
	}
	if err := g.Begin(); err != nil {
		return 0, err
	}

	var extraStr sql.NullString
	if in.Extra != nil {
		b, err := json.Marshal(in.Extra)
		if err != nil {
			return 0, err
		}
		extraStr = sql.NullString{String: string(b), Valid: true}
	}
	var parent sql.NullInt64
	if in.ParentID > 0 {
		parent = sql.NullInt64{Int64: in.ParentID, Valid: true}
	}

	res, err := g.exec(
		`INSERT OR IGNORE INTO nodes(kind,name,qname,repo,path,start_line,end_line,signature,doc,body,parent_id,extra)
		 VALUES(?,?,?,?,?,?,?,?,?,?,?,?)`,
		kind, name, qname,
		nullStr(in.Repo), nullStr(in.Path), nullInt(in.StartLine), nullInt(in.EndLine),
		nullStr(in.Signature), nullStr(in.Doc), nullStr(in.Body), parent, extraStr,
	)
	if err != nil {
		return 0, err
	}
	rows, _ := res.RowsAffected()
	var nid int64
	if rows > 0 {
		nid, err = res.LastInsertId()
		if err != nil {
			return 0, err
		}
	} else {
		if err := g.queryRow("SELECT id FROM nodes WHERE qname=?", qname).Scan(&nid); err != nil {
			return 0, err
		}
	}
	g.ids[qname] = nid
	return nid, nil
}

// UpdateParent sets parent_id for an existing node.
func (g *Graph) UpdateParent(nid, parentID int64) error {
	if err := g.Begin(); err != nil {
		return err
	}
	_, err := g.exec("UPDATE nodes SET parent_id=? WHERE id=?", parentID, nid)
	return err
}

// AddEdge inserts a directed edge ignoring duplicates and self-loops.
func (g *Graph) AddEdge(src, dst int64, kind, evidence string) error {
	if src == 0 || dst == 0 || src == dst {
		return nil
	}
	if err := g.Begin(); err != nil {
		return err
	}
	_, err := g.exec("INSERT OR IGNORE INTO edges(src,dst,kind,evidence) VALUES(?,?,?,?)",
		src, dst, kind, nullStr(evidence))
	return err
}

// SetMeta writes a JSON-encoded value into the meta table.
func (g *Graph) SetMeta(k string, v any) error {
	if err := g.Begin(); err != nil {
		return err
	}
	raw, err := json.Marshal(v)
	if err != nil {
		return err
	}
	_, err = g.exec("INSERT OR REPLACE INTO meta(k,v) VALUES(?,?)", k, string(raw))
	return err
}

// ExecRaw executes a write SQL statement within the active transaction.
func (g *Graph) ExecRaw(sqlStr string, args ...any) error {
	if err := g.Begin(); err != nil {
		return err
	}
	_, err := g.exec(sqlStr, args...)
	return err
}

// Meta loads all JSON values from the meta table.
func (g *Graph) Meta() (map[string]any, error) {
	rows, err := g.query("SELECT k, v FROM meta")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make(map[string]any)
	for rows.Next() {
		var k, v string
		if err := rows.Scan(&k, &v); err != nil {
			return nil, err
		}
		var val any
		if err := json.Unmarshal([]byte(v), &val); err == nil {
			out[k] = val
		}
	}
	return out, rows.Err()
}

// NodeByID fetches a single node by ID.
func (g *Graph) NodeByID(id int64) (*Node, error) {
	row := g.queryRow("SELECT id,kind,name,qname,repo,path,start_line,end_line,signature,doc,body,parent_id,extra FROM nodes WHERE id=?", id)
	n, err := scanNode(row)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &n, nil
}

// Nodes fetches a batch of nodes keyed by ID.
func (g *Graph) Nodes(ids []int64) (map[int64]Node, error) {
	out := make(map[int64]Node, len(ids))
	for i := 0; i < len(ids); i += 500 {
		end := min(i+500, len(ids))
		chunk := ids[i:end]
		args := make([]any, len(chunk))
		phs := make([]string, len(chunk))
		for idx, id := range chunk {
			args[idx] = id
			phs[idx] = "?"
		}
		rows, err := g.query("SELECT id,kind,name,qname,repo,path,start_line,end_line,signature,doc,body,parent_id,extra FROM nodes WHERE id IN ("+strings.Join(phs, ",")+")", args...)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			n, err := scanNode(rows)
			if err != nil {
				_ = rows.Close()
				return nil, err
			}
			out[n.ID] = n
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return nil, err
		}
		_ = rows.Close()
	}
	return out, nil
}

// OutEdges returns outgoing edges from nid optionally filtered by edge kinds.
func (g *Graph) OutEdges(nid int64, kinds ...string) ([]Edge, error) {
	return g.fetchEdges("SELECT dst, kind, evidence FROM edges WHERE src=?", nid, kinds)
}

// InEdges returns incoming edges to nid optionally filtered by edge kinds.
func (g *Graph) InEdges(nid int64, kinds ...string) ([]Edge, error) {
	return g.fetchEdges("SELECT src, kind, evidence FROM edges WHERE dst=?", nid, kinds)
}

func (g *Graph) fetchEdges(base string, nid int64, kinds []string) ([]Edge, error) {
	args := []any{nid}
	q := base
	if len(kinds) > 0 {
		phs := make([]string, len(kinds))
		for i, k := range kinds {
			phs[i] = "?"
			args = append(args, k)
		}
		q += " AND kind IN (" + strings.Join(phs, ",") + ")"
	}
	rows, err := g.query(q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Edge
	for rows.Next() {
		var e Edge
		var ev sql.NullString
		if err := rows.Scan(&e.Other, &e.Kind, &ev); err != nil {
			return nil, err
		}
		e.Evidence = ev.String
		out = append(out, e)
	}
	return out, rows.Err()
}

// Lookup finds matching symbols in priority order: id, exact qname, Class#method, simple name, substring.
func (g *Graph) Lookup(sym string, kinds []string, limit int) ([]Node, error) {
	sym = strings.TrimSpace(sym)
	if sym == "" {
		return nil, nil
	}
	if limit <= 0 {
		limit = 10
	}
	if id, err := strconv.ParseInt(sym, 10, 64); err == nil {
		n, err := g.NodeByID(id)
		if err != nil || n == nil {
			return nil, err
		}
		return []Node{*n}, nil
	}

	runQ := func(where string, args ...any) ([]Node, error) {
		sqlStr := "SELECT id,kind,name,qname,repo,path,start_line,end_line,signature,doc,body,parent_id,extra FROM nodes WHERE " + where
		if len(kinds) > 0 {
			phs := make([]string, len(kinds))
			for i, k := range kinds {
				phs[i] = "?"
				args = append(args, k)
			}
			sqlStr += " AND kind IN (" + strings.Join(phs, ",") + ")"
		}
		sqlStr += " ORDER BY CASE kind WHEN 'class' THEN 0 WHEN 'interface' THEN 0 ELSE 1 END, length(qname) LIMIT ?"
		args = append(args, limit)
		return g.QueryNodes(sqlStr, args...)
	}

	if res, err := runQ("qname=?", sym); err != nil || len(res) > 0 {
		return res, err
	}
	if m := lookupMethodPattern.FindStringSubmatch(sym); m != nil {
		isUpper := len(m[1]) > 0 && m[1][0] >= 'A' && m[1][0] <= 'Z'
		if isUpper || strings.Contains(sym, "#") {
			parts := strings.Split(m[1], ".")
			cls := parts[len(parts)-1]
			meth := m[2]
			if res, err := runQ("name=? AND (qname LIKE ? OR qname LIKE ?)", meth, "%."+cls+"#"+meth+"(%", "%#"+cls+"."+meth); err != nil || len(res) > 0 {
				return res, err
			}
		}
	}
	if res, err := runQ("name=?", sym); err != nil || len(res) > 0 {
		return res, err
	}
	return runQ("qname LIKE ?", "%"+sym+"%")
}

// QueryNodes runs an arbitrary SELECT returning full Node columns.
func (g *Graph) QueryNodes(sqlStr string, args ...any) ([]Node, error) {
	rows, err := g.query(sqlStr, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Node
	for rows.Next() {
		n, err := scanNode(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, n)
	}
	return out, rows.Err()
}

type rowScanner interface {
	Scan(dest ...any) error
}

func scanNode(s rowScanner) (Node, error) {
	var n Node
	var repo, path, sig, doc, body, extra sql.NullString
	var startLine, endLine, parentID sql.NullInt64
	if err := s.Scan(&n.ID, &n.Kind, &n.Name, &n.QName, &repo, &path, &startLine, &endLine, &sig, &doc, &body, &parentID, &extra); err != nil {
		return Node{}, err
	}
	n.Repo = repo.String
	n.Path = path.String
	n.StartLine = int(startLine.Int64)
	n.EndLine = int(endLine.Int64)
	n.Signature = sig.String
	n.Doc = doc.String
	n.Body = body.String
	n.ParentID = parentID.Int64
	n.HasParent = parentID.Valid
	if extra.Valid && extra.String != "" {
		_ = json.Unmarshal([]byte(extra.String), &n.Extra)
	}
	return n, nil
}

func nullStr(s string) sql.NullString {
	if s == "" {
		return sql.NullString{}
	}
	return sql.NullString{String: s, Valid: true}
}

func nullInt(v int) sql.NullInt64 {
	if v == 0 {
		return sql.NullInt64{}
	}
	return sql.NullInt64{Int64: int64(v), Valid: true}
}
