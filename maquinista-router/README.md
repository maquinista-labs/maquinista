# maquinista-router

The UI slice's only backend and thin edge (ADR-0019 / ADR-0020).

v0 (MAQ-85) is deliberately empty: this module boots a Go HTTP server with
`GET /health` and `GET /healthz` so the slice is independently buildable and
deployable. MAQ-86 adds operator-session auth, rate limiting, and the REST +
SSE reverse proxy to the agent gateway.

The router holds **zero database credentials** and **zero business logic**.
Its upstream credential is its own `mqn_` token with `dashboard:read` /
`dashboard:act` scopes (minted in MAQ-87).

## Build / test

```sh
cd maquinista-router
go test ./...
go run .
# GET http://127.0.0.1:8080/healthz
```

`MAQUINISTA_ROUTER_ADDR` overrides the listen address (default `:8080`).
