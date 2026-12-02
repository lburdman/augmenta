package audit

import (
	"bytes"
	"encoding/json"
	"log"
	"reflect"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"
)

// captureLog redirects the standard logger to a buffer for the test.
func captureLog(t *testing.T) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	oldWriter, oldFlags, oldPrefix := log.Writer(), log.Flags(), log.Prefix()
	log.SetOutput(&buf)
	log.SetFlags(0)
	log.SetPrefix("")
	t.Cleanup(func() {
		log.SetOutput(oldWriter)
		log.SetFlags(oldFlags)
		log.SetPrefix(oldPrefix)
	})
	return &buf
}

func ev(step string, ts int64) AuditEvent {
	return AuditEvent{Timestamp: ts, RequestID: "r", TenantID: "t", SourceID: "s", Step: step, Outcome: "ok"}
}

func steps(events []AuditEvent) []string {
	out := make([]string, len(events))
	for i, e := range events {
		out[i] = e.Step
	}
	return out
}

func TestEmit_FillsZeroTimestamp(t *testing.T) {
	captureLog(t)
	r := NewRingBufferLogger(3)

	before := time.Now().UnixMilli()
	r.Emit(ev("a", 0))
	after := time.Now().UnixMilli()

	got := r.GetRecent()
	if len(got) != 1 {
		t.Fatalf("len = %d, want 1", len(got))
	}
	if got[0].Timestamp < before || got[0].Timestamp > after {
		t.Errorf("timestamp %d not within [%d, %d]", got[0].Timestamp, before, after)
	}
}

func TestEmit_PreservesProvidedTimestamp(t *testing.T) {
	captureLog(t)
	r := NewRingBufferLogger(3)

	r.Emit(ev("a", 12345))

	got := r.GetRecent()
	if len(got) != 1 || got[0].Timestamp != 12345 {
		t.Errorf("got %+v, want timestamp 12345", got)
	}
}

func TestGetRecent_EmptyBufferIsNonNilEmpty(t *testing.T) {
	r := NewRingBufferLogger(3)

	got := r.GetRecent()
	if got == nil {
		t.Fatal("GetRecent returned nil, want empty non-nil slice")
	}
	if len(got) != 0 {
		t.Errorf("len = %d, want 0", len(got))
	}
	if b, _ := json.Marshal(got); string(b) != "[]" {
		t.Errorf("JSON = %s, want []", b)
	}
}

func TestGetRecent_NewestFirst(t *testing.T) {
	captureLog(t)
	r := NewRingBufferLogger(5)

	for _, s := range []string{"a", "b", "c"} {
		r.Emit(ev(s, 1))
	}

	if got, want := steps(r.GetRecent()), []string{"c", "b", "a"}; !reflect.DeepEqual(got, want) {
		t.Errorf("order = %v, want %v", got, want)
	}
}

func TestGetRecent_ExactlyFull(t *testing.T) {
	captureLog(t)
	r := NewRingBufferLogger(3)

	for _, s := range []string{"a", "b", "c"} {
		r.Emit(ev(s, 1))
	}

	if got, want := steps(r.GetRecent()), []string{"c", "b", "a"}; !reflect.DeepEqual(got, want) {
		t.Errorf("order = %v, want %v", got, want)
	}
}

func TestGetRecent_WrapAround(t *testing.T) {
	captureLog(t)
	const size = 3
	r := NewRingBufferLogger(size)

	// 8 events = more than two full laps, ending mid-buffer.
	all := []string{"a", "b", "c", "d", "e", "f", "g", "h"}
	for _, s := range all {
		r.Emit(ev(s, 1))
	}

	got := r.GetRecent()
	if len(got) != size {
		t.Fatalf("len = %d, want %d", len(got), size)
	}
	if want := []string{"h", "g", "f"}; !reflect.DeepEqual(steps(got), want) {
		t.Errorf("order = %v, want %v", steps(got), want)
	}
}

func TestGetRecent_ReturnsCopy(t *testing.T) {
	captureLog(t)
	r := NewRingBufferLogger(3)
	r.Emit(ev("a", 1))
	r.Emit(ev("b", 1))

	first := r.GetRecent()
	first[0].Step = "mutated"
	first[1] = AuditEvent{Step: "overwritten"}
	first = append(first[:0], first...)

	if got, want := steps(r.GetRecent()), []string{"b", "a"}; !reflect.DeepEqual(got, want) {
		t.Errorf("buffer changed through returned slice: %v, want %v", got, want)
	}
}

func TestEmit_LogsMetadataOnlyJSON(t *testing.T) {
	buf := captureLog(t)
	r := NewRingBufferLogger(2)

	r.Emit(AuditEvent{
		Timestamp:  42,
		RequestID:  "req-1",
		TenantID:   "tenant-1",
		SourceID:   "source-1",
		FlowID:     "flow-1",
		Step:       "privacy",
		Outcome:    "success",
		ReasonCode: "OK",
		LatencyMs:  7,
		Metrics:    map[string]any{"entities": 3},
	})

	line := strings.TrimSpace(buf.String())
	const prefix = "AUDIT "
	if !strings.HasPrefix(line, prefix) {
		t.Fatalf("log line %q does not start with %q", line, prefix)
	}
	var fields map[string]any
	if err := json.Unmarshal([]byte(strings.TrimPrefix(line, prefix)), &fields); err != nil {
		t.Fatalf("AUDIT payload is not JSON: %v", err)
	}

	allowed := map[string]bool{
		"timestamp": true, "requestId": true, "tenantId": true, "sourceId": true,
		"flowId": true, "step": true, "outcome": true, "reason_code": true,
		"latency_ms": true, "metrics": true,
	}
	for k := range fields {
		if !allowed[k] {
			t.Errorf("unexpected field %q in audit log", k)
		}
	}
	if fields["requestId"] != "req-1" || fields["step"] != "privacy" || fields["timestamp"] != float64(42) {
		t.Errorf("unexpected payload: %v", fields)
	}
}

func TestEmit_ConcurrentDoesNotRaceOrOverflow(t *testing.T) {
	captureLog(t) // log.Logger is itself synchronized; avoid noisy output
	const (
		size       = 16
		goroutines = 50
		perG       = 40
	)
	r := NewRingBufferLogger(size)

	var wg sync.WaitGroup
	for g := 0; g < goroutines; g++ {
		wg.Add(1)
		go func(g int) {
			defer wg.Done()
			for i := 0; i < perG; i++ {
				r.Emit(AuditEvent{RequestID: "r", Step: "s", Outcome: "ok", LatencyMs: int64(g*perG + i)})
				// Concurrent readers must be safe too, and never see more than size.
				if n := len(r.GetRecent()); n > size {
					t.Errorf("GetRecent len = %d exceeds size %d", n, size)
				}
			}
		}(g)
	}
	wg.Wait()

	got := r.GetRecent()
	if len(got) != size {
		t.Fatalf("len = %d, want %d", len(got), size)
	}
	// Every retained event must be distinct (no slot written twice into the view).
	ids := make([]int, len(got))
	for i, e := range got {
		ids[i] = int(e.LatencyMs)
		if e.Timestamp == 0 {
			t.Errorf("event %d has zero timestamp", i)
		}
	}
	sort.Ints(ids)
	for i := 1; i < len(ids); i++ {
		if ids[i] == ids[i-1] {
			t.Errorf("duplicate event %d retained", ids[i])
		}
	}
}
