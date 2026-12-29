package relaygauge

import (
	"context"
	"database/sql"
)

func fingerprintUsage(ctx context.Context, tx *sql.Tx, now int64) (fingerprintRounds, map[detectionTarget]int, error) {
	var q fingerprintRounds
	counts := map[detectionTarget]int{}
	rows, err := tx.QueryContext(ctx, `SELECT r.station_id,r.group_id,r.model,COUNT(*),SUM(e.ordinary) FROM model_fingerprint_evidence e JOIN model_fingerprint_runs r ON r.id=e.run_id WHERE e.started_day=? AND e.automatic GROUP BY r.station_id,r.group_id,r.model`, fingerprintDay(now))
	if err != nil {
		return q, nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var t detectionTarget
		var n, o int
		if err := rows.Scan(&t.StationID, &t.GroupID, &t.Model, &n, &o); err != nil {
			return q, nil, err
		}
		counts[t] = n
		q.Used += n
		q.Ordinary += o
	}
	return q, counts, rows.Err()
}

func fingerprintRoutes(ctx context.Context, tx *sql.Tx) (map[string][]int64, error) {
	data, err := lockCodexModelRoutes(ctx, tx)
	if err != nil {
		return nil, err
	}
	return loadCodexRouteChannels(ctx, tx, data)
}
