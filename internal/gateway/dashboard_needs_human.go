package gateway

// dashNeedsHumanSourceCTE is the single source of truth for "what does the
// human owe the machine". Both the Fleet Pulse needs_human tile and the
// Operator page read it, so the pill and the page it deep-links to can never
// disagree again (MAQ-477).
//
// Sources, deduplicated by ticket identity:
//   - pending_approval tasks (the same set the pipeline parks for a human),
//   - open operator_cards, with or without a filed board issue,
//   - active operator_queue_state rows (the watcher mirror the Operator page
//     originally rendered).
//
// A parked task, its operator card, and its queue row are one decision: all
// three resolve to the same `issue:<id>` key. A card without a board issue
// keeps its own `card:<id>` key; a task without a ticket mapping keeps
// `task:<id>`. The queue row wins the representative-row tie (priority 0),
// then cards, then bare tasks, so the page renders the richest available
// identity without inflating the count.
//
// Snoozed tasks (MAQ-445 / MAQ-071) are deferred by design and stay out of
// both surfaces, matching the Operator page's long-standing snooze filter.
// The left join on the queue arm lets a snoozed task suppress its own queue
// row until the deferral expires; pending_approval tasks are filtered at
// their source, so the snippet is only needed once.
const dashNeedsHumanSourceCTE = `
WITH needs_human_sources AS (
	SELECT
		'task'::text AS source,
		2 AS priority,
		CASE WHEN NULLIF(m.issue_id, '') IS NOT NULL
		     THEN 'issue:' || m.issue_id
		     ELSE 'task:' || t.id END AS dedup_key,
		'task:' || t.id AS subject_id,
		CASE WHEN NULLIF(m.issue_id, '') IS NOT NULL
		     THEN m.issue_id
		     ELSE 'task:' || t.id END AS issue_id,
		COALESCE(NULLIF(m.issue_key, ''), t.id) AS issue_key,
		COALESCE(NULLIF(t.title, ''), t.id) AS title,
		'/tasks/' || t.id AS url,
		t.status AS board_state,
		t.status_since AS queued_at,
		t.status_since AS last_event_at,
		'pending approval'::text AS last_event,
		FALSE AS pipeline_label
	FROM tasks t
	LEFT JOIN ticket_issue_map m ON m.task_id = t.id
	WHERE t.status = 'pending_approval'
	  AND (t.operator_snoozed_until IS NULL OR t.operator_snoozed_until <= NOW())
	UNION ALL
	SELECT
		'card'::text AS source,
		1 AS priority,
		CASE WHEN NULLIF(oc.issue_id, '') IS NOT NULL
		     THEN 'issue:' || oc.issue_id
		     ELSE 'card:' || oc.id END AS dedup_key,
		'card:' || oc.id AS subject_id,
		CASE WHEN NULLIF(oc.issue_id, '') IS NOT NULL
		     THEN oc.issue_id
		     ELSE 'card:' || oc.id END AS issue_id,
		CASE WHEN NULLIF(oc.issue_id, '') IS NOT NULL
		     THEN COALESCE(NULLIF(oc.issue_key, ''), oc.issue_id)
		     ELSE 'card:' || oc.id END AS issue_key,
		oc.kind || ' · ' || COALESCE(NULLIF(oc.issue_key, ''), oc.dedup_key) AS title,
		COALESCE(oc.issue_url, '') AS url,
		'open'::text AS board_state,
		oc.created_at AS queued_at,
		oc.created_at AS last_event_at,
		'card open'::text AS last_event,
		FALSE AS pipeline_label
	FROM operator_cards oc
	WHERE oc.status = 'open'
	UNION ALL
	SELECT
		'queue'::text AS source,
		0 AS priority,
		'issue:' || q.issue_id AS dedup_key,
		q.issue_id AS subject_id,
		q.issue_id AS issue_id,
		COALESCE(NULLIF(q.issue_key, ''), q.issue_id) AS issue_key,
		q.title AS title,
		q.url AS url,
		q.board_state AS board_state,
		COALESCE(q.queued_at, q.entry_announced_at, q.last_seen_at) AS queued_at,
		GREATEST(
			COALESCE(q.queued_at, q.entry_announced_at, q.last_seen_at),
			COALESCE(q.entry_announced_at, q.queued_at, q.last_seen_at),
			COALESCE(q.last_ping_at, q.queued_at, q.entry_announced_at, q.last_seen_at)
		) AS last_event_at,
		CASE
			WHEN q.last_ping_at IS NOT NULL
			 AND q.last_ping_at >= COALESCE(
			       GREATEST(q.queued_at, q.entry_announced_at),
			       q.last_ping_at
			     )
			THEN 'aging re-ping'
			WHEN q.entry_announced_at IS NOT NULL
			 AND (q.queued_at IS NULL OR q.entry_announced_at >= q.queued_at)
			THEN 'queue-entry'
			WHEN q.queued_at IS NOT NULL
			THEN 'queue-entry'
			ELSE 'observed'
		END AS last_event,
		q.pipeline_label AS pipeline_label
	FROM operator_queue_state q
	LEFT JOIN ticket_issue_map m ON m.issue_id = q.issue_id
	LEFT JOIN tasks t ON t.id = m.task_id
	WHERE q.operator_label = TRUE
	  AND q.active = TRUE
	  AND q.closed_at IS NULL
	  AND (t.operator_snoozed_until IS NULL OR t.operator_snoozed_until <= NOW())
), needs_human AS (
	SELECT DISTINCT ON (dedup_key) *
	FROM needs_human_sources
	ORDER BY dedup_key, priority ASC, queued_at ASC, subject_id ASC
)
`
