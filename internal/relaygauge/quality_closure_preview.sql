-- 升级前预览，旧版停止写入后再次核对。all_configured_closed 为 1 表示配置渠道均命中关闭。
WITH identities AS (
 SELECT g.station_id,g.id AS group_id,
 UNHEX(SHA2(IF(b.stable_id AND b.remote_id<>'',CONCAT('remote:',b.remote_id),CONCAT('local:',g.id)),256)) AS group_key
 FROM station_groups g LEFT JOIN relay_group_bindings b ON b.group_id=g.id
), reviewed AS (
 SELECT i.*,r.model,r.id AS run_id,d.judgment,
 ROW_NUMBER() OVER (PARTITION BY i.station_id,i.group_key,BINARY r.model ORDER BY CONCAT(COALESCE(DATE_FORMAT(CONVERT_TZ(LEFT(r.created_at,19),RIGHT(REPLACE(r.created_at,'Z','+00:00'),6),'+00:00'),'%Y-%m-%d %H:%i:%s'),'0000-00-00 00:00:00'),'.',
 RPAD(IF(SUBSTRING(r.created_at,20,1)='.',SUBSTRING(r.created_at,21,CHAR_LENGTH(REPLACE(r.created_at,'Z','+00:00'))-26),''),9,'0')) DESC,r.id DESC) AS pos
 FROM runs r JOIN run_groups rg ON rg.run_id=r.id
 JOIN identities i ON i.station_id=r.station_id AND i.group_id=rg.group_id
 JOIN run_detection d ON d.run_id=r.id
 WHERE r.status='success' AND d.judgment IS NOT NULL
), affected AS (
 SELECT station_id,group_id,group_key,model,'manual' AS reason,run_id
 FROM reviewed WHERE pos=1 AND judgment='fail'
 UNION ALL
 SELECT i.station_id,MAX(i.group_id),i.group_key,ANY_VALUE(p.model),'fingerprint',MAX(p.affecting_run_id)
 FROM model_fingerprint_progress p JOIN identities i ON i.station_id=p.station_id AND i.group_id=p.group_id
 WHERE p.avoiding=1 AND p.affecting_run_id>0 AND NOT EXISTS (
   SELECT 1 FROM model_fingerprint_actions a WHERE a.affecting_run_id=p.affecting_run_id AND a.action='release')
 GROUP BY i.station_id,i.group_key,BINARY p.model
), legacy AS (
 SELECT m.model,CAST(JSON_UNQUOTE(JSON_EXTRACT(r.routes_json,CONCAT('$.',JSON_QUOTE(m.model)))) AS SIGNED) AS group_id
 FROM codex_model_routes r JOIN JSON_TABLE(JSON_KEYS(NULLIF(r.routes_json,'')),'$[*]' COLUMNS(model TEXT PATH '$')) m
 WHERE r.id=1
), channels AS (
 SELECT model,group_id,ROW_NUMBER() OVER (PARTITION BY BINARY model ORDER BY position) AS pos
 FROM codex_model_route_channels
), compatibility AS (
 -- 与 loadCodexRouteChannels 一致：模型集合和每个首选都相同才使用整张渠道表。
 SELECT (SELECT COUNT(*) FROM legacy)=(SELECT COUNT(*) FROM channels WHERE pos=1)
 AND NOT EXISTS (SELECT 1 FROM legacy l LEFT JOIN channels c
 ON BINARY c.model=BINARY l.model AND c.pos=1 AND c.group_id=l.group_id WHERE c.model IS NULL) AS compatible
), configured AS (
 SELECT model,group_id FROM channels JOIN compatibility ON compatible
 UNION ALL
 SELECT model,group_id FROM legacy JOIN compatibility ON NOT compatible
), impact AS (
 SELECT BINARY c.model AS model_key, MIN(a.run_id IS NOT NULL) AS all_configured_closed
 FROM configured c LEFT JOIN identities i ON i.group_id=c.group_id
 LEFT JOIN affected a ON a.station_id=i.station_id AND a.group_key=i.group_key AND BINARY a.model=BINARY c.model
 GROUP BY BINARY c.model
)
SELECT a.station_id,a.group_id,HEX(a.group_key) AS identity_hash,a.model,a.reason,a.run_id,
 COALESCE(i.all_configured_closed,0) AS all_configured_closed
FROM affected a LEFT JOIN impact i ON i.model_key=BINARY a.model;
