package config

import (
	"bytes"
	"encoding/base64"
	"os"
	"strings"
	"testing"
	"time"
)

// managedVars are cleared before every case so the host environment never leaks in.
var managedVars = []string{
	"FLOWS_CONFIG_PATH", "PORT", "PRIVACY_SERVICE_URL", "PRIVACY_TIMEOUT_MS",
	"LLM_GATEWAY_URL", "LLM_TIMEOUT_MS", "VAULT_BACKEND", "DYNAMODB_ENDPOINT",
	"VAULT_TIMEOUT_MS", "VAULT_ENCRYPTION_MODE", "VAULT_MASTER_KEY_B64",
	"VAULT_KEYS_TABLE", "VAULT_ITEMS_TABLE", "AUDIT_ADMIN_ENABLED",
}

// setEnv clears every managed variable, then sets the given ones.
func setEnv(t *testing.T, env map[string]string) {
	t.Helper()
	for _, name := range managedVars {
		t.Setenv(name, "")
	}
	for k, v := range env {
		t.Setenv(k, v)
	}
}

// unsetEnv removes a variable for the test; t.Setenv registers the restore.
func unsetEnv(t *testing.T, name string) {
	t.Helper()
	t.Setenv(name, "")
	if err := os.Unsetenv(name); err != nil {
		t.Fatal(err)
	}
}

// testKey is a deterministic, obviously fake 32-byte key built at runtime.
func testKey(n int) string {
	return base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{'k'}, n))
}

func TestLoadDefaults(t *testing.T) {
	setEnv(t, nil)
	cfg, err := Load()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if cfg.FlowsConfigPath != "/configs/flows.yaml" || cfg.Port != "8080" ||
		cfg.PrivacyURL != "http://privacy-service:8000" || cfg.LLMGatewayURL != "http://llm-gateway-go:7001" {
		t.Errorf("unexpected string defaults: %+v", cfg)
	}
	if cfg.PrivacyTimeout != 2*time.Second || cfg.LLMTimeout != 2*time.Second || cfg.VaultTimeout != 0 {
		t.Errorf("unexpected timeout defaults: %v %v %v", cfg.PrivacyTimeout, cfg.LLMTimeout, cfg.VaultTimeout)
	}
	if cfg.EncryptionMode != "dev" || cfg.VaultKeysTable != "augmenta_vault_keys" || cfg.VaultItemsTable != "augmenta_vault_items" {
		t.Errorf("unexpected vault defaults: %+v", cfg)
	}
	if cfg.VaultEnabled() || cfg.MasterKey != nil || cfg.AuditAdminEnabled {
		t.Errorf("vault/audit must be off by default: %+v", cfg)
	}
}

func TestLoadValid(t *testing.T) {
	setEnv(t, map[string]string{
		"PORT": "9000", "PRIVACY_TIMEOUT_MS": "1500", "LLM_TIMEOUT_MS": "3500", "VAULT_TIMEOUT_MS": "0",
		"VAULT_BACKEND": "dynamodb", "VAULT_MASTER_KEY_B64": testKey(32),
		"VAULT_KEYS_TABLE": "k", "VAULT_ITEMS_TABLE": "i", "AUDIT_ADMIN_ENABLED": "true",
	})
	cfg, err := Load()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if cfg.Port != "9000" || cfg.PrivacyTimeout != 1500*time.Millisecond || cfg.LLMTimeout != 3500*time.Millisecond || cfg.VaultTimeout != 0 {
		t.Errorf("unexpected values: %+v", cfg)
	}
	if !cfg.VaultEnabled() || len(cfg.MasterKey) != 32 || cfg.VaultKeysTable != "k" || cfg.VaultItemsTable != "i" || !cfg.AuditAdminEnabled {
		t.Errorf("unexpected vault values: %+v", cfg)
	}
}

