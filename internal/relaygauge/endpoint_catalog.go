package relaygauge

import (
	"context"
	"database/sql"
	"encoding/json"
	"maps"
	"slices"
	"time"

	"relaygauge/internal/routeprobe"
)

// There is deliberately no instance, proxy or eligibility in this table.
// Store only the most recent directory for each binding, never the key, an
// authorization header or a hash of a plaintext credential.
const endpointCatalogDDL = `CREATE TABLE IF NOT EXISTS endpoint_group_catalogs (
 endpoint_id BIGINT NOT NULL, group_id BIGINT NOT NULL, binding BINARY(32) NOT NULL,
 observed_at BIGINT NOT NULL, models JSON NOT NULL, confirmed BOOLEAN NOT NULL,
 PRIMARY KEY(endpoint_id,group_id), KEY by_group(group_id),
 FOREIGN KEY(endpoint_id) REFERENCES station_endpoints(id) ON DELETE CASCADE
) ENGINE=InnoDB`

const catalogBinding = `UNHEX(SHA2(CONCAT(e.station_id,':',e.connection_id,':',SHA2(e.account_id,256),':',SHA2(e.base_url,256),':',SHA2(k.ciphertext,256)),256))`

// Manual/sync reads can add facts but not remove models on the evidence of
// one response. The caller checks its original request snapshot before save.
func (s *store) saveEndpointCatalog(ctx context.Context, tx *sql.Tx, stationID, endpointID, groupID int64, models []string) error {
	if endpointID == 0 || len(models) == 0 {
		return nil
	}
	if _, err := s.authorizedEndpoint(ctx, tx, stationID, endpointID); err != nil {
		return err
	}
	_, err := storeCatalogs(ctx, tx, stationID, groupID, map[int64]endpointObservation{endpointID: {models: models}}, time.Now(), false)
	return err
}

type endpointObservation struct {
	models   []string
	disputed bool
}

