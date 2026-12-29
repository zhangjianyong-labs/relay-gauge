package relaygauge

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"maps"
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
	proxyName           string // Audit label only; a disabled proxy is not in nodeConfig.nodes.
	writeTx             *sql.Tx
}

func (s *store) readEgress(ctx context.Context, tx *sql.Tx, id int64, lock bool) (siteEgress, error) {
	e := siteEgress{StationID: id, Mode: "direct", State: routeprobe.State{Current: routeprobe.Direct, Routes: map[string]*routeprobe.Route{}}}
	// Configuration writes lock the rollback barrier with the row. Read-only
	// consumers also need the original binding columns for older snapshots.
	var writable, blocked bool
	var proxy sql.NullString
	var data []byte
	query := `SELECT mode,config_version,sequence_no,fingerprint,snapshot,`
	fields := []any{&e.Mode, &e.Version, &e.seq, &e.fingerprint, &data}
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
	// Keep the legacy deadline column for migration; scheduling is local.
	_, err = tx.ExecContext(ctx, `INSERT INTO station_egress_settings(node_id,station_id,mode,current_proxy_node_id,blocked,config_version,sequence_no,due_at,fingerprint,snapshot)
 VALUES(?,?,?,NULLIF(?,'direct'),?,?,?,?,?,?) ON DUPLICATE KEY UPDATE mode=VALUES(mode),current_proxy_node_id=VALUES(current_proxy_node_id),blocked=VALUES(blocked),config_version=VALUES(config_version),sequence_no=VALUES(sequence_no),due_at=VALUES(due_at),fingerprint=VALUES(fingerprint),snapshot=VALUES(snapshot)`,
		node, e.StationID, e.Mode, e.Current, e.Blocked, e.Version, e.seq, e.Next, e.fingerprint, data)
	return err
}

type egressInput struct {
	StationID int64  `json:"station_id"`
	Mode      string `json:"mode"`
	ProxyID   string `json:"proxy_node_id"`
	Version   int64  `json:"config_version"`
}

// The local generation and the actual pair are stable until commit. Store a
// compact restart record; only the local publisher receives the live copy.
func (s *store) editEgress(id, version int64, save bool, edit func(*siteEgress, *nodeConfig) error) error {
	apply := func(ctx context.Context, tx *sql.Tx, c *nodeConfig) error {
		s.probes.mu.Lock()
		site := s.probes.sites[id]
		if site == nil {
			s.probes.mu.Unlock()
			return validationError("指定站点不存在。")
		}
		e := site.clone()
		s.probes.mu.Unlock()
		if version != e.Version {
			return validationError("出站配置已更改，请刷新后重试。")
		}
		if err := edit(&e, c); err != nil {
			return err
		}
		if !save || e.Version == version {
			return nil
		}
		if err := s.writeEgress(ctx, tx, e.checkpoint()); err != nil {
			return err
		}
		c.egress = maps.Clone(c.egress)
		c.egress[id] = e
		_, err := tx.ExecContext(ctx, configChanged)
		return err
	}
	if save {
		return s.commitConfig(context.Background(), apply)
	}
	s.config.mu.Lock()
	defer s.config.mu.Unlock()
	c, err := s.currentConfig()
	if err != nil {
		return err
	}
	return apply(context.Background(), nil, c)
}

