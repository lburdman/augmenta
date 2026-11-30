package vault

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
)

// setEndpointEnv sets DYNAMODB_ENDPOINT to value, or removes it when unset is true.
func setEndpointEnv(t *testing.T, value string, unset bool) {
	t.Helper()
	t.Setenv("DYNAMODB_ENDPOINT", value) // registers restoration
	if unset {
		os.Unsetenv("DYNAMODB_ENDPOINT")
	}
}

func TestEndpointFromEnv(t *testing.T) {
	t.Run("unset means local compose DynamoDB", func(t *testing.T) {
		setEndpointEnv(t, "", true)
		if got := EndpointFromEnv(); got != "http://dynamodb:8000" {
			t.Errorf("got %q, want http://dynamodb:8000", got)
		}
	})
	t.Run("empty means standard AWS endpoint", func(t *testing.T) {
		setEndpointEnv(t, "", false)
		if got := EndpointFromEnv(); got != "" {
			t.Errorf("got %q, want empty", got)
		}
	})
	t.Run("explicit value is kept", func(t *testing.T) {
		setEndpointEnv(t, "http://localhost:8001", false)
		if got := EndpointFromEnv(); got != "http://localhost:8001" {
			t.Errorf("got %q", got)
		}
	})
}

// Documented cases of README "Vault DynamoDB Configuration", end to end from the
// DYNAMODB_ENDPOINT variable to the SDK configuration, with and without region.
func TestDocumentedEndpointCases(t *testing.T) {
	cases := []struct {
		name         string
		unset        bool
		value        string
		region       string
		wantErr      bool
		wantRegion   string
		wantDummyKey bool
	}{
		{"unset, no region: local, us-east-1, dummy creds", true, "", "", false, "us-east-1", true},
		{"unset, region set: local keeps region", true, "", "eu-west-1", false, "eu-west-1", true},
		{"empty, no region: AWS, fails closed", false, "", "", true, "", false},
		{"empty, region set: AWS, real chain", false, "", "eu-west-1", false, "eu-west-1", false},
		{"localhost, no region: local", false, "http://localhost:8001", "", false, "us-east-1", true},
		{"private host, no region: AWS rules, fails closed", false, "https://vpce-1.dynamodb.eu-west-1.vpce.amazonaws.com", "", true, "", false},
		{"private host, region set: AWS rules, real chain", false, "https://vpce-1.dynamodb.eu-west-1.vpce.amazonaws.com", "eu-west-1", false, "eu-west-1", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cleanAWSEnv(t)
			t.Setenv("AWS_ACCESS_KEY_ID", "AKIAREALCHAIN")
			t.Setenv("AWS_SECRET_ACCESS_KEY", "secret")
			if tc.region != "" {
				t.Setenv("AWS_REGION", tc.region)
			}
			setEndpointEnv(t, tc.value, tc.unset)

			cfg, err := loadAWSConfig(context.Background(), EndpointFromEnv())
			if tc.wantErr {
				if err == nil {
					t.Fatal("expected error (missing region must fail closed)")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if cfg.Region != tc.wantRegion {
				t.Errorf("region = %q, want %q", cfg.Region, tc.wantRegion)
			}
			creds, err := cfg.Credentials.Retrieve(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			if tc.wantDummyKey != (creds.AccessKeyID == "dummy") {
				t.Errorf("access key = %q, wantDummy = %v", creds.AccessKeyID, tc.wantDummyKey)
			}
			if !tc.wantDummyKey && creds.AccessKeyID != "AKIAREALCHAIN" {
				t.Errorf("want the real chain credentials, got %q", creds.AccessKeyID)
			}
		})
	}
}

func TestComposeEndpointMatchesCodeDefault(t *testing.T) {
	data, err := os.ReadFile(filepath.Join("..", "..", "..", "..", "docker-compose.yml"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), "DYNAMODB_ENDPOINT="+defaultLocalEndpoint+"\n") {
		t.Errorf("docker-compose.yml must set DYNAMODB_ENDPOINT=%s explicitly", defaultLocalEndpoint)
	}
}

func TestIsLocalEndpoint(t *testing.T) {
	local := []string{"http://dynamodb:8000", "http://localhost:8000", "http://LOCALHOST", "http://127.0.0.1:8000", "http://[::1]:8000"}
	for _, ep := range local {
		if !isLocalEndpoint(ep) {
			t.Errorf("%s should be local", ep)
		}
	}
	remote := []string{
		"https://dynamodb.eu-west-1.amazonaws.com", "https://vpce-1.dynamodb.eu-west-1.vpce.amazonaws.com",
		"http://192.168.1.20:8000", "http://ddb.internal.example.com:8000", "http://dynamodb.evil.example.com", "::bad::",
	}
	for _, ep := range remote {
		if isLocalEndpoint(ep) {
			t.Errorf("%s must not be local", ep)
		}
	}
}

// recordingHTTP is a stub DynamoDB transport that records the signing credential.
type recordingHTTP struct {
	mu   sync.Mutex
	auth []string
}

func (r *recordingHTTP) Do(req *http.Request) (*http.Response, error) {
	r.mu.Lock()
	r.auth = append(r.auth, req.Header.Get("Authorization"))
	r.mu.Unlock()
	body := `{"Table":{"TableName":"t","TableStatus":"ACTIVE"}}`
	return &http.Response{
		StatusCode: 200,
		Header:     http.Header{"Content-Type": []string{"application/x-amz-json-1.0"}},
		Body:       io.NopCloser(strings.NewReader(body)),
		Request:    req,
	}, nil
}

// A task-role provider that answers successfully but slowly (4s) must be honoured
// for a private AWS endpoint: configuration makes no credential request, and the
// startup DescribeTable and every later call are signed with the role credentials.
func TestAWSEndpointSlowTaskRoleSignsWithRealCredentials(t *testing.T) {
	cleanAWSEnv(t)
	var credRequests int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&credRequests, 1)
		time.Sleep(4 * time.Second)
		json.NewEncoder(w).Encode(map[string]string{
			"AccessKeyId":     "ASIATASKROLE",
			"SecretAccessKey": "secret",
			"Token":           "token",
			"Expiration":      time.Now().Add(time.Hour).UTC().Format(time.RFC3339),
		})
	}))
	defer srv.Close()
	t.Setenv("AWS_CONTAINER_CREDENTIALS_FULL_URI", srv.URL)
	t.Setenv("AWS_REGION", "eu-west-1")

	stub := &recordingHTTP{}
	client, err := initClient(context.Background(), "https://vpce-1.dynamodb.eu-west-1.vpce.amazonaws.com",
		func(o *dynamodb.Options) { o.HTTPClient = stub })
	if err != nil {
		t.Fatal(err)
	}
	if n := atomic.LoadInt32(&credRequests); n != 0 {
		t.Fatalf("configuration must not look up credentials, got %d requests", n)
	}

	v := &DynamoVault{client: client, keysTable: "k", itemsTable: "i"}
	if err := v.ensureTableExists(context.Background(), "k"); err != nil {
		t.Fatal(err)
	}
	if err := v.ensureTableExists(context.Background(), "i"); err != nil {
		t.Fatal(err)
	}

	if len(stub.auth) != 2 {
		t.Fatalf("want 2 signed requests, got %d", len(stub.auth))
	}
	for i, a := range stub.auth {
		if !strings.Contains(a, "Credential=ASIATASKROLE/") {
			t.Errorf("request %d not signed with task role credentials: %q", i, a)
		}
		if strings.Contains(a, "dummy") {
			t.Errorf("request %d signed with dummy credentials: %q", i, a)
		}
	}
	if n := atomic.LoadInt32(&credRequests); n != 1 {
		t.Errorf("credentials should be fetched once and cached, got %d requests", n)
	}
}

// A failing provider on a private endpoint is never replaced by dummy credentials.
func TestAWSEndpointFailingProviderNeverFallsBackToDummy(t *testing.T) {
	cleanAWSEnv(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "denied", http.StatusForbidden)
	}))
	defer srv.Close()
	t.Setenv("AWS_CONTAINER_CREDENTIALS_FULL_URI", srv.URL)
	t.Setenv("AWS_REGION", "eu-west-1")

	stub := &recordingHTTP{}
	client, err := initClient(context.Background(), "http://ddb.internal.example.com:8000",
		func(o *dynamodb.Options) { o.HTTPClient = stub })
	if err != nil {
		t.Fatal(err)
	}
	table := "t"
	_, err = client.DescribeTable(context.Background(), &dynamodb.DescribeTableInput{TableName: &table})
	if err == nil {
		t.Fatal("expected a credentials error")
	}
	if len(stub.auth) != 0 {
		t.Errorf("no request may be sent with replaced credentials, got %v", stub.auth)
	}
}
