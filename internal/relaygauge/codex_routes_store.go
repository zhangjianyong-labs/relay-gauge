package relaygauge

import (
	"context"
	"database/sql"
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
	Closures             []qualityClosure `json:"closures,omitempty"`
	GroupID              int64            `json:"group_id"`
	Position             int              `json:"position"`
	StationID            int64            `json:"station_id"`
	StationName          string           `json:"station_name"`
	GroupName            string           `json:"group_name"`
	Status               string           `json:"status"`
	Judgment             string           `json:"judgment,omitempty"`
	JudgedRunID          int64            `json:"judged_run_id,omitempty"`
	FingerprintStatus    string           `json:"fingerprint_status,omitempty"`
	FingerprintLastRunID int64            `json:"fingerprint_last_run_id,omitempty"`
	FingerprintAvoiding  bool             `json:"fingerprint_avoiding"`
	FingerprintRunID     int64            `json:"fingerprint_run_id,omitempty"`
	Impact               string           `json:"impact,omitempty"`
	FreezeReason         string           `json:"freeze_reason,omitempty"`
	FrozenUntil          string           `json:"frozen_until,omitempty"`
}

func (s *store) listResponsesRoutes() ([]responsesRoute, error) {
	items, _, err := s.codexRouteOverview()
	return items, err
}

func (s *store) codexRouteOverview() ([]responsesRoute, codexQualitySettings, error) {

	c, err := s.currentConfig()
	if err != nil {
		return nil, codexQualitySettings{}, err
	}
	return s.routesFromConfig(c), c.quality, nil
}
func (s *store) routesFromConfig(c *nodeConfig) []responsesRoute {
	items := make([]responsesRoute, 0)
	exits := make(map[int64]relayExit)
	for _, model := range slices.Sorted(maps.Keys(c.channels)) {
		list := c.channels[model]
		if len(list) == 0 {
			continue
		}
		candidates := s.relayCandidates(c, model, list, exits)
		choice, status := chooseCodexRoute(candidates, c.quality)
		items = append(items, responsesRoute{Model: model, GroupID: list[0], Channels: candidates, QualityStatus: status, SelectedGroupID: choice.GroupID, StrictPaused: status == "paused"})
	}
	return items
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
		delete(channels, model)
		return writeCodexRouteChannels(ctx, tx, channels)
	})
	if err == nil {
		s.probes.invalidate(false)
	}
	return err
}

func (s *store) previewRouteAvoidance(model string, groups []int64) ([]int64, error) {
	c, err := s.currentConfig()
	if err != nil {
		return nil, err
	}
	avoiding := []int64{}
	for _, id := range groups {
		g := c.groups[id]
		if _, ok := c.closures[g.qualityKey(detectionTarget{g.stationID, id, model}, "fingerprint")]; ok {
			avoiding = append(avoiding, id)
		}
	}
	return avoiding, nil
}
