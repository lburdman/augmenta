package http

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lburdman/augmenta/services/ingestion-go/internal/audit"
	"github.com/lburdman/augmenta/services/ingestion-go/internal/errorsx"
	"github.com/lburdman/augmenta/services/ingestion-go/internal/privacy"
	"github.com/lburdman/augmenta/services/ingestion-go/internal/types"
	"github.com/lburdman/augmenta/services/ingestion-go/internal/vault"
)

const (
	testOriginal = "a@b.com"
	testToken    = "[[AUG:EMAIL:1]]"
	testText     = "Please contact " + testOriginal + " today"
	testAnon     = "Please contact " + testToken + " today"
)

// ---------------------------------------------------------------------------
// Fakes
// ---------------------------------------------------------------------------

// fakeVault is an in-memory vault.Vault with hooks to simulate expiry and
// write failures.
type fakeVault struct {
	mu       sync.Mutex
	data     map[string]string // tenant/request/token -> original
	ttls     []int
	expired  bool
	putErr   error
	putCalls int
}

var _ vault.Vault = (*fakeVault)(nil)

func newFakeVault() *fakeVault {
	return &fakeVault{data: make(map[string]string)}
}

func vaultKey(tenantID, requestID, token string) string {
	return tenantID + "/" + requestID + "/" + token
}

func (v *fakeVault) PutMappings(_ context.Context, tenantID, requestID string, ttlSeconds int, mappings []types.EntityMapping) error {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.putCalls++
	if v.putErr != nil {
		return v.putErr
	}
	v.ttls = append(v.ttls, ttlSeconds)
	for _, m := range mappings {
		v.data[vaultKey(tenantID, requestID, m.Token)] = m.Original
	}
	return nil
}

func (v *fakeVault) GetOriginal(_ context.Context, tenantID, requestID, token string) (string, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.expired {
		return "", nil
	}
	return v.data[vaultKey(tenantID, requestID, token)], nil
}

func (v *fakeVault) recordedTTLs() []int {
	v.mu.Lock()
	defer v.mu.Unlock()
	return append([]int(nil), v.ttls...)
}

// stubs bundles the privacy and LLM gateway httptest servers.
type stubs struct {
	mu          sync.Mutex
	privacyHits int
	llmHits     int
	llmPrompts  []string

	privacyStatus int
	llmStatus     int
	mappings      []types.EntityMapping
	// llmOutput, if non-empty, overrides the echo output.
	llmOutput string

	client *privacy.Client
}

func newStubs(t *testing.T) *stubs {
	t.Helper()
	s := &stubs{
		privacyStatus: http.StatusOK,
		llmStatus:     http.StatusOK,
		mappings:      []types.EntityMapping{{Token: testToken, EntityType: "EMAIL", Original: testOriginal}},
	}

	privacySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		s.privacyHits++
		status := s.privacyStatus
		mappings := s.mappings
		s.mu.Unlock()

		if r.Method != http.MethodPost || r.URL.Path != "/anonymize" {
			http.NotFound(w, r)
			return
		}
		if status != http.StatusOK {
			w.WriteHeader(status)
			return
		}
		var req types.PrivacyAnonymizeRequest
		_ = json.NewDecoder(r.Body).Decode(&req)
		resp := types.PrivacyAnonymizeResponse{
			AnonymizedText: strings.ReplaceAll(req.Text, testOriginal, testToken),
			Mappings:       mappings,
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(resp)
	}))
	t.Cleanup(privacySrv.Close)

	llmSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req types.LLMGatewayRequest
		_ = json.NewDecoder(r.Body).Decode(&req)

		s.mu.Lock()
		s.llmHits++
		s.llmPrompts = append(s.llmPrompts, req.Prompt)
		status := s.llmStatus
		override := s.llmOutput
		s.mu.Unlock()

		if r.Method != http.MethodPost || r.URL.Path != "/complete" {
			http.NotFound(w, r)
			return
		}
		if status != http.StatusOK {
			w.WriteHeader(status)
			return
		}
		out := "echo: " + req.Prompt
		if override != "" {
			out = override
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(types.LLMGatewayResponse{RequestID: req.RequestID, Output: out})
	}))
	t.Cleanup(llmSrv.Close)

	s.client = privacy.NewClient(privacySrv.URL, llmSrv.URL, 2*time.Second, 2*time.Second)
	return s
}

func (s *stubs) counts() (privacyHits, llmHits int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.privacyHits, s.llmHits
}

