package relaygauge

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"maps"
	"slices"
	"strings"
)

func (s *store) loadDefaultGPTModel() (string, error) {
	c, err := s.currentConfig()
	if err != nil {
		return "", err
	}
	return c.defaultModel, nil
}

func (s *store) saveDefaultGPTModel(model string, expected *string) (string, error) {
	model = strings.TrimSpace(model)
	if err := validateGPTModel(model); err != nil {
		return "", err
	}
	err := s.editConfig(context.Background(), configSettings, func(ctx context.Context, tx *sql.Tx, local, db *nodeConfig) error {
		if local.defaultModel != db.defaultModel || expected != nil && *expected != local.defaultModel {
			return errConfigConflict
		}
		_, err := tx.ExecContext(ctx, `INSERT INTO model_settings (id, default_model) VALUES (1, ?)
			ON DUPLICATE KEY UPDATE default_model = ?`, model, model)
		return err
	})
	return model, err
}

func (s *store) saveGroupGPTModel(stationID, groupID int64, model string, expected *string) (groupView, error) {
	return s.editGroupModel(detectionTarget{stationID, groupID, model}, false, expected)
}

// Lock the station first, then the group. Compare only the edited field and
// its authorization/catalog dependencies, not the other model preference.
func (s *store) editGroupModel(target detectionTarget, generation bool, expected *string) (groupView, error) {
	stationID, groupID, model := target.StationID, target.GroupID, target.Model
	if stationID <= 0 || groupID <= 0 {
		return groupView{}, validationError("站点或分组编号无效。")
	}
	if err := validateGPTModel(model); err != nil {
		return groupView{}, err
	}
	var saved groupView
	err := s.commitConfig(context.Background(), func(ctx context.Context, tx *sql.Tx, next *nodeConfig) error {
		if err := allowEndpointWrites(ctx, tx); err != nil {
			return err
		}
		st, group := next.stations[stationID], next.groups[groupID]
		if group.stationID != 0 && group.stationID != stationID {
			return validationError("指定分组不属于该站点。")
		}
		if !group.active || group.stationID != stationID {
			return errConfigConflict
		}
		var base string
		err := tx.QueryRowContext(ctx, "SELECT base_url FROM stations WHERE id=? FOR UPDATE", stationID).Scan(&base)
		if errors.Is(err, sql.ErrNoRows) || err == nil && base != st.BaseURL {
			return errConfigConflict
		}
		if err != nil {
			return err
		}
		var current, other, remote, keyID string
		var conn int64
		var sealed, catalog []byte
		var unavailable bool
		err = tx.QueryRowContext(ctx, `SELECT g.model,COALESCE(d.default_model,''),k.ciphertext,COALESCE(m.models_json,'[]'),
    COALESCE(b.connection_id,0),COALESCE(b.remote_id,''),COALESCE(b.remote_key_id,''),COALESCE(b.unavailable,0)
    FROM station_groups g JOIN station_group_secrets k ON k.group_id=g.id
    LEFT JOIN station_group_generation_settings d ON d.group_id=g.id
    LEFT JOIN station_group_models m ON m.group_id=g.id AND BINARY m.base_url=BINARY ?
    LEFT JOIN relay_group_bindings b ON b.group_id=g.id
    WHERE g.id=? AND g.station_id=? AND g.active FOR UPDATE`, base, groupID, stationID).Scan(&current, &other, &sealed, &catalog, &conn, &remote, &keyID, &unavailable)
		if errors.Is(err, sql.ErrNoRows) {
			return errConfigConflict
		}
		if err != nil {
			return err
		}
		if unavailable != group.RelayUnavailable || credentialVersion(sealed) != group.credential || conn != group.connectionID || remote != group.remoteID || keyID != group.remoteKeyID {
			return errConfigConflict
		}
		if unavailable {
			return errRelayGroupUnavailable
		}
		var models []string
		if json.Unmarshal(catalog, &models) != nil || !slices.Equal(group.Models, filterGPTModels(models)) {
			return errConfigConflict
		}
		original := group.Model
		if generation {
			original, current = group.DefaultGenerationModel, other
		}
		if current != original || expected != nil && *expected != original {
			return errConfigConflict
		}
		if generation {
			group.DefaultGenerationModel = model
			_, err = tx.ExecContext(ctx, `INSERT INTO station_group_generation_settings (group_id,default_model) VALUES (?,?) ON DUPLICATE KEY UPDATE default_model=VALUES(default_model)`, groupID, model)
		} else {
			if !slices.Contains(group.Models, model) {
				return validationError("分组模型列表中没有此 GPT 模型，请刷新列表后重试。")
			}
			group.Model = model
			if _, err = tx.ExecContext(ctx, "UPDATE station_groups SET model=? WHERE id=?", model, groupID); err == nil {
				_, err = tx.ExecContext(ctx, `UPDATE stations SET model=? WHERE id=? AND ?=(SELECT id FROM station_groups WHERE station_id=? AND active=1 ORDER BY position,id LIMIT 1)`, model, stationID, groupID, stationID)
			}
		}
		if err != nil {
			return err
		}
		next.groups = maps.Clone(next.groups)
		next.groups[groupID] = group
		st.Groups = slices.Clone(st.Groups)
		for i, g := range st.Groups {
			if g.ID == groupID {
				st.Groups[i] = group.groupView
			}
		}
		st.Model = st.Groups[0].Model
		next.stations = maps.Clone(next.stations)
		next.stations[stationID] = st
		saved = group.groupView
		_, err = tx.ExecContext(ctx, configChanged)
		return err
	})
	return saved, err
}
