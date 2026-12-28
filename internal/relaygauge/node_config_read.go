package relaygauge

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"relaygauge/internal/proxysub"
	"relaygauge/internal/routeprobe"
)

// Load each collection in one query, not once per station or model. No locking
// reads here: they would escape the consistent read view during synchronization.
func (s *store) readConfig(ctx context.Context, tx *sql.Tx, c *nodeConfig, scope configScope) error {
	if scope&configStations != 0 {
		if err := s.readStations(ctx, tx, c); err != nil {
			return err
		}
	}
	if scope&configNetwork != 0 {
		if err := s.readNetwork(ctx, tx, c); err != nil {
			return err
		}
	}
	if scope&(configNetwork|configEgress) != 0 {
		if err := s.readConfigEgress(ctx, tx, c); err != nil {
			return err
		}
	}
	if scope&configRoutes != 0 {
		var raw []byte
		if err := tx.QueryRowContext(ctx, `SELECT s.key_digest,k.ciphertext,COALESCE(s.group_id,0),r.routes_json FROM (SELECT 1 id) seed
 LEFT JOIN codex_relay_settings s ON s.id=seed.id LEFT JOIN codex_model_routes r ON r.id=seed.id `+codexSecretJoin).Scan(&c.digest, &c.clientSecret, &c.groupID, &raw); err != nil {
			return err
		}
		var err error
		if c.channels, err = loadCodexRouteChannels(ctx, tx, raw); err != nil {
			return err
		}
	}
	if scope == configAll {
		var err error
		if c.dailyTime, err = s.readDailyTime(ctx, tx); err != nil {
			return err
		}
	}
	if scope&configSettings != 0 {
		if err := s.readRuntimeSettings(ctx, tx, c); err != nil {
			return err
		}
	}
	if scope&configPrices != 0 {
		var err error
		if c.priceSchedule, err = s.readPriceSchedule(ctx, tx); err != nil {
			return err
		}
		if c.prices, err = readPrices(ctx, tx); err != nil {
			return err
		}
	}
	if scope&configReviews != 0 {
		var err error
		if c.judgments, err = routeJudgments(ctx, tx, detectionTarget{}); err != nil {
			return err
		}
	}
	return nil
}

func (s *store) readStations(ctx context.Context, tx *sql.Tx, c *nodeConfig) error {
	var state benchmarkState
	if err := s.loadWorkbenchConfig(ctx, tx, &state, nil); err != nil {
		return err
	}
	c.stations = make(map[int64]stationView, len(state.Stations))
	c.groups = make(map[int64]nodeGroup)
	for _, st := range state.Stations {
		c.stations[st.ID] = st
		for _, g := range st.Groups {
			c.groups[g.ID] = nodeGroup{groupView: g, active: true, stationID: st.ID}
		}
	}
	if err := c.readQuoteSites(ctx, tx); err != nil {
		return err
	}
	c.connections = make(map[int64]relayConnection)
	rows, err := tx.QueryContext(ctx, `SELECT `+relayConnectionFields+`,session_ciphertext IS NOT NULL FROM relay_connections WHERE station_id IS NOT NULL`)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var connected bool
		v, err := scanRelayConnection(rows, &connected)
		if err != nil {
			return err
		}
		if _, ok := c.stations[v.StationID]; !ok || strings.TrimSpace(v.AccountID) == "" {
			return errConfigConflict
		}
		v.Connected = connected
		c.connections[v.StationID] = v
	}
	if err := rows.Err(); err != nil {
		return err
	}
	rows, err = tx.QueryContext(ctx, `SELECT g.id,g.station_id,g.active,k.ciphertext,COALESCE(b.connection_id,0),COALESCE(b.remote_id,''),COALESCE(b.remote_key_id,''),COALESCE(b.stable_id,0),qa.group_key,q.multiplier,q.multiplier,r.identity_hash,COALESCE(sc.endpoint_id,0),COALESCE(DATE_FORMAT(qt.updated_at,'%Y-%m-%dT%H:%i:%s.%fZ'),'')
 FROM station_groups g LEFT JOIN station_group_secrets k ON k.group_id=g.id AND g.active
 LEFT JOIN relay_group_bindings b ON b.group_id=g.id `+qualityAliasJoin+` LEFT JOIN relay_group_quotes q ON q.group_id=g.id
 LEFT JOIN relay_connections r ON r.id=b.connection_id LEFT JOIN endpoint_stale_catalogs sc ON sc.group_id=g.id
 LEFT JOIN relay_quote_times qt ON qt.group_id=g.id AND qt.multiplier=q.multiplier`)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var v nodeGroup
		var sealed []byte
		if err = rows.Scan(&v.ID, &v.stationID, &v.active, &sealed, &v.connectionID, &v.remoteID, &v.remoteKeyID, &v.stableID, &v.qualityAlias, &v.quote, &v.quoteExact, &v.identity, &v.staleEndpointID, &v.quoteAt); err != nil {
			return err
		}
		conn := c.connections[v.stationID]
		if _, ok := c.stations[v.stationID]; !ok || v.connectionID != 0 && v.connectionID != conn.ID {
			return errConfigConflict
		}
		if v.connectionID != 0 {
			v.provider = conn.Provider
		}
		if v.active {
			v.groupView = c.groups[v.ID].groupView
			if v.ID == 0 {
				return errConfigConflict
			}
			v.key, err = s.decryptGroupKey(v.ID, sealed)
			if err != nil {
				return err
			}
			v.credential = credentialVersion(sealed)
			v.fingerprintSeal = sealed
		}
		c.groups[v.ID] = v
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if err := tx.QueryRowContext(ctx, "SELECT phase FROM endpoint_migration WHERE id=1").Scan(&c.phase); err != nil {
		return err
	}
	c.endpoints = make(map[int64][]stationEndpoint)
	rows, err = tx.QueryContext(ctx, `SELECT `+endpointColumns+`,station_id FROM station_endpoints WHERE status<>'deleted' ORDER BY id`)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		ep, err := scanStationEndpoint(rows, 0)
		if err != nil {
			return err
		}
		c.endpoints[ep.StationID] = append(c.endpoints[ep.StationID], ep)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	c.catalogs = make(map[[2]int64]nodeCatalog)
	rows, err = tx.QueryContext(ctx, `SELECT e.id,k.group_id,c.models,c.observed_at,c.confirmed
 FROM endpoint_group_catalogs c JOIN station_endpoints e ON e.id=c.endpoint_id
 JOIN station_group_secrets k ON k.group_id=c.group_id
 JOIN station_groups g ON g.id=k.group_id AND g.station_id=e.station_id AND g.active
 WHERE e.status<>'deleted' AND c.binding=`+catalogBinding)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var pair [2]int64
		var v nodeCatalog
		var data []byte
		if err := rows.Scan(&pair[0], &pair[1], &data, &v.observed, &v.confirmed); err != nil {
			return err
		}
		if err := json.Unmarshal(data, &v.models); err != nil {
			return err
		}
		c.catalogs[pair] = v
	}
	return rows.Err()
}

