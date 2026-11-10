package proxy

import (
	"strings"
	"testing"
	"time"
)

// seedActivity inserts events at given timestamps (unix millis) with count
// and token fields filled in — the minimum DailyActivity needs.
func seedActivity(t *testing.T, s *Store, ts int64, model string, prompt, output int) {
	t.Helper()
	seedEvent(t, s, ts, "/api/chat", model, prompt, output)
}

// seedEvent inserts one event on an explicit upstream path (the mirror
// endpoints have no model field; their label comes from the path).
func seedEvent(t *testing.T, s *Store, ts int64, path, model string, prompt, output int) {
	t.Helper()
	if _, err := s.InsertEvent(Event{TS: ts, Method: "POST", Path: path,
		Status: 200, LatencyMs: 10, Model: model, PromptTokens: prompt, OutputTokens: output}); err != nil {
		t.Fatalf("insert event: %v", err)
	}
}

// mustRollup builds every day the event log covers — exactly what the boot
// backfill does — so the daily-backed readers have rows to answer from.
func mustRollup(t *testing.T, s *Store) {
	t.Helper()
	if _, err := s.BackfillRollup(); err != nil {
		t.Fatalf("rollup: %v", err)
	}
}

func TestDailyActivity_BucketsAndModels(t *testing.T) {
	s := mustStore(t)
	now := time.Now()
	// 5s past local midnight: safely inside today for any run later than
	// 00:00:07 local (and inside DailyActivity's ts < now+1ms window).
	midnight := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 5, 0, time.Local)
	yesterday := midnight.AddDate(0, 0, -1)
	threeDaysAgo := midnight.AddDate(0, 0, -3)

	seedActivity(t, s, midnight.UnixMilli(), "glm-5.3", 100, 20)
	seedActivity(t, s, midnight.Add(2*time.Minute).UnixMilli(), "glm-5.3-flash", 50, 10)
	seedActivity(t, s, yesterday.UnixMilli(), "glm-5.3", 10, 1)
	seedActivity(t, s, threeDaysAgo.UnixMilli(), "", 5, 0) // model-less row
	mustRollup(t, s)

	rows, err := s.DailyActivity(7)
	if err != nil {
		t.Fatalf("daily activity: %v", err)
	}
	if len(rows) != 3 {
		t.Fatalf("want 3 day buckets, got %d: %+v", len(rows), rows)
	}
	// Ordered oldest first: threeDaysAgo (not just "not yesterday" — the
	// window must be exactly 7 local days wide).
	if want := threeDaysAgo.Format("2006-01-02"); rows[0].Date != want {
		t.Fatalf("oldest bucket = %q, want %q", rows[0].Date, want)
	}
	// Today: two rows, aggregated tokens, models deduped alphabetically.
	last := rows[len(rows)-1]
	if want := midnight.Format("2006-01-02"); last.Date != want {
		t.Fatalf("today bucket = %q, want %q", last.Date, want)
	}
	if last.Count != 2 || last.PromptTokens != 150 || last.OutputTokens != 30 {
		t.Fatalf("today aggregation wrong: %+v", last)
	}
	if !strings.Contains(last.Models, "glm-5.3") || !strings.Contains(last.Models, "glm-5.3-flash") {
		t.Fatalf("models missing: %q", last.Models)
	}
	// Yesterday: single model, empty day between yesterday and today is absent.
	mid := rows[len(rows)-2]
	if mid.Date != yesterday.Format("2006-01-02") || mid.Count != 1 || mid.Models != "glm-5.3" {
		t.Fatalf("yesterday bucket wrong: %+v", mid)
	}
}

// TestDailyActivity_WebCategories pins the honest labeling of the mirror
// endpoints: web_search/web_fetch events carry no model, so old queries
// either dropped them or listed them as 'no model'. They must surface as
// 'web search'/'web fetch'; genuinely unlabeled paths still stay unlabeled.
func TestDailyActivity_WebCategories(t *testing.T) {
	s := mustStore(t)
	now := time.Now()
	ts := now.Add(-time.Minute).UnixMilli() // inside the window: after the lower bound, before the ts<now upper bound

	seedEvent(t, s, ts, "/api/web_search", "", 0, 0)
	seedEvent(t, s, ts, "/api/web_search", "", 0, 0) // dup: GROUP_CONCAT DISTINCT collapses
	seedEvent(t, s, ts, "/api/web_fetch", "", 0, 0)
	seedEvent(t, s, ts, "/api/chat", "glm-5.3", 100, 20)
	seedEvent(t, s, ts, "/api/tags", "", 0, 0) // unlabeled passthrough
	mustRollup(t, s)

	rows, err := s.DailyActivity(7)
	if err != nil {
		t.Fatalf("daily activity: %v", err)
	}
	if len(rows) != 1 {
		t.Fatalf("want 1 bucket, got %d: %+v", len(rows), rows)
	}
	day := rows[0]
	if day.Count != 5 {
		t.Fatalf("count = %d, want 5 (unlabeled rows still count)", day.Count)
	}
	for _, label := range []string{"web search", "web fetch", "glm-5.3"} {
		if !strings.Contains(day.Models, label) {
			t.Fatalf("labels %q missing %q", day.Models, label)
		}
	}
}

