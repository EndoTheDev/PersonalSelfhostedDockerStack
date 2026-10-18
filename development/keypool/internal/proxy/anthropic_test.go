package proxy

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

func mustTestKey(t *testing.T) []byte {
	t.Helper()
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		t.Fatal(err)
	}
	return b
}

// Non-streaming /v1/messages body: anthropic usage (input_tokens/output_tokens
// nested under "usage").
func TestReadTokenMetricsAnthropicMessages(t *testing.T) {
	resp := &http.Response{
		StatusCode: 200,
		Header:     http.Header{"Content-Type": []string{"application/json"}},
		Body: io.NopCloser(strings.NewReader(
			`{"id":"msg_1","type":"message","role":"assistant","model":"gemma4:31b","content":[{"type":"text","text":"pong"}],"stop_reason":"end_turn","usage":{"input_tokens":20,"cache_read_input_tokens":0,"output_tokens":2}}`)),
	}
	m := readTokenMetrics(resp, "gemma4:31b")
	defer resp.Body.Close()
	if _, err := io.ReadAll(resp.Body); err != nil {
		t.Fatalf("body not re-wrapped: %v", err)
	}
	if m.PromptTokens != 20 || m.OutputTokens != 2 {
		t.Fatalf("anthropic usage not captured: got prompt=%d output=%d, want 20/2", m.PromptTokens, m.OutputTokens)
	}
}

// Non-streaming /v1/responses body: same input_tokens naming at top level.
func TestReadTokenMetricsResponses(t *testing.T) {
	resp := &http.Response{
		StatusCode: 200,
		Header:     http.Header{"Content-Type": []string{"application/json"}},
		Body: io.NopCloser(strings.NewReader(
			`{"id":"resp_1","object":"response","model":"gemma4:31b","output":[{"type":"message","content":[{"type":"output_text","text":"pong"}]}],"usage":{"input_tokens":20,"output_tokens":2,"total_tokens":22}}`)),
	}
	m := readTokenMetrics(resp, "gemma4:31b")
	defer resp.Body.Close()
	if m.PromptTokens != 20 || m.OutputTokens != 2 {
		t.Fatalf("responses usage not captured: got prompt=%d output=%d", m.PromptTokens, m.OutputTokens)
	}
}

// Anthropic SSE stream: prompt tokens from message_start, final totals from
// message_delta, and byte-for-byte passthrough.
func TestMetricReaderAnthropicSSE(t *testing.T) {
	stream := "" +
		"event: message_start\n" +
		`data: {"type":"message_start","message":{"id":"msg_1","type":"message","role":"assistant","model":"gemma4:31b","content":[],"usage":{"input_tokens":9,"output_tokens":0}}}` + "\n\n" +
			"event: content_block_start\n" +
			`data: {"type":"content_block_start","index":0,"content_block":{"type":"thinking","thinking":""}}` + "\n\n" +
			"event: content_block_delta\n" +
			`data: {"type":"content_block_delta","index":0,"delta":{"type":"thinking_delta","thinking":"hmm"}}` + "\n\n" +
			"event: content_block_stop\n" +
			`data: {"type":"content_block_stop","index":0}` + "\n\n" +
			"event: content_block_start\n" +
			`data: {"type":"content_block_start","index":1,"content_block":{"type":"text","text":""}}` + "\n\n" +
			"event: content_block_delta\n" +
			`data: {"type":"content_block_delta","index":1,"delta":{"type":"text_delta","text":"pong"}}` + "\n\n" +
			"event: content_block_stop\n" +
			`data: {"type":"content_block_stop","index":1}` + "\n\n" +
		"event: message_delta\n" +
		`data: {"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"input_tokens":20,"cache_read_input_tokens":0,"output_tokens":2}}` + "\n\n" +
		"event: message_stop\n" +
		`data: {"type":"message_stop"}` + "\n\n"

	var done bool
	sm := &tokenMetrics{Model: "gemma4:31b"}
	r := &metricReader{src: io.NopCloser(strings.NewReader(stream)), metrics: sm}
	r.onDone = func() { done = true }

	out, err := io.ReadAll(r)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if !done {
		t.Fatal("onDone never fired")
	}
	if !bytes.Equal(out, []byte(stream)) {
		t.Fatal("SSE bytes must pass through unchanged")
	}
	if sm.PromptTokens != 20 || sm.OutputTokens != 2 {
		t.Fatalf("anthropic SSE usage not captured: got prompt=%d output=%d, want 20/2", sm.PromptTokens, sm.OutputTokens)
	}
}

