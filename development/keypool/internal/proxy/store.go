package proxy

import (
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	_ "modernc.org/sqlite"
)

// Store is the SQLite-backed persistence layer for allocate.d: providers, keys
// (encrypted at rest), and the request event log. WAL mode, single-writer.
type Store struct {
	db        *sql.DB
	masterKey []byte // 32 bytes, never persisted to DB
}

// Provider is one upstream provider row.
type Provider struct {
	ID       int64  `json:"id"`
	Name     string `json:"name"`
	Upstream string `json:"upstream"`
}

// KeyRow is one API key as returned by ListKeys — plaintext is decrypted
// only inside the proxy; the dashboard never sees it.
type KeyRow struct {
	ID         int64     `json:"id"`
	ProviderID int64     `json:"provider_id"`
	Name       string    `json:"name"`              // display label, unique per provider ("" = grandfathered)
	Plaintext  string    `json:"-"`                 // never JSON-marshaled out
	UseCount   int64     `json:"use_count"`
	CoolUntil  *time.Time `json:"cool_until"`        // nil = available
	LastUsed   *time.Time `json:"last_used"`         // nil = never used
	AddedAt    time.Time `json:"added_at"`
	Disabled   bool      `json:"disabled"`           // true = excluded from rotation
}

// Event is one row in the request log.
type Event struct {
	ID            int64  `json:"id"`
	TS            int64  `json:"ts"`            // unix millis
	KeyID         *int64 `json:"key_id"`        // nil for all-keys-cooling events
	Method        string `json:"method"`
	Path          string `json:"path"`
	Status        int    `json:"status"`
	LatencyMs     int64  `json:"latency_ms"`
	Retry         int    `json:"retry"`
	ErrorMsg      string `json:"error_msg,omitempty"`       // extracted from upstream {"error":"..."} body
	Model         string `json:"model,omitempty"`            // model name from request body
	PromptTokens  int    `json:"prompt_tokens,omitempty"`   // input tokens (prompt_eval_count / usage.prompt_tokens)
	CachedTokens  int    `json:"prompt_cached_tokens,omitempty"` // of PromptTokens, how many were read from the prompt cache
	OutputTokens  int    `json:"output_tokens,omitempty"`   // output tokens (eval_count / usage.completion_tokens)
	TotalDuration int64  `json:"total_duration,omitempty"`  // nanoseconds (raw from Ollama)
	LoadDuration  int64  `json:"load_duration,omitempty"`
	PromptEvalDuration int64 `json:"prompt_eval_duration,omitempty"`
	EvalDuration       int64 `json:"eval_duration,omitempty"`
	StreamMs           int64 `json:"stream_ms,omitempty"` // streaming wall time in ms (headers → stream end); 0 = non-streamed
	Compressed         bool  `json:"compressed"`               // true if request body was compressed
	PreBytes      int    `json:"pre_bytes,omitempty"`      // body bytes before compression
	PostBytes     int    `json:"post_bytes,omitempty"`     // body bytes after compression
	TokensSaved   int64  `json:"tokens_saved,omitempty"`   // estimated tokens saved by compression
}

// OpenStore opens (or creates) the SQLite database at path, enables WAL,
// runs schema migrations, and returns a Store. masterKey is the 32-byte
// AES-256 key used to encrypt/decrypt API keys at rest.
func OpenStore(path string, masterKey []byte) (*Store, error) {
	// modernc.org/sqlite uses the "sqlite" driver name. busy_timeout lets
	// concurrent readers wait briefly instead of failing on lock contention.
	db, err := sql.Open("sqlite", path+"?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)")
	if err != nil {
		return nil, fmt.Errorf("open sqlite: %w", err)
	}
	// Single writer connection — modernc.org/sqlite serializes writes anyway,
	// and this avoids "database is locked" errors from interleaved txns.
	db.SetMaxOpenConns(1)
	if err := db.Ping(); err != nil {
		db.Close()
		return nil, fmt.Errorf("ping sqlite: %w", err)
	}
	s := &Store{db: db, masterKey: masterKey}
	if err := s.migrate(); err != nil {
		db.Close()
		return nil, err
	}
	return s, nil
}

func (s *Store) Close() error { return s.db.Close() }