func (s *store) configureEgress(in egressInput) error {
	if in.StationID <= 0 || (in.Mode == "fixed") != (in.ProxyID != "") {
		return validationError("请选择有效站点和出站方式。")
	}
	err := s.editEgress(in.StationID, in.Version, true, func(e *siteEgress, c *nodeConfig) error {
		base := c.stations[in.StationID].BaseURL
		if c.phase == "active" || c.phase == "frozen" {
			return s.configureJointEgress(c, e, in.Mode, time.Now())
		}
		now, old := time.Now(), e.Current
		wasAuto := e.Mode == "auto"
		stoppedBlocked := in.Mode == "stop" && e.Blocked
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
			n := c.nodes[in.ProxyID]
			if n == nil || n.ID != in.ProxyID {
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
		// Stopping a failed route pins the failure too. Only an explicit
		// new binding or an automatic recovery may reopen it.
		e.State = routeprobe.State{EndpointID: e.EndpointID, Current: e.Current, Routes: map[string]*routeprobe.Route{}, History: e.History,
			SelectionVersion: e.SelectionVersion, Blocked: stoppedBlocked, Locked: stoppedBlocked}
		if in.Mode == "fixed" {
			e.Routes[e.Current] = &routeprobe.Route{}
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
			inputs := s.probeInputs(c, e.StationID)
			e.resetInputs(inputs, now)
			nowMS := now.UnixMilli()
			e.Probe = routeprobe.ProbeStatus{Status: "running", Phase: "准备候选", StartedAt: nowMS, UpdatedAt: nowMS, Total: len(inputs.nodes)}
		}
		return nil
	})
	if err == nil {
		s.probes.invalidate(false)
		s.wakeScheduler()
	}
	return err
}

// Stop pins the actual pair under the same local lock as probe publication.
// Health, emergency limits and the last comparison survive mode changes.
func (s *store) configureJointEgress(c *nodeConfig, e *siteEgress, mode string, now time.Time) error {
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
		inputs := s.probeInputs(c, e.StationID)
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
	return nil
}

func (s *store) updateProbeProgress(station, version, seq int64, phase string, done, total int) error {
	p := &s.probes
	p.mu.Lock()
	defer p.mu.Unlock()
	e := p.sites[station]
	if e != nil && e.Mode == "auto" && e.Version == version && e.seq == seq && e.Probe.Status == "running" {
		e.Probe.Phase, e.Probe.Done, e.Probe.Total = phase, done, total
		e.Probe.UpdatedAt = time.Now().UnixMilli()
	}
	return nil
}

func (s *store) markProbeStatus(j *probeJob, status, reason string) error {
	p := &s.probes
	p.mu.Lock()
	defer p.mu.Unlock()
	e := p.sites[j.station]
	if e != nil && e.Mode == "auto" && e.Version == j.version && e.seq == j.seq {
		e.Probe.Status = status
		e.Probe.UpdatedAt = time.Now().UnixMilli()
		e.Probe.Reason = reason
		if status == "failed" {
			e.Probe.Error = reason
		}
	}
	return nil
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
	if err := ctx.Err(); err != nil {
		return egressSnapshot{}, err
	}
	c, err := s.currentConfig()
	if err != nil {
		return egressSnapshot{}, err
	}
	return s.configEgressNode(c, station)
}

func (s *store) configEgressNode(c *nodeConfig, station int64) (egressSnapshot, error) {
	p := &s.probes
	p.mu.Lock()
	defer p.mu.Unlock()
	current, err := s.currentConfig()
	if err != nil {
		return egressSnapshot{}, err
	}
	if c != current || p.sites[station] == nil {
		return egressSnapshot{}, relaytransport.ErrNoRoute
	}
	return c.routeSnapshot(p.sites[station].siteEgress)
}

func (c *nodeConfig) routeSnapshot(e siteEgress) (egressSnapshot, error) {
	snap := egressSnapshot{auto: e.Mode == "auto", version: e.Version, selectionVersion: e.SelectionVersion, endpointID: e.EndpointID, routeKey: e.CurrentKey()}
	if e.Current != routeprobe.Direct {
		snap.id = e.Current
	}
	if e.Current == "" || e.Blocked {
		return snap, relaytransport.ErrNoRoute
	}
	if e.EndpointID != 0 {
		endpoint, ok := c.endpoint(e.StationID, e.EndpointID)
		if !ok {
			return snap, relaytransport.ErrNoRoute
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
	} else if c.phase == "active" || c.phase == "frozen" {
		return snap, relaytransport.ErrNoRoute
	}
	if snap.id != "" {
		snap.node = copyProbeNode(c.nodes[snap.id])
		if snap.node == nil {
			return snap, relaytransport.ErrNoRoute
		}
		snap.name = snap.node.Name
	}
	return snap, nil
}

func (s *store) recheckEgress(ctx context.Context, station int64, snap egressSnapshot) error {
	return s.recheckEgressTx(ctx, nil, station, snap)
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
