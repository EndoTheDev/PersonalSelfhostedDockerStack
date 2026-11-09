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

// modelPrice is USD per token for one OpenRouter slug.
type modelPrice struct {
	InUSD  float64
	OutUSD float64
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
	Slug         string  `json:"slug,omitempty"` // empty = unmapped
	Mapped       bool    `json:"mapped"`
	PromptTokens int64   `json:"prompt_tokens"`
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
	OutputTokens int64
}

// computePAYG multiplies month-scoped token sums by the price table. Pure
// function — store fetch and price/map plumbing stay at the callers.
// A mapped model without a known price (stale/empty table) renders
// unmapped-for-now: costs stay 0 rather than guessed.
func computePAYG(month time.Time, rows []TokenRow, modelMap map[string]string, prices map[string]modelPrice) PAYGBreakdown {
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
		entry.OutputTokens += r.OutputTokens
		if slug, mapped := modelMap[r.Model]; mapped {
			entry.Slug = slug
			entry.Mapped = true
			if p, priced := prices[slug]; priced {
				cost := float64(r.PromptTokens)*p.InUSD + float64(r.OutputTokens)*p.OutUSD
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
	s.cfgMu.RUnlock()
	if modelMap == nil {
		modelMap = seedPaygModels()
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
	return computePAYG(now, rows, modelMap, prices)
}

// paygLoop computes once at startup, then every paygRefreshEvery.
// ponytail: ceiling - the cost line lags real traffic by up to one tick;
// monthly spend does not need live precision. Upgrade path: invalidate from
// the event-insert path if a live counter is ever wanted.
func (s *Server) paygLoop() {
	s.payg.set(s.paygCompute())
	ticker := time.NewTicker(paygRefreshEvery)
	defer ticker.Stop()
	for range ticker.C {
		s.payg.set(s.paygCompute())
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
