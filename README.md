# Go API Gateway

A small API gateway in Go: one entry point that sends requests to several HTTP services and applies the rules of each route on the way.

Portfolio project, written in March 2026 and completed in December 2026. It runs and is tested, but it has not carried production traffic.

## What it does

- **Reverse proxy**: routes by path, the longest matching path wins (`/users` matches `/users/1`, not `/users-export`); optional prefix stripping, allowed methods and timeout per route. Paths with `.` or `..` segments, or with a `//`, `\` or `;` that could lead to another route, get a 400
- **JWT authentication**: routes with `auth_required` accept only valid HMAC tokens that carry an expiry; the gateway refuses to start if such a route exists and no secret is set
- **Rate limiting**: token bucket, one limit for everything and one per route, counted per client address or, with a token, per user. In memory, or in Redis when several gateways share their limits
- **Circuit breaker** per route: after repeated connection errors, timeouts or 5xx answers the upstream gets a pause (503), then one request tests whether it is back. Broken or slow uploads of clients (400, 408) do not count
- **Admin API**: list, add and remove routes and reload the file without a restart
- **Prometheus metrics**, structured logs, request IDs, CORS headers (any origin), panic recovery, graceful shutdown, `/health` and `/ready`

Every request passes: recovery → request ID → log → metrics → CORS → global limit → route → allowed methods → JWT → route limit → timeout → circuit breaker → upstream.

## Quick start

Needs Go 1.24 or newer.

```bash
make build

# terminal 1: something to send requests to
mkdir -p /tmp/site && echo hello > /tmp/site/index.html
python3 -m http.server 8001 --directory /tmp/site

# terminal 2
./bin/gateway --config configs/gateway.local.yaml

# terminal 3
curl localhost:8080/public/        # hello; the sixth request in a row gets 429
curl localhost:8080/private/       # 401
TOKEN=$(./bin/gateway --config configs/gateway.local.yaml --issue-token alice)
curl -H "Authorization: Bearer $TOKEN" localhost:8080/private/
```

With Docker, including Redis, Prometheus, Grafana and three example services:

```bash
docker compose -f deployments/docker-compose.yml up -d --build
curl localhost:8080/api/v1/products
```

| Service    | Address                 |                                                      |
|------------|-------------------------|------------------------------------------------------|
| Gateway    | `http://localhost:8080` |                                                      |
| Metrics    | `http://localhost:9090` | `/metrics`                                           |
| Admin API  | `http://localhost:9091` | needs `X-API-Key`                                    |
| Prometheus | `http://localhost:9092` |                                                      |
| Grafana    | `http://localhost:3000` | admin/admin, Prometheus is connected, no dashboards  |

The compose file is for trying things out. Set `JWT_SECRET` and `ADMIN_API_KEY` before anyone else can reach it.

## Configuration

See [configs/gateway.yaml](configs/gateway.yaml) for a complete file. One route:

```yaml
routes:
  - path: /api/v1/users
    upstream: http://user-service:8001
    methods: [GET, POST]      # empty: all
    strip_prefix: true        # the upstream sees /1 instead of /api/v1/users/1
    auth_required: true
    timeout: 10s              # may be longer than the timeouts of the server
    rate_limit:
      enabled: true
      rate: 100               # requests per window
      burst: 20               # requests at once
      window: 1m
    circuit_breaker:
      enabled: true
      max_failures: 5         # in a row
      reset_timeout: 60s      # pause before the next try
```

A route without `timeout` waits for the start of an answer until just before `server.write_timeout` ends the connection: 14 seconds with the default of 15.

Every setting outside `routes` can come from the environment, with the prefix `GATEWAY_` and `_` for each level:

```bash
export GATEWAY_AUTH_JWT_SECRET=...
export GATEWAY_ADMIN_API_KEY=...
export GATEWAY_REDIS_ENABLED=true
export GATEWAY_REDIS_HOST=redis.internal
```

If the gateway stands behind another proxy, set `server.trust_forwarded_for: true`; otherwise all clients share the address of that proxy. The client is then the last entry of `X-Forwarded-For`, the one that this proxy adds; entries before it can be invented by the client. With several proxies in a row, the one in front of the gateway has to put the real client there. Leave the setting off when clients connect directly, because anyone can send the header.

## Admin API

```
GET    /health, /ready           without key, for orchestrators
GET    /api/v1/routes            list
POST   /api/v1/routes            add or replace
DELETE /api/v1/routes/{path}     remove
POST   /api/v1/config/reload     make the routes equal to the file again
```

```bash
curl -X POST localhost:9091/api/v1/routes \
  -H "X-API-Key: $GATEWAY_ADMIN_API_KEY" \
  -d '{"path": "/pay", "upstream": "http://payments:8004", "auth_required": true, "timeout": "10s"}'
```

Routes added here live in memory: a reload or restart brings back those of the file. A reload changes routes only; ports, secrets and the global limit need a restart. An invalid file, also one with an unknown setting, is refused and the running routes stay.

## Metrics

| Metric                                  | Labels                   |
|-----------------------------------------|--------------------------|
| `gateway_http_requests_total`           | method, path, status     |
| `gateway_http_request_duration_seconds` | method, path             |
| `gateway_http_response_size_bytes`      | method, path             |
| `gateway_http_active_requests`          | method                   |
| `gateway_upstream_errors_total`         | upstream, error_type     |
| `gateway_circuit_breaker_state`         | route (0 closed, 1 open, 2 half-open) |

`path` is the path of the route, not of the request.

## Development

```bash
make test    # with the race detector; needs no Redis
make lint    # go vet and formatting
make bench
```

```
cmd/gateway/          start, shutdown, wiring of all parts
internal/config/      YAML file, environment, validation
internal/proxy/       routes and forwarding
internal/auth/        JWT
internal/ratelimit/   token bucket in memory and in Redis
internal/circuit/     circuit breaker
internal/middleware/  request ID, logging, CORS, recovery, limits, metrics
internal/admin/       admin API
internal/metrics/     Prometheus
```

## What it does not do

No TLS (put it behind a load balancer), no load balancing between copies of one service, no login (it checks tokens, it does not manage users), no plugins, no rewriting of request or response bodies.

## License

[MIT](LICENSE)
