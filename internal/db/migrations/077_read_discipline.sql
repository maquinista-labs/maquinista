-- 077_read_discipline.sql — MAQ-495
--
-- Guest/bash output is now capped (guestagent exec channel + the pi
-- read-discipline extension baked by scripts/mkrootfs.sh), but the cap is a
-- safety net, not a substitute for asking for less. Append the shared read
-- discipline to every soul template and existing agent clone so the prompt
-- itself carries the rule on both substrates (tmux souls via `soul render`,
-- guest pi via the extension's system-prompt injection).
--
-- Idempotent: the WHERE clause keys on the marker, so a re-applied migration
-- never stacks the block twice.

DO $$
DECLARE
    block text := E'\n- Read discipline (MAQ-495):\n' ||
        E'  - Search before reading: run `rg -n ''<pattern>'' <path>` (or `grep -n`) first, then read only the line ranges around hits (`read` with offset/limit, or `sed -n ''<start>,<end>p'' <file>`). Never dump a whole file with sed, cat, or a full-range read.\n' ||
        E'  - Never run `--help` on a long-running daemon or service; read the checked-in docs/source instead.\n' ||
        E'  - Never sweep the filesystem (`find /`) or list huge system trees (`ls /usr/bin`); scope every search to the repository or the exact path you need.\n' ||
        E'  - Tool output is capped to its first and last 4 KiB. If a result is truncated, narrow the command; do not re-run the same dump with a wider range.';
BEGIN
    UPDATE soul_templates
       SET core_truths = COALESCE(core_truths, '') || block
     WHERE COALESCE(core_truths, '') NOT LIKE '%Read discipline (MAQ-495)%';

    UPDATE agent_souls
       SET core_truths = COALESCE(core_truths, '') || block
     WHERE COALESCE(core_truths, '') NOT LIKE '%Read discipline (MAQ-495)%';
END $$;
