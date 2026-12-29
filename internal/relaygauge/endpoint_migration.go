package relaygauge

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"net/netip"
	"net/url"
	"reflect"
	"strings"
	"time"

	"relaygauge/internal/relaytransport"
)

type endpointMigrationInput struct {
	cutover       *endpointCutover
	Action        string `json:"action"`
	OldStopped    bool   `json:"old_stopped"`
	OldFenced     bool   `json:"old_fenced"`
	WritesBlocked bool   `json:"writes_blocked"`
	Drained       bool   `json:"drained"`
}

type endpointMigrationReport struct {
	Phase    string                  `json:"phase"`
	Stations []endpointMigrationItem `json:"stations"`
}

// Only identifiers and fixed codes leave the migration service. In particular
// a malformed legacy URL may contain a secret, even in its path or host.
type endpointMigrationItem struct {
	StationID       int64  `json:"station_id"`
	DefaultID       int64  `json:"default_id"`
	Status          string `json:"status"`
	Generation      string `json:"generation,omitempty"`
	LegacyDetection bool   `json:"legacy_detection,omitempty"`
	StaleCatalogs   int    `json:"stale_catalogs"`
}

type legacyStation struct {
	ID, ConnectionID                   int64
	Base, Gateway, Account, Generation string
	Conflict                           bool
}

func legacyStations(ctx context.Context, tx *sql.Tx, lock bool) ([]legacyStation, error) {
	q := `SELECT s.id,s.base_url,COALESCE(c.id,0),COALESCE(c.base_url,''),COALESCE(c.account_id,''),COALESCE(d.base_url,''),
 EXISTS(SELECT 1 FROM station_groups g JOIN relay_group_bindings b ON b.group_id=g.id WHERE g.station_id=s.id AND (c.id IS NULL OR b.connection_id<>c.id))
 FROM stations s LEFT JOIN relay_connections c ON c.station_id=s.id LEFT JOIN station_generation_settings d ON d.station_id=s.id ORDER BY s.id`
	if lock {
		q += " FOR UPDATE"
	}
	rows, err := tx.QueryContext(ctx, q)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var list []legacyStation
	for rows.Next() {
		var st legacyStation
		if err := rows.Scan(&st.ID, &st.Base, &st.ConnectionID, &st.Gateway, &st.Account, &st.Generation, &st.Conflict); err != nil {
			return nil, err
		}
		list = append(list, st)
	}
	return list, rows.Err()
}

// Resolution has no credentials, never makes a model request and is never
// performed while holding a transaction. Direct sends still pin checked IPs.
func (s *store) checkEndpointTarget(ctx context.Context, base string) error {
	u, err := url.Parse(base)
	if err != nil || !relayPublicURL(u) || strings.ContainsAny(base, "?#\\") {
		return errRelayAddress
	}
	if s.endpointCheck != nil {
		return s.endpointCheck(ctx, base)
	}
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	return relaytransport.CheckPublicTarget(ctx, u.Hostname())
}

func (s *store) planEndpoint(ctx context.Context, st legacyStation, raw string, duplicate, generation bool) stationEndpoint {
	base, err := normalizeEndpointBase(raw)
	e := stationEndpoint{StationID: st.ID, ConnectionID: st.ConnectionID, AccountID: st.Account, BaseURL: base, Sources: []string{"api"}, Status: "unsafe"}
	if generation {
		e.Sources = []string{"generation"}
	}
	if err != nil {
		return e
	}
	gateway, _ := normalizeEndpointBase(st.Gateway)
	primary, _ := normalizeEndpointBase(st.Base)
	if st.Conflict || st.ConnectionID != 0 && (strings.TrimSpace(st.Account) == "" || gateway != primary) || generation && st.ConnectionID == 0 {
		e.Status = "conflict"
		return e
	}
	u, _ := url.Parse(base)
	ip, _ := netip.ParseAddr(u.Hostname())
	local := st.ConnectionID == 0 && (ip.IsLoopback() || ip.IsPrivate() || u.Hostname() == "localhost")
	if !local {
		if err := s.checkEndpointTarget(ctx, base); err != nil {
			if !errors.Is(err, errRelayAddress) {
				e.Status = "unreachable"
			}
			return e
		}
	}
	if generation {
		e.Status = "pending"
		e.LegacyGeneration = true
		return e
	}
	e.Enabled, e.Default, e.Authorized, e.Verified = true, true, true, true
	e.Status = "ready"
	e.ProbeAllowed = true
	if local || duplicate {
		e.Compatibility = true
		e.ProbeAllowed = false
		e.Status = "duplicate"
		if local {
			e.Status = "local"
		}
	}
	return e
}

