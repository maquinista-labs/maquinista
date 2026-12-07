# STATE.md — Ralph loop noturno (fix firecracker workers / pipeline prod)

Contexto 07/12 ~14:00 UTC (re-arm): prod @ 670e628 (PR #89 heal queue: doctor
arquiva heal cards, agente healer dedicado os reclama), daemon active. Linear
destravado (220/250 slots, issueCreate OK; card MAQ-273 em Backlog prio 2).
Bloqueio real (inalterado): implementor/reviewer spawnam em panes tmux e falham
readiness 15s ("first message may need manual Enter") — loop r4→r5→r7. Prod é
tmux-native (0 firecracker em produção). Bug ext4 per-VM disk corrigido no
binário; falta prova com 2 VMs concorrentes (e2e roda 1 por vez).

## LEIS
1. Ao fim do tick: daemon active + journal sem loop de erro novo.
2. Sem SQL manual; flips só via playbook; nudge em pane tmux OK.
3. Nunca afrouxar gates/timeouts.
4. Todo achado com evidência.
5. Tick ~4 min parede; estado parcial aqui.
6. Sem cronjobs; sem editar skills; nunca ecoar segredos.
7. Heal cards (label heal) são trabalho do agente healer — nunca consertar à
   mão. Se o healer não pegar card em 3 ticks seguidos, investigar o routing
   do healer (isso vira item de fila, com evidência).

## FILA
- E1. ✅ RESOLVIDO no tick 2 (causa raiz + fix aplicado). Cadeia: box `.env` tinha
  `MAQUINISTA_SANDBOX_BACKEND=firecracker` (herança P4) → sidecar `driverFor`
  (manager.go:162) escolhe driver pelo backend GLOBAL → vmDriver →
  `Attach("@N")` → `firecracker: bad instance id` → 5 attempts → inbox `dead` →
  1ª mensagem nunca chega ao pane. Fix: flip `.env`→tmux + restart 14:36 CET
  (backup `.env.bak-20261207`). Seguinte de código (E6): `driverFor` deve resolver
  POR AGENTE, não global — via PR com gate local verde.
- E2. 2 VMs firecracker concorrentes (per-VM disk) — e2e ou prod. Falsificador:
  prod sem VM até tick ~12 → registrar tmux-native e adiar pro dia.
- E3. PR #86 (MAQ-61) CONFLICTING: variant B playbook — merge origin/main na
  maq61 em worktree, resolver, gate §10, push, corrigir título (title case).
  Playbook: ~/.hermes/skills/software-development/maquinista-ops/references/human-gate-merge-playbook.md
- E4. (só se E1 ok) Retomar triggering via Linear.
- E5. MAQ-273 (Backlog, prio 2): doctor tier-1 deterministic heal — registry +
  doctor seam + attempt counter. Spec no card; implementar em worktree dedicado,
  PR com gate local verde. Falsificador: 3 ticks sem avanço → documentar as
  decisões pendentes no card e pausar E5 até revisão humana.

- E6. (novo, do E1) Fix de código: `sidecar.Manager.driverFor` (internal/sidecar/
  manager.go:162) escolhe vmDriver/tmuxDriver pelo backend GLOBAL do provider;
  com fleet mista (ou flag errada) o par spawn/drive diverge. Durable fix: resolver
  driver POR AGENTE (ex.: tmux_window com prefixo `@` = tmux, ou coluna backend na
  agents row). PR em worktree dedicado, gate §10 verde. Não é heal card — é item
  do loop.

