package proxy

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"testing"
	"time"
)

// oldDay returns the local date n days before today, plus its local midnight.
// The backfill only builds days strictly before yesterday, so n must be >= 2.
func oldDay(n int) (string, time.Time) {
	t := time.Now().AddDate(0, 0, -n)
	midnight := time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, time.Local)
	return localDay(midnight), midnight
}

// backfillDays runs the backfill once and returns the days it built, plus the
// progress mirror it left behind.
func backfillDays(t *testing.T, srv *Server) []string {
	t.Helper()
	var built []string
	rollupDayHook = func(day string) { built = append(built, day) }
	t.Cleanup(func() { rollupDayHook = nil })
	srv.backfillRollup()
	return built
}

// TestBackfillRollupSkipsBuiltDays: the database is the resume cursor. Three
// days of events, one of them already in `daily` — the walk must build the
// other two and count all three as done, without touching the built one.
func TestBackfillRollupSkipsBuiltDays(t *testing.T) {
	s := mustStore(t)
	dayA, atA := oldDay(7)
	dayB, atB := oldDay(6)
	dayC, atC := oldDay(5)
	seedEvent(t, s, atA.Add(time.Hour).UnixMilli(), "/api/chat", "glm-5.3", 100, 20)
	seedEvent(t, s, atB.Add(time.Hour).UnixMilli(), "/api/chat", "glm-5.3", 200, 40)
	seedEvent(t, s, atC.Add(time.Hour).UnixMilli(), "/api/chat", "glm-5.3", 300, 60)
	// One day is already built (a previous run got this far and was killed).
	if err := s.RebuildDay(dayB); err != nil {
		t.Fatalf("pre-build %s: %v", dayB, err)
	}
	wantB := dailyDump(t, s, dayB)

	srv := &Server{store: s}
	built := backfillDays(t, srv)

	if len(built) != 2 || built[0] != dayA || built[1] != dayC {
		t.Fatalf("built %v, want exactly [%s %s] (oldest first, %s already built)", built, dayA, dayC, dayB)
	}
	if got := dailyDump(t, s, dayB); len(got) != len(wantB) {
		t.Fatalf("built day %s was rewritten: %v -> %v", dayB, wantB, got)
	}
	for _, d := range []string{dayA, dayB, dayC} {
		ok, err := s.DayBuilt(d)
		if err != nil {
			t.Fatalf("DayBuilt(%s): %v", d, err)
		}
		if !ok {
			t.Fatalf("day %s has no rows after the backfill", d)
		}
	}
	total, done, current := srv.rollup.snapshot()
	if total != 3 || done != 3 {
		t.Fatalf("progress = %d/%d days, want 3/3", done, total)
	}
	if current != "" {
		t.Fatalf("rollup_current = %q after the build, want empty", current)
	}
}

// TestBackfillRollupTwiceIsNoOp: a restart must not rebuild what is already
// there — a second pass builds nothing and leaves `daily` byte-identical.
func TestBackfillRollupTwiceIsNoOp(t *testing.T) {
	s := mustStore(t)
	day := func(n int) (string, time.Time) { return oldDay(n) }
	d1, at1 := day(9)
	_, at2 := day(8)
	seedEvent(t, s, at1.Add(time.Hour).UnixMilli(), "/api/chat", "glm-5.3", 10, 2)
	seedEvent(t, s, at2.Add(time.Hour).UnixMilli(), "/api/web_search", "", 0, 0)

	srv := &Server{store: s}
	if built := backfillDays(t, srv); len(built) != 2 {
		t.Fatalf("first pass built %v, want both days", built)
	}
	before := dailyDump(t, s, d1)
	var count int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM daily`).Scan(&count); err != nil {
		t.Fatalf("count daily: %v", err)
	}

	// Second pass: process restarted, nothing missing.
	if built := backfillDays(t, srv); len(built) != 0 {
		t.Fatalf("second pass rebuilt %v, want nothing", built)
	}
	var after int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM daily`).Scan(&after); err != nil {
		t.Fatalf("count daily: %v", err)
	}
	if after != count {
		t.Fatalf("daily row count changed on the second pass: %d -> %d", count, after)
	}
	if got := dailyDump(t, s, d1); len(got) != len(before) {
		t.Fatalf("day %s changed on the second pass: %v -> %v", d1, before, got)
	}
	total, done, _ := srv.rollup.snapshot()
	if total != 2 || done != 2 {
		t.Fatalf("progress after two passes = %d/%d, want 2/2", done, total)
	}
}

