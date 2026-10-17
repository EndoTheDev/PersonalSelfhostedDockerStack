package proxy

import (
	"bytes"
	"crypto/rand"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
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
		`data: {"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}` + "\n\n" +
		"event: content_block_delta\n" +
		`data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"pong"}}` + "\n\n" +
		"event: content_block_stop\n" +
		`data: {"type":"content_block_stop","index":0}` + "\n\n" +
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