// TestMetrics_WebCategories pins the usage-view aggregation: web
// search/fetch calls become their own by_model rows instead of vanishing
// behind the old model != '' filter; unlabeled paths stay out.
func TestMetrics_WebCategories(t *testing.T) {
	s := mustStore(t)
	ts := time.Now().UnixMilli()
	seedEvent(t, s, ts, "/api/chat", "glm-5.3", 100, 20)
	seedEvent(t, s, ts, "/api/web_search", "", 0, 0)
	seedEvent(t, s, ts, "/api/web_fetch", "", 0, 0)
	seedEvent(t, s, ts, "/api/tags", "", 0, 0)
	mustRollup(t, s)

	m, err := s.Metrics(0)
	if err != nil {
		t.Fatalf("metrics: %v", err)
	}
	if m.Totals.Requests != 4 {
		t.Fatalf("totals.requests = %d, want 4 (no rows dropped)", m.Totals.Requests)
	}
	byLabel := map[string]MetricsByModel{}
	for _, b := range m.ByModel {
		byLabel[b.Model] = b
	}
	if len(m.ByModel) != 3 {
		t.Fatalf("want 3 category rows, got %+v", m.ByModel)
	}
	if chat := byLabel["glm-5.3"]; chat.Count != 1 || chat.PromptTokens != 100 || chat.OutputTokens != 20 {
		t.Fatalf("chat row wrong: %+v", chat)
	}
	if ws, ok := byLabel["web search"]; !ok || ws.Count != 1 {
		t.Fatalf("web search row wrong: %v, %v", byLabel["web search"], ok)
	}
	if wf, ok := byLabel["web fetch"]; !ok || wf.Count != 1 {
		t.Fatalf("web fetch row wrong: %v, %v", byLabel["web fetch"], ok)
	}
	if _, ok := byLabel[""]; ok {
		t.Fatalf("unlabeled rows must not appear in by_model: %+v", m.ByModel)
	}
}

// TestDailyActivity_LocalMidnightBoundary pins the window's lower bound to
// local midnight. The old Truncate(24h) bound snapped to a UTC-epoch multiple
// of 24h (07:00 local here), letting yesterday-23:59 leak into a days=1 query.
func TestDailyActivity_LocalMidnightBoundary(t *testing.T) {
	s := mustStore(t)
	now := time.Now()
	// Like TestDailyActivity_BucketsAndModels: assumes the suite isn't run in
	// the first second of local midnight, so seeded timestamps stay < now.
	todayStart := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.Local)
	yesterday := todayStart.AddDate(0, 0, -1)

	seedActivity(t, s, todayStart.Add(time.Second).UnixMilli(), "glm-5.3", 1, 1)     // first second of today
	seedActivity(t, s, todayStart.Add(-time.Minute).UnixMilli(), "glm-5.3", 1, 1)    // yesterday 23:59
	seedActivity(t, s, todayStart.Add(-24*time.Hour).UnixMilli(), "glm-5.3", 1, 1)   // yesterday 00:00 exactly
	mustRollup(t, s)

	rows, err := s.DailyActivity(1)
	if err != nil {
		t.Fatalf("days=1: %v", err)
	}
	if want := todayStart.Format("2006-01-02"); len(rows) != 1 || rows[0].Date != want || rows[0].Count != 1 {
		t.Fatalf("days=1 want exactly today (1 req), got %+v", rows)
	}

	// days=2 widens by a full local day: today plus all of yesterday.
	rows, err = s.DailyActivity(2)
	if err != nil {
		t.Fatalf("days=2: %v", err)
	}
	ywant := yesterday.Format("2006-01-02")
	if len(rows) != 2 || rows[0].Date != ywant || rows[0].Count != 2 {
		t.Fatalf("days=2 want today + yesterday (2 reqs), got %+v", rows)
	}
}
// TestMonthlyActivity pins the ?month=YYYY-MM contract: only that calendar
// month's local days come back, the total is month-scoped (not a year total),
// and an empty month is a clean empty grid, not an error.
func TestMonthlyActivity(t *testing.T) {
	s := mustStore(t)
	now := time.Now()
	first := time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, time.Local)

	// Inside the month: two events today.
	seedActivity(t, s, first.Add(48*time.Hour).UnixMilli(), "glm-5.3", 100, 20)
	seedActivity(t, s, first.Add(48*time.Hour+time.Minute).UnixMilli(), "glm-5.3", 1, 1)
	// Last second of the previous month: must NOT land in this month.
	seedActivity(t, s, first.Add(-time.Millisecond).UnixMilli(), "glm-5.3", 1, 1)
	// First second after the month ends: must NOT land either.
	seedActivity(t, s, first.AddDate(0, 1, 0).UnixMilli(), "glm-5.3", 1, 1)
	mustRollup(t, s)

	m, err := s.MonthlyActivity(now.Year(), int(now.Month()))
	if err != nil {
		t.Fatalf("monthly activity: %v", err)
	}
	if m.Month != first.Format("2006-01") {
		t.Fatalf("month = %q, want %q", m.Month, first.Format("2006-01"))
	}
	if m.Total != 2 || len(m.Days) != 1 || m.Days[0].Count != 2 {
		t.Fatalf("want exactly one day bucket (2 reqs), got %+v", m)
	}
	want := first.Add(48 * time.Hour).Format("2006-01-02")
	if m.Days[0].Date != want {
		t.Fatalf("day = %q, want %q (mid-month bucket)", m.Days[0].Date, want)
	}

	// A month with no events: clean empty grid, total 0, no error.
	// (Two months back — one back caught the 'first - 1ms' seed above,
	// which is genuinely that month's data.)
	prev := first.AddDate(0, -2, 0)
	pm, err := s.MonthlyActivity(prev.Year(), int(prev.Month()))
	if err != nil {
		t.Fatalf("empty month: %v", err)
	}
	if pm.Total != 0 || len(pm.Days) != 0 {
		t.Fatalf("empty month should come back clean, got %+v", pm)
	}
}
