-- Migration 0076: record the serving MODEL and the SESSION on every
-- events-journal row.
--
-- bd_events_journal rows say what changed, in what order, and (since 0066)
-- which actor made the change. An actor is an address: it names a seat or a
-- person, and the same actor is served by different models over time and runs
-- many sessions. A consumer that asks "which model wrote this" or "which
-- session wrote this" cannot answer from actor alone. The writer
-- (issueops.insertEventRow) now stamps every row with the two strings the
-- operation's context carries (issueops.WithJournalProvenance): model_id is
-- the model identifier as its vendor spells it, and session_id is the harness
-- session the command ran in. '' marks a row whose writer named neither, and
-- every row written before these columns existed, so the NOT NULL DEFAULT ''
-- makes the upgrade read uniformly without a backfill.
--
-- Each column has its own guard on an INFORMATION_SCHEMA.COLUMNS probe, so the
-- file is a no-op on a workspace that already carries both, adds only the
-- missing one on a workspace that carries one, and is idempotent on replay.
-- The table-exists half keeps the file replayable from any intermediate state
-- (the 0066 and ignored/0023 pattern): a COLUMNS count of 0 reads the same for
-- "no column" and "no table", and ALTERing a missing table would abort the
-- pass.
--
-- It ships with an ignored-series twin (ignored/0033), which is not optional:
-- bd_events_journal is a clone-local dolt-ignored table, so a fresh clone
-- materializes it from the ignored series while the main cursor arrives
-- at-latest and never runs this file. That is check D of
-- scripts/check-migration-hygiene.sh, the mechanism 0066 and ignored/0025
-- record.
SET @needs_model_id = IF(
    (SELECT COUNT(*) FROM INFORMATION_SCHEMA.TABLES
        WHERE TABLE_SCHEMA = DATABASE() AND TABLE_NAME = 'bd_events_journal') > 0
    AND
    (SELECT COUNT(*) FROM INFORMATION_SCHEMA.COLUMNS
        WHERE TABLE_SCHEMA = DATABASE()
          AND TABLE_NAME = 'bd_events_journal'
          AND COLUMN_NAME = 'model_id') = 0,
    1, 0
);
SET @sql = IF(@needs_model_id = 1,
    'ALTER TABLE bd_events_journal ADD COLUMN model_id VARCHAR(255) NOT NULL DEFAULT ''''',
    'SELECT 1');
PREPARE stmt FROM @sql; EXECUTE stmt; DEALLOCATE PREPARE stmt;
SET @needs_session_id = IF(
    (SELECT COUNT(*) FROM INFORMATION_SCHEMA.TABLES
        WHERE TABLE_SCHEMA = DATABASE() AND TABLE_NAME = 'bd_events_journal') > 0
    AND
    (SELECT COUNT(*) FROM INFORMATION_SCHEMA.COLUMNS
        WHERE TABLE_SCHEMA = DATABASE()
          AND TABLE_NAME = 'bd_events_journal'
          AND COLUMN_NAME = 'session_id') = 0,
    1, 0
);
SET @sql = IF(@needs_session_id = 1,
    'ALTER TABLE bd_events_journal ADD COLUMN session_id VARCHAR(255) NOT NULL DEFAULT ''''',
    'SELECT 1');
PREPARE stmt FROM @sql; EXECUTE stmt; DEALLOCATE PREPARE stmt;
