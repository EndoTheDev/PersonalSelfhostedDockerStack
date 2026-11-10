package proxy

import (
	"context"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// The gated properties for the TPS metric (card t_bb86b1d2):
//   1. StreamDuration stamped on stream end — streamed shape
//   2. StreamDuration stays 0 on the non-streamed shape, where the ollama
//      native eval_duration carries the timing instead
//   3. TPS math: aggregate tok/s = output tokens / streamed seconds
//      (stream_ms for streaming, eval_duration ns → s for non-streamed)

// ndjsonUpstream serves an ollama-style NDJSON stream: two content chunks,
// then the done chunk with the native token/duration fields. flush + delay
// between chunks so the stamped stream duration is measurable. contentType
// matches what the upstream claims (application/x-ndjson normally; ollama
// cloud since 2026-10 also serves chat streams under application/json).
func ndjsonUpstream(t *testing.T, delay time.Duration, contentType string) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", contentType)
		f, _ := w.(http.Flusher)
		_, _ = io.WriteString(w, `{"model":"glm","message":{"content":"par"}}`+"\n")
		if f != nil {
			f.Flush()
		}
		time.Sleep(delay)
		_, _ = io.WriteString(w, `{"model":"glm","message":{"content":"tial"}}`+"\n")
		if f != nil {
			f.Flush()
		}
		time.Sleep(delay)
		_, _ = io.WriteString(w, `{"done":true,"prompt_eval_count":5,"eval_count":12,`+
			`"total_duration":900000000,"load_duration":1111,"prompt_eval_duration":2222,`+
			`"eval_duration":800000000}`+"\n")
	}))
	return srv
}