func (s *stubs) prompts() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.llmPrompts...)
}

// ---------------------------------------------------------------------------
// Helpers
// ---------------------------------------------------------------------------

func doRequest(t *testing.T, srv *Server, method, path, tenant, body string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	if tenant != "" {
		req.Header.Set("X-Tenant-ID", tenant)
	}
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	return rec
}

func ingest(t *testing.T, srv *Server, tenant, source, text string) *httptest.ResponseRecorder {
	t.Helper()
	body, err := json.Marshal(types.IngestRequest{Text: text})
	if err != nil {
		t.Fatal(err)
	}
	return doRequest(t, srv, http.MethodPost, "/ingest/webhook/"+source, tenant, string(body))
}

func decodeErr(t *testing.T, rec *httptest.ResponseRecorder) types.AppErrorResponse {
	t.Helper()
	var resp types.AppErrorResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode error response %q: %v", rec.Body.String(), err)
	}
	return resp
}

func assertAppError(t *testing.T, rec *httptest.ResponseRecorder, want *errorsx.AppError) types.AppErrorResponse {
	t.Helper()
	if rec.Code != want.Status {
		t.Fatalf("status = %d, want %d (body=%s)", rec.Code, want.Status, rec.Body.String())
	}
	resp := decodeErr(t, rec)
	if resp.Step != string(want.Step) {
		t.Errorf("step = %q, want %q", resp.Step, want.Step)
	}
	if resp.ReasonCode != string(want.Reason) {
		t.Errorf("reason_code = %q, want %q", resp.ReasonCode, want.Reason)
	}
	if resp.RequestID == "" {
		t.Error("requestId should be set on error responses")
	}
	return resp
}

func findEvent(events []audit.AuditEvent, step errorsx.Step) (audit.AuditEvent, bool) {
	for _, ev := range events {
		if ev.Step == string(step) {
			return ev, true
		}
	}
	return audit.AuditEvent{}, false
}

func assertEvent(t *testing.T, events []audit.AuditEvent, step errorsx.Step, outcome string, reason errorsx.ReasonCode) {
	t.Helper()
	ev, ok := findEvent(events, step)
	if !ok {
		t.Fatalf("no audit event for step %q in %+v", step, events)
	}
	if ev.Outcome != outcome {
		t.Errorf("audit step %q outcome = %q, want %q", step, ev.Outcome, outcome)
	}
	if ev.ReasonCode != string(reason) {
		t.Errorf("audit step %q reason = %q, want %q", step, ev.ReasonCode, reason)
	}
}

func flow(tenant, source string, ttl int, policy string, failClosed bool) types.FlowConfig {
	return types.FlowConfig{
		TenantID:          tenant,
		SourceID:          source,
		TTLSeconds:        ttl,
		RehydrationPolicy: policy,
		FailClosed:        failClosed,
	}
}

// ---------------------------------------------------------------------------
// 1. Health + CORS
// ---------------------------------------------------------------------------

func TestHealth(t *testing.T) {
	srv := NewServer(nil, newStubs(t).client, newFakeVault(), nil)
	rec := doRequest(t, srv, http.MethodGet, "/health", "", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d", rec.Code)
	}
	var body map[string]string
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if body["status"] != "ok" {
		t.Errorf("body = %v, want status ok", body)
	}
}

func TestOptionsReturnsCORS(t *testing.T) {
	srv := NewServer(nil, newStubs(t).client, newFakeVault(), nil)
	for _, path := range []string{"/health", "/ingest/webhook/src", "/admin/audit", "/does/not/exist"} {
		t.Run(path, func(t *testing.T) {
			rec := doRequest(t, srv, http.MethodOptions, path, "", "")
			if rec.Code != http.StatusOK {
				t.Errorf("status = %d, want 200", rec.Code)
			}
			if got := rec.Header().Get("Access-Control-Allow-Origin"); got != "*" {
				t.Errorf("Access-Control-Allow-Origin = %q, want *", got)
			}
		})
	}
}

func TestCORSHeaderOnNormalResponses(t *testing.T) {
	srv := NewServer(nil, newStubs(t).client, newFakeVault(), nil)
	rec := doRequest(t, srv, http.MethodGet, "/health", "", "")
	if got := rec.Header().Get("Access-Control-Allow-Origin"); got != "*" {
		t.Errorf("Access-Control-Allow-Origin = %q, want *", got)
	}
}

