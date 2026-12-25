# Formbricks Hub

**Agentic-first Experience Management Datastore**

Formbricks Hub is the open, structured data layer for Experience Management (XM): a standalone, open-source datastore to unify feedback records from across different sources in one place so humans, BI tools, and AI agents can act on them.

It is the foundation for agentic XM workflows and is also used by the [Formbricks XM Suite](https://github.com/formbricks/formbricks).

## Why Formbricks Hub

Experience Management is broken in most organizations.

Teams collect feedback, build dashboards, and generate reports, but action remains manual, slow, and fragmented. Data is scattered across tools, formats, and teams, which makes it hard to understand what is happening and even harder to respond in time.

Formbricks Hub is built to fix that by giving you a single, open experience data layer designed for continuous analysis and action.

Its data model is intentionally analytics-friendly: feedback is stored in a structured format that makes it easy to query with SQL, aggregate across sources, and use in reporting tools without heavy transformations.

## What This Repository Is (and Is Not)

This repository is the right place for you if you want:

- An open-source, self-hostable XM datastore for feedback records
- A central system to unify experience signals from many sources
- A backend service your own apps, pipelines, BI tools, and agents can build on
- A foundation for AI analysis and semantic workflows (including embeddings-powered use cases)
- A SQL-friendly feedback data model for reporting and analytics

This repository is **not** the full Formbricks survey/XM product UI.

If you are looking for the complete Formbricks application (surveys, UI, broader platform capabilities), use the main repository:

- [Formbricks XM Suite (`formbricks/formbricks`)](https://github.com/formbricks/formbricks)

## Built for the AI Age

Hub is the core datastore for agentic experience workflows.

Formbricks Hub enables the next generation of AI-powered analysis and semantic search workflows on top of experience data.

This makes Hub a strong fit if you want to build:

- AI copilots for CX / PX / UX teams
- Automated feedback triage and routing
- Semantic search across feedback records
- Root-cause investigation agents
- Experience monitoring and alerting automations

Hub is also designed to work well with standard analytics workflows:

- Structured records that are straightforward to query with SQL
- A simple feedback-centric schema that reduces BI modeling friction
- Direct PostgreSQL connectivity for dashboards and reporting
- A strong foundation for both classical analytics and agentic AI workflows

Learn more:

- [Data Model (Core Concept)](https://hub.formbricks.com/core-concepts/data-model/)

## Ecosystem

Formbricks Hub is an independent open-source project with a growing developer ecosystem:

- Documentation: [hub.formbricks.com](https://hub.formbricks.com/)
- Data Model: [hub.formbricks.com/core-concepts/data-model](https://hub.formbricks.com/core-concepts/data-model/)
- Power BI Guide: [Connect Hub to Microsoft Power BI](https://hub.formbricks.com/guides/hub-powerbi/)
- Superset Guide: [Connect Hub to Apache Superset](https://hub.formbricks.com/guides/hub-superset/)
- TypeScript SDK: [`@formbricks/hub`](https://www.npmjs.com/package/@formbricks/hub)
- Formbricks XM Suite (uses Hub): [`formbricks/formbricks`](https://github.com/formbricks/formbricks)

## Getting Started

If you want to evaluate Hub quickly, start with the docs:

- [Introduction](https://hub.formbricks.com/)
- [Quick Start Guide](https://hub.formbricks.com/quickstart/)
- [Data Model](https://hub.formbricks.com/core-concepts/data-model/)
- [API Reference](https://hub.formbricks.com/api)
- [Connect Hub to Microsoft Power BI](https://hub.formbricks.com/guides/hub-powerbi/)
- [Connect Hub to Apache Superset](https://hub.formbricks.com/guides/hub-superset/)

### Local development in this repository

This repository contains the standalone Hub API and worker. The local
`compose.yml` starts dependency services only: PostgreSQL, a one-shot
`hub-migrate` container, and River UI. The migration container uses the packaged
Hub image for `goose` and `river`, and bind-mounts this checkout's
`migrations/` directory so the database schema matches the branch you are
working on. The image tag defaults to the current Hub release and should stay
pinned if you override `HUB_IMAGE_TAG`. Docker setup does not require migration
tools on the host. It does not start `hub-api` or `hub-worker`; run those from
this repository after the database is ready.

For a local Hub setup:

```bash
cp .env.example .env
make dev-setup
make run
```

`make run` applies River queue migrations and starts both `hub-api` and
`hub-worker` for local webhook delivery and enrichment jobs. Use `make run-api`
or `make run-worker` only when you intentionally want to run one process on its
own. `make dev-setup` also runs the local Hub schema migrations through
`make init-db`, which is useful when you are changing migration files in this
repository.

#### Enrichment and backfills

`hub-worker` runs Hub's asynchronous text enrichments — embeddings, translation,
sentiment, and emotions. Each is configured with its own `*_PROVIDER` / `*_MODEL`
environment variables (see the [Environment Variables](https://hub.formbricks.com/reference/environment-variables/)
reference and `.env.example`) and stays disabled unless both are set.

Enrichment runs automatically on ingest and whenever a record's `value_text`
changes. To (re)enrich an existing backlog, run the matching one-off backfill; it
enqueues jobs for the affected records and `hub-worker` processes them:

```bash
make run-backfill-embeddings                # missing, stale or orphaned embeddings
make run-backfill-translations              # records missing/stale in their tenant's target language
make run-backfill-classify TYPE=sentiment   # records with sentiment IS NULL
make run-backfill-classify TYPE=emotions    # records with emotions IS NULL
```

Reach for `backfill-classify` after enabling `SENTIMENT_*` / `EMOTIONS_*` on a
deployment with existing data, or when records were edited while the enrichment
was toggled off — re-enabling does not re-enrich by itself. `backfill-translations`
is the equivalent after enabling translation or changing a tenant's target
language.

The public Docker quickstart at [hub.formbricks.com/quickstart](https://hub.formbricks.com/quickstart/)
is maintained outside this repository. Its Compose example should use the same
one-shot migration service pattern, but rely on the published Hub image's bundled
`/app/migrations` because quickstart users may not have this repository checked
out.

For the full Formbricks XM Suite UI, use the
[`formbricks/formbricks`](https://github.com/formbricks/formbricks) repository
and its setup instructions instead.

### Tenant isolation

Feedback records are tenant-scoped. API operations that read or write feedback
records require `tenant_id` where shown in the API reference so records remain
separated by tenant/organization. Do not omit `tenant_id` from list/search calls
unless an endpoint explicitly documents an admin or global-list mode.

Hub does not check which tenant a caller belongs to. The API authenticates one
deployment-wide key, and any caller with it can use any `tenant_id`. Enforce
tenant authorization at your gateway or in your application.

## Who Hub Is For

Formbricks Hub is a good fit for:

- Product and CX teams that want a unified feedback datastore
- Engineering teams building internal XM tooling
- Data teams that need structured, analytics-ready experience records
- BI / analytics teams that want direct reporting on feedback data (e.g. Power BI, Superset)
- AI/agent builders who need a reliable experience data backend
- Organizations that prefer open-source and self-hostable infrastructure

## Contributing

We welcome issues, ideas, and contributions as Hub evolves toward agentic XM infrastructure.

- [Report an issue](https://github.com/formbricks/hub/issues)
- [Discussions](https://github.com/formbricks/hub/discussions)

## License

Apache 2.0. See [`LICENSE`](./LICENSE).
