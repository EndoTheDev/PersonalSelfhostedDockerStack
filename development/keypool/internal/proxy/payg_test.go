package proxy

import (
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"
)

// TestMain blanks the OpenRouter catalog URL unless a payg test overrides
// it — every other test in the package builds Servers through NewServer
// and must not hit the network for prices.
func TestMain(m *testing.M) {
	openRouterModelsURL = ""
	os.Exit(m.Run())
}

// priceFixture is live-shaped OpenRouter catalog data: exact slugs with the
// USD-per-token strings, including the glm-5.3 / glm-5.3-prime price trap.
const priceFixture = `{"data":[
 {"id":"z-ai/glm-5.3","pricing":{"prompt":"0.00000008","completion":"0.0000036"}},
 {"id":"z-ai/glm-5.3-prime","pricing":{"prompt":"0.0000028","completion":"0.0000088"}},
 {"id":"unpriced/model","pricing":{"prompt":"","completion":""}},
 {"id":"badnum/model","pricing":{"prompt":"12ab","completion":"-"}},
 {"id":"free/model","pricing":{"prompt":"0","completion":"0"}}
]}`

func TestParsePrices(t *testing.T) {
	prices := parsePrices([]byte(priceFixture))
	if len(prices) != 3 {
		t.Fatalf("want 3 parsable entries (exact 5.3, prime, free), got %d: %v", len(prices), prices)
	}
	p := prices["z-ai/glm-5.3"]
	if p.InUSD != 8e-8 || p.OutUSD != 3.6e-6 {
		t.Fatalf("glm-5.3 prices wrong: %+v", p)
	}
	if _, ok := prices["unpriced/model"]; ok {
		t.Fatal("empty pricing string parsed — must not parse as free")
	}
	if _, ok := prices["badnum/model"]; ok {
		t.Fatal("non-numeric pricing string parsed")
	}
	if prices["free/model"].InUSD != 0 {
		t.Fatal("legit zero price (free model) must parse as 0")
	}
}

// TestPaygSeedPriceMatch: the seed map's price, hand math.
// 10,000 in @ $0.08/M + 5,000 out @ $3.60/M = $0.0008 + $0.018 = $0.0188.
func TestPaygSeedPriceMatch(t *testing.T) {
	if got := seedPaygModels()["glm-5.3"]; got != "z-ai/glm-5.3" {
		t.Fatalf("seed map drifted: %q", got)
	}
	prices := parsePrices([]byte(priceFixture))
	month := time.Date(2026, 11, 2, 12, 0, 0, 0, time.Local)
	rows := []TokenRow{{Day: "2026-11-01", Model: "glm-5.3", PromptTokens: 10000, OutputTokens: 5000}}
	payg := computePAYG(month, rows, seedPaygModels(), prices)
	if !payg.ByModel[0].Mapped || payg.ByModel[0].Slug != "z-ai/glm-5.3" {
		t.Fatalf("mapping broken: %+v", payg.ByModel[0])
	}
	want := 10000*8e-8 + 5000*3.6e-6
	if diff := payg.MonthTotalUSD - want; diff < -1e-12 || diff > 1e-12 {
		t.Fatalf("month total = %v, want %v", payg.MonthTotalUSD, want)
	}
	if len(payg.ByDay) != 1 || payg.ByDay[0].Day != "2026-11-01" || payg.ByDay[0].CostUSD != want {
		t.Fatalf("by_day wrong: %+v", payg.ByDay)
	}
}

// TestPaygExactMatchTrap: the map key glm-5.3 must never bleed into
// z-ai/glm-5.3-prime (35x prompt price). Exact string match only.
func TestPaygExactMatchTrap(t *testing.T) {
	prices := parsePrices([]byte(priceFixture))
	if prices["z-ai/glm-5.3-prime"].InUSD == 8e-8 {
		t.Fatal("fixture lost the prime price")
	}
	month := time.Date(2026, 11, 2, 12, 0, 0, 0, time.Local)
	rows := []TokenRow{{Day: "2026-11-01", Model: "glm-5.3-prime", PromptTokens: 10000, OutputTokens: 0}}
	payg := computePAYG(month, rows, seedPaygModels(), prices)
	m := payg.ByModel[0]
	if m.Mapped {
		t.Fatal("glm-5.3-prime must not match the glm-5.3 map key")
	}
	if m.CostUSD != 0 {
		t.Fatalf("unmapped model got cost %v", m.CostUSD)
	}
	if m.PromptTokens != 10000 {
		t.Fatalf("unmapped model lost tokens: %+v", m)
	}
}

