package types

import (
	"os"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

func okFlow(tenant, source string) FlowConfig {
	return FlowConfig{
		TenantID: tenant, SourceID: source, TTLSeconds: 60,
		RehydrationPolicy: "on_success",
		Operators:         map[string]OperatorParams{"DEFAULT": {Type: "token"}},
	}
}

func TestValidate(t *testing.T) {
	mut := func(f func(*FlowConfig)) FlowConfig {
		fc := okFlow("t", "s")
		f(&fc)
		return fc
	}
	tests := []struct {
		name    string
		flows   []FlowConfig
		wantErr string // empty = valid
	}{
		{"valid", []FlowConfig{okFlow("t", "s")}, ""},
		{"empty policy allowed", []FlowConfig{mut(func(f *FlowConfig) { f.RehydrationPolicy = "" })}, ""},
		{"no operators allowed", []FlowConfig{mut(func(f *FlowConfig) { f.Operators = nil })}, ""},
		{"same tenant different source", []FlowConfig{okFlow("t", "a"), okFlow("t", "b")}, ""},
		{"same source different tenant", []FlowConfig{okFlow("a", "s"), okFlow("b", "s")}, ""},
		{"NUL in ids does not collide", []FlowConfig{okFlow("a\x00b", "c"), okFlow("a", "b\x00c")}, ""},
		{"no flows", nil, "no flows"},
		{"missing tenant", []FlowConfig{mut(func(f *FlowConfig) { f.TenantID = "" })}, "tenantId is required"},
		{"missing source", []FlowConfig{mut(func(f *FlowConfig) { f.SourceID = "" })}, "sourceId is required"},
		{"duplicate", []FlowConfig{okFlow("t", "s"), okFlow("t", "s")}, "duplicate"},
		{"ttl zero", []FlowConfig{mut(func(f *FlowConfig) { f.TTLSeconds = 0 })}, "ttlSeconds must be > 0"},
		{"ttl negative", []FlowConfig{mut(func(f *FlowConfig) { f.TTLSeconds = -5 })}, "ttlSeconds must be > 0"},
		{"typo policy", []FlowConfig{mut(func(f *FlowConfig) { f.RehydrationPolicy = "on_sucess" })}, "unknown rehydrationPolicy"},
		{"policy case", []FlowConfig{mut(func(f *FlowConfig) { f.RehydrationPolicy = "On_Success" })}, "unknown rehydrationPolicy"},
		{"operator type mask", []FlowConfig{mut(func(f *FlowConfig) { f.Operators = map[string]OperatorParams{"PHONE": {Type: "mask"}} })}, `unsupported type "mask"`},
		{"operator type missing", []FlowConfig{mut(func(f *FlowConfig) { f.Operators = map[string]OperatorParams{"PHONE": {}} })}, "unsupported type"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			err := ConfigFile{Flows: tc.flows}.Validate()
			if tc.wantErr == "" {
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("error = %v, want containing %q", err, tc.wantErr)
			}
		})
	}
}

func TestValidateErrorNamesFlow(t *testing.T) {
	err := ConfigFile{Flows: []FlowConfig{okFlow("t", "s"), func() FlowConfig {
		f := okFlow("acme", "crm")
		f.TTLSeconds = 0
		return f
	}()}}.Validate()
	if err == nil || !strings.Contains(err.Error(), `tenantId="acme"`) || !strings.Contains(err.Error(), `sourceId="crm"`) {
		t.Fatalf("error should name the flow, got %v", err)
	}
}

func TestShippedFlowsYAMLIsValid(t *testing.T) {
	data, err := os.ReadFile("../../../../configs/flows.yaml")
	if err != nil {
		t.Fatal(err)
	}
	var cfg ConfigFile
	if err := yaml.Unmarshal(data, &cfg); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Validate(); err != nil {
		t.Fatalf("configs/flows.yaml invalid: %v", err)
	}
}
