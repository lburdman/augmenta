package vault

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/lburdman/augmenta/services/ingestion-go/internal/types"
)

const (
	testKeysTable  = "vault-keys"
	testItemsTable = "vault-items"
	testTenant     = "tenant-a"
	testRequest    = "req-1"
)

// fakeDynamo is a tiny in-memory DynamoDB transport speaking the JSON 1.0
// protocol, for BatchWriteItem (puts only) and GetItem. Attribute values are
// kept as the raw JSON the SDK sent ({"S":..}, {"B":base64}, {"N":..}).
type fakeDynamo struct {
	mu         sync.Mutex
	tables     map[string]map[string]map[string]json.RawMessage // table -> pk\x00sk -> attrs
	batchSizes []int                                            // write requests per BatchWriteItem call
	calls      []string                                         // X-Amz-Target of every request
	bodies     [][]byte                                         // every request body
}

func newFakeDynamo() *fakeDynamo {
	return &fakeDynamo{tables: map[string]map[string]map[string]json.RawMessage{}}
}

func (f *fakeDynamo) Do(req *http.Request) (*http.Response, error) {
	body, err := io.ReadAll(req.Body)
	if err != nil {
		return nil, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	target := req.Header.Get("X-Amz-Target")
	f.calls = append(f.calls, target)
	f.bodies = append(f.bodies, body)

	switch target {
	case "DynamoDB_20120810.BatchWriteItem":
		var in struct {
			RequestItems map[string][]struct {
				PutRequest *struct {
					Item map[string]json.RawMessage
				}
			}
		}
		if err := json.Unmarshal(body, &in); err != nil {
			return f.reply(req, 400, `{"__type":"SerializationException","message":"bad body"}`), nil
		}
		total := 0
		for table, reqs := range in.RequestItems {
			for _, r := range reqs {
				if r.PutRequest == nil {
					return f.reply(req, 400, `{"__type":"ValidationException","message":"only puts supported"}`), nil
				}
				total++
				if f.tables[table] == nil {
					f.tables[table] = map[string]map[string]json.RawMessage{}
				}
				f.tables[table][keyOf(r.PutRequest.Item)] = r.PutRequest.Item
			}
		}
		f.batchSizes = append(f.batchSizes, total)
		return f.reply(req, 200, `{"UnprocessedItems":{}}`), nil

	case "DynamoDB_20120810.GetItem":
		var in struct {
			TableName string
			Key       map[string]json.RawMessage
		}
		if err := json.Unmarshal(body, &in); err != nil {
			return f.reply(req, 400, `{"__type":"SerializationException","message":"bad body"}`), nil
		}
		item, ok := f.tables[in.TableName][keyOf(in.Key)]
		if !ok {
			return f.reply(req, 200, `{}`), nil
		}
		out, _ := json.Marshal(map[string]any{"Item": item})
		return f.reply(req, 200, string(out)), nil
	}
	return f.reply(req, 400, `{"__type":"UnknownOperationException","message":"`+target+`"}`), nil
}

func (f *fakeDynamo) reply(req *http.Request, status int, body string) *http.Response {
	return &http.Response{
		StatusCode: status,
		Header:     http.Header{"Content-Type": []string{"application/x-amz-json-1.0"}},
		Body:       io.NopCloser(strings.NewReader(body)),
		Request:    req,
	}
}

// keyOf builds the storage key from the pk and sk string attributes.
func keyOf(attrs map[string]json.RawMessage) string {
	return attrString(attrs["pk"]) + "\x00" + attrString(attrs["sk"])
}

func attrString(raw json.RawMessage) string {
	var av struct{ S string }
	_ = json.Unmarshal(raw, &av)
	return av.S
}

// item returns the stored attribute map (mutable, for tampering) or fails.
func (f *fakeDynamo) item(t *testing.T, table, pk, sk string) map[string]json.RawMessage {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	it, ok := f.tables[table][pk+"\x00"+sk]
	if !ok {
		t.Fatalf("no item %s/%s in table %s", pk, sk, table)
	}
	return it
}

func (f *fakeDynamo) count(table string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.tables[table])
}

