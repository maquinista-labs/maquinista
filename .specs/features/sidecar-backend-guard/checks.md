# Sidecar backend/handle mismatch guard checks

Profile: light

## Intent

MAQ-271: under a firecracker-wired daemon on a tmux-native fleet, every
sidecar drive for a tmux pane sent the tmux window id (`@220`) to
`firecracker.Provider.Attach`, which rejects it (`bad instance id`). The
inbox row burned its attempts to `dead`, the pane never got its first
prompt, pi never created a session, `agents.session_id` stayed empty — the
silent spawn failure the doctor card describes. The guard routes each drive
by the handle's shape: a tmux window id is driven through the host-tmux
driver (with a loud mismatch log); firecracker-shaped ids keep the VM path
unchanged.

When this ships: flipping `MAQUINISTA_SANDBOX_BACKEND` while the fleet is
tmux-native can no longer wedge first-message delivery — tmux-owned panes
keep being driven, and the mismatch is visible in the daemon log; VM-backed
agents are untouched; empty handles keep the existing typed error.

1 defect · 5 checks in 1 slice · 0 one-way doors · 0 open

## Checks

### S1 - drive routing by handle shape · 1 file · ~40 LOC · ~2k

**C1** - WHEN the provider backend is firecracker and the agent row's
stored handle is a tmux window id (`@123`), THEN the drive delegates to the
host-tmux driver (text delivered through the fallback driver; the
firecracker provider's Attach is never called).
Proof: `go test ./internal/sidecar/ -run TestVMDriver_TmuxHandleDelegatesToTmuxDriver -v`

**C2** - WHEN the handle is a firecracker-style instance id
(`vm-abc123`), THEN the drive attaches through the injected provider and
sends via its instance — behavior unchanged for genuine VM agents.
Proof: `go test ./internal/sidecar/ -run TestVMDriver_VMHandleStillAttaches -v`

**C3** - WHEN the handle is empty, THEN `vmDriver.Drive` still returns the
typed `no vm id set` error without touching either driver.
Proof: `go test ./internal/sidecar/ -run TestVMDriver_EmptyHandleTypedError -v`

**C4** - `isTmuxWindowID` accepts exactly tmux window ids (`@220` yes;
`vm-abc123`, `@abc`, ``, `220` no) and can never collide with the
firecracker id space (`vmIDRe` first char excludes `@`).
Proof: `go test ./internal/sidecar/ -run TestIsTmuxWindowID -v`

**C5** - The repo builds and the sidecar suite shows no failures at HEAD.
Proof: `go build ./...`
Proof: `go test ./internal/sidecar/ ./internal/sandbox/... -count=1`

## Coverage

| Set (size) | Member -> proof | Unproven |
| --- | --- | --- |
| handle routing (2) | tmux id C1 -> TestVMDriver_TmuxHandleDelegatesToTmuxDriver · vm id C2 -> TestVMDriver_VMHandleStillAttaches | - |
| degenerate input (1) | empty handle C3 -> TestVMDriver_EmptyHandleTypedError | - |
| classifier (1) | table C4 -> TestIsTmuxWindowID | - |
| build health (1) | build + suites C5 -> go build / go test | - |

- No check claims more than the single case its proof exercises.

## Swept

- The reverse mismatch (tmux backend, firecracker-shaped handle) already
  self-heals through existing transitions: tmux Attach fails at I/O time,
  `isTmuxWindowMissing` marks the row stopped, the stale-claim reaper
  recycles the task — observed live 14:36–14:40 (journal).
- `driverFor` remains global by backend; per-drive routing is where the
  handle is known, and it is the only place both shapes are observable.
