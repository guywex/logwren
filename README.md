# logwren

Self-hosted logs and traces in one small container, with a disk limit that
holds. No agents, no cloud account, no query language to learn before you can
see an error.

![The overview with request volume, error rate, latency and savings](docs/overview.png)

- **Overview:** request volume, error rate, p95 latency, and what the same data
  would cost at Datadog.
- **Logs:** a live, searchable stream with expandable JSON metadata.
- **Assistant:** ask "Why did errors spike in the last 15 minutes?". A language
  model writes SQL, reads the results, and explains the cause. You see every
  query it ran. This part is optional and needs an API key or a local model.

> **Status:** early. Expect changes between versions.

## Quick start

You need Docker with Compose, and 2 GB of free memory. For a smaller machine, see
[Guardrails](#guardrails).

```bash
docker compose --profile demo up --build -d
```

This starts the server and a simulated online shop that sends it traffic. The
shop first creates an hour of history. Its first live incident starts after 30
seconds, and another follows every 10 minutes.

The server creates an admin password on its first start. To see it:

```bash
docker compose exec logwren /logwren credentials
```

Then open <http://localhost:8080> and log in.

Leave out `--profile demo` to run only the server. To stop everything and
delete the data, including the credentials:

```bash
docker compose --profile demo --profile https down -v
```

### Turn on the assistant

```bash
cp .env.example .env
```

Set `ANTHROPIC_API_KEY` or `OPENAI_API_KEY` in `.env`, then run
`docker compose up -d`.

| Setting | Default | Effect |
|---|---|---|
| `LOGWREN_AI_PROVIDER` | the one with a key | `anthropic` or `openai`. Only needed if both keys are set |
| `LOGWREN_AI_MODEL` | `claude-opus-5-6` or `gpt-6.2-sol` | Any model of that provider that supports tools |
| `OPENAI_BASE_URL` | OpenAI | A server that is compatible with the OpenAI Responses API, such as a local one. It needs no key. Tested with llama.cpp |

Prefer a capable model. In our tests, a small local one (Qwen3 4B) counted errors
correctly but made up details such as a trace ID. An answer without a single
successful query is discarded. In other answers, the dashboard lists every ID, time
and number that no query returned.

The default Claude model requires that your organization allows Anthropic to
retain data for 30 days. If it does not, set `claude-opus-5-5`. With current
Claude models, a request that is declined by a safety check is answered by
another Claude model instead.

## Use it from other machines

Port 8080 only accepts connections from the same computer, because passwords and
logs must not cross a network unencrypted. For access from elsewhere, point a
domain name to the server, open ports 80 and 443, and set it in `.env`:

```bash
LOGWREN_DOMAIN=logs.example.com
```

Then start the server with HTTPS:

```bash
docker compose --profile https up --build -d
```

This adds [Caddy](https://caddyserver.com), which gets a certificate from a public
authority and renews it. If you have a reverse proxy already, let it forward to
port 8080 instead, and read about `LOGWREN_TRUST_PROXY` in `.env.example`.

## Sending data

Senders need the ingest key, which `logwren credentials` shows next to the
password. It can add data but not read any.

### OpenTelemetry

Point any OTLP/HTTP exporter at the server. JSON and protobuf both work.

```bash
export OTEL_EXPORTER_OTLP_ENDPOINT=http://localhost:8080
export OTEL_EXPORTER_OTLP_PROTOCOL=http/protobuf
export OTEL_EXPORTER_OTLP_HEADERS="Authorization=Bearer%20$INGEST_KEY"
```

Metrics are not supported and get status `501`, so set `OTEL_METRICS_EXPORTER=none`
if your SDK exports them by default. OTLP over gRPC is not supported either.

### Plain JSON

Send one object or an array to `POST /v1/logs` or `POST /v1/traces`:

```bash
curl -s localhost:8080/v1/logs -H "Authorization: Bearer $INGEST_KEY" \
  -H 'Content-Type: application/json' -d '{
  "timestamp": "'"$(date -u +%Y-%m-%dT%H:%M:%SZ)"'",
  "service_name": "checkout",
  "level": "ERROR",
  "message": "payment declined",
  "trace_id": "4bf92f3577b34da6a3ce929d0e0e4736",
  "duration_ms": 182.4,
  "metadata": {"user.id": 42}
}'
```

| Field | Logs | Traces | Notes |
|---|---|---|---|
| `service_name` | required | required | |
| `message` | required | required | For a span, the operation name |
| `timestamp` | optional | optional | RFC 3339 or Unix time; the time of arrival if missing. For a span, its start |
| `level` | optional | optional | Stored as `DEBUG`, `INFO`, `WARN` or `ERROR`. `FATAL` becomes `ERROR`, and unknown names become `INFO`. `ERROR` marks a span as failed |
| `trace_id` | optional | required | |
| `span_id`, `parent_span_id` | optional | optional | `parent_span_id` is stored for spans only |
| `duration_ms` | optional | required | |
| `kind` | | optional | OpenTelemetry span kind, `SERVER` if missing |
| `metadata` | optional | optional | Any JSON object |

The response says what happened to each event: `accepted`, `sampled_out` or
`rejected`, with reasons. Status `429` means the server is overloaded: nothing
from that request was kept, so send it again. Status `413` means that the batch
must be split.

Bodies can be gzipped. The limits are 10 MB (after decompression), 50,000 events
and a million JSON values per request, 256 bytes for service
names and IDs, and one year for durations. Invisible characters in names become `�`.
Messages are cut at 16 KB. So are the texts in metadata that is larger than 16 KB
in total; if that is not enough, the metadata is dropped. `usage_daily` counts at
most 1,000 services per day by name, and the rest as `(other)`. If it still gets
too large, the services of the oldest days are added up as `(other)` too.

An accepted event is in memory for up to a second before it is written. A crash
in that time loses it; a normal stop does not.

## Guardrails

| Setting | Default | Effect |
|---|---|---|
| `LOGWREN_MAX_STORAGE_MB` | `1024` | Hard limit on the data directory. The oldest data is deleted to stay under it |
| `LOGWREN_RETENTION_DAYS` | `7` | Older data is deleted even if there is room. It can outlive this by up to an eighth |
| `LOGWREN_DEBUG_SAMPLE_RATE` | `0.1` | Share of `DEBUG` logs to keep. Logs of one trace are kept or dropped together. `INFO` and above, and all spans, are never sampled |
| `LOGWREN_MEMORY_LIMIT_MB` | `512` | Memory for the database engine |
| `LOGWREN_CONTAINER_MEMORY` | `2g` | Memory for the whole container, which restarts if it needs more. It should be 1.5 GB more than the previous one, and the server warns on its start if it is not. With `LOGWREN_MEMORY_LIMIT_MB=128`, it can be `1664m` |

To change them, copy `.env.example` to `.env`. Nothing is dropped silently:
`GET /v1/stats` counts every event that was sampled out or dropped, and how much
data was evicted.

## Security

| Who | Has | Can |
|---|---|---|
| Admin | the admin password | read everything, ask the assistant |
| Other people and scripts | a password of their own | the same |
| Applications | the ingest key | add logs and traces, which can push out older ones |

- **People.** Give everyone a password of their own, so that you can take it back
  without changing everybody else's. The server prints it once and keeps only a
  hash. There are no roles: everyone who can log in sees all data.

  ```bash
  docker compose exec logwren /logwren user add ana
  ```

  `user list` and `user remove ana` work the same way. Removing someone ends their
  sessions at once, except for an answer that the assistant is working on. The
  server's log says who logged in.
- **Credentials.** The server creates the admin password and the ingest key at
  random and keeps them in its data directory. To choose your own, set
  `LOGWREN_PASSWORD` and `LOGWREN_INGEST_KEY` in `.env`, in single quotes. If the
  created ones leak, replace them:

  ```bash
  docker compose exec logwren /logwren credentials reset
  ```

  ```bash
  docker compose restart logwren
  ```

- **Sessions** last 7 days, or until you log out or the password changes. Cookies
  are out of reach for scripts and other sites.
- **Wrong passwords.** After 10 in 5 minutes, an address has to wait. Docker hides
  the addresses of clients that use port 8080 on this computer, and can hide those
  of IPv6 clients, which then share one limit. People who are logged in are not
  affected.
- **Overload.** Connections, headers, bodies, and the memory for decoding them are
  limited, so that clients cannot use up the memory of the computer. This does not
  stop a flood: someone who keeps thousands of connections busy can make the server
  unreachable while it lasts. If yours is on the internet, limit who can connect
  with a firewall or VPN if you can. Someone with the ingest key can push out old
  data by sending a lot of new data. Replace the key if it leaks.
- **The container** runs without root, with a read-only file system and without
  Linux capabilities. It has no shell and no package manager.
- **Updates.** The server includes DuckDB and the C library, where image scanners
  do not see them. To get security fixes, update logwren, rebuild it on current base
  images, and restart it:

  ```bash
  docker compose build --pull
  ```

  ```bash
  docker compose up -d
  ```

  With HTTPS, update Caddy too. It is the part that faces the internet:

  ```bash
  docker compose --profile https pull https
  ```

  ```bash
  docker compose --profile https up -d
  ```

- **Data on disk is not encrypted.** Use an encrypted disk, such as LUKS or your
  cloud provider's volume encryption. DuckDB can only encrypt its files securely
  with an extension that it downloads, and logwren does not download code.

What the assistant can do is limited, because its model reads logs, and anyone
who can write to your logs can put instructions for it there:

- **It can only read.** Each query must be a single `SELECT`, and runs in a
  read-only transaction in a database that cannot open other files or use the
  network. It can use only our three tables and a list of common functions, and
  its size is limited, because other queries can crash DuckDB, block it or use up
  the memory. One such query runs at a time. It stops after 15 seconds and returns
  at most 50 rows. A question can run 8 queries.
- **It cannot send data anywhere but to the provider.** Its answers are shown
  without links and images, and the dashboard's content security policy blocks
  requests to other sites.
- **It can still be misled or wrong.** IDs, times and numbers that no query
  returned are listed under an answer, but wrong conclusions are not. Check the
  queries before you act on it.

**What leaves your server:** nothing until you ask a question. Then the
question, the names of your services, and the rows that the queries return go to
the provider you configured. Logs often hold personal data, so check that you may
share them, or use a local model.

## API

The dashboard uses these endpoints. They return JSON. Scripts send a password
as `Authorization: Bearer <password>`.

| Endpoint | Parameters |
|---|---|
| `GET /v1/overview` | `range`, `service` |
| `GET /v1/logs` | `range`, `service`, `level`, `q`, `trace_id`, `limit` (up to 1000) |
| `GET /v1/services`, `/v1/savings`, `/v1/stats`, `/v1/assistant` | |
| `POST /v1/ask` | JSON body `{"question": "..."}`. Streams one JSON object per line |

Status `503` means that the server is busy or that a query took too long.

`range` is a duration that ends now, such as `15m` or `24h`. Use `from` and `to`
with RFC 3339 times instead for a fixed period.

## How it works

```
HTTP ──> validate ──> sample DEBUG ──> bounded queue ──> batch writer ──> segments/*.duckdb
                                         (429 if full)                    logwren.duckdb
```

- **DuckDB, embedded.** There is no database to operate.
- **Segments.** Data goes into a sequence of small database files, each a
  sixteenth of the storage limit. The views `logs` and `spans` cover all of
  them. Freeing space means deleting the oldest file. The obvious alternative,
  `DELETE` and `CHECKPOINT` in one file, went over its limit in our tests:
  DuckDB seldom shrinks files, and compaction needs room for a second copy.
- **Self-repair.** If DuckDB gives up on a segment, for example because it ran out
  of memory, logwren continues with a new one and opens the old one again. That can
  take a few seconds, in which its data is missing from queries. A file that cannot
  be opened for 10 minutes is renamed to `*.damaged`, and deleted when its data
  would have expired or the space is needed.
- **No indexes.** Data arrives roughly in time order, so DuckDB's built-in
  min/max statistics already let a time filter skip most of it.
- **`usage_daily`** counts what was received before sampling. It is kept for 400
  days, so cost comparisons outlive the raw data.
- **Sandboxed SQL.** The database cannot open files outside its segment
  directory or use the network, and its settings are locked.
- **Savings.** `usage_daily` times Datadog's list prices for log ingestion, log
  indexing and span indexing, which are in `internal/pricing`. Datadog's fees
  per host are left out, because logwren does not know how many hosts you
  have. So is the cost of the machine that runs logwren.
- **Memory is shared.** Queries and writes use the same memory limit. At most
  four queries run at once, and writes that fail for lack of memory are retried
  for longer than any query may run.

```
Dockerfile, docker-compose.yml
docs/                 screenshots
frontend/             dashboard: React, TypeScript, Tailwind CSS
backend/
  cmd/logwren/      server
  cmd/mockgen/        demo traffic generator
  internal/api/       JSON endpoints for the dashboard
  internal/assistant/ questions to SQL to answers, Anthropic and OpenAI
  internal/auth/      credentials, users, sessions, login limit
  internal/config/    settings from the environment
  internal/event/     the normalized event and its validation
  internal/ingest/    HTTP endpoints, JSON and OTLP decoding
  internal/pipeline/  sampling, queue, batch writer
  internal/pricing/   Datadog list prices
  internal/store/     schema, segments, retention, storage limit, queries
  internal/web/       the built dashboard, embedded in the server
```

## Development

You need Go 1.26 or later, a C compiler, and Node.js 24.

Start the server and some traffic:

```bash
cd backend
go run ./cmd/logwren
```

```bash
cd backend
go run ./cmd/mockgen
```

`go run ./cmd/logwren credentials` in the same directory shows the password.

Then start the dashboard, which reloads when you change it:

```bash
cd frontend
npm install
npm run dev
```

`npm run build` puts the dashboard where `go build` embeds it. Run the tests
with `go test ./...` in `backend`, and `npm test` and `npm run lint` in
`frontend`. See also
[CONTRIBUTING.md](CONTRIBUTING.md).

## License

[Apache License 2.0](LICENSE)

The image has the licenses of the libraries it contains in `/licenses`, and the
dashboard serves those of its own at `/licenses.md`.

logwren is not affiliated with Datadog. Datadog is a trademark of Datadog, Inc.
