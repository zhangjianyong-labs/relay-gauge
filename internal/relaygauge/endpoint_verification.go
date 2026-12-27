package relaygauge

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"slices"
	"strings"
	"time"

	"relaygauge/internal/routeprobe"
)

// Reserve one reviewed address before opening a connection. The reservation
// is revocable and not routable, even if the process exits mid-verification.
func (s *store) reserveEndpoint(ctx context.Context, in endpointAction) (stationEndpoint, error) {
	var e stationEndpoint
	if in.Action == "authorize" {
		base, err := normalizeEndpointBase(in.BaseURL)
		if err != nil || base != in.BaseURL || in.Review == "" || s.checkEndpointTarget(ctx, base) != nil {
			return e, validationError("请重新预览并确认有效的公开 HTTPS 地址。")
		}
	}
	err := s.workbenchWrite(ctx, configChanged, func(ctx context.Context, tx *sql.Tx) error {
		scope, err := s.endpointScope(ctx, tx, in.StationID, true)
		if err != nil {
			return err
		}
		if in.Action == "retry" {
			e = scope.find(in.ID, "")
			if e.ID == 0 || e.editVersion() != in.Version || !e.Authorized || e.Verified || !strings.HasPrefix(e.Status, "failed_") || e.ConnectionID != scope.connection || e.AccountID != scope.account {
				return endpointChanged
			}
		} else {
			review, err := scope.review(ctx, tx, in, in.BaseURL)
			if err != nil {
				return err
			}
			if review.Problem != "" || review.Review != in.Review {
				return endpointChanged
			}
			e = scope.find(0, in.BaseURL)
			e.Sources = review.Sources
			if e.Authorized && e.Verified && e.ConnectionID == scope.connection && e.AccountID == scope.account {
				return s.saveStationEndpoint(ctx, tx, &e)
			}
			e.StationID, e.BaseURL, e.ConnectionID, e.AccountID = in.StationID, in.BaseURL, scope.connection, scope.account
			e.Authorized, e.Verified, e.ProbeAllowed = true, false, false
		}
		switch {
		case in.ID != 0 && e.ID == 0:
			e.Name, e.Status = scope.find(in.ID, "").Name, "replacing"
		case !e.Enabled && (e.Status == "revoked" || e.Status == "removed" || e.Status == "ready" || strings.HasSuffix(e.Status, "_disabled")):
			// A new candidate starts disabled until verified. Distinguish it
			// from an explicit opt-out, including across failed retries.
			e.Status = "failed_pending_disabled"
		default:
			e.Status = "failed_pending"
		}
		return s.saveStationEndpoint(ctx, tx, &e)
	})
	return e, err
}

type endpointCredential struct {
	group int64
	key   string
	exit  string
}

// The preflight and writeback both bind the credential to the reviewed
// station account. A rotated credential cannot validate the new version.
func (s *store) verificationInput(ctx context.Context, tx *sql.Tx, e stationEndpoint, in endpointAction, lock bool) (endpointCredential, error) {
	var input endpointCredential
	scope, err := s.endpointScope(ctx, tx, e.StationID, lock)
	if err != nil {
		return input, err
	}
	current := scope.find(e.ID, "")
	if current.Version != e.Version || current.Name != e.Name || !current.Authorized || current.BaseURL != e.BaseURL || scope.connection != e.ConnectionID || scope.account != e.AccountID {
		return input, endpointChanged
	}
	if in.ID != 0 && in.ID != e.ID && scope.find(in.ID, "").editVersion() != in.Version {
		return input, endpointChanged
	}
	var sealed []byte
	err = tx.QueryRowContext(ctx, `SELECT g.id,k.ciphertext FROM station_groups g JOIN station_group_secrets k ON k.group_id=g.id
 LEFT JOIN relay_group_bindings b ON b.group_id=g.id
 WHERE g.station_id=? AND g.active=1 AND COALESCE(b.unavailable,0)=0 AND COALESCE(b.connection_id,0)=?
 ORDER BY g.id LIMIT 1`, e.StationID, e.ConnectionID).Scan(&input.group, &sealed)
	if errors.Is(err, sql.ErrNoRows) {
		return input, nil
	}
	if err != nil {
		return input, err
	}
	input.key, err = s.decryptGroupKey(input.group, sealed)
	if err != nil {
		return input, err
	}
	route, err := s.readEgress(ctx, tx, e.StationID, false)
	input.exit = route.Current
	return input, err
}

var verificationMessages = map[string]string{
	"failed_credentials": "无可用的本站分组凭据，请检查分组后重试。",
	"failed_egress":      "当前出口不可用，请检查出站设置。",
	"failed_catalog":     "模型目录为空、无效或请求失败，请检查地址和凭据。",
	"failed_redirect":    "上游返回重定向，已停止验证。",
	"ready":              "目录验证成功，不代表已取得全站使用资格。",
}

