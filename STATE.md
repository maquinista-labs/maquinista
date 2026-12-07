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
- E1. Diagnóstico readiness 15s (first-send do pi no agentspawn). Reproduzir 1
  spawn + capture-pane logo após; comparar com fluxo e2e. Alvo: onde o primeiro
  prompt é injetado. Falsificador: 3 ticks sem causa → documentar hipóteses, ir p/ E3.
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

## LOG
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

