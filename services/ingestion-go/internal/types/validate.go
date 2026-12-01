package types

import (
	"errors"
	"fmt"
)

// RehydrationOnSuccess is the only rehydration policy handlers.go acts on.
// An empty policy means "never rehydrate" (the handler reports it as skipped).
const RehydrationOnSuccess = "on_success"

// OperatorTypeToken is the only operator type the privacy-service implements.
const OperatorTypeToken = "token"

// flowKey identifies a flow. A struct (not a concatenated string) so that
// distinct pairs can never collide, whatever characters the IDs contain.
type flowKey struct {
	tenantID string
	sourceID string
}

// Validate checks every flow and returns an error naming the first offending
// flow. Callers must refuse to start when it fails.
func (c ConfigFile) Validate() error {
	if len(c.Flows) == 0 {
		return errors.New("no flows configured")
	}
	seen := make(map[flowKey]int, len(c.Flows))
	for i, f := range c.Flows {
		name := fmt.Sprintf("flow #%d (tenantId=%q, sourceId=%q)", i+1, f.TenantID, f.SourceID)
		if f.TenantID == "" {
			return fmt.Errorf("%s: tenantId is required", name)
		}
		if f.SourceID == "" {
			return fmt.Errorf("%s: sourceId is required", name)
		}
		k := flowKey{f.TenantID, f.SourceID}
		if prev, dup := seen[k]; dup {
			return fmt.Errorf("%s: duplicate of flow #%d for the same tenantId and sourceId", name, prev)
		}
		seen[k] = i + 1
		if f.TTLSeconds <= 0 {
			return fmt.Errorf("%s: ttlSeconds must be > 0, got %d", name, f.TTLSeconds)
		}
		if f.RehydrationPolicy != "" && f.RehydrationPolicy != RehydrationOnSuccess {
			return fmt.Errorf("%s: unknown rehydrationPolicy %q (allowed: %q or empty)", name, f.RehydrationPolicy, RehydrationOnSuccess)
		}
		for entity, op := range f.Operators {
			if op.Type != OperatorTypeToken {
				return fmt.Errorf("%s: operator %q has unsupported type %q (only %q is implemented)", name, entity, op.Type, OperatorTypeToken)
			}
		}
	}
	return nil
}
