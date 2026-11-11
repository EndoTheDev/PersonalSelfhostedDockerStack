package proxy

import (
	"strconv"
	"strings"
	"testing"
	"time"
)

// referenceCounters is the hydration source this card replaced: the per-event
// aggregate over the whole `events` table. It stays here, in the test, as the
// oracle the daily-backed counters must match to the last row - production no
// longer scans the log to answer /stats.
func referenceCounters(t *testing.T, s *Store) Totals {
	t.Helper()
	var got Totals
	err := s.db.QueryRow(`SELECT
		COUNT(*),
		COALESCE(SUM(CASE WHEN status >= 200 AND status < 300 THEN 1 ELSE 0 END), 0),
		COALESCE(SUM(CASE WHEN status = 429 THEN 1 ELSE 0 END), 0),
		COALESCE(SUM(CASE WHEN status >= 500 THEN 1 ELSE 0 END), 0),
		COALESCE(SUM(CASE WHEN retry = 1 THEN 1 ELSE 0 END), 0),
		COALESCE(SUM(CASE WHEN compressed = 1 THEN 1 ELSE 0 END), 0),
		COALESCE(SUM(tokens_saved), 0)
		FROM events`).Scan(&got.Total, &got.OK, &got.Rate429, &got.Server5xx,
		&got.Retries, &got.CompressedReqs, &got.TokensSaved)
	if err != nil {
		t.Fatalf("reference event aggregate: %v", err)
	}
	return got
}

// sameCounters fails with both blocks printed, so the message names the counter
// that drifted.
func sameCounters(t *testing.T, got, want Totals) {
	t.Helper()
	if got != want {
		t.Fatalf("counters = %s, want the event-log aggregate %s", summary(got), summary(want))
	}
}

// statsServer is the minimal Server the counter hydration touches: a store, the
// atomics, and a pool (hydrateStats maps the recent events onto pool indexes).
func statsServer(t *testing.T, s *Store) *Server {
	t.Helper()
	pool, err := loadPool(s)
	if err != nil {
		t.Fatalf("load pool: %v", err)
	}
	return &Server{store: s, st: newStats(16), pool: pool}
}

// seedStatsStore fills a store with every shape the counters care about, over
// three old days: 2xx, 4xx, 429, 5xx, one request that never got a key (status
// 0, no key), retried rows, and compressed rows with saved tokens.
func seedStatsStore(t *testing.T) *Store {
	t.Helper()
	s := mustStore(t)
	days := make([]time.Time, 0, 3)
	for _, n := range []int{9, 8, 7} {
		_, at := oldDay(n)
		days = append(days, at)
	}
	at := func(i, hour int) int64 {
		return days[i].Add(time.Duration(hour) * time.Hour).UnixMilli()
	}
	key := int64(1)
	insert := func(e Event) {
		t.Helper()
		if _, err := s.InsertEvent(e); err != nil {
			t.Fatalf("insert event: %v", err)
		}
	}
	insert(Event{TS: at(0, 1), KeyID: &key, Method: "POST", Path: "/api/chat", Status: 200,
		LatencyMs: 12, Model: "glm-5.3", PromptTokens: 100, OutputTokens: 20})
	insert(Event{TS: at(0, 2), KeyID: &key, Method: "POST", Path: "/api/chat", Status: 201,
		LatencyMs: 9, Model: "glm-5.3"})
	insert(Event{TS: at(0, 3), Method: "POST", Path: "/api/chat", Status: 0}) // all keys cooling
	insert(Event{TS: at(1, 1), KeyID: &key, Method: "POST", Path: "/api/chat", Status: 429, Retry: 1})
	insert(Event{TS: at(1, 2), KeyID: &key, Method: "POST", Path: "/api/chat", Status: 503, Retry: 1})
	insert(Event{TS: at(1, 3), KeyID: &key, Method: "POST", Path: "/api/chat", Status: 404})
	insert(Event{TS: at(2, 1), KeyID: &key, Method: "POST", Path: "/api/chat", Status: 200,
		Compressed: true, PreBytes: 4000, PostBytes: 1000, TokensSaved: 750})
	insert(Event{TS: at(2, 2), KeyID: &key, Method: "POST", Path: "/api/chat", Status: 200,
		Compressed: true, PreBytes: 800, PostBytes: 200, TokensSaved: 150})
	insert(Event{TS: at(2, 3), KeyID: &key, Method: "GET", Path: "/api/tags", Status: 200})
	return s
}