// ---------------------------------------------------------------------------
// 2. Validation
// ---------------------------------------------------------------------------

func TestIngestValidation(t *testing.T) {
	st := newStubs(t)
	srv := NewServer([]types.FlowConfig{flow("t1", "src", 60, "", true)}, st.client, newFakeVault(), nil)

	tests := []struct {
		name     string
		path     string
		tenant   string
		body     string
		wantMsg  string
		wantSrc  string
		wantTent string
	}{
		{name: "missing tenant header", path: "/ingest/webhook/src", tenant: "", body: `{"text":"hi"}`,
			wantMsg: "Missing X-Tenant-ID header"},
		{name: "invalid json", path: "/ingest/webhook/src", tenant: "t1", body: `{not json`,
			wantMsg: "Invalid JSON payload", wantSrc: "src", wantTent: "t1"},
		{name: "empty body", path: "/ingest/webhook/src", tenant: "t1", body: ``,
			wantMsg: "Invalid JSON payload", wantSrc: "src", wantTent: "t1"},
		{name: "missing source id", path: "/ingest/webhook/", tenant: "t1", body: `{"text":"hi"}`,
			wantMsg: "Missing sourceId in path", wantTent: "t1"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			rec := doRequest(t, srv, http.MethodPost, tc.path, tc.tenant, tc.body)
			want := errorsx.NewInputInvalid(tc.wantMsg, nil)
			resp := assertAppError(t, rec, want)
			if resp.Message != want.SafeMessage {
				t.Errorf("message = %q, want %q", resp.Message, want.SafeMessage)
			}
			if resp.SourceID != tc.wantSrc {
				t.Errorf("sourceId = %q, want %q", resp.SourceID, tc.wantSrc)
			}
			if resp.TenantID != tc.wantTent {
				t.Errorf("tenantId = %q, want %q", resp.TenantID, tc.wantTent)
			}
		})
	}

	if p, l := st.counts(); p != 0 || l != 0 {
		t.Errorf("stubs called on invalid input: privacy=%d llm=%d", p, l)
	}
}

func TestIngestRejectsNonPost(t *testing.T) {
	srv := NewServer([]types.FlowConfig{flow("t1", "src", 60, "", true)}, newStubs(t).client, newFakeVault(), nil)
	rec := doRequest(t, srv, http.MethodGet, "/ingest/webhook/src", "t1", "")
	if rec.Code != http.StatusMethodNotAllowed {
		t.Errorf("status = %d, want 405", rec.Code)
	}
}

// ---------------------------------------------------------------------------
// 3. Routing by tenant
// ---------------------------------------------------------------------------

func TestRoutingByTenant(t *testing.T) {
	st := newStubs(t)
	flows := []types.FlowConfig{
		flow("tenant-a", "shared", 111, "", true),
		flow("tenant-b", "shared", 222, "", true),
	}
	srv := NewServer(flows, st.client, newFakeVault(), nil)

	tests := []struct {
		tenant  string
		wantTTL int
	}{
		{"tenant-a", 111},
		{"tenant-b", 222},
	}
	for _, tc := range tests {
		t.Run(tc.tenant, func(t *testing.T) {
			rec := ingest(t, srv, tc.tenant, "shared", testText)
			if rec.Code != http.StatusOK {
				t.Fatalf("status = %d body=%s", rec.Code, rec.Body.String())
			}
			var resp types.IngestResponse
			if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
				t.Fatal(err)
			}
			if resp.TTLSeconds != tc.wantTTL {
				t.Errorf("ttlSeconds = %d, want %d", resp.TTLSeconds, tc.wantTTL)
			}
			if resp.TenantID != tc.tenant || resp.SourceID != "shared" {
				t.Errorf("tenant/source = %q/%q", resp.TenantID, resp.SourceID)
			}
		})
	}
}

func TestRoutingFlowNotFound(t *testing.T) {
	st := newStubs(t)
	flows := []types.FlowConfig{
		flow("tenant-a", "shared", 111, "", true),
		flow("tenant-b", "other", 222, "", true),
	}
	srv := NewServer(flows, st.client, newFakeVault(), nil)

	tests := []struct{ name, tenant, source string }{
		{"unknown tenant", "tenant-x", "shared"},
		{"unknown source", "tenant-a", "nope"},
		{"source of another tenant", "tenant-a", "other"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			rec := ingest(t, srv, tc.tenant, tc.source, testText)
			want := errorsx.New(errorsx.StepRouting, errorsx.ReasonFlowNotFound, http.StatusNotFound, "", nil)
			resp := assertAppError(t, rec, want)
			if resp.TenantID != tc.tenant || resp.SourceID != tc.source {
				t.Errorf("tenant/source = %q/%q", resp.TenantID, resp.SourceID)
			}
		})
	}

	if p, l := st.counts(); p != 0 || l != 0 {
		t.Errorf("stubs were called for unrouted requests: privacy=%d llm=%d", p, l)
	}
}

