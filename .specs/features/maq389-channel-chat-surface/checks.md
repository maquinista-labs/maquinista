# MAQ-389 checks

Profile: light

## Intent

Prove the S-3a web path: channels/DMs persist in the existing inbox/outbox
tables with a channel destination, agent replies carry APP attribution, and
Telegram/DM paths keep their old shape.

## Checks

### C1 — Go build and suite

```
go build ./...
go vet ./...
go test -timeout 30m ./...
```

Observed: all green.

### C2 — Gateway channel contract

```
go test ./internal/gateway ./internal/mailbox ./internal/monitor ./internal/relay ./internal/inboxecho
```

Observed: all green. `dashboard_channels_test.go` pins create → join → member →
message → timeline, one inbox row per agent member, and reply attribution;
`mailbox`/`monitor`/`relay` pin the inherited `channel_id`.

### C3 — UI build and unit tests

```
cd maquinista-ui && npm ci --no-audit --no-fund && npm run build && npm test
```

Observed: Next standalone build green; Vitest 19 files / 96 tests green.

### C4 — Browser path (web channels + DMs)

```
cd maquinista-ui && rm -rf .next/standalone
E2E_VISUAL=0 E2E_VISUAL_UPDATE=0 npx playwright test tests/e2e/channels.spec.ts
```

Observed: 4/4 green on chromium-desktop — create/message/reply with APP
attribution, two-agent fan-out dedupe with A2A attribution, join/add
member/message from the web app, and DM read/write with `channel_id NULL`.

### C5 — Telegram untouched

`internal/gateway/dashboard_channels_test.go` asserts the DM row keeps
`channel_id NULL` and the pre-existing `topic_agent_bindings` row survives.
`arch/messaging.md` remains the contract: Telegram rows are `origin_channel=
'telegram'` with `channel_id NULL` and still flow through relay/dispatcher.
