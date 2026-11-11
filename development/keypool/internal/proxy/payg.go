package proxy

import (
	"cmp"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"slices"
	"strconv"
	"sync"
	"time"
)

// Pay-as-you-go cost counter: what the traffic through this proxy would have
// cost on OpenRouter list prices. Tokens come from the durable event log
// (events table — already carries ts/model/prompt_tokens/output_tokens per
// request, including the streaming backfill); prices come from OpenRouter's
// public model catalog, fetched at startup and refreshed every 24h.

// openRouterModelsURL is the public (no-auth) OpenRouter catalog endpoint.
// Package var so tests can point it at a local server — or blank it to keep
// NewServer from spawning the refresher (unit tests stay offline).
var openRouterModelsURL = "https://openrouter.ai/api/v1/models"

// priceFetchTimeout caps a catalog fetch. 800KB over a slow link; generous
// but not unbounded.
const priceFetchTimeout = 30 * time.Second

// paygRefreshEvery is how often the cached PAYG block is recomputed. The
// number is a monthly cost; one minute of lag is invisible, and the
// aggregate is far too slow (~140ms) to run per snapshot.
const paygRefreshEvery = 60 * time.Second

// modelPrice is USD per TOKEN, the unit the cost maths runs in.
type modelPrice struct {
	InUSD     float64
	CachedUSD float64 // 0 = no cache rate published: cached input is billed at InUSD, never silently discounted
	OutUSD    float64
	Slug      string // OpenRouter slug this came from; empty when the price is set by hand
}

// PAYGPrice is one model's list price in USD per MILLION tokens, the unit
// providers publish in. Config-facing; converted to per-token internally.
type PAYGPrice struct {
	In     float64 `json:"in"`
	Cached float64 `json:"cached"`
	Out    float64 `json:"out"`
}

func (p PAYGPrice) perToken() modelPrice {
	return modelPrice{InUSD: p.In / 1e6, CachedUSD: p.Cached / 1e6, OutUSD: p.Out / 1e6}
}

// seedPaygPrices is the shipped price list, taken from the provider that
// actually serves this traffic: ollama.com/library/<model> publishes an exact
// per-million card, and it matches Z.ai's official API rate. Do NOT seed from
// a marketplace catalog headline - OpenRouter's catalog price is the cheapest
// of ~36 provider routes, which understated this traffic by 17x.
// Verified 2026-11-09.
func seedPaygPrices() map[string]PAYGPrice {
	return map[string]PAYGPrice{
		"glm-5.3":             {In: 1.40, Cached: 0.26, Out: 4.40},
		"glm-5.3-flash":       {In: 0.15, Cached: 0.03, Out: 0.50},
		"deepseek-v4.1-flash": {In: 0.30, Cached: 0.006, Out: 1.20},
		"kimi-k3":             {In: 3.00, Cached: 0.30, Out: 15.00},
	}
}

// resolvePrices builds one price per model NAME. Hand-set prices win: they
// name the provider the traffic goes to. The slug map x catalog is the
// fallback for everything else, and a fallback it should stay.
func resolvePrices(explicit map[string]PAYGPrice, modelMap map[string]string, catalog map[string]modelPrice) map[string]modelPrice {
	out := make(map[string]modelPrice, len(explicit)+len(modelMap))
	for model, p := range explicit {
		out[model] = p.perToken()
	}
	for model, slug := range modelMap {
		if _, ok := out[model]; ok {
			continue
		}
		if p, ok := catalog[slug]; ok {
			p.Slug = slug
			out[model] = p
		}
	}
	return out
}

// priceTable holds the parsed catalog in memory. Refreshes overwrite the
// whole map; a failed refresh keeps the last good table and flips stale —
// a price outage must never zero out the cost lines.
type priceTable struct {
	mu     sync.RWMutex
	prices map[string]modelPrice
	stale  bool // last fetch failed (or has not succeeded yet)
	lastOK time.Time
}

func (t *priceTable) get(slug string) (modelPrice, bool) {
	t.mu.RLock()
	defer t.mu.RUnlock()
	p, ok := t.prices[slug]
	return p, ok
}

func (t *priceTable) isStale() bool {
	t.mu.RLock()
	defer t.mu.RUnlock()
	// Never fetched = no prices yet = stale, same warning as a failed
	// refresh: the UI must tell the user prices are not trustworthy.
	return t.stale || t.lastOK.IsZero()
}

