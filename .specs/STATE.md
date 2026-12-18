# STATE

Handoff snapshot and project-level decisions for maquinista `.specs/`.

## Decisions

| ID | Decision | Status |
| --- | --- | --- |
| AD-0001 | The runner registry key is the canonical runner_type string shared by `runner.Register`, `TranscriptSource` registration in `cmd_start.go`, and `agents.runner_type` — one name, three places, always equal | active |
| AD-0002 | maquinista runner env overrides for pi live under the `MAQUINISTA_PI_*` namespace; bare `PI_MODEL`/`PI_PROVIDER`/`PI_SESSION_ID`/`PI_SESSION_FILE` are pi's own injected outputs (verified 0.73.1) and are never runner inputs | active |


## 2026-12-18 — f1-onboarding (MAQ-385)
- Spec Rev 6 in `.specs/features/f1-onboarding/spec.md`: connect Linear → workspace bootstrap → first card → PR → verdict. No implementation code in this card.
- Decisions: one active deployment connection (no tenant model); runtime connection is the source of truth, env remains fallback; onboarding rides the existing `TicketProvider` seam via optional `TicketConnector`/`TicketIssueWriter` capability interfaces (no second provider abstraction); first card enters through normal intake (no direct task insert); durable onboarding state machine + events; web app is the interactive surface, Telegram is milestone-only.
- Derived implementation cards ONB-01 … ONB-08 in `.specs/features/f1-onboarding/tasks.md`.

## 2026-12-08 — task-outbox (MAQ-320)
- Feature `task-outbox` (outbox transacional fix do card fantasma). Spec/design/tasks em .specs/features/task-outbox/ (Rev 2 com retificações D1-D4).
- Worker 1: discovery completo, zero escrita (max-iterations). Fact base transcrita no Rev 2. Worker 2 = write-only a partir do handoff.
- Decision: intents semântica "ensure PR exists"; drainer adota PR por branch resolvido do worktree; SetPRUrl-equivalente inline (ciclo de import); escape = pending_approval guardado (ParkEpisodeTx).
