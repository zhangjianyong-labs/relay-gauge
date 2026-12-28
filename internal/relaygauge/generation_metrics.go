package relaygauge

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"math"
	"math/big"
	"sync"
	"time"

	"relaygauge/internal/openai"
)

// Coalesce stream updates for local subscribers. Only the terminal write
// persists metrics, including any usage received at the end of the stream.
func (s *store) generateWithProgress(ctx context.Context, task runTask) (string, openai.Metrics, error) {
	var mu sync.Mutex
	var latest openai.Metrics
	stop := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		ticker := time.NewTicker(time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-stop:
				return
			case <-ticker.C:
				mu.Lock()
				snapshot := latest
				latest = openai.Metrics{}
				mu.Unlock()
				if snapshot.StartedAtMS != 0 {
					s.queueMu.Lock()
					if active, ok := s.pendingTasks[task.id]; ok {
						active.live.Metrics = &snapshot
						s.pendingTasks[task.id] = active
						s.signalWorkbench()
					}
					s.queueMu.Unlock()
				}
			}
		}
	}()
	defer func() {
		close(stop)
		<-done
	}()
	return generate(ctx, task, func(metrics openai.Metrics) {
		mu.Lock()
		latest = metrics
		mu.Unlock()
	})
}

func saveGenerationMetrics(ctx context.Context, tx *sql.Tx, id int64, m openai.Metrics) error {
	// Keep the last request's columns intact for work cards and older readers.
	// Archive earlier usage with the frozen pricing inputs only when retried.
	if len(m.PreviousUsage) > 0 {
		previous, err := json.Marshal(m.PreviousUsage)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE run_request_details
			SET price_json=JSON_SET(COALESCE(price_json,JSON_OBJECT()), '$.previous_usage', CAST(? AS JSON))
			WHERE run_id=?`, string(previous), id); err != nil {
			return err
		}
	}
	if m.UpstreamRequestID != "" {
		if _, err := tx.ExecContext(ctx, `INSERT INTO run_generation_upstream_ids(run_id,request_id) VALUES(?,?) ON DUPLICATE KEY UPDATE request_id=VALUES(request_id)`, id, m.UpstreamRequestID); err != nil {
			return err
		}
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO run_generation_metrics
        (run_id,started_at_ms,last_output_at_ms,first_text_ms,duration_ms,character_count,output_tokens,failure_kind)
        VALUES (?,?,?,?,?,?,?,?) ON DUPLICATE KEY UPDATE last_output_at_ms=?,first_text_ms=?,duration_ms=?,character_count=?,output_tokens=?,failure_kind=?`,
		id, m.StartedAtMS, m.LastOutputAtMS, m.FirstTextMS, m.DurationMS, m.Characters, m.OutputTokens, m.FailureKind,
		m.LastOutputAtMS, m.FirstTextMS, m.DurationMS, m.Characters, m.OutputTokens, m.FailureKind); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, `INSERT INTO run_generation_usage(run_id,input_tokens,cached_tokens,total_tokens) VALUES (?,?,?,?)
        ON DUPLICATE KEY UPDATE input_tokens=VALUES(input_tokens),cached_tokens=VALUES(cached_tokens),total_tokens=VALUES(total_tokens)`,
		id, m.InputTokens, m.CachedTokens, m.TotalTokens)
	return err
}

type generationAttempt struct {
	openai.TokenUsage
	EstimateAmount *string `json:"estimate_amount"`
}

func sumGenerationTokens(a, b *int64) *int64 {
	if a == nil || b == nil || *a > math.MaxInt64-*b {
		return nil
	}
	n := *a + *b
	return &n
}

func (item *runView) applyGenerationRetries(previous []openai.TokenUsage) {
	m := item.Metrics
	last := m.Usage()
	for _, earlier := range previous {
		m.InputTokens = sumGenerationTokens(m.InputTokens, earlier.InputTokens)
		m.CachedTokens = sumGenerationTokens(m.CachedTokens, earlier.CachedTokens)
		m.OutputTokens = sumGenerationTokens(m.OutputTokens, earlier.OutputTokens)
		m.TotalTokens = sumGenerationTokens(m.TotalTokens, earlier.TotalTokens)
	}

	// Price each call separately: their combined input may cross a tier.
	quote := formatPrice(item.Multiplier)
	snap := item.priceRate.snapshot()
	snap.Model, snap.GroupMultiplier = item.Model, &quote
	var input, cache, output, total big.Rat
	add := func(sum *big.Rat, value string) {
		// Only formatted decimals from estimateCodexRequestCost reach here.
		n, _ := new(big.Rat).SetString(value)
		sum.Add(sum, n)
	}
	known := 0
	for _, u := range append(previous, last) {
		snap.CachedTokens = u.CachedTokens
		cost := estimateCodexRequestCost(snap, u.InputTokens, u.OutputTokens)
		item.Attempts = append(item.Attempts, generationAttempt{u, cost.EstimateAmount})
		if cost.EstimateAmount == nil {
			continue
		}
		known++
		item.Currency = cost.Currency
		if u.CachedTokens == nil {
			item.EstimateNote = "缓存用量未回报，按 0 Token 缓存估算"
		}
		add(&input, cost.Basis.InputAmount)
		add(&cache, cost.Basis.CacheAmount)
		add(&output, cost.Basis.OutputAmount)
		add(&total, *cost.EstimateAmount)
	}
	if known == len(item.Attempts) {
		item.EstimateAmount = formatRequestCost(&total)
		item.InputAmount, item.CacheAmount, item.OutputAmount = formatRequestCost(&input), formatRequestCost(&cache), formatRequestCost(&output)
		return
	}
	item.EstimateNote = "总额未知"
	if known > 0 {
		item.EstimateNote += fmt.Sprintf("，已知小计 %s %s", formatRequestCost(&total), item.Currency)
	}
	for i, a := range item.Attempts {
		item.EstimateNote += fmt.Sprintf("；第 %d 次：%s", i+1, a.summary(item.Currency))
	}
}

func (a generationAttempt) summary(currency string) string {
	if a.TokenUsage == (openai.TokenUsage{}) {
		return "用量未采集"
	}
	tokens := func(n *int64) string {
		if n == nil {
			return "—"
		}
		return fmt.Sprint(*n)
	}
	amount := "费用未知"
	if a.EstimateAmount != nil {
		amount = *a.EstimateAmount + " " + currency
	}
	return fmt.Sprintf("输入 %s、缓存 %s、输出 %s、合计 %s Token，%s",
		tokens(a.InputTokens), tokens(a.CachedTokens), tokens(a.OutputTokens), tokens(a.TotalTokens), amount)
}
