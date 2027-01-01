-- Ignored migration 0033: ensure bd_events_journal carries the model_id and
-- session_id columns on every clone.
--
-- The twin of synced migration 0076, and required by check D of
-- scripts/check-migration-hygiene.sh rather than offered: bd_events_journal is
-- clone-local and dolt-ignored, so a fresh clone materializes it from
-- ignored/0022 and ignored/0025, whose table carries neither column, while the
-- main cursor arrives at-latest and 0076 never runs there. Without this file
-- an upgraded workspace would record the model and the session while a fresh
-- clone of the same database silently recorded neither: the writer names an
-- optional column only when the table has it (issueops.ProbeJournalShape), so
-- nothing would fail and the two clones' journals would differ in shape.
--
-- The definitions mirror 0076 exactly: model_id is the model identifier as its
-- vendor spells it, session_id is the harness session the command ran in, and
-- '' marks a row whose writer named neither and every row written before the
-- columns existed. Each column has its own guard on the same
-- INFORMATION_SCHEMA probe (with 0023's explicit table-exists half, since a
-- COLUMNS count of 0 cannot tell "no column" from "no table"), so the file is
-- a no-op on an already-altered clone and idempotent on replay. Shape
-- convergence across the two doors is pinned by
-- internal/storage/embeddeddolt/migrate_ignored_plane_shape_test.go.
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
