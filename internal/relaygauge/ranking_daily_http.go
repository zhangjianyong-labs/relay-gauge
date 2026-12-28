package relaygauge

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"time"
)

const dailyScheduleDDL = `CREATE TABLE IF NOT EXISTS codex_daily_schedules (
 node_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin PRIMARY KEY,
 run_time CHAR(5) NOT NULL
) ENGINE=InnoDB`

func validateDailyTime(at string) error {
	clock, err := time.Parse("15:04", at)
	if err != nil || clock.Format("15:04") != at {
		return validationError("汇总时间须为北京时间 HH:MM。")
	}
	return nil
}

func (s *store) readDailyTime(ctx context.Context, tx *sql.Tx) (string, error) {
	var at string
	err := tx.QueryRowContext(ctx, "SELECT run_time FROM codex_daily_schedules WHERE node_id=?", s.nodeID).Scan(&at)
	if errors.Is(err, sql.ErrNoRows) {
		return "00:30", nil
	}
	if err != nil {
		return "", err
	}
	return at, validateDailyTime(at)
}

func (s *store) saveDailyTime(ctx context.Context, current, at string) error {
	if err := validateDailyTime(at); err != nil || current == at {
		return err
	}
	err := s.commitConfig(ctx, func(ctx context.Context, tx *sql.Tx, next *nodeConfig) error {
		saved, err := s.readDailyTime(ctx, tx)
		if err != nil {
			return err
		}
		if next.dailyTime != current || saved != current {
			return errConfigConflict
		}
		next.dailyTime = at
		_, err = tx.ExecContext(ctx, `INSERT INTO codex_daily_schedules(node_id,run_time) VALUES(?,?)
 ON DUPLICATE KEY UPDATE run_time=VALUES(run_time)`, s.nodeID, at)
		return err
	})
	if err == nil {
		signalBackground(s.rankingWake)
	}
	return err
}

func (h *benchmarkHandler) dailyStats(w http.ResponseWriter, r *http.Request, data map[string]json.RawMessage) {
	s := h.workspace
	if s == nil {
		writeError(w, 503, "日统计不可用。")
		return
	}
	c, err := s.currentConfig()
	if err != nil {
		writeStoreResult(w, 200, nil, err)
		return
	}
	at := c.dailyTime
	if r.URL.Path == "/api/daily-stats/rebuild" {
		var from, to string
		if len(data) != 2 || json.Unmarshal(data["from"], &from) != nil || json.Unmarshal(data["to"], &to) != nil {
			writeError(w, 400, "请指定重算起止日。")
			return
		}
		start, e1 := time.Parse(time.DateOnly, from)
		end, e2 := time.Parse(time.DateOnly, to)
		if e1 != nil || e2 != nil || start.Year() < 1001 || end.Before(start) || to >= dayName(time.Now()) || end.Sub(start) > 365*24*time.Hour {
			writeError(w, 400, "请指定过去日期，单次最多 366 天。")
			return
		}
		for day := start; !day.After(end); day = day.AddDate(0, 0, 1) {
			if err = s.rebuildDay(r.Context(), day.Add(-beijingOffset), true); err != nil {
				break
			}
		}
	} else if r.Method == http.MethodPost {
		if len(data) != 1 || json.Unmarshal(data["time"], &at) != nil {
			writeError(w, 400, "请指定汇总时间。")
			return
		}
		err = s.saveDailyTime(r.Context(), c.dailyTime, at)
	}
	writeStoreResult(w, 200, map[string]string{"time": at}, err)
}
