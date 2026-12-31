package relaygauge

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"relaygauge/internal/responses"
)

// Use a verified pool session, not the session that owns the process lease.
// A lost COMMIT reply must not prevent verification on another connection.
func (s *store) requestSession(fn func(context.Context, *sql.Conn) error) error {
	if s.ctx == nil {
		return errStoreUnavailable
	}
	ctx, cancel := context.WithTimeout(s.ctx, storeTimeout)
	defer cancel()
	// One short snapshot may use the spare slot. A station lock holding
	// the last ordinary slot must not starve completion. Observations and
	// ordinary reads cannot use this spare; owner probes keep their slot.
	var spare chan struct{}
	if s.guard != nil {
		if s.guard.ctx.Err() != nil {
			return errStoreUnavailable
		}
		spare = s.guard.requestSpare
	}
	conn, release, err := s.borrowWithSpare(ctx, s.db, true, spare)
	if err != nil {
		return err
	}
	defer release()
	defer conn.Close()
	if s.guard == nil {
		if err := s.target.checkConnection(ctx, conn); err != nil {
			return err
		}
	}
	return fn(ctx, conn)
}

func (s *store) acceptCodexRequest(r responses.RequestRecord) error {
	// Autocommit. Never replay an ambiguous INSERT or acknowledge a duplicate.
	return s.requestSession(func(ctx context.Context, conn *sql.Conn) error {
		_, err := conn.ExecContext(ctx, `INSERT INTO codex_relay_requests
			(id,node_id,node,protocol,started_at,status,model,group_name,codex_cli)
			VALUES (?,?,?,?,?,'active','','',?)`, r.ID, s.nodeID, s.node, r.Protocol, r.StartedAt, r.CodexCLI)
		return err
	})
}

type requestState struct {
	nodeID, finishID sql.NullString
	status           string
	started          time.Time
}

func (s *store) requestState(id string) (state requestState, err error) {
	err = s.requestSession(func(ctx context.Context, conn *sql.Conn) error {
		return conn.QueryRowContext(ctx, "SELECT node_id,status,finish_id,started_at FROM codex_relay_requests WHERE id=?", id).
			Scan(&state.nodeID, &state.status, &state.finishID, &state.started)
	})
	return
}

func (s *store) recordCodexRequest(r responses.RequestRecord) error {
	switch r.WriteStep() {
	case responses.AcceptRequest:
		return s.acceptCodexRequest(r)
	case responses.RouteAfterAcceptance:
		s.observeCodexSelection(r)
		return nil
	}

	// Non-proxy imports have no explicit admission callback. They follow the
	// same lifecycle; never upsert a terminal or adopt a legacy/foreign row.
	standaloneSelection := false
	if !r.Accepted() {
		state, err := s.requestState(r.ID)
		switch {
		case errors.Is(err, sql.ErrNoRows):
			standaloneSelection = r.Status != "running" && r.StationID != 0
			if err := s.acceptCodexRequest(r); err != nil {
				return err
			}
		case err != nil:
			return err
		case !state.nodeID.Valid || state.nodeID.String != s.nodeID || state.status != "active":
			return nil
		default:
			r.StartedAt = state.started
		}
		if r.Status == "running" {
			if r.StationID != 0 {
				s.observeCodexSelection(r)
			}
			return nil
		}
	}
	first, err := s.finishCodexRequest(r)
	if err != nil {
		return fmt.Errorf("phase=write_terminal_snapshot: %w", err)
	}
	if first {
		if r.Status == "success" && !r.FinishedAt.IsZero() {
			if standaloneSelection {
				s.observeCodexSelection(r)
			}
			s.observeCodexSuccess(r)
		}
		s.workbench.advance(&s.workbench.requests)
	}
	return nil
}

var errRequestNotActive = errors.New("中转请求不在本节点活动状态")