// ---------------------------------------------------------------------------
// 4. Happy path
// ---------------------------------------------------------------------------

func TestHappyPathRehydratesAndHidesOriginalFromLLM(t *testing.T) {
	st := newStubs(t)
	vlt := newFakeVault()
	logger := audit.NewRingBufferLogger(50)
	srv := NewServer([]types.FlowConfig{flow("t1", "src", 120, "on_success", true)}, st.client, vlt, logger)

	rec := ingest(t, srv, "t1", "src", testText)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d body=%s", rec.Code, rec.Body.String())
	}
	var resp types.IngestResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}

	if resp.Rehydration != "performed" {
		t.Errorf("rehydration = %q, want performed", resp.Rehydration)
	}
	if resp.RehydratedOutput == nil || !strings.Contains(*resp.RehydratedOutput, testOriginal) {
		t.Errorf("rehydrated_output = %v, want it to contain %q", resp.RehydratedOutput, testOriginal)
	}
	if resp.RehydratedOutput != nil && strings.Contains(*resp.RehydratedOutput, testToken) {
		t.Errorf("rehydrated_output still contains token: %q", *resp.RehydratedOutput)
	}
	if resp.AnonymizedText != testAnon {
		t.Errorf("anonymized_text = %q, want %q", resp.AnonymizedText, testAnon)
	}
	if strings.Contains(resp.AnonymizedText, testOriginal) || strings.Contains(resp.LLMOutput, testOriginal) {
		t.Errorf("original leaked in anonymized_text/llm_output: %+v", resp)
	}
	if resp.TTLSeconds != 120 {
		t.Errorf("ttlSeconds = %d, want 120", resp.TTLSeconds)
	}

	// The LLM stub must only ever see the anonymized text.
	prompts := st.prompts()
	if len(prompts) != 1 {
		t.Fatalf("llm prompts = %v, want exactly 1", prompts)
	}
	if prompts[0] != testAnon {
		t.Errorf("llm prompt = %q, want %q", prompts[0], testAnon)
	}
	if strings.Contains(prompts[0], testOriginal) {
		t.Errorf("llm prompt leaked original value: %q", prompts[0])
	}

	events := logger.GetRecent()
	assertEvent(t, events, errorsx.StepAnonymize, "success", "")
	assertEvent(t, events, errorsx.StepVaultPut, "success", "")
	assertEvent(t, events, errorsx.StepLLMCall, "success", "")
	assertEvent(t, events, errorsx.StepRehydrate, "success", "")
}

func TestRehydrationSkippedWithoutPolicy(t *testing.T) {
	st := newStubs(t)
	srv := NewServer([]types.FlowConfig{flow("t1", "src", 60, "", true)}, st.client, newFakeVault(), nil)

	rec := ingest(t, srv, "t1", "src", testText)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d body=%s", rec.Code, rec.Body.String())
	}
	var resp types.IngestResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if resp.Rehydration != "skipped" || resp.RehydratedOutput != nil {
		t.Errorf("rehydration = %q output=%v, want skipped/nil", resp.Rehydration, resp.RehydratedOutput)
	}
	if strings.Contains(rec.Body.String(), testOriginal) {
		t.Errorf("response leaked original: %s", rec.Body.String())
	}
}

func TestVaultTTL(t *testing.T) {
	tests := []struct {
		name       string
		ttlSeconds int
		wantTTL    int
	}{
		{"zero uses default", 0, 3600},
		{"negative uses default", -5, 3600},
		{"explicit ttl kept", 90, 90},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			st := newStubs(t)
			vlt := newFakeVault()
			srv := NewServer([]types.FlowConfig{flow("t1", "src", tc.ttlSeconds, "on_success", true)}, st.client, vlt, nil)

			rec := ingest(t, srv, "t1", "src", testText)
			if rec.Code != http.StatusOK {
				t.Fatalf("status = %d body=%s", rec.Code, rec.Body.String())
			}
			ttls := vlt.recordedTTLs()
			if len(ttls) != 1 || ttls[0] != tc.wantTTL {
				t.Errorf("PutMappings ttls = %v, want [%d]", ttls, tc.wantTTL)
			}
		})
	}
}