// TestBackfillRollupLeavesTickerDays: paygLoop's rollupRecent owns today and
// yesterday — the backfill must not write them, because its DELETE would blank
// a day that live traffic is still landing on.
func TestBackfillRollupLeavesTickerDays(t *testing.T) {
	s := mustStore(t)
	today, atToday := oldDay(0)
	yesterday, atYest := oldDay(1)
	older, atOlder := oldDay(4)
	seedEvent(t, s, atToday.Add(time.Hour).UnixMilli(), "/api/chat", "glm-5.3", 10, 2)
	seedEvent(t, s, atYest.Add(time.Hour).UnixMilli(), "/api/chat", "glm-5.3", 10, 2)
	seedEvent(t, s, atOlder.Add(time.Hour).UnixMilli(), "/api/chat", "glm-5.3", 10, 2)

	srv := &Server{store: s}
	built := backfillDays(t, srv)

	if len(built) != 1 || built[0] != older {
		t.Fatalf("built %v, want exactly [%s]", built, older)
	}
	for _, d := range []string{today, yesterday} {
		ok, err := s.DayBuilt(d)
		if err != nil {
			t.Fatalf("DayBuilt(%s): %v", d, err)
		}
		if ok {
			t.Fatalf("backfill wrote %s — the 60s writer owns it", d)
		}
	}
	// Today and yesterday still show up in the denominator: the writer will
	// build them, so total counts every day the event log covers.
	total, done, _ := srv.rollup.snapshot()
	if total != 3 {
		t.Fatalf("rollup_days_total = %d, want 3 (all days with events)", total)
	}
	if done != 1 {
		t.Fatalf("rollup_days_done = %d, want 1 (only the day the backfill built)", done)
	}
}

