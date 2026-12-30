-- Migration 079 (MAQ-521): backend-agnostic agent instance handle.
--
-- agents.tmux_window was doing two jobs: the tmux pane id for tmux-native
-- legs AND the Firecracker instance id for VM legs. The respawn/reconcile
-- paths therefore read a column named for one substrate as the generic
-- provider handle, and a VM id in tmux_window misled every reader.
--
-- agents.instance_ref is the canonical handle: "<backend>:<instance id>"
-- ("tmux:@216", "firecracker:reviewer-t1-r3"), written by the provider spawn
-- seams. tmux_window/session_id stay in place for tmux-specific consumers and
-- runner resume state (dropping them is a separate card), but no runtime
-- generic-handle path reads tmux_window any more.
ALTER TABLE agents
    ADD COLUMN IF NOT EXISTS instance_ref TEXT NOT NULL DEFAULT '';

-- Backfill existing rows from the old overloaded column. tmux ids are the
-- historical '@<n>' shape; VM rows carry runner_type='vm' (spawnFreshVM's
-- ownership marker) and their instance id is the bare agent/leg id. Empty
-- handles stay empty so "provisioning" rows remain handle-less.
UPDATE agents
SET instance_ref = CASE
        WHEN COALESCE(tmux_window, '') = '' THEN ''
        WHEN tmux_window ~ '^@[0-9]+$' THEN 'tmux:' || tmux_window
        WHEN COALESCE(runner_type, '') = 'vm' THEN 'firecracker:' || tmux_window
        ELSE 'tmux:' || tmux_window
    END
WHERE instance_ref = '';

-- Compatibility bridge: the provider spawn seams write instance_ref
-- explicitly, but legacy writers (hooks, older branches, tests) may only
-- touch tmux_window on INSERT. Keep those rows honest without making any
-- runtime path read the old column as a provider handle. Explicit
-- instance_ref writes always win.
CREATE OR REPLACE FUNCTION agents_derive_instance_ref()
RETURNS TRIGGER LANGUAGE plpgsql AS $$
BEGIN
    IF NEW.instance_ref = '' AND NEW.tmux_window IS NOT NULL AND NEW.tmux_window <> '' THEN
        NEW.instance_ref := CASE
            WHEN NEW.tmux_window ~ '^@[0-9]+$' THEN 'tmux:' || NEW.tmux_window
            WHEN COALESCE(NEW.runner_type, '') = 'vm' THEN 'firecracker:' || NEW.tmux_window
            ELSE 'tmux:' || NEW.tmux_window
        END;
    END IF;
    RETURN NEW;
END;
$$;

DROP TRIGGER IF EXISTS agents_derive_instance_ref ON agents;
CREATE TRIGGER agents_derive_instance_ref
    BEFORE INSERT ON agents
    FOR EACH ROW
    EXECUTE FUNCTION agents_derive_instance_ref();

CREATE INDEX IF NOT EXISTS idx_agents_instance_ref
    ON agents (instance_ref)
    WHERE instance_ref <> '';
