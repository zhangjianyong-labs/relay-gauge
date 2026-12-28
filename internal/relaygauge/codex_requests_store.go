package relaygauge

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"time"

	"github.com/go-sql-driver/mysql"

	"relaygauge/internal/dbtraffic"
	"relaygauge/internal/responses"
)

type codexRelayRequestView struct {
	endpointHistory
	ID                      string                     `json:"id"`
	Protocol                *string                    `json:"protocol"`
	Node                    *string                    `json:"node"`
	Model                   string                     `json:"model"`
	ReasoningEffort         *string                    `json:"reasoning_effort"`
	ReasoningEffortRecorded bool                       `json:"reasoning_effort_recorded"`
	StationID               *int64                     `json:"station_id,omitempty"`
	StationName             *string                    `json:"station_name,omitempty"`
	GroupID                 int64                      `json:"group_id"`
	GroupName               string                     `json:"group_name"`
	RoutePosition           *int                       `json:"route_position,omitempty"`
	RouteSwitched           *bool                      `json:"route_switched,omitempty"`
	RouteReason             *string                    `json:"route_reason,omitempty"`
	EgressMode              string                     `json:"egress_mode,omitempty"`
	ProxyNodeID             *string                    `json:"proxy_node_id,omitempty"`
	ProxyName               *string                    `json:"proxy_name,omitempty"`
	StartedAt               string                     `json:"started_at"`
	FirstByteAt             *string                    `json:"first_byte_at"`
	FinishedAt              *string                    `json:"finished_at,omitempty"`
	FirstByteMS             *float64                   `json:"first_byte_ms"`
	DurationMS              *float64                   `json:"duration_ms"`
	OutputTPS               *float64                   `json:"output_tps"`
	ReceivedBytes           int64                      `json:"received_bytes"`
	LastOutputAt            *string                    `json:"last_output_at"`
	InputTokens             *int64                     `json:"input_tokens"`
	InputTokensStatus       string                     `json:"input_tokens_status,omitempty"`
	OutputTokens            *int64                     `json:"output_tokens"`
	TotalTokens             *int64                     `json:"total_tokens"`
	CachedTokens            *int64                     `json:"cached_tokens"`
	CachedTokensStatus      string                     `json:"cached_tokens_status,omitempty"`
	CostAmount              *string                    `json:"cost_amount"`
	CostUnit                *string                    `json:"cost_unit"`
	Billing                 codexRequestBilling        `json:"billing"`
	EstimateBasis           *estimateBasis             `json:"estimate_basis,omitempty"`
	Estimate                *codexRequestMoney         `json:"estimate"`
	StandardCost            *codexRequestMoney         `json:"standard_cost"`
	PriceBackfill           *priceBackfillView         `json:"price_backfill,omitempty"`
	Comparable              bool                       `json:"comparable"`
	ExcludedReason          *string                    `json:"excluded_reason"`
	Status                  string                     `json:"status"`
	Error                   string                     `json:"error,omitempty"`
	UpstreamRequest         *responses.UpstreamRequest `json:"upstream_request"`
	RetryGroup              *string                    `json:"retry_group,omitempty"`
	RetryAttempt            int                        `json:"retry_attempt,omitempty"`
	ToolCallCount           int                        `json:"tool_call_count,omitempty"`
	ToolResultCount         int                        `json:"tool_result_count,omitempty"`
	ContinuityStatus        string                     `json:"continuity_status,omitempty"`
	FailureKind             string                     `json:"failure_kind,omitempty"`
}

type codexRequestMoney struct {
	Amount   *string `json:"amount"`
	Currency *string `json:"currency"`
	Reason   *string `json:"reason"`
}

// An instant ALTER can invalidate a snapshot before it reaches a related
// table. Retry only failed statements after rollback, never a failed commit.
func requestSnapshotTransaction(ctx context.Context, conn *sql.Conn, write func(context.Context, *sql.Tx) error) error {
	for attempt := 0; ; attempt++ {
		var changed bool
		err := inTransaction(ctx, conn, func(ctx context.Context, tx *sql.Tx) error {
			err := write(ctx, tx)
			var server *mysql.MySQLError
			changed = errors.As(err, &server) && server.Number == 1412
			return err
		})
		if !changed || attempt >= 3 {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(50 * time.Millisecond << attempt):
		}
	}
}

