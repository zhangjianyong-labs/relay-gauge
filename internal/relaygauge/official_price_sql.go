package relaygauge

import (
	"context"
	"database/sql"
	"encoding/json"
	"maps"
	"reflect"
	"slices"
	"strings"
	"time"
)

func (s *store) initPrices(ctx context.Context) error {
	for _, q := range []string{
		`CREATE TABLE IF NOT EXISTS official_model_prices(model VARCHAR(191) PRIMARY KEY,data LONGTEXT NOT NULL) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin`,
		`CREATE TABLE IF NOT EXISTS official_model_price_history(id BIGINT PRIMARY KEY AUTO_INCREMENT, model VARCHAR(191),data LONGTEXT NOT NULL, KEY(model,id)) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin`,
		`CREATE TABLE IF NOT EXISTS official_price_sync_runs(id BIGINT PRIMARY KEY AUTO_INCREMENT, started DATETIME(6), finished DATETIME(6),message TEXT, node VARCHAR(64), next_at DATETIME(6), last_success DATETIME(6),lease_until DATETIME(6),owner VARCHAR(64),attempt INT DEFAULT 0,fill BOOLEAN DEFAULT FALSE,manual BOOLEAN DEFAULT FALSE) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4`,
		priceBackfillDDL, priceProxyDDL, estimateDDL, dailyStateDDL, dailyScheduleDDL, dailyStatsDDL, dailyCoverageDDL, dailyScanDDL,
		`CREATE TABLE IF NOT EXISTS official_price_schedules (
          node_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin PRIMARY KEY,
          enabled BOOLEAN NOT NULL, check_time CHAR(5) NOT NULL
        ) ENGINE=InnoDB`,
	} {
		if _, err := s.conn.ExecContext(ctx, q); err != nil {
			return err
		}
	}
	return inTransaction(ctx, s.conn, func(ctx context.Context, tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, `INSERT IGNORE INTO official_price_sync_runs(id) VALUES(1)`)
		if err != nil {
			return err
		}
		n, err := res.RowsAffected()
		if n == 0 || err != nil {
			return err
		}
		prices := map[string]*modelPrice{}
		var changes []priceChange
		for model, rate := range seedPrices() {
			p := &modelPrice{Model: model, CheckedAt: officialPriceVersion + "T00:00:00Z"}
			changes = append(changes, p.activate(&rate, "seed", officialPriceVersion, p.CheckedAt))
			prices[model] = p
		}
		return savePrices(ctx, tx, prices, changes)
	})
}
func savePrices(ctx context.Context, tx *sql.Tx, prices map[string]*modelPrice, changes []priceChange) error {
	// Bulk statements keep bootstrap short even across the SSH database tunnel.
	for _, items := range []struct {
		table  string
		suffix string
	}{
		{"official_model_prices", " ON DUPLICATE KEY UPDATE data=VALUES(data)"},
		{"official_model_price_history", ""},
	} {
		var args []any
		add := func(model string, v any) error {
			data, e := json.Marshal(v)
			if e == nil {
				args = append(args, model, data)
			}
			return e
		}
		if items.suffix != "" {
			for _, model := range slices.Sorted(maps.Keys(prices)) {
				if err := add(model, prices[model]); err != nil {
					return err
				}
			}
		} else {
			for _, c := range changes {
				if err := add(c.Model, c); err != nil {
					return err
				}
			}
		}
		if len(args) > 0 {
			if _, err := tx.ExecContext(ctx, "INSERT INTO "+items.table+"(model,data) VALUES "+strings.TrimSuffix(strings.Repeat("(?,?),", len(args)/2), ",")+items.suffix, args...); err != nil {
				return err
			}
		}
	}
	return nil
}

// A nil list is the full catalog for startup and ranking. Backfill readers
// request only the models on the current page, once per model.
func priceFilter(models []string) (string, []any) {
	if len(models) == 0 {
		return "", nil
	}
	slices.Sort(models)
	models = slices.Compact(models)
	args := make([]any, len(models))
	for i, m := range models {
		args[i] = m
	}
	return " WHERE model IN (" + strings.TrimSuffix(strings.Repeat("?,", len(args)), ",") + ")", args
}

func readPrices(ctx context.Context, tx *sql.Tx) (map[string]*modelPrice, error) {
	return readPriceRows(ctx, tx, "")
}
func readPriceRows(ctx context.Context, tx *sql.Tx, suffix string, args ...any) (map[string]*modelPrice, error) {
	rows, err := tx.QueryContext(ctx, "SELECT model,data FROM official_model_prices"+suffix, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]*modelPrice{}
	for rows.Next() {
		var data []byte
		var p modelPrice
		var model string
		if err := rows.Scan(&model, &data); err != nil {
			return nil, err
		}
		if err := json.Unmarshal(data, &p); err != nil {
			return nil, err
		}
		p.Model = model
		out[model] = &p
	}
	return out, rows.Err()
}

// CheckedAt alone is local runtime information. Keep the persisted observation
// timestamp for candidate decisions and skip even the config writer on a no-op.
func (s *store) observePrices(c *nodeConfig, rates map[string]priceRate, at string) error {
	changed := map[string]*modelPrice{}
	var history []priceChange
	fill := false
	for model, previous := range c.prices {
		p := *previous
		var observed *priceRate
		if rate, ok := rates[model]; ok {
			observed = &rate
		}
		if observed == nil && p.Active == nil {
			continue
		}
		events := p.observe(observed, at)
		p.CheckedAt = previous.CheckedAt
		if reflect.DeepEqual(p, *previous) {
			continue
		}
		fill = fill || previous.Active == nil
		p.CheckedAt = at
		changed[model] = &p
		history = append(history, events...)
	}
	for model, rate := range rates {
		if c.prices[model] != nil {
			continue
		}
		p := &modelPrice{Model: model}
		history = append(history, p.observe(&rate, at)...)
		changed[model] = p
		fill = true
	}
	if len(changed) == 0 {
		return nil
	}
	return s.publishPrices(c, changed, history, fill)
}

func (s *store) changePrice(action, model, id string) error {
	c, err := s.currentConfig()
	if err != nil {
		return err
	}
	if c.prices[model] == nil {
		return validationError("未找到模型。")
	}
	p := *c.prices[model]
	confirm := action == "confirm"
	event, err := p.decide(id, confirm, priceTime(time.Now()))
	if err != nil {
		return err
	}
	return s.publishPrices(c, map[string]*modelPrice{model: &p}, []priceChange{event}, confirm)
}

func (s *store) publishPrices(c *nodeConfig, changed map[string]*modelPrice, history []priceChange, fill bool) error {
	err := s.commitConfig(s.ctx, func(ctx context.Context, tx *sql.Tx, next *nodeConfig) error {
		for model := range changed {
			if !reflect.DeepEqual(next.prices[model], c.prices[model]) {
				return errConfigConflict
			}
		}
		filter, args := priceFilter(slices.Collect(maps.Keys(changed)))
		saved, err := readPriceRows(ctx, tx, filter+" ORDER BY model FOR UPDATE", args...)
		if err != nil {
			return err
		}
		next.prices = maps.Clone(next.prices)
		for model, p := range changed {
			if !reflect.DeepEqual(c.prices[model], saved[model]) {
				return errConfigConflict
			}
			next.prices[model] = p
		}
		return savePrices(ctx, tx, changed, history)
	})
	if err == nil && fill {
		s.requestPriceBackfill()
	}
	return err
}
