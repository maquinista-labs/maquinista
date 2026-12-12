-- 056_agent_vm_sizing.sql
--
-- MAQ-292: per-agent VM sizing. The fleet default (2 vCPU / 512 MiB) was
-- applied to every Firecracker boot; light sessions should be able to run
-- smaller and heavy sessions larger without changing the deployment default.
--
-- The sizing hints live on the agent spec (soul_templates -> agent_souls) so
-- they follow the same clone-at-spawn lifecycle as the rest of an agent's
-- identity. 0 means "unset / use the backend default" — deliberately not NOT
-- NULL with a magic negative value, so existing rows keep the current shape.
--
-- No backfill flips the default: 256 MiB viability is a measurement task, not
-- a migration side effect. Operators opt in per agent or per template.

ALTER TABLE soul_templates ADD COLUMN IF NOT EXISTS vcpus   INTEGER NOT NULL DEFAULT 0;
ALTER TABLE soul_templates ADD COLUMN IF NOT EXISTS mem_mib INTEGER NOT NULL DEFAULT 0;
ALTER TABLE agent_souls   ADD COLUMN IF NOT EXISTS vcpus   INTEGER NOT NULL DEFAULT 0;
ALTER TABLE agent_souls   ADD COLUMN IF NOT EXISTS mem_mib INTEGER NOT NULL DEFAULT 0;

-- A negative shape is a configuration bug: fail the write instead of silently
-- booting the default or asking Firecracker for nonsense.
DO $$
BEGIN
    IF NOT EXISTS (
        SELECT 1 FROM pg_constraint WHERE conname = 'soul_templates_vm_sizing_nonnegative'
    ) THEN
        ALTER TABLE soul_templates
            ADD CONSTRAINT soul_templates_vm_sizing_nonnegative
            CHECK (vcpus >= 0 AND mem_mib >= 0);
    END IF;
    IF NOT EXISTS (
        SELECT 1 FROM pg_constraint WHERE conname = 'agent_souls_vm_sizing_nonnegative'
    ) THEN
        ALTER TABLE agent_souls
            ADD CONSTRAINT agent_souls_vm_sizing_nonnegative
            CHECK (vcpus >= 0 AND mem_mib >= 0);
    END IF;
END $$;