// storedBytes is everything written to the fake: all request bodies plus the
// stored attribute JSON.
func (f *fakeDynamo) storedBytes() []byte {
	f.mu.Lock()
	defer f.mu.Unlock()
	var buf bytes.Buffer
	for _, b := range f.bodies {
		buf.Write(b)
	}
	for _, tbl := range f.tables {
		for _, it := range tbl {
			out, _ := json.Marshal(it)
			buf.Write(out)
		}
	}
	return buf.Bytes()
}

func (f *fakeDynamo) batchCallSizes() []int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]int(nil), f.batchSizes...)
}

func (f *fakeDynamo) callCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.calls)
}

func newTestVault(t *testing.T) (*DynamoVault, *fakeDynamo) {
	t.Helper()
	cleanAWSEnv(t)
	fake := newFakeDynamo()
	client, err := initClient(context.Background(), "http://localhost:8000",
		func(o *dynamodb.Options) { o.HTTPClient = fake })
	if err != nil {
		t.Fatal(err)
	}
	masterKey := make([]byte, 32)
	for i := range masterKey {
		masterKey[i] = byte(i + 1)
	}
	return &DynamoVault{
		client:     client,
		keysTable:  testKeysTable,
		itemsTable: testItemsTable,
		timeout:    5 * time.Second,
		masterKey:  masterKey,
		encMode:    "dev",
	}, fake
}

func setNow(t *testing.T, now int64) {
	t.Helper()
	t.Setenv("VAULT_NOW_OVERRIDE", strconv.FormatInt(now, 10))
}

func sampleMappings() []types.EntityMapping {
	return []types.EntityMapping{
		{Token: "PERSON_1", EntityType: "PERSON", Original: "Alice Wonderland"},
		{Token: "EMAIL_1", EntityType: "EMAIL", Original: "alice@example.com"},
		{Token: "PHONE_1", EntityType: "PHONE", Original: "+34 600 123 456"},
	}
}

func TestDynamoVaultRoundTrip(t *testing.T) {
	v, _ := newTestVault(t)
	ctx := context.Background()
	ms := sampleMappings()
	if err := v.PutMappings(ctx, testTenant, testRequest, 3600, ms); err != nil {
		t.Fatal(err)
	}
	for _, m := range ms {
		got, err := v.GetOriginal(ctx, testTenant, testRequest, m.Token)
		if err != nil {
			t.Fatalf("GetOriginal(%s): %v", m.Token, err)
		}
		if got != m.Original {
			t.Errorf("GetOriginal(%s) = %q, want %q", m.Token, got, m.Original)
		}
	}
}

func TestDynamoVaultEmptyMappingsIsNoop(t *testing.T) {
	v, fake := newTestVault(t)
	for _, ms := range [][]types.EntityMapping{nil, {}} {
		if err := v.PutMappings(context.Background(), testTenant, testRequest, 3600, ms); err != nil {
			t.Fatalf("empty PutMappings: %v", err)
		}
	}
	if n := fake.callCount(); n != 0 {
		t.Errorf("empty PutMappings made %d requests, want 0", n)
	}
}

