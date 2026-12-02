package privacy

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lburdman/augmenta/services/ingestion-go/internal/types"
)

const longTimeout = 5 * time.Second

var (
	anonReq = types.PrivacyAnonymizeRequest{
		RequestID: "req-1",
		TenantID:  "tenant-1",
		Text:      "call me at 555-1234",
		Operators: map[string]types.OperatorParams{
			"PHONE_NUMBER": {Type: "replace", NewValue: "<PHONE>"},
		},
	}
	llmReq = types.LLMGatewayRequest{
		RequestID: "req-2",
		TenantID:  "tenant-1",
		SourceID:  "source-1",
		Prompt:    "summarize <PHONE>",
	}
)

// endpoint abstracts Anonymize and CompleteLLM so every behaviour can be
// exercised against both HTTP calls.
type endpoint struct {
	name string
	path string
	// newClient builds a client where only this endpoint's service points at
	// url and only its timeout is set to timeout; the other timeout is long.
	newClient func(url string, timeout time.Duration) *Client
	reqBody   any
	respBody  any
	// call invokes the public method and returns the decoded response.
	call func(ctx context.Context, c *Client) (any, error)
}

var endpoints = []endpoint{
	{
		name: "Anonymize",
		path: "/anonymize",
		newClient: func(url string, timeout time.Duration) *Client {
			return NewClient(url, "http://unused.invalid", timeout, longTimeout)
		},
		reqBody: anonReq,
		respBody: types.PrivacyAnonymizeResponse{
			AnonymizedText: "call me at <PHONE>",
			Mappings:       []types.EntityMapping{{Token: "<PHONE>", EntityType: "PHONE_NUMBER", Original: "555-1234"}},
		},
		call: func(ctx context.Context, c *Client) (any, error) {
			resp, err := c.Anonymize(ctx, anonReq)
			if err != nil {
				return nil, err
			}
			return *resp, nil
		},
	},
	{
		name: "CompleteLLM",
		path: "/complete",
		newClient: func(url string, timeout time.Duration) *Client {
			return NewClient("http://unused.invalid", url, longTimeout, timeout)
		},
		reqBody:  llmReq,
		respBody: types.LLMGatewayResponse{RequestID: "req-2", Output: "a summary"},
		call: func(ctx context.Context, c *Client) (any, error) {
			resp, err := c.CompleteLLM(ctx, llmReq)
			if err != nil {
				return nil, err
			}
			return *resp, nil
		},
	},
}

// dropConnection closes the TCP connection without writing a response,
// producing a network error on the client side.
func dropConnection(t *testing.T, w http.ResponseWriter) {
	t.Helper()
	hj, ok := w.(http.Hijacker)
	if !ok {
		t.Error("ResponseWriter does not support hijacking")
		return
	}
	conn, _, err := hj.Hijack()
	if err != nil {
		t.Errorf("hijack failed: %v", err)
		return
	}
	conn.Close()
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}

func TestClient_Success(t *testing.T) {
	for _, ep := range endpoints {
		t.Run(ep.name, func(t *testing.T) {
			var calls atomic.Int32
			var gotMethod, gotPath, gotCT string
			var gotBody []byte
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				gotMethod, gotPath, gotCT = r.Method, r.URL.Path, r.Header.Get("Content-Type")
				body, err := io.ReadAll(r.Body)
				if err != nil {
					t.Errorf("reading body: %v", err)
				}
				gotBody = body
				writeJSON(w, ep.respBody)
			}))
			defer srv.Close()

			got, err := ep.call(context.Background(), ep.newClient(srv.URL, longTimeout))
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if !reflect.DeepEqual(got, ep.respBody) {
				t.Errorf("response = %+v, want %+v", got, ep.respBody)
			}
			if calls.Load() != 1 {
				t.Errorf("calls = %d, want 1", calls.Load())
			}
			if gotMethod != http.MethodPost {
				t.Errorf("method = %q, want POST", gotMethod)
			}
			if gotPath != ep.path {
				t.Errorf("path = %q, want %q", gotPath, ep.path)
			}
			if gotCT != "application/json" {
				t.Errorf("Content-Type = %q, want application/json", gotCT)
			}
			wantBody, _ := json.Marshal(ep.reqBody)
			if string(gotBody) != string(wantBody) {
				t.Errorf("body = %s, want %s", gotBody, wantBody)
			}
		})
	}
}

