package config

import (
	"math"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/lburdman/augmenta/services/ingestion-go/internal/types"
	"gopkg.in/yaml.v3"
)

func validFlow() types.FlowConfig {
	return types.FlowConfig{
		TenantID:          "t1",
		SourceID:          "s1",
		TTLSeconds:        60,
		RehydrationPolicy: "on_success",
		Operators:         map[string]types.OperatorParams{"EMAIL_ADDRESS": {Type: "replace", NewValue: "<EMAIL>"}},
	}
}

func TestValidateFlows(t *testing.T) {
	mod := func(f func(*types.FlowConfig)) types.FlowConfig {
		fl := validFlow()
		f(&fl)
		return fl
	}
	other := validFlow()
	other.SourceID = "s2"

	tests := []struct {
		name    string
		flows   []types.FlowConfig
		wantErr []string // substrings; nil means valid
	}{
		{"valid", []types.FlowConfig{validFlow(), other}, nil},
		{"empty policy ok", []types.FlowConfig{mod(func(f *types.FlowConfig) { f.RehydrationPolicy = "" })}, nil},
		{"no operators ok", []types.FlowConfig{mod(func(f *types.FlowConfig) { f.Operators = nil })}, nil},
		{"empty flows", nil, []string{"flows"}},
		{"empty tenant", []types.FlowConfig{mod(func(f *types.FlowConfig) { f.TenantID = "" })}, []string{"flows[0].tenantId"}},
		{"empty source", []types.FlowConfig{validFlow(), mod(func(f *types.FlowConfig) { f.SourceID = "" })}, []string{"flows[1].sourceId"}},
		{"duplicate", []types.FlowConfig{validFlow(), validFlow()}, []string{"flows[1]", "duplicate", "flows[0]"}},
		{"ttl zero", []types.FlowConfig{mod(func(f *types.FlowConfig) { f.TTLSeconds = 0 })}, []string{"flows[0].ttlSeconds"}},
		{"ttl negative", []types.FlowConfig{mod(func(f *types.FlowConfig) { f.TTLSeconds = -5 })}, []string{"flows[0].ttlSeconds"}},
		{"unknown policy", []types.FlowConfig{mod(func(f *types.FlowConfig) { f.RehydrationPolicy = "always" })}, []string{"flows[0].rehydrationPolicy", "always"}},
		{"empty operator type", []types.FlowConfig{mod(func(f *types.FlowConfig) {
			f.Operators = map[string]types.OperatorParams{"PERSON": {}}
		})}, []string{"flows[0].operators", "PERSON", "type"}},
		{"multiple problems collected", []types.FlowConfig{mod(func(f *types.FlowConfig) {
			f.TenantID = ""
			f.TTLSeconds = 0
		})}, []string{"flows[0].tenantId", "flows[0].ttlSeconds"}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			err := ValidateFlows(types.ConfigFile{Flows: tc.flows})
			if tc.wantErr == nil {
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				return
			}
			if err == nil {
				t.Fatal("expected error, got nil")
			}
			for _, s := range tc.wantErr {
				if !strings.Contains(err.Error(), s) {
					t.Errorf("error %q does not contain %q", err, s)
				}
			}
		})
	}
}

func TestRepoFlowsYAMLIsValid(t *testing.T) {
	data, err := os.ReadFile("../../../../configs/flows.yaml")
	if err != nil {
		t.Fatalf("read flows.yaml: %v", err)
	}
	var cfg types.ConfigFile
	if err := yaml.Unmarshal(data, &cfg); err != nil {
		t.Fatalf("parse: %v", err)
	}
	if len(cfg.Flows) < 2 {
		t.Fatalf("expected at least 2 flows, got %d", len(cfg.Flows))
	}
	if err := ValidateFlows(cfg); err != nil {
		t.Fatalf("repo flows.yaml invalid: %v", err)
	}
}

func TestIntFromEnv(t *testing.T) {
	const name = "TEST_INT_FROM_ENV"
	tests := []struct {
		name    string
		set     bool
		value   string
		def     int
		want    int
		wantErr bool
	}{
		{"unset", false, "", 2000, 2000, false},
		{"empty", true, "", 2000, 2000, false},
		{"valid", true, "1500", 2000, 1500, false},
		{"zero", true, "0", 2000, 0, false},
		{"non-numeric", true, "abc", 2000, 0, true},
		{"float", true, "1.5", 2000, 0, true},
		{"negative", true, "-1", 2000, 0, true},
		{"out of int range", true, "99999999999999999999", 2000, 0, true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if tc.set {
				t.Setenv(name, tc.value)
			} else {
				t.Setenv(name, "")
				os.Unsetenv(name)
			}
			got, err := IntFromEnv(name, tc.def)
			if tc.wantErr {
				if err == nil {
					t.Fatal("expected error")
				}
				if !strings.Contains(err.Error(), name) {
					t.Errorf("error %q does not name the variable", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if got != tc.want {
				t.Errorf("got %d, want %d", got, tc.want)
			}
		})
	}
}

func TestMillisToDuration(t *testing.T) {
	maxMs := math.MaxInt64 / int64(time.Millisecond)
	if strconv.IntSize == 64 {
		d, err := MillisToDuration("X_MS", int(maxMs))
		if err != nil || d != time.Duration(maxMs)*time.Millisecond || d < 0 {
			t.Fatalf("max boundary: d=%v err=%v", d, err)
		}
		_, err = MillisToDuration("X_MS", int(maxMs)+1)
		if err == nil || !strings.Contains(err.Error(), "X_MS") {
			t.Fatalf("expected overflow error naming variable, got %v", err)
		}
	}
	if d, err := MillisToDuration("X_MS", 2000); err != nil || d != 2*time.Second {
		t.Fatalf("2000ms: d=%v err=%v", d, err)
	}
	if _, err := MillisToDuration("X_MS", -1); err == nil {
		t.Fatal("expected error for negative")
	}
}

func TestDurationMsFromEnv(t *testing.T) {
	const name = "TEST_DUR_MS"
	t.Setenv(name, "")
	if d, err := DurationMsFromEnv(name, 2000); err != nil || d != 2*time.Second {
		t.Fatalf("default: d=%v err=%v", d, err)
	}
	t.Setenv(name, "250")
	if d, err := DurationMsFromEnv(name, 2000); err != nil || d != 250*time.Millisecond {
		t.Fatalf("value: d=%v err=%v", d, err)
	}
	t.Setenv(name, "x")
	if _, err := DurationMsFromEnv(name, 2000); err == nil || !strings.Contains(err.Error(), name) {
		t.Fatalf("expected error naming variable, got %v", err)
	}
	if strconv.IntSize == 64 {
		t.Setenv(name, "9223372036855")
		if _, err := DurationMsFromEnv(name, 2000); err == nil || !strings.Contains(err.Error(), name) {
			t.Fatalf("expected overflow error naming variable, got %v", err)
		}
	}
}
