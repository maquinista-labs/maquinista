-- PR-link drain (MAQ-329): a pr-link writeback the board hard-rejects forever
-- must not retry every 10 s sync tick. An archived card answers
-- "Entity not found: Issue" on every mutation while issue(id:) still resolves
-- it (readable, not writable) — MAQ-269's row retried for ~2 days (~17k
-- journal lines). pr_url_sync_failed records the URL the provider permanently
-- refused (card archived or deleted at write time), draining the row for that
-- URL exactly like pr_url_synced drains success; a DIFFERENT pr_url later
-- still selects fresh.

ALTER TABLE ticket_issue_map ADD COLUMN IF NOT EXISTS pr_url_sync_failed TEXT;

COMMENT ON COLUMN ticket_issue_map.pr_url_sync_failed IS
  'Last pr_url permanently rejected by the ticket system (archived/deleted card) — writeback drained, never retried for this URL.';