func TestDynamoVaultStoresOnlyEncryptedData(t *testing.T) {
	v, fake := newTestVault(t)
	ms := sampleMappings()
	if err := v.PutMappings(context.Background(), testTenant, testRequest, 3600, ms); err != nil {
		t.Fatal(err)
	}

	stored := fake.storedBytes()
	for _, m := range ms {
		for _, needle := range [][]byte{
			[]byte(m.Original),
			[]byte(base64.StdEncoding.EncodeToString([]byte(m.Original))),
			[]byte(base64.RawStdEncoding.EncodeToString([]byte(m.Original))),
		} {
			if bytes.Contains(stored, needle) {
				t.Errorf("plaintext %q found in data written to DynamoDB", m.Original)
			}
		}
	}

	pk := fmt.Sprintf("TENANT#%s#REQ#%s", testTenant, testRequest)

	if n := fake.count(testKeysTable); n != 1 {
		t.Errorf("keys table has %d items, want 1", n)
	}
	dek := fake.item(t, testKeysTable, pk, "KEY#DEK")
	if got := attrString(dek["pk"]); got != pk {
		t.Errorf("dek pk = %q, want %q", got, pk)
	}
	if got := attrString(dek["wrap_alg"]); got != "DEV_AESGCM" {
		t.Errorf("wrap_alg = %q", got)
	}
	if _, ok := dek["wrapped_dek_b64"]; !ok {
		t.Error("dek item has no wrapped_dek_b64")
	}

	if n := fake.count(testItemsTable); n != len(ms) {
		t.Errorf("items table has %d items, want %d", n, len(ms))
	}
	for _, m := range ms {
		it := fake.item(t, testItemsTable, pk, "TOKEN#"+m.Token)
		if got := attrString(it["entityType"]); got != m.EntityType {
			t.Errorf("%s entityType = %q, want %q", m.Token, got, m.EntityType)
		}
		for _, attr := range []string{"ciphertext_b64", "nonce_b64"} {
			var av struct{ B string }
			if err := json.Unmarshal(it[attr], &av); err != nil || av.B == "" {
				t.Errorf("%s: attribute %s is not a non-empty B value: %s", m.Token, attr, it[attr])
			}
		}
	}
	// The DEK never lands in the items table, tokens never in the keys table.
	fake.mu.Lock()
	defer fake.mu.Unlock()
	for key := range fake.tables[testItemsTable] {
		if strings.HasSuffix(key, "KEY#DEK") {
			t.Error("DEK item written to the items table")
		}
	}
	for key := range fake.tables[testKeysTable] {
		if strings.Contains(key, "TOKEN#") {
			t.Error("token item written to the keys table")
		}
	}
}

func TestDynamoVaultTTLBoundary(t *testing.T) {
	const (
		writeAt = int64(1_700_000_000)
		ttl     = 60
	)
	v, _ := newTestVault(t)
	ctx := context.Background()

	setNow(t, writeAt)
	if err := v.PutMappings(ctx, testTenant, testRequest, ttl, sampleMappings()[:1]); err != nil {
		t.Fatal(err)
	}

	setNow(t, writeAt+ttl)
	got, err := v.GetOriginal(ctx, testTenant, testRequest, "PERSON_1")
	if err != nil {
		t.Fatalf("at T+N the token must still be valid: %v", err)
	}
	if got != "Alice Wonderland" {
		t.Errorf("got %q", got)
	}

	setNow(t, writeAt+ttl+1)
	if _, err := v.GetOriginal(ctx, testTenant, testRequest, "PERSON_1"); err == nil || !strings.Contains(err.Error(), "token expired") {
		t.Errorf("at T+N+1 want 'token expired', got %v", err)
	}
}

func TestDynamoVaultTTLStoredExpiry(t *testing.T) {
	v, fake := newTestVault(t)
	setNow(t, 1_000)
	if err := v.PutMappings(context.Background(), testTenant, testRequest, 30, sampleMappings()[:1]); err != nil {
		t.Fatal(err)
	}
	pk := fmt.Sprintf("TENANT#%s#REQ#%s", testTenant, testRequest)
	for _, it := range []map[string]json.RawMessage{
		fake.item(t, testKeysTable, pk, "KEY#DEK"),
		fake.item(t, testItemsTable, pk, "TOKEN#PERSON_1"),
	} {
		var created, expires struct{ N string }
		_ = json.Unmarshal(it["createdAt"], &created)
		_ = json.Unmarshal(it["expiresAt"], &expires)
		if created.N != "1000" || expires.N != "1030" {
			t.Errorf("createdAt/expiresAt = %s/%s, want 1000/1030", created.N, expires.N)
		}
	}
}

