package relaygauge

const pelicanProgressSchema = `CREATE TABLE IF NOT EXISTS pelican_progress (
	station_id BIGINT NOT NULL,
	group_id BIGINT NOT NULL,
	model TEXT CHARACTER SET utf8mb4 COLLATE utf8mb4_bin NOT NULL,
	model_key BINARY(32) GENERATED ALWAYS AS (UNHEX(SHA2(model,256))) STORED,
	last_success_ms BIGINT NOT NULL DEFAULT 0,
	request_count BIGINT UNSIGNED NOT NULL DEFAULT 0,
	snapshot_count BIGINT UNSIGNED NOT NULL DEFAULT 0,
	UNIQUE KEY pelican_combination (station_id,group_id,model_key)
) ENGINE=InnoDB`
