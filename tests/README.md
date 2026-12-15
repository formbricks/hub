# Integration Tests

This directory contains integration tests for the Formbricks Hub API.

## Prerequisites

Before running the tests, ensure:

1. **PostgreSQL is running** (e.g. `make docker-up`). `make docker-up` starts dependency containers: PostgreSQL, the one-shot `hub-migrate` container, and River UI; it does not start the Hub API or worker. The tests use the connection string from `.env` (`DATABASE_URL`) when set; if empty, the default `postgres://postgres:postgres@localhost:5432/test_db?sslmode=disable` is used. If you set `POSTGRES_PORT` in `.env`, keep `DATABASE_URL` in sync.
2. **Database schema and River queue migrations** have been initialized. The default `make docker-up` path runs them through the packaged `hub-migrate` container, using this checkout's `migrations/` directory. If you are editing local migration files after the stack is already running, run `make init-db` and `make river-migrate` against your test database.
3. **API_KEY** is set automatically by the tests; you do not need to set it.

## Running Tests

Run all integration tests:

```bash
go test ./tests/... -v
```

Run a specific test:

```bash
go test ./tests -run TestHealthEndpoint -v
```

Run tests with coverage:

```bash
go test ./tests/... -v -cover
```

## Embedding recovery and load harness

Run the harness against a fresh pgvector database named `embedding_harness` on a literal loopback
address. Apply the Hub and River migrations first. Use a new disposable database for every run.
Pass the harness URL directly to both migration commands so they target that database even when
`.env` defines `DATABASE_URL`.

```bash
export HUB_EMBEDDING_HARNESS_DATABASE_URL='postgres://postgres:postgres@127.0.0.1:5432/embedding_harness?sslmode=disable'
goose -dir migrations postgres "$HUB_EMBEDDING_HARNESS_DATABASE_URL" up
river migrate-up --database-url "$HUB_EMBEDDING_HARNESS_DATABASE_URL"
HUB_EMBEDDING_HARNESS_REPORT=/tmp/hub-embedding-harness.json make test-embedding-harness
```

The harness starts the built API and worker with temporary configuration and a local synthetic
provider. After checking provider readiness recovery, it creates 256 versioned synthetic records
across two opted-in tenants with concurrent semantic search and checks that search and taxonomy
vectors converge. It then checks batch 429 handling across a graceful worker restart and
reconciliation of missing and stale vectors. It fails if an acknowledged record lacks a current
vector at the end of the drain, a failed batch retries early, or a later sweep calls the provider
for a repaired fixture. The PostgreSQL 18 integration job runs the same harness and uploads the
JSON report.

The report includes API request counts, latency percentiles, ingest rate, sampled queue depth and
age, provider calls, drain, and repair time. These measurements describe the synthetic workload
and local provider profile. Production capacity and provider sizing require real-provider runs.

## Test Structure

- `integration_test.go` - Main integration tests for all API endpoints
- `helpers.go` - Helper functions for test setup and cleanup

## Test Coverage

The integration tests cover:

- ✅ Health endpoint (public)
- ✅ Create feedback records (with/without auth)
- ✅ List feedback records (with tenant and other filters)
- ✅ Get feedback record by ID
- ✅ Update feedback record
- ✅ Delete feedback record
- ✅ Delete feedback records by user
- ✅ Delete tenant data (feedback records, embeddings, webhooks)
- ✅ Webhook CRUD and validation
- ✅ Authentication middleware
- ✅ Error handling

## Test API Key

The tests use a predefined API key: `test-api-key-12345`

The test setup automatically sets this key in the `API_KEY` environment variable for authentication.

## Notes

- Tests use the actual database configured in `.env`
- Tests create real data in the database
- Consider using a separate test database for isolation
- Semantic search is covered in handler and service tests; these integration tests focus on database-backed CRUD and webhook routes.