func TestLoadInvalid(t *testing.T) {
	vaultOn := map[string]string{"VAULT_BACKEND": "dynamodb", "VAULT_MASTER_KEY_B64": testKey(32)}
	tests := []struct {
		name    string
		env     map[string]string
		wantErr string
	}{
		{"privacy timeout not numeric", map[string]string{"PRIVACY_TIMEOUT_MS": "abc"}, "PRIVACY_TIMEOUT_MS"},
		{"privacy timeout decimal", map[string]string{"PRIVACY_TIMEOUT_MS": "1.5"}, "PRIVACY_TIMEOUT_MS"},
		{"privacy timeout negative", map[string]string{"PRIVACY_TIMEOUT_MS": "-1"}, "PRIVACY_TIMEOUT_MS"},
		{"llm timeout not numeric", map[string]string{"LLM_TIMEOUT_MS": "2s"}, "LLM_TIMEOUT_MS"},
		{"llm timeout negative", map[string]string{"LLM_TIMEOUT_MS": "-500"}, "LLM_TIMEOUT_MS"},
		{"vault timeout not numeric", map[string]string{"VAULT_TIMEOUT_MS": "fast"}, "VAULT_TIMEOUT_MS"},
		{"vault timeout negative", map[string]string{"VAULT_TIMEOUT_MS": "-2000"}, "VAULT_TIMEOUT_MS"},
		{"timeout overflows duration", map[string]string{"VAULT_TIMEOUT_MS": "9223372036854775807"}, "out of range"},
		{"timeout overflows int64", map[string]string{"LLM_TIMEOUT_MS": "99999999999999999999"}, "LLM_TIMEOUT_MS"},
		{"unsupported encryption mode", map[string]string{"VAULT_ENCRYPTION_MODE": "kms"}, "VAULT_ENCRYPTION_MODE"},
		{"encryption mode wrong case", map[string]string{"VAULT_ENCRYPTION_MODE": "DEV"}, "VAULT_ENCRYPTION_MODE"},
		{"master key missing", map[string]string{"VAULT_BACKEND": "dynamodb"}, "VAULT_MASTER_KEY_B64 is required"},
		{"master key not base64", map[string]string{"VAULT_BACKEND": "dynamodb", "VAULT_MASTER_KEY_B64": "!!!not-base64!!!"}, "32-byte"},
		{"master key too short", map[string]string{"VAULT_BACKEND": "dynamodb", "VAULT_MASTER_KEY_B64": testKey(16)}, "32-byte"},
		{"master key too long", map[string]string{"VAULT_BACKEND": "dynamodb", "VAULT_MASTER_KEY_B64": testKey(33)}, "32-byte"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			setEnv(t, tc.env)
			_, err := Load()
			if err == nil {
				t.Fatal("expected an error, got nil")
			}
			if !strings.Contains(err.Error(), tc.wantErr) {
				t.Errorf("error %q does not mention %q", err, tc.wantErr)
			}
		})
	}

	t.Run("all problems are reported together", func(t *testing.T) {
		env := map[string]string{"PRIVACY_TIMEOUT_MS": "x", "VAULT_ENCRYPTION_MODE": "kms"}
		for k, v := range vaultOn {
			env[k] = v
		}
		setEnv(t, env)
		_, err := Load()
		if err == nil || !strings.Contains(err.Error(), "PRIVACY_TIMEOUT_MS") || !strings.Contains(err.Error(), "VAULT_ENCRYPTION_MODE") {
			t.Fatalf("expected both errors, got %v", err)
		}
	})
}

func TestMasterKeyOnlyRequiredWithVault(t *testing.T) {
	setEnv(t, map[string]string{"VAULT_MASTER_KEY_B64": "garbage"})
	if _, err := Load(); err != nil {
		t.Fatalf("master key must not be checked when the vault is disabled: %v", err)
	}
}

func TestDynamoDBEndpoint(t *testing.T) {
	t.Run("unset resolves to Compose DynamoDB Local", func(t *testing.T) {
		setEnv(t, nil)
		// setEnv leaves the variable set-but-empty; unset it for real.
		unsetEnv(t, "DYNAMODB_ENDPOINT")
		cfg, err := Load()
		if err != nil {
			t.Fatal(err)
		}
		if cfg.DynamoDBEndpoint != "http://dynamodb:8000" {
			t.Errorf("got %q", cfg.DynamoDBEndpoint)
		}
	})
	t.Run("set but empty stays empty (real AWS)", func(t *testing.T) {
		setEnv(t, nil) // sets DYNAMODB_ENDPOINT to ""
		cfg, err := Load()
		if err != nil {
			t.Fatal(err)
		}
		if cfg.DynamoDBEndpoint != "" {
			t.Errorf("got %q, want empty", cfg.DynamoDBEndpoint)
		}
	})
	t.Run("explicit value is kept", func(t *testing.T) {
		setEnv(t, map[string]string{"DYNAMODB_ENDPOINT": "http://localhost:8001"})
		cfg, err := Load()
		if err != nil {
			t.Fatal(err)
		}
		if cfg.DynamoDBEndpoint != "http://localhost:8001" {
			t.Errorf("got %q", cfg.DynamoDBEndpoint)
		}
	})
}