func (s *store) verifyEndpoint(ctx context.Context, in endpointAction) (string, error) {
	e, err := s.reserveEndpoint(ctx, in)
	if err != nil {
		return "", err
	}
	if e.Verified {
		s.wakeScheduler()
		return "已合并同址来源，保留原有设置。", nil
	}
	keepDisabled := e.Status == "failed_pending_disabled"
	replacing := e.Status == "replacing"
	if replacing {
		var releaseOriginal context.CancelFunc
		ctx, releaseOriginal = s.watchEndpoint(ctx, in.ID)
		defer releaseOriginal()
		// Clear an interrupted reservation only if nobody changed it. Never
		// publish the replacement or touch the original on cancellation.
		defer func(reservation stationEndpoint) {
			if err == nil && (e.Status == "deleted" || e.Verified) {
				return
			}
			reservation.Status = "deleted"
			_ = s.workbenchWrite(context.WithoutCancel(ctx), configChanged, func(ctx context.Context, tx *sql.Tx) error {
				return s.saveStationEndpoint(ctx, tx, &reservation)
			})
		}(e)
	}
	ctx, release := s.watchEndpoint(ctx, e.ID)
	defer release()
	if s.checkEndpointTarget(ctx, e.BaseURL) != nil {
		return "", validationError("地址未通过安全检查，请核对后重试。")
	}
	var before endpointCredential
	var transport http.RoundTripper
	err = s.relayStationTransaction(ctx, func(ctx context.Context, tx *sql.Tx) error {
		var err error
		before, err = s.verificationInput(ctx, tx, e, in, false)
		if err != nil {
			return err
		}
		// This is a candidate, not a use of the selected production endpoint.
		// Keep the configured exit, even if the current endpoint is unavailable.
		if before.exit == routeprobe.Direct {
			transport = safeRelayTransport
		} else if before.exit != "" {
			if node, err := s.loadProxyNodeByID(ctx, tx, before.exit); err == nil {
				transport, _ = stationNodeTransportSnapshot(node, true)
			}
		}
		return nil
	})
	if err != nil {
		return "", err
	}
	if ctx.Err() != nil {
		return "", endpointChanged
	}
	switch {
	case before.key == "":
		e.Status = "failed_credentials"
	case transport == nil:
		e.Status = "failed_egress"
	default:
		timeout, cancel := context.WithTimeout(ctx, 8*time.Second)
		models, err := fetchModelsWithTransport(timeout, e.BaseURL, before.key, transport)
		cancel()
		e.Status = "failed_catalog"
		if err != nil && strings.Contains(err.Error(), "重定向") {
			e.Status = "failed_redirect"
		}
		if err == nil && len(models) > 0 {
			e.Status = "ready"
		}
	}
	if ctx.Err() != nil {
		return "", endpointChanged
	}
	message := verificationMessages[e.Status]
	err = s.workbenchWrite(ctx, configChanged, func(ctx context.Context, tx *sql.Tx) error {
		after, err := s.verificationInput(ctx, tx, e, in, true)
		if err != nil {
			return err
		}
		if after != before || ctx.Err() != nil {
			return endpointChanged
		}
		if e.Status == "ready" {
			e.Enabled, e.Verified, e.ProbeAllowed, e.LegacyGeneration = !keepDisabled, true, true, false
			items, err := s.stationEndpoints(ctx, tx, e.StationID, false)
			if err != nil {
				return err
			}
			if replacing {
				for _, old := range items {
					if old.ID == in.ID {
						e.Default, e.Enabled = old.Default, old.Enabled
						old.Status = "deleted"
						if err := s.saveStationEndpoint(ctx, tx, &old); err != nil {
							return err
						}
					}
				}
			}
			e.Default = e.Default || e.Enabled && !slices.ContainsFunc(items, func(other stationEndpoint) bool { return other.Default })
		} else if replacing {
			e.Status = "deleted"
			message += " 原地址未更改，请重新编辑并审核。"
		} else if keepDisabled {
			e.Status += "_disabled"
		}
		if err := s.saveStationEndpoint(ctx, tx, &e); err != nil {
			return err
		}
		if e.Verified {
			if replacing {
				return s.retireEndpointRoutes(ctx, tx, e.StationID, in.ID)
			}
			return invalidateProbeInputs(ctx, tx, e.StationID)
		}
		return nil
	})
	if err == nil && e.Verified {
		if replacing {
			s.cancelEndpointTasks(in.ID)
		}
		s.probes.invalidate(false)
		s.wakeScheduler()
	}
	return message, err
}