// refresh fetches the catalog and swaps the price map on success. On any
// failure the previous map stays and stale is set. Never zero.
func (t *priceTable) refresh(url string) {
	client := &http.Client{Timeout: priceFetchTimeout}
	resp, err := client.Get(url)
	if err == nil {
		if resp.StatusCode == http.StatusOK {
			var body []byte
			body, err = io.ReadAll(resp.Body)
			if err == nil {
				if prices := parsePrices(body); len(prices) > 0 {
					t.mu.Lock()
					t.prices = prices
					t.stale = false
					t.lastOK = time.Now()
					t.mu.Unlock()
					resp.Body.Close()
					return
				}
				err = fmt.Errorf("catalog had no parsable prices")
			}
		} else {
			err = fmt.Errorf("HTTP %d", resp.StatusCode)
		}
		resp.Body.Close()
	}
	t.mu.Lock()
	t.stale = true
	t.mu.Unlock()
	log.Printf("warning: OpenRouter price refresh failed, serving last good prices: %v", err)
}

// orCatalog is the slice of the OpenRouter catalog shape keypool consumes.
// pricing.prompt / pricing.completion are USD-per-token STRINGS.
type orCatalog struct {
	Data []struct {
		ID      string `json:"id"`
		Pricing struct {
			Prompt     string `json:"prompt"`
			Completion string `json:"completion"`
		} `json:"pricing"`
	} `json:"data"`
}

// parsePrices converts the catalog body into exact-slug → price entries.
// Entries with an empty or non-numeric pricing string are skipped — a
// missing price must never parse as 0 (a free model's price is legitimately
// "0"; "" and null mean "not priced here", not free).
func parsePrices(body []byte) map[string]modelPrice {
	var c orCatalog
	if json.Unmarshal(body, &c) != nil {
		return nil
	}
	prices := make(map[string]modelPrice, len(c.Data))
	for _, m := range c.Data {
		if m.ID == "" {
			continue
		}
		in, err := strconv.ParseFloat(m.Pricing.Prompt, 64)
		if err != nil {
			continue
		}
		out, err := strconv.ParseFloat(m.Pricing.Completion, 64)
		if err != nil {
			continue
		}
		prices[m.ID] = modelPrice{InUSD: in, OutUSD: out}
	}
	return prices
}

// seedPaygModels is the shipped model map: exact ollama model name →
// OpenRouter slug. Users add entries via the payg_models config key.
// EXACT MATCH LAW: lookup is a plain map hit. Substring/normalized matching
// would grab priced siblings (z-ai/glm-5.3-prime is 35x z-ai/glm-5.3 on
// prompt tokens) — never loosen this.
func seedPaygModels() map[string]string {
	return map[string]string{"glm-5.3": "z-ai/glm-5.3"}
}

// PAYGModelCost is one per-model cost row in the /stats snapshot.
type PAYGModelCost struct {
	Model        string  `json:"model"`
	Slug         string  `json:"slug,omitempty"` // empty = priced by hand, or unmapped
	Mapped       bool    `json:"mapped"`
	PromptTokens int64   `json:"prompt_tokens"`
	CachedTokens int64   `json:"cached_tokens"` // of PromptTokens
	OutputTokens int64   `json:"output_tokens"`
	CostUSD      float64 `json:"cost_usd"` // 0 for unmapped models
}

// PAYGBreakdown is the PAYG block inside the snapshot's stats — pushed via
// both /stats and /events (shared serialization, no extra endpoint).
// Unmapped models are listed with cost 0 and mapped=false — the UI renders
// them "no price", the honest answer, not a guess.
type PAYGBreakdown struct {
	Month         string          `json:"month"`
	MonthTotalUSD float64         `json:"month_total_usd"`
	PricesStale   bool            `json:"prices_stale"`
	ByModel       []PAYGModelCost `json:"by_model"`
	ByDay         []PAYGDayCost   `json:"by_day"` // per-day cost, priced models only
}

// PAYGDayCost is one day's cost line in the /stats snapshot.
type PAYGDayCost struct {
	Day     string  `json:"day"` // YYYY-MM-DD, server-local
	CostUSD float64 `json:"cost_usd"`
}

