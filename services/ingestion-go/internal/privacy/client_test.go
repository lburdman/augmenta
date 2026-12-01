package privacy

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lburdman/augmenta/services/ingestion-go/internal/types"
)

// secretMarker is a value that only appears in the text sent to the services
// (and in malformed bodies the stubs echo back). No error returned by the
// client may ever contain it.
const secretMarker = "ZZ-SECRET-ORIGINAL-7f3a91"

const shortTimeout = 150 * time.Millisecond

func anonymizeRequest() types.PrivacyAnonymizeRequest {
	return types.PrivacyAnonymizeRequest{
		RequestID: "req-1",
		TenantID:  "t1",
		Text:      "contact " + secretMarker + " now",
	}
}

func llmRequest() types.LLMGatewayRequest {
	return types.LLMGatewayRequest{
		RequestID: "req-1",
		TenantID:  "t1",
		SourceID:  "src",
		Prompt:    "hello " + secretMarker + " [[AUG:EMAIL:1]]",
	}
}

// call abstracts Anonymize / CompleteLLM so both share the same scenarios.
type call struct {
	name string
	// newClient builds a client whose service under test lives at url.
	newClient func(url string, timeout time.Duration) *Client
	do        func(ctx context.Context, c *Client) error
	// path is the endpoint the client must hit.
	path string
	// okBody is a valid 200 response body.
	okBody string
}

func calls() []call {
	return []call{
		{
			name: "anonymize",
			path: "/anonymize",
			newClient: func(url string, timeout time.Duration) *Client {
				return NewClient(url, "http://127.0.0.1:1", timeout, time.Second)
			},
			do: func(ctx context.Context, c *Client) error {
				_, err := c.Anonymize(ctx, anonymizeRequest())
				return err
			},
			okBody: `{"anonymized_text":"contact [[AUG:EMAIL:1]] now","mappings":[]}`,
		},
		{
			name: "llm",
			path: "/complete",
			newClient: func(url string, timeout time.Duration) *Client {
				return NewClient("http://127.0.0.1:1", url, time.Second, timeout)
			},
			do: func(ctx context.Context, c *Client) error {
				_, err := c.CompleteLLM(ctx, llmRequest())
				return err
			},
			okBody: `{"requestId":"req-1","output":"ok"}`,
		},
	}
}

func assertNoSecret(t *testing.T, err error) {
	t.Helper()
	if err == nil {
		t.Fatal("expected an error")
	}
	if strings.Contains(err.Error(), secretMarker) {
		t.Errorf("error leaks original text: %v", err)
	}
}

// dropConnection closes the TCP connection without writing a response.
func dropConnection(t *testing.T, w http.ResponseWriter) {
	t.Helper()
	hj, ok := w.(http.Hijacker)
	if !ok {
		t.Error("ResponseWriter is not a Hijacker")
		return
	}
	conn, _, err := hj.Hijack()
	if err != nil {
		t.Errorf("hijack: %v", err)
		return
	}
	_ = conn.Close()
}

func TestSuccessSendsPostJSONToExpectedPath(t *testing.T) {
	for _, tc := range calls() {
		t.Run(tc.name, func(t *testing.T) {
			var gotPath, gotMethod, gotCT, gotBody string
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				gotPath, gotMethod, gotCT = r.URL.Path, r.Method, r.Header.Get("Content-Type")
				b, _ := io.ReadAll(r.Body)
				gotBody = string(b)
				_, _ = io.WriteString(w, tc.okBody)
			}))
			defer srv.Close()

			if err := tc.do(context.Background(), tc.newClient(srv.URL, time.Second)); err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if gotPath != tc.path || gotMethod != http.MethodPost {
				t.Errorf("request = %s %s, want POST %s", gotMethod, gotPath, tc.path)
			}
			if gotCT != "application/json" {
				t.Errorf("Content-Type = %q", gotCT)
			}
			if !json.Valid([]byte(gotBody)) || !strings.Contains(gotBody, "req-1") {
				t.Errorf("body = %q, want JSON with the request id", gotBody)
			}
		})
	}
}

