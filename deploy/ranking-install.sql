-- Daily statistics only. Existing hourly installations must be retired offline first.
CREATE TABLE IF NOT EXISTS codex_daily_state(
 node_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
 start_day DATE NOT NULL, revision BIGINT NOT NULL DEFAULT 0,
 published_revision BIGINT NOT NULL DEFAULT 0, complete BOOLEAN NOT NULL DEFAULT FALSE,
 PRIMARY KEY(node_id,start_day)
) ENGINE=InnoDB;
CREATE TABLE IF NOT EXISTS codex_daily_schedules (
 node_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin PRIMARY KEY,
 run_time CHAR(5) NOT NULL
) ENGINE=InnoDB;
CREATE TABLE IF NOT EXISTS codex_daily_stats(
 node_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
 start_day DATE NOT NULL, part INT NOT NULL, parts INT NOT NULL, requests BIGINT NOT NULL,
 station_id BIGINT NOT NULL, group_id BIGINT NOT NULL, model BLOB NOT NULL,
 protocol VARBINARY(64) NOT NULL, currency VARBINARY(64) NOT NULL, data MEDIUMBLOB NOT NULL, data_crc INT UNSIGNED NOT NULL DEFAULT 0,
 PRIMARY KEY(node_id,start_day,part), KEY by_date(start_day,node_id)
) ENGINE=InnoDB;
