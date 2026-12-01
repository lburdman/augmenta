package audit

import (
	"bytes"
	"encoding/json"
	"fmt"
	"log"
	"strings"
	"sync"
	"testing"
)

// captureLog redirects the standard logger for the duration of the test.
func captureLog(t *testing.T) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	oldOut, oldFlags := log.Writer(), log.Flags()
	log.SetOutput(&buf)
	log.SetFlags(0)
	t.Cleanup(func() {
		log.SetOutput(oldOut)
		log.SetFlags(oldFlags)
	})
	return &buf
}

func ev(n int) AuditEvent {
	return AuditEvent{Timestamp: int64(n), RequestID: fmt.Sprintf("req-%d", n), Step: "anonymize", Outcome: "success"}
}

func TestEmptyBuffer(t *testing.T) {
	captureLog(t)
	l := NewRingBufferLogger(5)
	got := l.GetRecent()
	if got == nil || len(got) != 0 {
		t.Errorf("GetRecent() = %#v, want empty non-nil slice", got)
	}
}

func TestOrderIsNewestFirst(t *testing.T) {
	captureLog(t)
	l := NewRingBufferLogger(5)
	for i := 1; i <= 3; i++ {
		l.Emit(ev(i))
	}
	got := l.GetRecent()
	if len(got) != 3 {
		t.Fatalf("len = %d, want 3", len(got))
	}
	for i, want := range []string{"req-3", "req-2", "req-1"} {
		if got[i].RequestID != want {
			t.Errorf("got[%d] = %s, want %s", i, got[i].RequestID, want)
		}
	}
}

func TestOverflowAtCapacity200KeepsNewest(t *testing.T) {
	captureLog(t)
	const size = 200
	l := NewRingBufferLogger(size)

	// Exactly full: nothing dropped yet.
	for i := 1; i <= size; i++ {
		l.Emit(ev(i))
	}
	got := l.GetRecent()
	if len(got) != size || got[0].RequestID != "req-200" || got[size-1].RequestID != "req-1" {
		t.Fatalf("full buffer: len=%d first=%s last=%s", len(got), got[0].RequestID, got[len(got)-1].RequestID)
	}

	// One more evicts the oldest.
	l.Emit(ev(size + 1))
	got = l.GetRecent()
	if len(got) != size || got[0].RequestID != "req-201" || got[size-1].RequestID != "req-2" {
		t.Fatalf("after 201: len=%d first=%s last=%s", len(got), got[0].RequestID, got[len(got)-1].RequestID)
	}

	// Wrap around several times.
	for i := size + 2; i <= 3*size+37; i++ {
		l.Emit(ev(i))
	}
	got = l.GetRecent()
	if len(got) != size {
		t.Fatalf("len = %d, want %d", len(got), size)
	}
	newest := 3*size + 37
	for i, e := range got {
		if want := fmt.Sprintf("req-%d", newest-i); e.RequestID != want {
			t.Fatalf("got[%d] = %s, want %s", i, e.RequestID, want)
		}
	}
}

func TestGetRecentReturnsACopy(t *testing.T) {
	captureLog(t)
	l := NewRingBufferLogger(3)
	l.Emit(ev(1))
	l.Emit(ev(2))
	got := l.GetRecent()
	got[0].RequestID = "tampered"
	if l.GetRecent()[0].RequestID != "req-2" {
		t.Error("mutating the returned slice altered the buffer")
	}
}

func TestZeroTimestampIsFilled(t *testing.T) {
	captureLog(t)
	l := NewRingBufferLogger(3)
	l.Emit(AuditEvent{RequestID: "r", Step: "s", Outcome: "success"})
	l.Emit(AuditEvent{Timestamp: 42, RequestID: "r2"})
	got := l.GetRecent()
	if got[1].Timestamp <= 0 {
		t.Errorf("timestamp not filled: %d", got[1].Timestamp)
	}
	if got[0].Timestamp != 42 {
		t.Errorf("explicit timestamp changed: %d", got[0].Timestamp)
	}
}

