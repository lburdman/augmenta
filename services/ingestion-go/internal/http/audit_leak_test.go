package http

import (
	"bytes"
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"strings"
	"testing"

	"github.com/lburdman/augmenta/services/ingestion-go/internal/audit"
	"github.com/lburdman/augmenta/services/ingestion-go/internal/errorsx"
	"github.com/lburdman/augmenta/services/ingestion-go/internal/types"
)

// TestAuditTrailNeverContainsOriginalText runs the pipeline through its
// success and failure paths and checks that neither the buffered audit events
// (serialized in full) nor the emitted AUDIT log lines contain the original
// text or the plaintext of any mapping.
func TestAuditTrailNeverContainsOriginalText(t *testing.T) {
	tests := []struct {
		name       string
		setup      func(st *stubs, v *fakeVault)
		wantStatus int
		// wantEvents are the (step, outcome) pairs that must have been audited.
		wantEvents []struct {
			step    errorsx.Step
			outcome string
		}
	}{
		{
			name:       "success",
			setup:      func(*stubs, *fakeVault) {},
			wantStatus: http.StatusOK,
			wantEvents: []struct {
				step    errorsx.Step
				outcome string
			}{{errorsx.StepAnonymize, "success"}, {errorsx.StepVaultPut, "success"}, {errorsx.StepLLMCall, "success"}, {errorsx.StepRehydrate, "success"}},
		},
		{
			name:       "privacy service failure",
			setup:      func(st *stubs, _ *fakeVault) { st.privacyStatus = http.StatusInternalServerError },
			wantStatus: http.StatusBadGateway,
			wantEvents: []struct {
				step    errorsx.Step
				outcome string
			}{{errorsx.StepAnonymize, "fail"}},
		},
		{
			name:       "llm failure",
			setup:      func(st *stubs, _ *fakeVault) { st.llmStatus = http.StatusInternalServerError },
			wantStatus: http.StatusBadGateway,
			wantEvents: []struct {
				step    errorsx.Step
				outcome string
			}{{errorsx.StepAnonymize, "success"}, {errorsx.StepLLMCall, "fail"}},
		},
		{
			name:       "vault failure",
			setup:      func(_ *stubs, v *fakeVault) { v.putErr = errors.New("dynamo down") },
			wantStatus: http.StatusServiceUnavailable,
			wantEvents: []struct {
				step    errorsx.Step
				outcome string
			}{{errorsx.StepAnonymize, "success"}, {errorsx.StepVaultPut, "fail"}},
		},
		{
			name:       "expired token",
			setup:      func(_ *stubs, v *fakeVault) { v.expired = true },
			wantStatus: http.StatusForbidden,
			wantEvents: []struct {
				step    errorsx.Step
				outcome string
			}{{errorsx.StepLLMCall, "success"}, {errorsx.StepRehydrate, "fail"}},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var logBuf bytes.Buffer
			oldOut, oldFlags := log.Writer(), log.Flags()
			log.SetOutput(&logBuf)
			log.SetFlags(0)
			t.Cleanup(func() { log.SetOutput(oldOut); log.SetFlags(oldFlags) })

			st := newStubs(t)
			vlt := newFakeVault()
			tc.setup(st, vlt)
			logger := audit.NewRingBufferLogger(50)
			srv := NewServer([]types.FlowConfig{flow("t1", "src", 60, "on_success", true)}, st.client, vlt, logger)

			rec := ingest(t, srv, "t1", "src", testText)
			if rec.Code != tc.wantStatus {
				t.Fatalf("status = %d, want %d (body=%s)", rec.Code, tc.wantStatus, rec.Body.String())
			}
			if rec.Code != http.StatusOK && strings.Contains(rec.Body.String(), testOriginal) {
				t.Errorf("error body leaked original: %s", rec.Body.String())
			}

			events := logger.GetRecent()
			for _, want := range tc.wantEvents {
				ev, ok := findEvent(events, want.step)
				if !ok {
					t.Fatalf("missing audit event for step %q in %+v", want.step, events)
				}
				if ev.Outcome != want.outcome {
					t.Errorf("step %q outcome = %q, want %q", want.step, ev.Outcome, want.outcome)
				}
			}

			// Every event must serialize, and nothing in it may carry plaintext.
			for _, ev := range events {
				raw, err := json.Marshal(ev)
				if err != nil {
					t.Fatalf("audit event not serializable: %v (%+v)", err, ev)
				}
				for _, secret := range []string{testOriginal, "dynamo down"} {
					if strings.Contains(string(raw), secret) {
						t.Errorf("audit event leaks %q: %s", secret, raw)
					}
				}
			}

			// One AUDIT line must have been emitted per buffered event, none leaking.
			out := logBuf.String()
			if got := strings.Count(out, "AUDIT {"); got != len(events) {
				t.Errorf("AUDIT lines = %d, want %d; log=%q", got, len(events), out)
			}
			if strings.Contains(out, "AUDIT ERROR") {
				t.Errorf("an audit event failed to serialize: %q", out)
			}
			if strings.Contains(out, testOriginal) {
				t.Errorf("log output leaks original text: %q", out)
			}
		})
	}
}
