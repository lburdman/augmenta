# Augmenta Privacy Service Scaffold

A minimal proof-of-concept for detecting and anonymizing PII using Microsoft Presidio and FastAPI.

## Quickstart

- `make run`: Starts the services using Docker Compose.
- `make test-smoke`: Sends a sample curl request with PII and prints the anonymized output from `privacy-service`.
- `make test-integration`: Runs the End-to-End integration test via `ingestion-go`.
- `make test`: Runs `pytest` inside the `privacy-service` container for unit tests.
- `make down`: Stops the services.

## Architecture & Configuration

The application operates an ingestion webhook that immediately routes requests via a generic `privacy-service` for anonymization before forwarding them to an LLM Gateway for evaluation.

Routing configuration is defined in `/configs/flows.yaml`:
```yaml
flows:
  - tenantId: tenantA
    sourceId: demo
    ttlSeconds: 3600
    rehydrationPolicy: "on_success"
    failClosed: true
    operators:
      DEFAULT:
        type: token
```

Detected spans are replaced with a reversible token, `[[AUG:{ENTITY_TYPE}:{n}]]`.
The original is never sent onward — it goes to the vault, encrypted, and comes
back only on rehydration.

## Vault Envelope Encryption (Phase 4B)

By default, the Vault operates via AWS DynamoDB using Envelope Encryption (AES-GCM). This secures tokenized `Original` strings from leaking inside underlying Datastores.

**Storage Mechanics**:
- `augmenta_vault_keys`: Dedicated table containing `wrapped_dek`. Key material is uniquely generated per `(TenantId, RequestId)`.
- `augmenta_vault_items`: Dedicated table containing the Nonce and AES-GCM cipher payloads bounding tokens correctly with AAD validations. 

**Local Configuration**:
During standard development modes (`VAULT_ENCRYPTION_MODE=dev`), the internal DEKs are wrapped using an AES-256 Master Key provided via Environment Variable. 

To run safely locally, use the provided generation script matching Compose bindings:
```bash
# Export the 32-byte B64 generated master key to your environment instance
export VAULT_MASTER_KEY_B64=$(./scripts/gen_dev_master_key.sh)
make run
```

### Vault DynamoDB Configuration

The ingestion service (`services/ingestion-go`) reads the following environment variables at startup (`cmd/server/main.go`). The Compose file sets the values shown in the last column.

| Variable | Required | Default (in code) | Description | Value in `docker-compose.yml` |
|----------|----------|-------------------|-------------|-------------------------------|
| `VAULT_BACKEND` | Yes, to enable the vault | unset (no vault is initialized) | Must be exactly `dynamodb` to initialize the DynamoDB vault. | `dynamodb` |
| `DYNAMODB_ENDPOINT` | No | `http://dynamodb:8000` (only when the variable is **unset**) | DynamoDB endpoint URL. **Unset** = Compose DynamoDB Local. **Set but empty** (`DYNAMODB_ENDPOINT=`) = standard AWS endpoint. Any other value = that URL (see the endpoint rules in the caveats below). | `http://dynamodb:8000` (set explicitly) |
| `VAULT_MASTER_KEY_B64` | Yes (when `VAULT_BACKEND=dynamodb`) | none | Base64 (standard encoding) of exactly 32 bytes. The service exits at startup if it is missing, not valid base64, or not 32 bytes. | `${VAULT_MASTER_KEY_B64}` (from your shell) |
| `VAULT_ENCRYPTION_MODE` | No | `dev` | Only `dev` is implemented (see caveats below). | `dev` |
| `VAULT_KEYS_TABLE` | No | `augmenta_vault_keys` | Table holding the wrapped DEKs. | `augmenta_vault_keys` |
| `VAULT_ITEMS_TABLE` | No | `augmenta_vault_items` | Table holding the encrypted token mappings. | `augmenta_vault_items` |
| `VAULT_TIMEOUT_MS` | No | `0` (no timeout) | Per-call timeout in milliseconds for `PutMappings` and `GetOriginal`. A non-numeric value is silently ignored (default kept). | `2000` |
| `VAULT_TABLE` | No | `augmenta_vault` | Read by `main.go` but **not used** by the DynamoDB vault, which only uses the two tables above. | `augmenta_vault` |

Generate a development master key with `./scripts/gen_dev_master_key.sh`. Never commit a real key.