// Keep the whole transaction, including ordinary pool acquisition, on one
// deadline. Canceling a MySQL query can discard its connection, so never
// run it on the session holding the instance lock.
func (s *store) fingerprintTransaction(timeout time.Duration, action func(context.Context, *sql.Tx) error) error {
	if s.ctx == nil {
		return errStoreUnavailable
	}
	ctx, cancel := context.WithTimeout(s.ctx, timeout)
	defer cancel()
	conn, release, err := s.borrow(ctx, s.db, true)
	if err != nil {
		return err
	}
	defer release()
	defer conn.Close()
	if err := s.target.checkConnection(ctx, conn); err != nil {
		return err
	}
	return inTransaction(ctx, conn, func(ctx context.Context, tx *sql.Tx) error {
		if err := action(ctx, tx); err != nil {
			return err
		}
		var owner sql.NullInt64
		if err := tx.QueryRowContext(ctx, `SELECT IS_USED_LOCK(?)`, instanceLockPrefix+s.instanceID).Scan(&owner); err != nil {
			return err
		}
		if !owner.Valid || owner.Int64 != s.leaseConnectionID {
			signalBackground(s.leaseWake)
			return errStoreUnavailable
		}
		return nil
	})
}

// Selection is not an acknowledgement of forwarding. Only terminal success
// confirmed by this writer is eligible for counting or quote observations.
func (s *store) observeCodexSelection(record responses.RequestRecord) {
	target := detectionTarget{StationID: record.StationID, GroupID: record.GroupID, Model: record.Model}
	if target.StationID <= 0 || target.GroupID <= 0 || !isGPTModel(target.Model) {
		return
	}
	s.observeCodexFingerprint(record, target, true)
	if record.CodexCLI {
		if err := s.pelicanChannelSelected(target); err != nil {
			record.WarnStorageFailure("codex.pelican_submit_failed", "pelican_channel_selected", err)
		}
	}
}

func (s *store) observeCodexSuccess(record responses.RequestRecord) {
	target := detectionTarget{StationID: record.StationID, GroupID: record.GroupID, Model: record.Model}
	if record.CodexCLI {
		s.observeReviewActivity(target, record.FinishedAt)
		var due bool
		err := s.transaction(func(ctx context.Context, tx *sql.Tx) error {
			var err error
			due, err = countAutoPelicanRequest(ctx, tx, target)
			return err
		})
		if err != nil {
			record.WarnStorageFailure("codex.pelican_submit_failed", "pelican_request_succeeded", err)
		} else if due {
			s.wakeScheduler()
		}
	}
	s.observeCodexFingerprint(record, target, false)
	if record.QuoteEvidence != nil {
		s.observeQuote(record)
	}
}

func (s *store) observeCodexFingerprint(record responses.RequestRecord, target detectionTarget, selected bool) {
	if target.StationID <= 0 || target.GroupID <= 0 || !isGPTModel(target.Model) || !s.fingerprintCatalog().supports(target.Model) {
		return
	}
	var snapshotMS int64
	if err := s.withConnection(func(ctx context.Context, conn *sql.Conn) error {
		return conn.QueryRowContext(ctx, "SELECT CAST(UNIX_TIMESTAMP(CURRENT_TIMESTAMP(3))*1000 AS SIGNED)").Scan(&snapshotMS)
	}); err != nil {
		record.WarnStorageFailure("codex.fingerprint_submit_failed", "fingerprint_snapshot_time", err)
		return
	}
	var due bool
	err := s.fingerprintTransaction(100*time.Millisecond, func(ctx context.Context, tx *sql.Tx) error {
		var err error
		due, err = s.observeFingerprintRequest(ctx, tx, target, record.ID, snapshotMS, record.CodexCLI, selected, !selected)
		return err
	})
	if err != nil {
		phase := "fingerprint_request_succeeded"
		if selected {
			phase = "fingerprint_channel_selected"
		}
		record.WarnStorageFailure("codex.fingerprint_submit_failed", phase, err)
	} else if due {
		s.wakeScheduler()
	}
}

func optionalCostString(value *string) any {
	if value == nil {
		return nil
	}
	return *value
}

func nullableCostString(value string) any {
	if value == "" {
		return nil
	}
	return value
}

type codexRequestListResult struct {
	Requests []codexRelayRequestView `json:"requests"`
	Total    int64                   `json:"total"`
	Page     int                     `json:"page"`
	PageSize int                     `json:"page_size"`
}

