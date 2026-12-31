-- 080_native_board.sql
--
-- TB-01 (MAQ-505, ADR-0034): the native task board substrate.
--
-- The human board is becoming Postgres-backed behind the existing
-- TicketProvider seam. This migration lands only the storage layer: projects
-- (key allocation), cards (issues), their dependency edges, comments and the
-- append-only activity feed. The native provider and the Linear importer are
-- later TB cards; no task rows, ticket_issue_map rows or execution state are
-- touched here.
--
-- Key identity is one sequence per project: issues.key is the immutable human
-- key ("MAQ-501") and a non-transactional per-project sequence allocates the
-- number, so a failed insert can never reuse it. projects.next_issue_number
-- mirrors the next number for the importer (TB-07), which advances it to
-- max(imported seq)+1; the seed below starts at 1 so a fresh native board can
-- mint MAQ-1 immediately.
--
-- Board states are the provider-level column vocabulary from ADR-0034 D2,
-- not a second task state machine. tasks.status remains the execution truth.

CREATE TABLE IF NOT EXISTS projects (
    id                TEXT        PRIMARY KEY,
    key               TEXT        NOT NULL UNIQUE
        CHECK (key ~ '^[A-Z][A-Z0-9]*$'),
    name              TEXT        NOT NULL,
    next_issue_number BIGINT      NOT NULL DEFAULT 1 CHECK (next_issue_number >= 1),
    created_at        TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    archived_at       TIMESTAMPTZ
);

COMMENT ON TABLE projects IS
  'TB-01/ADR-0034 native board projects. key is the human key prefix (MAQ); next_issue_number mirrors the next number for the importer, while the non-transactional per-project sequence is the live allocator so a failed insert never reuses a key.';

-- Key allocation uses a per-project sequence named from the project id. A
-- sequence's nextval is deliberately NOT transactional: rolling back the card
-- insert that consumed the number still burns it, matching TB-01's "never
-- reuse after a failed insert". projects.next_issue_number tracks the next
-- number for the TB-07 importer, which may advance it past the sequence; the
-- allocator moves the sequence forward to that value before minting.
CREATE OR REPLACE FUNCTION project_issue_seq_name(projectID TEXT)
RETURNS TEXT LANGUAGE sql IMMUTABLE AS $$
    SELECT 'issue_seq_' || md5(projectID);
$$;

CREATE OR REPLACE FUNCTION projects_ensure_issue_seq()
RETURNS TRIGGER LANGUAGE plpgsql AS $$
BEGIN
    EXECUTE format('CREATE SEQUENCE IF NOT EXISTS %I START WITH %s',
                   project_issue_seq_name(NEW.id), NEW.next_issue_number);
    RETURN NEW;
END;
$$;

DROP TRIGGER IF EXISTS projects_ensure_issue_seq ON projects;
CREATE TRIGGER projects_ensure_issue_seq
    AFTER INSERT ON projects
    FOR EACH ROW
    EXECUTE FUNCTION projects_ensure_issue_seq();

CREATE OR REPLACE FUNCTION allocate_issue_number(p_project_id TEXT)
RETURNS TABLE(project_key TEXT, issue_number BIGINT)
LANGUAGE plpgsql AS $$
DECLARE
    v_key  TEXT;
    v_next BIGINT;
    v_seq  TEXT;
    v_last BIGINT;
BEGIN
    SELECT p.key, p.next_issue_number INTO v_key, v_next
      FROM projects p
     WHERE p.id = p_project_id
       FOR UPDATE;
    IF NOT FOUND THEN
        RETURN;
    END IF;

    v_seq := project_issue_seq_name(p_project_id);
    IF to_regclass(v_seq) IS NULL THEN
        EXECUTE format('CREATE SEQUENCE %I START WITH %s', v_seq, v_next);
    END IF;

    -- Never rewind a sequence that is ahead because failed inserts burned
    -- numbers; only catch up when the importer advanced the counter.
    EXECUTE format('SELECT last_value FROM %I', v_seq) INTO v_last;
    IF v_last < v_next - 1 THEN
        PERFORM setval(v_seq::regclass, v_next - 1, true);
    END IF;

    project_key := v_key;
    issue_number := nextval(v_seq::regclass);
    UPDATE projects
       SET next_issue_number = issue_number + 1
     WHERE id = p_project_id;
    RETURN NEXT;
END;
$$;

