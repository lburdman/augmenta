// Package config validates the ingestion service configuration at startup.
package config

import (
	"errors"
	"fmt"
	"math"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/lburdman/augmenta/services/ingestion-go/internal/types"
)

// RehydrationOnSuccess is the only rehydration policy the handlers act on.
// An empty policy is accepted and means "no rehydration".
const RehydrationOnSuccess = "on_success"

// ValidateFlows checks the parsed flows.yaml and returns one error listing
// every problem found, each naming the flow index and field.
func ValidateFlows(cfg types.ConfigFile) error {
	if len(cfg.Flows) == 0 {
		return errors.New("flows: must contain at least one flow")
	}

	var problems []string
	seen := make(map[[2]string]int)

	for i, f := range cfg.Flows {
		if f.TenantID == "" {
			problems = append(problems, fmt.Sprintf("flows[%d].tenantId: must not be empty", i))
		}
		if f.SourceID == "" {
			problems = append(problems, fmt.Sprintf("flows[%d].sourceId: must not be empty", i))
		}
		if f.TenantID != "" && f.SourceID != "" {
			key := [2]string{f.TenantID, f.SourceID}
			if first, dup := seen[key]; dup {
				problems = append(problems, fmt.Sprintf("flows[%d]: duplicate (tenantId, sourceId) pair (%q, %q), already defined by flows[%d]", i, f.TenantID, f.SourceID, first))
			} else {
				seen[key] = i
			}
		}
		if f.TTLSeconds <= 0 {
			problems = append(problems, fmt.Sprintf("flows[%d].ttlSeconds: must be greater than 0, got %d", i, f.TTLSeconds))
		}
		if f.RehydrationPolicy != "" && f.RehydrationPolicy != RehydrationOnSuccess {
			problems = append(problems, fmt.Sprintf("flows[%d].rehydrationPolicy: unknown value %q (allowed: %q or empty)", i, f.RehydrationPolicy, RehydrationOnSuccess))
		}
		for entity, op := range f.Operators {
			if op.Type == "" {
				problems = append(problems, fmt.Sprintf("flows[%d].operators[%q].type: must not be empty", i, entity))
			}
		}
	}

	if len(problems) > 0 {
		return fmt.Errorf("invalid flows configuration:\n  - %s", strings.Join(problems, "\n  - "))
	}
	return nil
}

// IntFromEnv reads a non-negative integer from the environment variable name.
// An unset or empty variable yields def.
func IntFromEnv(name string, def int) (int, error) {
	raw := os.Getenv(name)
	if raw == "" {
		return def, nil
	}
	v, err := strconv.Atoi(raw)
	if err != nil {
		return 0, fmt.Errorf("%s: %q is not a valid integer", name, raw)
	}
	if v < 0 {
		return 0, fmt.Errorf("%s: must not be negative, got %d", name, v)
	}
	return v, nil
}

// MillisToDuration converts a millisecond count read from variable name into a
// time.Duration, rejecting values that would overflow.
func MillisToDuration(name string, ms int) (time.Duration, error) {
	if ms < 0 {
		return 0, fmt.Errorf("%s: must not be negative, got %d", name, ms)
	}
	if int64(ms) > math.MaxInt64/int64(time.Millisecond) {
		return 0, fmt.Errorf("%s: %d ms is too large to represent as a duration", name, ms)
	}
	return time.Duration(ms) * time.Millisecond, nil
}

// DurationMsFromEnv combines IntFromEnv and MillisToDuration.
func DurationMsFromEnv(name string, defMs int) (time.Duration, error) {
	ms, err := IntFromEnv(name, defMs)
	if err != nil {
		return 0, err
	}
	return MillisToDuration(name, ms)
}
