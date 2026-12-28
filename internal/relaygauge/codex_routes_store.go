package relaygauge

import (
	"context"
	"database/sql"
	"encoding/json"
	"maps"
	"slices"
)

type responsesRoute struct {
	Model           string                `json:"model"`
	GroupID         int64                 `json:"group_id"`
	Channels        []responsesRouteGroup `json:"channels,omitempty"`
	QualityStatus   string                `json:"quality_status"`
	StrictPaused    bool                  `json:"strict_paused"`
	SelectedGroupID int64                 `json:"selected_group_id,omitempty"`
}

type responsesRouteGroup struct {
	GroupID                  int64         `json:"group_id"`
	Position                 int           `json:"position"`
	StationID                int64         `json:"station_id"`
	StationName              string        `json:"station_name"`
	GroupName                string        `json:"group_name"`
	Status                   string        `json:"status"`
	Judgment                 string        `json:"judgment,omitempty"`
	OverrideUntil            string        `json:"override_until,omitempty"`
	Recovery                 *recoveryView `json:"recovery,omitempty"`
	JudgedRunID              int64         `json:"judged_run_id,omitempty"`
	FingerprintStatus        string        `json:"fingerprint_status,omitempty"`
	FingerprintLastRunID     int64         `json:"fingerprint_last_run_id,omitempty"`
	FingerprintAvoiding      bool          `json:"fingerprint_avoiding"`
	FingerprintRunID         int64         `json:"fingerprint_run_id,omitempty"`
	FingerprintOverrideUntil string        `json:"fingerprint_override_until,omitempty"`
	Impact                   string        `json:"impact,omitempty"`
	FreezeReason             string        `json:"freeze_reason,omitempty"`
	FrozenUntil              string        `json:"frozen_until,omitempty"`
}

func (s *store) listResponsesRoutes() ([]responsesRoute, error) {
	items, _, err := s.codexRouteOverview()
	return items, err
}

func (s *store) codexRouteOverview() ([]responsesRoute, codexQualitySettings, error) {
	items := make([]responsesRoute, 0)
	var quality codexQualitySettings
	err := s.transaction(func(ctx context.Context, tx *sql.Tx) error {
		var err error
		quality, err = readCodexQuality(ctx, tx)
		if err != nil {
			return err
		}
		routes, err := s.savedQualityRoutes(ctx, tx)
		if err != nil || len(routes) == 0 {
			return err
		}
		items = routes
		plans, err := recoveryOverview(ctx, tx)
		if err != nil {
			return err
		}
		for i := range items {
			item := &items[i]
			model := item.Model
			for index := range item.Channels {
				channel := &item.Channels[index]
				channel.Recovery = plans[detectionTarget{channel.StationID, channel.GroupID, model}]
			}
			strict := quality
			strict.Policy = qualityStrict
			_, strictStatus := chooseCodexRoute(item.Channels, strict)
			choice, status := chooseCodexRoute(item.Channels, quality)
			item.QualityStatus, item.SelectedGroupID = status, choice.GroupID
			item.StrictPaused = strictStatus == "paused"
		}
		return nil
	})
	return items, quality, err
}

func (s *store) deleteResponsesRoute(model string) error {
	if err := validateGPTModel(model); err != nil {
		return err
	}
	err := s.editConfig(context.Background(), configRoutes, func(ctx context.Context, tx *sql.Tx, local, db *nodeConfig) error {
		if !slices.Equal(local.channels[model], db.channels[model]) {
			return errConfigConflict
		}
		data, err := lockCodexModelRoutes(ctx, tx)
		if err != nil || data == nil {
			return err
		}
		channels, err := loadCodexRouteChannels(ctx, tx, data)
		if err != nil {
			return err
		}
		previous := channels[model]
		delete(channels, model)
		if err := writeCodexRouteChannels(ctx, tx, channels); err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, "DELETE FROM codex_model_route_health WHERE model = ?", model)
		if err != nil {
			return err
		}
		return invalidateProbeDemand(ctx, tx, previous, nil)
	})
	if err == nil {
		s.probes.invalidate(false)
	}
	return err
}

// Use the same saved order, legacy compatibility and technical checks for
// previews as for a new request. Never invoke the notification path here.
func (s *store) savedQualityRoutes(ctx context.Context, tx *sql.Tx) ([]responsesRoute, error) {
	var data []byte
	err := tx.QueryRowContext(ctx, "SELECT routes_json FROM codex_model_routes WHERE id = 1").Scan(&data)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	channels, err := loadCodexRouteChannels(ctx, tx, data)
	if err != nil || len(channels) == 0 {
		return nil, err
	}
	judgments, err := routeJudgments(ctx, tx, "")
	if err != nil {
		return nil, err
	}
	items := make([]responsesRoute, 0, len(channels))
	for _, model := range slices.Sorted(maps.Keys(channels)) {
		list := channels[model]
		if len(list) == 0 {
			continue
		}
		candidates, err := s.routeCandidates(ctx, tx, model, list, judgments)
		if err != nil {
			return nil, err
		}
		items = append(items, responsesRoute{Model: model, GroupID: list[0], Channels: candidates})
	}
	return items, nil
}

func (s *store) fingerprintRouteImpact(ctx context.Context, tx *sql.Tx, enabled bool) ([]string, error) {
	if !enabled { // Removing a restriction cannot introduce a quality pause.
		return []string{}, nil
	}
	current, err := readCodexQuality(ctx, tx)
	if err != nil {
		return nil, err
	}
	next := current
	next.FingerprintEnabled = enabled
	return s.qualityRouteImpact(ctx, tx, current, next)
}

func (s *store) qualityRouteImpact(ctx context.Context, tx *sql.Tx, current, next codexQualitySettings) ([]string, error) {
	if next.Policy != qualityStrict || (current.Policy == next.Policy && current.FingerprintEnabled == next.FingerprintEnabled) {
		return []string{}, nil
	}
	routes, err := s.savedQualityRoutes(ctx, tx)
	if err != nil {
		return nil, err
	}
	return newlyPausedModels(routes, current, next), nil
}

func newlyPausedModels(routes []responsesRoute, current, next codexQualitySettings) []string {
	paused := []string{}
	for _, route := range routes {
		before, _ := chooseCodexRoute(route.Channels, current)
		if _, status := chooseCodexRoute(route.Channels, next); before.GroupID != 0 && status == "paused" {
			paused = append(paused, route.Model)
		}
	}
	return paused
}

func (s *store) previewRouteAvoidance(model string, groups []int64) ([]int64, error) {
	data, err := json.Marshal(groups)
	if err != nil {
		return nil, err
	}
	avoiding := []int64{}
	err = s.transaction(func(ctx context.Context, tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, `SELECT g.id
			FROM JSON_TABLE(?, '$[*]' COLUMNS (pos FOR ORDINALITY, group_id BIGINT PATH '$')) draft
			JOIN station_groups g ON g.id=draft.group_id
			JOIN model_fingerprint_progress fp ON fp.station_id=g.station_id AND fp.group_id=g.id
			WHERE fp.avoiding=1 AND fp.model_key=UNHEX(SHA2(?,256)) AND BINARY fp.model=? ORDER BY draft.pos`, string(data), model, model)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var group int64
			if err := rows.Scan(&group); err != nil {
				return err
			}
			avoiding = append(avoiding, group)
		}
		return rows.Err()
	})
	return avoiding, err
}
