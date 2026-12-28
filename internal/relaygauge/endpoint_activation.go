package relaygauge

import (
	"context"
	"database/sql"
	"encoding/json"
	"hash/crc32"
	"slices"
	"strings"
	"time"

	"relaygauge/internal/routeprobe"
)

const migrationBusy = validationError("请等待请求、站点同步、探测和检测任务排空。")

func (in endpointMigrationInput) requiresDrain() bool {
	return in.Action == "activate" || in.Action == "freeze" || in.Action == "check_rollback"
}

// Inspect local work before taking a database lock: admission may hold a queue
// lock across its transaction. No local observation proves a global write stop.
func (s *store) localMigrationBusy() bool {
	s.queueMu.Lock()
	queued := len(s.detections.waiting)+len(s.pendingTasks)+len(s.fingerprintPending) > 0
	s.queueMu.Unlock()
	s.probes.mu.Lock()
	probing := len(s.probes.jobs) > 0
	s.probes.mu.Unlock()
	return queued || probing
}

func (s *relayService) localSyncBusy() bool {
	busy := false
	s.stationLocks.Range(func(_, _ any) bool { busy = true; return false })
	s.mu.Lock()
	job := s.syncJob
	s.mu.Unlock()
	if busy || job == nil {
		return busy
	}
	job.mu.RLock()
	defer job.mu.RUnlock()
	return job.Status == "running" || len(job.active) > 0
}

type drainMode int

const (
	inspectActivity drainMode = iota
	markHistory
	requireLegacySafe
)

const unsafeLegacyActivity = validationError("旧版可能改写或重派遗留活动，不能原地回退。请保留停写并按部署文档恢复兼容版本。")

