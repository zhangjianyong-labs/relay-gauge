package relaygauge

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"slices"
	"time"
)

type qualityGrant struct{ manual, fingerprint bool }

func readQualityGrant(data map[string]json.RawMessage) (qualityGrant, error) {
	var grant qualityGrant
	if data["manual"] == nil && data["fingerprint"] == nil {
		// The original API can never opt into a fingerprint exception.
		return qualityGrant{manual: true}, nil
	}
	for key, field := range map[string]*bool{"manual": &grant.manual, "fingerprint": &grant.fingerprint} {
		if raw, ok := data[key]; ok {
			if string(raw) == "null" || json.Unmarshal(raw, field) != nil {
				return grant, validationError("放行范围无效。")
			}
			delete(data, key)
		}
	}
	if !grant.manual && !grant.fingerprint {
		return grant, validationError("请至少选择一项要放行的限制。")
	}
	return grant, nil
}

func (h *benchmarkHandler) codexQualityOverride(w http.ResponseWriter, request *http.Request) {
	if !h.active(sessionToken(request)) {
		writeError(w, http.StatusUnauthorized, "请先输入访问密码。")
		return
	}
	if request.Method != http.MethodPost && request.Method != http.MethodDelete {
		w.Header().Set("Allow", "POST, DELETE")
		writeError(w, http.StatusMethodNotAllowed, "请求方法不受支持。")
		return
	}
	if !h.sameOrigin(request) {
		writeError(w, http.StatusForbidden, "请从本站页面提交。")
		return
	}
	if h.workspace == nil {
		writeError(w, http.StatusServiceUnavailable, "临时放行暂不可用。")
		return
	}
	data, ok := readRequestJSON(w, request, maxJSONBytes)
	if !ok {
		return
	}
	var grant qualityGrant
	minutes := 0
	if request.Method == http.MethodPost {
		var err error
		grant, err = readQualityGrant(data)
		if err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		if raw, provided := data["minutes"]; provided {
			delete(data, "minutes")
			if json.Unmarshal(raw, &minutes) != nil || (minutes != 15 && minutes != 30 && minutes != 60 && minutes != 120) {
				writeError(w, http.StatusBadRequest, "临时放行时长只能为 15、30、60 或 120 分钟。")
				return
			}
		} else {
			minutes = 30
		}
	}
	target, ok := readDetectionTarget(w, data)
	if !ok {
		return
	}
	err := h.workspace.setScopedQualityOverride(target, minutes, grant)
	writeStoreResult(w, http.StatusOK, target, err)
}

func (s *store) setQualityOverride(target detectionTarget, minutes int) error {
	return s.setScopedQualityOverride(target, minutes, qualityGrant{manual: true})
}

func (s *store) setScopedQualityOverride(target detectionTarget, minutes int, grant qualityGrant) error {
	if err := validateGPTModel(target.Model); err != nil {
		return err
	}
	err := s.transaction(func(ctx context.Context, tx *sql.Tx) error {
		data, err := lockCodexModelRoutes(ctx, tx)
		if err != nil {
			return err
		}
		if minutes == 0 {
			return clearQualityOverrides(ctx, tx, target, qualityGrant{manual: true, fingerprint: true})
		}
		channels, err := loadCodexRouteChannels(ctx, tx, data)
		if err != nil {
			return err
		}
		if !slices.Contains(channels[target.Model], target.GroupID) {
			return validationError("只能临时放行已保存的渠道。")
		}
		var sources grantEvidence
		if grant.manual {
			conclusions, err := loadDetectionConclusions(ctx, tx, target, false)
			if err != nil {
				return err
			}
			for _, c := range conclusions {
				if c.detectionTarget == target && c.Judgment != nil && *c.Judgment == "fail" && c.JudgedRunID != nil {
					sources.work = *c.JudgedRunID
					break
				}
			}
			if sources.work == 0 {
				return validationError("该渠道当前没有人工评审限制。")
			}
		}
		if grant.fingerprint {
			// A concurrent recovery or manual release must also clear this grant.
			var active bool
			err := tx.QueryRowContext(ctx, `SELECT fp.avoiding,fp.affecting_run_id FROM model_fingerprint_progress fp
				JOIN model_fingerprint_policy p ON p.id=1 AND p.enabled=1
				JOIN station_groups g ON g.id=fp.group_id AND g.station_id=fp.station_id
				WHERE fp.station_id=? AND fp.group_id=? AND fp.model_key=UNHEX(SHA2(?,256)) AND BINARY fp.model=? FOR SHARE`,
				target.StationID, target.GroupID, target.Model, target.Model).Scan(&active, &sources.run)
			if err != nil && err != sql.ErrNoRows {
				return err
			}
			if !active {
				return validationError("该渠道当前没有生效的指纹避让。")
			}
		}
		return writeQualityOverrides(ctx, tx, target, minutes, grant, sources)
	})
	if err == nil {
		signalBackground(s.reminderWake)
	}
	return err
}

const grantExpiryKeySQL = `CAST(CONV(LEFT(SHA2(JSON_ARRAY(station_id,group_id,model,expires_at),256),13),16,10) AS UNSIGNED)+1`

type grantEvidence struct{ work, run int64 }

func clearQualityOverrides(ctx context.Context, tx *sql.Tx, target detectionTarget, grant qualityGrant) error {
	return writeQualityOverrides(ctx, tx, target, 0, grant, grantEvidence{})
}

