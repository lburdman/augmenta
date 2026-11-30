package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

// resetState clears the package-level last-request metadata so tests are
// independent of execution order.
func resetState(t *testing.T) {
	t.Helper()
	clear := func() {
		lastRequestMutex.Lock()
		lastRequestMeta = nil
		lastRequestMutex.Unlock()
	}
	clear()
	t.Cleanup(clear)
}

// newTestHandler builds the same routing as main(), wrapped in corsMiddleware.
func newTestHandler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /health", handleHealth)
	mux.HandleFunc("POST /complete", handleComplete)
	mux.HandleFunc("GET /last", handleLast)
	return corsMiddleware(mux)
}

func postComplete(h http.Handler, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, "/complete", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func getLast(h http.Handler) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/last", nil))
	return rec
}

func decodeMap(t *testing.T, rec *httptest.ResponseRecorder) map[string]string {
	t.Helper()
	var m map[string]string
	if err := json.Unmarshal(rec.Body.Bytes(), &m); err != nil {
		t.Fatalf("response is not valid JSON: %v (body=%q)", err, rec.Body.String())
	}
	return m
}

func sha256Hex(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

func TestHandleHealth(t *testing.T) {
	resetState(t)
	rec := httptest.NewRecorder()
	handleHealth(rec, httptest.NewRequest(http.MethodGet, "/health", nil))

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	if ct := rec.Header().Get("Content-Type"); ct != "application/json" {
		t.Errorf("Content-Type = %q, want application/json", ct)
	}
	if got := decodeMap(t, rec); len(got) != 1 || got["status"] != "ok" {
		t.Errorf("body = %v, want {\"status\":\"ok\"}", got)
	}
}

func TestHandleCompleteSuccess(t *testing.T) {
	resetState(t)
	h := newTestHandler()

	rec := postComplete(h, `{"requestId":"req-1","tenantId":"t1","sourceId":"s1","prompt":"hello world"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body=%s)", rec.Code, rec.Body.String())
	}
	if ct := rec.Header().Get("Content-Type"); ct != "application/json" {
		t.Errorf("Content-Type = %q, want application/json", ct)
	}
	var resp CompleteResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("invalid JSON: %v", err)
	}
	if resp.Output != "ECHO: hello world" {
		t.Errorf("output = %q, want %q", resp.Output, "ECHO: hello world")
	}
	if resp.RequestID != "req-1" {
		t.Errorf("requestId = %q, want req-1", resp.RequestID)
	}
}

func TestHandleCompleteErrors(t *testing.T) {
	tests := []struct {
		name    string
		body    string
		wantErr string
	}{
		{"invalid JSON", `{not json`, "Invalid JSON payload"},
		{"empty body", ``, "Invalid JSON payload"},
		{"missing requestId", `{"tenantId":"t","sourceId":"s","prompt":"hi"}`, "Missing requestId or prompt"},
		{"empty prompt", `{"requestId":"r","tenantId":"t","sourceId":"s","prompt":""}`, "Missing requestId or prompt"},
		{"missing prompt", `{"requestId":"r","tenantId":"t","sourceId":"s"}`, "Missing requestId or prompt"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			resetState(t)
			rec := postComplete(newTestHandler(), tc.body)
			if rec.Code != http.StatusBadRequest {
				t.Fatalf("status = %d, want 400", rec.Code)
			}
			if got := decodeMap(t, rec)["error"]; got != tc.wantErr {
				t.Errorf("error = %q, want %q", got, tc.wantErr)
			}
		})
	}
}

func TestHandleLastBeforeAnyRequest(t *testing.T) {
	resetState(t)
	rec := getLast(newTestHandler())
	if rec.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404", rec.Code)
	}
	if got := decodeMap(t, rec)["error"]; got != "No messages received yet" {
		t.Errorf("error = %q, want %q", got, "No messages received yet")
	}
}

func TestHandleLastAfterComplete(t *testing.T) {
	resetState(t)
	h := newTestHandler()
	const prompt = "super secret prompt text"

	if rec := postComplete(h, fmt.Sprintf(`{"requestId":"req-2","tenantId":"tenant-a","sourceId":"src-a","prompt":%q}`, prompt)); rec.Code != http.StatusOK {
		t.Fatalf("complete status = %d, want 200", rec.Code)
	}

	rec := getLast(h)
	if rec.Code != http.StatusOK {
		t.Fatalf("last status = %d, want 200", rec.Code)
	}
	if ct := rec.Header().Get("Content-Type"); ct != "application/json" {
		t.Errorf("Content-Type = %q, want application/json", ct)
	}
	got := decodeMap(t, rec)
	want := map[string]string{
		"requestId":   "req-2",
		"tenantId":    "tenant-a",
		"sourceId":    "src-a",
		"prompt_hash": sha256Hex(prompt),
	}
	if len(got) != len(want) {
		t.Errorf("unexpected fields in response: %v", got)
	}
	for k, v := range want {
		if got[k] != v {
			t.Errorf("%s = %q, want %q", k, got[k], v)
		}
	}
	if strings.Contains(rec.Body.String(), prompt) {
		t.Errorf("/last response leaks raw prompt: %s", rec.Body.String())
	}
}

func TestRejectedCompleteDoesNotOverwriteLast(t *testing.T) {
	resetState(t)
	h := newTestHandler()

	if rec := postComplete(h, `{"requestId":"keep-me","tenantId":"t","sourceId":"s","prompt":"original"}`); rec.Code != http.StatusOK {
		t.Fatalf("setup status = %d, want 200", rec.Code)
	}

	for _, body := range []string{
		`garbage`,
		`{"requestId":"","tenantId":"x","sourceId":"y","prompt":"other"}`,
		`{"requestId":"overwrite","tenantId":"x","sourceId":"y","prompt":""}`,
	} {
		if rec := postComplete(h, body); rec.Code != http.StatusBadRequest {
			t.Fatalf("body %q: status = %d, want 400", body, rec.Code)
		}
	}

	got := decodeMap(t, getLast(h))
	if got["requestId"] != "keep-me" || got["prompt_hash"] != sha256Hex("original") || got["tenantId"] != "t" || got["sourceId"] != "s" {
		t.Errorf("last metadata was overwritten by rejected request: %v", got)
	}
}

func TestCORSHeadersOnNormalResponse(t *testing.T) {
	resetState(t)
	rec := httptest.NewRecorder()
	newTestHandler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/health", nil))

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	if got := rec.Header().Get("Access-Control-Allow-Origin"); got != "*" {
		t.Errorf("Access-Control-Allow-Origin = %q, want *", got)
	}
	if rec.Header().Get("Access-Control-Allow-Methods") == "" {
		t.Error("Access-Control-Allow-Methods not set")
	}
	if rec.Header().Get("Access-Control-Allow-Headers") == "" {
		t.Error("Access-Control-Allow-Headers not set")
	}
}

func TestCORSOptionsShortCircuits(t *testing.T) {
	calls := 0
	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		w.WriteHeader(http.StatusTeapot)
	})
	h := corsMiddleware(next)

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodOptions, "/complete", nil))

	if rec.Code != http.StatusOK {
		t.Errorf("OPTIONS status = %d, want 200", rec.Code)
	}
	if calls != 0 {
		t.Errorf("wrapped handler called %d times for OPTIONS, want 0", calls)
	}
	if got := rec.Header().Get("Access-Control-Allow-Origin"); got != "*" {
		t.Errorf("Access-Control-Allow-Origin = %q, want *", got)
	}
	if rec.Header().Get("Access-Control-Allow-Methods") == "" || rec.Header().Get("Access-Control-Allow-Headers") == "" {
		t.Error("CORS method/header allowances missing on OPTIONS response")
	}

	// Non-OPTIONS requests do reach the wrapped handler.
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/x", nil))
	if calls != 1 {
		t.Errorf("wrapped handler calls = %d after GET, want 1", calls)
	}
	if rec.Code != http.StatusTeapot {
		t.Errorf("GET status = %d, want %d", rec.Code, http.StatusTeapot)
	}
}

func TestConcurrentCompleteThenLast(t *testing.T) {
	resetState(t)
	h := newTestHandler()

	const n = 20
	var wg sync.WaitGroup
	statuses := make([]int, n)
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			body := fmt.Sprintf(`{"requestId":"req-%d","tenantId":"t-%d","sourceId":"s-%d","prompt":"prompt-%d"}`, i, i, i, i)
			statuses[i] = postComplete(h, body).Code
			// Interleave reads with writes to exercise the mutex.
			_ = getLast(h)
		}(i)
	}
	wg.Wait()

	for i, s := range statuses {
		if s != http.StatusOK {
			t.Errorf("request %d status = %d, want 200", i, s)
		}
	}

	rec := getLast(h)
	if rec.Code != http.StatusOK {
		t.Fatalf("last status = %d, want 200", rec.Code)
	}
	got := decodeMap(t, rec)
	matched := false
	for i := 0; i < n; i++ {
		if got["requestId"] == fmt.Sprintf("req-%d", i) {
			matched = true
			if got["tenantId"] != fmt.Sprintf("t-%d", i) ||
				got["sourceId"] != fmt.Sprintf("s-%d", i) ||
				got["prompt_hash"] != sha256Hex(fmt.Sprintf("prompt-%d", i)) {
				t.Errorf("last metadata is inconsistent (mixed fields): %v", got)
			}
		}
	}
	if !matched {
		t.Errorf("last requestId %q is not one of the submitted requests", got["requestId"])
	}
}

func TestCompleteExpireDemoStillEchoes(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping expire_demo test (sleeps ~2.1s) in short mode")
	}
	resetState(t)

	rec := postComplete(newTestHandler(), `{"requestId":"slow-1","tenantId":"t","sourceId":"expire_demo","prompt":"slow prompt"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	var resp CompleteResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("invalid JSON: %v", err)
	}
	if resp.Output != "ECHO: slow prompt" || resp.RequestID != "slow-1" {
		t.Errorf("unexpected response: %+v", resp)
	}
}