func (s *Store) migrate() error {
	const schema = `
CREATE TABLE IF NOT EXISTS providers (
  id        INTEGER PRIMARY KEY,
  name      TEXT NOT NULL UNIQUE,
  upstream  TEXT NOT NULL
);
CREATE TABLE IF NOT EXISTS keys (
  id          INTEGER PRIMARY KEY,
  provider_id INTEGER NOT NULL REFERENCES providers(id) ON DELETE CASCADE,
  ciphertext  BLOB NOT NULL,
  nonce       BLOB NOT NULL,
  use_count   INTEGER NOT NULL DEFAULT 0,
  cool_until  INTEGER,
  added_at    INTEGER NOT NULL
);
CREATE TABLE IF NOT EXISTS events (
  id         INTEGER PRIMARY KEY,
  ts         INTEGER NOT NULL,
  key_id     INTEGER,
  method     TEXT,
  path       TEXT,
  status     INTEGER,
  latency_ms INTEGER,
  retry      INTEGER NOT NULL DEFAULT 0
);
CREATE TABLE IF NOT EXISTS settings (
  key   TEXT PRIMARY KEY,
  value TEXT NOT NULL
);
`
	if _, err := s.db.Exec(schema); err != nil {
		return err
	}
	// Index on events.ts — every metrics/activity query filters on it.
	// Incident 2026-11-07: 103k unindexed rows made /admin/metrics
	// full-table-scan for 30-43s per call (IF NOT EXISTS: no-op on the
	// live store, where the index already exists).
	if _, err := s.db.Exec(`CREATE INDEX IF NOT EXISTS idx_events_ts ON events(ts)`); err != nil {
		return err
	}
	// daily is the derived per-day rollup of events. Every dashboard query
	// that used to scan the log by day reads this instead; events stays the
	// source of truth (the rebuild is always derivable from it, see
	// RebuildDay). Nothing in the codebase deletes rows from events.
	if _, err := s.db.Exec(`
CREATE TABLE IF NOT EXISTS daily (
  day           TEXT NOT NULL,             -- local date, YYYY-MM-DD
  model         TEXT NOT NULL,             -- category label: model name, or web search/fetch
  key_id        INTEGER NOT NULL,          -- 0 when the event has no key
  status_class  TEXT NOT NULL,             -- 2xx, 3xx, 429, 4xx, 5xx, other
  requests      INTEGER NOT NULL,
  prompt_tokens INTEGER NOT NULL,
  cached_tokens INTEGER NOT NULL,
  output_tokens INTEGER NOT NULL,
  latency_sum   INTEGER NOT NULL,
  latency_n     INTEGER NOT NULL,
  tps_sum       REAL NOT NULL,
  tps_n         INTEGER NOT NULL,
  -- Compression rollup: the same aggregates the metrics block reports, so a
  -- long window does not have to fall back to scanning events for them.
  tokens_saved             INTEGER NOT NULL DEFAULT 0,
  compressed_requests      INTEGER NOT NULL DEFAULT 0,
  compressed_prompt_tokens INTEGER NOT NULL DEFAULT 0,
  pre_bytes                INTEGER NOT NULL DEFAULT 0,
  post_bytes               INTEGER NOT NULL DEFAULT 0,
  -- retries: retried requests in the bucket. NULL means the row was built by a
  -- version that did not record them - a stale day the background walk has to
  -- rebuild before the dashboard counters can trust it (see DayStale).
  retries                  INTEGER,
  PRIMARY KEY (day, model, key_id, status_class));
CREATE INDEX IF NOT EXISTS idx_daily_day ON daily(day);
`); err != nil {
		return err
	}
	// retries landed after `daily` shipped: rows built by the older rollup keep
	// NULL, which is how DayStale spots a day the counters cannot trust yet.
	if _, err := s.db.Exec(`ALTER TABLE daily ADD COLUMN retries INTEGER`); err != nil {
		if !isDupColErr(err) {
			return err
		}
	}
	// ponytail: ceiling — try/ignore works because we add columns once and
	// never rename/drop. If migrations get complex, add a schema_version table.
	if _, err := s.db.Exec(`ALTER TABLE keys ADD COLUMN name TEXT NOT NULL DEFAULT ''`); err != nil {
		if !isDupColErr(err) {
			return err
		}
	}
	if _, err := s.db.Exec(
		`CREATE UNIQUE INDEX IF NOT EXISTS idx_keys_name ON keys(provider_id, name) WHERE name != ''`,
	); err != nil {
		return err
	}
	if _, err := s.db.Exec(`ALTER TABLE events ADD COLUMN error_msg TEXT NOT NULL DEFAULT ''`); err != nil {
		if !isDupColErr(err) {
			return err
		}
	}
	// ponytail: ceiling — 7 separate ALTER TABLEs; if migrations get complex,
	// add a schema_version table and batch these.
	metricCols := []string{
		`ALTER TABLE events ADD COLUMN model TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE events ADD COLUMN prompt_tokens INTEGER NOT NULL DEFAULT 0`,
		// Cached prompt tokens: ollama reports prompt_eval_cached_count, and
		// cached input is billed at a fraction of the input rate. Rows written
		// before this column existed stay 0 - a cached discount cannot be
		// reconstructed from a number that was never recorded.
		`ALTER TABLE events ADD COLUMN prompt_cached_tokens INTEGER NOT NULL DEFAULT 0`,
		`ALTER TABLE events ADD COLUMN output_tokens INTEGER NOT NULL DEFAULT 0`,
		`ALTER TABLE events ADD COLUMN total_duration INTEGER NOT NULL DEFAULT 0`,
		`ALTER TABLE events ADD COLUMN load_duration INTEGER NOT NULL DEFAULT 0`,
		`ALTER TABLE events ADD COLUMN prompt_eval_duration INTEGER NOT NULL DEFAULT 0`,
		`ALTER TABLE events ADD COLUMN eval_duration INTEGER NOT NULL DEFAULT 0`,
	}
	for _, q := range metricCols {
		if _, err := s.db.Exec(q); err != nil {
			if !isDupColErr(err) {
				return err
			}
		}
	}
	// Compression tracking columns — added for lite compression ROI.
	// ponytail: ceiling — tokens_saved is a char-count estimate (pre_bytes/4
	// minus real prompt_tokens), not a real tokenizer count. CHARS_PER_TOKEN=4
	// is the same constant OmniRoute uses. Upgrade path: real tokenizer on
	// the pre-compression body (Ollama PR #12030, unmerged).
	compressionCols := []string{
		`ALTER TABLE events ADD COLUMN compressed INTEGER NOT NULL DEFAULT 0`,
		`ALTER TABLE events ADD COLUMN pre_bytes INTEGER NOT NULL DEFAULT 0`,
		`ALTER TABLE events ADD COLUMN post_bytes INTEGER NOT NULL DEFAULT 0`,
		`ALTER TABLE events ADD COLUMN tokens_saved INTEGER NOT NULL DEFAULT 0`,
	}
	for _, q := range compressionCols {
		if _, err := s.db.Exec(q); err != nil {
			if !isDupColErr(err) {
				return err
			}
		}
	}
	// last_used tracking — when a key was last acquired by the pool.
	if _, err := s.db.Exec(`ALTER TABLE keys ADD COLUMN last_used INTEGER NOT NULL DEFAULT 0`); err != nil {
		if !isDupColErr(err) {
			return err
		}
	}
	// Stream duration (ms) — stamped at stream end in metricReader.onDone.
	// TPS = output_tokens / (stream_ms/1000) for streaming; for non-streamed
	// rows eval_duration already carries the native timing.
	if _, err := s.db.Exec(`ALTER TABLE events ADD COLUMN stream_ms INTEGER NOT NULL DEFAULT 0`); err != nil {
		if !isDupColErr(err) {
			return err
		}
	}
	// Rotation toggle — disabled keys stay in the DB (quota data intact)
	// but Acquire skips them.
	if _, err := s.db.Exec(`ALTER TABLE keys ADD COLUMN disabled INTEGER NOT NULL DEFAULT 0`); err != nil {
		if !isDupColErr(err) {
			return err
		}
	}
	return nil
}

func isDupColErr(err error) bool {
	return err != nil && strings.Contains(err.Error(), "duplicate column name")
}

// ---------- settings ----------

// GetSetting reads a setting value by key. Returns "" and nil error if the
// key does not exist (caller applies defaults).
func (s *Store) GetSetting(key string) (string, error) {
	var val string
	err := s.db.QueryRow(`SELECT value FROM settings WHERE key = ?`, key).Scan(&val)
	if err == sql.ErrNoRows {
		return "", nil
	}
	return val, err
}

// SetSetting upserts a setting value by key.
func (s *Store) SetSetting(key, value string) error {
	_, err := s.db.Exec(`INSERT OR REPLACE INTO settings (key, value) VALUES (?, ?)`, key, value)
	return err
}

// ---------- providers ----------

func (s *Store) ListProviders() ([]Provider, error) {
	rows, err := s.db.Query(`SELECT id, name, upstream FROM providers ORDER BY id`)
	if err != nil {
		return nil, err
	}
	return scanRows(rows, func(r *sql.Rows) (Provider, error) {
		var p Provider
		return p, r.Scan(&p.ID, &p.Name, &p.Upstream)
	})
}

// AddProvider inserts a new provider. Returns the inserted row ID.
func (s *Store) AddProvider(name, upstream string) (int64, error) {
	res, err := s.db.Exec(`INSERT INTO providers (name, upstream) VALUES (?, ?)`, name, upstream)
	if err != nil {
		return 0, err
	}
	return res.LastInsertId()
}

func (s *Store) RemoveProvider(id int64) error {
	_, err := s.db.Exec(`DELETE FROM providers WHERE id = ?`, id)
	return err
}

// FirstProviderID returns the DB row ID of the first provider (ORDER BY id),
// or 0 if none. Cheaper than ListProviders for callers that only need the ID.
func (s *Store) FirstProviderID() (int64, error) {
	var id int64
	err := s.db.QueryRow(`SELECT id FROM providers ORDER BY id LIMIT 1`).Scan(&id)
	if err == sql.ErrNoRows {
		return 0, nil
	}
	return id, err
}

// ---------- keys ----------

// ListKeys returns all keys for a provider, with plaintext decrypted.
// Used by the proxy at startup and when the pool is refreshed after
// add/remove. The dashboard should NOT call this — it leaks plaintext.
func (s *Store) ListKeys(providerID int64) ([]KeyRow, error) {
	rows, err := s.db.Query(
		`SELECT id, provider_id, name, ciphertext, nonce, use_count, cool_until, last_used, added_at, disabled
		 FROM keys WHERE provider_id = ? ORDER BY id`, providerID)
	if err != nil {
		return nil, err
	}
	return scanRows(rows, func(r *sql.Rows) (KeyRow, error) { return s.scanKey(r) })
}

// scanner is the common interface between *sql.Rows and *sql.Row — both
// implement Scan(dest ...any) error. Lets scanKey serve ListKeys and GetKey.
type scanner interface {
	Scan(dest ...any) error
}

