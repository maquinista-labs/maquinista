# MAQ-389 — Channel chat surface + agent DMs (ADR-0012 F-1/F-2/S-3a)

## Goal

Turn the dashboard from a per-agent monitor into a chat surface without
introducing a second message store: channels are first-class rows (migration
059), and every channel/DM message remains exactly one `agent_inbox` or
`agent_outbox` row carrying `channel_id`.

## Design

- **Gateway** (`internal/gateway/dashboard_channels.go`): channel list/create/
  get, join/leave/membership, message post, and a merged inbox+outbox timeline.
  Channel posts fan out to one inbox row per agent member (`origin_channel=
  'dashboard'`, `channel_id` stamped). Telegram paths are untouched.
- **Message store** (`internal/mailbox`, `internal/monitor/sink_outbox.go`,
  `internal/relay/relay.go`): outbox replies inherit `channel_id` from their
  `in_reply_to` inbox row; A2A mentions inherit the channel destination.
- **UI** (`maquinista-ui`): `/channels` directory + create flow, `/channels/
  [slug]` chat with join/member controls and APP attribution, and `/dms/[id]`
  promoting the existing agent timeline into a DM view. The sidebar is the
  "Agents and DMs" directory; bottom nav adds Channels.
- **Compatibility**: DMs use the existing agent inbox/timeline endpoints; a DM
  inbox row keeps `channel_id NULL`. Telegram topic bindings are not rewritten.

## Checks

- `go test ./...`
- `go vet ./...`
- `cd maquinista-ui && npm run build && npm test`
- `cd maquinista-ui && npx playwright test tests/e2e/channels.spec.ts`
