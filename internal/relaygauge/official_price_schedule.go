package relaygauge

import (
	"context"
	"database/sql"
	"errors"
	"time"
)

type priceSchedule struct {
	Enabled bool   `json:"enabled"`
	Time    string `json:"time"`
}

func (plan priceSchedule) validate() error {
	clock, err := time.Parse("15:04", plan.Time)
	if err != nil || clock.Format("15:04") != plan.Time {
		return validationError("核查时间须为北京时间 HH:MM。")
	}
	return nil
}

func (s *store) readPriceSchedule(ctx context.Context, tx *sql.Tx) (priceSchedule, error) {
	var plan priceSchedule
	err := tx.QueryRowContext(ctx, "SELECT enabled, check_time FROM official_price_schedules WHERE node_id=?", s.nodeID).Scan(&plan.Enabled, &plan.Time)
	if errors.Is(err, sql.ErrNoRows) {
		return priceSchedule{true, "03:00"}, nil
	}
	if err != nil {
		return plan, err
	}
	return plan, plan.validate()
}

func (s *store) savePriceSchedule(plan priceSchedule) error {
	if err := plan.validate(); err != nil {
		return err
	}
	c, err := s.currentConfig()
	if err != nil || plan == c.priceSchedule {
		return err
	}
	err = s.commitConfig(s.ctx, func(ctx context.Context, tx *sql.Tx, next *nodeConfig) error {
		saved, err := s.readPriceSchedule(ctx, tx)
		if err != nil {
			return err
		}
		if next.priceSchedule != c.priceSchedule || saved != c.priceSchedule {
			return errConfigConflict
		}
		next.priceSchedule = plan
		_, err = tx.ExecContext(ctx, `INSERT INTO official_price_schedules(node_id,enabled,check_time) VALUES(?,?,?)
            ON DUPLICATE KEY UPDATE enabled=VALUES(enabled),check_time=VALUES(check_time)`, s.nodeID, plan.Enabled, plan.Time)
		return err
	})
	if err == nil {
		s.wakePrices()
	}
	return err
}