// scanKey scans one key row (columns must match the ListKeys SELECT order),
// decrypts the plaintext, and hydrates the timestamp fields. Shared by
// ListKeys (via scanRows) and GetKey (single QueryRow).
func (s *Store) scanKey(r scanner) (KeyRow, error) {
	var k KeyRow
	var ct, nonce []byte
	var coolUntil, lastUsed sql.NullInt64
	var addedAt int64
	var disabled int64
	if err := r.Scan(&k.ID, &k.ProviderID, &k.Name, &ct, &nonce, &k.UseCount, &coolUntil, &lastUsed, &addedAt, &disabled); err != nil {
		return k, err
	}
	k.Disabled = disabled != 0
	plain, err := Decrypt(s.masterKey, ct, nonce)
	if err != nil {
		return k, fmt.Errorf("decrypt key id=%d: %w", k.ID, err)
	}
	k.Plaintext = string(plain)
	k.AddedAt = time.Unix(addedAt, 0)
	if coolUntil.Valid {
		t := time.Unix(coolUntil.Int64, 0)
		k.CoolUntil = &t
	}
	if lastUsed.Valid && lastUsed.Int64 > 0 {
		t := time.Unix(lastUsed.Int64, 0)
		k.LastUsed = &t
	}
	return k, nil
}

// GetKey returns a single key by ID with plaintext decrypted. Used by the
// key-test endpoint to send a probe request with the key's bearer token.
func (s *Store) GetKey(id int64) (KeyRow, error) {
	row := s.db.QueryRow(
		`SELECT id, provider_id, name, ciphertext, nonce, use_count, cool_until, last_used, added_at, disabled
		 FROM keys WHERE id = ?`, id)
	return s.scanKey(row)
}

// ErrKeyNameEmpty is returned by AddKey/RenameKey when the name is empty
// after trimming. Existing grandfathered keys keep "" — this only blocks
// new writes.
var ErrKeyNameEmpty = errors.New("key name is required")

// ErrKeyNameTaken is returned by AddKey/RenameKey when the (non-empty) name
// is already used by another key in the same provider. Surfaced as 409 by
// the admin handlers.
var ErrKeyNameTaken = errors.New("key name already in use")

// MaxKeyNameLen is the enforced upper bound on key display names. Plenty
// for a label; prevents UI overflow and DB bloat.
const MaxKeyNameLen = 64

// validateName trims, checks non-empty, and clamps to MaxKeyNameLen.
// Shared by AddKey and RenameKey.
func validateName(name string) (string, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		return "", ErrKeyNameEmpty
	}
	if len(name) > MaxKeyNameLen {
		name = name[:MaxKeyNameLen]
	}
	return name, nil
}

// AddKey encrypts plaintext and inserts a new key row for providerID.
// name must be non-empty (after trim) and unique within the provider;
// otherwise ErrKeyNameEmpty / ErrKeyNameTaken is returned.
func (s *Store) AddKey(providerID int64, plaintext, name string) (int64, error) {
	name, err := validateName(name)
	if err != nil {
		return 0, err
	}
	return s.addKeyRaw(providerID, plaintext, name)
}

// addKeyRaw inserts a key without name validation. Used by AddKey (after
// validation) and SeedIfEmpty (grandfathered "" names for env-seeded keys).
func (s *Store) addKeyRaw(providerID int64, plaintext, name string) (int64, error) {
	ct, nonce, err := Encrypt(s.masterKey, []byte(plaintext))
	if err != nil {
		return 0, err
	}
	res, err := s.db.Exec(
		`INSERT INTO keys (provider_id, name, ciphertext, nonce, use_count, cool_until, added_at)
		 VALUES (?, ?, ?, ?, 0, NULL, ?)`,
		providerID, name, ct, nonce, time.Now().Unix())
	if err != nil {
		if isUniqueErr(err) {
			return 0, ErrKeyNameTaken
		}
		return 0, err
	}
	return res.LastInsertId()
}

// RenameKey assigns a new display name to an existing key. name must be
// non-empty (after trim) and unique within the key's provider. Renaming a
// grandfathered (""-named) key to a real name is the intended upgrade path.
func (s *Store) RenameKey(id int64, name string) error {
	name, err := validateName(name)
	if err != nil {
		return err
	}
	_, err = s.db.Exec(`UPDATE keys SET name = ? WHERE id = ?`, name, id)
	if err != nil && isUniqueErr(err) {
		return ErrKeyNameTaken
	}
	return err
}

// SetKeyDisabled toggles a key in or out of the rotation. Disabled keys stay
// in the store with quota data intact; Acquire skips them.
func (s *Store) SetKeyDisabled(id int64, disabled bool) error {
	v := 0
	if disabled {
		v = 1
	}
	_, err := s.db.Exec(`UPDATE keys SET disabled = ? WHERE id = ?`, v, id)
	return err
}

// isUniqueErr reports whether err is a SQLite UNIQUE-constraint violation.
// modernc.org/sqlite surfaces these with "UNIQUE constraint failed" text.
func isUniqueErr(err error) bool {
	return err != nil && strings.Contains(err.Error(), "UNIQUE constraint failed")
}

func (s *Store) RemoveKey(id int64) error {
	_, err := s.db.Exec(`DELETE FROM keys WHERE id = ?`, id)
	return err
}

// UpdateKeyState persists use_count, cool_until, and last_used for a key.
// Called by the keyPool after each request so the DB survives restarts.
// ponytail: write per request — fine at allocate.d's load (chat calls are
// seconds-long). If RPS ever makes this hot, batch updates on a ticker.
func (s *Store) UpdateKeyState(id int64, useCount int64, coolUntil *time.Time, lastUsed time.Time) error {
	var cool sql.NullInt64
	if coolUntil != nil {
		cool.Int64 = coolUntil.Unix()
		cool.Valid = true
	}
	_, err := s.db.Exec(`UPDATE keys SET use_count = ?, cool_until = ?, last_used = ? WHERE id = ?`,
		useCount, cool, lastUsed.Unix(), id)
	return err
}

// ---------- events ----------