func (s *store) listCodexRequestsPage(parent context.Context, page, pageSize, offset int, status string, current bool) (codexRequestListResult, error) {
	parent = dbtraffic.History.Context(parent)
	result := codexRequestListResult{Requests: []codexRelayRequestView{}, Page: page, PageSize: pageSize}
	err := s.withCodexChannelRead(parent, func(ctx context.Context, tx *sql.Tx) error {
		where := " WHERE " + codexTerminalSQL
		var args []any
		if status == "running" {
			where = " WHERE r.status IN ('active','running') AND r.finished_at IS NULL"
		} else if status == "error" {
			where += " AND r.status = 'error'"
		}
		if current {
			where += " AND " + codexNodeScopeSQL
			args = append(args, s.nodeID)
		}
		if err := tx.QueryRowContext(ctx, "SELECT COUNT(*) FROM codex_relay_requests r"+where, args...).Scan(&result.Total); err != nil {
			return err
		}
		query := where + codexRequestOrder + " LIMIT ? OFFSET ?"
		items, err := queryCodexRequests(ctx, tx, query, append(args, pageSize, offset)...)
		result.Requests = items
		return err
	})
	return result, err
}

func (s *store) listCodexRequests() ([]codexRelayRequestView, error) {
	var items []codexRelayRequestView
	err := s.withConnection(func(ctx context.Context, conn *sql.Conn) error {
		var err error
		items, err = queryCodexRequests(ctx, conn, codexRequestOrder)
		return err
	})
	return items, err
}

const (
	codexTerminalSQL        = "r.status IN ('success','error','disconnected')" // Includes recovered interruptions, even without finished_at.
	codexInterruptionJoin   = " LEFT JOIN codex_relay_interruptions interruption ON interruption.request_id=r.id"
	codexRequestStatus      = "CASE WHEN r.status='active' THEN 'running' WHEN r.status='disconnected' AND IF(r.node_id IS NULL,interruption.request_id IS NOT NULL,r.interrupted) THEN 'interrupted' ELSE r.status END"
	codexRequestDetailsJoin = " LEFT JOIN codex_relay_request_details d ON d.request_id = r.id"
	codexRequestJoins       = ` FROM codex_relay_requests r
		LEFT JOIN codex_relay_request_stations s ON s.request_id = r.id` + codexRequestDetailsJoin +
		` LEFT JOIN codex_relay_request_routes route_snapshot ON route_snapshot.request_id = r.id` +
		` LEFT JOIN codex_relay_request_attempts attempt ON attempt.request_id = r.id` +
		` LEFT JOIN codex_relay_request_costs fees ON fees.request_id = r.id`
	codexRequestStationID   = "IF(r.node_id IS NULL,COALESCE(s.station_id, d.station_id),r.station_id)"
	codexRequestStationName = "IF(r.node_id IS NULL,IF(s.request_id IS NULL, d.station_name, s.station_name),r.station_name)"
	codexRequestGroupID     = "COALESCE(r.group_id, 0)"
	codexRequestOrder       = " ORDER BY r.started_at DESC, r.id DESC"
	codexRequestDuration    = `CASE WHEN r.finished_at >= r.started_at
		THEN TIMESTAMPDIFF(MICROSECOND, r.started_at, r.finished_at) END`
	codexRequestFirstByte = `CASE WHEN IF(r.node_id IS NULL,d.first_byte_at,r.first_byte_at) >= r.started_at
		THEN TIMESTAMPDIFF(MICROSECOND, r.started_at, IF(r.node_id IS NULL,d.first_byte_at,r.first_byte_at)) END`
)

type codexRequestQueryer interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}

