package relaygauge

const pelicanRecoverySchema = `CREATE TABLE IF NOT EXISTS pelican_recovery_plans (
	station_id BIGINT NOT NULL,
	group_id BIGINT NOT NULL,
	model TEXT CHARACTER SET utf8mb4 COLLATE utf8mb4_bin NOT NULL,
	model_key BINARY(32) GENERATED ALWAYS AS (UNHEX(SHA2(model,256))) STORED,
	phase VARCHAR(16) NOT NULL,
	remaining TINYINT UNSIGNED NOT NULL DEFAULT 3,
	step_minutes SMALLINT NOT NULL DEFAULT 30,
	due_at DATETIME(3),
	active_task BIGINT,
	UNIQUE KEY recovery_target (station_id,group_id,model_key),
	KEY recovery_due (due_at)
) ENGINE=InnoDB`