func TestNoMappingsSkipsVault(t *testing.T) {
	st := newStubs(t)
	st.mappings = nil
	vlt := newFakeVault()
	srv := NewServer([]types.FlowConfig{flow("t1", "src", 60, "on_success", true)}, st.client, vlt, nil)

	rec := ingest(t, srv, "t1", "src", "nothing sensitive here")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d body=%s", rec.Code, rec.Body.String())
	}
	if vlt.putCalls != 0 {
		t.Errorf("PutMappings called %d times, want 0", vlt.putCalls)
	}
}

// ---------------------------------------------------------------------------
// 5. Expired TTL / fail closed
// ---------------------------------------------------------------------------

func TestRehydrationExpiredToken(t *testing.T) {
	tests := []struct {
		name       string
		failClosed bool
		want       *errorsx.AppError
	}{
		{"fail closed", true,
			errorsx.New(errorsx.StepRehydrate, errorsx.ReasonTokenExpired, http.StatusForbidden, "", nil)},
		{"fail open", false,
			errorsx.New(errorsx.StepRehydrate, errorsx.ReasonTokenNotFound, http.StatusInternalServerError, "", nil)},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			st := newStubs(t)
			vlt := newFakeVault()
			vlt.expired = true
			logger := audit.NewRingBufferLogger(50)
			srv := NewServer([]types.FlowConfig{flow("t1", "src", 60, "on_success", tc.failClosed)}, st.client, vlt, logger)

			rec := ingest(t, srv, "t1", "src", testText)
			assertAppError(t, rec, tc.want)

			if strings.Contains(rec.Body.String(), testOriginal) {
				t.Errorf("error body leaked original value: %s", rec.Body.String())
			}

			// Regardless of FailClosed, the audit trail records the failure
			// with TOKEN_NOT_FOUND as the reason.
			assertEvent(t, logger.GetRecent(), errorsx.StepRehydrate, "fail", errorsx.ReasonTokenNotFound)
		})
	}
}

// ---------------------------------------------------------------------------
// 6. Upstream failures
// ---------------------------------------------------------------------------

func TestPrivacyServiceError(t *testing.T) {
	tests := []struct {
		name       string
		failClosed bool
		want       *errorsx.AppError
	}{
		{"fail closed", true,
			errorsx.New(errorsx.StepAnonymize, errorsx.ReasonPrivacyUnavail, http.StatusBadGateway, "", nil)},
		{"fail open", false, errorsx.NewInternalError(errorsx.StepAnonymize, nil)},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			st := newStubs(t)
			st.privacyStatus = http.StatusInternalServerError
			vlt := newFakeVault()
			logger := audit.NewRingBufferLogger(50)
			srv := NewServer([]types.FlowConfig{flow("t1", "src", 60, "on_success", tc.failClosed)}, st.client, vlt, logger)

			rec := ingest(t, srv, "t1", "src", testText)
			assertAppError(t, rec, tc.want)

			if strings.Contains(rec.Body.String(), testOriginal) {
				t.Errorf("error body leaked original value: %s", rec.Body.String())
			}
			if _, l := st.counts(); l != 0 {
				t.Errorf("llm stub called %d times after privacy failure", l)
			}
			if vlt.putCalls != 0 {
				t.Errorf("vault written after privacy failure")
			}
			// The audit event always carries PRIVACY_UNAVAILABLE.
			assertEvent(t, logger.GetRecent(), errorsx.StepAnonymize, "fail", errorsx.ReasonPrivacyUnavail)
		})
	}
}

func TestLLMGatewayError(t *testing.T) {
	tests := []struct {
		name       string
		failClosed bool
		want       *errorsx.AppError
	}{
		{"fail closed", true,
			errorsx.New(errorsx.StepLLMCall, errorsx.ReasonLLMUnavail, http.StatusBadGateway, "", nil)},
		{"fail open", false, errorsx.NewInternalError(errorsx.StepLLMCall, nil)},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			st := newStubs(t)
			st.llmStatus = http.StatusInternalServerError
			logger := audit.NewRingBufferLogger(50)
			srv := NewServer([]types.FlowConfig{flow("t1", "src", 60, "on_success", tc.failClosed)}, st.client, newFakeVault(), logger)

			rec := ingest(t, srv, "t1", "src", testText)
			assertAppError(t, rec, tc.want)

			if strings.Contains(rec.Body.String(), testOriginal) {
				t.Errorf("error body leaked original value: %s", rec.Body.String())
			}
			events := logger.GetRecent()
			assertEvent(t, events, errorsx.StepLLMCall, "fail", errorsx.ReasonLLMUnavail)
			if _, ok := findEvent(events, errorsx.StepRehydrate); ok {
				t.Error("rehydrate event emitted after LLM failure")
			}
		})
	}
}