// summary renders a Totals block for failure messages.
func summary(t Totals) string {
	return "total=" + strconv.FormatInt(t.Total, 10) +
		" ok=" + strconv.FormatInt(t.OK, 10) +
		" rate_429=" + strconv.FormatInt(t.Rate429, 10) +
		" server_5xx=" + strconv.FormatInt(t.Server5xx, 10) +
		" retries=" + strconv.FormatInt(t.Retries, 10) +
		" compressed=" + strconv.FormatInt(t.CompressedReqs, 10) +
		" saved=" + strconv.FormatInt(t.TokensSaved, 10)
}

// countersOf projects the /stats payload onto the Totals block, so the test
// asserts on the exact fields the dashboard reads.
func countersOf(s StatsSnapshot) Totals {
	return Totals{
		Total:          s.Total,
		OK:             s.OK,
		Rate429:        s.Rate429,
		Server5xx:      s.Server5xx,
		Retries:        s.Retries,
		CompressedReqs: s.CompressedReqs,
		TokensSaved:    s.TokensSaved,
	}
}

// TestStatsTotalsMatchesEventScan pins the daily-backed counters to the numbers
// the old per-event aggregate produced: total, ok, 429, 5xx, retries, compressed
// requests, tokens saved.
func TestStatsTotalsMatchesEventScan(t *testing.T) {
	s := seedStatsStore(t)
	mustRollup(t, s) // Store.BackfillRollup: build every day the log covers

	want := referenceCounters(t, s)
	const wantBlock = "total=9 ok=5 rate_429=1 server_5xx=1 retries=2 compressed=2 saved=900"
	if got := summary(want); got != wantBlock {
		t.Fatalf("seed sanity: event-log aggregate = %s, want %s", got, wantBlock)
	}
	got, err := s.StatsTotals()
	if err != nil {
		t.Fatalf("StatsTotals: %v", err)
	}
	sameCounters(t, got, want)
}

// TestHydrateStatsMatchesEventScan: what /stats shows after a restart is the old
// scan's numbers, read from `daily`.
func TestHydrateStatsMatchesEventScan(t *testing.T) {
	s := seedStatsStore(t)
	mustRollup(t, s)
	want := referenceCounters(t, s)

	srv := statsServer(t, s)
	if err := srv.hydrateStats(); err != nil {
		t.Fatalf("hydrateStats: %v", err)
	}
	sameCounters(t, countersOf(srv.Snapshot().Stats), want)
}

// TestStatsTotalsReadsOnlyTheRollup: the boot query must not touch `events` at
// all - that is the whole point of the card. A plan that scans the log fails
// here before any timing measurement does.
func TestStatsTotalsReadsOnlyTheRollup(t *testing.T) {
	s := mustStore(t)
	rows, err := s.db.Query(`EXPLAIN QUERY PLAN ` + statsTotalsSQL)
	if err != nil {
		t.Fatalf("explain: %v", err)
	}
	defer rows.Close()
	var details []string
	for rows.Next() {
		var id, parent, notused int
		var detail string
		if err := rows.Scan(&id, &parent, &notused, &detail); err != nil {
			t.Fatalf("scan plan: %v", err)
		}
		details = append(details, detail)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("plan rows: %v", err)
	}
	if len(details) == 0 {
		t.Fatal("EXPLAIN QUERY PLAN returned no steps")
	}
	plan := strings.Join(details, " | ")
	if strings.Contains(plan, "events") {
		t.Fatalf("counter query reads the event log: %s", plan)
	}
	if !strings.Contains(plan, "daily") {
		t.Fatalf("counter query does not read daily: %s", plan)
	}
}