// InsertEvent appends one request event to the log. keyID is nil for
// all-keys-cooling failures (no key was acquired). Returns the event row ID
// — needed for streaming responses where token metrics are backfilled by
// UpdateEventMetrics after the stream completes.
func (s *Store) InsertEvent(e Event) (int64, error) {
	var keyID any
	if e.KeyID != nil {
		keyID = *e.KeyID
	}
	compressed := 0
	if e.Compressed {
		compressed = 1
	}
	res, err := s.db.Exec(
		`INSERT INTO events (ts, key_id, method, path, status, latency_ms, retry, error_msg,
		   model, prompt_tokens, prompt_cached_tokens, output_tokens, total_duration, load_duration, prompt_eval_duration, eval_duration,
		   stream_ms, compressed, pre_bytes, post_bytes, tokens_saved)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		e.TS, keyID, e.Method, e.Path, e.Status, e.LatencyMs, e.Retry, e.ErrorMsg,
		e.Model, e.PromptTokens, e.CachedTokens, e.OutputTokens, e.TotalDuration, e.LoadDuration,
		e.PromptEvalDuration, e.EvalDuration, e.StreamMs,
		compressed, e.PreBytes, e.PostBytes, e.TokensSaved)
	if err != nil {
		return 0, err
	}
	return res.LastInsertId()
}

// UpdateEventMetrics backfills token metrics for a streaming response after
// the stream completes and the final chunk (with done:true + durations) has
// been observed by the metricReader. Also computes tokens_saved from the
// byte ratio when compression was applied.
func (s *Store) UpdateEventMetrics(id int64, model string, promptTokens, cachedTokens, outputTokens int, totalDuration, loadDuration, promptEvalDuration, evalDuration, streamMs int64) error {
	_, err := s.db.Exec(
		`UPDATE events SET model = ?, prompt_tokens = ?, prompt_cached_tokens = ?, output_tokens = ?,
		   total_duration = ?, load_duration = ?, prompt_eval_duration = ?, eval_duration = ?,
		   stream_ms = ?
		 WHERE id = ?`,
		model, promptTokens, cachedTokens, outputTokens, totalDuration, loadDuration,
		promptEvalDuration, evalDuration, streamMs, id)
	if err != nil {
		return err
	}
	// Backfill tokens_saved: char-count estimate (pre_bytes/4) minus real
	// prompt_tokens from the upstream response.
	// ponytail: ceiling — pre_bytes/4 is a rough token estimate (CHARS_PER_TOKEN=4,
	// same constant OmniRoute uses). Post side is real prompt_tokens. Upgrade
	// path: real tokenizer on the pre-compression body (Ollama PR #12030, unmerged).
	_, err = s.db.Exec(
		`UPDATE events SET tokens_saved = CASE
		   WHEN post_bytes > 0 AND post_bytes < pre_bytes AND prompt_tokens > 0
		     AND (pre_bytes / 4) > prompt_tokens
		     THEN CAST((pre_bytes / 4) - prompt_tokens AS INTEGER)
		   ELSE 0
		 END WHERE id = ?`, id)
	return err
}

// UpdateEventStatus reclassifies an event's status and error message after
// the fact. Used when a streaming response times out mid-stream — the event
// was recorded as 200, then reclassified to 502 on stream idle timeout.
func (s *Store) UpdateEventStatus(id int64, status int, errorMsg string) error {
	_, err := s.db.Exec(
		`UPDATE events SET status = ?, error_msg = ? WHERE id = ?`,
		status, errorMsg, id)
	return err
}

// RecentEvents returns up to limit events, newest first.
func (s *Store) RecentEvents(limit int) ([]Event, error) {
	if limit <= 0 {
		limit = 100
	}
	rows, err := s.db.Query(
		`SELECT id, ts, key_id, method, path, status, latency_ms, retry, error_msg,
		   model, prompt_tokens, output_tokens, total_duration, load_duration, prompt_eval_duration, eval_duration,
		   stream_ms, compressed, pre_bytes, post_bytes, tokens_saved
		 FROM events ORDER BY id DESC LIMIT ?`, limit)
	if err != nil {
		return nil, err
	}
	return scanRows(rows, func(r *sql.Rows) (Event, error) {
		var e Event
		var keyID sql.NullInt64
		var compressed int
		if err := r.Scan(&e.ID, &e.TS, &keyID, &e.Method, &e.Path, &e.Status, &e.LatencyMs, &e.Retry, &e.ErrorMsg,
			&e.Model, &e.PromptTokens, &e.OutputTokens, &e.TotalDuration, &e.LoadDuration,
			&e.PromptEvalDuration, &e.EvalDuration, &e.StreamMs,
			&compressed, &e.PreBytes, &e.PostBytes, &e.TokensSaved); err != nil {
			return e, err
		}
		e.Compressed = compressed == 1
		if keyID.Valid {
			id := keyID.Int64
			e.KeyID = &id
		}
		return e, nil
	})
}

// Totals is the dashboard's aggregate counter block, as persisted in `daily`.
type Totals struct {
	Total          int64
	OK             int64
	Rate429        int64
	Server5xx      int64
	Retries        int64
	CompressedReqs int64
	TokensSaved    int64
}

// statsTotalsSQL sums the dashboard counters out of the `daily` rollup - the
// boot source for them. It reads one row per (day, model, key, status class),
// i.e. thousands of rows for years of history, in place of one row per request
// (9.3M for five years). Every counter maps exactly onto the per-event SQL it
// replaced:
//
//	total        COUNT(*)                 -> SUM(requests)
//	ok           200 <= status < 300      -> status_class '2xx'
//	rate429      status = 429             -> status_class '429'
//	server5xx    status >= 500            -> status_class '5xx'
//	                                         (statusClassExpr has no upper
//	                                         bound either)
//	retries      retry = 1                -> retries
//	compressed   compressed = 1           -> compressed_requests
//	tokens_saved SUM(tokens_saved)        -> tokens_saved
//
// `retries > 0` keeps a stale NULL day (DayStale) out of the sum instead of
// NULLing the column outright - it under-reports until the walk rebuilds it.
const statsTotalsSQL = `SELECT
	COALESCE(SUM(requests), 0),
	COALESCE(SUM(CASE WHEN status_class = '2xx' THEN requests ELSE 0 END), 0),
	COALESCE(SUM(CASE WHEN status_class = '429' THEN requests ELSE 0 END), 0),
	COALESCE(SUM(CASE WHEN status_class = '5xx' THEN requests ELSE 0 END), 0),
	COALESCE(SUM(CASE WHEN retries > 0 THEN retries ELSE 0 END), 0),
	COALESCE(SUM(compressed_requests), 0),
	COALESCE(SUM(tokens_saved), 0)
	FROM daily`

// StatsTotals returns the dashboard counters from `daily`. O(rollup rows), not
// O(events): this is what keeps boot-to-first-response independent of how much
// history the log holds. The rollup is itself rebuilt from events (RebuildDay),
// so these are the numbers the old per-event aggregate produced - pinned by
// TestStatsTotalsMatchesEventScan.
func (s *Store) StatsTotals() (Totals, error) {
	var t Totals
	err := s.db.QueryRow(statsTotalsSQL).Scan(&t.Total, &t.OK, &t.Rate429,
		&t.Server5xx, &t.Retries, &t.CompressedReqs, &t.TokensSaved)
	return t, err
}

// SeedIfEmpty is the one-shot migration path: if no providers exist and
// envKeys is non-empty, insert the default "ollama" provider and encrypt
// each env key into the keys table. Returns the number of keys migrated.
func (s *Store) SeedIfEmpty(providerName, upstream string, envKeys []string) (int, error) {
	var n int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM providers`).Scan(&n); err != nil {
		return 0, err
	}
	if n > 0 || len(envKeys) == 0 {
		return 0, nil
	}
	pid, err := s.AddProvider(providerName, upstream)
	if err != nil {
		return 0, err
	}
	for _, k := range envKeys {
		if _, err := s.addKeyRaw(pid, k, ""); err != nil {
			return 0, err
		}
	}
	return len(envKeys), nil
}

// ---------- daily rollup ----------

// localDay renders t as the server-local YYYY-MM-DD that keys `daily`. Every
// day boundary here is local midnight — the same boundary MonthTokens and the
// activity grid use. A UTC-day key would split one local evening's traffic
// across two rows and put the grid off by the UTC offset.
func localDay(t time.Time) string { return t.Format("2006-01-02") }

// windowMSExpr is one row's streaming window in milliseconds: the stamped
// stream wall time when the response streamed, else ollama's native
// eval_duration converted ns → ms (integer division, matching the column
// units).
const windowMSExpr = `CASE WHEN stream_ms > 0 THEN stream_ms ELSE eval_duration / 1000000 END`

// tpsGuardExpr gates a row's tok/s rate on a physically possible window: a
// 500 tok/s ceiling (output_tokens <= window_ms/2). 17% of stored rows carry
// a 1-58ms stream window because the upstream sends the whole body at once —
// one live row claims 2,222 output tokens in 2ms (1.1M tok/s). daily is
// permanent, so a wrong rate must never freeze into it: such rows add nothing
// to tps_sum/tps_n.
const tpsGuardExpr = `output_tokens > 0 AND ` + windowMSExpr + ` > 0 AND output_tokens <= ` + windowMSExpr + ` * 0.5`

// statusClassExpr buckets an event by HTTP status class. 429 keeps its own
// class — the dashboard reports rate limiting separately from other 4xx.
const statusClassExpr = `CASE
	WHEN status >= 200 AND status < 300 THEN '2xx'
	WHEN status >= 300 AND status < 400 THEN '3xx'
	WHEN status = 429 THEN '429'
	WHEN status >= 400 AND status < 500 THEN '4xx'
	WHEN status >= 500 THEN '5xx'
	ELSE 'other'
END`

