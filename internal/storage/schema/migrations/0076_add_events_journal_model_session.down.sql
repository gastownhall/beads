-- Reverse of 0076: drop the model_id and session_id columns again. The columns
-- are additive and the table is clone-local (dolt_ignored), so this only
-- forgets the model and the session on rows this clone already holds; seq,
-- ordering, actor and every other member are untouched. Each drop is guarded,
-- so a workspace that never gained a column no-ops for it. No binary rollback
-- has to be paired with it: the journal writer and reader name an optional
-- column only when the table carries it (issueops.ProbeJournalShape), so a
-- 0076-era bd keeps journaling against the downgraded table once it has
-- reopened the store. A process that was already running (bd serve) probed
-- the shape when it enabled the journal and still names both columns, so
-- restart it after this file runs.
SET @has_session_id = (
    SELECT COUNT(*) FROM INFORMATION_SCHEMA.COLUMNS
    WHERE TABLE_SCHEMA = DATABASE()
      AND TABLE_NAME = 'bd_events_journal'
      AND COLUMN_NAME = 'session_id'
);
SET @sql = IF(@has_session_id = 1,
    'ALTER TABLE bd_events_journal DROP COLUMN session_id',
    'SELECT 1');
PREPARE stmt FROM @sql; EXECUTE stmt; DEALLOCATE PREPARE stmt;
SET @has_model_id = (
    SELECT COUNT(*) FROM INFORMATION_SCHEMA.COLUMNS
    WHERE TABLE_SCHEMA = DATABASE()
      AND TABLE_NAME = 'bd_events_journal'
      AND COLUMN_NAME = 'model_id'
);
SET @sql = IF(@has_model_id = 1,
    'ALTER TABLE bd_events_journal DROP COLUMN model_id',
    'SELECT 1');
PREPARE stmt FROM @sql; EXECUTE stmt; DEALLOCATE PREPARE stmt;
