package flow

import (
	"database/sql"
	"embed"
	"encoding/json"
	"fmt"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	_ "modernc.org/sqlite"
)

//go:embed sql/*.sql
var sqlFiles embed.FS

// NowISO returns the current UTC timestamp formatted to milliseconds with Z suffix.
func NowISO() string {
	return time.Now().UTC().Format("2006-01-02T15:04:05.000Z")
}

// SecondsBetween computes non-negative elapsed seconds between two RFC3339 timestamps.
func SecondsBetween(a, b string) float64 {
	if a == "" || b == "" {
		return 0
	}
	ta, errA := time.Parse(time.RFC3339Nano, a)
	tb, errB := time.Parse(time.RFC3339Nano, b)
	if errA != nil || errB != nil {
		return 0
	}
	return math.Max(0, tb.Sub(ta).Seconds())
}

// Store persists flow runs, turns, steps, files, checks, shots, and audit logs in SQLite.
type Store struct {
	db *sql.DB
	mu sync.Mutex
}

// NewStore opens (or creates) the flow SQLite database and applies embedded schema migrations.
func NewStore(path string) (*Store, error) {
	if path != ":memory:" {
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			return nil, err
		}
	}
	dsn := path
	if path != ":memory:" {
		dsn = path + "?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)&_pragma=foreign_keys(ON)"
	}
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	if path == ":memory:" {
		_, _ = db.Exec("PRAGMA foreign_keys=ON")
	}

	entries, err := fs.ReadDir(sqlFiles, "sql")
	if err != nil {
		_ = db.Close()
		return nil, err
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].Name() < entries[j].Name() })
	for _, e := range entries {
		raw, err := fs.ReadFile(sqlFiles, "sql/"+e.Name())
		if err != nil {
			_ = db.Close()
			return nil, err
		}
		if _, err := db.Exec(string(raw)); err != nil {
			_ = db.Close()
			return nil, err
		}
	}
	return &Store{db: db}, nil
}

// Close closes the underlying SQLite connection.
func (s *Store) Close() error {
	if s.db != nil {
		return s.db.Close()
	}
	return nil
}

// Q executes a SELECT query returning column-keyed maps matching SQLite rows.
func (s *Store) Q(query string, args ...any) ([]map[string]any, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	rows, err := s.db.Query(query, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	cols, err := rows.Columns()
	if err != nil {
		return nil, err
	}
	out := make([]map[string]any, 0)
	for rows.Next() {
		vals := make([]any, len(cols))
		ptrs := make([]any, len(cols))
		for i := range vals {
			ptrs[i] = &vals[i]
		}
		if err := rows.Scan(ptrs...); err != nil {
			return nil, err
		}
		row := make(map[string]any, len(cols))
		for i, col := range cols {
			if b, ok := vals[i].([]byte); ok {
				row[col] = string(b)
			} else {
				row[col] = vals[i]
			}
		}
		out = append(out, row)
	}
	return out, rows.Err()
}

// One returns the first row of Q or nil if none.
func (s *Store) One(query string, args ...any) (map[string]any, error) {
	rows, err := s.Q(query, args...)
	if err != nil || len(rows) == 0 {
		return nil, err
	}
	return rows[0], nil
}

// X executes a write SQL statement and returns LastInsertId or RowsAffected.
func (s *Store) X(query string, args ...any) (int64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	res, err := s.db.Exec(query, args...)
	if err != nil {
		return 0, err
	}
	id, err := res.LastInsertId()
	if err == nil && id > 0 {
		return id, nil
	}
	ra, _ := res.RowsAffected()
	return ra, nil
}

func (s *Store) Audit(actor, action string, runID *int64, detail string) {
	_, _ = s.X("INSERT INTO audit(ts, actor, action, run_id, detail) VALUES(?,?,?,?,?)",
		NowISO(), nullIfEmptyStr(actor), action, runID, nullIfEmptyStr(detail))
}

func (s *Store) ActiveRun() map[string]any {
	r, _ := s.One("SELECT * FROM run WHERE status='진행'")
	return r
}

func (s *Store) Run(runID int64) map[string]any {
	r, _ := s.One("SELECT * FROM run WHERE id=?", runID)
	return r
}

func (s *Store) CreateRun(title, requirement string, scenarioID *string, actor string, manifest map[string]any) (int64, error) {
	mJSON, _ := json.Marshal(manifest)
	return s.X(
		"INSERT INTO run(scenario_id, title, requirement, started_at, started_by, manifest_json) VALUES(?,?,?,?,?,?)",
		scenarioID, title, requirement, NowISO(), nullIfEmptyStr(actor), string(mJSON),
	)
}

func (s *Store) SetRun(runID int64, cols map[string]any) {
	if len(cols) == 0 {
		return
	}
	s.updateCols("run", runID, cols)
}

func (s *Store) AddTurn(runID int64, kind, prompt, source, actor string) int64 {
	row, _ := s.One("SELECT coalesce(max(seq),0)+1 AS n FROM run_turn WHERE run_id=?", runID)
	seq := int64(1)
	if row != nil {
		seq = asInt64(row["n"])
	}
	id, _ := s.X(
		"INSERT INTO run_turn(run_id, seq, kind, source, prompt, sent_at, sent_by) VALUES(?,?,?,?,?,?,?)",
		runID, seq, kind, source, prompt, NowISO(), nullIfEmptyStr(actor),
	)
	return id
}

func (s *Store) Turns(runID int64) []map[string]any {
	rows, _ := s.Q("SELECT * FROM run_turn WHERE run_id=? ORDER BY seq", runID)
	return rows
}

func (s *Store) SetTurn(turnID int64, cols map[string]any) {
	if len(cols) == 0 {
		return
	}
	s.updateCols("run_turn", turnID, cols)
}

func (s *Store) OpenStep(runID int64, step int, kind, at string) {
	if kind == "" {
		kind = "모델"
	}
	if at == "" {
		at = NowISO()
	}
	existing, _ := s.One("SELECT 1 AS x FROM run_step WHERE run_id=? AND step=? AND ended_at IS NULL", runID, step)
	if existing == nil {
		_, _ = s.X("INSERT INTO run_step(run_id, step, started_at, kind) VALUES(?,?,?,?)", runID, step, at, kind)
	}
}

func (s *Store) CloseStep(runID int64, step int, at string) {
	if at == "" {
		at = NowISO()
	}
	_, _ = s.X("UPDATE run_step SET ended_at=? WHERE run_id=? AND step=? AND ended_at IS NULL", at, runID, step)
}

func (s *Store) CloseOpenSteps(runID int64) {
	_, _ = s.X("UPDATE run_step SET ended_at=? WHERE run_id=? AND ended_at IS NULL", NowISO(), runID)
}

func (s *Store) Steps(runID int64) []map[string]any {
	rows, _ := s.Q("SELECT * FROM run_step WHERE run_id=? ORDER BY id", runID)
	return rows
}

// FileEntry holds repo, path, and change kind for predicted or modified files.
type FileEntry struct {
	Repo string
	Path string
	Kind string
}

func (s *Store) SetPredicted(runID int64, files []FileEntry) {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, _ = s.db.Exec("UPDATE run_file SET predicted=0, pred_kind=NULL WHERE run_id=?", runID)
	for _, f := range files {
		_, _ = s.db.Exec(
			"INSERT INTO run_file(run_id, repo, path, predicted, pred_kind) VALUES(?,?,?,1,?) "+
				"ON CONFLICT(run_id, repo, path) DO UPDATE SET predicted=1, pred_kind=excluded.pred_kind",
			runID, f.Repo, f.Path, f.Kind,
		)
	}
	_, _ = s.db.Exec("DELETE FROM run_file WHERE run_id=? AND predicted=0 AND modified=0", runID)
}

func (s *Store) SetModified(runID int64, files []FileEntry) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	rows, err := s.db.Query("SELECT repo, path, mod_kind FROM run_file WHERE run_id=? AND modified=1", runID)
	before := make(map[FileEntry]bool)
	if err == nil {
		for rows.Next() {
			var r, p string
			var k sql.NullString
			if rows.Scan(&r, &p, &k) == nil {
				before[FileEntry{r, p, k.String}] = true
			}
		}
		_ = rows.Close()
	}
	after := make(map[FileEntry]bool, len(files))
	for _, f := range files {
		after[f] = true
	}
	if len(before) == len(after) {
		same := true
		for f := range after {
			if !before[f] {
				same = false
				break
			}
		}
		if same {
			return false
		}
	}
	_, _ = s.db.Exec("UPDATE run_file SET modified=0, mod_kind=NULL WHERE run_id=?", runID)
	for _, f := range files {
		_, _ = s.db.Exec(
			"INSERT INTO run_file(run_id, repo, path, modified, mod_kind) VALUES(?,?,?,1,?) "+
				"ON CONFLICT(run_id, repo, path) DO UPDATE SET modified=1, mod_kind=excluded.mod_kind",
			runID, f.Repo, f.Path, f.Kind,
		)
	}
	_, _ = s.db.Exec("DELETE FROM run_file WHERE run_id=? AND predicted=0 AND modified=0", runID)
	return true
}

