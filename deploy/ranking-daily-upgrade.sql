-- Offline only, after backup and writer drain. DDL commits implicitly.
-- Old parts lack the deferred pricing tiers. Rebuild before enabling reads.
UPDATE codex_daily_state SET complete=FALSE,revision=revision+1;
ALTER TABLE codex_daily_stats MODIFY model BLOB NOT NULL, ADD COLUMN data_crc INT UNSIGNED NOT NULL DEFAULT 0;
