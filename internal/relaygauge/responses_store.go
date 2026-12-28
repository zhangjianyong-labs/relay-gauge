package relaygauge

import (
	"cmp"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"time"

	"relaygauge/internal/relaytransport"
	"relaygauge/internal/responses"
)

type codexRelayGroup struct {
	StationID int64             `json:"station_id"`
	ID        int64             `json:"id"`
	Station   string            `json:"station"`
	Name      string            `json:"name"`
	Models    []string          `json:"models"`
	Judgments map[string]string `json:"judgments,omitempty"`
}

type codexRelaySettings struct {
	GroupID       int64              `json:"group_id"`
	KeyID         string             `json:"key_id"`
	KeyViewable   bool               `json:"key_viewable"`
	Routes        map[string]int64   `json:"routes"`
	RouteChannels map[string][]int64 `json:"route_channels"`
	Groups        []codexRelayGroup  `json:"groups"`
}

const codexStationGroupSQL = "FROM station_groups g JOIN stations s ON s.id = g.station_id"

const codexGroupSourceSQL = codexStationGroupSQL + `
	JOIN relay_group_bindings b ON b.group_id = g.id
	JOIN station_group_secrets k ON k.group_id = g.id
	JOIN station_group_models m ON m.group_id = g.id AND BINARY m.base_url = BINARY s.base_url
	WHERE g.active = 1 AND b.unavailable = 0 AND b.remote_key_id <> ''`

// An older instance can rotate or revoke the key by updating only the digest.
const codexSecretJoin = `LEFT JOIN codex_client_secret k ON k.id = s.id AND k.key_digest = s.key_digest`

func lockCodexModelRoutes(ctx context.Context, tx *sql.Tx) ([]byte, error) {
	// NULL allows another instance to import its legacy file when this instance has none.
	if _, err := tx.ExecContext(ctx, `INSERT INTO codex_model_routes (id)
		VALUES (1) ON DUPLICATE KEY UPDATE id = id`); err != nil {
		return nil, err
	}
	var data []byte
	err := tx.QueryRowContext(ctx, "SELECT routes_json FROM codex_model_routes WHERE id = 1 FOR UPDATE").Scan(&data)
	return data, err
}

func writeCodexModelRoutes(ctx context.Context, tx *sql.Tx, routes map[string]int64) error {
	channels := make(map[string][]int64, len(routes))
	for model, groupID := range routes {
		channels[model] = []int64{groupID}
	}
	return writeCodexRouteChannels(ctx, tx, channels)
}

// loadCodexRouteChannels reads the new ordered table while retaining the old
// JSON map as the compatibility source for databases upgraded in place. If an
// older process changed the legacy map, the whole map wins so stale channel
// rows cannot resurrect a removed route or hide a newly added one.
type routeQueryer interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}

func loadCodexRouteChannels(ctx context.Context, tx routeQueryer, data []byte) (map[string][]int64, error) {
	legacy, err := decodeCodexModelRoutes(data)
	if err != nil {
		return nil, err
	}
	channels := make(map[string][]int64, len(legacy))
	for model, groupID := range legacy {
		channels[model] = []int64{groupID}
	}
	rows, err := tx.QueryContext(ctx, `SELECT model, position, group_id
		FROM codex_model_route_channels ORDER BY model, position`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	stored := make(map[string][]int64)
	for rows.Next() {
		var model string
		var position uint
		var groupID int64
		if err := rows.Scan(&model, &position, &groupID); err != nil {
			return nil, err
		}
		stored[model] = append(stored[model], groupID)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	compatible := len(stored) == len(legacy)
	if compatible {
		for model, legacyGroup := range legacy {
			list, ok := stored[model]
			if !ok || len(list) == 0 || list[0] != legacyGroup {
				compatible = false
				break
			}
		}
	}
	if compatible {
		for model, list := range stored {
			channels[model] = list
		}
	}
	return channels, nil
}

func writeCodexRouteChannels(ctx context.Context, tx *sql.Tx, channels map[string][]int64) error {
	legacy := make(map[string]int64, len(channels))
	for model, list := range channels {
		if len(list) > 0 && list[0] > 0 {
			legacy[model] = list[0]
		}
	}
	data, err := json.Marshal(legacy)
	if err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, "UPDATE codex_model_routes SET routes_json = ? WHERE id = 1", data); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, "DELETE FROM codex_model_route_channels"); err != nil {
		return err
	}
	for model, list := range channels {
		for position, groupID := range list {
			if groupID <= 0 {
				continue
			}
			if _, err := tx.ExecContext(ctx, `INSERT INTO codex_model_route_channels (model, position, group_id) VALUES (?, ?, ?)`, model, position, groupID); err != nil {
				return err
			}
		}
	}
	return nil
}

