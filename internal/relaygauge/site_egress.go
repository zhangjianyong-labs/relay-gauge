package relaygauge

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/url"
	"slices"
	"time"

	"relaygauge/internal/proxysub"
	"relaygauge/internal/relaytransport"
	"relaygauge/internal/routeprobe"
)

const egressDDL = `CREATE TABLE IF NOT EXISTS station_egress_settings (
 node_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
 station_id BIGINT NOT NULL,
 mode VARCHAR(16) NOT NULL,
 current_proxy_node_id CHAR(64) CHARACTER SET ascii COLLATE ascii_bin NULL,
 blocked BOOLEAN NOT NULL,
 config_version BIGINT NOT NULL,
 sequence_no BIGINT NOT NULL,
 due_at BIGINT NOT NULL,
 fingerprint VARCHAR(64) NOT NULL,
 snapshot LONGBLOB NOT NULL,
 PRIMARY KEY (node_id,station_id), KEY by_station(station_id),
 FOREIGN KEY (station_id) REFERENCES stations(id) ON DELETE CASCADE
) ENGINE=InnoDB`

type siteEgress struct {
	routeprobe.State
	EndpointName        string `json:"endpoint_name,omitempty"`
	DefaultEndpointName string `json:"default_endpoint_name,omitempty"`
	DefaultEndpointID   int64  `json:"default_endpoint_id,omitempty"`
	BackupCount         int    `json:"backup_count"`
	PausedCount         int    `json:"paused_count"`
	StationID           int64  `json:"station_id"`
	StationName         string `json:"station_name"`
	Mode                string `json:"mode"`
	Version             int64  `json:"config_version"`
	Probing             bool   `json:"probing"`
	seq                 int64
	fingerprint         string
	writeTx             *sql.Tx
	inputsChanged       bool
}

func (s *store) readEgress(ctx context.Context, tx *sql.Tx, id int64, lock bool) (siteEgress, error) {
	e := siteEgress{StationID: id, Mode: "direct", State: routeprobe.State{Current: routeprobe.Direct, Routes: map[string]*routeprobe.Route{}}}
	// Progress writes lock the rollback barrier with the row. Read-only
	// consumers also need the original binding columns for older snapshots.
	var writable, blocked bool
	var proxy sql.NullString
	var data []byte
	query := `SELECT mode,config_version,sequence_no,fingerprint,snapshot,due_at<0,`
	fields := []any{&e.Mode, &e.Version, &e.seq, &e.fingerprint, &data, &e.inputsChanged}
	const from = ` FROM station_egress_settings WHERE node_id=? AND station_id=?`
	if lock {
		query += `(SELECT phase<>'frozen' FROM endpoint_migration WHERE id=1 FOR SHARE) AS writable` + from + ` FOR UPDATE`
		fields = append(fields, &writable)
	} else {
		query += `current_proxy_node_id,blocked` + from
		fields = append(fields, &proxy, &blocked)
	}
	err := tx.QueryRowContext(ctx, query, s.nodeID, id).Scan(fields...)
	if err == nil {
		if writable {
			e.writeTx = tx
		}
		if err := json.Unmarshal(data, &e.State); err != nil {
			return e, err
		}
		// Old snapshots can be empty. Routing columns remain authoritative;
		// a missing proxy must never turn a fixed binding into direct access.
		if !lock {
			e.Blocked = blocked
			if proxy.Valid {
				e.Current = proxy.String
			} else if e.Mode == "fixed" || e.Current != routeprobe.Direct {
				e.Current = ""
			}
		}
		if e.Routes == nil {
			e.Routes = map[string]*routeprobe.Route{}
		}
	} else if !errors.Is(err, sql.ErrNoRows) {
		return e, err
	}
	// A persisted budget or migrated proxy alone does not pin an endpoint.
	if e.Mode != "auto" && !e.Locked {
		err = tx.QueryRowContext(ctx, `SELECT COALESCE(MAX(id),0) FROM station_endpoints WHERE station_id=? AND is_default AND (SELECT phase FROM endpoint_migration WHERE id=1) IN ('active','frozen')`, id).Scan(&e.EndpointID)
	}
	return e, err
}