// TestBackfillRollupRebuildsDaysWithoutRetries: a store whose daily rows were
// built before the retries column existed reports 0 retries. The background walk
// must rebuild those days once (stale, not fresh) and the counters must match the
// event log exactly afterwards, without a second boot.
func TestBackfillRollupRebuildsDaysWithoutRetries(t *testing.T) {
	s := seedStatsStore(t)
	mustRollup(t, s)
	// Reach into the pre-change state: the migration added the column, but the
	// rows on disk predate it.
	if _, err := s.db.Exec(`UPDATE daily SET retries = NULL`); err != nil {
		t.Fatalf("blank retries: %v", err)
	}
	want := referenceCounters(t, s)

	stale, err := s.StatsTotals()
	if err != nil {
		t.Fatalf("StatsTotals before the rebuild: %v", err)
	}
	if stale.Retries != 0 {
		t.Fatalf("stale days reported retries=%d, want 0 (nothing recorded)", stale.Retries)
	}
	if stale.Total != want.Total || stale.OK != want.OK || stale.Server5xx != want.Server5xx {
		t.Fatalf("stale days lost a counter daily already carried: %s vs %s", summary(stale), summary(want))
	}

	srv := statsServer(t, s)
	if built := backfillDays(t, srv); len(built) != 3 {
		t.Fatalf("built %v, want the three stale days rebuilt", built)
	}

	after, err := s.StatsTotals()
	if err != nil {
		t.Fatalf("StatsTotals after the rebuild: %v", err)
	}
	sameCounters(t, after, want)
	if got := srv.st.retries.Load(); got != want.Retries {
		t.Fatalf("published retries = %d, want %d", got, want.Retries)
	}
	if got := srv.st.total.Load(); got != want.Total {
		t.Fatalf("published total = %d, want %d", got, want.Total)
	}
}

// TestBackfillRollupLeavesFreshDays: the stale check must not turn the resume
// cursor into a full rebuild - a fresh day is still skipped, and the counters are
// still published.
func TestBackfillRollupLeavesFreshDays(t *testing.T) {
	s := seedStatsStore(t)
	mustRollup(t, s)
	srv := statsServer(t, s)
	if built := backfillDays(t, srv); len(built) != 0 {
		t.Fatalf("second pass rebuilt %v, want nothing (every day is fresh)", built)
	}
	if got := srv.st.total.Load(); got != 9 {
		t.Fatalf("published total = %d, want 9", got)
	}
}

// TestStatsCountersCoverFutureStampedEvents: the counters come from `daily`, so a
// request stamped after local midnight (a skewed clock) must land in a bucket or
// /stats under-reports it for good. The ticker's day set covers tomorrow for
// exactly that row - the backfill never builds a day after today.
func TestStatsCountersCoverFutureStampedEvents(t *testing.T) {
	s := mustStore(t)
	tomorrow := time.Now().AddDate(0, 0, 1)
	at := time.Date(tomorrow.Year(), tomorrow.Month(), tomorrow.Day(), 0, 30, 0, 0, time.Local)
	key := int64(1)
	if _, err := s.InsertEvent(Event{TS: at.UnixMilli(), KeyID: &key, Method: "POST",
		Path: "/api/chat", Status: 200}); err != nil {
		t.Fatalf("insert future event: %v", err)
	}
	want := referenceCounters(t, s)
	if want.Total != 1 || want.OK != 1 {
		t.Fatalf("seed sanity: event-log aggregate = %s, want total=1 ok=1", summary(want))
	}

	srv := statsServer(t, s)
	srv.rollupRecent() // one ticker tick
	srv.refreshStats()

	if ok, err := s.DayBuilt(localDay(tomorrow)); err != nil || !ok {
		t.Fatalf("ticker never built tomorrow's bucket (err=%v)", err)
	}
	sameCounters(t, countersOf(srv.Snapshot().Stats), want)
}
