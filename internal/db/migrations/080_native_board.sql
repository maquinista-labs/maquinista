-- 080_native_board.sql
--
-- TB-01 (MAQ-505, ADR-0034): the native task board substrate.
--
-- The human board is becoming Postgres-backed behind the existing
-- TicketProvider seam. This migration lands only the storage layer: accounts
-- and projects (key allocation), cards (board_issues), their dependency
-- edges, comments and the append-only activity feed. The domain package
-- (internal/board), the native provider and the Linear importer are later TB
-- cards; no task rows, ticket_issue_map rows or execution state are touched
-- here.
--
-- Key identity is one counter per project: board_issues.key is the immutable
-- human key ("MAQ-501") and projects.next_seq is the allocator. The importer
-- (TB-06) advances next_seq to max(imported seq)+1; the seed below starts at
-- 1 so a fresh native board can mint MAQ-1 immediately.
--
-- Board states are the provider-level column vocabulary from ADR-0034 D2,
-- not a second task state machine. tasks.status remains the execution truth.

CREATE TABLE IF NOT EXISTS accounts (
    id         TEXT        PRIMARY KEY,
    name       TEXT        NOT NULL,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

COMMENT ON TABLE accounts IS
  'TB-01/ADR-0034 board ownership grouping. The house account is seeded by 080; external tenants bind later (brisar lane, ADR-0014).';

CREATE TABLE IF NOT EXISTS projects (
    id          TEXT        PRIMARY KEY,
    account_id  TEXT        NOT NULL REFERENCES accounts(id) ON DELETE RESTRICT,
    name        TEXT        NOT NULL,
    key_prefix  TEXT        NOT NULL UNIQUE,
    next_seq    BIGINT      NOT NULL DEFAULT 1 CHECK (next_seq >= 1),
    description TEXT        NOT NULL DEFAULT '',
    created_at  TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

COMMENT ON TABLE projects IS
  'TB-01/ADR-0034 native board projects. key_prefix is the human key prefix (MAQ); next_seq is the per-project allocator used by internal/board key minting.';

CREATE TABLE IF NOT EXISTS board_issues (
    id         UUID        PRIMARY KEY DEFAULT gen_random_uuid(),
    project_id TEXT        NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
    seq        BIGINT      NOT NULL DEFAULT 0,
    key        TEXT        NOT NULL,
    title      TEXT        NOT NULL,
    body_md    TEXT        NOT NULL DEFAULT '',
    priority   INTEGER     NOT NULL DEFAULT 0 CHECK (priority BETWEEN 0 AND 4),
    labels     TEXT[]      NOT NULL DEFAULT '{}',
    state      TEXT        NOT NULL DEFAULT 'Backlog'
        CHECK (state IN (
            'Backlog',
            'Todo',
            'In Progress',
            'In Review',
            'Changes Requested',
            'Needs Human',
            'Ready to Merge',
            'Done',
            'Canceled'
        )),
    assignee   TEXT,
    created_by TEXT,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

COMMENT ON TABLE board_issues IS
  'TB-01/ADR-0034 native cards. A card can exist before any task (Backlog/Todo); when claimed it keeps this row and gains the tasks/ticket_issue_map rows. state is the canonical board lane, never tasks.status.';

-- A card key is globally unique, matching the existing MAQ-n identity.
CREATE UNIQUE INDEX IF NOT EXISTS idx_board_issues_key
    ON board_issues (key);

-- Seam reads: project lane scans (intake/backlog/board snapshots).
CREATE INDEX IF NOT EXISTS idx_board_issues_project_state
    ON board_issues (project_id, state);
CREATE INDEX IF NOT EXISTS idx_board_issues_project_state_priority
    ON board_issues (project_id, state, priority DESC, created_at ASC);

-- Label filters (pipeline/heal/operator/repo:*).
CREATE INDEX IF NOT EXISTS idx_board_issues_labels
    ON board_issues USING GIN (labels);

-- seq is 0 for rows that have not been allocated a key yet; imported rows
-- and key-minted rows get the real sequence. Keep the allocator invariant
-- without rejecting transient/default rows.
CREATE UNIQUE INDEX IF NOT EXISTS idx_board_issues_project_seq
    ON board_issues (project_id, seq)
    WHERE seq > 0;

-- updated_at follows the task bridge's no-op semantics: only a real field
-- change bumps it. A retry that writes the same values must not make a card
-- look freshly edited.
CREATE OR REPLACE FUNCTION board_issues_touch_updated_at()
RETURNS TRIGGER LANGUAGE plpgsql AS $$
BEGIN
    IF NEW.project_id  IS DISTINCT FROM OLD.project_id
       OR NEW.seq      IS DISTINCT FROM OLD.seq
       OR NEW.key      IS DISTINCT FROM OLD.key
       OR NEW.title    IS DISTINCT FROM OLD.title
       OR NEW.body_md  IS DISTINCT FROM OLD.body_md
       OR NEW.priority IS DISTINCT FROM OLD.priority
       OR NEW.labels   IS DISTINCT FROM OLD.labels
       OR NEW.state    IS DISTINCT FROM OLD.state
       OR NEW.assignee IS DISTINCT FROM OLD.assignee
       OR NEW.created_by IS DISTINCT FROM OLD.created_by THEN
        NEW.updated_at := NOW();
    END IF;
    RETURN NEW;
END;
$$;

DROP TRIGGER IF EXISTS board_issues_touch_updated_at ON board_issues;
CREATE TRIGGER board_issues_touch_updated_at
    BEFORE UPDATE ON board_issues
    FOR EACH ROW
    EXECUTE FUNCTION board_issues_touch_updated_at();

CREATE TABLE IF NOT EXISTS board_issue_deps (
    issue_id   UUID        NOT NULL REFERENCES board_issues(id) ON DELETE CASCADE,
    depends_on UUID        NOT NULL REFERENCES board_issues(id) ON DELETE CASCADE,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    PRIMARY KEY (issue_id, depends_on),
    CHECK (issue_id <> depends_on)
);

COMMENT ON TABLE board_issue_deps IS
  'TB-01/ADR-0034 native blocks edges: issue_id depends on depends_on. This is the substrate for IssueRelations.BlockedBy (ADR-0033 parity); cycles are allowed here and detected by the core, not silently dropped.';

CREATE INDEX IF NOT EXISTS idx_board_issue_deps_depends_on
    ON board_issue_deps (depends_on, issue_id);

CREATE TABLE IF NOT EXISTS board_comments (
    id          UUID        PRIMARY KEY DEFAULT gen_random_uuid(),
    issue_id    UUID        NOT NULL REFERENCES board_issues(id) ON DELETE CASCADE,
    author      TEXT        NOT NULL,
    author_kind TEXT        NOT NULL DEFAULT 'human'
        CHECK (author_kind IN ('human', 'agent', 'system')),
    body_md     TEXT        NOT NULL,
    created_at  TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

COMMENT ON TABLE board_comments IS
  'TB-01/ADR-0034 card comment feed. Engine observations/links and operator comments share this table; body_md is never rewritten mid-flight.';

CREATE INDEX IF NOT EXISTS idx_board_comments_issue_created
    ON board_comments (issue_id, created_at);

CREATE TABLE IF NOT EXISTS board_events (
    id         BIGSERIAL   PRIMARY KEY,
    issue_id   UUID        NOT NULL REFERENCES board_issues(id) ON DELETE CASCADE,
    kind       TEXT        NOT NULL DEFAULT 'state'
        CHECK (kind IN (
            'created', 'state', 'priority', 'label', 'labels',
            'assignee', 'comment', 'link', 'edit', 'relation', 'dependency'
        )),
    detail     JSONB       NOT NULL DEFAULT '{}'::jsonb,
    actor      TEXT        NOT NULL DEFAULT 'system',
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

COMMENT ON TABLE board_events IS
  'TB-01/ADR-0034 append-only board activity feed (UI + audit). kind/detail carry the from/to payload; rows cascade with the card.';

CREATE INDEX IF NOT EXISTS idx_board_events_issue_created
    ON board_events (issue_id, created_at DESC);

-- The house account owns the maq project. next_seq deliberately starts at 1;
-- TB-06's importer advances it to max(imported seq)+1 at cutover.
INSERT INTO accounts (id, name)
VALUES ('house', 'House')
ON CONFLICT DO NOTHING;

INSERT INTO projects (id, account_id, name, key_prefix, next_seq, description)
VALUES ('maq', 'house', 'Maquinista', 'MAQ', 1, 'Maquinista native task board')
ON CONFLICT DO NOTHING;
