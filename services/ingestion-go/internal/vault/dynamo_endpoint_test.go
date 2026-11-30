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

// composeServiceEnv returns the environment variables that a docker-compose file
// gives to one service, read from the list form ("- KEY=VALUE") of its
// "environment:" key. It is a small line-based parser scoped to that service's
// block (no YAML dependency). found is false when the variable is absent.
//
// A list item is a YAML scalar: quotes are only YAML quoting when they wrap the
// whole item ("KEY=value"); quotes after "=" in a plain scalar are literal
// characters of the value and are preserved.
func composeServiceEnv(compose, service, key string) (value string, found bool) {
	indentOf := func(l string) int { return len(l) - len(strings.TrimLeft(l, " ")) }
	inServices, inService, inEnv := false, false, false
	serviceIndent, envIndent := 0, 0
	for _, line := range strings.Split(compose, "\n") {
		line = strings.TrimRight(line, " \t\r")
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		ind := indentOf(line)
		switch {
		case ind == 0:
			inServices = trimmed == "services:"
			inService, inEnv = false, false
		case !inServices:
		case inService && ind <= serviceIndent:
			inService, inEnv = false, false
			fallthrough
		default:
			if !inService && trimmed == service+":" {
				inService, serviceIndent, inEnv = true, ind, false
				continue
			}
			if !inService {
				continue
			}
			if inEnv && ind <= envIndent {
				inEnv = false
			}
			if !inEnv {
				if trimmed == "environment:" {
					inEnv, envIndent = true, ind
				}
				continue
			}
			item, ok := strings.CutPrefix(trimmed, "- ")
			if !ok {
				continue
			}
			item = strings.TrimSpace(item)
			if n := len(item); n >= 2 && (item[0] == '"' || item[0] == '\'') && item[n-1] == item[0] {
				item = item[1 : n-1] // quoting of the whole scalar only
			}
			k, v, ok := strings.Cut(item, "=")
			if ok && k == key {
				value, found = v, true
			}
		}
	}
	return value, found
}

func TestComposeServiceEnvParser(t *testing.T) {
	const compose = `services:
  other:
    environment:
      - DYNAMODB_ENDPOINT=http://dynamodb:8000
  ingestion-go:
    environment:
      - PORT=8080
      - DYNAMODB_ENDPOINT="http://dynamodb:8000"
      - "WHOLE=value"
      - EMPTY=
    volumes:
      - ./x:/x
  third:
    environment:
      - ONLY_THIRD=1
`
	cases := []struct {
		service, key, want string
		found              bool
	}{
		{"ingestion-go", "PORT", "8080", true},
		{"ingestion-go", "DYNAMODB_ENDPOINT", `"http://dynamodb:8000"`, true}, // literal quotes kept
		{"ingestion-go", "WHOLE", "value", true},                             // whole-scalar quoting removed
		{"ingestion-go", "EMPTY", "", true},
		{"ingestion-go", "ONLY_THIRD", "", false},
		{"other", "DYNAMODB_ENDPOINT", "http://dynamodb:8000", true},
		{"third", "DYNAMODB_ENDPOINT", "", false},
		{"missing", "PORT", "", false},
	}
	for _, tc := range cases {
		got, found := composeServiceEnv(compose, tc.service, tc.key)
		if got != tc.want || found != tc.found {
			t.Errorf("%s/%s = (%q, %v), want (%q, %v)", tc.service, tc.key, got, found, tc.want, tc.found)
		}
	}
}

// The ingestion service itself, not any other service, must receive the local
// DynamoDB endpoint explicitly, matching the code default.
func TestComposeEndpointMatchesCodeDefault(t *testing.T) {
	data, err := os.ReadFile(filepath.Join("..", "..", "..", "..", "docker-compose.yml"))
	if err != nil {
		t.Fatal(err)
	}
	got, found := composeServiceEnv(string(data), "ingestion-go", "DYNAMODB_ENDPOINT")
	if !found {
		t.Fatal("docker-compose.yml: ingestion-go must set DYNAMODB_ENDPOINT explicitly")
	}
	if got != defaultLocalEndpoint {
		t.Errorf("docker-compose.yml: ingestion-go DYNAMODB_ENDPOINT = %q, want %q", got, defaultLocalEndpoint)
	}
	if !isLocalEndpoint(got) {
		t.Errorf("compose endpoint %q must be classified as local", got)
	}
}