func (s *store) readNetwork(ctx context.Context, tx *sql.Tx, c *nodeConfig) error {
	c.subscriptions = make(map[int64]proxySubscriptionView)
	rows, err := tx.QueryContext(ctx, `SELECT id,name,url_ciphertext,auto_refresh_hours,status,last_refresh_at FROM proxy_subscriptions WHERE node_id=?`, s.nodeID)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		v := proxySubscriptionView{members: make(map[string]bool)}
		var sealed []byte
		var last sql.NullTime
		if err := rows.Scan(&v.ID, &v.Name, &sealed, &v.AutoRefreshHours, &v.Status, &last); err != nil {
			return err
		}
		raw, err := s.openProxyValue("subscription", fmt.Sprint(v.ID), sealed)
		if err != nil {
			return err
		}
		v.URL = string(raw)
		if last.Valid {
			at := last.Time.UTC().Format(time.RFC3339Nano)
			v.LastRefreshAt = &at
		}
		c.subscriptions[v.ID] = v
	}
	if err := rows.Err(); err != nil {
		return err
	}
	c.nodes = make(map[string]*proxysub.Node)
	rows, err = tx.QueryContext(ctx, `SELECT id,name,type,server,port,tls,secret_ciphertext,source_type,COALESCE(proxy_url,''),subscription_id FROM proxy_nodes WHERE node_id=? AND available=1`, s.nodeID)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var v proxysub.Node
		var sealed []byte
		var source string
		var sub sql.NullInt64
		if err := rows.Scan(&v.ID, &v.Name, &v.Type, &v.Server, &v.Port, &v.TLS, &sealed, &source, &v.ProxyURL, &sub); err != nil {
			return err
		}
		if _, ok := c.subscriptions[sub.Int64]; sub.Valid && !ok {
			return errConfigConflict
		}
		if source != "external" {
			credentials, err := s.proxyCredentials(v.ID, sealed)
			if err != nil {
				return err
			}
			v.Username, v.Password, v.VLESS = credentials.Username, credentials.Password, credentials.VLESS
		}
		c.nodes[v.ID] = &v
		if sub.Valid {
			c.subscriptions[sub.Int64].members[v.ID] = true
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if c.priceProxy, err = s.priceProxy(ctx, tx); err != nil {
		return err
	}
	return nil
}

