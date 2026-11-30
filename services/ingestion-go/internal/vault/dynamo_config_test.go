package vault

import (
	"context"
	"path/filepath"
	"testing"
)

// isolateAWSEnv blanks every AWS setting the SDK could read so the host's
// environment and config files cannot leak into the tests.
func isolateAWSEnv(t *testing.T) {
	t.Helper()
	for _, k := range []string{
		"AWS_REGION", "AWS_DEFAULT_REGION",
		"AWS_ACCESS_KEY_ID", "AWS_SECRET_ACCESS_KEY", "AWS_SESSION_TOKEN",
		"AWS_ACCESS_KEY", "AWS_SECRET_KEY", // legacy aliases also accepted by the SDK
		"AWS_PROFILE", "AWS_DEFAULT_PROFILE",
		"AWS_ROLE_ARN", "AWS_WEB_IDENTITY_TOKEN_FILE",
		"AWS_CONTAINER_CREDENTIALS_RELATIVE_URI", "AWS_CONTAINER_CREDENTIALS_FULL_URI",
		"AWS_CONTAINER_AUTHORIZATION_TOKEN", "AWS_CONTAINER_AUTHORIZATION_TOKEN_FILE",
	} {
		t.Setenv(k, "")
	}
	dir := t.TempDir()
	t.Setenv("AWS_EC2_METADATA_DISABLED", "true")
	t.Setenv("AWS_CONFIG_FILE", filepath.Join(dir, "no-config"))
	t.Setenv("AWS_SHARED_CREDENTIALS_FILE", filepath.Join(dir, "no-credentials"))
}

// Credential values are deliberately never included in failure messages.
func checkCreds(t *testing.T, ctx context.Context, region, wantRegion, wantID, wantSecret string, retrieve func(context.Context) (string, string, error)) {
	t.Helper()
	if region != wantRegion {
		t.Errorf("region mismatch: got %q, want %q", region, wantRegion)
	}
	id, secret, err := retrieve(ctx)
	if err != nil {
		t.Fatalf("retrieving credentials: %v", err)
	}
	if id != wantID {
		t.Errorf("access key ID did not match the expected value")
	}
	if secret != wantSecret {
		t.Errorf("secret access key did not match the expected value")
	}
}

func retrieveFrom(t *testing.T, endpoint string) (string, func(context.Context) (string, string, error), error) {
	t.Helper()
	cfg, err := loadAWSConfig(context.Background(), endpoint)
	if err != nil {
		return "", nil, err
	}
	return cfg.Region, func(ctx context.Context) (string, string, error) {
		c, err := cfg.Credentials.Retrieve(ctx)
		return c.AccessKeyID, c.SecretAccessKey, err
	}, nil
}

func TestLoadAWSConfig_RealAWSHonorsEnv(t *testing.T) {
	isolateAWSEnv(t)
	t.Setenv("AWS_REGION", "eu-west-1")
	t.Setenv("AWS_ACCESS_KEY_ID", "AKIATESTREALKEY")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "test-secret-value")

	region, retrieve, err := retrieveFrom(t, "")
	if err != nil {
		t.Fatalf("loadAWSConfig: %v", err)
	}
	checkCreds(t, context.Background(), region, "eu-west-1", "AKIATESTREALKEY", "test-secret-value", retrieve)
}

func TestLoadAWSConfig_RealAWSMissingRegionFails(t *testing.T) {
	isolateAWSEnv(t)
	t.Setenv("AWS_ACCESS_KEY_ID", "AKIATESTREALKEY")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "test-secret-value")

	if _, err := loadAWSConfig(context.Background(), ""); err == nil {
		t.Fatal("expected an error when no region is configured against real AWS")
	}
	if _, err := initClient(context.Background(), ""); err == nil {
		t.Fatal("expected initClient to return an error when no region is configured")
	}
}

func TestLoadAWSConfig_LocalEndpointFallsBackToDummy(t *testing.T) {
	isolateAWSEnv(t)

	region, retrieve, err := retrieveFrom(t, "http://localhost:8000")
	if err != nil {
		t.Fatalf("loadAWSConfig: %v", err)
	}
	checkCreds(t, context.Background(), region, "us-east-1", "dummy", "dummy", retrieve)
}

func TestLoadAWSConfig_LocalEndpointHonorsEnv(t *testing.T) {
	isolateAWSEnv(t)
	t.Setenv("AWS_REGION", "ap-south-1")
	t.Setenv("AWS_ACCESS_KEY_ID", "AKIATESTREALKEY")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "test-secret-value")

	region, retrieve, err := retrieveFrom(t, "http://localhost:8000")
	if err != nil {
		t.Fatalf("loadAWSConfig: %v", err)
	}
	checkCreds(t, context.Background(), region, "ap-south-1", "AKIATESTREALKEY", "test-secret-value", retrieve)
}