func TestResponsesAreDecoded(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/anonymize":
			_, _ = io.WriteString(w, `{"anonymized_text":"hi [[AUG:EMAIL:1]]","mappings":[{"token":"[[AUG:EMAIL:1]]","entity_type":"EMAIL","original":"a@b.com"}]}`)
		case "/complete":
			_, _ = io.WriteString(w, `{"requestId":"req-1","output":"answer"}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	c := NewClient(srv.URL, srv.URL, time.Second, time.Second)

	an, err := c.Anonymize(context.Background(), anonymizeRequest())
	if err != nil {
		t.Fatal(err)
	}
	if an.AnonymizedText != "hi [[AUG:EMAIL:1]]" || len(an.Mappings) != 1 || an.Mappings[0].Original != "a@b.com" {
		t.Errorf("anonymize response = %+v", an)
	}

	out, err := c.CompleteLLM(context.Background(), llmRequest())
	if err != nil {
		t.Fatal(err)
	}
	if out.RequestID != "req-1" || out.Output != "answer" {
		t.Errorf("llm response = %+v", out)
	}
}

func TestNon2xxStatusReturnsErrorWithoutRetry(t *testing.T) {
	statuses := []int{http.StatusBadRequest, http.StatusUnprocessableEntity, http.StatusInternalServerError, http.StatusBadGateway}
	for _, tc := range calls() {
		for _, status := range statuses {
			t.Run(tc.name+"/"+http.StatusText(status), func(t *testing.T) {
				var hits atomic.Int32
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					hits.Add(1)
					b, _ := io.ReadAll(r.Body)
					w.WriteHeader(status)
					// A hostile/careless upstream echoing the request body back.
					_, _ = w.Write(b)
				}))
				defer srv.Close()

				err := tc.do(context.Background(), tc.newClient(srv.URL, time.Second))
				assertNoSecret(t, err)
				if !strings.Contains(err.Error(), "status") {
					t.Errorf("error %q does not mention the status", err)
				}
				// HTTP-level failures are not retried; only transport errors are.
				if hits.Load() != 1 {
					t.Errorf("hits = %d, want 1", hits.Load())
				}
			})
		}
	}
}

func TestInvalidJSONReturnsErrorWithoutLeak(t *testing.T) {
	bodies := map[string]func(echo string) string{
		"empty":     func(string) string { return "" },
		"truncated": func(echo string) string { return `{"anonymized_text": "` + echo },
		"not json":  func(echo string) string { return "<html>" + echo + "</html>" },
		"wrong type": func(echo string) string {
			return `{"output": {"v": "` + echo + `"}, "anonymized_text": ["` + echo + `"]}`
		},
	}
	for _, tc := range calls() {
		for name, mk := range bodies {
			t.Run(tc.name+"/"+name, func(t *testing.T) {
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					// Echo the marker taken from the request into the malformed body.
					b, _ := io.ReadAll(r.Body)
					echo := ""
					if strings.Contains(string(b), secretMarker) {
						echo = secretMarker
					}
					w.Header().Set("Content-Type", "application/json")
					_, _ = io.WriteString(w, mk(echo))
				}))
				defer srv.Close()

				err := tc.do(context.Background(), tc.newClient(srv.URL, time.Second))
				assertNoSecret(t, err)
				if !strings.Contains(err.Error(), "decode") {
					t.Errorf("error %q does not mention decoding", err)
				}
			})
		}
	}
}

func TestRetriesOnceThenSucceeds(t *testing.T) {
	for _, tc := range calls() {
		t.Run(tc.name, func(t *testing.T) {
			var hits atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if hits.Add(1) == 1 {
					dropConnection(t, w)
					return
				}
				_, _ = io.WriteString(w, tc.okBody)
			}))
			defer srv.Close()

			if err := tc.do(context.Background(), tc.newClient(srv.URL, time.Second)); err != nil {
				t.Fatalf("expected success after retry, got %v", err)
			}
			if hits.Load() != 2 {
				t.Errorf("hits = %d, want 2", hits.Load())
			}
		})
	}
}