func (s *store) planEndpoints(ctx context.Context, stations []legacyStation) [][]stationEndpoint {
	counts := map[string]int{}
	generationCounts := map[string]int{}
	for _, st := range stations {
		base, _ := normalizeEndpointBase(st.Base)
		counts[base]++
		if gen, err := normalizeEndpointBase(st.Generation); err == nil && gen != base {
			generationCounts[gen]++
		}
	}
	plans := make([][]stationEndpoint, len(stations))
	for i, st := range stations {
		base, _ := normalizeEndpointBase(st.Base)
		e := s.planEndpoint(ctx, st, st.Base, counts[base] > 1, false)
		plans[i] = []stationEndpoint{e}
		if st.Generation != "" {
			gen, _ := normalizeEndpointBase(st.Generation)
			if gen != "" && gen == base {
				plans[i][0].Sources = append(e.Sources, "generation")
			} else {
				g := s.planEndpoint(ctx, st, st.Generation, false, true)
				if !e.Authorized || e.Compatibility || counts[gen] > 0 || generationCounts[gen] > 1 {
					g.LegacyGeneration = false
				}
				plans[i] = append(plans[i], g)
			}
		}
	}
	return plans
}

// Only shadow rows can be reconciled. A changed account or target gets a
// new identity. The prepared data is never replayed over an active decision.
func (s *store) prepareEndpoints(ctx context.Context, tx *sql.Tx, plan []stationEndpoint) error {
	existing, err := s.stationEndpoints(ctx, tx, plan[0].StationID, true)
	if err != nil {
		return err
	}
	for _, old := range existing {
		keep := false
		for i, e := range plan {
			if e.BaseURL == old.BaseURL && e.ConnectionID == old.ConnectionID && e.AccountID == old.AccountID {
				keep = true
				plan[i].ID, plan[i].Version = old.ID, old.Version
				if !reflect.DeepEqual(old, plan[i]) {
					if err := writeStationEndpoint(ctx, tx, &plan[i]); err != nil {
						return err
					}
				}
			}
		}
		if !keep {
			if _, err := tx.ExecContext(ctx, `DELETE FROM station_endpoints WHERE id=?`, old.ID); err != nil {
				return err
			}
		}
	}
	for i, e := range plan {
		if e.ID == 0 && e.BaseURL != "" {
			if err := writeStationEndpoint(ctx, tx, &plan[i]); err != nil {
				return err
			}
		}
	}
	return nil
}

// Attach prepared identities only to exact matches. Malformed inputs are
// reported without a stored row. Activation and rollback both fail closed
// if a fresh safety check or any saved permission differs.
func matchEndpointPlan(plan, saved []stationEndpoint) bool {
	matched := 0
	complete := true
	for i, e := range plan {
		if e.BaseURL == "" {
			continue
		}
		found := false
		for _, old := range saved {
			if e.BaseURL != old.BaseURL {
				continue
			}
			e.ID, e.Version = old.ID, old.Version
			if reflect.DeepEqual(e, old) {
				plan[i] = old
				matched++
				found = true
			}
			break
		}
		complete = complete && found
	}
	return complete && matched == len(saved)
}