CREATE TABLE IF NOT EXISTS issues (
    id          TEXT        PRIMARY KEY,
    project_id  TEXT        NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
    key         TEXT        NOT NULL
        CHECK (key ~ '^[A-Z][A-Z0-9]*-[1-9][0-9]*$'),
    title       TEXT        NOT NULL,
    description TEXT        NOT NULL DEFAULT '',
    state       TEXT        NOT NULL DEFAULT 'Backlog'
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
    priority    SMALLINT    NOT NULL DEFAULT 0 CHECK (priority BETWEEN 0 AND 4),
    labels      TEXT[]      NOT NULL DEFAULT '{}',
    url         TEXT,
    created_by  TEXT,
    created_at  TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at  TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    archived_at TIMESTAMPTZ,
    UNIQUE (project_id, key)
);

COMMENT ON TABLE issues IS
  'TB-01/ADR-0034 native cards. A card can exist before any task (Backlog/Todo); when claimed it keeps this row and gains the tasks/ticket_issue_map rows. state is the canonical board lane, never tasks.status. id is TEXT to match ticket_issue_map.issue_id and to preserve imported source ids.';

-- Seam reads: project lane scans (intake/backlog/board snapshots).
CREATE INDEX IF NOT EXISTS idx_issues_project_state
    ON issues (project_id, state);
CREATE INDEX IF NOT EXISTS idx_issues_project_state_priority
    ON issues (project_id, state, priority DESC, created_at ASC);

-- Label filters (pipeline/heal/operator/repo:*).
CREATE INDEX IF NOT EXISTS idx_issues_labels
    ON issues USING GIN (labels);

-- Archived-at partial indexes (TB-03 IssueArchivalProbe / TB-07 import).
CREATE INDEX IF NOT EXISTS idx_issues_project_archived
    ON issues (project_id, archived_at)
    WHERE archived_at IS NOT NULL;
CREATE INDEX IF NOT EXISTS idx_projects_archived
    ON projects (archived_at)
    WHERE archived_at IS NOT NULL;

-- updated_at follows the task bridge's no-op semantics: only a real field
-- change bumps it. A retry that writes the same values must not make a card
-- look freshly edited.
CREATE OR REPLACE FUNCTION issues_touch_updated_at()
RETURNS TRIGGER LANGUAGE plpgsql AS $$
BEGIN
    IF NEW.project_id  IS DISTINCT FROM OLD.project_id
       OR NEW.key      IS DISTINCT FROM OLD.key
       OR NEW.title    IS DISTINCT FROM OLD.title
       OR NEW.description IS DISTINCT FROM OLD.description
       OR NEW.priority IS DISTINCT FROM OLD.priority
       OR NEW.labels   IS DISTINCT FROM OLD.labels
       OR NEW.state    IS DISTINCT FROM OLD.state
       OR NEW.url      IS DISTINCT FROM OLD.url
       OR NEW.created_by IS DISTINCT FROM OLD.created_by
       OR NEW.archived_at IS DISTINCT FROM OLD.archived_at THEN
        NEW.updated_at := NOW();
    END IF;
    RETURN NEW;
END;
$$;

DROP TRIGGER IF EXISTS issues_touch_updated_at ON issues;
CREATE TRIGGER issues_touch_updated_at
    BEFORE UPDATE ON issues
    FOR EACH ROW
    EXECUTE FUNCTION issues_touch_updated_at();

-- A card key is immutable; the importer preserves source keys and the
-- allocator owns new ones. Moving a card between projects would invalidate
-- its key prefix, so project_id is immutable too.
CREATE OR REPLACE FUNCTION issues_key_immutable()
RETURNS TRIGGER LANGUAGE plpgsql AS $$
BEGIN
    IF NEW.key IS DISTINCT FROM OLD.key THEN
        RAISE EXCEPTION 'issues.key is immutable';
    END IF;
    IF NEW.project_id IS DISTINCT FROM OLD.project_id THEN
        RAISE EXCEPTION 'issues.project_id is immutable';
    END IF;
    RETURN NEW;
END;
$$;

DROP TRIGGER IF EXISTS issues_key_immutable ON issues;
CREATE TRIGGER issues_key_immutable
    BEFORE UPDATE ON issues
    FOR EACH ROW
    EXECUTE FUNCTION issues_key_immutable();

CREATE TABLE IF NOT EXISTS issue_relations (
    blocker_id TEXT        NOT NULL REFERENCES issues(id) ON DELETE CASCADE,
    blocked_id TEXT        NOT NULL REFERENCES issues(id) ON DELETE CASCADE,
    relation   TEXT        NOT NULL DEFAULT 'blocks' CHECK (relation = 'blocks'),
    created_by TEXT,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    PRIMARY KEY (blocker_id, blocked_id),
    CHECK (blocker_id <> blocked_id)
);

COMMENT ON TABLE issue_relations IS
  'TB-01/ADR-0034 native blocks edges: blocker_id blocks blocked_id. This is the substrate for IssueRelations.BlockedBy (ADR-0033 parity); cycles are allowed here and detected by the core, not silently dropped.';