// The conditional update serializes completions. A unique write token also
// distinguishes our own lost commit acknowledgement from another callback.
// Lock order: retry group (if any), request, ranking invalidation; roll back
// the entire transaction, including the sequence, on any predicate miss.
func (s *store) finishCodexRequest(r responses.RequestRecord) (bool, error) {
	historical, done := s.daily.register(r.StartedAt)
	defer done()
	late := r.StartedAt.Before(time.Now().UTC().Add(-storeTimeout))
	invalidatesDay := historical || late
	token := rand.Text()
	for attempt := 0; ; attempt++ {
		var committing bool
		err := s.requestSession(func(ctx context.Context, conn *sql.Conn) error {
			return requestSnapshotTransaction(ctx, conn, func(ctx context.Context, tx *sql.Tx) error {
				if err := s.updateCodexRequest(ctx, tx, r, token); err != nil {
					return err
				}
				if invalidatesDay {
					if err := s.invalidatePriceDays(ctx, tx, []priceDay{{s.nodeID, dayName(r.StartedAt)}}); err != nil {
						return err
					}
				}
				committing = true
				return nil
			})
		})
		if err == nil {
			if invalidatesDay || s.daily.noteOpenTerminal(r.StartedAt) {
				signalBackground(s.rankingWake)
			}
			return true, nil
		}
		if !committing && !errors.Is(err, errRequestNotActive) && !disconnected(err) && !databaseTimeout(err) {
			return false, err
		}
		state, readErr := s.requestState(r.ID)
		if committing && !invalidatesDay && (readErr != nil || state.status == "active") {
			// A failed or still-active plain read cannot prove that the server
			// finished COMMIT. Preserve the row fence before releasing the writer.
			s.daily.uncertain(r.StartedAt, r.ID)
		}
		if readErr != nil {
			return false, errors.Join(err, readErr)
		}
		if !state.nodeID.Valid || state.nodeID.String != s.nodeID {
			return false, errRequestNotActive
		}
		if state.status != "active" {
			committed := state.finishID.String == token
			if committing && (invalidatesDay || committed && s.daily.noteOpenTerminal(r.StartedAt)) {
				signalBackground(s.rankingWake)
			}
			return committed, nil
		}
		if attempt >= 1 {
			return false, err
		}
	}
}

