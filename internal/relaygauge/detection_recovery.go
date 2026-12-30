package relaygauge

import (
	"context"
	"database/sql"
	"encoding/json"
	"strings"
)

// The endpoint history contains the stable accepting node. An old session ID,
// a missing snapshot or an idle peer is never evidence of ownership at startup.
// On orderly shutdown even a legacy store can identify its own session.
func (s *store) recoverDetections(ctx context.Context, startup bool) error {
	owner := s.instanceID
	pelican := "SELECT r.id,NULL FROM runs r JOIN run_owners o ON o.run_id=r.id WHERE r.status='running' AND o.instance_id=?"
	fingerprint := "SELECT r.id,r.result_json FROM model_fingerprint_runs r WHERE r.status IN ('queued','running') AND r.accepted_instance=?"
	if startup {
		owner = s.nodeID
		if owner == "" {
			return nil
		}
		// JSON_QUOTE requires a JSON string and preserves exact node identity.
		pelican = `SELECT r.id,NULL FROM runs r JOIN run_endpoints e ON e.run_id=r.id WHERE r.status='running'
 AND BINARY JSON_EXTRACT(IF(JSON_VALID(e.snapshot),e.snapshot,'{}'),'$.instance_id')=BINARY JSON_QUOTE(?)`
		fingerprint = `SELECT r.id,r.result_json FROM model_fingerprint_runs r WHERE r.status IN ('queued','running')
 AND BINARY JSON_EXTRACT(IF(JSON_VALID(r.sampling_egress_json),r.sampling_egress_json,'{}'),'$.instance_id')=BINARY JSON_QUOTE(?)`
	}
	for _, query := range []string{pelican, fingerprint} {
		for {
			count := 0
			err := inTransaction(ctx, s.conn, func(ctx context.Context, tx *sql.Tx) error {
				rows, err := tx.QueryContext(ctx, query+" ORDER BY r.id LIMIT ?", owner, recoveryBatchSize)
				if err != nil {
					return err
				}
				defer rows.Close()
				var ids []any
				var reports [][]byte
				for rows.Next() {
					var id int64
					var data []byte
					if err := rows.Scan(&id, &data); err != nil {
						return err
					}
					ids = append(ids, id)
					reports = append(reports, data)
				}
				count = len(ids)
				if err := rows.Err(); err != nil || count == 0 {
					return err
				}
				if query == fingerprint {
					return interruptFingerprints(ctx, tx, ids, reports)
				}
				in := "(" + strings.TrimSuffix(strings.Repeat("?,", count), ",") + ")"
				if _, err = tx.ExecContext(ctx, "UPDATE runs SET status='error',error=?,html=NULL WHERE status='running' AND id IN "+in, append([]any{stoppedMessage}, ids...)...); err != nil {
					return err
				}
				if _, err = tx.ExecContext(ctx, "INSERT INTO workspace_notifications(kind,source_id,outcome) SELECT 'detection',id,'error' FROM runs WHERE id IN "+in, ids...); err != nil {
					return err
				}
				if _, err = tx.ExecContext(ctx, `INSERT INTO workspace_notification_origins(notification_id,source_node_id)
					SELECT n.id,NULLIF(?,'') FROM workspace_notifications n WHERE n.kind='detection' AND n.source_id IN `+in,
					append([]any{s.nodeID}, ids...)...); err != nil {
					return err
				}
				_, err = tx.ExecContext(ctx, worksChanged)
				return err
			})
			if err != nil {
				return err
			}
			if count < recoveryBatchSize {
				break
			}
		}
	}
	return nil
}

// New runs have no intermediate report. Batch them together, retaining
// partial question charges from older runs that did persist progress.
func interruptFingerprints(ctx context.Context, tx *sql.Tx, ids []any, reports [][]byte) error {
	save := func(result fingerprintResult, runs []any) error {
		result.interrupt()
		payload, err := json.Marshal(result)
		if err != nil {
			return err
		}
		in := strings.Repeat("?,", len(runs)-1) + "?"
		_, err = tx.ExecContext(ctx, `UPDATE model_fingerprint_runs
			SET status='error',error=?,result_json=?,finished_at=CURRENT_TIMESTAMP(3)
			WHERE status IN ('queued','running') AND id IN (`+in+")", append([]any{fingerprintInterrupted, payload}, runs...)...)
		return err
	}
	var empty []any
	for i, data := range reports {
		if len(data) == 0 {
			empty = append(empty, ids[i])
			continue
		}
		var result fingerprintResult
		if err := json.Unmarshal(data, &result); err != nil {
			return err
		}
		if err := save(result, ids[i:i+1]); err != nil {
			return err
		}
	}
	if len(empty) > 0 {
		return save(fingerprintResult{}, empty)
	}
	return nil
}