func TestEmitWritesOneJSONAuditLinePerEvent(t *testing.T) {
	buf := captureLog(t)
	l := NewRingBufferLogger(3)
	e := AuditEvent{
		Timestamp: 7, RequestID: "r1", TenantID: "t1", SourceID: "s1", FlowID: "f1",
		Step: "llm_call", Outcome: "failure", ReasonCode: "LLM_UPSTREAM", LatencyMs: 12,
		Metrics: map[string]any{"mappings": 2},
	}
	l.Emit(e)

	line := strings.TrimSpace(buf.String())
	if strings.Count(line, "\n") != 0 || !strings.HasPrefix(line, "AUDIT ") {
		t.Fatalf("log output = %q, want a single AUDIT line", buf.String())
	}
	var decoded AuditEvent
	if err := json.Unmarshal([]byte(strings.TrimPrefix(line, "AUDIT ")), &decoded); err != nil {
		t.Fatalf("log line is not valid JSON: %v", err)
	}
	if decoded.RequestID != "r1" || decoded.Step != "llm_call" || decoded.ReasonCode != "LLM_UPSTREAM" || decoded.LatencyMs != 12 {
		t.Errorf("decoded = %+v", decoded)
	}
}

func TestEventsContainOnlyMetadataFields(t *testing.T) {
	// The wire format is fixed: any new field (e.g. one carrying text) must
	// be added deliberately and this test updated with it.
	raw, err := json.Marshal(AuditEvent{Metrics: map[string]any{"k": 1}, FlowID: "f", ReasonCode: "r"})
	if err != nil {
		t.Fatal(err)
	}
	var fields map[string]any
	if err := json.Unmarshal(raw, &fields); err != nil {
		t.Fatal(err)
	}
	allowed := map[string]bool{
		"timestamp": true, "requestId": true, "tenantId": true, "sourceId": true, "flowId": true,
		"step": true, "outcome": true, "reason_code": true, "latency_ms": true, "metrics": true,
	}
	for k := range fields {
		if !allowed[k] {
			t.Errorf("unexpected audit field %q", k)
		}
	}
}

func TestEmitUnserializableEventStillBuffered(t *testing.T) {
	buf := captureLog(t)
	l := NewRingBufferLogger(3)
	l.Emit(AuditEvent{RequestID: "bad", Metrics: map[string]any{"f": func() {}}})
	if got := l.GetRecent(); len(got) != 1 || got[0].RequestID != "bad" {
		t.Errorf("events = %+v", got)
	}
	if !strings.Contains(buf.String(), "AUDIT ERROR") {
		t.Errorf("log = %q, want a marshalling error line", buf.String())
	}
}

func TestConcurrentEmitAndRead(t *testing.T) {
	captureLog(t)
	const (
		size    = 200
		writers = 16
		perW    = 100
	)
	l := NewRingBufferLogger(size)

	var wg sync.WaitGroup
	for w := 0; w < writers; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			for i := 0; i < perW; i++ {
				l.Emit(AuditEvent{Timestamp: 1, RequestID: fmt.Sprintf("w%d-%d", w, i), Step: "s", Outcome: "success"})
			}
		}(w)
	}
	for r := 0; r < 4; r++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 200; i++ {
				if n := len(l.GetRecent()); n > size {
					t.Errorf("len = %d exceeds capacity", n)
					return
				}
			}
		}()
	}
	wg.Wait()

	got := l.GetRecent()
	if len(got) != size {
		t.Fatalf("len = %d, want %d (%d emitted)", len(got), size, writers*perW)
	}
	// Per-writer order must be preserved: within the newest-first slice the
	// sequence numbers of one writer strictly decrease, and nothing is duplicated.
	last := map[int]int{}
	seen := map[string]bool{}
	for _, e := range got {
		if seen[e.RequestID] {
			t.Fatalf("duplicate event %s", e.RequestID)
		}
		seen[e.RequestID] = true
		var w, i int
		if _, err := fmt.Sscanf(e.RequestID, "w%d-%d", &w, &i); err != nil {
			t.Fatalf("bad request id %q", e.RequestID)
		}
		if prev, ok := last[w]; ok && i >= prev {
			t.Fatalf("writer %d out of order: %d after %d", w, i, prev)
		}
		last[w] = i
	}
}
