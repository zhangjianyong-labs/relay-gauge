package relaygauge

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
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

const unavailableEgressSQL = `COALESCE(e.blocked,0) OR (COALESCE(e.current_proxy_node_id,'')<>'' AND COALESCE(n.available,0)=0)`

func rankCodexChannel(c responsesRouteGroup, q codexQualitySettings) (int, string) {
	if len(c.Closures) > 0 {
		return 0, "paused"
	}
	if c.Judgment == "pass" {
		return 1, "pass"
	}
	if q.Policy == qualityNotify {
		return 1, "unreviewed"
	}
	return 2, "unreviewed"
}

// Annotate the same ordered candidates used by both the overview and the
// immutable request snapshot. Equal ranks deliberately retain saved order.
func chooseCodexRoute(channels []responsesRouteGroup, q codexQualitySettings) (responsesRouteGroup, string) {
	best, rank, status := -1, 6, "unavailable"
	for i := range channels {
		c := &channels[i]
		if c.Status != "available" {
			c.Impact = "技术不可用"
			continue
		}
		tier, reason := rankCodexChannel(*c, q)
		if tier == 0 {
			c.Impact = "质量限制"
			if best < 0 {
				status = "paused"
			}
			continue
		}
		c.Impact = "备用"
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
		if len(confirmed) > 0 {
			return validationError("关闭记录不能通过切换策略恢复。")
		}
		var err error
		_, err = tx.ExecContext(ctx, `UPDATE codex_quality_settings SET policy=?, needs_confirmation=0 WHERE id=1`, settings.Policy)
		return err
	})
	writeStoreResult(w, http.StatusOK, settings, err)
}