// rollupDaySQL aggregates one local day of events into `daily`: one row per
// (day, model, key_id, status_class). model is categoryExpr — the exact label
// the usage view groups by — so by_model needs no event scan and needs no
// path column in the rollup. latency_n counts every row (so latency_sum/
// latency_n is AVG(latency_ms)); tps_n counts only the rows that survived the
// plausibility guard.
const rollupDaySQL = `INSERT INTO daily (
	day, model, key_id, status_class, requests, prompt_tokens, cached_tokens,
	output_tokens, latency_sum, latency_n, tps_sum, tps_n,
	tokens_saved, compressed_requests, compressed_prompt_tokens, pre_bytes, post_bytes,
	retries)
SELECT
	?, ` + categoryExpr + `, COALESCE(key_id, 0), ` + statusClassExpr + `,
	COUNT(*),
	COALESCE(SUM(prompt_tokens), 0),
	COALESCE(SUM(prompt_cached_tokens), 0),
	COALESCE(SUM(output_tokens), 0),
	COALESCE(SUM(latency_ms), 0),
	COUNT(*),
	COALESCE(SUM(CASE WHEN ` + tpsGuardExpr + ` THEN output_tokens / (` + windowMSExpr + ` / 1000.0) ELSE 0 END), 0),
	COALESCE(SUM(CASE WHEN ` + tpsGuardExpr + ` THEN 1 ELSE 0 END), 0),
	COALESCE(SUM(tokens_saved), 0),
	COALESCE(SUM(CASE WHEN compressed = 1 THEN 1 ELSE 0 END), 0),
	COALESCE(SUM(CASE WHEN compressed = 1 THEN prompt_tokens ELSE 0 END), 0),
	COALESCE(SUM(pre_bytes), 0),
	COALESCE(SUM(post_bytes), 0),
	COALESCE(SUM(CASE WHEN retry = 1 THEN 1 ELSE 0 END), 0)
FROM events
WHERE ts >= ? AND ts < ?
GROUP BY 2, 3, 4`

// RebuildDay recomputes one local day of `daily` from the event log. One
// transaction per day: DELETE then the derived INSERT, so a crash mid-way
// leaves the day absent rather than half-written, and a rerun fixes it. The
// function is idempotent — both statements derive from events, so building the
// same day twice leaves identical rows.
func (s *Store) RebuildDay(day string) error {
	start, err := time.ParseInLocation("2006-01-02", day, time.Local)
	if err != nil {
		return fmt.Errorf("rollup day %q: %w", day, err)
	}
	end := start.AddDate(0, 0, 1)
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.Exec(`DELETE FROM daily WHERE day = ?`, day); err != nil {
		return err
	}
	if _, err := tx.Exec(rollupDaySQL, day, start.UnixMilli(), end.UnixMilli()); err != nil {
		return err
	}
	return tx.Commit()
}

// DaysWithEvents lists every local day the event log covers, oldest first.
//
// It walks the calendar between the newest and oldest event and asks the ts
// index whether each day holds any row: one index seek per day instead of one
// strftime() per event. That matters because the backfill runs this before it
// builds anything — on a five-year log it is ~1.8k seeks (~0.4s) against 9.3M
// row-wise date conversions (~10x the cost of a whole day's rebuild), and it is
// what makes rollup_days_total appear seconds after boot instead of minutes.
func (s *Store) DaysWithEvents() ([]string, error) {
	var minTS, maxTS sql.NullInt64
	if err := s.db.QueryRow(`SELECT min(ts), max(ts) FROM events`).Scan(&minTS, &maxTS); err != nil {
		return nil, err
	}
	if !minTS.Valid || !maxTS.Valid {
		return nil, nil
	}
	var days []string
	last := time.UnixMilli(maxTS.Int64)
	for d := startOfLocalDay(minTS.Int64); !d.After(last); d = d.AddDate(0, 0, 1) {
		ok, err := s.dayHasEvents(d)
		if err != nil {
			return nil, err
		}
		if ok {
			days = append(days, localDay(d))
		}
	}
	return days, nil
}

// FirstEventDay returns the local day of the oldest event, or "" when the
// log is empty. SQLite answers min() from the ts index without a scan, so
// this is one seek — cheap enough for the activity handler to report the
// bound on every year view: the client must not walk navigation past the
// first year that has any history.
func (s *Store) FirstEventDay() (string, error) {
	var ts sql.NullInt64
	if err := s.db.QueryRow(`SELECT min(ts) FROM events`).Scan(&ts); err != nil {
		return "", err
	}
	if !ts.Valid {
		return "", nil
	}
	return localDay(time.UnixMilli(ts.Int64)), nil
}

// startOfLocalDay is midnight local for the day ts falls in.
func startOfLocalDay(ts int64) time.Time {
	t := time.UnixMilli(ts)
	return time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, time.Local)
}

// dayHasEvents asks the ts index whether a local day has any events.
func (s *Store) dayHasEvents(day time.Time) (bool, error) {
	var ok bool
	err := s.db.QueryRow(`SELECT EXISTS(SELECT 1 FROM events WHERE ts >= ? AND ts < ?)`,
		day.UnixMilli(), day.AddDate(0, 0, 1).UnixMilli()).Scan(&ok)
	return ok, err
}

// DayBuilt reports whether `daily` already holds rows for a local day. The
// background backfill uses it as its resume cursor: the database, not a
// process variable, says which days are done, so a kill at any point leaves a
// restart with nothing to remember.
func (s *Store) DayBuilt(day string) (bool, error) {
	var ok bool
	err := s.db.QueryRow(`SELECT EXISTS(SELECT 1 FROM daily WHERE day = ?)`, day).Scan(&ok)
	return ok, err
}

// DayStale reports whether a built day predates the retries column: its rows
// are there, but a counter the dashboard needs was never recorded in them. The
// background walk rebuilds such a day once - RebuildDay recomputes every
// column from the event log - after which it is fresh forever.
func (s *Store) DayStale(day string) (bool, error) {
	var ok bool
	err := s.db.QueryRow(`SELECT EXISTS(SELECT 1 FROM daily WHERE day = ? AND retries IS NULL)`, day).Scan(&ok)
	return ok, err
}

// RollupCounts reports how many days of history the event log covers (total)
// and how many have rows in `daily` (done). The backfill calls this once when
// it starts and once when it ends — the live counter in between is its own.
//
// History ends today. Rows stamped after local midnight (a skewed clock, a
// client-stamped ts) are not history and no writer owns them, so counting such
// a day in total would peg done below total forever — the dashboard's
// "building history" indicator would never hide.
func (s *Store) RollupCounts() (total, done int, err error) {
	days, err := s.DaysWithEvents()
	if err != nil {
		return 0, 0, err
	}
	today := localDay(time.Now())
	for _, d := range days {
		if d <= today {
			total++
		}
	}
	if err := s.db.QueryRow(`SELECT COUNT(DISTINCT day) FROM daily`).Scan(&done); err != nil {
		return total, 0, err
	}
	// A day with events always produces at least one rollup row, so done
	// cannot legitimately exceed total. Clamp: a row left behind by another
	// store copy must not make /stats report a negative "remaining".
	if done > total {
		done = total
	}
	return total, done, nil
}

// BackfillRollup rebuilds every day that has events, oldest first, and
// returns how many days it built. Synchronous and complete — the daemon does
// NOT call this at boot (it would block start on a multi-year store); the
// server runs Store days one at a time in the background instead, see
// Server.backfillRollup. Kept for a full rebuild on demand and for tests.
func (s *Store) BackfillRollup() (int, error) {
	days, err := s.DaysWithEvents()
	if err != nil {
		return 0, err
	}
	for i, d := range days {
		if err := s.RebuildDay(d); err != nil {
			return i, fmt.Errorf("rollup %s: %w", d, err)
		}
	}
	return len(days), nil
}

// ---------- metrics ----------

// categoryExpr is the usage-view label for an event row: chat requests
// show their model; the Ollama web tools ride the generic mirror with no
// model field and would otherwise vanish from per-model accounting (or
// show up as mysterious model-less calls). Those get per-path labels.
// Deriving at query time keeps the events schema untouched — path and
// model are already stored per row.
const categoryExpr = `CASE
	WHEN model != '' THEN model
	WHEN path = '/api/web_search' THEN 'web search'
	WHEN path = '/api/web_fetch' THEN 'web fetch'
	ELSE ''
END`

