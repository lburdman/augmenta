# Augmenta Demo UI

A small React + Vite app ("Augmenta PII Vault Demo") that visualizes the Augmenta pipeline end to end:
**anonymize -> LLM gateway (mock) -> rehydrate**, together with the audit trail and the gateway `/last` proof.

## What the page shows

1. **Input Data** – a textarea (pre-filled with sample PII) and a *Run Pipeline* button. Clicking it POSTs `{ "text": ... }` to the ingestion webhook.
2. **Anonymization Phase** – the `anonymized_text` returned by the ingestion service (what is sent to the LLM gateway).
3. **LLM Gateway Response** – the `llm_output` returned by the (mock) gateway, with tokens preserved.
4. **Rehydration Phase** – the `rehydrated_output`, with the original values re-injected (shows `Skipped or Failed` if absent).

Below the steps, two panels are filled in about 500 ms after a successful run:

- **Audit Trail** – events for the request, fetched from `/admin/audit?requestId=<id>` (step, outcome, reason code, latency).
- **Gateway Proof** – the `requestId` and `prompt_hash` returned by the gateway's `/last` endpoint, showing what the gateway actually received.

## Run with the stack (Docker Compose)

From the repository root:

```bash
export VAULT_MASTER_KEY_B64=$(./scripts/gen_dev_master_key.sh)
docker compose up
```

(`make run` starts the same stack; see the root `README.md`.) Then open <http://localhost:3000>.

The `Dockerfile` (`node:20-alpine`) starts the dev server with `npm run dev -- --host 0.0.0.0 --port 3000`. In `docker-compose.yml` the `demo-ui` service:

- maps `3000:3000`;
- bind-mounts `./services/demo-ui-react` at `/app` (source edits are picked up by the Vite dev server) and keeps `/app/node_modules` as an anonymous volume so the container's installed dependencies are not shadowed by the host directory;
- `depends_on`: `ingestion-go` and `llm-gateway-go`.

## Run standalone

```bash
cd services/demo-ui-react
npm ci
npm run dev
```

Other scripts from `package.json`:

- `npm run build` – production build with `vite build`.
- `npm run lint` – `eslint .`.
- `npm run preview` – serves the production build (`vite preview`).

Standalone, Vite serves on its default port (not 3000, unless you pass `-- --port 3000`). The backends (`ingestion-go` on 8080 and `llm-gateway-go` on 7001, plus their own dependencies) must be running, otherwise *Run Pipeline* fails with a "Pipeline failed" alert.

## Configuration

`src/App.jsx` reads these Vite env vars, falling back to the defaults shown:

| Variable | Default in `App.jsx` | Value set by compose |
| --- | --- | --- |
| `VITE_INGESTION_URL` | `http://localhost:8080/ingest/webhook/demo` | same |
| `VITE_AUDIT_URL` | `http://localhost:8080/admin/audit` | same |
| `VITE_GATEWAY_URL` | `http://localhost:7001/last` | same |

Notes:

- The **browser** calls these URLs directly, so they must be reachable from the host machine (e.g. `localhost:<published port>`), not compose-internal service names such as `ingestion-go`.
- Every ingestion request sends the header `X-Tenant-ID: tenantA` (hard-coded in `App.jsx`).
- `/admin/audit` is a dev-only endpoint, exposed by `ingestion-go` only when `AUDIT_ADMIN_ENABLED=true` (set in `docker-compose.yml`). If it is disabled, the Audit Trail panel stays empty.

## Relation to the stack

| Service | Port | Used for |
| --- | --- | --- |
| `demo-ui` | 3000 | This UI |
| `ingestion-go` | 8080 | `POST /ingest/webhook/demo` (pipeline) and `GET /admin/audit` (audit trail) |
| `llm-gateway-go` | 7001 | `GET /last` (gateway proof) |

The UI only talks to these two backends. `ingestion-go` in turn calls `privacy-service` (anonymization), `llm-gateway-go` and the DynamoDB-backed vault; those calls happen server-side and are not made by the UI.