func decodeCodexModelRoutes(data []byte) (map[string]int64, error) {
	routes := make(map[string]int64)
	if len(data) == 0 {
		return routes, nil
	}
	err := json.Unmarshal(data, &routes)
	return routes, err
}

func codexGroupModels(data []byte) ([]string, error) {
	var models []string
	if err := json.Unmarshal(data, &models); err != nil {
		return nil, err
	}
	models = filterGPTModels(models)
	if models == nil {
		models = []string{}
	}
	return models, nil
}

func (s *store) bootstrapCodexRelay(dir string) error {
	return s.transaction(func(ctx context.Context, tx *sql.Tx) error {
		data, err := lockCodexModelRoutes(ctx, tx)
		if err != nil || data != nil {
			return err
		}
		var groupID sql.NullInt64
		err = tx.QueryRowContext(ctx, "SELECT group_id FROM codex_relay_settings WHERE id = 1 FOR UPDATE").Scan(&groupID)
		if errors.Is(err, sql.ErrNoRows) {
			var found bool
			groupID.Int64, found, err = s.importLegacyCodexRelay(ctx, tx, dir)
			if err != nil || !found {
				return err
			}
			groupID.Valid = groupID.Int64 > 0
		} else if err != nil {
			return err
		}

		routes := make(map[string]int64)
		if groupID.Valid {
			// Preserve previously known models even if their group is temporarily unavailable.
			var cached []byte
			err := tx.QueryRowContext(ctx, "SELECT models_json FROM station_group_models WHERE group_id = ?", groupID.Int64).Scan(&cached)
			if err != nil && !errors.Is(err, sql.ErrNoRows) {
				return err
			}
			if cached != nil {
				models, err := codexGroupModels(cached)
				if err != nil {
					return err
				}
				for _, model := range models {
					routes[model] = groupID.Int64
				}
			}
		}
		return writeCodexModelRoutes(ctx, tx, routes)
	})
}

func (s *store) importLegacyCodexRelay(ctx context.Context, tx *sql.Tx, dir string) (int64, bool, error) {
	data, err := os.ReadFile(filepath.Join(dir, "codex-relay.json"))
	if errors.Is(err, os.ErrNotExist) {
		return 0, false, nil
	}
	if err != nil {
		return 0, false, err
	}
	var config struct {
		GroupID   int64  `json:"group_id"`
		ClientKey string `json:"client_key"`
	}
	if json.Unmarshal(data, &config) != nil || config.GroupID < 0 || config.ClientKey == "" || !validAPIKey(config.ClientKey) {
		return 0, false, errors.New("codex-relay.json 需要有效的客户端 Key 和非负的 group_id")
	}
	digest := sha256.Sum256([]byte(config.ClientKey))
	_, err = tx.ExecContext(ctx, "INSERT INTO codex_relay_settings (id, group_id, key_digest) VALUES (1, NULLIF(?, 0), ?)",
		config.GroupID, digest[:])
	if err == nil {
		err = s.saveCodexSecret(ctx, tx, digest[:], config.ClientKey)
	}
	return config.GroupID, err == nil, err
}

func (s *store) codexRelaySettings() (codexRelaySettings, error) {
	settings := codexRelaySettings{Groups: []codexRelayGroup{}}
	c, err := s.currentConfig()
	if err != nil {
		return settings, err
	}
	settings.GroupID, settings.KeyID, settings.KeyViewable = c.groupID, codexKeyID(c.digest), c.clientSecret != nil
	settings.Routes = make(map[string]int64, len(c.channels))
	settings.RouteChannels = make(map[string][]int64, len(c.channels))
	for model, ids := range c.channels {
		if len(ids) > 0 {
			settings.Routes[model] = ids[0]
		}
		settings.RouteChannels[model] = slices.Clone(ids)
	}
	for _, id := range slices.Sorted(maps.Keys(c.stations)) {
		st := c.stations[id]
		for _, g := range st.Groups {
			if g.CodexRoutable {
				group := codexRelayGroup{StationID: id, ID: g.ID, Station: st.Name, Name: g.Name, Models: slices.Clone(g.Models), Judgments: make(map[string]string)}
				for _, model := range g.Models {
					key := c.groups[g.ID].qualityKey(detectionTarget{id, g.ID, model}, "manual")
					if verdict := c.judgments[key].Judgment; verdict != nil {
						group.Judgments[model] = *verdict
					}
				}
				settings.Groups = append(settings.Groups, group)
			}
		}
	}
	slices.SortStableFunc(settings.Groups, func(a, b codexRelayGroup) int { return cmp.Compare(a.Station, b.Station) })
	return settings, nil
}

