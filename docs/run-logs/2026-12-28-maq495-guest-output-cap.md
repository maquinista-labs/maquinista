# Guest output cap + read discipline (MAQ-495)

- **Date:** 28/12/2026
- **Task:** MAQ-495 — cap guest bash tool output and add read-discipline rules
- **Source analysis:** MAQ-483 resolve leg (`/tmp/merger-analysis.json`, operator-side;
  artifact `2026-12-26-maquinista-merger-fixes.pdf`). 196k chars of 288k total
  context traffic came from 17 bulk-dump commands; only 20% of command traffic
  was merge/review work.

## Change

| Layer | Change |
|---|---|
| Guest exec channel (`internal/sandbox/firecracker/guestagent/output.go`) | `cappedExecWriter` streams the first 4 KiB live, discards the middle (counting bytes), keeps the last 4 KiB in a ring, and appends a marker with total/omitted bytes + range-read commands. `handleExec` feeds all stdout through it; the `__EXIT__:<code>` marker is unchanged. |
| Guest pi tool path (`scripts/mkrootfs.sh`) | Bakes `~/.pi/agent/extensions/read-discipline.ts`. pi's bash/read/grep/find/ls run as local children and never use port 5001, so the extension re-caps their results to the same 8 KiB head+tail shape and injects the search-first/range-read rules into every turn's system prompt. |
| Souls / agent manifest | Migration `077_read_discipline.sql` appends the shared rules to every `soul_templates` row and cloned `agent_souls` row (idempotent marker). `AGENTS.md` carries the same rules for repo-context agents. |

Cap math: `execOutputCap = 8 KiB`, `head = tail = 4 KiB`. The marker is extra
and names the exact omitted byte count; it is never a silent truncation.
Commands producing ≤8 KiB are byte-identical to before.

## Rehearsal (real pi session, 28/12/2026)

Workdir had two MAQ-483 dump targets (`promotion_test.go`, `reconciler.go`).
The extension was loaded explicitly, model `openrouter/deepseek/deepseek-v4.1-flash-1017`.

**Search-first session** — prompt asked for two symbol locations plus 3-line
excerpts. Transcript commands:

```
rg -n 'TestPromoteBacklog_RepeatWindowIsDurable' promotion_test.go; rg -n 'func ReconcileBoardOnce' reconciler.go
grep -n 'TestPromoteBacklog_RepeatWindowIsDurable' promotion_test.go; grep -n 'ReconcileBoardOnce' reconciler.go
sed -n '157,161p' promotion_test.go; echo '---'; sed -n '102,108p' reconciler.go
```

3/3 commands were search or narrow-range reads; 0 full-file dumps, 0 `--help`,
0 filesystem sweeps. (`rg` is absent in this non-rootfs sandbox; the model fell
back to `grep -n`, exactly the discipline rule.)

**Adversarial cap probe** — prompt asked to print the whole file verbatim.
The `read` result came back as **8,439 bytes with the marker**
(`19,579 bytes omitted`). The model then used seven range reads
(`sed -n '1,105p'` … `sed -n '706,738p'`), each below the cap; no unmarked
bulk result re-entered context. This is the intended failure mode: the cap
cannot stop an agent that is explicitly told to dump in chunks, but it never
lets one unreviewed dump become a single context item, and the injected
discipline makes the normal path search-first.

## Verification

Host gate (Go toolchain lives on the host, not in the guest per ADR-0021):

```sh
go test ./internal/sandbox/firecracker/guestagent -run 'CappedExec|HandleExec' -v
go test ./internal/soul -run TestMigration077_ReadDiscipline -v
go vet ./internal/sandbox/firecracker/guestagent ./internal/soul
scripts/mkrootfs.sh ~/sandbox-assets ~/sandbox-assets/rootfs.img 1536M
```

The rootfs must be rebuilt and rolled before the pi extension reaches live VM
legs; the guest-agent cap ships with the next daemon binary. The first
post-roll pipeline session should be checked against the same category
accounting (bulk dumps / useful work / hunting) to confirm the discipline line
holds outside the rehearsal.
