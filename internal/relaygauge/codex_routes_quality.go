package relaygauge

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"time"

	"relaygauge/internal/relaytransport"
)

const (
	qualityStrict = "strict"
	qualityPrefer = "prefer_pass"
	qualityNotify = "notify_only"
)

type codexQualitySettings struct {
	Policy             string `json:"policy"`
	FingerprintEnabled bool   `json:"fingerprint_enabled"`
	NeedsConfirmation  bool   `json:"needs_confirmation"`
}

func (s *store) initCodexQuality(ctx context.Context) error {
	if _, err := s.conn.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS codex_quality_overrides (
		station_id BIGINT NOT NULL, group_id BIGINT NOT NULL,
		model VARCHAR(255) CHARACTER SET utf8mb4 COLLATE utf8mb4_bin NOT NULL,
		expires_at DATETIME(3) NOT NULL, PRIMARY KEY (station_id, group_id, model)
	) ENGINE=InnoDB`); err != nil {
		return err
	}
	// Separate deadlines preserve manual-only grants on upgrade without ALTER.
	if _, err := s.conn.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS codex_quality_fingerprint_overrides LIKE codex_quality_overrides`); err != nil {
		return err
	}
	if _, err := s.conn.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS codex_quality_settings (
		id TINYINT PRIMARY KEY, policy VARCHAR(16) CHARACTER SET ascii NOT NULL,
		needs_confirmation BOOLEAN NOT NULL
	) ENGINE=InnoDB`); err != nil {
		return err
	}
	_, err := s.conn.ExecContext(ctx, `INSERT IGNORE INTO codex_quality_settings (id, policy, needs_confirmation)
		SELECT 1, IF(COUNT(*) = 0, 'strict', 'notify_only'), COUNT(*) > 0
		FROM information_schema.tables WHERE table_schema = DATABASE()
		AND table_name IN ('stations','runs','auto_pelican_settings','codex_model_routes')`)
	return err
}

func readCodexQuality(ctx context.Context, tx *sql.Tx) (codexQualitySettings, error) {
	var settings codexQualitySettings
	err := tx.QueryRowContext(ctx, `SELECT policy, needs_confirmation, COALESCE((SELECT enabled FROM model_fingerprint_policy WHERE id=1),0)
		FROM codex_quality_settings WHERE id=1`).
		Scan(&settings.Policy, &settings.NeedsConfirmation, &settings.FingerprintEnabled)
	return settings, err
}

func routeJudgments(ctx context.Context, tx *sql.Tx, model string) (map[detectionTarget]detectionConclusion, error) {
	conclusions, err := loadDetectionConclusions(ctx, tx, detectionTarget{Model: model}, false)
	if err != nil {
		return nil, err
	}
	judgments := make(map[detectionTarget]detectionConclusion, len(conclusions))
	for _, conclusion := range conclusions {
		judgments[conclusion.detectionTarget] = conclusion
	}
	return judgments, nil
}

const unavailableEgressSQL = `COALESCE(e.blocked,0) OR (COALESCE(e.current_proxy_node_id,'')<>'' AND COALESCE(n.available,0)=0)`

type routeAccess struct {
	models     []string
	apiKey     string
	credential [sha256.Size]byte
	egress     egressSnapshot
}

func (s *store) routeCandidates(ctx context.Context, tx *sql.Tx, model string, groups []int64, judgments map[detectionTarget]detectionConclusion) ([]responsesRouteGroup, error) {
	return s.loadRouteCandidates(ctx, tx, model, groups, judgments, nil)
}

func (s *store) loadRouteCandidates(ctx context.Context, tx *sql.Tx, model string, groups []int64, judgments map[detectionTarget]detectionConclusion, access map[int64]routeAccess) ([]responsesRouteGroup, error) {
	data, err := json.Marshal(groups)
	if err != nil {
		return nil, err
	}
	// Read the cluster's version in the same snapshot as the credentials. Only
	// synthetic runners without an installed package use a local version.
	var fallbackVersion any
	if pkg := s.fingerprintCatalog(); pkg.Digest == "" && pkg.Version != "" {
		fallbackVersion = pkg.Version
	}
	rows, err := tx.QueryContext(ctx, `SELECT saved.group_id, COALESCE(s.id,0), COALESCE(s.name,''),
		COALESCE(g.name,''), h.frozen_until, COALESCE(h.freeze_reason,''), o.expires_at, fo.expires_at, COALESCE(fp.avoiding,0), COALESCE(fp.affecting_run_id,0), fp.state_json,
		CASE WHEN fp.group_id IS NULL THEN NULL WHEN k.group_id IS NULL THEN ''
			ELSE SHA2(CONCAT(COALESCE(fc.package_version,?),`+fingerprintTargetBytesSQL+`),256) END,
		CAST(UNIX_TIMESTAMP(CURRENT_TIMESTAMP(3))*1000 AS SIGNED),
		(SELECT JSON_EXTRACT(settings,'$.window_hours') FROM model_fingerprint_policy WHERE id=1),
		IF(b.group_id IS NULL,NULL,k.ciphertext), m.models_json,
		`+unavailableEgressSQL+`, (SELECT phase IN ('active','frozen') FROM endpoint_migration WHERE id=1)
		FROM JSON_TABLE(?, '$[*]' COLUMNS (pos FOR ORDINALITY, group_id BIGINT PATH '$')) saved
		LEFT JOIN station_groups g ON g.id=saved.group_id
		LEFT JOIN stations s ON s.id=g.station_id
		LEFT JOIN codex_model_route_health h ON h.model=? AND h.group_id=g.id
		LEFT JOIN codex_quality_overrides o ON o.station_id=s.id AND o.group_id=g.id AND o.model=? AND o.expires_at>UTC_TIMESTAMP(3)
		LEFT JOIN codex_quality_fingerprint_overrides fo ON fo.station_id=s.id AND fo.group_id=g.id AND fo.model=? AND fo.expires_at>UTC_TIMESTAMP(3)
		LEFT JOIN model_fingerprint_progress fp ON fp.station_id=s.id AND fp.group_id=g.id AND fp.model_key=UNHEX(SHA2(?,256)) AND BINARY fp.model=?
		LEFT JOIN model_fingerprint_control fc ON fc.id=1
		LEFT JOIN station_generation_settings gs ON gs.station_id=s.id
		LEFT JOIN relay_group_bindings b ON b.group_id=g.id AND g.active=1 AND b.unavailable=0 AND b.remote_key_id<>''
		LEFT JOIN station_group_secrets k ON k.group_id=g.id
		LEFT JOIN station_group_models m ON m.group_id=b.group_id AND BINARY m.base_url=BINARY s.base_url
		LEFT JOIN station_egress_settings e ON e.node_id=? AND e.station_id=s.id
		LEFT JOIN proxy_nodes n ON n.node_id=e.node_id AND n.id=e.current_proxy_node_id
		ORDER BY saved.pos`, fallbackVersion, string(data), model, model, model, model, model, s.nodeID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	channels := make([]responsesRouteGroup, 0, len(groups))
	var active bool
	now := time.Now()
	for rows.Next() {
		channel := responsesRouteGroup{Position: len(channels) + 1, Status: "unavailable"}
		var frozen, override, fingerprintOverride sql.NullTime
		var blocked bool
		var sealed, cached, state []byte
		var identity sql.NullString
		var nowMS int64
		var window sql.NullInt64
		if err := rows.Scan(&channel.GroupID, &channel.StationID, &channel.StationName, &channel.GroupName,
			&frozen, &channel.FreezeReason, &override, &fingerprintOverride, &channel.FingerprintAvoiding, &channel.FingerprintRunID, &state, &identity, &nowMS, &window, &sealed, &cached, &blocked, &active); err != nil {
			return nil, err
		}
		// Only the materialized avoidance flag is authoritative for selection.
		// Descriptive progress is optional; never infer a restriction from it.
		var evidence fingerprintProgress
		if len(state) > 0 && json.Unmarshal(state, &evidence) == nil {
			if identity.Valid && evidence.Version != "" {
				evidence.reconcileVersion(identity.String)
			}
			// The scheduler may be idle or a plan paused. Expire unfinished
			// streaks at preview/selection time without changing the saved flag.
			policy := defaultFingerprintPolicy()
			if window.Valid {
				policy.WindowHours = int(window.Int64)
			}
			hadEvidence := evidence.SinceMS > 0
			evidence.expire(policy, nowMS)
			channel.FingerprintLastRunID = evidence.EffectiveRunID
			if channel.FingerprintLastRunID == 0 && evidence.LastVerdict != "match" && evidence.LastVerdict != "mismatch" {
				channel.FingerprintLastRunID = evidence.LastRunID
			}
			switch {
			case channel.FingerprintAvoiding && evidence.Paused:
				channel.FingerprintStatus = "避让中，恢复已暂停"
			case channel.FingerprintAvoiding && evidence.Matches > 0:
				channel.FingerprintStatus = "恢复观察，仍避让"
			case channel.FingerprintAvoiding:
				channel.FingerprintStatus = "避让中"
			case evidence.Mismatches > 0:
				channel.FingerprintStatus = "疑似异常，未避让"
			case hadEvidence && evidence.SinceMS == 0:
				channel.FingerprintStatus = "证据已过期，未避让"
			case evidence.EffectiveVerdict == "released":
				channel.FingerprintStatus = "已人工解除"
			case evidence.EffectiveVerdict == "match":
				channel.FingerprintStatus = "匹配"
			case evidence.LastVerdict == "uncertain":
				channel.FingerprintStatus = "无法确定"
			case evidence.LastVerdict == "error":
				channel.FingerprintStatus = "检测失败"
			case evidence.LastVerdict == "ignored":
				channel.FingerprintStatus = "不参与判定"
			}
		}
		if override.Valid {
			channel.OverrideUntil = override.Time.UTC().Format(time.RFC3339Nano)
		}
		if fingerprintOverride.Valid {
			channel.FingerprintOverrideUntil = fingerprintOverride.Time.UTC().Format(time.RFC3339Nano)
		}
		conclusion := judgments[detectionTarget{channel.StationID, channel.GroupID, model}]
		if conclusion.Judgment != nil && conclusion.JudgedRunID != nil {
			channel.Judgment = *conclusion.Judgment
			channel.JudgedRunID = *conclusion.JudgedRunID
		}
		if frozen.Valid && frozen.Time.After(now) {
			channel.Status = "frozen"
			channel.FrozenUntil = frozen.Time.UTC().Format(time.RFC3339Nano)
		} else if len(sealed) != 0 && len(cached) != 0 {
			models, err := codexGroupModels(cached)
			if err == nil && slices.Contains(models, model) {
				if key, err := s.decryptGroupKey(channel.GroupID, sealed); err == nil {
					channel.Status = "available"
					if blocked {
						channel.Status = "egress_unavailable"
					} else if access != nil {
						access[channel.GroupID] = routeAccess{models: models, apiKey: key, credential: sha256.Sum256(sealed)}
					}
				}
			}
		}
		channels = append(channels, channel)
	}
	if err := rows.Err(); err != nil || !active {
		return channels, err
	}
	// Authorization is station-wide. Resolve once per station after closing
	// the result set, before applying cross-station quality or priority rules.
	checked := make(map[int64]egressSnapshot)
	for i, c := range channels {
		if c.Status != "available" {
			continue
		}
		snap, ok := checked[c.StationID]
		if !ok {
			snap, err = s.siteEgressNode(ctx, tx, c.StationID)
			if errors.Is(err, relaytransport.ErrNoRoute) {
				snap = egressSnapshot{}
			} else if err != nil {
				return nil, err
			}
			checked[c.StationID] = snap
		}
		if snap.endpointID == 0 || !snap.allowsModel(c.GroupID, model) {
			channels[i].Status = "egress_unavailable"
			delete(access, c.GroupID)
		} else if access != nil {
			entry := access[c.GroupID]
			entry.egress = snap
			access[c.GroupID] = entry
		}
	}
	return channels, nil
}

// rankCodexChannel is called only for technically usable channels. A partial
// grant removes one restriction, not the other, and never upgrades to a pass.
func rankCodexChannel(c responsesRouteGroup, q codexQualitySettings, fiveTiers bool) (int, string) {
	manual := c.Judgment == "fail"
	fingerprint := q.FingerprintEnabled && c.FingerprintAvoiding
	verdict := c.Judgment
	if verdict == "" {
		verdict = "unreviewed"
	}
	if q.Policy == qualityNotify {
		return 1, verdict
	}
	if q.Policy == qualityPrefer && !fiveTiers {
		if verdict == "pass" {
			return 1, verdict
		}
		return 2, verdict
	}
	if !manual && !fingerprint {
		if verdict == "pass" {
			return 1, verdict
		}
		return 2, "unreviewed"
	}
	manual = manual && c.OverrideUntil == ""
	fingerprint = fingerprint && c.FingerprintOverrideUntil == ""
	switch {
	case !manual && !fingerprint:
		return 3, "override"
	case q.Policy == qualityStrict:
		return 0, "paused"
	case manual && fingerprint:
		return 5, "fallback_double"
	default:
		return 4, "fallback_single"
	}
}

// Annotate the same ordered candidates used by both the overview and the
// immutable request snapshot. Equal ranks deliberately retain saved order.
func chooseCodexRoute(channels []responsesRouteGroup, q codexQualitySettings) (responsesRouteGroup, string) {
	fiveTiers := q.Policy == qualityPrefer && q.FingerprintEnabled && slices.ContainsFunc(channels, func(c responsesRouteGroup) bool { return c.Status == "available" && c.FingerprintAvoiding })
	best, rank, status := -1, 6, "unavailable"
	for i := range channels {
		c := &channels[i]
		if c.Status != "available" {
			c.Impact = "技术不可用"
			continue
		}
		tier, reason := rankCodexChannel(*c, q, fiveTiers)
		if tier == 0 {
			c.Impact = "质量限制"
			if best < 0 {
				status = "paused"
			}
			continue
		}
		c.Impact = "备用"
		if reason == "override" {
			c.Impact = "临时放行备用"
		}
		if reason == "fallback_single" || reason == "fallback_double" {
			c.Impact = "异常兜底备用"
		}
		if tier < rank {
			best, rank, status = i, tier, reason
		}
	}
	if best < 0 {
		return responsesRouteGroup{}, status
	}
	for i := range channels[:best] {
		c := &channels[i]
		if c.Status == "available" && c.Impact != "质量限制" {
			c.Impact = "较低优先级备用"
		}
	}
	channels[best].Impact = "当前首选"
	switch status {
	case "override":
		channels[best].Impact += " · 临时放行"
	case "fallback_single":
		channels[best].Impact += " · 单项异常兜底"
	case "fallback_double":
		channels[best].Impact += " · 双重异常兜底"
	}
	if q.Policy == qualityNotify {
		for i := range channels {
			if channels[i].Status == "available" {
				channels[i].Impact += " · 仅提醒，未改变选路"
			}
		}
	}
	return channels[best], status
}

func (h *benchmarkHandler) codexQuality(w http.ResponseWriter, request *http.Request) {
	if !h.active(sessionToken(request)) {
		writeError(w, http.StatusUnauthorized, "请先输入访问密码。")
		return
	}
	if h.workspace == nil {
		writeError(w, http.StatusServiceUnavailable, "质量策略暂不可用。")
		return
	}
	var settings codexQualitySettings
	var confirmed []string
	switch request.Method {
	case http.MethodGet:
	case http.MethodPost:
		if !h.sameOrigin(request) {
			writeError(w, http.StatusForbidden, "请从本站页面提交。")
			return
		}
		data, ok := readRequestJSON(w, request, maxJSONBytes)
		if !ok {
			return
		}
		if raw, ok := data["confirmed_pauses"]; ok {
			delete(data, "confirmed_pauses")
			if json.Unmarshal(raw, &confirmed) != nil || confirmed == nil {
				writeError(w, http.StatusBadRequest, "请确认可能暂停的模型。")
				return
			}
		}
		if len(data) != 1 || json.Unmarshal(data["policy"], &settings.Policy) != nil ||
			(settings.Policy != qualityStrict && settings.Policy != qualityPrefer && settings.Policy != qualityNotify) {
			writeError(w, http.StatusBadRequest, "请选择有效的质量策略。")
			return
		}
	default:
		w.Header().Set("Allow", "GET, POST")
		writeError(w, http.StatusMethodNotAllowed, "请求方法不受支持。")
		return
	}
	if request.Method == http.MethodGet {
		c, err := h.workspace.currentConfig()
		if err == nil {
			settings = c.quality
		}
		writeStoreResult(w, http.StatusOK, settings, err)
		return
	}
	err := h.workspace.configTransaction(context.Background(), configSettings, func(ctx context.Context, tx *sql.Tx) error {
		// Serialize policy changes and re-evaluate the preview at save time. A
		// stale preview must not silently authorize a different set of pauses.
		var current codexQualitySettings
		if err := tx.QueryRowContext(ctx, `SELECT enabled FROM model_fingerprint_policy WHERE id=1 FOR UPDATE`).Scan(&current.FingerprintEnabled); err != nil && err != sql.ErrNoRows {
			return err
		}
		if err := tx.QueryRowContext(ctx, `SELECT policy FROM codex_quality_settings WHERE id=1 FOR UPDATE`).Scan(&current.Policy); err != nil {
			return err
		}
		settings.FingerprintEnabled = current.FingerprintEnabled
		pauses, err := h.workspace.qualityRouteImpact(ctx, tx, current, settings)
		if err != nil {
			return err
		}
		slices.Sort(confirmed)
		if !slices.Equal(pauses, confirmed) {
			return validationError("切换可能暂停转发或影响已变化，请刷新路由预览并确认受影响的模型。")
		}
		_, err = tx.ExecContext(ctx, `UPDATE codex_quality_settings SET policy=?, needs_confirmation=0 WHERE id=1`, settings.Policy)
		return err
	})
	writeStoreResult(w, http.StatusOK, settings, err)
}
