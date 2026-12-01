// Package config reads and validates the ingestion service environment once, at
// startup. Any invalid value is an error (fail closed): nothing is silently
// ignored or replaced by a default.
package config

import (
	"encoding/base64"
	"errors"
	"fmt"
	"math"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/lburdman/augmenta/services/ingestion-go/internal/vault"
)

const (
	// EncryptionModeDev is the only supported vault encryption mode.
	EncryptionModeDev = "dev"

	// BackendDynamoDB is the VAULT_BACKEND value that enables the vault.
	BackendDynamoDB = "dynamodb"

	masterKeyLen = 32
	maxTimeoutMS = math.MaxInt64 / int64(time.Millisecond)
)

// Config is the validated service configuration.
type Config struct {
	FlowsConfigPath string
	Port            string

	PrivacyURL     string
	PrivacyTimeout time.Duration

	LLMGatewayURL string
	LLMTimeout    time.Duration

	// VaultBackend is the raw VAULT_BACKEND value; the vault is enabled only
	// when it equals BackendDynamoDB.
	VaultBackend string
	// DynamoDBEndpoint is the resolved DYNAMODB_ENDPOINT: unset resolves to the
	// Compose DynamoDB Local, set but empty stays empty (standard AWS endpoint).
	DynamoDBEndpoint string
	VaultTimeout     time.Duration // 0 means no timeout
	EncryptionMode   string
	// MasterKey is only populated (and required) when the vault is enabled.
	MasterKey       []byte
	VaultKeysTable  string
	VaultItemsTable string

	AuditAdminEnabled bool
}

// VaultEnabled reports whether the DynamoDB vault must be initialized.
func (c Config) VaultEnabled() bool { return c.VaultBackend == BackendDynamoDB }

// Load reads the configuration from the process environment.
func Load() (Config, error) {
	var errs []error
	cfg := Config{
		FlowsConfigPath:   stringOr("FLOWS_CONFIG_PATH", "/configs/flows.yaml"),
		Port:              stringOr("PORT", "8080"),
		PrivacyURL:        stringOr("PRIVACY_SERVICE_URL", "http://privacy-service:8000"),
		LLMGatewayURL:     stringOr("LLM_GATEWAY_URL", "http://llm-gateway-go:7001"),
		VaultBackend:      os.Getenv("VAULT_BACKEND"),
		DynamoDBEndpoint:  vault.EndpointFromEnv(),
		EncryptionMode:    stringOr("VAULT_ENCRYPTION_MODE", EncryptionModeDev),
		VaultKeysTable:    stringOr("VAULT_KEYS_TABLE", "augmenta_vault_keys"),
		VaultItemsTable:   stringOr("VAULT_ITEMS_TABLE", "augmenta_vault_items"),
		AuditAdminEnabled: os.Getenv("AUDIT_ADMIN_ENABLED") == "true",
	}

	var err error
	if cfg.PrivacyTimeout, err = timeoutFromEnv("PRIVACY_TIMEOUT_MS", 2000); err != nil {
		errs = append(errs, err)
	}
	if cfg.LLMTimeout, err = timeoutFromEnv("LLM_TIMEOUT_MS", 2000); err != nil {
		errs = append(errs, err)
	}
	if cfg.VaultTimeout, err = timeoutFromEnv("VAULT_TIMEOUT_MS", 0); err != nil {
		errs = append(errs, err)
	}

	if cfg.EncryptionMode != EncryptionModeDev {
		errs = append(errs, fmt.Errorf("VAULT_ENCRYPTION_MODE %q is not supported (only %q)", cfg.EncryptionMode, EncryptionModeDev))
	}

	if cfg.VaultEnabled() {
		key, err := masterKeyFromEnv()
		if err != nil {
			errs = append(errs, err)
		}
		cfg.MasterKey = key
	}

	if len(errs) > 0 {
		return Config{}, errors.Join(errs...)
	}
	return cfg, nil
}

func stringOr(name, def string) string {
	if v := os.Getenv(name); v != "" {
		return v
	}
	return def
}

// timeoutFromEnv parses a non-negative integer number of milliseconds. Unset or
// empty yields the default; anything else that is not valid is an error.
func timeoutFromEnv(name string, defMS int64) (time.Duration, error) {
	raw := os.Getenv(name)
	if raw == "" {
		return time.Duration(defMS) * time.Millisecond, nil
	}
	ms, err := strconv.ParseInt(strings.TrimSpace(raw), 10, 64)
	if err != nil {
		return 0, fmt.Errorf("%s must be an integer number of milliseconds, got %q", name, raw)
	}
	if ms < 0 {
		return 0, fmt.Errorf("%s must not be negative, got %d", name, ms)
	}
	if ms > maxTimeoutMS {
		return 0, fmt.Errorf("%s is out of range, got %d", name, ms)
	}
	return time.Duration(ms) * time.Millisecond, nil
}

func masterKeyFromEnv() ([]byte, error) {
	raw := os.Getenv("VAULT_MASTER_KEY_B64")
	if raw == "" {
		return nil, errors.New("VAULT_MASTER_KEY_B64 is required for vault encryption")
	}
	key, err := base64.StdEncoding.DecodeString(raw)
	if err != nil || len(key) != masterKeyLen {
		return nil, errors.New("VAULT_MASTER_KEY_B64 must be a valid 32-byte base64 string")
	}
	return key, nil
}
