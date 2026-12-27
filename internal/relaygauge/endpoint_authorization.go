package relaygauge

import (
	"context"
	"database/sql"
	"strings"
	"sync"

	"relaygauge/internal/relaytransport"
)

const mismatchedEndpointBinding = `EXISTS(SELECT 1 FROM station_groups g JOIN relay_group_bindings b ON b.group_id=g.id
 WHERE g.station_id=s.id AND (c.id IS NULL OR b.connection_id<>c.id))`

// A manually configured station has no imported account. Never silently
// downgrade a station that still has imported group bindings to a manual one.
func (s *store) endpointBinding(ctx context.Context, tx *sql.Tx, stationID int64) (int64, string, error) {
	var connectionID int64
	var accountID string
	var conflict bool
	err := tx.QueryRowContext(ctx, `SELECT COALESCE(c.id,0),COALESCE(c.account_id,''),
 `+mismatchedEndpointBinding+`
 FROM stations s LEFT JOIN relay_connections c ON c.station_id=s.id WHERE s.id=?`, stationID).Scan(&connectionID, &accountID, &conflict)
	if err != nil {
		return 0, "", err
	}
	if conflict || connectionID != 0 && strings.TrimSpace(accountID) == "" {
		return 0, "", validationError("站点账号绑定不明确，请先核对连接。")
	}
	return connectionID, accountID, nil
}

// Never resolve endpointID=0 to a default: a missing or invalid snapshot is
// not a license to choose a new destination. Eligibility is route-specific.
func (s *store) authorizedEndpoint(ctx context.Context, tx *sql.Tx, stationID, endpointID int64) (stationEndpoint, error) {
	if endpointID <= 0 {
		return stationEndpoint{}, relaytransport.ErrNoRoute
	}
	// This is on the hot path for every request and sample. Bind the exact
	// endpoint and account in a single snapshot, without reading siblings.
	row := tx.QueryRowContext(ctx, `SELECT `+endpointColumns+` FROM station_endpoints e
 WHERE e.station_id=? AND e.id=? AND e.enabled AND e.authorized AND e.verified
 AND NOT e.legacy_generation AND e.status<>'deleted'
 AND EXISTS (SELECT 1 FROM endpoint_migration WHERE id=1 AND phase IN ('active','frozen'))
 AND EXISTS (SELECT 1 FROM stations s LEFT JOIN relay_connections c ON c.station_id=s.id
 WHERE s.id=e.station_id AND e.connection_id=COALESCE(c.id,0)
 AND BINARY e.account_id=BINARY COALESCE(c.account_id,'') AND NOT `+mismatchedEndpointBinding+`)`, stationID, endpointID)
	e, err := scanStationEndpoint(row, stationID)
	if err == sql.ErrNoRows || err == nil && e.ConnectionID != 0 && strings.TrimSpace(e.AccountID) == "" {
		return stationEndpoint{}, relaytransport.ErrNoRoute
	}
	return e, err
}

// Cancellation is a local fast path. Another instance can change permission
// at any time; check SQL again before each send and before publishing results.
type endpointTaskSet struct {
	mu    sync.Mutex
	tasks map[int64]map[context.Context]context.CancelFunc
}

func (s *store) watchEndpoint(parent context.Context, endpointID int64) (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithCancel(parent)
	if endpointID <= 0 {
		return ctx, cancel
	}
	set := &s.endpointTasks
	set.mu.Lock()
	if set.tasks == nil {
		set.tasks = make(map[int64]map[context.Context]context.CancelFunc)
	}
	if set.tasks[endpointID] == nil {
		set.tasks[endpointID] = make(map[context.Context]context.CancelFunc)
	}
	set.tasks[endpointID][ctx] = cancel
	set.mu.Unlock()
	return ctx, func() {
		cancel()
		set.mu.Lock()
		delete(set.tasks[endpointID], ctx)
		if len(set.tasks[endpointID]) == 0 {
			delete(set.tasks, endpointID)
		}
		set.mu.Unlock()
	}
}

func (s *store) cancelEndpointTasks(endpointID int64) {
	set := &s.endpointTasks
	set.mu.Lock()
	tasks := set.tasks[endpointID]
	delete(set.tasks, endpointID)
	set.mu.Unlock()
	for _, cancel := range tasks {
		cancel()
	}
}