func (s *store) validateRouteModels(ctx context.Context, tx *sql.Tx, groupID int64, model string) ([]string, error) {
	var cached, sealed []byte
	var base, remote, remoteKey string
	var conn int64
	var stationID int64
	err := tx.QueryRowContext(ctx, "SELECT s.id, m.models_json, k.ciphertext,s.base_url,b.connection_id,b.remote_id,b.remote_key_id "+codexGroupSourceSQL+" AND g.id = ?", groupID).
		Scan(&stationID, &cached, &sealed, &base, &conn, &remote, &remoteKey)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, validationError("请选择可用的已导入中转分组。")
	}
	if err != nil {
		return nil, err
	}
	if _, err := s.decryptGroupKey(groupID, sealed); err != nil {
		return nil, validationError("所选中转分组的专用 Key 不可用。")
	}
	models, err := codexGroupModels(cached)
	if err != nil {
		return nil, err
	}
	local, err := s.currentConfig()
	if err != nil {
		return nil, err
	}
	g := local.groups[groupID]
	if !g.active || !g.CodexRoutable || g.stationID != stationID || local.stations[stationID].BaseURL != base ||
		!slices.Equal(g.Models, models) || g.credential != credentialVersion(sealed) || g.connectionID != conn ||
		g.remoteID != remote || g.remoteKeyID != remoteKey {
		return nil, errConfigConflict
	}
	if model != "" {
		if !slices.Contains(models, model) {
			return nil, validationError("所选中转分组不支持该模型。")
		}
		models = []string{model}
	} else if len(models) == 0 {
		return nil, validationError("所选中转分组没有可用模型。")
	}
	for _, name := range models {
		if !responses.HasCodexModelMetadata(name) {
			return nil, validationError("模型「" + name + "」没有对应的 Codex CLI 目录元数据，请更新模型目录映射后重试。")
		}
	}
	return models, nil
}

func (s *store) saveCodexRelayGroup(groupID int64) error {
	err := s.editConfig(context.Background(), configRoutes, func(ctx context.Context, tx *sql.Tx, local, db *nodeConfig) error {
		if local.groupID != db.groupID || !maps.EqualFunc(local.channels, db.channels, slices.Equal[[]int64]) {
			return errConfigConflict
		}
		if _, err := lockCodexModelRoutes(ctx, tx); err != nil {
			return err
		}
		models, err := s.validateRouteModels(ctx, tx, groupID, "")
		if err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, "INSERT INTO codex_relay_settings (id, group_id) VALUES (1, ?) ON DUPLICATE KEY UPDATE group_id = ?", groupID, groupID)
		if err != nil {
			return err
		}
		routes := make(map[string]int64, len(models))
		for _, model := range models {
			routes[model] = groupID
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM codex_quality_pauses`); err != nil {
			return err
		}
		return writeCodexModelRoutes(ctx, tx, routes)
	})
	if err == nil {
		s.wakeScheduler()
	}
	return err
}

func (s *store) saveCodexModelRoute(model string, groupID int64) error {
	return s.saveCodexModelChannels(model, []int64{groupID})
}

func (s *store) saveCodexModelChannels(model string, groupIDs []int64) error {
	if err := validateGPTModel(model); err != nil {
		return err
	}
	if !responses.HasCodexModelMetadata(model) {
		return validationError("模型「" + model + "」没有对应的 Codex CLI 目录元数据，请更新模型目录映射后重试。")
	}
	if len(groupIDs) == 0 {
		return validationError("至少保留一条模型渠道。")
	}
	seen := make(map[int64]bool, len(groupIDs))
	for _, groupID := range groupIDs {
		if groupID <= 0 || seen[groupID] {
			return validationError("模型渠道不能重复，且必须选择有效分组。")
		}
		seen[groupID] = true
	}
	err := s.editConfig(context.Background(), configRoutes, func(ctx context.Context, tx *sql.Tx, local, db *nodeConfig) error {
		if !slices.Equal(local.channels[model], db.channels[model]) {
			return errConfigConflict
		}
		data, err := lockCodexModelRoutes(ctx, tx)
		if err != nil {
			return err
		}
		for _, groupID := range groupIDs {
			if _, err := s.validateRouteModels(ctx, tx, groupID, model); err != nil {
				return err
			}
		}
		channels, err := loadCodexRouteChannels(ctx, tx, data)
		if err != nil {
			return err
		}
		channels[model] = append([]int64(nil), groupIDs...)
		if _, err := tx.ExecContext(ctx, "INSERT INTO codex_relay_settings (id) VALUES (1) ON DUPLICATE KEY UPDATE id = id"); err != nil {
			return err
		}
		if err := writeCodexRouteChannels(ctx, tx, channels); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM codex_quality_pauses WHERE model=?`, model); err != nil {
			return err
		}
		return nil
	})
	if err == nil {
		s.probes.invalidate(false)
		s.wakeScheduler()
	}
	return err
}