func TestDynamoVaultIsolation(t *testing.T) {
	v, _ := newTestVault(t)
	ctx := context.Background()
	if err := v.PutMappings(ctx, testTenant, testRequest, 3600, sampleMappings()); err != nil {
		t.Fatal(err)
	}

	cases := []struct{ name, tenant, request string }{
		{"other tenant", "tenant-b", testRequest},
		{"other request", testTenant, "req-2"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := v.GetOriginal(ctx, tc.tenant, tc.request, "PERSON_1")
			if err == nil {
				t.Fatalf("expected an error, got %q", got)
			}
			if !strings.Contains(err.Error(), "vault dek missing") {
				t.Errorf("want 'vault dek missing', got %v", err)
			}
			if got != "" {
				t.Errorf("no plaintext may be returned on error, got %q", got)
			}
		})
	}
}

func TestDynamoVaultTamperedItemsFailDecryption(t *testing.T) {
	pk := fmt.Sprintf("TENANT#%s#REQ#%s", testTenant, testRequest)

	cases := []struct {
		name   string
		tamper func(t *testing.T, fake *fakeDynamo)
		token  string
	}{
		{
			name: "ciphertext and nonce swapped between tokens",
			tamper: func(t *testing.T, fake *fakeDynamo) {
				a := fake.item(t, testItemsTable, pk, "TOKEN#PERSON_1")
				b := fake.item(t, testItemsTable, pk, "TOKEN#EMAIL_1")
				fake.mu.Lock()
				defer fake.mu.Unlock()
				for _, attr := range []string{"ciphertext_b64", "nonce_b64"} {
					a[attr], b[attr] = b[attr], a[attr]
				}
			},
			token: "PERSON_1",
		},
		{
			name: "entityType changed",
			tamper: func(t *testing.T, fake *fakeDynamo) {
				a := fake.item(t, testItemsTable, pk, "TOKEN#PERSON_1")
				fake.mu.Lock()
				defer fake.mu.Unlock()
				a["entityType"] = json.RawMessage(`{"S":"EMAIL"}`)
			},
			token: "PERSON_1",
		},
		{
			name: "ciphertext bit flipped",
			tamper: func(t *testing.T, fake *fakeDynamo) {
				a := fake.item(t, testItemsTable, pk, "TOKEN#PERSON_1")
				fake.mu.Lock()
				defer fake.mu.Unlock()
				var av struct{ B string }
				if err := json.Unmarshal(a["ciphertext_b64"], &av); err != nil {
					t.Fatal(err)
				}
				raw, err := base64.StdEncoding.DecodeString(av.B)
				if err != nil {
					t.Fatal(err)
				}
				raw[0] ^= 0x01
				a["ciphertext_b64"] = json.RawMessage(`{"B":"` + base64.StdEncoding.EncodeToString(raw) + `"}`)
			},
			token: "PERSON_1",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			v, fake := newTestVault(t)
			ctx := context.Background()
			if err := v.PutMappings(ctx, testTenant, testRequest, 3600, sampleMappings()); err != nil {
				t.Fatal(err)
			}
			tc.tamper(t, fake)
			got, err := v.GetOriginal(ctx, testTenant, testRequest, tc.token)
			if err == nil || !strings.Contains(err.Error(), "decrypt item failed") {
				t.Fatalf("want 'decrypt item failed', got %q, %v", got, err)
			}
			if got != "" {
				t.Errorf("no plaintext may be returned on error, got %q", got)
			}
		})
	}
}