// TestPaygStaleRefresh: a failed price fetch keeps the last good table and
// flags stale — prices must never zero out. A later success clears the flag.
func TestPaygStaleRefresh(t *testing.T) {
	dead := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "boom", http.StatusInternalServerError)
	}))
	defer dead.Close()
	openRouterModelsURL = dead.URL
	pt := &priceTable{prices: parsePrices([]byte(priceFixture))}
	pt.refresh(openRouterModelsURL)
	if !pt.isStale() {
		t.Fatal("failed refresh must mark stale")
	}
	if p, ok := pt.get("z-ai/glm-5.3"); !ok || p.InUSD != 8e-8 {
		t.Fatalf("stale table lost prices: %+v ok=%v", p, ok)
	}

	good := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(priceFixture))
	}))
	defer good.Close()
	openRouterModelsURL = good.URL
	pt.refresh(openRouterModelsURL)
	if pt.isStale() {
		t.Fatal("successful refresh must clear stale")
	}

	// Unreachable fetch: stale + table survives, never zero.
	openRouterModelsURL = "http://127.0.0.1:1/catalog"
	pt.refresh(openRouterModelsURL)
	if !pt.isStale() {
		t.Fatal("unreachable fetch must mark stale")
	}
	if _, ok := pt.get("z-ai/glm-5.3"); !ok {
		t.Fatal("unreachable fetch must keep last good table")
	}
	openRouterModelsURL = ""
}

// TestStoreMonthTokens: the durable token log's aggregation — month window,
// per (day, model) sums, model-less rows excluded. All timestamps are fixed
// November 2026 instants (Nov 1 2026 00:00 UTC = 1793491200).
func TestStoreMonthTokens(t *testing.T) {
	store := mustStore(t)
	insert := func(ts int64, model string, in, out, status int) {
		t.Helper()
		if _, err := store.InsertEvent(Event{TS: ts, Method: "POST", Path: "/api/chat", Status: status, Model: model, PromptTokens: in, OutputTokens: out}); err != nil {
			t.Fatal(err)
		}
	}
	nov3 := int64(1793491200+2*86400+7*3600) * 1000 // 2026-11-03 07:00 UTC = 14:00 +07
	insert(nov3, "glm-5.3", 100, 50, 200)
	insert(nov3, "glm-5.3", 10, 5, 200)
	insert(nov3, "other", 7, 3, 200)
	insert(nov3, "", 55, 55, 200) // model-less row excluded
	insert(1793318400000, "glm-5.3", 99, 99, 200) // 2026-10-30 — outside the window (even in +07)

	rows, err := store.MonthTokens(2026, 11)
	if err != nil {
		t.Fatal(err)
	}
	byModel := map[string][2]int64{}
	for _, r := range rows {
		cur := byModel[r.Model]
		cur[0] += r.PromptTokens
		cur[1] += r.OutputTokens
		byModel[r.Model] = cur
	}
	if got := byModel["glm-5.3"]; got[0] != 110 || got[1] != 55 {
		t.Fatalf("glm-5.3 sums = %v", got)
	}
	if got := byModel["other"]; got[0] != 7 || got[1] != 3 {
		t.Fatalf("other sums = %v", got)
	}
	if _, ok := byModel[""]; ok {
		t.Fatal("model-less row leaked into the aggregate")
	}
}

// TestPaygSnapshotEmptyShapes: paygSnapshot with a never-fetched price
// table renders the empty shape — $0.00, stale flag, by_model [] (not null).
func TestPaygSnapshotEmptyShapes(t *testing.T) {
	srv := &Server{cfg: Config{PAYGModels: seedPaygModels()}, prices: &priceTable{}}
	out := srv.paygCompute()
	if out.Month == "" || out.MonthTotalUSD != 0 || !out.PricesStale || out.ByModel == nil {
		t.Fatalf("empty shape broken: %+v", out)
	}
}