**Table schema.** Both tables use the same key schema: partition key `pk` (string), sort key `sk` (string), and `PAY_PER_REQUEST` billing. For a given `(tenantId, requestId)`, `pk` is `TENANT#<tenantId>#REQ#<requestId>`.

Keys table (`VAULT_KEYS_TABLE`), one item per request with `sk = KEY#DEK`:

| Attribute | Type | Description |
|-----------|------|-------------|
| `pk`, `sk` | String | Key schema, as above. |
| `wrapped_dek_b64` | Binary | The per-request DEK, wrapped with the master key (nonce prepended). |
| `wrap_alg` | String | Wrapping algorithm; currently always `DEV_AESGCM`. |
| `createdAt` | Number | Unix timestamp (seconds) of the write. |
| `expiresAt` | Number | Unix timestamp (seconds) after which the item is treated as expired. |

Items table (`VAULT_ITEMS_TABLE`), one item per token with `sk = TOKEN#<token>`:

| Attribute | Type | Description |
|-----------|------|-------------|
| `pk`, `sk` | String | Key schema, as above. |
| `entityType` | String | Entity type of the tokenized value (bound into the AES-GCM AAD). |
| `ciphertext_b64` | Binary | AES-GCM ciphertext of the original value, encrypted with the request's DEK. |
| `nonce_b64` | Binary | AES-GCM nonce. |
| `createdAt` | Number | Unix timestamp (seconds) of the write. |
| `expiresAt` | Number | Unix timestamp (seconds) after which the item is treated as expired. |

Despite the `_b64` suffix in the attribute names, values are stored as DynamoDB Binary attributes (the AWS SDK marshals `[]byte` that way), not as base64 strings.

**Table creation.** On startup, for each of the two tables the service calls `DescribeTable`. If that call fails for any reason, it calls `CreateTable` with the schema above and waits up to 20 seconds for the table to become active. If creation fails, the service exits. If the service should not have `CreateTable` permission, create the tables beforehand; a successful `DescribeTable` skips creation. Example against the local DynamoDB from Compose (host port 8001):

```bash
for t in augmenta_vault_keys augmenta_vault_items; do
  aws dynamodb create-table \
    --table-name "$t" \
    --attribute-definitions AttributeName=pk,AttributeType=S AttributeName=sk,AttributeType=S \
    --key-schema AttributeName=pk,KeyType=HASH AttributeName=sk,KeyType=RANGE \
    --billing-mode PAY_PER_REQUEST \
    --endpoint-url http://localhost:8001 \
    --region us-east-1
done
```

Use your own table names if you override `VAULT_KEYS_TABLE` / `VAULT_ITEMS_TABLE`. Note that the service still needs `DescribeTable`, `BatchWriteItem` and `GetItem` access (see "Production setup" below).

**TTL and `expiresAt`.** When mappings are stored, `expiresAt = now + ttlSeconds` (Unix seconds), where `ttlSeconds` is the TTL passed in by the calling request flow. The same `expiresAt` is written to the key item and to every token item. Expiry is enforced **on read, in application code**: `GetOriginal` returns a `token expired` error when the current time is greater than `expiresAt` of the key item or of the token item. The code does **not** enable DynamoDB native TTL, so expired items are never deleted automatically and remain in the tables (still encrypted) until removed by other means. Optionally, you can enable native TTL on both tables so DynamoDB purges expired items (this is not done by the service):

Local DynamoDB (Compose, host port 8001):

```bash
for t in augmenta_vault_keys augmenta_vault_items; do
  aws dynamodb update-time-to-live \
    --table-name "$t" \
    --time-to-live-specification "Enabled=true,AttributeName=expiresAt" \
    --endpoint-url http://localhost:8001 --region us-east-1
done
```

AWS (no `--endpoint-url`; set `AWS_REGION` to your target region first):

```bash
AWS_REGION=us-east-1   # set to your target region
for t in augmenta_vault_keys augmenta_vault_items; do
  aws dynamodb update-time-to-live \
    --table-name "$t" \
    --time-to-live-specification "Enabled=true,AttributeName=expiresAt" \
    --region "$AWS_REGION"
done
```