func queryCodexRequests(ctx context.Context, db codexRequestQueryer, suffix string, args ...any) ([]codexRelayRequestView, error) {
	rows, err := db.QueryContext(ctx, `SELECT r.id, IF(r.node_id IS NULL,d.protocol,r.protocol), IF(r.node_id IS NULL,d.node,r.node), r.model,
			IF(r.node_id IS NULL,reasoning.reasoning_effort,r.reasoning_effort), IF(r.node_id IS NULL,reasoning.request_id IS NOT NULL,r.reasoning_captured),
			`+codexRequestStationID+`, `+codexRequestStationName+`, `+codexRequestGroupID+`, r.group_name,
			IF(r.node_id IS NULL,route_snapshot.position,r.route_position), IF(r.node_id IS NULL,route_snapshot.auto_switched,r.auto_switched), IF(r.node_id IS NULL,route_snapshot.route_reason,r.route_reason),
			IF(r.node_id IS NULL,e.mode,r.egress_mode), IF(r.node_id IS NULL,e.proxy_node_id,r.proxy_node_id), IF(r.node_id IS NULL,e.proxy_name,r.proxy_name),
			DATE_FORMAT(r.started_at, '%Y-%m-%dT%H:%i:%s.%fZ'),
			DATE_FORMAT(IF(r.node_id IS NULL,d.first_byte_at,r.first_byte_at), '%Y-%m-%dT%H:%i:%s.%fZ'),
			DATE_FORMAT(r.finished_at, '%Y-%m-%dT%H:%i:%s.%fZ'),
			(`+codexRequestFirstByte+`) / 1000e0,
			(`+codexRequestDuration+`) / 1000e0,
			0, NULL,
			IF(r.node_id IS NULL,d.input_tokens,r.input_tokens), IF(r.node_id IS NULL,d.output_tokens,r.output_tokens), IF(r.node_id IS NULL,d.total_tokens,r.total_tokens), IF(r.node_id IS NULL,d.cached_tokens,r.cached_tokens),
			`+codexCacheInputStatus+`,
			`+codexCacheCachedStatus+`,
			IF(r.node_id IS NULL,d.cost_amount,r.cost_amount), IF(r.node_id IS NULL,d.cost_unit,r.cost_unit),
			IF(r.node_id IS NULL,ce.basis,r.basis),DATE_FORMAT(IF(r.node_id IS NULL,ce.calculated_at,r.calculated_at),'%Y-%m-%dT%H:%i:%s.%fZ'),IF(r.node_id IS NULL,fees.standard_amount,r.standard_amount), IF(r.node_id IS NULL,fees.estimate_amount,r.estimate_amount), IF(r.node_id IS NULL,fees.currency,r.currency), IF(r.node_id IS NULL,fees.estimate_reason,r.estimate_reason),
			price_fill.version, price_fill.kind, DATE_FORMAT(price_fill.at, '%Y-%m-%dT%H:%i:%s.%fZ'),
			price_fill.observed_at, price_fill.input_price, price_fill.output_price,
			`+codexRequestStatus+`, COALESCE(r.error, ''), IF(r.node_id IS NULL,upstreams.upstream_id,r.upstream_id), IF(r.node_id IS NULL,upstreams.id_source,r.id_source), IF(r.node_id IS NULL,upstreams.id_status,r.id_status), IF(r.node_id IS NULL,upstreams.forwarding,r.forwarding), IF(r.node_id IS NULL,upstreams.http_status,r.http_status),
			IF(r.node_id IS NULL,attempt.retry_group,r.retry_group), COALESCE(IF(r.node_id IS NULL,attempt.retry_attempt,r.retry_attempt), 0), COALESCE(IF(r.node_id IS NULL,attempt.tool_call_count,r.tool_call_count), 0), COALESCE(IF(r.node_id IS NULL,attempt.tool_result_count,r.tool_result_count), 0), COALESCE(IF(r.node_id IS NULL,attempt.continuity_status,r.continuity_status), ''), COALESCE(IF(r.node_id IS NULL,attempt.failure_kind,r.failure_kind), ''),`+requestEndpointFields+codexRequestJoins+codexInterruptionJoin+requestEndpointJoins+`
		LEFT JOIN codex_relay_request_egress e ON e.request_id = r.id
		LEFT JOIN codex_cache_estimates ce ON ce.request_id=r.id
 LEFT JOIN official_price_backfills price_fill ON price_fill.request_id = r.id
		`+codexCacheUsageJoin+`
		LEFT JOIN codex_relay_request_reasoning reasoning ON reasoning.request_id = r.id
			LEFT JOIN codex_relay_request_upstreams upstreams ON upstreams.request_id = r.id`+suffix, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	items := make([]codexRelayRequestView, 0)
	for rows.Next() {
		var item codexRelayRequestView
		var egressMode, proxyNodeID, proxyName sql.NullString
		var upstreamID, upstreamSource, upstreamIDStatus, upstreamForwarding sql.NullString
		var upstreamHTTPStatus sql.NullInt16
		var rawBasis, calculatedAt sql.NullString
		var standardAmount, estimateAmount, costCurrency, estimateReason sql.NullString
		var fillVersion, fillKind, fillAt, fillObserved, fillInput, fillOutput sql.NullString
		var routePosition sql.NullInt64
		var routeSwitched sql.NullBool
		var routeReason sql.NullString
		if err := item.scanRequest(rows, &item.ID, &item.Protocol, &item.Node, &item.Model,
			&item.ReasoningEffort, &item.ReasoningEffortRecorded,
			&item.StationID, &item.StationName, &item.GroupID, &item.GroupName,
			&routePosition, &routeSwitched, &routeReason,
			&egressMode, &proxyNodeID, &proxyName,
			&item.StartedAt, &item.FirstByteAt, &item.FinishedAt, &item.FirstByteMS, &item.DurationMS,
			&item.ReceivedBytes, &item.LastOutputAt,
			&item.InputTokens, &item.OutputTokens, &item.TotalTokens, &item.CachedTokens,
			&item.InputTokensStatus, &item.CachedTokensStatus,
			&item.CostAmount, &item.CostUnit, &rawBasis, &calculatedAt, &standardAmount, &estimateAmount, &costCurrency, &estimateReason,
			&fillVersion, &fillKind, &fillAt, &fillObserved, &fillInput, &fillOutput,
			&item.Status, &item.Error,
			&upstreamID, &upstreamSource, &upstreamIDStatus, &upstreamForwarding, &upstreamHTTPStatus,
			&item.RetryGroup, &item.RetryAttempt, &item.ToolCallCount, &item.ToolResultCount, &item.ContinuityStatus, &item.FailureKind); err != nil {
			return nil, err
		}
		if egressMode.Valid {
			item.EgressMode = egressMode.String
		}
		if routePosition.Valid {
			value := int(routePosition.Int64)
			item.RoutePosition = &value
		}
		if routeSwitched.Valid {
			value := routeSwitched.Bool
			item.RouteSwitched = &value
		}
		if routeReason.Valid {
			item.RouteReason = &routeReason.String
		}
		item.ProxyNodeID = nullableStringPointer(proxyNodeID)
		item.ProxyName = nullableStringPointer(proxyName)
		if fillVersion.Valid {
			item.PriceBackfill = &priceBackfillView{Version: fillVersion.String, Kind: fillKind.String, At: fillAt.String, ObservedAt: fillObserved.String, Input: fillInput.String, Output: fillOutput.String}
		}
		if upstreamForwarding.Valid {
			item.UpstreamRequest = &responses.UpstreamRequest{ID: upstreamID.String, Source: upstreamSource.String,
				IDStatus: upstreamIDStatus.String, Forwarding: upstreamForwarding.String, HTTPStatus: int(upstreamHTTPStatus.Int16)}
		}
		if standardAmount.Valid || estimateAmount.Valid || costCurrency.Valid || estimateReason.Valid {
			currency := nullableStringPointer(costCurrency)
			standardReason := nullableStringPointer(estimateReason)
			if standardAmount.Valid || estimateReason.String == "group_quote_missing" {
				standardReason = nil
			}
			item.StandardCost = &codexRequestMoney{Amount: nullableStringPointer(standardAmount), Currency: currency, Reason: standardReason}
			item.Estimate = &codexRequestMoney{Amount: nullableStringPointer(estimateAmount), Currency: currency,
				Reason: nullableStringPointer(estimateReason)}
		}
		// Keep the legacy wire shape without implying a settlement or pending work.
		item.Billing.Status = "disabled"
		item.ExcludedReason = billingReason("billing_disabled")
		if rawBasis.Valid && item.Estimate != nil {
			var basis estimateBasis
			if err := json.Unmarshal([]byte(rawBasis.String), &basis); err != nil {
				return nil, err
			}
			basis.CalculatedAt = calculatedAt.String
			if basis.Amount != nil {
				item.Estimate.Amount = basis.Amount
			}
			item.EstimateBasis = &basis
		}
		if item.OutputTokens != nil && item.DurationMS != nil && *item.DurationMS > 0 {
			speed := float64(*item.OutputTokens) * 1000 / *item.DurationMS
			item.OutputTPS = &speed
		}
		items = append(items, item)
	}
	return items, rows.Err()
}

func nullableStringPointer(value sql.NullString) *string {
	if !value.Valid {
		return nil
	}
	result := value.String
	return &result
}
