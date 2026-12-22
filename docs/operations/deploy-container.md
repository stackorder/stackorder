---
description: 'Run the Stackorder server as one distroless container plus Postgres on any platform: image tags, docker run, Docker Compose, other platforms and Postgres.'
---

# Deploy as a container

The server is one image, `ghcr.io/stackorder/stackorder`, plus a Postgres database. It runs on any platform that can run a container behind HTTPS.

## The image {#image}

- Tags: `X.Y.Z` for each release, and `latest`. Pin `X.Y.Z` in production.
- Built from `gcr.io/distroless/static:nonroot`: no shell, runs as a non-root user.
- Works with a read-only root filesystem. Nothing on local disk matters, so no volume is needed.
- Listens on port 8080 (`STACKORDER_LISTEN`), plain HTTP. Terminate TLS in front of it.
- Declares `HEALTHCHECK CMD ["/stackorder-server", "healthcheck"]`, which requests `/healthz` on the listen port, so `docker ps` shows the container's health. Platforms that ignore image health checks, such as ECS and Kubernetes, can run the same command.
- The web UI is embedded; there is no separate frontend to deploy.

The image's entrypoint is `/stackorder-server`, so any argument after the image name is a [subcommand](/reference/server-configuration#commands). The server migrates at start-up, but you can apply the migrations as a separate step first, from the same image and against the same database:

```sh
docker run --rm -e DATABASE_URL='postgres://stackorder:change-me@db.internal:5432/stackorder?sslmode=require' \
  ghcr.io/stackorder/stackorder:X.Y.Z migrate
```

