-- Migration 069: record the review round a reviewer leg was spawned against.
--
-- Prompt heal used to compare only against tasks.review_rounds. When the task
-- round moved on (or an old conflicted prompt row survived a respawn), the
-- heal kept looking for a prompt the live leg could never receive and never
-- escalated. The reviewer row is the source of truth for the round that leg
-- belongs to; NULL is the pre-migration fallback (tasks.review_rounds).
ALTER TABLE agents ADD COLUMN IF NOT EXISTS spawned_round INTEGER;

COMMENT ON COLUMN agents.spawned_round IS
  'review round this reviewer leg was spawned against; NULL = legacy/unknown (MAQ-462)';