func (s *store) checkEndpointRollback(ctx context.Context, tx *sql.Tx, active bool, baselineMatches bool) error {
	if active {
		if !baselineMatches {
			return validationError("原绑定或目标已变更，回退可能恢复已放弃的地址。")
		}
		var deleted bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM station_endpoints WHERE status='deleted')`).Scan(&deleted); err != nil {
			return err
		}
		if deleted {
			return validationError("存在已放弃或重新添加的端点，旧版无法保留删除记录。")
		}
	}
	if err := endpointJobsDrained(ctx, tx, requireLegacySafe); err != nil {
		return err
	}
	return checkLegacyEgress(ctx, tx, active)
}

func (s *store) endpointMigration(ctx context.Context, in endpointMigrationInput) (endpointMigrationReport, error) {
	report := endpointMigrationReport{Stations: []endpointMigrationItem{}}
	switch in.Action {
	case "preview", "prepare", "activate", "freeze", "resume", "check_rollback":
	default:
		return report, validationError("端点迁移操作无效。")
	}
	if in.requiresDrain() {
		if in.cutover == nil && (!in.OldStopped || !in.OldFenced || !in.WritesBlocked || !in.Drained) {
			return report, validationError("请先停齐并隔离旧版，禁止所有节点新写并排空在途工作。")
		}
		if s.localMigrationBusy() {
			return report, migrationBusy
		}
	}
	if in.Action != "preview" {
		lock, err := s.namedLock(ctx, "endpoint-migration", "shared", false)
		if err != nil {
			return report, err
		}
		if lock == nil {
			return report, validationError("另一实例正在迁移端点。")
		}
		defer lock.release()
		var cancel context.CancelFunc
		ctx, cancel = lock.stationContext(ctx)
		defer cancel()
	}
	if in.Action == "freeze" || in.Action == "resume" {
		return s.changeEndpointFreeze(ctx, in.Action == "freeze")
	}
	rollback := in.Action == "check_rollback"
	var stations []legacyStation
	err := s.relayStationTransaction(ctx, func(ctx context.Context, tx *sql.Tx) error {
		if err := tx.QueryRowContext(ctx, "SELECT phase FROM endpoint_migration WHERE id=1").Scan(&report.Phase); err != nil {
			return err
		}
		var err error
		stations, err = legacyStations(ctx, tx, false)
		return err
	})
	if err != nil {
		return report, err
	}
	active := report.Phase == "active" || report.Phase == "frozen"
	if rollback && report.Phase == "active" {
		return report, validationError("请先冻结端点和路线写入，再检查程序回滚。")
	}
	if active && !rollback && in.Action != "preview" || in.Action == "activate" && report.Phase != "prepared" {
		return report, endpointChanged
	}
	var plans [][]stationEndpoint
	if !active || rollback {
		plans = s.planEndpoints(ctx, stations)
	}
	if in.Action == "prepare" {
		for _, plan := range plans {
			if err := s.configTransaction(ctx, configStations, func(ctx context.Context, tx *sql.Tx) error { return s.prepareEndpoints(ctx, tx, plan) }); err != nil {
				return report, err
			}
		}
	}
	write := s.relayStationTransaction
	if in.Action == "prepare" || in.Action == "activate" {
		write = func(ctx context.Context, f func(context.Context, *sql.Tx) error) error {
			return s.configTransaction(ctx, configStations|configEgress, f)
		}
	}
	err = write(ctx, func(ctx context.Context, tx *sql.Tx) error {
		var phase string
		var baseline []byte
		q := "SELECT phase,baseline FROM endpoint_migration WHERE id=1"
		if in.Action != "preview" {
			q += " FOR UPDATE"
		}
		if err := tx.QueryRowContext(ctx, q).Scan(&phase, &baseline); err != nil {
			return err
		}
		activate := in.Action == "activate"
		if activate {
			if err := endpointJobsDrained(ctx, tx, markHistory); err != nil {
				return err
			}
		}
		current, err := legacyStations(ctx, tx, in.Action != "preview")
		if err != nil {
			return err
		}
		if !reflect.DeepEqual(current, stations) {
			return endpointChanged
		}
		encoded, err := json.Marshal(stations)
		if err != nil {
			return err
		}
		digest := sha256.Sum256(encoded)
		if phase != report.Phase || activate && !bytes.Equal(baseline, digest[:]) {
			return endpointChanged
		}
		if rollback {
			if err := s.checkEndpointRollback(ctx, tx, active, bytes.Equal(baseline, digest[:])); err != nil {
				return err
			}
		}
		defaults := map[int64]stationEndpoint{}
		for i, st := range stations {
			saved, err := s.stationEndpoints(ctx, tx, st.ID, activate || rollback)
			if err != nil {
				return err
			}
			if !active || rollback {
				plan := plans[i]
				matches := matchEndpointPlan(plan, saved)
				if activate && in.cutover != nil && (!plan[0].Authorized || len(plan) > 1 && !plan[1].LegacyGeneration) {
					return endpointNeedsReview
				}
				if activate && !matches {
					return endpointChanged
				}
				if rollback {
					if !plan[0].Authorized || len(plan) > 1 && !plan[1].LegacyGeneration {
						return validationError("旧版会向违规、待核对或失去许可的目标发送凭据，不能回退。")
					}
					if active && !matches {
						return validationError("回退会恢复已撤销、停用或放弃的目标，或丢失新增配置。")
					}
				}
			}
			if active {
				item := migrationItem(st.ID, saved)
				// Never persist malformed addresses (they can contain credentials).
				if item.Generation == "" && st.Generation != "" {
					if _, err := normalizeEndpointBase(st.Generation); err != nil {
						item.Generation = "unsafe"
					}
				}
				if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM endpoint_stale_catalogs WHERE endpoint_id=?`, item.DefaultID).Scan(&item.StaleCatalogs); err != nil {
					return err
				}
				report.Stations = append(report.Stations, item)
				continue
			}
			plan := plans[i]
			item := migrationItem(st.ID, plan)
			item.StaleCatalogs, err = migrationCatalogs(ctx, tx, plan[0], activate)
			if err != nil {
				return err
			}
			if plan[0].Default {
				defaults[st.ID] = plan[0]
			}
			report.Stations = append(report.Stations, item)
		}
		switch in.Action {
		case "prepare":
			report.Phase = "prepared"
		case "activate":
			if err := migrateEgress(ctx, tx, defaults); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, configChanged); err != nil {
				return err
			}
			if in.cutover != nil {
				if err := s.confirmCutover(ctx, tx, in.cutover); err != nil {
					return err
				}
			}
			report.Phase = "active"
		default:
			return nil
		}
		_, err = tx.ExecContext(ctx, `UPDATE endpoint_migration SET phase=?,baseline=? WHERE id=1`, report.Phase, digest[:])
		return err
	})
	if err == nil && in.Action == "activate" {
		s.probes.invalidate(false)
		s.signalWorkbench()
	}
	return report, err
}

func (h *benchmarkHandler) endpointMigration(w http.ResponseWriter, r *http.Request, data map[string]json.RawMessage) {
	if h.workspace == nil {
		writeError(w, 503, "端点迁移暂不可用。")
		return
	}
	in := endpointMigrationInput{Action: "preview"}
	if data != nil {
		if decodeEndpointInput(data, &in) != nil || in.Action == "preview" {
			writeError(w, 400, "端点迁移操作无效。")
			return
		}
	}
	if in.requiresDrain() && (h.activeRequests != nil && h.activeRequests.count() != 0 || h.relay != nil && h.relay.localSyncBusy()) {
		writeStoreResult(w, 200, nil, migrationBusy)
		return
	}
	view, err := h.workspace.endpointMigration(r.Context(), in)
	writeStoreResult(w, 200, view, err)
}