// Metrics is the aggregated data for the metrics dashboard. All slices are
// non-nil (empty [] not null) so JSON marshals cleanly for the frontend.
type Metrics struct {
	Totals      MetricsTotals      `json:"totals"`
	Statuses    []MetricsStatus    `json:"statuses"`
	ByModel     []MetricsByModel   `json:"by_model"` // category rows: models + 'web search'/'web fetch'
	ByKey       []MetricsByKey     `json:"by_key"`
	ByDay       []MetricsByDay     `json:"by_day"`
	Compression CompressionTotals  `json:"compression"`
}

type MetricsTotals struct {
	Requests     int64   `json:"requests"`
	PromptTokens int64   `json:"prompt_tokens"`
	OutputTokens int64   `json:"output_tokens"`
	AvgLatencyMs float64 `json:"avg_latency_ms"`
	AvgTokPerSec float64 `json:"avg_tps"` // aggregate: output tokens / streamed seconds
	ErrorRate    float64 `json:"error_rate"`
}

type MetricsStatus struct {
	Label string `json:"label"`
	Count int64  `json:"count"`
}

type MetricsByModel struct {
	Model        string  `json:"model"`
	Count        int64   `json:"count"`
	PromptTokens int64   `json:"prompt_tokens"`
	OutputTokens int64   `json:"output_tokens"`
	AvgLatencyMs float64 `json:"avg_latency_ms"`
	AvgTokPerSec float64 `json:"avg_tps"` // aggregate: output tokens / streamed seconds
}

type MetricsByKey struct {
	KeyID        int64   `json:"key_id"`
	KeyName      string  `json:"key_name"`
	Count        int64   `json:"count"`
	PromptTokens int64   `json:"prompt_tokens"`
	OutputTokens int64   `json:"output_tokens"`
	AvgLatencyMs float64 `json:"avg_latency_ms"`
	AvgTokPerSec float64 `json:"avg_tps"` // aggregate: output tokens / streamed seconds
}

type MetricsByDay struct {
	Bucket       string `json:"bucket"`
	Count        int64  `json:"count"`
	PromptTokens int64  `json:"prompt_tokens"`
	OutputTokens int64  `json:"output_tokens"`
	TokensSaved  int64  `json:"tokens_saved"`
}

// CompressionTotals is the aggregate compression ROI block in Metrics.
type CompressionTotals struct {
	CompressedRequests int64 `json:"compressed_requests"`
	TokensSaved         int64 `json:"tokens_saved"`
	PromptTokens        int64 `json:"prompt_tokens"`
	PreBytes            int64 `json:"pre_bytes"`
	PostBytes           int64 `json:"post_bytes"`
}