## LOG
- tick=2 (13:33–13:45 UTC): **E1 fechado.** Daemon active em todo o tick; o loop
  de erro no journal era o PRÓPRIO bug E1 (readiness/respawn), não um loop novo.
  Evidência:
  - `agent_inbox` rows dos spawns 14:24–14:34 CET: todas `status=dead, attempts=5`,
    claimed/processed NULL (probe psql -Atc). Pane @210 (reviewer r87, 9 min de
    idade) SEM texto da task — só exports + TUI do pi (capture-pane).
  - Erro real em `agent_inbox.last_error`: `sidecar healer-…: attach vm @216:
    firecracker: bad instance id "@216"` — vmDriver dirigindo pane tmux.
  - Código: `internal/sidecar/manager.go:162 driverFor` escolhe por backend
    global; `agentspawn.go` spawn tmux-native direto (não via provider) →
    divergência. Box `.env` linha `MAQUINISTA_SANDBOX_BACKEND=firecracker`
    (grep) + banner de boot `sandbox backend: firecracker` (journal 11:33:13).
  - Fix ops (reversível, sem SQL): backup `.env.bak-20261207`, flip para
    `=tmux`, `sudo -n systemctl restart maquinista` → active + banner
    `sandbox backend: tmux` (14:36:01 CET). Reconcile restaurou panes.
  - Prova pós-fix: `reviewer-…-r88 processed attempts=1 (14:37:00→14:37:11)`;
    `healer-7ec93302-…-r2 processed attempts=1`. Pre-fix seguem dead (histórico,
    esperado — pipeline re-deriva rounds novas: r2/r3 já spawmando).
  - Leftover: proc firecracker 1679658 de e2e (`sandbox-run-e2e/e2e-pi`) roda na
    box — não é caminho do daemon; registrar/limpar no tick E2.
  - Pendências tick 3: (a) confirmar row `healer-d93a51d2-…-r2 pending` foi
    processada; (b) abrir E6 em worktree + PR; (c) card MAQ para o driverFor
    (dogfood) se Linear ok; (d) MAQ-61 (r88 processado) deve progredir —
    checar verdict/outbox.
- tick=1 (00:04–00:20 UTC): prod OK (is-active=active; journal só sweeps do
  monitor + `linear api error: usage limit exceeded (retries next sweep)`).
  **E1 progresso — evidência coletada:**
  - Panes pi VIVOS no tmux maquinista: @124 implementor-…r5, @126 reviewer-…r8
    (`tmux list-windows`). Daemon user barceloneta, WD=/home/barceloneta/code/maquinista.
  - Pane @126 capturado: pi TUI UP, status bar `0.0%/200k (auto) glm-5.3-flash • medium`,
    histórico mostra só exports de env → **primeira mensagem NUNCA foi injetada
    no pane** (r1 confirmado como suspeito principal; readiness timeout é
    warn-only em agentspawn.go:161 — não é fatal por si).
  - `runnerReady` (agentspawn.go:271) só casa `❯`/"bypass permissions on"/"Build "
    → NUNCA reconhece pi ready → warn sempre (ruído, não bloqueio).
  - Session store pi: `~/.pi/agent/sessions/--home-barceloneta-code-maquinista.maq61--/`
    tem jsonl de 162KB escrito até 23:34 local (rodada 22:32 Z FEZ trabalho real),
    mas o spawn r8 das 23:55 Z não criou jsonl novo (sessão pi é criada
    lazily na 1ª mensagem?) → sem 1ª mensagem, sem transcript, sem resposta.
  - Monitor loga `source pi discovered 0 sessions` em todo sweep MESMO com
    jsonl existindo → ou "discovered" conta só novos, ou PiSource está cego.
    A VERIFICAR no tick 2 (internal/monitor, fonte pi).
  - DB: agents r8/r5 status=running, session_id=NULL (doctor reclama disso);
    agent_outbox tem 14 rows do r8 (rodadas antigas; schema real de
    inbox/outbox tem colunas diferentes de source/body/text — checar).
  - Hipótese única a testar no tick 2: sidecar não entregou a 1ª mensagem do
    inbox para a pane nova (pane @126 sem conteúdo != exports). Próximo passo:
    (a) ler internal/monitor pi source + internal/sidecar fluxo de send-keys;
    (b) ver agent_inbox do r8 (colunas corretas via \d agent_inbox);
    (c) se inbox tem row não entregue → nudge manual via tmux send-keys é aceito.