// TokenRow is one (day, model) token sum from the event log, pre-cost.
type TokenRow struct {
	Day          string
	Model        string
	PromptTokens int64
	CachedTokens int64 // of PromptTokens, served from the prompt cache
	OutputTokens int64
}

// cost prices one row: the uncached remainder at the input rate, the cached
// part at the cache rate. Clamped so a row can never discount more input than
// it has - the anthropic shape reports cache reads outside input_tokens.
func (r TokenRow) cost(p modelPrice) float64 {
	cached := r.CachedTokens
	if cached > r.PromptTokens || cached < 0 {
		// Inconsistent row (cache reads counted outside the prompt, or a
		// negative): do not guess a discount. Full input rate is the honest
		// answer, and the only one that cannot overstate what was saved.
		cached = 0
	}
	cachedRate := p.CachedUSD
	if cachedRate <= 0 {
		cachedRate = p.InUSD
	}
	return float64(r.PromptTokens-cached)*p.InUSD +
		float64(cached)*cachedRate +
		float64(r.OutputTokens)*p.OutUSD
}

// computePAYG multiplies month-scoped token sums by the price table. Pure
// function — store fetch and price/map plumbing stay at the callers.
// A mapped model without a known price (stale/empty table) renders
// unmapped-for-now: costs stay 0 rather than guessed.
func computePAYG(month time.Time, rows []TokenRow, prices map[string]modelPrice) PAYGBreakdown {
	out := PAYGBreakdown{
		Month:   month.Format("2006-01"),
		ByModel: []PAYGModelCost{},
		ByDay:   []PAYGDayCost{},
	}
	idx := map[string]int{} // model → by_model index
	// SQL returns day-major rows (GROUP BY day ORDER BY day); first sight of
	// a day appends its ByDay slot, so ByDay comes out day-ordered.
	dayIdx := map[string]int{}
	for _, r := range rows {
		i, ok := idx[r.Model]
		if !ok {
			i = len(out.ByModel)
			idx[r.Model] = i
			out.ByModel = append(out.ByModel, PAYGModelCost{Model: r.Model})
		}
		entry := &out.ByModel[i]
		entry.PromptTokens += r.PromptTokens
		entry.CachedTokens += r.CachedTokens
		entry.OutputTokens += r.OutputTokens
		if p, priced := prices[r.Model]; priced {
			entry.Slug = p.Slug
			entry.Mapped = true
			cost := r.cost(p)
			entry.CostUSD += cost
			out.MonthTotalUSD += cost
			j, seen := dayIdx[r.Day]
			if !seen {
				j = len(out.ByDay)
				dayIdx[r.Day] = j
				out.ByDay = append(out.ByDay, PAYGDayCost{Day: r.Day})
			}
			out.ByDay[j].CostUSD += cost
		}
	}
	// Deterministic breakdown: biggest cost first, token-volume tiebreak.
	slices.SortFunc(out.ByModel, func(a, b PAYGModelCost) int {
		if a.CostUSD != b.CostUSD {
			return cmp.Compare(b.CostUSD, a.CostUSD)
		}
		return cmp.Compare(b.PromptTokens+b.OutputTokens, a.PromptTokens+a.OutputTokens)
	})
	return out
}

// paygCache holds the last computed PAYG block. The aggregate is a
// month-scoped GROUP BY over the event log, measured at ~140ms against the
// live store. Snapshot() is rebuilt on every notify(), which fires twice per
// proxied request - so the aggregate must never run there. paygLoop
// recomputes it off the request path; Snapshot() serves this cache.
type paygCache struct {
	mu    sync.RWMutex
	block PAYGBreakdown
}

func (c *paygCache) set(b PAYGBreakdown) {
	c.mu.Lock()
	c.block = b
	c.mu.Unlock()
}

// get returns the last block and whether one has been computed yet.
func (c *paygCache) get() (PAYGBreakdown, bool) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.block, c.block.Month != ""
}

// emptyPAYG is the shape served before the first compute lands: $0.00, not a
// missing block (the UI renders it, the JSON stays array-typed).
func emptyPAYG() PAYGBreakdown {
	return PAYGBreakdown{
		Month:   time.Now().Format("2006-01"),
		ByModel: []PAYGModelCost{},
		ByDay:   []PAYGDayCost{},
	}
}

