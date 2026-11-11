package proxy

import (
	"database/sql"
	"math"
	"slices"
	"testing"
	"time"
)

// dailyDump renders every rollup row for one day as a string so two builds can
// be compared field by field. || keeps SQLite's text rendering of each column,
// which is what makes a value-level difference show up as a diff.
func dailyDump(t *testing.T, s *Store, day string) []string {
	t.Helper()
	rows, err := s.db.Query(`SELECT day||'|'||model||'|'||key_id||'|'||status_class||'|'||requests||'|'||
		prompt_tokens||'|'||cached_tokens||'|'||output_tokens||'|'||latency_sum||'|'||latency_n||'|'||
		tps_sum||'|'||tps_n||'|'||tokens_saved||'|'||compressed_requests||'|'||compressed_prompt_tokens||'|'||
		pre_bytes||'|'||post_bytes||'|'||COALESCE(retries, -1)
		FROM daily WHERE day = ? ORDER BY model, key_id, status_class`, day)
	if err != nil {
		t.Fatalf("dump daily: %v", err)
	}
	out, err := scanRows(rows, func(r *sql.Rows) (string, error) {
		var line string
		return line, r.Scan(&line)
	})
	if err != nil {
		t.Fatalf("dump daily: %v", err)
	}
	return out
}

// TestRollupDayIdempotent: the rebuild is a projection of the event log, so
// running it twice for one day must leave identical rows. Readers depend on
// this — the ticker rebuilds today and yesterday every 60s.
func TestRollupDayIdempotent(t *testing.T) {
	s := mustStore(t)
	base := time.Now().AddDate(0, 0, -3)
	day := localDay(base)
	midnight := time.Date(base.Year(), base.Month(), base.Day(), 0, 0, 0, 0, time.Local)

	seedEvent(t, s, midnight.Add(10*time.Minute).UnixMilli(), "/api/chat", "glm-5.3", 100, 50)
	seedEvent(t, s, midnight.Add(20*time.Minute).UnixMilli(), "/api/chat", "glm-5.3", 10, 5)
	seedEvent(t, s, midnight.Add(21*time.Minute).UnixMilli(), "/api/chat", "glm-5.3-flash", 1, 1)
	seedEvent(t, s, midnight.Add(22*time.Minute).UnixMilli(), "/api/web_search", "", 0, 0)

	if err := s.RebuildDay(day); err != nil {
		t.Fatalf("first rebuild: %v", err)
	}
	first := dailyDump(t, s, day)
	// glm-5.3 (2 events), glm-5.3-flash, web search: one row each.
	if len(first) != 3 {
		t.Fatalf("want 3 rollup rows, got %d: %v", len(first), first)
	}

	if err := s.RebuildDay(day); err != nil {
		t.Fatalf("second rebuild: %v", err)
	}
	second := dailyDump(t, s, day)
	if len(second) != len(first) {
		t.Fatalf("row count changed on rebuild: %d -> %d", len(first), len(second))
	}
	if !slices.Equal(first, second) {
		t.Fatalf("rebuild is not idempotent:\nfirst:  %v\nsecond: %v", first, second)
	}
}

// rollupRates reads one day's (model -> tps_sum, tps_n) straight from the
// rollup table.
func rollupRates(t *testing.T, s *Store, day string) map[string][2]float64 {
	t.Helper()
	rows, err := s.db.Query(`SELECT model, tps_sum, tps_n FROM daily WHERE day = ?`, day)
	if err != nil {
		t.Fatalf("read rollup: %v", err)
	}
	defer rows.Close()
	out := map[string][2]float64{}
	for rows.Next() {
		var model string
		var sum float64
		var n int64
		if err := rows.Scan(&model, &sum, &n); err != nil {
			t.Fatalf("scan rollup: %v", err)
		}
		out[model] = [2]float64{sum, float64(n)}
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("read rollup: %v", err)
	}
	return out
}