// TestRoundTripPricedStream: the cost counter rides the existing finalize
// path — a full streaming roundtrip still returns 200, the token backfill
// still lands in the durable log, and the snapshot's payg block prices it.
func TestRoundTripPricedStream(t *testing.T) {
	up := ndjsonUpstream(t, 0, "application/x-ndjson")
	defer up.Close()
	rt, srv, store := newStoreTransport(t, up.URL)
	srv.cfgMu.Lock()
	srv.cfg.PAYGModels = seedPaygModels()
	srv.cfgMu.Unlock()
	srv.prices = &priceTable{prices: parsePrices([]byte(priceFixture))}

	req := httptest.NewRequest(http.MethodPost, up.URL+"/api/chat", strings.NewReader(`{"model":"glm","stream":true}`))
	resp, err := rt.RoundTrip(req)
	if err != nil {
		t.Fatalf("RoundTrip: %v", err)
	}
	io.Copy(io.Discard, resp.Body)
	resp.Body.Close()

	// "glm" is unmapped in the seed map — the row must still render, cost 0.
	// Snapshot() serves the cache now - simulate one paygLoop tick.
	srv.payg.set(srv.paygCompute())

	waitFor(t, func() bool {
		pm := srv.Snapshot().Stats.PAYG
		return len(pm.ByModel) == 1 && pm.ByModel[0].OutputTokens == 12 && !pm.ByModel[0].Mapped && pm.ByModel[0].CostUSD == 0
	}, "snapshot never priced/surfaced the streamed row")
	rows, err := store.MonthTokens(time.Now().Year(), int(time.Now().Month()))
	if err != nil {
		t.Fatal(err)
	}
	var outTokens int64
	for _, r := range rows {
		outTokens += r.OutputTokens
	}
	if outTokens != 12 { // ndjsonUpstream's eval_count
		t.Fatalf("durable log missing streaming tokens: %+v", rows)
	}
	snap := srv.Snapshot()
	if len(snap.Stats.PAYG.ByModel) != 1 || snap.Stats.PAYG.ByModel[0].Mapped {
		t.Fatalf("unmapped model must render with no price: %+v", snap.Stats.PAYG.ByModel)
	}
}
// TestPaygSnapshotServesCache: the request path must never run the month
// aggregate. Snapshot() is rebuilt on every notify() - twice per proxied
// request - so it serves the cached block and touches no store at all.
func TestPaygSnapshotServesCache(t *testing.T) {
	srv := &Server{cfg: Config{PAYGModels: seedPaygModels()}, prices: &priceTable{}, payg: &paygCache{}}
	srv.payg.set(PAYGBreakdown{Month: "2026-11", MonthTotalUSD: 12.5, ByModel: []PAYGModelCost{{Model: "glm-5.3", Mapped: true, CostUSD: 12.5}}})
	got := srv.paygSnapshot()
	if got.MonthTotalUSD != 12.5 || len(got.ByModel) != 1 || got.Month != "2026-11" {
		t.Fatalf("cache not served: %+v", got)
	}

	// Cache miss with NO store: empty-but-shaped, no panic, no query.
	miss := (&Server{cfg: Config{PAYGModels: seedPaygModels()}, prices: &priceTable{}, payg: &paygCache{}}).paygSnapshot()
	if miss.Month == "" || miss.MonthTotalUSD != 0 || miss.ByModel == nil {
		t.Fatalf("cache miss shape broken: %+v", miss)
	}

	// With a real store present, an empty cache still serves zero - the
	// aggregate is only ever built by paygCompute from paygLoop.
	s2 := &Server{cfg: Config{PAYGModels: seedPaygModels()}, prices: &priceTable{prices: parsePrices([]byte(priceFixture))}, payg: &paygCache{}, store: mustStore(t)}
	if snap := s2.paygSnapshot(); snap.MonthTotalUSD != 0 {
		t.Fatalf("snapshot walked the store: %+v", snap)
	}
}