func (s *store) writeEgress(ctx context.Context, tx *sql.Tx, e siteEgress) error {
	if e.writeTx != tx {
		if err := allowEndpointWrites(ctx, tx); err != nil {
			return err
		}
	}
	return writeNodeEgress(ctx, tx, s.nodeID, e)
}

func writeNodeEgress(ctx context.Context, tx *sql.Tx, node string, e siteEgress) error {
	data, err := json.Marshal(e.State)
	if err != nil {
		return err
	}
	due := e.Next
	if e.Probe.Status == "compatibility" {
		due = 1<<63 - 1 // Only an explicit invalidation should wake a compatibility site.
	} else if e.EndpointID != 0 && !e.Probe.AwaitingMigrationProbe() {
		if e.Early {
			due = 0
		} else if e.EmergencyDue >= 0 {
			due = min(due, e.EmergencyDue)
		}
	} else if e.EndpointID == 0 {
		for _, r := range e.Routes {
			if r.Until > 0 && r.Until < due {
				due = r.Until
			}
		}
	}
	// Progress/traffic writes must not consume a pending configuration change.
	if e.inputsChanged && e.Mode == "auto" {
		due = -1
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO station_egress_settings(node_id,station_id,mode,current_proxy_node_id,blocked,config_version,sequence_no,due_at,fingerprint,snapshot)
 VALUES(?,?,?,NULLIF(?,'direct'),?,?,?,?,?,?) ON DUPLICATE KEY UPDATE mode=VALUES(mode),current_proxy_node_id=VALUES(current_proxy_node_id),blocked=VALUES(blocked),config_version=VALUES(config_version),sequence_no=VALUES(sequence_no),due_at=VALUES(due_at),fingerprint=VALUES(fingerprint),snapshot=VALUES(snapshot)`,
		node, e.StationID, e.Mode, e.Current, e.Blocked, e.Version, e.seq, due, e.fingerprint, data)
	return err
}

type egressInput struct {
	StationID int64  `json:"station_id"`
	Mode      string `json:"mode"`
	ProxyID   string `json:"proxy_node_id"`
	Version   int64  `json:"config_version"`
}

func (s *store) configureEgress(in egressInput) error {
	if in.StationID <= 0 || (in.Mode == "fixed") != (in.ProxyID != "") {
		return validationError("请选择有效站点和出站方式。")
	}
	err := s.workbenchWrite(context.Background(), configChanged, func(ctx context.Context, tx *sql.Tx) error {
		var base string
		if err := tx.QueryRowContext(ctx, `SELECT base_url FROM stations WHERE id=? FOR UPDATE`, in.StationID).Scan(&base); err == sql.ErrNoRows {
			return validationError("指定站点不存在。")
		} else if err != nil {
			return err
		}
		e, err := s.readEgress(ctx, tx, in.StationID, true)
		if err != nil {
			return err
		}
		if in.Version != e.Version {
			return validationError("出站配置已更改，请刷新后重试。")
		}
		active, err := s.endpointsActive(ctx, tx)
		if err != nil {
			return err
		}
		if active {
			return s.configureJointEgress(ctx, tx, e, in.Mode, time.Now())
		}
		now, old := time.Now(), e.Current
		wasAuto := e.Mode == "auto"
		switch in.Mode {
		case "auto":
			u, err := url.Parse(base)
			if err != nil || !relaytransport.PublicURL(u) {
				return validationError("线路探测要求站点使用公开 HTTPS 地址。")
			}
			if e.Mode == "auto" {
				return nil
			}
		case "stop":
			if e.Mode != "auto" {
				return validationError("线路探测尚未开启。")
			}
			in.Mode = "direct"
			if e.Current != routeprobe.Direct {
				in.Mode = "fixed"
			}
		case "fixed":
			n, err := s.loadProxyNodeByID(ctx, tx, in.ProxyID)
			if err != nil || n.ID != in.ProxyID {
				return validationError("指定代理节点不存在或已不可用。")
			}
			e.Current = n.ID
			e.Routes[n.ID] = &routeprobe.Route{Name: n.Name}
		case "direct":
			e.Current = routeprobe.Direct
		default:
			return validationError("出站方式无效。")
		}
		if e.Mode == "auto" {
			e.Log(now, "配置取消 · 已停止线路探测")
		}
		if old != e.Current {
			e.Log(now, e.Name(old)+" → "+e.Name(e.Current)+" · 管理员指定")
		}
		e.State = routeprobe.State{EndpointID: e.EndpointID, Current: e.Current, Routes: map[string]*routeprobe.Route{}, History: e.History}
		if in.Mode == "fixed" {
			e.Routes[in.ProxyID] = &routeprobe.Route{}
		}
		e.Version++
		e.Mode = in.Mode
		if e.Mode != "auto" && wasAuto {
			e.Probe.Status = "cancelled"
			e.Probe.Phase = "已停止"
			e.Probe.UpdatedAt = now.UnixMilli()
			e.Probe.Reason = "管理员停用探测"
		}
		e.fingerprint = ""
		if e.Mode == "auto" {
			inputs, err := s.probeInputs(ctx, tx, e.StationID, false)
			if err != nil {
				return err
			}
			e.resetInputs(inputs, now)
			nowMS := now.UnixMilli()
			e.Probe = routeprobe.ProbeStatus{Status: "running", Phase: "准备候选", StartedAt: nowMS, UpdatedAt: nowMS, Total: len(inputs.nodes)}
		}
		return s.writeEgress(ctx, tx, e)
	})
	if err == nil {
		s.probes.invalidate(false)
		signalBackground(s.autoWake)
	}
	return err
}

// Stop pins the actual pair under the same row lock as probe publication.
// Health, emergency limits and the last comparison survive mode changes.
func (s *store) configureJointEgress(ctx context.Context, tx *sql.Tx, e siteEgress, mode string, now time.Time) error {
	ms := now.UnixMilli()
	switch mode {
	case "stop":
		if e.Mode != "auto" {
			return validationError("线路探测尚未开启。")
		}
		e.Mode = "direct"
		if e.Current != routeprobe.Direct {
			e.Mode = "fixed"
		}
		e.Locked = true
		e.Next, e.Early = 0, false
		e.Probe = routeprobe.ProbeStatus{Status: "cancelled", Phase: "已停止", UpdatedAt: ms, Reason: "管理员停用探测"}
		e.Log(now, "已停止线路探测 · 锁定 "+e.Name(e.CurrentKey()))
	case "auto":
		if e.Mode == "auto" {
			return nil
		}
		inputs, err := s.probeInputs(ctx, tx, e.StationID, false)
		if err != nil {
			return err
		}
		if inputs.frozen || len(inputs.endpoints) == 0 {
			return validationError("当前没有允许探测的已验证端点，或迁移已冻结。")
		}
		e.Mode, e.Locked = "auto", false
		e.Chosen, e.LastNormalAt, e.Early = false, 0, false
		e.fingerprint = ""
		e.resetInputs(inputs, now)
		e.Next = 0
		e.Probe = routeprobe.ProbeStatus{Status: "running", Phase: "准备候选", StartedAt: ms, UpdatedAt: ms, Total: len(e.Routes)}
	default:
		return validationError("联合选优仅支持开启探测或锁定实际组合。")
	}
	e.Version++
	return s.writeEgress(ctx, tx, e)
}

func (s *store) updateProbeProgress(station, version, seq int64, phase string, done, total int) error {
	return s.transaction(func(ctx context.Context, tx *sql.Tx) error {
		e, err := s.readEgress(ctx, tx, station, true)
		if err != nil {
			return err
		}
		if e.Mode != "auto" || e.Version != version || e.seq != seq || e.Probe.Status != "running" {
			return nil
		}
		e.Probe.Phase, e.Probe.Done, e.Probe.Total = phase, done, total
		e.Probe.UpdatedAt = time.Now().UnixMilli()
		return s.writeEgress(ctx, tx, e)
	})
}

func (s *store) markProbeStatus(j *probeJob, status, reason string) error {
	return s.transaction(func(ctx context.Context, tx *sql.Tx) error {
		e, err := s.readEgress(ctx, tx, j.station, true)
		if err != nil {
			return err
		}
		if e.Mode != "auto" || e.Version != j.version || e.seq != j.seq {
			return nil
		}
		e.Probe.Status = status
		e.Probe.UpdatedAt = time.Now().UnixMilli()
		e.Probe.Reason = reason
		if status == "failed" {
			e.Probe.Error = reason
		}
		return s.writeEgress(ctx, tx, e)
	})
}

func (s *store) markInterruptedProbes() error {
	return s.transaction(func(ctx context.Context, tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, `SELECT station_id FROM station_egress_settings WHERE node_id=? AND mode='auto'`, s.nodeID)
		if err != nil {
			return err
		}
		defer rows.Close()
		var stations []int64
		for rows.Next() {
			var station int64
			if err := rows.Scan(&station); err != nil {
				return err
			}
			stations = append(stations, station)
		}
		if err := rows.Err(); err != nil {
			return err
		}
		for _, station := range stations {
			e, err := s.readEgress(ctx, tx, station, true)
			if err != nil {
				return err
			}
			if e.Probe.Status != "running" {
				continue
			}
			e.Probe.Status = "cancelled"
			e.Probe.Phase = "已中断"
			e.Probe.UpdatedAt = time.Now().UnixMilli()
			e.Probe.Reason = "服务重启导致任务中断"
			e.Next = 0
			if err := s.writeEgress(ctx, tx, e); err != nil {
				return err
			}
		}
		return nil
	})
}

func (s egressSnapshot) allowsModel(group int64, model string) bool {
	return s.admitted == nil || slices.Contains(s.admitted[group], model)
}

type egressSnapshot struct {
	admitted                        map[int64][]string
	node                            *proxysub.Node
	endpointID, endpointVersion     int64
	selectionVersion                int64
	endpointName, baseURL, routeKey string
	connectionID                    int64
	id, name                        string
	version                         int64
	auto                            bool
}

func (s *store) siteEgressNode(ctx context.Context, tx *sql.Tx, station int64) (egressSnapshot, error) {
	e, err := s.readEgress(ctx, tx, station, false)
	if err != nil {
		return egressSnapshot{}, err
	}
	snap := egressSnapshot{auto: e.Mode == "auto", version: e.Version, selectionVersion: e.SelectionVersion, endpointID: e.EndpointID, routeKey: e.CurrentKey()}
	if e.Current != routeprobe.Direct {
		snap.id = e.Current
	}
	if e.Current == "" || e.Blocked {
		return snap, relaytransport.ErrNoRoute
	}
	if e.EndpointID != 0 {
		endpoint, err := s.authorizedEndpoint(ctx, tx, station, e.EndpointID)
		if err != nil {
			return snap, errors.Join(relaytransport.ErrNoRoute, err)
		}
		snap.endpointVersion, snap.baseURL, snap.endpointName, snap.connectionID = endpoint.Version, endpoint.BaseURL, endpoint.Name, endpoint.ConnectionID
		if snap.endpointName == "" {
			snap.endpointName = snap.baseURL
		}
		r := e.Routes[snap.routeKey]
		if r == nil && e.Probe.AwaitingMigrationProbe() {
			r = e.Routes[e.Current]
		}
		if r != nil && snap.auto && !endpoint.Compatibility {
			snap.admitted = r.Admitted
		}
		if r != nil && (r.Until != 0 || r.Removed || r.PendingCoverage || r.Missing) {
			return snap, relaytransport.ErrNoRoute
		}
	} else if active, err := s.endpointsActive(ctx, tx); err != nil {
		return snap, err
	} else if active {
		return snap, relaytransport.ErrNoRoute
	}
	if snap.id != "" {
		snap.node, err = s.loadProxyNodeByID(ctx, tx, snap.id)
		if err != nil {
			if errors.Is(err, relaytransport.ErrProxyUnavailable) {
				// Retain the configured name for failed requests, never the node.
				_ = tx.QueryRowContext(ctx, `SELECT name FROM proxy_nodes WHERE node_id=? AND id=?`, s.nodeID, snap.id).Scan(&snap.name)
			}
			if (snap.auto || e.EndpointID != 0) && errors.Is(err, relaytransport.ErrProxyUnavailable) {
				return snap, relaytransport.ErrNoRoute
			}
			return snap, err
		}
		snap.name = snap.node.Name
	}
	return snap, nil
}

// Re-open a short snapshot just before sending. Never hold this transaction
// across the upstream request, nor replace a stale snapshot with another route.
func (s *store) recheckEgress(ctx context.Context, station int64, snap egressSnapshot) error {
	return s.relayStationTransaction(ctx, func(ctx context.Context, tx *sql.Tx) error {
		return s.recheckEgressTx(ctx, tx, station, snap)
	})
}

func (s *store) recheckEgressTx(ctx context.Context, tx *sql.Tx, station int64, snap egressSnapshot) error {
	current, err := s.siteEgressNode(ctx, tx, station)
	if err != nil {
		return err
	}
	return snap.checkCurrent(current)
}

func (snap egressSnapshot) checkCurrent(current egressSnapshot) error {
	if current.version != snap.version || current.selectionVersion != snap.selectionVersion || current.id != snap.id || current.endpointID != snap.endpointID || current.endpointVersion != snap.endpointVersion || current.baseURL != snap.baseURL || current.connectionID != snap.connectionID {
		return relaytransport.ErrNoRoute
	}
	return nil
}

func (s egressSnapshot) mode() string {
	if s.id != "" {
		return "proxy"
	}
	return "direct"
}

type egressView struct {
	Sites []siteEgress    `json:"sites"`
	Nodes []proxyNodeView `json:"nodes"`
	Node  string          `json:"node"`
}

func (s *store) egressView() (egressView, error) {
	m, err := s.proxyManagement()
	if err != nil {
		return egressView{}, err
	}
	v := egressView{Sites: []siteEgress{}, Nodes: m.Nodes, Node: s.node + " · " + shortNodeID(s.nodeID)}
	names := map[string]string{routeprobe.Direct: "直连"}
	for _, n := range m.Nodes {
		if n.Available {
			names[n.ID] = n.Name
		}
	}
	err = s.transaction(func(ctx context.Context, tx *sql.Tx) error {
		active, err := s.endpointsActive(ctx, tx)
		if err != nil {
			return err
		}
		for _, b := range m.Bindings {
			e, err := s.readEgress(ctx, tx, b.StationID, false)
			if err != nil {
				return err
			}
			e.Prune(time.Now())
			e.StationName = b.StationName
			if _, ok := names[e.Current]; !ok {
				e.Blocked = true
			}
			// Enabling auto mode resets Next to zero and wakes the scheduler. Keep
			// this short hand-off window visible as probing so the API does not
			// briefly report an enabled site as idle before the worker claims it.
			e.Probing = e.Mode == "auto" && e.Probe.Status != "compatibility" && (e.Next == 0 || s.probes.running(e.StationID, e.Version))
			cutoff := time.Now().Add(-2 * time.Minute).UnixMilli()
			for id, r := range e.Routes {
				r.Failures = slices.DeleteFunc(r.Failures, func(stamp int64) bool { return stamp < cutoff })
				node, _ := routeprobe.SplitRouteKey(id)
				if name, ok := names[node]; ok {
					r.Name = name
				} else if !r.Removed {
					delete(e.Routes, id)
				}
			}
			if active {
				if err := s.populateEgressView(ctx, tx, &e, time.Now()); err != nil {
					return err
				}
			}
			v.Sites = append(v.Sites, e)
		}
		return nil
	})
	return v, err
}