func TestVaultWriteError(t *testing.T) {
	tests := []struct {
		name       string
		failClosed bool
		want       *errorsx.AppError
	}{
		{"fail closed", true,
			errorsx.New(errorsx.StepVaultPut, errorsx.ReasonVaultWriteFail, http.StatusServiceUnavailable, "", nil)},
		{"fail open", false, errorsx.NewInternalError(errorsx.StepVaultPut, nil)},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			st := newStubs(t)
			vlt := newFakeVault()
			vlt.putErr = errors.New("dynamo down")
			logger := audit.NewRingBufferLogger(50)
			srv := NewServer([]types.FlowConfig{flow("t1", "src", 60, "on_success", tc.failClosed)}, st.client, vlt, logger)

			rec := ingest(t, srv, "t1", "src", testText)
			resp := assertAppError(t, rec, tc.want)

			if strings.Contains(rec.Body.String(), testOriginal) || strings.Contains(resp.Message, "dynamo down") {
				t.Errorf("error body leaked sensitive/internal data: %s", rec.Body.String())
			}
			// The LLM must not be called when mappings could not be secured.
			if _, l := st.counts(); l != 0 {
				t.Errorf("llm stub called %d times after vault failure", l)
			}
			assertEvent(t, logger.GetRecent(), errorsx.StepVaultPut, "fail", errorsx.ReasonVaultWriteFail)
		})
	}
}

// ---------------------------------------------------------------------------
// 7. Audit endpoint
// ---------------------------------------------------------------------------

func TestAuditEndpointNotRegisteredWithoutLogger(t *testing.T) {
	srv := NewServer(nil, newStubs(t).client, newFakeVault(), nil)
	rec := doRequest(t, srv, http.MethodGet, "/admin/audit", "", "")
	if rec.Code != http.StatusNotFound && rec.Code != http.StatusMethodNotAllowed {
		t.Errorf("status = %d, want 404 or 405", rec.Code)
	}
}

func TestAuditEndpointFiltersByRequestID(t *testing.T) {
	st := newStubs(t)
	logger := audit.NewRingBufferLogger(50)
	srv := NewServer([]types.FlowConfig{flow("t1", "src", 60, "on_success", true)}, st.client, newFakeVault(), logger)

	var ids []string
	for i := 0; i < 2; i++ {
		rec := ingest(t, srv, "t1", "src", testText)
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d body=%s", rec.Code, rec.Body.String())
		}
		var resp types.IngestResponse
		if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
			t.Fatal(err)
		}
		ids = append(ids, resp.RequestID)
	}
	if ids[0] == ids[1] {
		t.Fatalf("request ids should be unique, got %v", ids)
	}

	fetch := func(path string) []audit.AuditEvent {
		t.Helper()
		rec := doRequest(t, srv, http.MethodGet, path, "", "")
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d body=%s", rec.Code, rec.Body.String())
		}
		var events []audit.AuditEvent
		if err := json.Unmarshal(rec.Body.Bytes(), &events); err != nil {
			t.Fatalf("decode %q: %v", rec.Body.String(), err)
		}
		return events
	}

	all := fetch("/admin/audit")
	if len(all) != 8 { // anonymize, vault_put, llm_call, rehydrate x 2 requests
		t.Errorf("unfiltered events = %d, want 8", len(all))
	}

	filtered := fetch("/admin/audit?requestId=" + ids[0])
	if len(filtered) != 4 {
		t.Errorf("filtered events = %d, want 4", len(filtered))
	}
	for _, ev := range filtered {
		if ev.RequestID != ids[0] {
			t.Errorf("event for request %q leaked into filter for %q", ev.RequestID, ids[0])
		}
	}

	if got := fetch("/admin/audit?requestId=unknown"); len(got) != 0 {
		t.Errorf("events for unknown request = %d, want 0", len(got))
	}
}
