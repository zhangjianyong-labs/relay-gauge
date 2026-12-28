-- 仅在请求反向转换后、全部进程隔离时读取。空结果或与本轮基线不符均禁止接入。
-- 每项逐行比较，不依赖总数、最后编号或可能截断的拼接汇总。
WITH facts AS (
 SELECT 'epoch' AS kind, SHA2(JSON_ARRAY(i.database_id,e.epoch),256) AS digest
 FROM relaygauge_database_identity i JOIN independent_cutover_epoch e ON e.id=i.id
 JOIN workbench_versions w ON w.id=i.id WHERE i.id=1
 UNION ALL
 SELECT 'reviews',SHA2(JSON_ARRAY(reviews),256) FROM workbench_versions WHERE id=1
 UNION ALL
 SELECT 'group',SHA2(JSON_ARRAY(g.station_id,g.id,g.active,b.connection_id,b.stable_id,b.remote_id,b.remote_key_id,HEX(b.remote_hash),b.unavailable),256)
 FROM station_groups g LEFT JOIN relay_group_bindings b ON b.group_id=g.id
 UNION ALL
 SELECT 'alias',SHA2(JSON_ARRAY(station_id,HEX(remote_key),HEX(group_key)),256) FROM quality_group_aliases
 UNION ALL
 SELECT 'routes',SHA2(JSON_ARRAY(id,routes_json),256) FROM codex_model_routes
 UNION ALL
 SELECT 'channel',SHA2(JSON_ARRAY(model,position,group_id),256) FROM codex_model_route_channels
 UNION ALL
 SELECT 'work',SHA2(JSON_ARRAY(r.id,r.station_id,g.group_id,r.model,r.created_at,r.status),256)
 FROM runs r LEFT JOIN run_groups g ON g.run_id=r.id
 UNION ALL
 SELECT 'judgment',SHA2(JSON_ARRAY(run_id,judgment),256) FROM run_detection
 UNION ALL
 SELECT 'revision',SHA2(JSON_ARRAY(run_id,revision),256) FROM run_judgment_revisions
 UNION ALL
 SELECT 'fingerprint',SHA2(JSON_ARRAY(id,station_id,group_id,model,package_version,status),256) FROM model_fingerprint_runs
 UNION ALL
 SELECT 'evidence',SHA2(JSON_ARRAY(run_id,identity_hash,cycle,started_day,successes,automatic,ordinary,decision),256) FROM model_fingerprint_evidence
 UNION ALL
 SELECT 'progress',SHA2(JSON_ARRAY(station_id,group_id,model,avoiding,affecting_run_id,state_json,due_ms),256)
 FROM model_fingerprint_progress
 UNION ALL
 SELECT 'action',SHA2(JSON_ARRAY(id,affecting_run_id,last_run_id,action,reason,snapshot,UNIX_TIMESTAMP(created_at)),256) FROM model_fingerprint_actions
 UNION ALL
 SELECT 'closure',SHA2(JSON_ARRAY(revision,station_id,group_id,HEX(group_key),model,reason,run_id,superseded,
 UNIX_TIMESTAMP(closed_at),UNIX_TIMESTAMP(restored_at),HEX(restore_stamp)),256) FROM quality_closures
)
SELECT CONCAT(kind,':',digest) AS quality_fact FROM facts
WHERE EXISTS(SELECT 1 FROM facts WHERE kind='epoch')
 AND NOT EXISTS(SELECT 1 FROM facts WHERE digest IS NULL)
 AND EXISTS(SELECT 1 FROM quality_closure_upgrade WHERE id=1)
 AND NOT EXISTS(SELECT 1 FROM independent_node_cutover WHERE id=1)
 AND NOT EXISTS(SELECT 1 FROM quality_closures WHERE active=1)
ORDER BY kind,digest;
