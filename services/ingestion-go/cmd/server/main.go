package main

import (
	"context"
	"log"
	"net/http"
	"os"

	"github.com/lburdman/augmenta/services/ingestion-go/internal/audit"
	"github.com/lburdman/augmenta/services/ingestion-go/internal/config"
	internalhttp "github.com/lburdman/augmenta/services/ingestion-go/internal/http"
	"github.com/lburdman/augmenta/services/ingestion-go/internal/privacy"
	"github.com/lburdman/augmenta/services/ingestion-go/internal/types"
	"github.com/lburdman/augmenta/services/ingestion-go/internal/vault"
	"gopkg.in/yaml.v3"
)

func main() {
	log.SetFlags(0) // Remove default timestamp prefix from stdlib logger if we format manually, though standard is fine

	// Environment configuration: any invalid value aborts startup (fail closed).
	env, err := config.Load()
	if err != nil {
		log.Fatalf("invalid configuration: %v", err)
	}

	// Read flow config
	cfgData, err := os.ReadFile(env.FlowsConfigPath)
	if err != nil {
		log.Fatalf("failed to read configuration file at %s: %v", env.FlowsConfigPath, err)
	}

	var cfg types.ConfigFile
	if err := yaml.Unmarshal(cfgData, &cfg); err != nil {
		log.Fatalf("failed to parse yaml configuration: %v", err)
	}

	if err := cfg.Validate(); err != nil {
		log.Fatalf("invalid flows configuration in %s: %v", env.FlowsConfigPath, err)
	}

	log.Printf("Loaded %d flows from config", len(cfg.Flows))

	client := privacy.NewClient(env.PrivacyURL, env.LLMGatewayURL, env.PrivacyTimeout, env.LLMTimeout)

	var vlt vault.Vault
	if env.VaultEnabled() {
		log.Println("Initializing DynamoDB Vault...")

		v, err := vault.NewDynamoVault(context.Background(), env.DynamoDBEndpoint, env.VaultKeysTable, env.VaultItemsTable, env.VaultTimeout, env.MasterKey, env.EncryptionMode)
		if err != nil {
			log.Fatalf("Failed to initialize vault: %v", err)
		}
		vlt = v
	}

	var auditLogger audit.Logger
	if env.AuditAdminEnabled {
		log.Println("Initializing Audit In-Memory Ring Buffer Logger (Dev Only)...")
		auditLogger = audit.NewRingBufferLogger(200)
	}

	server := internalhttp.NewServer(cfg.Flows, client, vlt, auditLogger)

	log.Printf("Starting Ingestion Service on port %s", env.Port)
	if err := http.ListenAndServe(":"+env.Port, server); err != nil {
		log.Fatalf("Server failed: %v", err)
	}
}