func TestDynamoVaultItemMovedToOtherRequestFails(t *testing.T) {
	// An item copied under another request's pk must not decrypt even if that
	// request has its own DEK (different DEK and AAD).
	v, fake := newTestVault(t)
	ctx := context.Background()
	if err := v.PutMappings(ctx, testTenant, "req-A", 3600, sampleMappings()[:1]); err != nil {
		t.Fatal(err)
	}
	if err := v.PutMappings(ctx, testTenant, "req-B", 3600, sampleMappings()[1:2]); err != nil {
		t.Fatal(err)
	}
	src := fake.item(t, testItemsTable, "TENANT#"+testTenant+"#REQ#req-A", "TOKEN#PERSON_1")
	dstPK := "TENANT#" + testTenant + "#REQ#req-B"
	moved := map[string]json.RawMessage{}
	for k, val := range src {
		moved[k] = val
	}
	moved["pk"] = json.RawMessage(`{"S":"` + dstPK + `"}`)
	fake.mu.Lock()
	fake.tables[testItemsTable][keyOf(moved)] = moved
	fake.mu.Unlock()

	if _, err := v.GetOriginal(ctx, testTenant, "req-B", "PERSON_1"); err == nil || !strings.Contains(err.Error(), "decrypt item failed") {
		t.Fatalf("want 'decrypt item failed', got %v", err)
	}
}

func TestDynamoVaultUnknownTokenAndMissingRequest(t *testing.T) {
	v, _ := newTestVault(t)
	ctx := context.Background()

	if _, err := v.GetOriginal(ctx, testTenant, testRequest, "PERSON_1"); err == nil || !strings.Contains(err.Error(), "vault dek missing") {
		t.Errorf("missing request: want 'vault dek missing', got %v", err)
	}

	if err := v.PutMappings(ctx, testTenant, testRequest, 3600, sampleMappings()); err != nil {
		t.Fatal(err)
	}
	if _, err := v.GetOriginal(ctx, testTenant, testRequest, "NOPE_9"); err == nil || !strings.Contains(err.Error(), "token not found") {
		t.Errorf("unknown token: want 'token not found', got %v", err)
	}
}

func TestDynamoVaultBatchesWritesBy25(t *testing.T) {
	v, fake := newTestVault(t)
	ctx := context.Background()

	var ms []types.EntityMapping
	for i := 0; i < 30; i++ {
		ms = append(ms, types.EntityMapping{
			Token:      fmt.Sprintf("PERSON_%d", i),
			EntityType: "PERSON",
			Original:   fmt.Sprintf("Person Number %d", i),
		})
	}
	if err := v.PutMappings(ctx, testTenant, testRequest, 3600, ms); err != nil {
		t.Fatal(err)
	}

	// 1 DEK + 30 tokens = 31 write requests -> 25 + 6.
	sizes := fake.batchCallSizes()
	if len(sizes) != 2 || sizes[0] != 25 || sizes[1] != 6 {
		t.Fatalf("BatchWriteItem sizes = %v, want [25 6]", sizes)
	}
	if n := fake.callCount(); n != 2 {
		t.Errorf("made %d requests, want 2", n)
	}
	for _, m := range ms {
		got, err := v.GetOriginal(ctx, testTenant, testRequest, m.Token)
		if err != nil {
			t.Fatalf("GetOriginal(%s): %v", m.Token, err)
		}
		if got != m.Original {
			t.Errorf("GetOriginal(%s) = %q, want %q", m.Token, got, m.Original)
		}
	}
}

func TestDynamoVaultUnsupportedEncryptionMode(t *testing.T) {
	v, fake := newTestVault(t)
	ctx := context.Background()

	// Put with an unsupported mode fails before anything is written.
	bad := *v
	bad.encMode = "kms"
	if err := bad.PutMappings(ctx, testTenant, testRequest, 3600, sampleMappings()); err == nil || !strings.Contains(err.Error(), "unsupported encryption mode") {
		t.Errorf("Put: want 'unsupported encryption mode', got %v", err)
	}
	if n := fake.callCount(); n != 0 {
		t.Errorf("unsupported mode must not write anything, got %d requests", n)
	}

	// Get with an unsupported mode fails even when the data exists.
	if err := v.PutMappings(ctx, testTenant, testRequest, 3600, sampleMappings()); err != nil {
		t.Fatal(err)
	}
	got, err := bad.GetOriginal(ctx, testTenant, testRequest, "PERSON_1")
	if err == nil || !strings.Contains(err.Error(), "unsupported encryption mode") {
		t.Errorf("Get: want 'unsupported encryption mode', got %q, %v", got, err)
	}
}