// TestStatsAnswersWhileBackfillRuns boots the real listener with a backfill
// parked inside a day, and proves /stats answers with live progress while the
// build is still going — the whole point of moving it off the boot path.
func TestStatsAnswersWhileBackfillRuns(t *testing.T) {
	store := mustStore(t)
	d1, at1 := oldDay(7)
	d2, at2 := oldDay(6)
	d3, at3 := oldDay(5)
	for _, at := range []time.Time{at1, at2, at3} {
		seedEvent(t, store, at.Add(time.Hour).UnixMilli(), "/api/chat", "glm-5.3", 10, 2)
	}

	cfg := Config{
		Upstream:  "http://127.0.0.1:1",
		Cooldown:  Duration(60 * time.Second),
		Port:      "0",
		Timeout:   Duration(5 * time.Second),
		MasterKey: mustMasterKey(t),
	}
	srv, err := NewServer(cfg, store)
	if err != nil {
		t.Fatalf("new server: %v", err)
	}
	t.Cleanup(func() { srv.Shutdown(context.Background()) })

	// Park the backfill inside its first day.
	started := make(chan string, 1)
	release := make(chan struct{})
	rollupDayHook = func(day string) {
		select {
		case started <- day:
		default:
		}
		<-release
	}
	t.Cleanup(func() { rollupDayHook = nil })

	go func() { _ = srv.ListenAndServe(false) }()
	var addr string
	waitFor(t, func() bool {
		addr = srv.Addr()
		return addr != ""
	}, "server never bound its port")
	_, port, err := net.SplitHostPort(addr)
	if err != nil {
		t.Fatalf("bound address %q: %v", addr, err)
	}

	var building string
	select {
	case building = <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("backfill never started")
	}
	if building != d1 {
		t.Fatalf("backfill started on %q, want the oldest day %q", building, d1)
	}

	// The backfill is parked inside d1 right now: /stats must answer anyway.
	client := &http.Client{Timeout: 2 * time.Second}
	resp, err := client.Get("http://127.0.0.1:" + port + "/stats")
	if err != nil {
		t.Fatalf("GET /stats while the backfill runs: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("/stats status = %d, want 200", resp.StatusCode)
	}
	var snap Snapshot
	if err := json.NewDecoder(resp.Body).Decode(&snap); err != nil {
		t.Fatalf("decode /stats: %v", err)
	}
	if snap.Stats.RollupCurrent != building {
		t.Fatalf("/stats rollup_current = %q, want %q (the day being built)", snap.Stats.RollupCurrent, building)
	}
	if snap.Stats.RollupDaysTotal != 3 {
		t.Fatalf("/stats rollup_days_total = %d, want 3", snap.Stats.RollupDaysTotal)
	}
	if snap.Stats.RollupDaysDone >= snap.Stats.RollupDaysTotal {
		t.Fatalf("/stats reports a finished build (%d/%d) while it is still parked",
			snap.Stats.RollupDaysDone, snap.Stats.RollupDaysTotal)
	}

	close(release)
	waitFor(t, func() bool {
		total, done, current := srv.rollup.snapshot()
		return current == "" && total == 3 && done == 3
	}, "backfill never finished")

	resp2, err := client.Get("http://127.0.0.1:" + port + "/stats")
	if err != nil {
		t.Fatalf("GET /stats after the build: %v", err)
	}
	defer resp2.Body.Close()
	var after Snapshot
	if err := json.NewDecoder(resp2.Body).Decode(&after); err != nil {
		t.Fatalf("decode /stats after the build: %v", err)
	}
	if after.Stats.RollupDaysDone != after.Stats.RollupDaysTotal || after.Stats.RollupDaysDone != 3 {
		t.Fatalf("/stats after the build = %d/%d days, want 3/3",
			after.Stats.RollupDaysDone, after.Stats.RollupDaysTotal)
	}
	if after.Stats.RollupCurrent != "" {
		t.Fatalf("/stats rollup_current = %q after the build, want empty", after.Stats.RollupCurrent)
	}
	for _, d := range []string{d1, d2, d3} {
		ok, err := store.DayBuilt(d)
		if err != nil || !ok {
			t.Fatalf("day %s missing after the build (err=%v)", d, err)
		}
	}
}

// TestDaysWithEventsSkipsEmptyDays: the day walk asks the ts index once per
// calendar day, so a gap in the log must not produce a phantom day and a real
// day must not be lost. (Consecutive-day coverage is in the tests above.)
func TestDaysWithEventsSkipsEmptyDays(t *testing.T) {
	s := mustStore(t)
	d1, at1 := oldDay(9)
	d2, at2 := oldDay(4)
	seedEvent(t, s, at1.Add(time.Hour).UnixMilli(), "/api/chat", "glm-5.3", 10, 2)
	seedEvent(t, s, at2.Add(23*time.Hour).UnixMilli(), "/api/chat", "glm-5.3", 10, 2)

	days, err := s.DaysWithEvents()
	if err != nil {
		t.Fatalf("DaysWithEvents: %v", err)
	}
	if len(days) != 2 || days[0] != d1 || days[1] != d2 {
		t.Fatalf("days = %v, want exactly [%s %s]", days, d1, d2)
	}
	if total, _, err := s.RollupCounts(); err != nil || total != 2 {
		t.Fatalf("RollupCounts total = %d (err=%v), want 2", total, err)
	}
}

// TestRollupCountsSkipFutureDays: a row stamped after local midnight is not
// history — no backfill day owns it and no ticker cycle builds it — so counting
// its day in rollup_days_total would leave done < total forever and the
// dashboard's "building history" indicator would never hide.
func TestRollupCountsSkipFutureDays(t *testing.T) {
	s := mustStore(t)
	day1, at1 := oldDay(6)
	day2, at2 := oldDay(5)
	future, atFuture := oldDay(-1) // tomorrow
	for _, at := range []time.Time{at1, at2, atFuture} {
		seedEvent(t, s, at.Add(time.Hour).UnixMilli(), "/api/chat", "glm-5.3", 10, 2)
	}

	srv := &Server{store: s}
	if built := backfillDays(t, srv); len(built) != 2 || built[0] != day1 || built[1] != day2 {
		t.Fatalf("built %v, want exactly the two old days [%s %s]", built, day1, day2)
	}
	total, done, _ := srv.rollup.snapshot()
	if total != 2 || done != 2 {
		t.Fatalf("progress = %d/%d days, want 2/2 — the future day is not history", done, total)
	}
	if ok, err := s.DayBuilt(future); err != nil || ok {
		t.Fatalf("backfill built the future day %s (err=%v)", future, err)
	}
	// A restart finds nothing left: equality is what hides the indicator.
	if built := backfillDays(t, srv); len(built) != 0 {
		t.Fatalf("second pass built %v, want nothing", built)
	}
	if total, done, _ = srv.rollup.snapshot(); done != total {
		t.Fatalf("after the restart progress = %d/%d days, want equality", done, total)
	}
}