func TestIsLocalEndpoint(t *testing.T) {
	cases := []struct {
		endpoint string
		local    bool
	}{
		{"", false},
		{"http://dynamodb:8000", true},
		{"http://localhost:8001", true},
		{"http://LOCALHOST", true},
		{"http://127.0.0.1:8000", true},
		{"http://[::1]:8000", true},
		{"https://dynamodb", false},
		{"https://dynamodb:8000", false},
		{"http://dynamodb", false},
		{"http://dynamodb:8001", false},
		{"https://localhost:8000", false},
		{"https://dynamodb.eu-west-1.amazonaws.com", false},
		{"https://vpce-1.dynamodb.eu-west-1.vpce.amazonaws.com", false},
		{"http://192.168.1.20:8000", false},
		{"http://ddb.internal.example.com:8000", false},
		{"http://dynamodb.evil.example.com", false},
		{"::bad::", false},
	}
	for _, tc := range cases {
		if got := isLocalEndpoint(tc.endpoint); got != tc.local {
			t.Errorf("isLocalEndpoint(%q) = %v, want %v", tc.endpoint, got, tc.local)
		}
	}
}

// Per endpoint, with and without a region: local endpoints get dummy credentials
// and a default region; every other one uses the real chain and requires a region.
func TestLoadAWSConfigByEndpoint(t *testing.T) {
	cases := []struct {
		name, endpoint string
		local          bool
	}{
		{"empty endpoint", "", false},
		{"compose service", "http://dynamodb:8000", true},
		{"localhost", "http://localhost:8001", true},
		{"https dynamodb host", "https://dynamodb", false},
		{"public AWS endpoint", "https://dynamodb.eu-west-1.amazonaws.com", false},
		{"private VPC endpoint", "https://vpce-0abc.dynamodb.eu-west-1.vpce.amazonaws.com", false},
	}
	for _, tc := range cases {
		t.Run(tc.name+"/no region", func(t *testing.T) {
			cleanAWSEnv(t)
			t.Setenv("AWS_ACCESS_KEY_ID", "AKIAREALCHAIN")
			t.Setenv("AWS_SECRET_ACCESS_KEY", "secret")
			cfg, err := loadAWSConfig(context.Background(), tc.endpoint)
			if !tc.local {
				if err == nil || !strings.Contains(err.Error(), "region") {
					t.Fatalf("want a clear missing-region error, got %v", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if cfg.Region != "us-east-1" {
				t.Errorf("region = %q", cfg.Region)
			}
			creds, err := cfg.Credentials.Retrieve(context.Background())
			if err != nil || creds.AccessKeyID != "dummy" {
				t.Errorf("want dummy credentials, got %q, %v", creds.AccessKeyID, err)
			}
		})
		t.Run(tc.name+"/region", func(t *testing.T) {
			cleanAWSEnv(t)
			t.Setenv("AWS_REGION", "eu-west-1")
			t.Setenv("AWS_ACCESS_KEY_ID", "AKIAREALCHAIN")
			t.Setenv("AWS_SECRET_ACCESS_KEY", "secret")
			cfg, err := loadAWSConfig(context.Background(), tc.endpoint)
			if err != nil {
				t.Fatal(err)
			}
			if cfg.Region != "eu-west-1" {
				t.Errorf("region = %q", cfg.Region)
			}
			creds, err := cfg.Credentials.Retrieve(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			if want := map[bool]string{true: "dummy", false: "AKIAREALCHAIN"}[tc.local]; creds.AccessKeyID != want {
				t.Errorf("access key = %q, want %q", creds.AccessKeyID, want)
			}
		})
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