func storeCatalogs(ctx context.Context, tx *sql.Tx, station, group int64, byEndpoint map[int64]endpointObservation, started time.Time, confirmed bool) (bool, error) {
	var base string
	if err := tx.QueryRowContext(ctx, `SELECT s.base_url FROM stations s JOIN station_groups g ON g.station_id=s.id WHERE s.id=? AND g.id=? AND g.active=1 FOR UPDATE`, station, group).Scan(&base); err != nil {
		return false, err
	}
	for _, id := range slices.Sorted(maps.Keys(byEndpoint)) {
		if byEndpoint[id].disputed {
			continue
		}
		data, err := json.Marshal(byEndpoint[id].models)
		if err != nil {
			return false, err
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO endpoint_group_catalogs(endpoint_id,group_id,binding,observed_at,models,confirmed)
  SELECT e.id,k.group_id,`+catalogBinding+`,?,?,? FROM station_endpoints e JOIN station_group_secrets k ON k.group_id=?
  WHERE e.station_id=? AND e.id=? AND e.enabled=1 AND e.authorized=1 AND e.verified=1 AND e.status<>'deleted'
  ON DUPLICATE KEY UPDATE models=IF(observed_at<VALUES(observed_at),VALUES(models),models),
  confirmed=IF(observed_at<VALUES(observed_at),VALUES(confirmed),confirmed),
  binding=IF(observed_at<VALUES(observed_at),VALUES(binding),binding),observed_at=GREATEST(observed_at,VALUES(observed_at))`, started.UnixMicro(), string(data), confirmed, group, station, id)
		if err != nil {
			return false, err
		}
	}
	rows, err := tx.QueryContext(ctx, `SELECT e.id,COALESCE(c.observed_at,0),c.models,COALESCE(c.confirmed AND c.observed_at>=?,0)
 FROM station_endpoints e JOIN station_group_secrets k ON k.group_id=?
 LEFT JOIN endpoint_group_catalogs c ON c.endpoint_id=e.id AND c.group_id=k.group_id AND c.binding=`+catalogBinding+`
 WHERE e.station_id=? AND e.enabled=1 AND e.authorized=1 AND e.verified=1 AND e.legacy_generation=0 AND e.status<>'deleted' ORDER BY e.id FOR SHARE`, time.Now().Add(-24*time.Hour).UnixMicro(), group, station)
	if err != nil {
		return false, err
	}
	defer rows.Close()
	var union []string
	allFresh := true
	for rows.Next() {
		var raw []byte
		var fresh bool
		var id, observed int64
		if err := rows.Scan(&id, &observed, &raw, &fresh); err != nil {
			return false, err
		}
		if o := byEndpoint[id]; o.disputed && observed < started.UnixMicro() {
			union = append(union, o.models...)
			fresh = false
		}
		allFresh = allFresh && fresh
		if raw != nil {
			var ids []string
			if err := json.Unmarshal(raw, &ids); err != nil {
				return false, err
			}
			union = append(union, ids...)
		}
	}
	if err := rows.Err(); err != nil {
		return false, err
	}
	if len(union) == 0 {
		return false, nil
	}
	old, err := loadGroupModelCache(ctx, tx, group, base)
	if err != nil {
		return false, err
	}
	if !allFresh {
		union = append(union, old...)
	}
	slices.Sort(union)
	models := filterGPTModels(slices.Compact(union))
	// Refresh provenance even when the visible list has not changed.
	return !slices.Equal(old, models), saveGroupModelCache(ctx, tx, group, base, models)
}

func (s *store) publishCatalogs(ctx context.Context, tx *sql.Tx, j *probeJob, out probeResult) (bool, error) {
	// Exits can report different catalogs for the same endpoint. Retain the
	// union of confirmed facts for discovery only; never score this union.
	groups := map[int64]map[int64]endpointObservation{}
	for key, confirmed := range out.confirmed {
		_, id := routeprobe.SplitRouteKey(key)
		for group, models := range confirmed {
			if groups[group] == nil {
				groups[group] = map[int64]endpointObservation{}
			}
			existing := groups[group][id]
			if existing.models == nil {
				groups[group][id] = endpointObservation{models: models}
			} else if !slices.Equal(existing.models, models) {
				groups[group][id] = endpointObservation{models: append(existing.models, models...), disputed: true}
			}
		}
	}
	for _, r := range out.routes {
		for i, g := range r.Groups {
			if groups[g.ID][r.EndpointID].disputed {
				r.Groups[i].Changed = true
			}
		}
	}
	changed := false
	for _, group := range slices.Sorted(maps.Keys(groups)) {
		updated, err := storeCatalogs(ctx, tx, j.station, group, groups[group], j.started, true)
		if err != nil {
			return false, err
		}
		changed = changed || updated
	}
	if changed {
		_, err := tx.ExecContext(ctx, configChanged)
		return true, err
	}
	return false, nil
}

// Age is shared by all exits on this endpoint, not derived from a local
// route score. A fresh measurement may have no two matching directories.
func markCatalogAge(ctx context.Context, tx *sql.Tx, site *siteEgress, now time.Time) error {
	if len(site.Routes) == 0 {
		return nil
	}
	rows, err := tx.QueryContext(ctx, `SELECT e.id,c.group_id FROM station_endpoints e
 JOIN endpoint_group_catalogs c ON c.endpoint_id=e.id
 JOIN station_group_secrets k ON k.group_id=c.group_id
 WHERE e.station_id=? AND c.binding=`+catalogBinding+` AND c.observed_at>?`, site.StationID, now.Add(-24*time.Hour).UnixMicro())
	if err != nil {
		return err
	}
	defer rows.Close()
	fresh := map[[2]int64]bool{}
	for rows.Next() {
		var id, group int64
		if err := rows.Scan(&id, &group); err != nil {
			return err
		}
		fresh[[2]int64{id, group}] = true
	}
	if err := rows.Err(); err != nil {
		return err
	}
	for _, r := range site.Routes {
		for i, g := range r.Groups {
			r.Groups[i].Stale = !fresh[[2]int64{r.EndpointID, g.ID}]
		}
	}
	return nil
}