// Responses SSE stream: usage only arrives at response.completed.
func TestMetricReaderResponsesSSE(t *testing.T) {
	stream := "" +
		`data: {"type":"response.created","response":{"id":"resp_1"}}` + "\n\n" +
		`data: {"type":"response.output_text.delta","delta":"pong"}` + "\n\n" +
		`data: {"type":"response.completed","response":{"id":"resp_1","usage":{"input_tokens":20,"output_tokens":2,"total_tokens":22}}}` + "\n\n"

	sm := &tokenMetrics{Model: "gemma4:31b"}
	r := &metricReader{src: io.NopCloser(strings.NewReader(stream)), metrics: sm}
	r.onDone = func() {}
	if _, err := io.ReadAll(r); err != nil {
		t.Fatal(err)
	}
	if sm.PromptTokens != 20 || sm.OutputTokens != 2 {
		t.Fatalf("responses SSE usage not captured: got prompt=%d output=%d", sm.PromptTokens, sm.OutputTokens)
	}
}

// Error messages must be extracted from both flat and nested error shapes.
func TestReadErrorMessageNestedError(t *testing.T) {
	cases := []struct {
		name string
		body string
		want string
	}{
		{
			name: "ollama flat",
			body: `{"error":"model not found"}`,
			want: "model not found",
		},
		{
			name: "anthropic nested",
			body: `{"type":"error","error":{"type":"api_error","message":"model was retired. Try glm-5.3-flash:cloud."},"request_id":"req_1"}`,
			want: "model was retired. Try glm-5.3-flash:cloud.",
		},
		{
			name: "openai nested",
			body: `{"error":{"message":"Invalid request"},"request_id":"req_1"}`,
			want: "Invalid request",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			resp := &http.Response{
				StatusCode: http.StatusGone,
				Body:       io.NopCloser(strings.NewReader(tc.body)),
			}
			if got := readErrorMessage(resp); got != tc.want {
				t.Fatalf("error message = %q, want %q", got, tc.want)
			}
			resp.Body.Close()
		})
	}
}

// exec must swap auth: client's x-api-key and Authorization dropped, pool
// key sent as Authorization: Bearer. Other client headers pass through.
func TestExecSwapsAuthHeaders(t *testing.T) {
	var gotXAPIKey, gotAuth, gotVersion string
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotXAPIKey = r.Header.Get("X-Api-Key")
		gotAuth = r.Header.Get("Authorization")
		gotVersion = r.Header.Get("Anthropic-Version")
	}))
	defer up.Close()

	cfg := Config{Upstream: up.URL, Port: "0", MasterKey: mustTestKey(t)}
	srv, err := NewServer(cfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	rt := newRetryTransport(func(string, ...any) {}, srv.st, srv)

	req, _ := http.NewRequestWithContext(t.Context(), http.MethodPost, up.URL, strings.NewReader(`{}`))
	req.Header.Set("X-Api-Key", "sk-client-secret")
	req.Header.Set("Authorization", "Bearer client-auth")
	req.Header.Set("Anthropic-Version", "2023-06-01")
	resp, err := rt.exec(t.Context(), req, "sk-pool-key-1", []byte(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if gotXAPIKey != "" {
		t.Fatalf("client x-api-key must not reach upstream, got %q", gotXAPIKey)
	}
	if gotAuth != "Bearer sk-pool-key-1" {
		t.Fatalf("upstream auth = %q, want Bearer pool key", gotAuth)
	}
	if gotVersion != "2023-06-01" {
		t.Fatalf("anthropic-version must pass through, got %q", gotVersion)
	}
}

// Two consecutive /v1/messages requests through the transport must draw
// different pooled keys (lru rotation, same treatment as /api/chat and
// /v1/chat/completions).
func TestRoundTripRotatesPooledKeys(t *testing.T) {
	var mu sync.Mutex
	var gotAuth []string
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		gotAuth = append(gotAuth, r.Header.Get("Authorization"))
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		io.WriteString(w, `{"id":"msg_1","type":"message","role":"assistant","content":[{"type":"text","text":"pong"}],"stop_reason":"end_turn","usage":{"input_tokens":20,"output_tokens":2}}`)
	}))
	defer up.Close()

	rt, _ := newTestTransport(t, up.URL)
	body := `{"model":"gemma4:31b","max_tokens":64,"messages":[{"role":"user","content":"ping"}]}`
	for i := 0; i < 2; i++ {
		req, _ := http.NewRequestWithContext(context.Background(), http.MethodPost, up.URL+"/v1/messages", strings.NewReader(body))
		req.Header.Set("X-Api-Key", "«redacted:sk-…»")
		req.Header.Set("Content-Type", "application/json")
		resp, err := rt.RoundTrip(req)
		if err != nil {
			t.Fatalf("RoundTrip %d: %v", i+1, err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("RoundTrip %d: status %d", i+1, resp.StatusCode)
		}
	}
	mu.Lock()
	defer mu.Unlock()
	if len(gotAuth) != 2 {
		t.Fatalf("upstream saw %d requests, want 2", len(gotAuth))
	}
	if gotAuth[0] == "" || gotAuth[1] == "" {
		t.Fatalf("requests must carry pooled keys upstream: %q, %q", gotAuth[0], gotAuth[1])
	}
	if gotAuth[0] == gotAuth[1] {
		t.Fatalf("two consecutive requests must rotate keys: both drew %q", gotAuth[0])
	}
}

