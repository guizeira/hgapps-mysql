# hgapps-mysql

Minimal Go test app for the HGApps customers cluster: checks that a tenant app
reaches the platform MySQL 8.4 (`hgapps-mysql`) over TLS and can read/write.

## Contract

| Variable | Notes |
|---|---|
| `PORT` | Injected by the platform (default `8080`). |
| `DATABASE_HOST`, `DATABASE_PORT`, `DATABASE_NAME`, `DATABASE_USERNAME`, `DATABASE_PASSWORD` | Injected when a MySQL database is bound. `DB_*` / `MYSQL_*` aliases also work. |
| `DATABASE_URL` | Fallback when `DATABASE_HOST` is empty (`mysql://user:pass@host:port/db?ssl-mode=REQUIRED`). |
| `DB_TLS_MODE` | `required` (default: encrypted, server cert not verified), `verify-ca`, `verify-identity`, `disabled`. |
| `DB_CA_FILE` | CA PEM for `verify-ca` / `verify-identity`. |

The server enforces `require_secure_transport=ON`, so `disabled` fails by design.
On start the app creates the table `notes` (needs `CREATE` on its database).

## Endpoints

| Path | What |
|---|---|
| `GET /` | HTML page: server version, hostname, user, session TLS, latest notes, insert form. |
| `GET /api/db` | Same data as JSON (503 on DB error). |
| `GET /api/notes`, `POST /api/notes` | List / insert (`{"body":"..."}`). |
| `GET /healthz` | Liveness, no DB. |
| `GET /readyz` | Readiness, DB ping (503 when unreachable). |

## Build

`Dockerfile` (multi-stage, distroless, runs as UID 65532 for PSA `restricted`).
Health path for the platform: `/healthz`.

## Local test

```sh
docker compose up --build   # MySQL 8.4 with TLS enforced + app on :18080
curl -s localhost:18080/api/db
docker compose down -v
```