func (s *Store) Files(runID int64) []map[string]any {
	rows, _ := s.Q("SELECT * FROM run_file WHERE run_id=? ORDER BY repo DESC, path", runID)
	return rows
}

func (s *Store) AddCheck(runID int64, round int, name, status string) int64 {
	if status == "" {
		status = "대기"
	}
	id, _ := s.X("INSERT INTO run_check(run_id, round, name, status) VALUES(?,?,?,?)", runID, round, name, status)
	return id
}

func (s *Store) SetCheck(checkID int64, cols map[string]any) {
	if len(cols) == 0 {
		return
	}
	s.updateCols("run_check", checkID, cols)
}

func (s *Store) Checks(runID int64) []map[string]any {
	rows, _ := s.Q("SELECT * FROM run_check WHERE run_id=? ORDER BY id", runID)
	return rows
}

func (s *Store) AddShot(runID int64, round int, screen, variant, path string) {
	_, _ = s.X("INSERT INTO run_shot(run_id, round, screen, variant, path) VALUES(?,?,?,?,?)",
		runID, round, screen, variant, path)
}

func (s *Store) Shots(runID int64) []map[string]any {
	rows, _ := s.Q("SELECT * FROM run_shot WHERE run_id=? ORDER BY id", runID)
	return rows
}

func (s *Store) updateCols(table string, id int64, cols map[string]any) {
	keys := make([]string, 0, len(cols))
	for k := range cols {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	assigns := make([]string, len(keys))
	args := make([]any, len(keys)+1)
	for i, k := range keys {
		assigns[i] = k + "=?"
		args[i] = cols[k]
	}
	args[len(keys)] = id
	_, _ = s.X(fmt.Sprintf("UPDATE %s SET %s WHERE id=?", table, strings.Join(assigns, ", ")), args...)
}

func nullIfEmptyStr(s string) any {
	if s == "" {
		return nil
	}
	return s
}

func asInt64(v any) int64 {
	switch x := v.(type) {
	case int64:
		return x
	case int:
		return int64(x)
	case float64:
		return int64(x)
	}
	return 0
}

func asString(v any) string {
	if v == nil {
		return ""
	}
	if s, ok := v.(string); ok {
		return s
	}
	return fmt.Sprint(v)
}

func asBoolInt(v any) bool {
	return asInt64(v) != 0
}