// jsonUpstream serves the non-streamed ollama chat shape: one application/json
// body carrying prompt_eval_count/eval_count/*_duration.
func jsonUpstream(t *testing.T) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"model":"glm","message":{"content":"hi"},"done":true,`+
			`"prompt_eval_count":5,"eval_count":12,"eval_duration":800000000}`)
	}))
}

// newStoreTransport is newTestTransport with a real store behind the server
// so event rows (and the stream_ms backfill) can be verified end to end.
func newStoreTransport(t *testing.T, upstream string) (*retryTransport, *Server, *Store) {
	t.Helper()
	cfg := Config{
		Upstream:  upstream,
		Cooldown:  Duration(60 * time.Second),
		Port:      "0",
		Timeout:   Duration(10 * time.Second),
		MasterKey: mustMasterKey(t),
	}
	store := mustStore(t)
	srv, err := NewServer(cfg, store)
	if err != nil {
		t.Fatalf("new server: %v", err)
	}
	t.Cleanup(func() { srv.Shutdown(context.Background()) })
	srv.poolMu.Lock()
	srv.pool = &keyPool{keys: []*keyState{{key: "k1"}, {key: "k2"}}, store: store}
	srv.poolMu.Unlock()
	rt := newRetryTransport(func(string, ...any) {}, srv.st, srv)
	return rt, srv, store
}

// waitFor polls cond until it holds or the deadline passes — onDone runs
// inside the final Read, but keep the assertions robust against any deferred
// close path too.
func waitFor(t *testing.T, cond func() bool, msg string) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal(msg)
}

// TestStreamDurationStampedOnStreamEnd (streamed shape): after the stream is
// consumed, the ring entry and the DB event row must both carry the stamped
// stream duration plus the backfilled token counts.
func TestStreamDurationStampedOnStreamEnd(t *testing.T) {
	up := ndjsonUpstream(t, 60*time.Millisecond, "application/x-ndjson")
	defer up.Close()
	rt, srv, store := newStoreTransport(t, up.URL)

	req, _ := http.NewRequestWithContext(context.Background(), http.MethodPost, up.URL+"/api/chat",
		strings.NewReader(`{"model":"glm"}`))
	resp, err := rt.RoundTrip(req)
	if err != nil {
		t.Fatalf("RoundTrip: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = body
	resp.Body.Close()

	waitFor(t, func() bool {
		recent := srv.st.log.Snapshot()
		return len(recent) > 0 && recent[0].StreamDuration > 0
	}, "stream duration never stamped on the ring entry")

	entry := srv.st.log.Snapshot()[0]
	if entry.StreamDuration < 100 { // two 60ms pauses — scheduler jitter margin
		t.Fatalf("stream_duration_ms = %d, want ≥ 100", entry.StreamDuration)
	}
	if entry.OutputTokens != 12 || entry.PromptTokens != 5 {
		t.Fatalf("tokens = %d/%d, want 5/12", entry.PromptTokens, entry.OutputTokens)
	}
	if entry.EvalDuration != 800000000 {
		t.Fatalf("eval_duration = %d, want 800000000 (ns)", entry.EvalDuration)
	}

	// The stamp must survive to the DB row (stream end backfill path).
	waitFor(t, func() bool {
		evs, err := store.RecentEvents(1)
		return err == nil && len(evs) == 1 && evs[0].StreamMs > 0
	}, "stream_ms never persisted to the events row")
	evs, _ := store.RecentEvents(1)
	if evs[0].StreamMs != entry.StreamDuration {
		t.Fatalf("db stream_ms = %d, ring = %d (must match)", evs[0].StreamMs, entry.StreamDuration)
	}
}

// TestNativeTimingsCarriedOnNonStreamed (non-streamed shape): explicit
// stream:false — no stream duration is stamped (nothing streamed), but
// eval_duration/eval_count land on the entry — the native timings the TPS
// column derives from.
func TestNativeTimingsCarriedOnNonStreamed(t *testing.T) {
	up := jsonUpstream(t)
	defer up.Close()
	rt, srv, _ := newStoreTransport(t, up.URL)

	req, _ := http.NewRequestWithContext(context.Background(), http.MethodPost, up.URL+"/api/chat",
		strings.NewReader(`{"model":"glm","stream":false}`))
	resp, err := rt.RoundTrip(req)
	if err != nil {
		t.Fatalf("RoundTrip: %v", err)
	}
	io.Copy(io.Discard, resp.Body)
	resp.Body.Close()

	waitFor(t, func() bool {
		recent := srv.st.log.Snapshot()
		return len(recent) > 0 && recent[0].EvalDuration != 0
	}, "native eval_duration never reached the non-streamed entry")

	entry := srv.st.log.Snapshot()[0]
	if entry.StreamDuration != 0 {
		t.Fatalf("non-streamed row must have stream_duration_ms = 0, got %d", entry.StreamDuration)
	}
	if entry.OutputTokens != 12 || entry.EvalDuration != 800000000 {
		t.Fatalf("native timings missing: %+v", entry)
	}
}

// TestMetricsAggregateTPS pins the TPS math: tok/s = output tokens over
// streamed seconds, seconds from stream_ms when stamped or eval_duration
// converted from ns otherwise. Rows with neither add tokens but no seconds.
func TestMetricsAggregateTPS(t *testing.T) {
	s := mustStore(t)
	ts := time.Now().UnixMilli()
	// 100 tokens over 10s (stream_ms) = 10 tok/s
	if _, err := s.InsertEvent(Event{TS: ts, Method: "POST", Path: "/api/chat",
		Status: 200, Model: "glm", OutputTokens: 100, StreamMs: 10000}); err != nil {
		t.Fatalf("seed: %v", err)
	}
	// 50 tokens over 5s (eval_duration 5e9 ns) = 10 tok/s
	if _, err := s.InsertEvent(Event{TS: ts, Method: "POST", Path: "/api/chat",
		Status: 200, Model: "glm", OutputTokens: 50, EvalDuration: 5000000000}); err != nil {
		t.Fatalf("seed: %v", err)
	}
	// No timing at all: 30 tokens, 0 seconds (dilutes the aggregate).
	if _, err := s.InsertEvent(Event{TS: ts, Method: "POST", Path: "/api/chat",
		Status: 200, Model: "glm", OutputTokens: 30}); err != nil {
		t.Fatalf("seed: %v", err)
	}
	mustRollup(t, s)

	m, err := s.Metrics(0)
	if err != nil {
		t.Fatalf("metrics: %v", err)
	}
	// Per-request rates: 10, 10, and one un-timed row excluded by AVG → 10.
	if want := 10.0; math.Abs(m.Totals.AvgTokPerSec-want) > 0.001 {
		t.Fatalf("totals avg_tps = %v, want %v (un-timed rows excluded, not diluted)", m.Totals.AvgTokPerSec, want)
	}
	if len(m.ByModel) != 1 {
		t.Fatalf("want 1 model row, got %+v", m.ByModel)
	}
	if want := 10.0; math.Abs(m.ByModel[0].AvgTokPerSec-want) > 0.001 {
		t.Fatalf("by_model avg_tps = %v, want %v", m.ByModel[0].AvgTokPerSec, want)
	}

	// By-key: rate must survive the join to keys (unqualified column refs).
	if _, err := s.AddProvider("ollama", "https://ollama.com"); err != nil {
		t.Fatalf("provider: %v", err)
	}
	pid, _ := s.FirstProviderID()
	keyID, err := s.addKeyRaw(pid, "k", "")
	if err != nil {
		t.Fatalf("key: %v", err)
	}
	if _, err := s.InsertEvent(Event{TS: ts, Method: "POST", Path: "/api/chat",
		Status: 200, Model: "glm", OutputTokens: 10, StreamMs: 10000}); err != nil {
		t.Fatalf("seed: %v", err)
	}
	// Attach the new event to the key: raw UPDATE — InsertEvent takes no key.
	// By id: ts is shared with every seeded row above.
	if _, err := s.db.Exec(`UPDATE events SET key_id = ? WHERE id = ?`, keyID, 4); err != nil {
		t.Fatalf("attach key: %v", err)
	}
	mustRollup(t, s)
	m, err = s.Metrics(0)
	if err != nil {
		t.Fatalf("metrics: %v", err)
	}
	if want := 1.0; math.Abs(m.ByKey[0].AvgTokPerSec-want) > 0.001 {
		t.Fatalf("by_key avg_tps = %v, want %v (only the key-attached row carries timing: 10 tokens / 10 s)", m.ByKey[0].AvgTokPerSec, want)
	}
}

// TestJSONDisguisedChatStream pins the 2026-10 ollama cloud drift: /api/chat
// streams NDJSON under Content-Type: application/json. The stream flag
// (explicit here, omitted = true) must trigger the wrap so tokens AND the
// stream duration are captured on this drift shape.
func TestJSONDisguisedChatStream(t *testing.T) {
	up := ndjsonUpstream(t, 60*time.Millisecond, "application/json")
	defer up.Close()
	rt, srv, store := newStoreTransport(t, up.URL)

	req, _ := http.NewRequestWithContext(context.Background(), http.MethodPost, up.URL+"/api/chat",
		strings.NewReader(`{"model":"glm","stream":true}`))
	resp, err := rt.RoundTrip(req)
	if err != nil {
		t.Fatalf("RoundTrip: %v", err)
	}
	io.Copy(io.Discard, resp.Body)
	resp.Body.Close()

	waitFor(t, func() bool {
		recent := srv.st.log.Snapshot()
		return len(recent) > 0 && recent[0].StreamDuration > 0
	}, "JSON-disguised chat stream: duration never stamped")
	entry := srv.st.log.Snapshot()[0]
	if entry.OutputTokens != 12 || entry.StreamDuration < 100 {
		t.Fatalf("JSON-disguised stream entry wrong: %+v", entry)
	}
	evs, err := store.RecentEvents(1)
	if err != nil || len(evs) != 1 || evs[0].StreamMs == 0 {
		t.Fatalf("JSON-disguised stream: db stream_ms missing: %v %+v", err, evs)
	}
}

// TestStreamlessJSONEndpointNotWrapped pins the web-mirror behavior: a JSON
// endpoint that never asks for streaming (web_search) must not be wrapped —
// no stream stamp, no idle-timeout timer risk, entry untouched.
func TestStreamlessJSONEndpointNotWrapped(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"results":["a","b"]}`)
	}))
	defer up.Close()
	rt, srv, _ := newStoreTransport(t, up.URL)

	req, _ := http.NewRequestWithContext(context.Background(), http.MethodPost, up.URL+"/api/web_search",
		strings.NewReader(`{"query":"x"}`))
	resp, err := rt.RoundTrip(req)
	if err != nil {
		t.Fatalf("RoundTrip: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if string(body) != `{"results":["a","b"]}` {
		t.Fatalf("client body corrupted: %q", body)
	}

	recent := srv.st.log.Snapshot()
	if len(recent) == 0 || recent[0].StreamDuration != 0 || recent[0].OutputTokens != 0 {
		t.Fatalf("stream-less JSON endpoint must stay unwrapped, got %+v", recent[0])
	}
}
