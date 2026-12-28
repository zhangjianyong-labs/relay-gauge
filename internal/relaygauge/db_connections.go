package relaygauge

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"slices"
	"strconv"
	"time"

	"github.com/go-sql-driver/mysql"
)

// Only service processes use these candidates. Administrative commands keep
// the original parameter binding, pool and identity enrollment path.
type connectionPolicy struct {
	MainCompress                                 bool
	BulkCompress                                 string
	Interpolate, SummaryRead, SummaryWorker      bool
	MainOpen, MainIdle, RankingOpen, RankingIdle int
	IdleTime, Lifetime                           time.Duration
	legacy                                       bool
}

func connectionPolicyFromEnv() (connectionPolicy, error) {
	p := connectionPolicy{BulkCompress: "ranking", Interpolate: true, SummaryRead: true, SummaryWorker: true, MainIdle: 2, RankingOpen: 4, RankingIdle: 2}
	if os.Getenv("RELAYGAUGE_RANKING_LEGACY") == "1" {
		return connectionPolicy{legacy: true, MainIdle: 2, BulkCompress: "off"}, nil
	}
	for _, setting := range []struct {
		name    string
		dest    any
		choices []string
	}{
		{"MAIN_COMPRESS", &p.MainCompress, []string{"0", "1"}},
		{"BULK_COMPRESS", &p.BulkCompress, []string{"off", "ranking", "selective"}},
		{"INTERPOLATE", &p.Interpolate, []string{"0", "1"}},
		{"SUMMARY_READ", &p.SummaryRead, []string{"0", "1"}},
		{"SUMMARY_WORKER", &p.SummaryWorker, []string{"0", "1"}},
		{"MAIN_OPEN", &p.MainOpen, []string{"16", "32", "64"}},
		{"MAIN_IDLE", &p.MainIdle, []string{"4", "8", "16"}},
		{"RANKING_OPEN", &p.RankingOpen, []string{"4", "8"}},
		{"RANKING_IDLE", &p.RankingIdle, []string{"2", "4"}},
		{"IDLE_TIME", &p.IdleTime, []string{"0", "5m", "15m"}},
		{"LIFETIME", &p.Lifetime, []string{"0", "30m", "60m"}},
	} {
		name := "RELAYGAUGE_DB_" + setting.name
		value := os.Getenv(name)
		if value == "" {
			continue
		}
		if !slices.Contains(setting.choices, value) {
			return connectionPolicy{}, fmt.Errorf("%s 仅支持 %v", name, setting.choices)
		}
		switch dest := setting.dest.(type) {
		case *bool:
			*dest = value == "1"
		case *string:
			*dest = value
		case *int:
			*dest, _ = strconv.Atoi(value)
		case *time.Duration:
			*dest, _ = time.ParseDuration(value)
		}
	}
	return p, nil
}

func (p connectionPolicy) tune(pool *sql.DB, open, idle int) {
	pool.SetMaxOpenConns(open)
	pool.SetMaxIdleConns(idle)
	pool.SetConnMaxIdleTime(p.IdleTime)
	pool.SetConnMaxLifetime(p.Lifetime)
}

func (config *mysqlSettings) openRuntimePool(p connectionPolicy, key []byte) (*sql.DB, error) {
	aead, err := storeCipher(key)
	if err != nil {
		return nil, err
	}
	ctx, stop := context.WithCancelCause(context.Background())
	config.guard = &databaseGuard{ctx: ctx, stop: stop, target: config.Target, cipher: aead, waitObserver: config.waitObserver}
	if p.MainOpen > 0 {
		// Keep the work session, ownership check and existing spare capacity.
		config.guard.ordinary = make(chan struct{}, p.MainOpen-3)
		config.guard.requestSpare = make(chan struct{}, 1)
	}
	pool, err := config.newPool(false, p.MainCompress, p.Interpolate)
	if err == nil {
		p.tune(pool, p.MainOpen, p.MainIdle)
	}
	return pool, err
}

func (s *store) configureRanking(ctx context.Context, config mysqlSettings, p connectionPolicy) error {
	if p.legacy {
		s.rankingSummary = false
		return nil
	}
	if s.target != config.Target || s.target.validate() != nil || s.guard != config.guard {
		return s.guard.reject(errors.New("排名池与主池目标不一致"))
	}
	s.selectiveReads = p.BulkCompress == "selective"
	s.allowPoolFallback = s.guard != nil && !p.MainCompress && p.BulkCompress != "off"
	pool, err := s.rankingPool(ctx, config, p)
	if err != nil {
		if !s.allowPoolFallback || !disconnected(err) || ctx.Err() != nil || s.guard.ctx.Err() != nil {
			return err
		}
		slog.Warn("ranking.pool_unavailable", "event", "ranking.pool_unavailable")
		pool = s.db
		s.poolFallback = true
	}
	s.rankingSummary = p.SummaryRead || p.SummaryWorker
	s.rankingDB = pool
	s.summaryReadDisabled = !p.SummaryRead
	s.summaryWorkerDisabled = !p.SummaryWorker
	return nil
}

func missingTable(err error) bool {
	var me *mysql.MySQLError
	return errors.As(err, &me) && me.Number == 1146
}

func (s *store) startRankingWorker() {
	if !s.rankingSummary || s.summaryWorkerDisabled {
		return
	}
	if s.nodeID != "" {
		s.group.Go(s.scheduleRanking)
	}
}
