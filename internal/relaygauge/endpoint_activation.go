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

const endpointWorkerDDL = `CREATE TABLE IF NOT EXISTS endpoint_workers (
 node_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin PRIMARY KEY,
 instance_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL
) ENGINE=InnoDB`

const endpointWorkerLiveSQL = `SELECT EXISTS(SELECT 1 FROM endpoint_workers
 WHERE node_id=? AND IS_USED_LOCK(CONCAT(CAST(? AS CHAR CHARACTER SET ascii),instance_id)) IS NOT NULL)`

// The initialization lock serializes this check through worker registration.
// Until old workers are fenced, honor their existing instance locks too.
func (s *store) checkNodeAvailable(ctx context.Context) error {
	var busy bool
	if err := s.conn.QueryRowContext(ctx, endpointWorkerLiveSQL, s.nodeID, instanceLockPrefix).Scan(&busy); err != nil {
		return err
	}
	if busy {
		return validationError("服务节点 ID 正在使用，请先排空并停止原进程。")
	}
	return nil
}

// Older programs cannot announce readiness or be fenced by new SQL. Require
// the operator to stop and exclude them even when every known node is live.
func (s *store) checkEndpointWorkers(ctx context.Context, tx *sql.Tx, in endpointMigrationInput) error {
	if in.cutover != nil {
		return s.checkCutover(ctx, tx, in.cutover)
	}
	if !in.OldStopped || !in.OldFenced || !in.WorkersReady {
		return validationError("请先停齐并隔离旧版，确认所有实例和后台执行者就绪。")
	}
	for _, node := range s.serviceNodes {
		var ready bool
		if err := tx.QueryRowContext(ctx, endpointWorkerLiveSQL, node.ID, instanceLockPrefix).Scan(&ready); err != nil {
			return err
		}
		if !ready {
			return validationError("预期服务节点未全部就绪。")
		}
	}
	return s.endpointJobsDrained(ctx, tx)
}

func (s *store) endpointJobsDrained(ctx context.Context, tx *sql.Tx) error {
	if err := lockGenerationScheduler(ctx, tx); err != nil {
		return err
	}
	var state []byte
	if err := tx.QueryRowContext(ctx, `SELECT state FROM relay_sync_batch WHERE id=1 FOR UPDATE`).Scan(&state); err != nil {
		return err
	}
	var sync struct{ Status string }
	if len(state) != 0 && (json.Unmarshal(state, &sync) != nil || sync.Status == "running" || sync.Status == "paused") {
		return validationError("请先完成或结束站点同步任务。")
	}
	var busy bool
	err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM runs r JOIN run_owners o ON o.run_id=r.id WHERE r.status='running') OR
 EXISTS(SELECT 1 FROM model_fingerprint_runs WHERE status IN ('queued','running')) OR
 EXISTS(SELECT 1 FROM codex_relay_requests WHERE status IN ('running','active'))`).Scan(&busy)
	if err != nil {
		return err
	}
	// Progress in old snapshots is not a liveness signal. Other nodes must
	// be drained by the operator before the cutover.
	s.probes.mu.Lock()
	probing := len(s.probes.jobs) != 0
	s.probes.mu.Unlock()
	if busy || probing {
		return validationError("请等待旧请求、探测和检测任务排空。")
	}
	return nil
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
			return s.endpointJobsDrained(ctx, tx)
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