// scanRows iterates rows, calling scan for each row, and appending the
// result to a slice. Closes rows on error and after the loop. Returns
// the collected slice or the first scan/query error.
// ponytail: ceiling — each Metrics query scans a different struct, so
// the scan callback handles the per-type field mapping.
func scanRows[T any](rows *sql.Rows, scan func(*sql.Rows) (T, error)) ([]T, error) {
	defer rows.Close()
	// Start non-nil: an empty result must serialize as [] not null. Caught
	// on the 2026-11-07 metrics fix — a zero-event window returned
	// "statuses": null, breaking the dashboard's array handling.
	out := []T{}
	for rows.Next() {
		v, err := scan(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, rows.Err()
}

// avgTPSExpr is the aggregate tok/s expression over a column prefix ("" for
// the plain events table, "e." for the by_key join). Per-request rate over
// rows that CAN derive one, averaged (NULLs excluded by AVG) — mirrors the
// avg_latency_ms semantics. Seconds per row: stream_ms when stamped
// (streaming wall time), else ollama's native eval_duration (ns → s, the
// /api/chat non-streamed shape). Per-request averaging matters: a
// SUM(tokens)/SUM(seconds) aggregate explodes when legacy rows carry tokens
// but no timing (measured 4.4M tok/s against the live store — 10k old rows
// with zero streamed seconds pooled into one ratio).
func avgTPSExpr(prefix string) string {
	return `COALESCE(AVG(CASE
	   WHEN ` + prefix + `stream_ms > 0 THEN ` + prefix + `output_tokens / (` + prefix + `stream_ms / 1000.0)
	   WHEN ` + prefix + `eval_duration > 0 THEN ` + prefix + `output_tokens / (` + prefix + `eval_duration / 1000000000.0)
	   ELSE NULL END), 0)`
}

// metricsDailyMinHours is the shortest window served from `daily`. Below it
// the dashboard wants minute (<=1h) and hourly (<=24h) buckets, which a
// per-day table cannot produce, so the event-log query keeps those windows.
// 0 (all-time) is served from daily: that is exactly the window whose raw
// scan cost 10.5s per call at one year of data.
const metricsDailyMinHours = 48

// dailyWhere builds the `daily` day-window predicate for a column (pass "d.day"
// when the query joins another table). Day granularity is the point of the
// table: the window starts on the local day that contains now-hours, and that
// partially-covered day is dropped rather than counted whole — so a 168h
// window means exactly seven days plus today, the same span the event-log
// query covered.
func dailyWhere(hours int, col string) (string, []any) {
	if hours <= 0 {
		return "", nil
	}
	now := time.Now()
	from := localDay(now.Add(-time.Duration(hours) * time.Hour))
	return col + " > ? AND " + col + " <= ?", []any{from, localDay(now)}
}

// whereClause joins non-empty predicates into a WHERE clause, so one query
// builder serves the windowed and the all-time forms.
func whereClause(conds ...string) string {
	parts := make([]string, 0, len(conds))
	for _, c := range conds {
		if c != "" {
			parts = append(parts, c)
		}
	}
	if len(parts) == 0 {
		return ""
	}
	return " WHERE " + strings.Join(parts, " AND ")
}

// Metrics returns aggregated event data for the metrics dashboard. hours
// controls the time window for all queries (0 = all-time). Bucket size for
// by_day adapts: minute for ≤1h, hourly for ≤24h, daily otherwise.
//
// Windows of metricsDailyMinHours or more are answered from `daily` (one row
// per day/model/key/status, so cost is independent of how far back the window
// reaches); shorter windows keep the event-log query for their sub-day
// buckets. events remains the source of truth for both.
func (s *Store) Metrics(hours int) (*Metrics, error) {
	if hours == 0 || hours >= metricsDailyMinHours {
		return s.metricsDaily(hours)
	}
	m := &Metrics{
		Statuses: []MetricsStatus{},
		ByModel:  []MetricsByModel{},
		ByKey:    []MetricsByKey{},
		ByDay:    []MetricsByDay{},
	}

	// Time filter: hours > 0 limits to the last N hours; 0 = all-time
	// (ts >= 0 matches all rows). ponytail: trivial filter on a small table.
	since := int64(0)
	if hours > 0 {
		since = time.Now().Add(-time.Duration(hours) * time.Hour).UnixMilli()
	}

	// Bucket format for by_day: minutes for ≤1h, hourly for ≤24h, daily otherwise.
	bucketFmt := "'%Y-%m-%d'"
	switch {
	case hours <= 1:
		bucketFmt = "'%Y-%m-%d %H:%M'"
	case hours <= 24:
		bucketFmt = "'%Y-%m-%d %H:00'"
	}

	// Totals — single row, single round-trip.
	if err := s.db.QueryRow(`SELECT
		COUNT(*),
		COALESCE(SUM(prompt_tokens), 0),
		COALESCE(SUM(output_tokens), 0),
		COALESCE(AVG(latency_ms), 0),
		` + avgTPSExpr("") + `,
		CASE WHEN COUNT(*) > 0 THEN CAST(SUM(CASE WHEN status >= 400 THEN 1 ELSE 0 END) AS REAL) / COUNT(*) ELSE 0 END
		FROM events WHERE ts >= ?`, since).Scan(
		&m.Totals.Requests, &m.Totals.PromptTokens, &m.Totals.OutputTokens,
		&m.Totals.AvgLatencyMs, &m.Totals.AvgTokPerSec, &m.Totals.ErrorRate,
	); err != nil {
		return nil, err
	}

	rows, err := s.db.Query(`SELECT `+statusClassExpr+`, COUNT(*)
		FROM events WHERE ts >= ? GROUP BY 1 ORDER BY 2 DESC`, since)
	if err != nil {
		return nil, err
	}
	if m.Statuses, err = scanRows(rows, func(r *sql.Rows) (MetricsStatus, error) {
		var st MetricsStatus
		return st, r.Scan(&st.Label, &st.Count)
	}); err != nil {
		return nil, err
	}

	// By-category rows: models plus the labeled mirror endpoints. Wrapped in
	// a subquery so GROUP BY and the label filter see the same expression.
	rows, err = s.db.Query(`SELECT label, COUNT(*),
		COALESCE(SUM(prompt_tokens), 0), COALESCE(SUM(output_tokens), 0),
		COALESCE(AVG(latency_ms), 0), ` + avgTPSExpr("") + `
		FROM (SELECT ` + categoryExpr + ` AS label, prompt_tokens, output_tokens, latency_ms,
		      stream_ms, eval_duration
		      FROM events WHERE ts >= ?)
		WHERE label != '' GROUP BY label ORDER BY COUNT(*) DESC`, since)
	if err != nil {
		return nil, err
	}
	if m.ByModel, err = scanRows(rows, func(r *sql.Rows) (MetricsByModel, error) {
		var bm MetricsByModel
		return bm, r.Scan(&bm.Model, &bm.Count, &bm.PromptTokens, &bm.OutputTokens, &bm.AvgLatencyMs, &bm.AvgTokPerSec)
	}); err != nil {
		return nil, err
	}

	rows, err = s.db.Query(`SELECT e.key_id,
		COALESCE(NULLIF(k.name, ''), 'key ' || e.key_id),
		COUNT(*), COALESCE(SUM(e.prompt_tokens), 0), COALESCE(SUM(e.output_tokens), 0),
		COALESCE(AVG(e.latency_ms), 0), ` + avgTPSExpr("e.") + `
		FROM events e LEFT JOIN keys k ON e.key_id = k.id
		WHERE e.key_id IS NOT NULL AND e.ts >= ?
		GROUP BY e.key_id ORDER BY COUNT(*) DESC`, since)
	if err != nil {
		return nil, err
	}
	if m.ByKey, err = scanRows(rows, func(r *sql.Rows) (MetricsByKey, error) {
		var bk MetricsByKey
		return bk, r.Scan(&bk.KeyID, &bk.KeyName, &bk.Count, &bk.PromptTokens, &bk.OutputTokens, &bk.AvgLatencyMs, &bk.AvgTokPerSec)
	}); err != nil {
		return nil, err
	}

	rows, err = s.db.Query(`SELECT
		strftime(` + bucketFmt + `, ts/1000, 'unixepoch', 'localtime'),
		COUNT(*), COALESCE(SUM(prompt_tokens), 0), COALESCE(SUM(output_tokens), 0),
		COALESCE(SUM(tokens_saved), 0)
		FROM events WHERE ts >= ? GROUP BY 1 ORDER BY 1`, since)
	if err != nil {
		return nil, err
	}
	if m.ByDay, err = scanRows(rows, func(r *sql.Rows) (MetricsByDay, error) {
		var bd MetricsByDay
		return bd, r.Scan(&bd.Bucket, &bd.Count, &bd.PromptTokens, &bd.OutputTokens, &bd.TokensSaved)
	}); err != nil {
		return nil, err
	}

	// Compression totals — single row, single round-trip.
	if err := s.db.QueryRow(`SELECT
		COALESCE(SUM(CASE WHEN compressed = 1 THEN 1 ELSE 0 END), 0),
		COALESCE(SUM(tokens_saved), 0),
		COALESCE(SUM(CASE WHEN compressed = 1 THEN prompt_tokens ELSE 0 END), 0),
		COALESCE(SUM(pre_bytes), 0),
		COALESCE(SUM(post_bytes), 0)
		FROM events WHERE ts >= ?`, since).Scan(
		&m.Compression.CompressedRequests, &m.Compression.TokensSaved,
		&m.Compression.PromptTokens,
		&m.Compression.PreBytes, &m.Compression.PostBytes,
	); err != nil {
		return nil, err
	}

	return m, nil
}

// metricsDaily answers Metrics from the `daily` rollup. Same payload as the
// event-log path — the compression block and by_day's tokens_saved included,
// which is why those aggregates are carried in the rollup — but the cost is
// the number of rollup rows, not the number of requests.
func (s *Store) metricsDaily(hours int) (*Metrics, error) {
	m := &Metrics{
		Statuses: []MetricsStatus{},
		ByModel:  []MetricsByModel{},
		ByKey:    []MetricsByKey{},
		ByDay:    []MetricsByDay{},
	}
	win, winArgs := dailyWhere(hours, "day")

	// Averages are ratio-of-sums: latency_sum/latency_n is exactly
	// AVG(latency_ms), tps_sum/tps_n the mean of the guarded per-request
	// rates. Error rate counts 429/4xx/5xx against every request, matching
	// the events path's status >= 400.
	if err := s.db.QueryRow(`SELECT
		COALESCE(SUM(requests), 0),
		COALESCE(SUM(prompt_tokens), 0),
		COALESCE(SUM(output_tokens), 0),
		CASE WHEN SUM(latency_n) > 0 THEN CAST(SUM(latency_sum) AS REAL) / SUM(latency_n) ELSE 0 END,
		CASE WHEN SUM(tps_n) > 0 THEN SUM(tps_sum) / SUM(tps_n) ELSE 0 END,
		CASE WHEN SUM(requests) > 0 THEN CAST(SUM(CASE WHEN status_class IN ('429', '4xx', '5xx') THEN requests ELSE 0 END) AS REAL) / SUM(requests) ELSE 0 END
		FROM daily`+whereClause(win), winArgs...).Scan(
		&m.Totals.Requests, &m.Totals.PromptTokens, &m.Totals.OutputTokens,
		&m.Totals.AvgLatencyMs, &m.Totals.AvgTokPerSec, &m.Totals.ErrorRate,
	); err != nil {
		return nil, err
	}

	rows, err := s.db.Query(`SELECT status_class, SUM(requests) FROM daily`+
		whereClause(win)+` GROUP BY 1 ORDER BY 2 DESC`, winArgs...)
	if err != nil {
		return nil, err
	}
	if m.Statuses, err = scanRows(rows, func(r *sql.Rows) (MetricsStatus, error) {
		var st MetricsStatus
		return st, r.Scan(&st.Label, &st.Count)
	}); err != nil {
		return nil, err
	}

	rows, err = s.db.Query(`SELECT model,
		SUM(requests), COALESCE(SUM(prompt_tokens), 0), COALESCE(SUM(output_tokens), 0),
		CASE WHEN SUM(latency_n) > 0 THEN CAST(SUM(latency_sum) AS REAL) / SUM(latency_n) ELSE 0 END,
		CASE WHEN SUM(tps_n) > 0 THEN SUM(tps_sum) / SUM(tps_n) ELSE 0 END
		FROM daily`+whereClause(win, "model != ''")+
		` GROUP BY model ORDER BY SUM(requests) DESC`, winArgs...)
	if err != nil {
		return nil, err
	}
	if m.ByModel, err = scanRows(rows, func(r *sql.Rows) (MetricsByModel, error) {
		var bm MetricsByModel
		return bm, r.Scan(&bm.Model, &bm.Count, &bm.PromptTokens, &bm.OutputTokens, &bm.AvgLatencyMs, &bm.AvgTokPerSec)
	}); err != nil {
		return nil, err
	}

	keyWin, keyArgs := dailyWhere(hours, "d.day")
	rows, err = s.db.Query(`SELECT d.key_id,
		COALESCE(NULLIF(k.name, ''), 'key ' || d.key_id),
		SUM(d.requests), COALESCE(SUM(d.prompt_tokens), 0), COALESCE(SUM(d.output_tokens), 0),
		CASE WHEN SUM(d.latency_n) > 0 THEN CAST(SUM(d.latency_sum) AS REAL) / SUM(d.latency_n) ELSE 0 END,
		CASE WHEN SUM(d.tps_n) > 0 THEN SUM(d.tps_sum) / SUM(d.tps_n) ELSE 0 END
		FROM daily d LEFT JOIN keys k ON d.key_id = k.id`+
		whereClause(keyWin, "d.key_id != 0")+
		` GROUP BY d.key_id ORDER BY SUM(d.requests) DESC`, keyArgs...)
	if err != nil {
		return nil, err
	}
	if m.ByKey, err = scanRows(rows, func(r *sql.Rows) (MetricsByKey, error) {
		var bk MetricsByKey
		return bk, r.Scan(&bk.KeyID, &bk.KeyName, &bk.Count, &bk.PromptTokens, &bk.OutputTokens, &bk.AvgLatencyMs, &bk.AvgTokPerSec)
	}); err != nil {
		return nil, err
	}

	rows, err = s.db.Query(`SELECT day,
		SUM(requests), COALESCE(SUM(prompt_tokens), 0), COALESCE(SUM(output_tokens), 0),
		COALESCE(SUM(tokens_saved), 0)
		FROM daily`+whereClause(win)+` GROUP BY day ORDER BY day`, winArgs...)
	if err != nil {
		return nil, err
	}
	if m.ByDay, err = scanRows(rows, func(r *sql.Rows) (MetricsByDay, error) {
		var bd MetricsByDay
		return bd, r.Scan(&bd.Bucket, &bd.Count, &bd.PromptTokens, &bd.OutputTokens, &bd.TokensSaved)
	}); err != nil {
		return nil, err
	}

	if err := s.db.QueryRow(`SELECT
		COALESCE(SUM(compressed_requests), 0),
		COALESCE(SUM(tokens_saved), 0),
		COALESCE(SUM(compressed_prompt_tokens), 0),
		COALESCE(SUM(pre_bytes), 0),
		COALESCE(SUM(post_bytes), 0)
		FROM daily`+whereClause(win), winArgs...).Scan(
		&m.Compression.CompressedRequests, &m.Compression.TokensSaved,
		&m.Compression.PromptTokens,
		&m.Compression.PreBytes, &m.Compression.PostBytes,
	); err != nil {
		return nil, err
	}

	return m, nil
}

// MonthTokens returns month-scoped (day, model) token sums from the `daily`
// rollup — which is itself the durable request record distilled from events
// (ts/model/tokens per request, streaming backfill included). Local month
// window, same as the activity grid; rows ordered by day then model.
//
// The model filter keeps the mirror-endpoint labels out: daily.model is the
// category label, so 'web search'/'web fetch' rows would otherwise show up as
// models on the cost card. The token filter drops them for free, and the row
// with no model and no labels stays excluded exactly as before.
func (s *Store) MonthTokens(year, month int) ([]TokenRow, error) {
	first := time.Date(year, time.Month(month), 1, 0, 0, 0, 0, time.Local)
	rows, err := s.db.Query(`SELECT
		day,
		model,
		COALESCE(SUM(prompt_tokens), 0),
		COALESCE(SUM(cached_tokens), 0),
		COALESCE(SUM(output_tokens), 0)
		FROM daily
		WHERE day >= ? AND day < ? AND model != ''
		  AND (prompt_tokens > 0 OR output_tokens > 0)
		GROUP BY day, model ORDER BY day`,
		localDay(first), localDay(first.AddDate(0, 1, 0)))
	if err != nil {
		return nil, err
	}
	return scanRows(rows, func(r *sql.Rows) (TokenRow, error) {
		var t TokenRow
		return t, r.Scan(&t.Day, &t.Model, &t.PromptTokens, &t.CachedTokens, &t.OutputTokens)
	})
}

// ActivityDay is one day's usage for the activity grid: request count,
// token totals and the distinct categories hit that day (models plus the
// labeled mirror endpoints, e.g. 'web search').
type ActivityDay struct {
	Date         string `json:"date"` // YYYY-MM-DD (server-local)
	Count        int64  `json:"count"`
	PromptTokens int64  `json:"prompt_tokens"`
	OutputTokens int64  `json:"output_tokens"`
	Models       string `json:"models"` // comma-separated, '' when only unlabeled rows
}

// ActivityMonth is one month of grid data for /admin/activity?month=YYYY-MM.
type ActivityMonth struct {
	Month string        `json:"month"` // YYYY-MM (echoed from the request)
	Total int64         `json:"total"` // month-scoped request total
	Days  []ActivityDay `json:"days"`  // days of the month that have events
}

// DailyActivity returns per-day usage for the activity grid. days limits
// the window (default 365). Days without events are simply absent — the
// UI fills empty cells from the date range, not from rows.
func (s *Store) DailyActivity(days int) ([]ActivityDay, error) {
	if days <= 0 {
		days = 365
	}
	// Local midnight of the first day in the window: Truncate(24h) would
	// snap to a UTC-epoch boundary (e.g. 07:00 local for UTC+7) and leak
	// ~17h of the day before the window start into the first bucket.
	n := time.Now().AddDate(0, 0, -(days - 1))
	since := time.Date(n.Year(), n.Month(), n.Day(), 0, 0, 0, 0, time.Local)
	return s.ActivityBetween(since, time.Now())
}

// ActivityBetween returns per-day usage for [from, to) in server-local
// time, read from the `daily` rollup. Rows are ordered oldest first; days
// without events are absent.
func (s *Store) ActivityBetween(from, to time.Time) ([]ActivityDay, error) {
	fromDay := localDay(from)
	endDay := localDay(to)
	// [from, to) in local-day terms: when `to` sits on local midnight that day
	// itself is outside the window, otherwise the current day is included
	// (DailyActivity passes now, mid-day, as `to`).
	if mid := time.Date(to.Year(), to.Month(), to.Day(), 0, 0, 0, 0, time.Local); to.Equal(mid) {
		endDay = localDay(to.AddDate(0, 0, -1))
	}
	rows, err := s.db.Query(`SELECT
		day,
		COALESCE(SUM(requests), 0),
		COALESCE(SUM(prompt_tokens), 0),
		COALESCE(SUM(output_tokens), 0),
		COALESCE(GROUP_CONCAT(DISTINCT NULLIF(model, '')), '')
		FROM daily WHERE day >= ? AND day <= ?
		GROUP BY day ORDER BY day`, fromDay, endDay)
	if err != nil {
		return nil, err
	}
	return scanRows(rows, func(r *sql.Rows) (ActivityDay, error) {
		var a ActivityDay
		return a, r.Scan(&a.Date, &a.Count, &a.PromptTokens, &a.OutputTokens, &a.Models)
	})
}

// MonthlyActivity returns one calendar month's grid data: the day rows and
// the month-scoped total. Months with no events come back as an empty
// Days slice with Total 0 — a clean empty grid, not an error.
func (s *Store) MonthlyActivity(year, month int) (ActivityMonth, error) {
	// Local midnight of the 1st, and local midnight of the 1st of the month
	// after — [first, first.AddDate(0,1,0)) is the full month in any TZ.
	first := time.Date(year, time.Month(month), 1, 0, 0, 0, 0, time.Local)
	days, err := s.ActivityBetween(first, first.AddDate(0, 1, 0))
	if err != nil {
		return ActivityMonth{}, err
	}
	if days == nil {
		days = []ActivityDay{}
	}
	var total int64
	for _, d := range days {
		total += d.Count
	}
	return ActivityMonth{
		Month: first.Format("2006-01"),
		Total: total,
		Days:  days,
	}, nil
}