func codexKeyID(digest []byte) string {
	if len(digest) != sha256.Size {
		return ""
	}
	return hex.EncodeToString(digest[:6])
}

func (s *store) saveCodexSecret(ctx context.Context, tx *sql.Tx, digest []byte, key string) error {
	sealed, err := s.sealRelayValue("codex-client-key", digest, []byte(key))
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO codex_client_secret (id, key_digest, ciphertext) VALUES (1, ?, ?)
		ON DUPLICATE KEY UPDATE key_digest = ?, ciphertext = ?`, digest, sealed, digest, sealed)
	return err
}

func (s *store) revealCodexKey() (string, string, error) {
	var digest, sealed []byte
	err := s.withConnection(func(ctx context.Context, conn *sql.Conn) error {
		return conn.QueryRowContext(ctx, "SELECT s.key_digest, k.ciphertext FROM codex_relay_settings s "+
			codexSecretJoin+" WHERE s.id = 1").Scan(&digest, &sealed)
	})
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return "", "", err
	}
	c, err := s.currentConfig()
	if err != nil {
		return "", "", err
	}
	if !slices.Equal(c.digest, digest) || !slices.Equal(c.clientSecret, sealed) {
		return "", "", errConfigConflict
	}
	if len(digest) == 0 {
		return "", "", validationError("当前没有有效的客户端 Key。")
	}
	if sealed == nil {
		return "", "", validationError("旧版仅保存了客户端 Key 的摘要，无法查看原文。")
	}
	key, err := s.openRelayValue("codex-client-key", digest, sealed)
	if err != nil || checkCodexKey(string(key), digest) != nil {
		return "", "", validationError("无法读取客户端 Key，请检查加密主密钥和密文。")
	}
	return string(key), codexKeyID(digest), nil
}

func (s *store) issueCodexKey() (string, string, error) {
	return s.issueCodexKeyIf(nil)
}

func (s *store) issueCodexKeyIf(expected *string) (string, string, error) {
	var secret [32]byte
	if _, err := rand.Read(secret[:]); err != nil {
		return "", "", err
	}
	key := fmt.Sprintf("mc_%x", secret[:])
	digest := sha256.Sum256([]byte(key))
	err := s.editConfig(context.Background(), configRoutes, func(ctx context.Context, tx *sql.Tx, local, db *nodeConfig) error {
		if !slices.Equal(local.digest, db.digest) || expected != nil && *expected != codexKeyID(local.digest) {
			return errConfigConflict
		}
		_, err := tx.ExecContext(ctx, "INSERT INTO codex_relay_settings (id, key_digest) VALUES (1, ?) ON DUPLICATE KEY UPDATE key_digest = ?", digest[:], digest[:])
		if err != nil {
			return err
		}
		return s.saveCodexSecret(ctx, tx, digest[:], key)
	})
	return key, codexKeyID(digest[:]), err
}

func (s *store) revokeCodexKey() error {
	return s.revokeCodexKeyIf(nil)
}

func (s *store) revokeCodexKeyIf(expected *string) error {
	return s.editConfig(context.Background(), configRoutes, func(ctx context.Context, tx *sql.Tx, local, db *nodeConfig) error {
		if !slices.Equal(local.digest, db.digest) || expected != nil && *expected != codexKeyID(local.digest) {
			return errConfigConflict
		}
		if _, err := tx.ExecContext(ctx, "INSERT INTO codex_relay_settings (id) VALUES (1) ON DUPLICATE KEY UPDATE key_digest = NULL"); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, "UPDATE codex_client_secret SET key_digest = NULL, ciphertext = NULL WHERE id = 1")
		return err
	})
}

func checkCodexKey(clientKey string, digest []byte) error {
	got := sha256.Sum256([]byte(clientKey))
	if clientKey == "" || subtle.ConstantTimeCompare(got[:], digest) != 1 {
		return responses.ErrUnauthorized
	}
	return nil
}

func (s *store) authorizeCodexKey(clientKey string) error {
	c, err := s.currentConfig()
	if err != nil {
		return err
	}
	return checkCodexKey(clientKey, c.digest)
}

func (c *nodeConfig) applyRelayQuality(target detectionTarget, channel *responsesRouteGroup, version string) {
	for _, reason := range []string{"manual", "fingerprint"} {
		if v, ok := c.closures[c.groups[target.GroupID].qualityKey(target, reason)]; ok {
			channel.Closures = append(channel.Closures, v)
			if reason == "fingerprint" {
				channel.FingerprintAvoiding = true
				channel.FingerprintRunID = v.RunID
				channel.FingerprintStatus = "指纹异常，已关闭"
			}
		}
	}
	state := c.fpProgress[target]
	if state.Version != "" {
		state.reconcileVersion(c.fingerprintIdentity(target, version))
	}
	state.expire(c.fingerprint, time.Now().UnixMilli())
	if state.Mismatches > 0 && !channel.FingerprintAvoiding {
		channel.FingerprintStatus = "疑似异常，未关闭"
	}
	channel.FingerprintLastRunID = state.LastRunID
	conclusion := c.judgments[c.groups[target.GroupID].qualityKey(target, "manual")]
	if conclusion.Judgment != nil && conclusion.JudgedRunID != nil {
		channel.Judgment = *conclusion.Judgment
		channel.JudgedRunID = *conclusion.JudgedRunID
	}
}

// Read each station's actual selection once, even when several groups use it.
type relayExit struct {
	snap egressSnapshot
	err  error
}

func (s *store) relayCandidates(c *nodeConfig, model string, groups []int64, exits map[int64]relayExit) []responsesRouteGroup {
	channels := make([]responsesRouteGroup, len(groups))
	version := s.fingerprintCatalog().Version
	for i, id := range groups {
		g := c.groups[id]
		station := c.stations[g.stationID]
		ch := &channels[i]
		*ch = responsesRouteGroup{Position: i + 1, GroupID: id, GroupName: g.Name,
			StationID: g.stationID, StationName: station.Name, Status: "unavailable"}
		c.applyRelayQuality(detectionTarget{g.stationID, id, model}, ch, version)
		if until, reason := s.codexRouteFreeze(model, id); !until.IsZero() {
			ch.Status, ch.FreezeReason = "frozen", reason
			ch.FrozenUntil = until.UTC().Format(time.RFC3339Nano)
			continue
		}
		if !g.active || !g.CodexRoutable || g.key == "" || !slices.Contains(g.Models, model) {
			continue
		}
		exit, ok := exits[g.stationID]
		if !ok {
			exit.snap, exit.err = s.configEgressNode(c, g.stationID)
			exits[g.stationID] = exit
		}
		snap := exit.snap
		if exit.err != nil || snap.endpointID != 0 && snap.connectionID != g.connectionID || !snap.allowsModel(id, model) {
			ch.Status = "egress_unavailable"
			continue
		}
		ch.Status = "available"
	}
	return channels
}

func (s *store) availableCodexRouteModels(c *nodeConfig) []string {
	models := make([]string, 0, len(c.channels))
	exits := make(map[int64]relayExit)
	for _, model := range slices.Sorted(maps.Keys(c.channels)) {
		candidates := s.relayCandidates(c, model, c.channels[model], exits)
		if choice, _ := chooseCodexRoute(candidates); choice.GroupID != 0 {
			models = append(models, model)
		}
	}
	return models
}

func (s *store) responsesUpstream(clientKey, model string) (responses.Upstream, error) {
	var upstream responses.Upstream
	c, err := s.currentConfig()
	if err != nil {
		return upstream, err
	}
	if err := checkCodexKey(clientKey, c.digest); err != nil {
		return upstream, err
	}
	if model == "" {
		upstream.Models = s.availableCodexRouteModels(c)
		return upstream, nil
	}
	if len(c.channels[model]) == 0 {
		return upstream, responses.ErrUnconfigured
	}
	return s.selectRelay(c, model, nil)
}

// A failed attempt does not invalidate a replacement credential or endpoint.
// A quality veto leaves the channel technically available.
func (t *relayTarget) excludeFailure(c *nodeConfig, candidates []responsesRouteGroup, exits map[int64]relayExit) {
	if t == nil || !t.addressFailed || !t.matches(c, exits[t.group.stationID].snap) {
		return
	}
	for i, ch := range candidates {
		if ch.GroupID == t.group.ID && ch.Status == "available" {
			candidates[i].Status = "unavailable"
		}
	}
}

// Capture the reason and notification evidence together, without doing
// notification I/O in a send check or authorizing another attempt.
func (s *store) rejectRelay(c *nodeConfig, t *relayTarget) error {
	exits := make(map[int64]relayExit)
	channels := s.relayCandidates(c, t.model, c.channels[t.model], exits)
	t.previous.excludeFailure(c, channels, exits)
	t.excludeFailure(c, channels, exits)
	next, status := chooseCodexRoute(channels)
	if next.GroupID == 0 {
		t.outage = channels
		if status == "paused" {
			return responses.ErrQualityUnavailable
		}
	}
	return responses.ErrUnavailable
}

func (s *store) selectRelay(c *nodeConfig, model string, rejected *relayTarget) (responses.Upstream, error) {
	var upstream responses.Upstream
	exits := make(map[int64]relayExit)
	candidates := s.relayCandidates(c, model, c.channels[model], exits)
	if len(candidates) == 0 {
		return upstream, responses.ErrUnavailable
	}
	rejected.excludeFailure(c, candidates, exits)
	choice, status := chooseCodexRoute(candidates)
	if rejected != nil && choice.GroupID != 0 {
		// A new request could use this model. Restrict only this retry to
		// the original authorization; exhaustion here is not an outage.
		for i, ch := range candidates {
			if ch.Status == "available" && len(ch.Closures) == 0 && !rejected.allowsBackup(c.groups[ch.GroupID], exits[ch.StationID].snap) {
				candidates[i].Status = "unavailable"
			}
		}
		choice, status = chooseCodexRoute(candidates)
		if choice.GroupID == 0 {
			return upstream, responses.ErrUnavailable
		}
	}
	upstream.RouteReason = codexRouteReasonSnapshot(candidates, c.fingerprint.Enabled, choice, status)
	if choice.GroupID == 0 {
		upstream.NotifyUnavailable = func() error { return s.notifyRelayUnavailable(model, candidates) }
		if status == "paused" {
			return upstream, responses.ErrQualityUnavailable
		}
		for _, candidate := range candidates {
			if candidate.Status == "egress_unavailable" {
				exit := exits[candidate.StationID]
				upstream.EgressMode, upstream.ProxyNodeID, upstream.ProxyName = exit.snap.mode(), exit.snap.id, exit.snap.name
				upstream.EndpointSnapshot = exit.snap.requestEndpoint()
				if id := exit.snap.id; id != "" && c.nodes[id] == nil {
					if seed := c.egress[candidate.StationID]; seed.Current == id {
						upstream.ProxyName = seed.proxyName
					}
					return upstream, errors.Join(responses.ErrUnavailable, relaytransport.ErrProxyUnavailable)
				}
				return upstream, errors.Join(responses.ErrUnavailable, exit.err)
			}
		}
		return upstream, responses.ErrUnavailable
	}
	g := c.groups[choice.GroupID]
	conn := c.connections[choice.StationID]
	snap := exits[choice.StationID].snap
	upstream.StationID, upstream.StationName = choice.StationID, choice.StationName
	upstream.GroupID, upstream.GroupName = choice.GroupID, choice.GroupName
	upstream.RoutePosition, upstream.RouteSwitched = choice.Position, choice.Position > 1
	upstream.EgressMode, upstream.ProxyNodeID, upstream.ProxyName = snap.mode(), snap.id, snap.name
	upstream.EndpointSnapshot = snap.requestEndpoint()
	upstream.BaseURL = c.stations[choice.StationID].BaseURL
	if snap.endpointID != 0 {
		upstream.BaseURL = snap.baseURL
	}
	upstream.CostSnapshot = responses.CostSnapshot{
		StationID: choice.StationID, StationName: choice.StationName, ConnectionID: g.connectionID,
		Provider: g.provider, PanelURL: relayOrigin(conn.PanelURL), BaseURL: conn.BaseURL,
		AccountIDHash: hex.EncodeToString(g.identity), RemoteGroupID: g.remoteID, RemoteKeyID: g.remoteKeyID,
		QuoteCapturedAt: time.Now().UTC().Truncate(time.Microsecond),
	}
	c.captureRequestPrice(&upstream.CostSnapshot, model, choice.GroupID)
	upstream.RequestIDHeader = billingRequestIDHeader(g.provider)
	transport, err := stationNodeTransportSnapshot(snap.node, true)
	if err != nil {
		return upstream, err
	}
	upstream.Transport = transport
	upstream.Models, upstream.APIKey = slices.Clone(g.Models), g.key
	target := &relayTarget{previous: rejected, digest: c.digest, model: model, channels: c.channels[model], group: g, base: upstream.BaseURL, snap: snap}
	upstream.BeforeSend = func(ctx context.Context) error { return s.checkRelaySend(ctx, target) }
	upstream.Prepare = s.prepareRelay(target, upstream.BeforeSend)
	upstream.NotifyUnavailable = func() error {
		if len(target.outage) == 0 {
			return nil
		}
		return s.notifyRelayUnavailable(model, target.outage)
	}
	if rejected == nil && (len(candidates) > 1 || snap.auto) {
		upstream.Backup = func() (responses.Upstream, error) {
			current, err := s.relayConfig(target)
			if err != nil {
				return responses.Upstream{}, err
			}
			return s.selectRelay(current, model, target)
		}
	}
	if snap.auto {
		trip := &routeTrip{rt: upstream.Transport}
		upstream.Transport = trip
		upstream.Observe = s.requestObserver(choice.StationID, snap, trip)
	}
	upstream.Health = s.codexRouteHealthObserver(c, model, choice.GroupID)
	return upstream, nil
}

func (s *store) notifyRelayUnavailable(model string, candidates []responsesRouteGroup) error {
	var manual qualityClosure
	var alert responsesRouteGroup
	for _, candidate := range candidates {
		if candidate.Status != "available" {
			continue
		}
		for _, v := range candidate.Closures {
			if v.Reason == "manual" {
				if v.Revision > manual.Revision {
					manual = v
				}
			} else if v.RunID > alert.FingerprintRunID {
				alert = candidate
			}
		}
	}
	// Suppress repeated rejected requests locally; the database still
	// deduplicates evidence shared by several nodes.
	key := routeAlertKey{manualRevision: manual.Revision, fingerprintRun: alert.FingerprintRunID}
	h := &s.health
	h.mu.Lock()
	if h.alerts == nil {
		h.alerts = make(map[string]*routeAlert)
	}
	current := h.alerts[model]
	if current == nil || current.key != key {
		current = &routeAlert{key: key}
		h.alerts[model] = current
	} else if current.pendingID == 0 {
		h.mu.Unlock()
		return nil
	}
	pending := current.pendingID
	current.pendingID = 0 // Only this caller may verify or write the episode.
	h.mu.Unlock()

	pending, err := s.writeRouteAlert(pending, func(ctx context.Context, tx *sql.Tx) error {
		switch {
		case alert.FingerprintRunID > 0:
			return notifyFingerprint(ctx, tx, detectionTarget{alert.StationID, alert.GroupID, model}, "paused", alert.FingerprintRunID)
		case manual.Revision != 0:
			return notifyManualPause(ctx, tx, manual)
		default:
			return notifyTechnicalOutage(ctx, tx, model)
		}
	})
	if err != nil {
		h.mu.Lock()
		if pending != 0 {
			current.pendingID = pending
		} else if h.alerts[model] == current {
			delete(h.alerts, model)
		}
		h.mu.Unlock()
	}
	return err
}

func billingRequestIDHeader(provider string) string {
	switch provider {
	case "newapi", "new-api", browserNewAPIProvider:
		return responses.NewAPIRequestIDHeader
	case "sub2api", browserRelayProvider, browserSub2APIProvider:
		return responses.Sub2APIRequestIDHeader
	default:
		return ""
	}
}
