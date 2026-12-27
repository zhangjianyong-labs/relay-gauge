package relaygauge

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"slices"
	"strings"

	"relaygauge/internal/relaytransport"
)

type endpointReview struct {
	BaseURL     string   `json:"base_url,omitempty"`
	Sources     []string `json:"sources,omitempty"`
	CrossOrigin bool     `json:"cross_origin"`
	Duplicates  int      `json:"duplicates,omitempty"`
	Review      string   `json:"review,omitempty"`
	Problem     string   `json:"problem,omitempty"`
	Existing    bool     `json:"existing,omitempty"`
}

type endpointScope struct {
	station, connection int64
	account, panel      string
	endpoints           []stationEndpoint
}

func (s *store) endpointScope(ctx context.Context, tx *sql.Tx, station int64, lock bool) (endpointScope, error) {
	scope := endpointScope{station: station}
	phaseQuery := "SELECT phase FROM endpoint_migration WHERE id=1"
	panelQuery := `SELECT COALESCE(c.panel_url,s.base_url) FROM stations s LEFT JOIN relay_connections c ON c.station_id=s.id WHERE s.id=?`
	if lock {
		// Serialize target reservations between stations, never across network I/O.
		phaseQuery += " FOR UPDATE"
		panelQuery += " FOR UPDATE"
	}
	var phase string
	if err := tx.QueryRowContext(ctx, phaseQuery).Scan(&phase); err != nil {
		return scope, err
	}
	if phase != "active" {
		return scope, validationError("端点尚未激活或已冻结。")
	}
	if err := tx.QueryRowContext(ctx, panelQuery, station).Scan(&scope.panel); err != nil {
		return scope, err
	}
	var err error
	scope.connection, scope.account, err = s.endpointBinding(ctx, tx, station)
	if err != nil {
		return scope, err
	}
	scope.endpoints, err = s.stationEndpoints(ctx, tx, station, lock)
	return scope, err
}

func (scope endpointScope) find(id int64, base string) stationEndpoint {
	for _, e := range scope.endpoints {
		if e.ID == id || e.BaseURL == base {
			return e
		}
	}
	return stationEndpoint{}
}

func (scope endpointScope) review(ctx context.Context, tx *sql.Tx, in endpointAction, base string) (endpointReview, error) {
	row := endpointReview{BaseURL: base}
	home, err := url.Parse(scope.panel)
	target, _ := url.Parse(base)
	row.CrossOrigin = err != nil || home.Scheme != "https" || relaytransport.Origin(home) != relaytransport.Origin(target)
	var conflict bool
	var lastID int64
	hash := sha256.Sum256([]byte(base))
	err = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM station_endpoints WHERE target_hash=? AND station_id<>?),
 (SELECT COALESCE(MAX(id),0) FROM station_endpoints WHERE station_id=? AND BINARY base_url=BINARY ?)`, hash[:], scope.station, scope.station, base).Scan(&conflict, &lastID)
	if err != nil {
		return row, err
	}
	current := scope.find(0, base)
	row.Existing = current.ID != 0
	row.Sources = slices.Clone(current.Sources)
	original := scope.find(in.ID, "")
	if in.ID == 0 || original.BaseURL != base || current.LegacyGeneration || current.Status == "removed" || slices.Contains(row.Sources, "manual-input") {
		row.Sources = slices.DeleteFunc(row.Sources, func(source string) bool { return source == "manual-input" })
		if !slices.Contains(row.Sources, "manual") {
			row.Sources = append(row.Sources, "manual")
		}
	}
	switch {
	case conflict:
		row.Problem = "此地址已由其他站点绑定。"
	case slices.ContainsFunc(scope.endpoints, func(e stationEndpoint) bool { return e.Compatibility }):
		row.Problem = "单端点兼容模式不能扩展地址。"
	case in.ID != 0 && (original.ID == 0 || original.editVersion() != in.Version):
		return row, endpointChanged
	case in.ID != 0 && current.ID != 0 && current.ID != in.ID:
		row.Problem = "此地址已在本站配置，不能覆盖已有端点。"
	case original.Status == "ignored" || current.Status == "ignored":
		row.Problem = "请先取消忽略。"
	default:
		// A review is an optimistic precondition, not a reusable permission. Bind
		// even an absent target to its last incarnation, including tombstones.
		state := fmt.Sprintf("%d:%d:%q:%q:%q:%d:%d:%d:%d", scope.station, scope.connection, scope.account, scope.panel, base, lastID, current.editVersion(), in.ID, in.Version)
		row.Review = fmt.Sprintf("%x", sha256.Sum256([]byte(state)))
	}
	return row, nil
}

func (s *store) previewEndpoints(ctx context.Context, in endpointAction) ([]endpointReview, error) {
	if in.ID != 0 && len(in.Addresses) != 1 {
		return nil, validationError("每次只能审核一个已有端点。")
	}
	if len(in.Addresses) == 0 || len(in.Addresses) > 100 {
		return nil, validationError("请一次输入 1 至 100 行地址。")
	}
	seen := map[string]int{}
	var rows []endpointReview
	for i, raw := range in.Addresses {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		base, err := normalizeEndpointBase(strings.TrimSpace(raw))
		if err == nil {
			if n, ok := seen[base]; ok {
				rows[n].Duplicates++
				continue
			}
			seen[base] = len(rows)
			err = s.checkEndpointTarget(ctx, base)
		}
		row := endpointReview{BaseURL: base}
		if err != nil {
			row = endpointReview{Problem: fmt.Sprintf("第 %d 行：仅支持有效的公开 HTTPS 基础地址。", i+1)}
			if errors.Is(err, relaytransport.ErrUnavailable) {
				row.Problem = fmt.Sprintf("第 %d 行：暂时无法解析，请重试。", i+1)
			}
		}
		rows = append(rows, row)
	}
	err := s.relayStationTransaction(ctx, func(ctx context.Context, tx *sql.Tx) error {
		scope, err := s.endpointScope(ctx, tx, in.StationID, false)
		if err != nil {
			return err
		}
		for i, row := range rows {
			if row.Problem != "" {
				continue
			}
			rows[i], err = scope.review(ctx, tx, in, row.BaseURL)
			if err != nil {
				return err
			}
			rows[i].Duplicates = row.Duplicates
		}
		return nil
	})
	return rows, err
}