// Capture elapsed deadlines under the same lock as renewal or revocation.
// Publish only after locking both requested scopes: a concurrent sweep may
// already be publishing the same deadline from the other scope.
func writeQualityOverrides(ctx context.Context, tx *sql.Tx, target detectionTarget, minutes int, grant qualityGrant, sources grantEvidence) error {
	var now time.Time
	if err := tx.QueryRowContext(ctx, `SELECT UTC_TIMESTAMP(3)`).Scan(&now); err != nil {
		return err
	}
	var expired []int64
	for _, scope := range []struct {
		table, column string
		selected      bool
		sourceID      int64
	}{
		{"codex_quality_overrides", "judged_run_id", grant.manual, sources.work},
		{"codex_quality_fingerprint_overrides", "fingerprint_run_id", grant.fingerprint, sources.run},
	} {
		if !scope.selected {
			continue
		}
		var key int64
		err := tx.QueryRowContext(ctx, `SELECT `+grantExpiryKeySQL+` FROM `+scope.table+`
			WHERE station_id=? AND group_id=? AND model=? AND expires_at<=? FOR UPDATE`,
			target.StationID, target.GroupID, target.Model, now).Scan(&key)
		if err != nil && err != sql.ErrNoRows {
			return err
		}
		if err == nil && !slices.Contains(expired, key) {
			expired = append(expired, key)
		}
		if minutes == 0 {
			if _, err := tx.ExecContext(ctx, `DELETE FROM `+scope.table+` WHERE station_id=? AND group_id=? AND model=?`, target.StationID, target.GroupID, target.Model); err != nil {
				return err
			}
			continue
		}
		saved, err := tx.ExecContext(ctx, `INSERT INTO `+scope.table+` (station_id,group_id,model,expires_at)
 VALUES (?,?,?,?) ON DUPLICATE KEY UPDATE expires_at=IF(expires_at>?, expires_at, VALUES(expires_at))`, target.StationID, target.GroupID, target.Model, now.Add(time.Duration(minutes)*time.Minute), now)
		if err != nil {
			return err
		}
		changed, err := saved.RowsAffected()
		if err != nil {
			return err
		}
		if changed == 0 {
			continue
		}
		// Save the original judgment only on an actual grant, never a replay.
		// Matching deadlines share a notification and retain both sources.
		_, err = tx.ExecContext(ctx, `INSERT INTO codex_quality_grant_evidence (expiry_key,`+scope.column+`)
 SELECT `+grantExpiryKeySQL+`,? FROM `+scope.table+` WHERE station_id=? AND group_id=? AND model=?
 ON DUPLICATE KEY UPDATE `+scope.column+`=VALUES(`+scope.column+`)`, scope.sourceID, target.StationID, target.GroupID, target.Model)
		if err != nil {
			return err
		}
	}
	for _, key := range expired {
		if err := notifyFingerprint(ctx, tx, target, "grant_expired", key); err != nil {
			return err
		}
	}
	return nil
}

// Expiry is enforced at selection time. This sweep only publishes a notice
// and removes the expired grants. The same target and deadline across both
// scopes is one event; a later grant has a distinct key.
func (s *store) expireQualityOverrides() error {
	return s.transaction(func(ctx context.Context, tx *sql.Tx) error {
		for _, table := range []string{"codex_quality_overrides", "codex_quality_fingerprint_overrides"} {
			rows, err := tx.QueryContext(ctx, `SELECT station_id,group_id,model,`+grantExpiryKeySQL+`
				FROM `+table+` WHERE expires_at<=UTC_TIMESTAMP(3) LIMIT 100 FOR UPDATE SKIP LOCKED`)
			if err != nil {
				return err
			}
			type expired struct {
				detectionTarget
				key int64
			}
			var batch []expired
			for rows.Next() {
				var g expired
				if err := rows.Scan(&g.StationID, &g.GroupID, &g.Model, &g.key); err != nil {
					rows.Close()
					return err
				}
				batch = append(batch, g)
			}
			if err := rows.Close(); err != nil {
				return err
			}
			if err := rows.Err(); err != nil {
				return err
			}
			for _, g := range batch {
				if _, err := tx.ExecContext(ctx, `DELETE FROM `+table+` WHERE station_id=? AND group_id=? AND model=?`, g.StationID, g.GroupID, g.Model); err != nil {
					return err
				}
				if err := notifyFingerprint(ctx, tx, g.detectionTarget, "grant_expired", g.key); err != nil {
					return err
				}
			}
		}
		return nil
	})
}

func (s *store) reminderTick() (time.Time, error) {
	start := time.Now()
	var manual, fingerprint sql.NullInt64
	err := s.withConnection(func(ctx context.Context, c *sql.Conn) error {
		return c.QueryRowContext(ctx, `SELECT
            TIMESTAMPDIFF(MICROSECOND,UTC_TIMESTAMP(3),(SELECT MIN(expires_at) FROM codex_quality_overrides)),
            TIMESTAMPDIFF(MICROSECOND,UTC_TIMESTAMP(3),(SELECT MIN(expires_at) FROM codex_quality_fingerprint_overrides))`).Scan(&manual, &fingerprint)
	})
	if err != nil {
		return time.Time{}, err
	}
	var expires time.Time
	for _, delay := range []sql.NullInt64{manual, fingerprint} {
		if delay.Valid {
			expires = earlier(expires, start.Add(time.Duration(delay.Int64)*time.Microsecond))
		}
	}
	if !expires.IsZero() && !expires.After(start) {
		if sweepErr := s.expireQualityOverrides(); sweepErr != nil {
			return time.Time{}, sweepErr
		}
		// Check for another batch without spinning on rows locked by a peer.
		expires = time.Now().Add(200 * time.Millisecond)
	}
	return expires, nil
}
