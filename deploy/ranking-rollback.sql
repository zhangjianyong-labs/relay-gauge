-- Stop all writers and disable daily reads and workers before reverting.
-- Keep request history, prices, schedules and previous parts for verification.
UPDATE codex_daily_state SET complete=FALSE,revision=revision+1;