**Caveats and current limitations.**
- **Region and credentials come from the environment.** The client uses the AWS SDK default configuration (`AWS_REGION`, shared config/profile, `AWS_ACCESS_KEY_ID`/`AWS_SECRET_ACCESS_KEY`, SSO, task/instance role).
  - **Local endpoint** (only a plain `http://` URL whose host is `localhost` or a loopback IP such as `127.0.0.1`/`::1` on any port, or exactly `http://dynamodb:8000`, the Compose service the code uses when `DYNAMODB_ENDPOINT` is unset): DynamoDB Local. A missing region defaults to `us-east-1` (a configured one is honored) and dummy static credentials are always used, so it works with no AWS configuration. This is decided from the configured scheme, host and port only, never from a timeout.
  - **AWS endpoint** (`DYNAMODB_ENDPOINT` set but empty, or any other URL: every `https` URL, VPC/private endpoints, private IPs or hostnames, even a host named `dynamodb` over https or on another port): the SDK default chain is used as is and is never probed or replaced by dummy credentials, however slow or failing the lookup is. A missing region (`AWS_REGION` or profile) makes the service fail at startup; missing or failing credentials fail on the call that needs them.
- **`dev` encryption mode is for development only.** DEKs are wrapped with a static AES-256 master key supplied through an environment variable, with no rotation or KMS-backed protection. `dev` is the only mode implemented: any other `VAULT_ENCRYPTION_MODE` value is not rejected at startup, but storing and reading mappings then fails with an `unsupported encryption mode` error.
- Losing or changing `VAULT_MASTER_KEY_B64` makes previously stored DEKs, and therefore all stored mappings, undecryptable.

### Production setup

> **The DynamoDB client can talk to real AWS DynamoDB, but the only implemented encryption mode (`dev`) is not suitable for production** (see the caveats above). This section describes how to provision the AWS side so it is ready once a production encryption mode exists.

Using the vault in production requires, in addition to the steps below, a production-grade encryption mode (for example, KMS-backed wrapping of DEKs) selectable through `VAULT_ENCRYPTION_MODE`. None exists yet.

**1. Create the tables** (without `--endpoint-url`, in your target region), using the same command and schema as in "Table creation" above, adjusted for AWS:

```bash
AWS_REGION=us-east-1   # set to your target region
for t in augmenta_vault_keys augmenta_vault_items; do
  aws dynamodb create-table \
    --table-name "$t" \
    --attribute-definitions AttributeName=pk,AttributeType=S AttributeName=sk,AttributeType=S \
    --key-schema AttributeName=pk,KeyType=HASH AttributeName=sk,KeyType=RANGE \
    --billing-mode PAY_PER_REQUEST \
    --region "$AWS_REGION"
  aws dynamodb wait table-exists --table-name "$t" --region "$AWS_REGION"
done
```

Optionally enable native TTL on `expiresAt` (AWS form shown in "TTL and `expiresAt`" above), and consider point-in-time recovery and encryption at rest with a customer-managed key.

**2. Grant least-privilege IAM access.** The service calls only `DescribeTable` (startup), `BatchWriteItem` (`PutMappings`) and `GetItem` (`GetOriginal`). Note that `dynamodb:BatchWriteItem` and `dynamodb:PutItem` are separate IAM actions: a policy granting only `PutItem` does **not** allow the `BatchWriteItem` call. Do not grant `CreateTable` when the tables are pre-provisioned.

```json
{
  "Version": "2012-10-17",
  "Statement": [{
    "Effect": "Allow",
    "Action": ["dynamodb:DescribeTable", "dynamodb:BatchWriteItem", "dynamodb:GetItem"],
    "Resource": [
      "arn:aws:dynamodb:<region>:<account-id>:table/augmenta_vault_keys",
      "arn:aws:dynamodb:<region>:<account-id>:table/augmenta_vault_items"
    ]
  }]
}
```

**3. Configure the service.** Set `VAULT_BACKEND=dynamodb`, `VAULT_KEYS_TABLE` / `VAULT_ITEMS_TABLE` if you customized the table names, and a `VAULT_TIMEOUT_MS` (for example `2000`) so calls do not hang. For real AWS DynamoDB set `DYNAMODB_ENDPOINT=` (explicitly empty; when the variable is unset the service defaults to `http://dynamodb:8000`, the Compose DynamoDB Local), set `AWS_REGION` (without a region the service fails at startup), and provide credentials through the default AWS chain (task/instance role, `AWS_PROFILE`, or `AWS_ACCESS_KEY_ID`/`AWS_SECRET_ACCESS_KEY`). For a private/VPC endpoint set `DYNAMODB_ENDPOINT` to its URL; it follows the same AWS rules (region required, real credential chain, no dummy credentials). Only `localhost`, loopback IPs and the host `dynamodb` are treated as DynamoDB Local. Note that `docker-compose.yml` sets `DYNAMODB_ENDPOINT=http://dynamodb:8000` explicitly, so for AWS you must override it with an empty value there too.