`migrate` needs only `DATABASE_URL`, takes the same lock as start-up so it is safe beside running instances, and `migrate --status` reports whether the database is up to date (exit `0`), has migrations pending (exit `2`) or is dirty or ahead of the image (exit `1`). Platforms with an init container or a pre-deploy job can run it there; see [Upgrades and backups](./upgrades-and-backups#server) and [Migrating](/reference/server-configuration#migrate).

## `docker run` {#docker-run}

```sh
docker run -d --name stackorder --read-only -p 8080:8080 \
  -e DATABASE_URL='postgres://stackorder:change-me@db.internal:5432/stackorder?sslmode=require' \
  -e STACKORDER_BASE_URL='https://stackorder.example.com' \
  -e STACKORDER_SESSION_KEY="$(cat session.key)" \
  -e GITHUB_APP_ID="$(cat app-id)" \
  -e GITHUB_APP_PRIVATE_KEY="$(cat stackorder-app.pem)" \
  -e GITHUB_WEBHOOK_SECRET="$(cat webhook-secret)" \
  -e GITHUB_OAUTH_CLIENT_ID="$(cat oauth-client-id)" \
  -e GITHUB_OAUTH_CLIENT_SECRET="$(cat oauth-client-secret)" \
  ghcr.io/stackorder/stackorder:latest
```

Leave out the five `GITHUB_*` variables on the first start: the server comes up in setup mode, and `/setup` creates the App and prints them. `/setup` needs the one-time token the server logs at start-up; take the full URL from the log:

```sh
docker logs stackorder 2>&1 | grep setup_url
```

With Compose, `docker compose logs stackorder | grep setup_url` shows the same line. See [Getting started](/guide/getting-started#create-app) and [the setup token](/reference/server-configuration#setup-token).

## Docker Compose {#compose}

```yaml
services:
  postgres:
    image: postgres:17-alpine
    environment:
      POSTGRES_USER: stackorder
      POSTGRES_PASSWORD: ${POSTGRES_PASSWORD}
      POSTGRES_DB: stackorder
    volumes:
      - pgdata:/var/lib/postgresql/data
    healthcheck:
      test: ["CMD-SHELL", "pg_isready -U stackorder"]
      interval: 5s
      timeout: 3s
      retries: 10

  stackorder:
    image: ghcr.io/stackorder/stackorder:latest
    read_only: true
    depends_on:
      postgres:
        condition: service_healthy
    ports:
      - "8080:8080"
    environment:
      DATABASE_URL: postgres://stackorder:${POSTGRES_PASSWORD}@postgres:5432/stackorder?sslmode=disable
      STACKORDER_BASE_URL: https://stackorder.example.com
      STACKORDER_SESSION_KEY: ${STACKORDER_SESSION_KEY}
      GITHUB_APP_ID: ${GITHUB_APP_ID}
      GITHUB_APP_PRIVATE_KEY: ${GITHUB_APP_PRIVATE_KEY}
      GITHUB_WEBHOOK_SECRET: ${GITHUB_WEBHOOK_SECRET}
      GITHUB_OAUTH_CLIENT_ID: ${GITHUB_OAUTH_CLIENT_ID}
      GITHUB_OAUTH_CLIENT_SECRET: ${GITHUB_OAUTH_CLIENT_SECRET}

volumes:
  pgdata:
```

Compose reads the `${...}` values from the shell or from a `.env` file next to the Compose file. Put a TLS-terminating reverse proxy in front of port 8080.

The `docker-compose.yml` at the repository root is for development: it starts Postgres and LocalStack for tests, and the server only with the `server` profile.

## Other platforms {#platforms}

Kubernetes, Nomad, Cloud Run, a VM with systemd: the requirements are the same.

| Requirement | Detail |
| --- | --- |
| Configuration | Environment variables only. Load secrets from the platform's secret store. See [Server configuration](/reference/server-configuration). |
| Inbound | HTTPS from GitHub to `/webhooks/github`, and from people to the UI. |
| Outbound | HTTPS to the GitHub API and to GitHub's OIDC key endpoint, and the Postgres port. Nothing else, unless the artifact bucket, the state buckets and STS of [shared outputs](/configuration/outputs), or tracing is enabled; the buckets can be on AWS S3 or an [S3-compatible service](/reference/server-configuration#s3-compatible). |
| Health checks | Liveness on `GET /healthz`, which answers `200` from the moment the server binds its port, also while it waits for the migration lock and runs the migrations. Readiness on `GET /readyz`, which answers `503` naming the start-up stage until the migrations have finished and the server serves, then reports whether the database is reachable. Point a load balancer at `/readyz`, not at the port: the port accepts connections during start-up. |
| Replicas | One or two. All coordination goes through Postgres; every replica needs the same `STACKORDER_SESSION_KEY`. |
| Rollouts | Start the new replica and wait for `/readyz` before stopping the old one. Migrations run at start-up under a lock. A migration killed part way, by a deadline or an eviction, leaves the schema [dirty](./troubleshooting#dirty-migration) and every later start refuses it, so give a starting replica time and do not restart it while it migrates. For a release whose notes warn of a long migration, [run `migrate` first](./upgrades-and-backups#server), from an init container or a Job before the rollout. |
| Resources | 0.25 vCPU and 512 MB serve an org with a few hundred stacks. |

A Kubernetes Deployment, for example:

```yaml
apiVersion: apps/v1
kind: Deployment
metadata:
  name: stackorder
spec:
  replicas: 2
  selector:
    matchLabels: { app: stackorder }
  template:
    metadata:
      labels: { app: stackorder }
    spec:
      containers:
        - name: stackorder
          image: ghcr.io/stackorder/stackorder:X.Y.Z
          ports:
            - containerPort: 8080
          envFrom:
            - secretRef: { name: stackorder }
          env:
            - name: STACKORDER_BASE_URL
              value: https://stackorder.example.com
          startupProbe:
            httpGet: { path: /healthz, port: 8080 }
            periodSeconds: 10
            failureThreshold: 30
          livenessProbe:
            httpGet: { path: /healthz, port: 8080 }
          readinessProbe:
            httpGet: { path: /readyz, port: 8080 }
          resources:
            requests: { cpu: 250m, memory: 512Mi }
          securityContext:
            runAsNonRoot: true
            runAsUser: 65532
            runAsGroup: 65532
            readOnlyRootFilesystem: true
            allowPrivilegeEscalation: false
```

The startup probe gives a replica up to five minutes to bind its port, which it does right after it connects to the database and before it migrates; the liveness probe takes over once `/healthz` answers, and the readiness probe keeps the replica out of the Service until `/readyz` does.

To apply migrations before the server starts, so a long one finishes before any probe runs, add an init container to the same pod spec. It takes the same migration lock as the servers and does nothing when the schema is already current. `migrate` reads only `DATABASE_URL`, so give it that key alone, and run the same image as the server container: pin both to the same `X.Y.Z` tag rather than `latest`, which can resolve to a different release in each, so the init container applies exactly the migrations the server expects:

```yaml
      initContainers:
        - name: migrate
          image: ghcr.io/stackorder/stackorder:X.Y.Z
          args: [migrate]
          env:
            - name: DATABASE_URL
              valueFrom:
                secretKeyRef: { name: stackorder, key: DATABASE_URL }
```

Replace `X.Y.Z` with the release to run. Here the Secret `stackorder` holds `DATABASE_URL`, `STACKORDER_SESSION_KEY` and the five `GITHUB_*` values. The image declares its user by name, `nonroot`, and Kubernetes can only verify `runAsNonRoot` against a numeric user, so the example sets `runAsUser` to the distroless `nonroot` id, 65532.

## Postgres {#postgres}

- **One database, one owner role.** The server runs its migrations at start-up, so its role must be able to create and alter tables in the database.
- **A DSN in `DATABASE_URL`**, such as `postgres://stackorder:secret@db.internal:5432/stackorder?sslmode=require`. Use TLS to a database outside the host. The connection pool gets `STACKORDER_WORKERS` plus 8 connections; add `pool_max_conns` to size it yourself. On top of the pool each instance opens one dedicated connection outside it for the scheduler's leader lock: the leader holds that connection, and a non-leader opens and closes one every 30 s to test the lock. The start-up migration lock takes a dedicated connection the same way, before the scheduler starts, so the two never overlap. A worker sending a dispatch of a comment-triggered apply also holds a dedicated connection until GitHub answers, for the lock that keeps the reconcile job from abandoning a dispatch while it is sent, so a running instance uses at most `pool_max_conns` + 1 + `STACKORDER_WORKERS` connections. Size the database's `max_connections`, or any connection pooler in front of it, for `pool_max_conns` + 1 + `STACKORDER_WORKERS` per instance.
- **A current version.** The development setup, the tests and the Terraform module default use Postgres 17, and the module accepts 14 or later. The schema relies on `gen_random_uuid()`, `SELECT ... FOR UPDATE SKIP LOCKED` and advisory locks.
- **Small.** A 300-stack monorepo's graph is well under a megabyte, and old plan text, queue rows and drift history are pruned. `db.t4g.micro` on RDS is enough to start.
- **Backed up.** It is the only stateful dependency. Point-in-time recovery is the simplest protection. See [Upgrades and backups](./upgrades-and-backups).

On AWS, the [Terraform module](./deploy-aws) creates all of this for you.