// paygSnapshot serves the cached block. It must never touch the store: this
// runs on the per-request path via Snapshot().
func (s *Server) paygSnapshot() PAYGBreakdown {
	if s.payg == nil {
		return emptyPAYG()
	}
	if b, ok := s.payg.get(); ok {
		return b
	}
	return emptyPAYG()
}

// paygCompute builds the PAYG block: month-scoped token sums from the event
// log times the in-memory OpenRouter price table. Called from paygLoop only,
// never from the request path.
func (s *Server) paygCompute() PAYGBreakdown {
	now := time.Now()
	out := PAYGBreakdown{
		Month:   now.Format("2006-01"),
		ByModel: []PAYGModelCost{},
	}
	s.cfgMu.RLock()
	modelMap := s.cfg.PAYGModels
	explicit := s.cfg.PAYGPrices
	s.cfgMu.RUnlock()
	if modelMap == nil {
		modelMap = seedPaygModels()
	}
	if explicit == nil {
		explicit = seedPaygPrices()
	}
	if s.prices == nil {
		out.PricesStale = true
		return out
	}
	out.PricesStale = s.prices.isStale()
	if s.store == nil {
		return out
	}
	rows, err := s.store.MonthTokens(now.Year(), int(now.Month()))
	if err != nil {
		log.Printf("warning: payg token aggregate: %v", err)
		return out
	}
	// Snapshot the price map under RLock so computePAYG stays pure.
	s.prices.mu.RLock()
	prices := make(map[string]modelPrice, len(s.prices.prices))
	for slug, p := range s.prices.prices {
		prices[slug] = p
	}
	s.prices.mu.RUnlock()
	return computePAYG(now, rows, resolvePrices(explicit, modelMap, prices))
}

// paygLoop computes once at startup, then every paygRefreshEvery. It is also
// the rollup writer: each tick rebuilds the two days live traffic can touch
// (today and yesterday — a request that crosses local midnight lands on one of
// them), then recomputes the month cost from the freshly built rows.
// ponytail: ceiling - the cost line lags real traffic by up to one tick;
// monthly spend does not need live precision. Upgrade path: invalidate from
// the event-insert path if a live counter is ever wanted.
func (s *Server) paygLoop() {
	s.rollupRecent()
	s.refreshStats()
	s.payg.set(s.paygCompute())
	ticker := time.NewTicker(paygRefreshEvery)
	defer ticker.Stop()
	for range ticker.C {
		s.rollupRecent()
		s.refreshStats()
		s.payg.set(s.paygCompute())
	}
}

// refreshStats republishes the dashboard counters after the ticker's rollup
// write. It runs here, next to rollupRecent and off the request path: the sum
// is over rollup rows, and Snapshot() - called twice per proxied request -
// only reads atomics.
func (s *Server) refreshStats() {
	if err := s.statsFromDaily(); err != nil {
		log.Printf("warning: stats from daily: %v", err)
	}
}

// rollupRecent rebuilds the `daily` rows that can still change from the event
// log: today and yesterday, plus tomorrow.
//
// Tomorrow is here for the dashboard counters, not for traffic. They are summed
// from `daily` (Store.StatsTotals), so a request stamped after local midnight -
// a clock that jumped, a row carried in from another copy - has to land in a
// rollup that someone owns, or /stats quietly under-reports it forever. An empty
// tomorrow costs one indexed range scan per tick. Older days cannot receive new
// events, so they are built once by the boot backfill and left alone.
func (s *Server) rollupRecent() {
	if s.store == nil {
		return
	}
	now := time.Now()
	for _, day := range []string{
		localDay(now.AddDate(0, 0, 1)),
		localDay(now),
		localDay(now.AddDate(0, 0, -1)),
	} {
		if err := s.store.RebuildDay(day); err != nil {
			log.Printf("warning: rollup %s: %v", day, err)
		}
	}
}

// refreshLoop fetches the catalog once at startup and every 24h after.
// Returns immediately when the URL is blank (tests blank it to stay offline).
func refreshLoop(t *priceTable) {
	if openRouterModelsURL == "" {
		return
	}
	t.refresh(openRouterModelsURL)
	ticker := time.NewTicker(24 * time.Hour)
	defer ticker.Stop()
	for range ticker.C {
		t.refresh(openRouterModelsURL)
	}
}