// Tool-call roundtrip: client tool defs and tool_use/tool_result content pass
// through compression and the auth swap unmodified, and an upstream tool_use
// block reaches the client byte-identical.
func TestRoundTripPassesAnthropicToolCall(t *testing.T) {
	respBody := `{"id":"msg_1","type":"message","role":"assistant","model":"gemma4:31b","content":[{"type":"tool_use","id":"toolu_1","name":"get_weather","input":{"city":"Tokyo"}}],"stop_reason":"tool_use","usage":{"input_tokens":100,"output_tokens":20}}`
	var gotBody []byte
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotBody, _ = io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		io.WriteString(w, respBody)
	}))
	defer up.Close()

	rt, srv := newTestTransport(t, up.URL)
	srv.compMu.Lock()
	srv.compression = CompressionSettings{Enabled: true, RemoveDupes: true}
	srv.compMu.Unlock()

	reqBody := `{"model":"gemma4:31b","max_tokens":128,"tools":[{"name":"get_weather","description":"current weather","input_schema":{"type":"object","properties":{"city":{"type":"string"}},"required":["city"]}}],"messages":[{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_0","content":"sunny, 28c"},{"type":"text","text":"and in Tokyo?"}]}]}`
	req, _ := http.NewRequestWithContext(context.Background(), http.MethodPost, up.URL+"/v1/messages", strings.NewReader(reqBody))
	req.Header.Set("X-Api-Key", "«redacted:sk-…»")
	req.Header.Set("Content-Type", "application/json")
	resp, err := rt.RoundTrip(req)
	if err != nil {
		t.Fatalf("RoundTrip: %v", err)
	}
	defer resp.Body.Close()
	out, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read response: %v", err)
	}
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status %d: %s", resp.StatusCode, out)
	}
	if string(out) != respBody {
		t.Fatalf("tool_use block must reach client unchanged:\ngot:  %s\nwant: %s", out, respBody)
	}

	var upstream struct {
		Tools    []json.RawMessage `json:"tools"`
		Messages []struct {
			Content json.RawMessage `json:"content"`
		} `json:"messages"`
	}
	if err := json.Unmarshal(gotBody, &upstream); err != nil {
		t.Fatalf("upstream body invalid: %v (%s)", err, gotBody)
	}
	if len(upstream.Tools) != 1 || !strings.Contains(string(upstream.Tools[0]), `"get_weather"`) {
		t.Fatalf("client tool defs not forwarded intact: %s", gotBody)
	}
	if len(upstream.Messages) == 0 || !strings.Contains(string(upstream.Messages[0].Content), `"toolu_0"`) {
		t.Fatalf("tool_result message content not forwarded: %s", gotBody)
	}
}

// Two consecutive anthropic block-only messages (tool_use, thinking — no text
// blocks) must never be dropped as consecutive duplicates by pass 4.
func TestCompressKeepsBlockOnlyMessages(t *testing.T) {
	cfg := CompressionSettings{Enabled: true, RemoveDupes: true}
	body := `{"model":"m","messages":[
		{"role":"assistant","content":[{"type":"thinking","thinking":"hmm"}]},
		{"role":"assistant","content":[{"type":"tool_use","id":"t1","name":"get_weather","input":{"city":"Tokyo"}}]}
	]}`
	out := compressBody([]byte(body), "m", cfg)
	var parsed struct {
		Messages []json.RawMessage `json:"messages"`
	}
	if err := json.Unmarshal(out, &parsed); err != nil {
		t.Fatalf("compressed body invalid: %v (out=%s)", err, out)
	}
	if len(parsed.Messages) != 2 {
		t.Fatalf("block-only message dropped as dupe: %d messages left, want 2 (out=%s)", len(parsed.Messages), out)
	}
}