// TestRollupTPSGuard: a row's tok/s rate is only recorded when the window is
// physically possible (500 tok/s ceiling). The live store holds a row claiming
// 2,222 output tokens in 2ms; freezing 1.1M tok/s into a permanent table would
// poison every long-window average.
func TestRollupTPSGuard(t *testing.T) {
	s := mustStore(t)
	ts := time.Now().Add(-time.Hour).UnixMilli()
	seed := func(model string, out int, streamMs, evalNs int64) {
		t.Helper()
		if _, err := s.InsertEvent(Event{TS: ts, Method: "POST", Path: "/api/chat", Status: 200,
			Model: model, OutputTokens: out, StreamMs: streamMs, EvalDuration: evalNs}); err != nil {
			t.Fatalf("seed %s: %v", model, err)
		}
	}
	seed("impossible", 2222, 2, 0)     // 1.1M tok/s — rejected
	seed("plausible", 2222, 30000, 0)  // 74.07 tok/s — kept
	seed("native", 100, 0, 1000000000) // no stream stamp: 1s native window, 100 tok/s
	seed("zero-output", 0, 30000, 0)   // nothing to rate
	mustRollup(t, s)

	rates := rollupRates(t, s, localDay(time.Now()))
	if got := rates["impossible"]; got[1] != 0 || got[0] != 0 {
		t.Fatalf("impossible window (2222 tokens / 2ms) was rated: %+v", got)
	}
	if got, want := rates["plausible"], 2222/30.0; got[1] != 1 || math.Abs(got[0]-want) > 0.01 {
		t.Fatalf("plausible window (2222 tokens / 30s) tps = %+v, want ~%.2f over 1 row", got, want)
	}
	if got := rates["native"]; got[1] != 1 || math.Abs(got[0]-100) > 0.01 {
		t.Fatalf("native window (100 tokens / 1s eval_duration) tps = %+v, want 100 over 1 row", got)
	}
	if got := rates["zero-output"]; got[1] != 0 || got[0] != 0 {
		t.Fatalf("zero-output row was rated: %+v", got)
	}

	// The average the dashboard reads for a long window must exclude the
	// impossible row rather than average it in.
	m, err := s.Metrics(48)
	if err != nil {
		t.Fatalf("metrics: %v", err)
	}
	byModel := map[string]MetricsByModel{}
	for _, b := range m.ByModel {
		byModel[b.Model] = b
	}
	if got := byModel["impossible"].AvgTokPerSec; got != 0 {
		t.Fatalf("impossible row leaked into avg_tps: %v", got)
	}
	if got, want := byModel["plausible"].AvgTokPerSec, 2222/30.0; math.Abs(got-want) > 0.01 {
		t.Fatalf("plausible avg_tps = %v, want %v", got, want)
	}
}

// TestMetricsShortWindowsKeepSubDayBuckets pins the ?hours=1 and ?hours=24
// contract: those windows stay on the event log so the dashboard keeps its
// minute and hourly buckets. No rollup exists here on purpose — a sub-day
// window does not need one.
func TestMetricsShortWindowsKeepSubDayBuckets(t *testing.T) {
	s := mustStore(t)
	now := time.Now()
	seedEvent(t, s, now.Add(-10*time.Minute).UnixMilli(), "/api/chat", "glm-5.3", 10, 5)
	seedEvent(t, s, now.Add(-90*time.Minute).UnixMilli(), "/api/chat", "glm-5.3", 1, 1)

	m, err := s.Metrics(1)
	if err != nil {
		t.Fatalf("metrics(1): %v", err)
	}
	if len(m.ByDay) != 1 {
		t.Fatalf("hours=1 want 1 minute bucket, got %+v", m.ByDay)
	}
	if _, err := time.ParseInLocation("2006-01-02 15:04", m.ByDay[0].Bucket, time.Local); err != nil {
		t.Fatalf("hours=1 bucket %q is not minute-granular: %v", m.ByDay[0].Bucket, err)
	}
	if m.Totals.Requests != 1 {
		t.Fatalf("hours=1 requests = %d, want 1", m.Totals.Requests)
	}

	m, err = s.Metrics(24)
	if err != nil {
		t.Fatalf("metrics(24): %v", err)
	}
	if len(m.ByDay) != 2 {
		t.Fatalf("hours=24 want 2 hourly buckets, got %+v", m.ByDay)
	}
	for _, b := range m.ByDay {
		if _, err := time.ParseInLocation("2006-01-02 15:00", b.Bucket, time.Local); err != nil {
			t.Fatalf("hours=24 bucket %q is not hour-granular: %v", b.Bucket, err)
		}
	}
	if m.Totals.Requests != 2 {
		t.Fatalf("hours=24 requests = %d, want 2", m.Totals.Requests)
	}
}

// TestMetricsLongWindowReadsDaily proves the wiring, not just the numbers: a
// 48h+ window is answered from `daily`, so before the rollup exists the same
// query reports nothing, and after it reports the traffic. That is the point —
// the long window costs rollup rows, not event rows.
func TestMetricsLongWindowReadsDaily(t *testing.T) {
	s := mustStore(t)
	seedEvent(t, s, time.Now().UnixMilli(), "/api/chat", "glm-5.3", 100, 20)

	m, err := s.Metrics(48)
	if err != nil {
		t.Fatalf("metrics(48): %v", err)
	}
	if m.Totals.Requests != 0 {
		t.Fatalf("48h window read the event log: requests = %d, want 0 before any rollup", m.Totals.Requests)
	}

	mustRollup(t, s)
	m, err = s.Metrics(48)
	if err != nil {
		t.Fatalf("metrics(48) after rollup: %v", err)
	}
	if m.Totals.Requests != 1 || m.Totals.PromptTokens != 100 || m.Totals.OutputTokens != 20 {
		t.Fatalf("48h window after rollup = %+v, want 1 request / 100 / 20", m.Totals)
	}

	m, err = s.Metrics(0)
	if err != nil {
		t.Fatalf("metrics(0): %v", err)
	}
	if m.Totals.Requests != 1 {
		t.Fatalf("all-time window = %d requests, want 1", m.Totals.Requests)
	}
}

