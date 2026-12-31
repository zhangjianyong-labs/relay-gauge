package relaygauge

import (
	"context"
	"database/sql"
	"time"
)

// Coalesce concurrent triggers, preserving a follow-up pass if a price
// becomes available after its model was already examined.
func (s *store) requestPriceBackfill() {
	p := &s.priceState
	p.mu.Lock()
	if p.filling {
		p.pending = true
		p.mu.Unlock()
		return
	}
	p.filling = true
	p.fillError = ""
	p.mu.Unlock()
	s.workbench.advance(&s.workbench.prices)
	s.group.Go(func() {
		for {
			err := s.fillPrices()
			if err != nil && s.ctx.Err() == nil {
				logPriceError(err)
			}
			p.mu.Lock()
			if !p.pending || s.ctx.Err() != nil {
				p.filling, p.pending = false, false
				if err != nil {
					p.fillError = "补算失败，请稍后手动重试。"
				}
				p.mu.Unlock()
				s.workbench.advance(&s.workbench.prices)
				return
			}
			p.pending = false
			p.mu.Unlock()
		}
	})
}

type priceCounts struct{ missing, backfilled int }
type priceBatch func(context.Context, *sql.Tx) (int, error)

func (s *store) fillPrices() error {
	for _, batch := range []priceBatch{s.backfillPrices, s.backfillCacheEstimates} {
		for {
			n, err := s.runPriceBatch(batch)
			if err != nil {
				return err
			}
			if n < 200 {
				break
			}
			select {
			case <-s.ctx.Done():
				return s.ctx.Err()
			case <-time.After(250 * time.Millisecond):
			}
		}
	}
	counts := map[string]priceCounts{}
	err := s.withCodexChannelRead(s.ctx, func(ctx context.Context, tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, `SELECT model,COUNT(*),0 FROM official_price_backfills GROUP BY model UNION ALL
 SELECT r.model,0,COUNT(*) FROM codex_relay_requests r LEFT JOIN codex_relay_request_costs fees ON r.node_id IS NULL AND fees.request_id=r.id
 WHERE r.finished_at IS NOT NULL AND r.model<>'' AND `+missingOfficialPriceSQL+` GROUP BY r.model`)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var model string
			var n, m int
			if err = rows.Scan(&model, &n, &m); err != nil {
				return err
			}
			model = priceModel(model)
			v := counts[model]
			v.backfilled += n
			v.missing += m
			counts[model] = v
		}
		return rows.Err()
	})
	if err == nil {
		s.priceState.mu.Lock()
		s.priceState.counts = counts
		s.priceState.mu.Unlock()
	}
	return err
}

func (s *store) runPriceBatch(batch priceBatch) (int, error) {
	conn, release, err := s.borrow(s.ctx, s.db, true)
	if err != nil {
		return 0, err
	}
	defer release()
	defer conn.Close()
	if err = s.target.checkConnection(s.ctx, conn); err != nil {
		return 0, err
	}
	tx, err := conn.BeginTx(s.ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	n, err := batch(s.ctx, tx)
	if err != nil {
		return 0, err
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	if n > 0 {
		signalBackground(s.rankingWake)
	}
	return n, nil
}
