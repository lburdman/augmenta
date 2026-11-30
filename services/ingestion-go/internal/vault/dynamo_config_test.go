package vault

import (
	"context"
	"os"
	"path/filepath"
	"testing"
)

// cleanAWSEnv isolates the test from the developer's real AWS configuration.
func cleanAWSEnv(t *testing.T) string {
	t.Helper()
	for _, k := range []string{
		"AWS_REGION", "AWS_DEFAULT_REGION", "AWS_ACCESS_KEY_ID", "AWS_SECRET_ACCESS_KEY",
		"AWS_SESSION_TOKEN", "AWS_PROFILE", "AWS_CONTAINER_CREDENTIALS_RELATIVE_URI",
		"AWS_CONTAINER_CREDENTIALS_FULL_URI", "AWS_WEB_IDENTITY_TOKEN_FILE", "AWS_ROLE_ARN",
	} {
		t.Setenv(k, "")
		os.Unsetenv(k)
	}
	dir := t.TempDir()
	t.Setenv("AWS_CONFIG_FILE", filepath.Join(dir, "config"))
	t.Setenv("AWS_SHARED_CREDENTIALS_FILE", filepath.Join(dir, "credentials"))
	t.Setenv("AWS_EC2_METADATA_DISABLED", "true")
	return dir
}

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestLoadAWSConfig_LocalEndpointWithoutAWSConfig(t *testing.T) {
	cleanAWSEnv(t)
	for _, ep := range []string{"http://dynamodb:8000", "http://localhost:8000", "http://127.0.0.1:8000", "http://[::1]:8000"} {
		cfg, err := loadAWSConfig(context.Background(), ep)
		if err != nil {
			t.Fatalf("%s: unexpected error: %v", ep, err)
		}
		if cfg.Region != "us-east-1" {
			t.Errorf("%s: region = %q, want us-east-1", ep, cfg.Region)
		}
		creds, err := cfg.Credentials.Retrieve(context.Background())
		if err != nil || creds.AccessKeyID != "dummy" {
			t.Errorf("%s: want dummy credentials, got %+v (err %v)", ep, creds, err)
		}
	}
}

func TestLoadAWSConfig_LocalEndpointHonorsEnvRegionButUsesDummyCredentials(t *testing.T) {
	cleanAWSEnv(t)
	t.Setenv("AWS_REGION", "eu-west-1")
	t.Setenv("AWS_ACCESS_KEY_ID", "AKIAEXAMPLE")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "secret")

	cfg, err := loadAWSConfig(context.Background(), "http://localhost:8000")
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Region != "eu-west-1" {
		t.Errorf("region = %q, want eu-west-1", cfg.Region)
	}
	creds, err := cfg.Credentials.Retrieve(context.Background())
	if err != nil || creds.AccessKeyID != "dummy" {
		t.Errorf("want dummy credentials for the local endpoint, got %+v (err %v)", creds, err)
	}
}

func TestLoadAWSConfig_PrivateEndpointUsesSharedDefaultProfile(t *testing.T) {
	dir := cleanAWSEnv(t)
	writeFile(t, filepath.Join(dir, "credentials"), "[default]\naws_access_key_id = AKIAPROFILE\naws_secret_access_key = s\n")
	writeFile(t, filepath.Join(dir, "config"), "[default]\nregion = ap-south-1\n")

	cfg, err := loadAWSConfig(context.Background(), "http://192.168.1.20:8000")
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Region != "ap-south-1" {
		t.Errorf("region = %q, want ap-south-1", cfg.Region)
	}
	creds, err := cfg.Credentials.Retrieve(context.Background())
	if err != nil || creds.AccessKeyID != "AKIAPROFILE" {
		t.Errorf("want shared profile credentials, got %+v (err %v)", creds, err)
	}
}

func TestLoadAWSConfig_LocalEndpointFallsBackWhenProfileUnusable(t *testing.T) {
	dir := cleanAWSEnv(t)
	// Profile exists but cannot yield credentials (e.g. expired/unconfigured SSO).
	writeFile(t, filepath.Join(dir, "config"), "[profile dev]\nregion = us-west-2\nsso_session = missing\n")
	t.Setenv("AWS_PROFILE", "dev")

	cfg, err := loadAWSConfig(context.Background(), "http://localhost:8000")
	if err != nil {
		t.Fatal(err)
	}
	creds, err := cfg.Credentials.Retrieve(context.Background())
	if err != nil || creds.AccessKeyID != "dummy" {
		t.Errorf("want dummy fallback, got %+v (err %v)", creds, err)
	}
}

func TestLoadAWSConfig_LocalEndpointMissingProfile(t *testing.T) {
	cleanAWSEnv(t)
	t.Setenv("AWS_PROFILE", "does-not-exist")

	cfg, err := loadAWSConfig(context.Background(), "http://localhost:8000")
	if err != nil {
		t.Fatal(err)
	}
	creds, err := cfg.Credentials.Retrieve(context.Background())
	if err != nil || creds.AccessKeyID != "dummy" {
		t.Errorf("want dummy fallback, got %+v (err %v)", creds, err)
	}
}

func TestLoadAWSConfig_AWSUsesEnvironment(t *testing.T) {
	cleanAWSEnv(t)
	t.Setenv("AWS_REGION", "eu-central-1")
	t.Setenv("AWS_ACCESS_KEY_ID", "AKIAREAL")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "secret")

	cfg, err := loadAWSConfig(context.Background(), "")
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Region != "eu-central-1" {
		t.Errorf("region = %q, want eu-central-1", cfg.Region)
	}
	creds, err := cfg.Credentials.Retrieve(context.Background())
	if err != nil || creds.AccessKeyID != "AKIAREAL" {
		t.Errorf("want env credentials, got %+v (err %v)", creds, err)
	}
}

func TestLoadAWSConfig_AWSRequiresRegion(t *testing.T) {
	cleanAWSEnv(t)
	if _, err := loadAWSConfig(context.Background(), ""); err == nil {
		t.Fatal("expected error when no region is configured for AWS")
	}
}

func TestLoadAWSConfig_AWSNeverFallsBackToDummy(t *testing.T) {
	cleanAWSEnv(t)
	t.Setenv("AWS_REGION", "us-east-1")

	cfg, err := loadAWSConfig(context.Background(), "")
	if err != nil {
		t.Fatal(err)
	}
	if creds, err := cfg.Credentials.Retrieve(context.Background()); err == nil {
		t.Errorf("expected credential error against AWS without credentials, got %+v", creds)
	}
}
