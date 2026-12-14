# hgapps-mysql

Customer-like test app for the HGApps customers cluster: a small **customer
registry** (create, search, edit, delete, CSV export, bulk fake data) on top of
the MySQL 8.4 database the platform injects. It exercises reads, writes,
unique constraints, transactions and TLS the way a real tenant app would.

## Pages

| Path | What |
|---|---|
| `/customers` | List with search (name, e-mail, city, phone), state/plan filters, pagination, KPIs, CSV export, fake data generator/cleanup. |
| `/customers/new` | Registration form with validation (unique e-mail, state, birth date, phone). |
| `/customers/{id}` | Edit / delete a customer; shows which pod created it and timestamps. |
| `/login` | Sign-in page (only when `APP_PASSWORD` is set). |
| `/status` | Server version, TLS of the session, user, uptime, connections, schema version, table size, pool stats. |
| `/shell` | **Off by default.** Deliberate in-pod command execution to simulate a hostile tenant: a persistent per-browser shell session (`cd`/`export`/vars kept) to probe isolation (SA token, Kubernetes API, DB, cross-namespace reach). No TTY, so no full-screen programs. Needs `TENANT_EXEC_ENABLED=true` and a non-empty `APP_PASSWORD`. |
| `/kubernetes` | What the pod sees about itself: namespace (from `resolv.conf`), pod UID and container (from `mountinfo`), pod IPs, cgroup v2 CPU/memory limits, usage, throttling and OOM kills, node kernel/uptime/load, API server version (anonymous `GET /version`, best effort), request path headers and any Downward API variables. No Kubernetes credentials are used. |

## JSON API

| Method | Path | Notes |
|---|---|---|
| `GET` | `/api/customers?q=&state=&plan=&page=&per_page=` | Paginated list. |
| `POST` | `/api/customers` | `{"name","email","phone","birth_date":"YYYY-MM-DD","city","state","plan","active","notes"}`; 409 on duplicate e-mail, 422 on validation. |
| `GET` / `PUT` / `DELETE` | `/api/customers/{id}` | |
| `GET` | `/api/db` | Database status as JSON. |
| `GET` | `/api/pod` | The `/kubernetes` data as JSON. |
| `POST` | `/shell` | `cmd=<command>`; runs it in the browser's persistent shell session (cookie `hg_shsid`) and streams combined stdout/stderr. Only when in-pod exec is enabled. |
| `GET` | `/healthz`, `/readyz` | Liveness (no DB) / readiness (DB ping and schema migrated). |

```sh
curl -s -XPOST https://<app>/api/customers -H 'content-type: application/json' \
  -d '{"name":"Ana Lima","email":"ana@example.com","state":"SP","plan":"pro"}'
```

## Configuration

| Variable | Notes |
|---|---|
| `PORT` | Injected by the platform (default `8080`). |
| `DATABASE_HOST`, `DATABASE_PORT`, `DATABASE_NAME`, `DATABASE_USERNAME`, `DATABASE_PASSWORD` | Injected when a MySQL database is bound. `DB_*` / `MYSQL_*` aliases also work. |
| `DATABASE_URL` | Fallback when `DATABASE_HOST` is empty (`mysql://user:pass@host:port/db?ssl-mode=REQUIRED`). `ssl-mode` maps to `DB_TLS_MODE` unless that is set. |
| `DB_TLS_MODE` | `required` (default: encrypted, server cert not verified), `verify-ca`, `verify-identity`, `disabled`. |
| `DB_CA_FILE` | CA PEM for `verify-ca` / `verify-identity`. |
| `TENANT_EXEC_ENABLED` | `true` turns on the in-pod shell at `/shell` (RCE, for tenant-isolation testing on the **test cluster only**). Refuses to run without `APP_PASSWORD`. Default off. |
| `APP_USER`, `APP_PASSWORD` | Optional login (user defaults to `admin`). Empty password = open to anyone with the URL. Browsers get a sign-in page and a signed 12 h session cookie (changing the password signs everyone out); the API takes basic auth (`curl -u admin:...`). Probes stay open. |

Schema changes are versioned in `db.go` (`schema_migrations`) and applied on
start under a `GET_LOCK`, so replicas starting together do not race; the user
needs `CREATE` on its database. Migrations retry until they succeed and
`/readyz` stays 503 meanwhile. Sessions use `time_zone = '+00:00'`.
Cross-origin writes are rejected (`Sec-Fetch-Site`, then `Origin`).

## Build

`Dockerfile` builds the Go binary on a minimal stage, then ships it on a
**test-only Debian runtime** carrying a full network toolkit (`ip`, `ss`, `nc`,
`curl`, `wget`, `nmap`, `tcpdump`, `dig`/`nslookup`, `mtr`, `socat`, `procps`
for `free`/`top`, plus `kubectl`). This is deliberate: the in-pod shell
(`/shell`, `TENANT_EXEC_ENABLED`) uses it to probe tenant isolation from inside
a pod, as a hostile tenant shipping its own tooling would. It runs non-root
(UID 65532), but the image is intentionally the opposite of minimal — **test
cluster only**. For a hardened build, swap the final stage for a distroless base
and drop the apt/kubectl layers. Health path for the platform: `/healthz`.

## Local test

```sh
go test -race ./...          # unit tests, no database needed

docker compose up --build   # MySQL 8.4 with TLS enforced + app on :18080
open http://localhost:18080
docker compose down -v
```
