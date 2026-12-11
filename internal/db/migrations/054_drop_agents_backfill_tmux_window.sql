-- Migration 054: drop the MAQ-339 interim tmux_window backfill trigger.
-- The Firecracker spawn path leaves agents.tmux_window empty and carries the
-- leg identity in agents.id (and window_name). The trigger was a live-DB
-- band-aid that copied window_name into tmux_window so the MAQ-335 reconcile
-- sweep could find VM legs. The durable fix keys the sweep on agents.id, so
-- the trigger is no longer needed — remove it rather than leave a substrate
-- workaround in place. IF EXISTS keeps this safe on databases where the
-- trigger was never hand-applied.
DROP TRIGGER IF EXISTS agents_backfill_tmux_window ON agents;
DROP FUNCTION IF EXISTS agents_backfill_tmux_window();