func TestRetriesExactlyOnceOnPersistentNetworkError(t *testing.T) {
	for _, tc := range calls() {
		t.Run(tc.name, func(t *testing.T) {
			var hits atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				hits.Add(1)
				dropConnection(t, w)
			}))
			defer srv.Close()

			start := time.Now()
			err := tc.do(context.Background(), tc.newClient(srv.URL, time.Second))
			assertNoSecret(t, err)
			if hits.Load() != 2 {
				t.Errorf("hits = %d, want exactly 2 (1 attempt + 1 retry)", hits.Load())
			}
			if elapsed := time.Since(start); elapsed < 100*time.Millisecond {
				t.Errorf("elapsed %v, want at least the 100ms backoff", elapsed)
			}
		})
	}
}

func TestUnreachableServiceFailsWithoutLeak(t *testing.T) {
	srv := httptest.NewServer(http.NotFoundHandler())
	url := srv.URL
	srv.Close() // nothing listens any more

	for _, tc := range calls() {
		t.Run(tc.name, func(t *testing.T) {
			assertNoSecret(t, tc.do(context.Background(), tc.newClient(url, time.Second)))
		})
	}
}

func TestTimeoutIsEnforcedAndRetriedOnce(t *testing.T) {
	for _, tc := range calls() {
		t.Run(tc.name, func(t *testing.T) {
			var hits atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				hits.Add(1)
				_, _ = io.Copy(io.Discard, r.Body) // lets the server notice the client hanging up
				select {
				case <-r.Context().Done():
				case <-time.After(5 * time.Second):
				}
			}))
			defer srv.Close()

			start := time.Now()
			err := tc.do(context.Background(), tc.newClient(srv.URL, shortTimeout))
			elapsed := time.Since(start)
			assertNoSecret(t, err)

			if hits.Load() != 2 {
				t.Errorf("hits = %d, want 2", hits.Load())
			}
			if elapsed < 2*shortTimeout {
				t.Errorf("elapsed %v, want at least two timeouts", elapsed)
			}
			if elapsed > 3*time.Second {
				t.Errorf("elapsed %v: timeout not enforced", elapsed)
			}
		})
	}
}

func TestCancelledContextIsNotRetried(t *testing.T) {
	for _, tc := range calls() {
		t.Run(tc.name, func(t *testing.T) {
			var hits atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				hits.Add(1)
				_, _ = io.WriteString(w, tc.okBody)
			}))
			defer srv.Close()

			ctx, cancel := context.WithCancel(context.Background())
			cancel()
			err := tc.do(ctx, tc.newClient(srv.URL, time.Second))
			assertNoSecret(t, err)
			if !errors.Is(err, context.Canceled) {
				t.Errorf("error = %v, want context.Canceled", err)
			}
			if hits.Load() != 0 {
				t.Errorf("hits = %d, want 0", hits.Load())
			}
		})
	}
}

func TestContextDeadlineStopsWithoutRetry(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		_, _ = io.Copy(io.Discard, r.Body)
		select {
		case <-r.Context().Done():
		case <-time.After(5 * time.Second):
		}
	}))
	defer srv.Close()

	ctx, cancel := context.WithTimeout(context.Background(), shortTimeout)
	defer cancel()
	c := NewClient(srv.URL, srv.URL, 5*time.Second, 5*time.Second)
	_, err := c.CompleteLLM(ctx, llmRequest())
	assertNoSecret(t, err)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("error = %v, want context.DeadlineExceeded", err)
	}
	if hits.Load() != 1 {
		t.Errorf("hits = %d, want 1", hits.Load())
	}
}

func TestDoWithRetryRequestMakerErrorIsReturned(t *testing.T) {
	want := errors.New("boom")
	var calls int
	_, err := doWithRetry(context.Background(), http.DefaultClient, func(context.Context) (*http.Request, error) {
		calls++
		return nil, want
	})
	if !errors.Is(err, want) || calls != 1 {
		t.Errorf("err = %v calls = %d, want boom after 1 call", err, calls)
	}
}
