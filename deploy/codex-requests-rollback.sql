-- 停写、排空、隔离所有进程并备份后，在单一会话逐句执行，遇错立即 ROLLBACK。
-- 反向转换请求快照并失效日统计，不删除扩展列。禁止客户端忽略错误继续。
START TRANSACTION;

-- 旧程序不识别遗留标记，会收尾请求、改写检测或续派共享批次。
-- 不满足条件时标量子查询返回两行，整句报错，不写入任何记录。
SELECT (SELECT n FROM (SELECT 1 n UNION ALL SELECT 2) rollback_guard
 WHERE NOT EXISTS (SELECT 1 FROM independent_node_cutover WHERE id=1)
    OR EXISTS (SELECT 1 FROM codex_relay_requests WHERE status IN ('active','running'))
    OR EXISTS (SELECT 1 FROM runs WHERE status='running')
    OR EXISTS (SELECT 1 FROM model_fingerprint_runs WHERE status IN ('queued','running'))
    OR EXISTS (SELECT 1 FROM relay_browser_progress WHERE pending)
    OR NOT EXISTS (SELECT 1 FROM relay_sync_batch WHERE id=1 AND
       IF(OCTET_LENGTH(state)=0, TRUE,
          BINARY JSON_UNQUOTE(JSON_EXTRACT(CONVERT(state USING utf8mb4),'$.Status'))='completed'))
) AS incompatible_legacy_activity;

INSERT INTO codex_relay_request_nodes (request_id,node_id)
 SELECT id,node_id FROM codex_relay_requests WHERE node_id IS NOT NULL;

INSERT INTO codex_relay_request_details
 (request_id,protocol,node,station_id,station_name,first_byte_at,input_tokens,output_tokens,total_tokens,cached_tokens,cost_amount,cost_unit)
 SELECT id,protocol,node,station_id,station_name,first_byte_at,input_tokens,output_tokens,total_tokens,cached_tokens,cost_amount,cost_unit
 FROM codex_relay_requests WHERE node_id IS NOT NULL;
INSERT INTO codex_relay_request_stations (request_id,station_id,station_name)
 SELECT id,station_id,station_name FROM codex_relay_requests WHERE node_id IS NOT NULL AND station_id IS NOT NULL;
INSERT INTO codex_relay_cli_requests (request_id)
 SELECT id FROM codex_relay_requests WHERE node_id IS NOT NULL AND codex_cli AND status='success';
INSERT INTO codex_relay_interruptions (request_id)
 SELECT id FROM codex_relay_requests WHERE node_id IS NOT NULL AND interrupted;
INSERT INTO codex_relay_request_routes (request_id,position,auto_switched,route_reason)
 SELECT id,route_position,auto_switched,route_reason FROM codex_relay_requests WHERE node_id IS NOT NULL AND auto_switched IS NOT NULL;
INSERT INTO codex_relay_request_egress (request_id,mode,proxy_node_id,proxy_name)
 SELECT id,egress_mode,proxy_node_id,proxy_name FROM codex_relay_requests WHERE node_id IS NOT NULL AND egress_mode IS NOT NULL;
INSERT INTO codex_request_endpoints (request_id,endpoint_id,name,base_url,endpoint_version,route_version,selection_version)
 SELECT id,endpoint_id,endpoint_name,endpoint_url,endpoint_version,route_version,selection_version
 FROM codex_relay_requests WHERE node_id IS NOT NULL AND endpoint_url<>'';
INSERT INTO codex_relay_request_reasoning (request_id,reasoning_effort)
 SELECT id,reasoning_effort FROM codex_relay_requests WHERE node_id IS NOT NULL AND reasoning_captured;
INSERT INTO codex_relay_request_attempts (request_id,retry_group,retry_attempt,tool_call_count,tool_result_count,continuity_status,failure_kind)
 SELECT id,retry_group,retry_attempt,tool_call_count,tool_result_count,continuity_status,failure_kind
 FROM codex_relay_requests WHERE node_id IS NOT NULL AND retry_attempt IS NOT NULL;
INSERT INTO codex_relay_request_upstreams (request_id,upstream_id,id_source,id_status,forwarding,http_status)
 SELECT id,upstream_id,id_source,id_status,forwarding,http_status FROM codex_relay_requests WHERE node_id IS NOT NULL AND id_status IS NOT NULL;
INSERT INTO codex_relay_request_usage (request_id,input_status,cached_status)
 SELECT id,COALESCE(input_status,IF(input_tokens IS NULL,'missing',IF(input_tokens<0,'invalid','valid'))),
 COALESCE(cached_status,IF(cached_tokens IS NULL,'missing',IF(cached_tokens<0,'invalid','valid')))
 FROM codex_relay_requests WHERE node_id IS NOT NULL AND (input_status IS NOT NULL OR cached_status IS NOT NULL);
INSERT INTO codex_relay_request_costs
 (request_id,connection_id,provider,panel_origin,gateway_base_url,account_id_hash,remote_group_id,remote_key_id,group_multiplier,
 quote_captured_at,currency,price_version,input_price_per_million,output_price_per_million,long_context,long_context_threshold,
 long_context_input_multiplier,long_context_output_multiplier,standard_amount,estimate_amount,estimate_reason,estimate_recorded)
 SELECT id,connection_id,provider,panel_origin,gateway_base_url,account_id_hash,remote_group_id,remote_key_id,group_multiplier,
 quote_captured_at,currency,price_version,input_price_per_million,output_price_per_million,long_context,long_context_threshold,
 long_context_input_multiplier,long_context_output_multiplier,standard_amount,estimate_amount,estimate_reason,1
 FROM codex_relay_requests WHERE node_id IS NOT NULL AND long_context IS NOT NULL;
INSERT INTO codex_cache_estimates (request_id,basis,calculated_at)
 SELECT id,basis,calculated_at FROM codex_relay_requests WHERE node_id IS NOT NULL AND basis IS NOT NULL;

UPDATE codex_relay_requests SET node_id=NULL WHERE node_id IS NOT NULL;
-- 旧版补价不维护节点日版本，所有节点（包括离线节点）在再升级时先回落明细。
UPDATE codex_daily_state SET complete=FALSE,revision=revision+1;
-- 旧库可能没有扫描界线表。清除界线使下一次启动能发现没有状态和分片的历史。
SET @reset_daily_scan = IF(EXISTS(
 SELECT 1 FROM information_schema.tables WHERE table_schema=DATABASE() AND table_name='codex_daily_scan_boundary'
), 'DELETE FROM codex_daily_scan_boundary WHERE id=1', 'SELECT 1');
PREPARE reset_daily_scan FROM @reset_daily_scan;
EXECUTE reset_daily_scan;
DEALLOCATE PREPARE reset_daily_scan;
-- 允许旧版写入前撤销切换标记。下次升级须重新核对停写、隔离与排空。
INSERT INTO independent_cutover_epoch (id,epoch) VALUES (1,LOWER(HEX(RANDOM_BYTES(16))))
 ON DUPLICATE KEY UPDATE epoch=LOWER(HEX(RANDOM_BYTES(16)));
DELETE FROM independent_node_cutover WHERE id=1;
COMMIT;
