-- Stop all writers and disable daily reads and workers before reverting.
-- Keep request history, prices, schedules and previous parts for verification.
-- 在同一会话执行，出错后立即回滚。
START TRANSACTION;
UPDATE codex_daily_state SET complete=FALSE,revision=revision+1;
-- 旧库可能没有扫描界线表。清除界线使下一次启动能发现没有状态和分片的历史。
SET @reset_daily_scan = IF(EXISTS(
 SELECT 1 FROM information_schema.tables WHERE table_schema=DATABASE() AND table_name='codex_daily_scan_boundary'
), 'DELETE FROM codex_daily_scan_boundary WHERE id=1', 'SELECT 1');
PREPARE reset_daily_scan FROM @reset_daily_scan;
EXECUTE reset_daily_scan;
DEALLOCATE PREPARE reset_daily_scan;
COMMIT;
