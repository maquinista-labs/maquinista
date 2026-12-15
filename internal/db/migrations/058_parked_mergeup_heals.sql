-- 058_parked_mergeup_heals.sql
--
-- MAQ-364: a parked branch is frozen while the card sits in
-- pending_approval. The old MAQ-42 dispatch-tick heal kept folding main into
-- parked branches minute after minute with nobody asking. The only heal left
-- is the explicit "accept current head" approval, which rematerializes the
-- branch exactly once before flipping the task to ready_to_merge.
--
-- This counter makes those explicit heals observable per task. It is
-- deliberately separate from merge_queue.mergeup_attempts, which counts
-- FAILED attempts of the gate/conflict leg — a heal is a successful
-- rematerialization, not a budget unit.

ALTER TABLE tasks ADD COLUMN IF NOT EXISTS parked_mergeup_heals INT NOT NULL DEFAULT 0;

COMMENT ON COLUMN tasks.parked_mergeup_heals IS
  'Successful parked-branch rematerializations done by the explicit approve-head decision (MAQ-364).';