func TestClient_NonOKStatusIsErrorAndNotRetried(t *testing.T) {
	for _, ep := range endpoints {
		for _, status := range []int{http.StatusBadRequest, http.StatusInternalServerError} {
			t.Run(ep.name+"/"+strconv.Itoa(status), func(t *testing.T) {
				var calls atomic.Int32
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					calls.Add(1)
					w.WriteHeader(status)
				}))
				defer srv.Close()

				start := time.Now()
				_, err := ep.call(context.Background(), ep.newClient(srv.URL, longTimeout))
				if err == nil {
					t.Fatal("expected error")
				}
				if !strings.Contains(err.Error(), strconv.Itoa(status)) {
					t.Errorf("error %q does not contain status %d", err, status)
				}
				if calls.Load() != 1 {
					t.Errorf("calls = %d, want exactly 1 (HTTP status errors are not retried)", calls.Load())
				}
				if time.Since(start) >= 100*time.Millisecond {
					t.Errorf("took %v, suggests a retry backoff happened", time.Since(start))
				}
			})
		}
	}
}

func TestClient_MalformedJSON(t *testing.T) {
	for _, ep := range endpoints {
		t.Run(ep.name, func(t *testing.T) {
			var calls atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"not valid json`))
			}))
			defer srv.Close()

			_, err := ep.call(context.Background(), ep.newClient(srv.URL, longTimeout))
			if err == nil {
				t.Fatal("expected decode error")
			}
			if !strings.Contains(err.Error(), "decode") {
				t.Errorf("error %q should mention decoding", err)
			}
			if calls.Load() != 1 {
				t.Errorf("calls = %d, want 1", calls.Load())
			}
		})
	}
}

func TestClient_RetriesOnceAfterNetworkError(t *testing.T) {
	for _, ep := range endpoints {
		t.Run(ep.name, func(t *testing.T) {
			var calls atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if calls.Add(1) == 1 {
					dropConnection(t, w)
					return
				}
				writeJSON(w, ep.respBody)
			}))
			defer srv.Close()

			got, err := ep.call(context.Background(), ep.newClient(srv.URL, longTimeout))
			if err != nil {
				t.Fatalf("expected success after retry, got %v", err)
			}
			if !reflect.DeepEqual(got, ep.respBody) {
				t.Errorf("response = %+v, want %+v", got, ep.respBody)
			}
			if calls.Load() != 2 {
				t.Errorf("calls = %d, want exactly 2", calls.Load())
			}
		})
	}
}

func TestClient_PersistentNetworkErrorStopsAfterTwoAttempts(t *testing.T) {
	for _, ep := range endpoints {
		t.Run(ep.name, func(t *testing.T) {
			var calls atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				dropConnection(t, w)
			}))
			defer srv.Close()

			_, err := ep.call(context.Background(), ep.newClient(srv.URL, longTimeout))
			if err == nil {
				t.Fatal("expected error")
			}
			if calls.Load() != 2 {
				t.Errorf("calls = %d, want exactly 2", calls.Load())
			}
		})
	}
}

func TestClient_CancelledContextIsNotRetried(t *testing.T) {
	for _, ep := range endpoints {
		t.Run(ep.name, func(t *testing.T) {
			var calls atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				writeJSON(w, ep.respBody)
			}))
			defer srv.Close()

			ctx, cancel := context.WithCancel(context.Background())
			cancel()

			start := time.Now()
			_, err := ep.call(ctx, ep.newClient(srv.URL, longTimeout))
			if err == nil {
				t.Fatal("expected error")
			}
			if !errors.Is(err, context.Canceled) {
				t.Errorf("error %v should wrap context.Canceled", err)
			}
			if calls.Load() > 1 {
				t.Errorf("calls = %d, want at most 1 (no retry)", calls.Load())
			}
			if time.Since(start) >= 100*time.Millisecond {
				t.Errorf("took %v, suggests a retry backoff happened", time.Since(start))
			}
		})
	}
}

// A server slower than the configured client timeout must produce a timeout
// error. The handler eventually sends a valid response (between the short
// timeout of the client under test and the long timeout of the other client),
// so a client that ignores its timeout would succeed and fail the test
// rather than hang. The other client's timeout is long, so using the wrong
// client's setting would also be detected.
func TestClient_SlowServerTimesOut(t *testing.T) {
	const (
		shortTimeout = 50 * time.Millisecond
		handlerDelay = 400 * time.Millisecond
	)
	for _, ep := range endpoints {
		t.Run(ep.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				select {
				case <-time.After(handlerDelay):
					writeJSON(w, ep.respBody)
				case <-r.Context().Done():
				}
			}))
			defer srv.Close()

			start := time.Now()
			_, err := ep.call(context.Background(), ep.newClient(srv.URL, shortTimeout))
			elapsed := time.Since(start)
			if err == nil {
				t.Fatal("expected timeout error, got success")
			}
			var netErr net.Error
			if !errors.As(err, &netErr) || !netErr.Timeout() {
				t.Errorf("error %v is not a timeout error", err)
			}
			// Two attempts of ~50ms plus 100ms backoff; well under the handler delay
			// times two and far under the other client's long timeout.
			if elapsed >= 2*handlerDelay {
				t.Errorf("took %v, timeout was not enforced", elapsed)
			}
		})
	}
}