func (s *store) readConfigEgress(ctx context.Context, tx *sql.Tx, c *nodeConfig) error {
	c.egress = make(map[int64]siteEgress)
	rows, err := tx.QueryContext(ctx, `SELECT e.station_id,e.mode,e.config_version,e.sequence_no,e.fingerprint,e.snapshot,e.current_proxy_node_id,e.blocked,COALESCE(n.name,'')
 FROM station_egress_settings e LEFT JOIN proxy_nodes n ON n.node_id=e.node_id AND n.id=e.current_proxy_node_id
 WHERE e.node_id=?`, s.nodeID)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var e siteEgress
		var data []byte
		var proxy sql.NullString
		var blocked bool
		if err := rows.Scan(&e.StationID, &e.Mode, &e.Version, &e.seq, &e.fingerprint, &data, &proxy, &blocked, &e.proxyName); err != nil {
			return err
		}
		e.State = routeprobe.State{Current: routeprobe.Direct, Routes: map[string]*routeprobe.Route{}}
		if err := json.Unmarshal(data, &e.State); err != nil {
			return err
		}
		if e.Routes == nil {
			e.Routes = map[string]*routeprobe.Route{}
		}
		e.Blocked = blocked
		if proxy.Valid {
			e.Current = proxy.String
		} else if e.Mode == "fixed" || e.Current != routeprobe.Direct {
			e.Current = ""
		}
		c.egress[e.StationID] = e
	}
	return rows.Err()
}

func (s *store) readRuntimeSettings(ctx context.Context, tx *sql.Tx, c *nodeConfig) error {
	var err error
	if c.proxyURL, err = s.loadUpstreamProxyURL(ctx, tx); err != nil {
		return err
	}
	if c.timeouts, err = loadDetectionTimeoutSettings(ctx, tx, s.nodeID); err != nil {
		return err
	}
	if c.auto, err = readAutoPelican(ctx, tx, false); err != nil {
		return err
	}
	if c.quality, err = readCodexQuality(ctx, tx); err != nil {
		return err
	}
	c.fingerprint = defaultFingerprintPolicy()
	var raw []byte
	if err = tx.QueryRowContext(ctx, `SELECT settings,cycle FROM model_fingerprint_policy WHERE id=1`).Scan(&raw, &c.fingerprintCycle); err != nil {
		return err
	}
	if len(raw) > 0 {
		if err = json.Unmarshal(raw, &c.fingerprint); err != nil {
			return err
		}
	}
	c.fingerprint.Enabled = c.quality.FingerprintEnabled
	if err = c.fingerprint.validate(); err != nil {
		return err
	}
	if err = tx.QueryRowContext(ctx, `SELECT enabled,interval_minutes,COALESCE((SELECT default_model FROM model_settings WHERE id=1),?) FROM review_reminder_settings WHERE id=1`, initialDefaultGPTModel).Scan(&c.reminders.Enabled, &c.reminders.IntervalMinutes, &c.defaultModel); err != nil {
		return err
	}
	c.feishu = feishuRobot{}
	err = tx.QueryRowContext(ctx, `SELECT credentials FROM feishu_robot WHERE id=1`).Scan(&c.feishu.sealed)
	if err == nil {
		data, err := s.openRelayValue("feishu", nil, c.feishu.sealed)
		if err != nil {
			return err
		}
		if err = json.Unmarshal(data, &c.feishu); err != nil {
			return err
		}
	} else if !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	rows, err := tx.QueryContext(ctx, `SELECT channel,enabled,events_json FROM notification_subscriptions`)
	if err != nil {
		return err
	}
	defer rows.Close()
	c.notifications = make(map[string]notificationSubscription)
	for rows.Next() {
		var channel string
		var sub notificationSubscription
		if err = rows.Scan(&channel, &sub.Enabled, &raw); err != nil {
			return err
		}
		if err = json.Unmarshal(raw, &sub.Events); err != nil {
			return err
		}
		c.notifications[channel] = sub
	}
	return rows.Err()
}

func (c *nodeConfig) validate() error {
	if len(c.digest) != 0 && len(c.digest) != 32 {
		return errConfigConflict
	}
	for _, st := range c.stations {
		for _, group := range st.Groups {
			g := c.groups[group.ID]
			if !g.active || g.stationID != st.ID || g.key == "" || g.connectionID != 0 && g.connectionID != c.connections[st.ID].ID {
				return errConfigConflict
			}
		}
	}
	for station := range c.egress {
		if _, ok := c.stations[station]; !ok {
			return errConfigConflict
		}
	}
	if c.priceProxy.Available && c.nodes[c.priceProxy.ID] == nil {
		return errConfigConflict
	}
	for station, eps := range c.endpoints {
		conn := c.connections[station]
		if _, ok := c.stations[station]; !ok {
			return errConfigConflict
		}
		defaults := 0
		for _, ep := range eps {
			if ep.Default {
				defaults++
			}
			if ep.Authorized && (ep.ConnectionID != conn.ID || ep.AccountID != conn.AccountID) {
				return errConfigConflict
			}
		}
		if defaults > 1 {
			return errConfigConflict
		}
	}
	for _, ids := range c.channels {
		for _, id := range ids {
			if _, ok := c.groups[id]; !ok {
				return errConfigConflict
			}
		}
	}
	return nil
}