**Encryption mode: what exists today.**

| Mode | Selected by | Status |
|------|-------------|--------|
| `dev` | `VAULT_ENCRYPTION_MODE=dev` (or unset, which defaults to `dev`) | Implemented. DEKs are wrapped with the static AES-256 key in `VAULT_MASTER_KEY_B64` (`wrap_alg` = `DEV_AESGCM`). Development only. |
| Production / KMS | `VAULT_ENCRYPTION_MODE=<something else>` | **Not implemented.** The service does not fail at startup, but every store or read of mappings fails with `unsupported encryption mode`. |

`VAULT_MASTER_KEY_B64` is the **static development key**, not a production key-management setup, and the service still requires it at startup whatever the mode. There is no KMS integration, key rotation or key ID in the code. Until a production mode exists, a deployment against real data is not supported; do not treat generating or storing this key in a secrets manager as making the vault production-ready. If you use `dev` mode in a controlled non-production environment, keep the key out of the repository and back it up: losing or changing it makes all stored mappings unrecoverable.

### Try the Augmenta Tokenization Demo UI
1. Navigate to Web Gateway: [http://localhost:3000](http://localhost:3000)
2. Submit a phrase with dummy PII like: `My email is test@company.com and my phone is +1-800-555-0199` to watch the pipeline tokenize, invoke the gateway echo, and successfully rehydrate downstream!

## API Endpoints

### 1. Ingestion Service (Go)
**`POST http://localhost:8080/ingest/webhook/{sourceId}`**

- **Headers:** `X-Tenant-ID: <tenantId>`
- **Request Body:**
```json
{
  "text": "Contact me at john.doe@example.com"
}
```
- **Response:**
```json
{
  "requestId": "uuid",
  "tenantId": "tenantA",
  "sourceId": "demo",
  "anonymized_text": "Contact me at [[AUG:EMAIL_ADDRESS:1]]",
  "llm_output": "ECHO: Contact me at [[AUG:EMAIL_ADDRESS:1]]",
  "rehydrated_output": "ECHO: Contact me at john.doe@example.com",
  "rehydration": "performed",
  "ttlSeconds": 3600,
  "provider": "echo"
}
```

### 2. LLM Gateway Service (Go)
**`GET http://localhost:7001/last`**
- Intercepts and holds the forwarded anonymized requests securely. This endpoint is strictly for verifying that PII wasn't forwarded during tests.

### 3. Downstream Mock Service (Python)
**`GET http://localhost:9000/last`**
- Maintained as an alternative sink.
- **Swagger UI:** `http://localhost:9000/docs`

### 4. Admin Audit Access (Go plugin)
**`GET http://localhost:8080/admin/audit`** *(Optional)*
- Exposes an in-memory ring-buffer containing the 200 most recent structured JSON events covering Pipeline steps (`anonymize`, `vault_put`, `llm_call`, `rehydrate`).
- Contains `metrics` blocks but **No** PII, source text, or result outputs.
- Can be activated safely in pre-prod by injecting `AUDIT_ADMIN_ENABLED=true`.

### 5. Privacy Provider Service (Python)
**`POST http://localhost:8000/anonymize`**
- **Swagger UI:** `http://localhost:8000/docs`

**Request Schema:**
```json
{
  "requestId": "any-string",
  "tenantId": "any-string",
  "text": "string to anonymize",
  "operators": {
     "DEFAULT": { "type": "token" }
  }
}
```

**Response Schema:**
```json
{
  "anonymized_text": "...",
  "analyzer_results": [
    { "entity_type": "EMAIL_ADDRESS", "start": 0, "end": 5, "score": 0.85 }
  ],
  "stats": {
    "entities_total": 1,
    "entities_by_type": { "EMAIL_ADDRESS": 1 }
  }
}
```