CREATE INDEX IF NOT EXISTS idx_issue_relations_blocked
    ON issue_relations (blocked_id, blocker_id);

CREATE TABLE IF NOT EXISTS issue_comments (
    id         TEXT        PRIMARY KEY,
    issue_id   TEXT        NOT NULL REFERENCES issues(id) ON DELETE CASCADE,
    author     TEXT        NOT NULL,
    body       TEXT        NOT NULL,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

COMMENT ON TABLE issue_comments IS
  'TB-01/ADR-0034 card comment feed. id is TEXT so imported Linear comment ids can be preserved verbatim; engine observations/links and operator comments share this table. body is never rewritten mid-flight.';

CREATE INDEX IF NOT EXISTS idx_issue_comments_issue_created
    ON issue_comments (issue_id, created_at);

CREATE TABLE IF NOT EXISTS issue_events (
    id         BIGSERIAL   PRIMARY KEY,
    issue_id   TEXT        NOT NULL REFERENCES issues(id) ON DELETE CASCADE,
    actor      TEXT        NOT NULL DEFAULT 'system',
    kind       TEXT        NOT NULL
        CHECK (kind IN (
            'created', 'state', 'priority', 'labels',
            'edit', 'relation', 'comment'
        )),
    before     JSONB,
    after      JSONB,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

COMMENT ON TABLE issue_events IS
  'TB-01/ADR-0034 append-only board activity feed (UI + audit). before/after carry the changed payload; rows cascade with the card. Writes are trigger-enforced so a direct SQL mutation cannot bypass the audit trail.';

CREATE INDEX IF NOT EXISTS idx_issue_events_issue_created
    ON issue_events (issue_id, created_at DESC);

-- Append-only: no UPDATE path. A direct DELETE is refused while the parent
-- card still exists; DELETE is reserved for the FK cascade, which runs after
-- the issues row is gone.
CREATE OR REPLACE FUNCTION issue_events_append_only()
RETURNS TRIGGER LANGUAGE plpgsql AS $$
BEGIN
    IF TG_OP = 'UPDATE' THEN
        RAISE EXCEPTION 'issue_events is append-only';
    END IF;
    IF TG_OP = 'DELETE' THEN
        IF EXISTS (SELECT 1 FROM issues WHERE id = OLD.issue_id) THEN
            RAISE EXCEPTION 'issue_events is append-only (delete the card instead)';
        END IF;
        RETURN OLD;
    END IF;
    RETURN OLD;
END;
$$;

DROP TRIGGER IF EXISTS issue_events_append_only ON issue_events;
CREATE TRIGGER issue_events_append_only
    BEFORE UPDATE OR DELETE ON issue_events
    FOR EACH ROW
    EXECUTE FUNCTION issue_events_append_only();

-- Event writers. The actor comes from a transaction-local setting written by
-- the native write helpers; direct SQL falls back to 'system'. This keeps the
-- audit durable even if a caller forgets the helper, while still letting the
-- helper stamp engine/operator/importer without widening the issues table.
CREATE OR REPLACE FUNCTION issue_events_actor()
RETURNS TEXT LANGUAGE sql STABLE AS $$
    SELECT COALESCE(NULLIF(current_setting('maquinista.actor', true), ''), 'system');
$$;

CREATE OR REPLACE FUNCTION issues_event_created()
RETURNS TRIGGER LANGUAGE plpgsql AS $$
BEGIN
    INSERT INTO issue_events (issue_id, actor, kind, before, after)
    VALUES (
        NEW.id,
        COALESCE(NULLIF(NEW.created_by, ''), issue_events_actor()),
        'created',
        NULL,
        to_jsonb(NEW)
    );
    RETURN NEW;
END;
$$;

DROP TRIGGER IF EXISTS issues_event_created ON issues;
CREATE TRIGGER issues_event_created
    AFTER INSERT ON issues
    FOR EACH ROW
    EXECUTE FUNCTION issues_event_created();

CREATE OR REPLACE FUNCTION issues_event_updated()
RETURNS TRIGGER LANGUAGE plpgsql AS $$
DECLARE
    v_kind TEXT;
BEGIN
    IF NEW.state IS DISTINCT FROM OLD.state THEN
        v_kind := 'state';
    ELSIF NEW.priority IS DISTINCT FROM OLD.priority THEN
        v_kind := 'priority';
    ELSIF NEW.labels IS DISTINCT FROM OLD.labels THEN
        v_kind := 'labels';
    ELSIF NEW.title IS DISTINCT FROM OLD.title
       OR NEW.description IS DISTINCT FROM OLD.description
       OR NEW.url IS DISTINCT FROM OLD.url
       OR NEW.archived_at IS DISTINCT FROM OLD.archived_at THEN
        v_kind := 'edit';
    ELSE
        RETURN NEW;
    END IF;

    INSERT INTO issue_events (issue_id, actor, kind, before, after)
    VALUES (
        NEW.id,
        issue_events_actor(),
        v_kind,
        jsonb_build_object(
            'title', OLD.title,
            'description', OLD.description,
            'state', OLD.state,
            'priority', OLD.priority,
            'labels', OLD.labels,
            'url', OLD.url,
            'archived_at', OLD.archived_at
        ),
        jsonb_build_object(
            'title', NEW.title,
            'description', NEW.description,
            'state', NEW.state,
            'priority', NEW.priority,
            'labels', NEW.labels,
            'url', NEW.url,
            'archived_at', NEW.archived_at
        )
    );
    RETURN NEW;
END;
$$;

DROP TRIGGER IF EXISTS issues_event_updated ON issues;
CREATE TRIGGER issues_event_updated
    AFTER UPDATE ON issues
    FOR EACH ROW
    EXECUTE FUNCTION issues_event_updated();

CREATE OR REPLACE FUNCTION issue_relations_event()
RETURNS TRIGGER LANGUAGE plpgsql AS $$
DECLARE
    v_actor TEXT;
BEGIN
    IF TG_OP = 'INSERT' THEN
        v_actor := COALESCE(NULLIF(current_setting('maquinista.actor', true), ''),
                            NULLIF(NEW.created_by, ''), 'system');
        INSERT INTO issue_events (issue_id, actor, kind, before, after)
        VALUES (
            NEW.blocked_id,
            v_actor,
            'relation',
            NULL,
            jsonb_build_object(
                'blocker_id', NEW.blocker_id,
                'blocked_id', NEW.blocked_id,
                'relation', NEW.relation
            )
        );
        RETURN NEW;
    END IF;

    -- Deleting a card cascades its relations; only keep an event when the
    -- dependent card still exists (a direct edge removal).
    IF EXISTS (SELECT 1 FROM issues WHERE id = OLD.blocked_id) THEN
        v_actor := COALESCE(NULLIF(current_setting('maquinista.actor', true), ''),
                            NULLIF(OLD.created_by, ''), 'system');
        INSERT INTO issue_events (issue_id, actor, kind, before, after)
        VALUES (
            OLD.blocked_id,
            v_actor,
            'relation',
            jsonb_build_object(
                'blocker_id', OLD.blocker_id,
                'blocked_id', OLD.blocked_id,
                'relation', OLD.relation
            ),
            NULL
        );
    END IF;
    RETURN OLD;
END;
$$;

DROP TRIGGER IF EXISTS issue_relations_event ON issue_relations;
CREATE TRIGGER issue_relations_event
    AFTER INSERT OR DELETE ON issue_relations
    FOR EACH ROW
    EXECUTE FUNCTION issue_relations_event();

CREATE OR REPLACE FUNCTION issue_comments_event()
RETURNS TRIGGER LANGUAGE plpgsql AS $$
BEGIN
    INSERT INTO issue_events (issue_id, actor, kind, before, after)
    VALUES (
        NEW.issue_id,
        COALESCE(NULLIF(current_setting('maquinista.actor', true), ''),
                 NULLIF(NEW.author, ''), 'system'),
        'comment',
        NULL,
        jsonb_build_object(
            'comment_id', NEW.id,
            'author', NEW.author,
            'body', NEW.body
        )
    );
    RETURN NEW;
END;
$$;

DROP TRIGGER IF EXISTS issue_comments_event ON issue_comments;
CREATE TRIGGER issue_comments_event
    AFTER INSERT ON issue_comments
    FOR EACH ROW
    EXECUTE FUNCTION issue_comments_event();

-- The house project. next_issue_number deliberately starts at 1; TB-07's
-- importer advances it to max(imported seq)+1 at cutover.
INSERT INTO projects (id, key, name, next_issue_number)
VALUES ('maq', 'MAQ', 'Maquinista', 1)
ON CONFLICT DO NOTHING;

-- Reapply-safe backfill: every project, including one that existed before
-- this file was re-run, gets its allocator sequence. CREATE SEQUENCE IF NOT
-- EXISTS leaves an advanced sequence untouched.
DO $$
DECLARE
    r RECORD;
BEGIN
    FOR r IN SELECT id, next_issue_number FROM projects LOOP
        EXECUTE format('CREATE SEQUENCE IF NOT EXISTS %I START WITH %s',
                       project_issue_seq_name(r.id), r.next_issue_number);
    END LOOP;
END;
$$;
