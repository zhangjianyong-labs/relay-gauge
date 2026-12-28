-- 停写、排空、隔离所有进程并备份后，在单一会话逐句执行，遇错立即 ROLLBACK。
-- 仅反向转换请求快照，不删除扩展列。禁止客户端忽略错误继续。
START TRANSACTION;

-- 用第二个分支拒绝未排空的活动请求：主键冲突使整条语句失败，不依赖 NULL 转换规则。
INSERT INTO codex_relay_request_nodes (request_id,node_id)
 SELECT id,node_id FROM codex_relay_requests WHERE node_id IS NOT NULL
 UNION ALL
 SELECT r.id,COALESCE(r.node_id,'') FROM codex_relay_requests r
 CROSS JOIN (SELECT 1 UNION ALL SELECT 2) duplicate_guard
 LEFT JOIN independent_legacy_activity a ON a.kind='request' AND a.record_id=r.id
 LEFT JOIN codex_relay_request_nodes n ON n.request_id=r.id
 WHERE r.status='active' OR (r.status='running' AND
   (r.node_id IS NOT NULL OR r.finished_at IS NOT NULL OR a.record_id IS NULL OR
    n.request_id IS NOT NULL));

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
-- 允许旧版写入前撤销切换标记。下次升级须重新核对停写、隔离与排空。
DELETE FROM independent_node_cutover WHERE id=1;
COMMIT;