func nextRequestAttempt(ctx context.Context, tx *sql.Tx, r responses.RequestRecord) (int, error) {
	if r.RetryGroup == "" || r.RetryAttempt <= 0 || r.FinishedAt.IsZero() {
		return r.RetryAttempt, nil
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO codex_relay_request_attempt_groups (retry_group, attempt_count, updated_at)
		VALUES (?,1,UTC_TIMESTAMP(6)) ON DUPLICATE KEY UPDATE attempt_count=attempt_count+1, updated_at=VALUES(updated_at)`, r.RetryGroup); err != nil {
		return 0, fmt.Errorf("phase=increment_request_attempt_group: %w", err)
	}
	var n int
	err := tx.QueryRowContext(ctx, "SELECT attempt_count FROM codex_relay_request_attempt_groups WHERE retry_group=?", r.RetryGroup).Scan(&n)
	return n, err
}

func (s *store) updateCodexRequest(ctx context.Context, tx *sql.Tx, r responses.RequestRecord, token string) error {
	status := r.Status
	if status == "interrupted" {
		status = "disconnected"
	}
	if status != "success" && status != "error" && status != "disconnected" {
		return errRequestNotActive
	}
	var first, finished, quote, calculated, longContext, switched any
	if r.Model != "" {
		switched = r.RouteSwitched
	}
	if !r.FirstByteAt.IsZero() {
		first = r.FirstByteAt
	}
	if !r.FinishedAt.IsZero() {
		finished = r.FinishedAt
	}
	var endpoint endpointHistory
	if r.EndpointURL != "" && (r.EgressMode == "direct" || r.EgressMode == "proxy") {
		if base, err := normalizeEndpointBase(r.EndpointURL); err == nil {
			endpoint = endpointHistory{EndpointID: r.EndpointID, EndpointName: r.EndpointName, EndpointURL: base, EndpointVersion: r.EndpointVersion, RouteVersion: r.RouteVersion, SelectionVersion: r.SelectionVersion}
		}
	}
	c := r.CostSnapshot
	if !c.QuoteCapturedAt.IsZero() {
		quote = c.QuoteCapturedAt.UTC()
	}
	var cost codexRequestCostEstimate
	var basis any
	if c.StationID != 0 || c.ConnectionID != 0 || c.Provider != "" || c.RemoteGroupID != "" {
		longContext = c.LongContext
		cost = estimateCodexRequestCost(codexRequestCostSnapshot{
			Model: r.Model, Currency: c.Currency, QuoteUpdatedAt: c.QuoteUpdatedAt, CachedPrice: c.CachedPrice, LongCachedPrice: c.LongCachedPrice,
			CachedTokens: r.CachedTokens, CacheInvalid: r.CachedUsageStatus != nil && *r.CachedUsageStatus == "invalid",
			InputPricePerMillion: c.InputPricePerMillion, OutputPricePerMillion: c.OutputPricePerMillion,
			LongContext: c.LongContext, LongContextThreshold: c.LongContextThreshold, LongContextInputMultiplier: c.LongContextInputMultiplier,
			LongContextOutputMultiplier: c.LongContextOutputMultiplier, GroupMultiplier: c.GroupMultiplier,
		}, r.InputTokens, r.OutputTokens)
		if cost.StandardAmount != nil {
			cost.Basis.Amount = cost.EstimateAmount
			cost.Basis.PriceVersion = c.PriceVersion
			raw, err := json.Marshal(cost.Basis)
			if err != nil {
				return err
			}
			basis, calculated = string(raw), time.Now().UTC()
		}
	}
	attempt, err := nextRequestAttempt(ctx, tx, r)
	if err != nil {
		return err
	}
	up := r.UpstreamRequest
	result, err := tx.ExecContext(ctx, `UPDATE codex_relay_requests SET
		finish_id=?,status=?,interrupted=?,error=NULLIF(?,''),finished_at=?,first_byte_at=?,protocol=?,model=?,
		group_id=NULLIF(?,0),group_name=?,station_id=NULLIF(?,0),station_name=IF(?=0,NULL,?),
		route_position=NULLIF(?,0),auto_switched=?,route_reason=NULLIF(?,''),egress_mode=NULLIF(?,''),proxy_node_id=NULLIF(?,''),proxy_name=NULLIF(?,''),
		endpoint_id=?,endpoint_name=?,endpoint_url=?,endpoint_version=?,route_version=?,selection_version=?,
		reasoning_effort=?,reasoning_captured=?,retry_group=NULLIF(?,''),retry_attempt=?,tool_call_count=?,tool_result_count=?,continuity_status=?,failure_kind=?,
		upstream_id=NULLIF(?,''),id_source=NULLIF(?,''),id_status=NULLIF(?,''),forwarding=NULLIF(?,''),http_status=NULLIF(?,0),
		input_tokens=?,output_tokens=?,total_tokens=?,cached_tokens=?,input_status=?,cached_status=?,cost_amount=?,cost_unit=NULLIF(?,''),
		connection_id=NULLIF(?,0),provider=NULLIF(?,''),panel_origin=NULLIF(?,''),gateway_base_url=NULLIF(?,''),account_id_hash=NULLIF(?,''),remote_group_id=NULLIF(?,''),remote_key_id=NULLIF(?,''),group_multiplier=?,quote_captured_at=?,
		currency=NULLIF(?,''),price_version=NULLIF(?,''),input_price_per_million=?,output_price_per_million=?,long_context=?,long_context_threshold=NULLIF(?,0),long_context_input_multiplier=?,long_context_output_multiplier=?,
		standard_amount=?,estimate_amount=?,estimate_reason=NULLIF(?,''),basis=?,calculated_at=?
		WHERE id=? AND node_id=? AND status='active' AND finished_at IS NULL`,
		token, status, r.Status == "interrupted", r.Error, finished, first, r.Protocol, r.Model,
		r.GroupID, r.GroupName, r.StationID, r.StationID, r.StationName,
		r.RoutePosition, switched, r.RouteReason, r.EgressMode, r.ProxyNodeID, r.ProxyName,
		endpoint.EndpointID, endpoint.EndpointName, endpoint.EndpointURL, endpoint.EndpointVersion, endpoint.RouteVersion, endpoint.SelectionVersion,
		r.ReasoningEffort, r.ReasoningCaptured, r.RetryGroup, attempt, r.ToolCallCount, r.ToolResultCount, r.ContinuityStatus, r.FailureKind,
		up.ID, up.Source, up.IDStatus, up.Forwarding, up.HTTPStatus,
		r.InputTokens, r.OutputTokens, r.TotalTokens, r.CachedTokens, r.InputUsageStatus, r.CachedUsageStatus, r.CostAmount, r.CostUnit,
		c.ConnectionID, c.Provider, c.PanelURL, c.BaseURL, c.AccountIDHash, c.RemoteGroupID, c.RemoteKeyID, c.GroupMultiplier, quote,
		c.Currency, c.PriceVersion, nullableCostString(c.InputPricePerMillion), nullableCostString(c.OutputPricePerMillion), longContext, c.LongContextThreshold, nullableCostString(c.LongContextInputMultiplier), nullableCostString(c.LongContextOutputMultiplier),
		cost.StandardAmount, cost.EstimateAmount, cost.Reason, basis, calculated, r.ID, s.nodeID)
	if err != nil {
		return fmt.Errorf("phase=write_request_details: %w", err)
	}
	n, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if n != 1 {
		return errRequestNotActive
	}
	return nil
}