// Only after explicit isolation and drain confirmation. Lock current records
// rather than trusting a configuration transaction's earlier snapshot. Session
// IDs are not stable node identities. Never change or adopt the original rows.
func endpointJobsDrained(ctx context.Context, tx *sql.Tx, mode drainMode) error {
	if err := lockGenerationScheduler(ctx, tx); err != nil {
		return err
	}
	var state []byte
	if err := tx.QueryRowContext(ctx, `SELECT state FROM relay_sync_batch WHERE id=1 FOR UPDATE`).Scan(&state); err != nil {
		return err
	}
	var batch struct{ Status string }
	if len(state) != 0 && json.Unmarshal(state, &batch) != nil {
		return migrationBusy
	}
	if mode == requireLegacySafe && len(state) != 0 {
		// Go also matches JSON keys case-insensitively. Require the legacy
		// storage key, like the offline conversion, not a UI status field.
		var saved map[string]json.RawMessage
		if batch.Status != "completed" || json.Unmarshal(state, &saved) != nil || saved["Status"] == nil {
			return unsafeLegacyActivity
		}
	}
	if mode == markHistory && (batch.Status == "running" || batch.Status == "paused") {
		if err := markLegacyActivity(ctx, tx, "sync", []string{"1"}); err != nil {
			return err
		}
	}
	for _, source := range []struct{ kind, query string }{
		{"browser", `SELECT connection_id,TRUE FROM relay_browser_progress WHERE pending ORDER BY connection_id FOR UPDATE`},
		{"pelican", `SELECT r.id,e.run_id IS NULL OR IF(JSON_VALID(e.snapshot),JSON_TYPE(e.snapshot)='OBJECT' AND
 COALESCE(JSON_UNQUOTE(JSON_EXTRACT(e.snapshot,'$.instance_id')),'')='',FALSE)
 FROM runs r LEFT JOIN run_endpoints e ON e.run_id=r.id WHERE r.status='running' ORDER BY r.id FOR UPDATE`},
		{"fingerprint", `SELECT id,finished_at IS NULL AND IF(JSON_VALID(sampling_egress_json),JSON_TYPE(sampling_egress_json)='OBJECT' AND
 COALESCE(JSON_UNQUOTE(JSON_EXTRACT(sampling_egress_json,'$.instance_id')),'')='',FALSE)
 FROM model_fingerprint_runs WHERE status IN ('queued','running') ORDER BY id FOR UPDATE`},
		// NULL distinguishes contradictory ownership from ordinary live work.
		{"request", `SELECT r.id,IF(r.node_id<>n.node_id,NULL,
 r.status='running' AND r.node_id IS NULL AND n.request_id IS NULL AND r.finished_at IS NULL)
 FROM codex_relay_requests r LEFT JOIN codex_relay_request_nodes n ON n.request_id=r.id
 WHERE r.status IN ('running','active') ORDER BY r.id FOR UPDATE`},
	} {
		ids, err := legacyActivity(ctx, tx, source.query)
		if err != nil {
			return err
		}
		if mode == requireLegacySafe && len(ids) > 0 {
			return unsafeLegacyActivity
		}
		if mode == markHistory {
			for batch := range slices.Chunk(ids, recoveryBatchSize) {
				if err := markLegacyActivity(ctx, tx, source.kind, batch); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

func legacyActivity(ctx context.Context, tx *sql.Tx, query string) ([]string, error) {
	rows, err := tx.QueryContext(ctx, query)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		var legacy sql.NullBool
		if err := rows.Scan(&id, &legacy); err != nil {
			return nil, err
		}
		if !legacy.Valid {
			return nil, validationError("请求归属冲突，请保持停写并核对备份及恢复批次。")
		}
		if !legacy.Bool {
			return nil, migrationBusy
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

func markLegacyActivity(ctx context.Context, tx *sql.Tx, kind string, ids []string) error {
	args := make([]any, 0, 2*len(ids))
	for _, id := range ids {
		args = append(args, kind, id)
	}
	_, err := tx.ExecContext(ctx, `INSERT INTO independent_legacy_activity(kind,record_id) VALUES `+
		strings.TrimSuffix(strings.Repeat("(?,?),", len(ids)), ",")+` ON DUPLICATE KEY UPDATE marked_at=marked_at`, args...)
	return err
}

// Keep the original per-node rows. In particular a missing proxy must never
// turn into a missing row (which the legacy reader interprets as direct).
func migrateEgress(ctx context.Context, tx *sql.Tx, defaults map[int64]stationEndpoint) error {
	rows, err := tx.QueryContext(ctx, `SELECT e.node_id,e.station_id,e.mode,e.snapshot,e.config_version,e.sequence_no,COALESCE(e.current_proxy_node_id,'direct'),e.blocked,
 e.current_proxy_node_id IS NOT NULL AND COALESCE(n.available,0)=0
 FROM station_egress_settings e LEFT JOIN proxy_nodes n ON n.node_id=e.node_id AND n.id=e.current_proxy_node_id FOR UPDATE`)
	if err != nil {
		return err
	}
	defer rows.Close()
	type record struct {
		node string
		e    siteEgress
	}
	var records []record
	now := time.Now()
	for rows.Next() {
		var r record
		var data []byte
		var missing, blocked bool
		var current string
		e := &r.e
		if err := rows.Scan(&r.node, &e.StationID, &e.Mode, &data, &e.Version, &e.seq, &current, &blocked, &missing); err != nil {
			return err
		}
		if err := json.Unmarshal(data, &e.State); err != nil {
			return err
		}
		ep := defaults[e.StationID]
		e.EndpointID = ep.ID
		// The first joint rebuild inherits legacy pauses from the bare node
		// keys only for this endpoint. Never qualify with a legacy result.
		e.fingerprint = ""
		e.Version++
		e.Chosen = false
		e.Comparison = routeprobe.Comparison{}
		e.Probe = routeprobe.ProbeStatus{}
		// The old sender used the SQL columns, not the reporting copy in JSON.
		e.Blocked = blocked || e.Blocked || missing || e.Current != current || current == "" || (e.Mode == "fixed" && current == routeprobe.Direct)
		e.Current = current
		for id, route := range e.Routes {
			if route == nil {
				return endpointChanged
			}
			route.Tested = 0
			if id == e.Current && route.Until != 0 {
				e.Blocked = true
			}
		}
		if e.Mode != "auto" && e.Blocked {
			e.Locked = true // never clear an inherited pause on publication
		}
		if e.Mode == "auto" && ep.ProbeAllowed {
			delay := int64(crc32.ChecksumIEEE([]byte(r.node))%60000) + (e.StationID%60000)*7919
			delay %= 60000
			if e.Blocked {
				delay %= 5000
			} else {
				delay += 5000
			}
			e.Next = now.UnixMilli() + delay
			e.Probe = routeprobe.ProbeStatus{Status: "waiting", Phase: "迁移后待复测", Staggered: true}
		} else {
			e.Next = 0
			if e.Mode == "auto" && ep.Compatibility {
				e.Probe = compatibilityStatus()
			}
		}
		records = append(records, r)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	for _, r := range records {
		if r.e.Probe.AwaitingMigrationProbe() {
			targets, err := probeTargets(ctx, tx, r.e.StationID, nil, true)
			if err != nil {
				return err
			}
			if r.e.Routes == nil {
				r.e.Routes = map[string]*routeprobe.Route{}
			}
			if r.e.Routes[r.e.Current] == nil {
				r.e.Routes[r.e.Current] = &routeprobe.Route{}
			}
			r.e.Routes[r.e.Current].Admitted = retainedModels(nil, targets)
		}
		if err := writeNodeEgress(ctx, tx, r.node, r.e); err != nil {
			return err
		}
	}
	return nil
}

// A reference is not a qualification. Keep the original models in place,
// and retire the marker only when that group's catalog is written again.
const staleCatalogDDL = `CREATE TABLE IF NOT EXISTS endpoint_stale_catalogs (
 group_id BIGINT PRIMARY KEY, endpoint_id BIGINT NOT NULL,
 FOREIGN KEY (endpoint_id) REFERENCES station_endpoints(id) ON DELETE CASCADE
) ENGINE=InnoDB`

func migrationCatalogs(ctx context.Context, tx *sql.Tx, ep stationEndpoint, activate bool) (int, error) {
	if !ep.Default {
		return 0, nil
	}
	rows, err := tx.QueryContext(ctx, `SELECT m.group_id,m.base_url FROM station_group_models m JOIN station_groups g ON g.id=m.group_id WHERE g.station_id=?`, ep.StationID)
	if err != nil {
		return 0, err
	}
	defer rows.Close()
	var groups []int64
	for rows.Next() {
		var id int64
		var base string
		if err := rows.Scan(&id, &base); err != nil {
			return 0, err
		}
		if target, err := normalizeEndpointBase(base); err == nil && target == ep.BaseURL {
			groups = append(groups, id)
		}
	}
	if err := rows.Err(); err != nil {
		return 0, err
	}
	if activate {
		for _, id := range groups {
			if _, err := tx.ExecContext(ctx, `INSERT INTO endpoint_stale_catalogs(group_id,endpoint_id) VALUES(?,?) ON DUPLICATE KEY UPDATE endpoint_id=VALUES(endpoint_id)`, id, ep.ID); err != nil {
				return 0, err
			}
		}
	}
	return len(groups), nil
}

func migrationItem(id int64, plan []stationEndpoint) endpointMigrationItem {
	item := endpointMigrationItem{StationID: id, Status: "unsafe"}
	for _, e := range plan {
		if e.Default {
			item.DefaultID = e.ID
			item.Status = e.Status
			if e.Status == "ready" && (!e.Authorized || !e.Verified || !e.Enabled) {
				item.Status = "revoked"
			}
		} else if slices.Contains(e.Sources, "api") && item.DefaultID == 0 {
			item.Status = e.Status
		}
		if slices.Contains(e.Sources, "generation") {
			item.Generation = e.Status
			item.LegacyDetection = e.keepsLegacyDetection()
			if slices.Contains(e.Sources, "api") {
				item.Generation = "merged"
			}
		}
	}
	return item
}

// Serialize the rollback barrier with endpoint, legacy configuration and
// routing writes. A rejected check never unfreezes the configuration.
func allowEndpointWrites(ctx context.Context, tx *sql.Tx) error {
	var frozen bool
	if err := tx.QueryRowContext(ctx, `SELECT phase='frozen' FROM endpoint_migration WHERE id=1 FOR SHARE`).Scan(&frozen); err != nil {
		return err
	}
	if frozen {
		return validationError("回滚检查期间已冻结端点和路线写入。")
	}
	return nil
}

func (s *store) changeEndpointFreeze(ctx context.Context, freeze bool) (endpointMigrationReport, error) {
	from, to := "active", "frozen"
	if !freeze {
		from, to = to, from
	}
	err := s.configTransaction(ctx, configStations, func(ctx context.Context, tx *sql.Tx) error {
		result, err := tx.ExecContext(ctx, `UPDATE endpoint_migration SET phase=? WHERE id=1 AND phase=?`, to, from)
		if err != nil {
			return err
		}
		n, err := result.RowsAffected()
		if err != nil {
			return err
		}
		if n != 1 {
			return endpointChanged
		}
		if freeze {
			return endpointJobsDrained(ctx, tx, inspectActivity)
		}
		return nil
	})
	if err != nil {
		return endpointMigrationReport{}, err
	}
	s.probes.invalidate(false)
	return s.endpointMigration(ctx, endpointMigrationInput{Action: "preview"})
}

// The previous program can read the retained egress columns but has no
// endpoint identity. It must see exactly the originally authorized target.
func checkLegacyEgress(ctx context.Context, tx *sql.Tx, activated bool) error {
	const unsafe = validationError("旧版无法安全表达当前端点或代理出口，请先核对各实例路线。")
	rows, err := tx.QueryContext(ctx, `SELECT e.mode, COALESCE(e.current_proxy_node_id,'direct'),
 e.current_proxy_node_id IS NOT NULL AND COALESCE(n.available,0)=0, COALESCE(p.id,0), e.snapshot
 FROM station_egress_settings e
 LEFT JOIN proxy_nodes n ON n.node_id=e.node_id AND n.id=e.current_proxy_node_id
 LEFT JOIN station_endpoints p ON p.station_id=e.station_id AND p.is_default FOR SHARE`)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var mode, node string
		var missing bool
		var id int64
		var data []byte
		if err := rows.Scan(&mode, &node, &missing, &id, &data); err != nil {
			return err
		}
		// Read only the fields which affect whether the old program can safely
		// continue. A composite route's pause cannot be enforced by a node-only reader.
		var snap struct {
			Current    string `json:"current"`
			EndpointID int64  `json:"endpoint_id"`
			Budget     struct {
				Preset string `json:"preset"`
			} `json:"budget"`
			Routes map[string]struct {
				Until   int64 `json:"until"`
				Pending bool  `json:"pending_coverage"`
			} `json:"routes"`
		}
		if json.Unmarshal(data, &snap) != nil || missing || node != snap.Current || activated && (id == 0 || snap.EndpointID != id) {
			return unsafe
		}
		if mode != "auto" && !(mode == "fixed" && node != routeprobe.Direct) && !(mode == "direct" && node == routeprobe.Direct) {
			return unsafe
		}
		if snap.Budget.Preset != "" && snap.Budget.Preset != "balanced" {
			return validationError("旧版不支持当前探测预算，请先核对各实例设置。")
		}
		for key, r := range snap.Routes {
			if r.Pending || strings.Contains(key, "@") && r.Until != 0 {
				return validationError("旧版不能保留组合暂停或恢复验证约束，不能回退。")
			}
		}
	}
	return rows.Err()
}