// TestRollupMatchesEventLog: the rollup must reproduce the event log's own
// aggregates for the day — that is what keeps /admin/metrics, the activity
// grid and the PAYG month total identical to what they read before.
func TestRollupMatchesEventLog(t *testing.T) {
	s := mustStore(t)
	base := time.Now().AddDate(0, 0, -1)
	midnight := time.Date(base.Year(), base.Month(), base.Day(), 0, 0, 0, 0, time.Local)
	ts := func(min int) int64 { return midnight.Add(time.Duration(min) * time.Minute).UnixMilli() }

	insert := func(min, status, prompt, cached, out int, model, path string, compressed bool, saved int64) {
		t.Helper()
		if _, err := s.InsertEvent(Event{TS: ts(min), Method: "POST", Path: path, Status: status,
			LatencyMs: 12, Model: model, PromptTokens: prompt, CachedTokens: cached, OutputTokens: out,
			StreamMs: 4000, Compressed: compressed, PreBytes: 400, PostBytes: 200, TokensSaved: saved}); err != nil {
			t.Fatalf("seed: %v", err)
		}
	}
	insert(1, 200, 100, 60, 20, "glm-5.3", "/api/chat", true, 40)
	insert(2, 200, 10, 0, 2, "glm-5.3", "/api/chat", false, 0)
	insert(3, 429, 0, 0, 0, "", "/api/chat", false, 0)
	insert(4, 500, 7, 0, 0, "kimi-k3", "/api/chat", false, 0)
	insert(5, 200, 0, 0, 0, "", "/api/web_fetch", false, 0)
	mustRollup(t, s)

	start := midnight.UnixMilli()
	end := midnight.AddDate(0, 0, 1).UnixMilli()
	var wantReq, wantPrompt, wantCached, wantOut, wantLatency, wantSaved, wantCompressed int64
	if err := s.db.QueryRow(`SELECT COUNT(*), COALESCE(SUM(prompt_tokens),0), COALESCE(SUM(prompt_cached_tokens),0),
		COALESCE(SUM(output_tokens),0), COALESCE(SUM(latency_ms),0), COALESCE(SUM(tokens_saved),0),
		COALESCE(SUM(CASE WHEN compressed = 1 THEN 1 ELSE 0 END),0)
		FROM events WHERE ts >= ? AND ts < ?`, start, end).Scan(
		&wantReq, &wantPrompt, &wantCached, &wantOut, &wantLatency, &wantSaved, &wantCompressed); err != nil {
		t.Fatalf("event sums: %v", err)
	}

	var gotReq, gotPrompt, gotCached, gotOut, gotLatency, gotSaved, gotCompressed int64
	if err := s.db.QueryRow(`SELECT COALESCE(SUM(requests),0), COALESCE(SUM(prompt_tokens),0),
		COALESCE(SUM(cached_tokens),0), COALESCE(SUM(output_tokens),0), COALESCE(SUM(latency_sum),0),
		COALESCE(SUM(tokens_saved),0), COALESCE(SUM(compressed_requests),0)
		FROM daily WHERE day = ?`, localDay(base)).Scan(
		&gotReq, &gotPrompt, &gotCached, &gotOut, &gotLatency, &gotSaved, &gotCompressed); err != nil {
		t.Fatalf("rollup sums: %v", err)
	}
	if gotReq != wantReq || gotPrompt != wantPrompt || gotCached != wantCached || gotOut != wantOut {
		t.Fatalf("rollup requests/tokens = %d/%d/%d/%d, want %d/%d/%d/%d",
			gotReq, gotPrompt, gotCached, gotOut, wantReq, wantPrompt, wantCached, wantOut)
	}
	if gotLatency != wantLatency {
		t.Fatalf("rollup latency_sum = %d, want %d", gotLatency, wantLatency)
	}
	if gotSaved != wantSaved || gotCompressed != wantCompressed {
		t.Fatalf("rollup compression = saved %d / rows %d, want %d / %d", gotSaved, gotCompressed, wantSaved, wantCompressed)
	}

	// The month aggregate the cost card reads must agree with the same day.
	rows, err := s.MonthTokens(base.Year(), int(base.Month()))
	if err != nil {
		t.Fatalf("month tokens: %v", err)
	}
	var monthPrompt, monthOut int64
	for _, r := range rows {
		if r.Day == localDay(base) {
			monthPrompt += r.PromptTokens
			monthOut += r.OutputTokens
		}
	}
	// The cost view drops the model-less rows (the 429 and the web fetch) and
	// keeps every token-bearing one, including the 7 prompt tokens of the
	// kimi-k3 row that failed with a 500.
	if monthPrompt != 117 || monthOut != 22 {
		t.Fatalf("month tokens for the day = %d/%d, want 117/22 (token-bearing rows only)", monthPrompt, monthOut)
	}

	// The activity grid aggregates the same day out of the same rows.
	days, err := s.ActivityBetween(midnight, midnight.AddDate(0, 0, 1))
	if err != nil {
		t.Fatalf("activity: %v", err)
	}
	if len(days) != 1 || days[0].Count != wantReq || days[0].PromptTokens != wantPrompt || days[0].OutputTokens != wantOut {
		t.Fatalf("activity day = %+v, want count %d / %d / %d", days, wantReq, wantPrompt, wantOut)
	}
}
