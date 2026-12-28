package relaygauge

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"relaygauge/internal/relaytransport"
)

type endpointAction struct {
	Name      string   `json:"name"`
	BaseURL   string   `json:"base_url"`
	Review    string   `json:"review"`
	Addresses []string `json:"addresses"`
	StationID int64    `json:"station_id"`
	Action    string   `json:"action"`
	ID        int64    `json:"id"`
	Version   int64    `json:"version"`
}

type endpointSettings struct {
	Active    bool              `json:"active"`
	Endpoints []stationEndpoint `json:"endpoints"`
	Current   int64             `json:"current"`
	Backups   int               `json:"backups"`
	Blocked   bool              `json:"blocked"`
}

func decodeEndpointInput(data map[string]json.RawMessage, dst any) error {
	body, err := json.Marshal(data)
	if err != nil {
		return err
	}
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.DisallowUnknownFields()
	return dec.Decode(dst)
}

func (h *benchmarkHandler) stationEndpointAction(w http.ResponseWriter, r *http.Request, data map[string]json.RawMessage) {
	if h.workspace == nil {
		writeError(w, 503, "端点管理不可用。")
		return
	}
	var in endpointAction
	if decodeEndpointInput(data, &in) != nil || in.StationID <= 0 {
		writeError(w, 400, "端点参数无效。")
		return
	}
	ctx := r.Context()
	switch in.Action {
	case "authorize", "retry":
		message, err := h.workspace.verifyEndpoint(ctx, in)
		writeStoreResult(w, 200, map[string]string{"message": message}, err)
	case "preview":
		rows, err := h.workspace.previewEndpoints(ctx, in)
		writeStoreResult(w, 200, map[string]any{"preview": rows}, err)
	case "list":
		view, err := h.workspace.endpointSettings(ctx, in.StationID)
		writeStoreResult(w, 200, view, err)
	default:
		err := h.workspace.modifyEndpoint(ctx, in)
		writeStoreResult(w, 200, struct{}{}, err)
	}
}

func (s *store) endpointSettings(ctx context.Context, id int64) (endpointSettings, error) {
	c, err := s.currentConfig()
	if err != nil || c.phase != "active" && c.phase != "frozen" {
		return endpointSettings{}, err
	}
	view := endpointSettings{Active: true, Endpoints: append([]stationEndpoint{}, c.endpoints[id]...)}
	conn := c.connections[id]
	for i := range view.Endpoints {
		e := &view.Endpoints[i]
		e.Version = e.editVersion()
		if e.ConnectionID != conn.ID || e.AccountID != conn.AccountID {
			e.Authorized, e.Verified, e.Status = false, false, "conflict"
		}
	}
	// Liveness and backup counts belong to the route selector. A selected
	// target outside this generation cannot be shown as a usable endpoint.
	s.probes.mu.Lock()
	defer s.probes.mu.Unlock()
	site := s.probes.sites[id]
	if site == nil || s.config.current.Load() != c {
		return endpointSettings{}, endpointChanged
	}
	route, err := c.routeSnapshot(site.siteEgress)
	if err != nil && !errors.Is(err, relaytransport.ErrNoRoute) {
		return endpointSettings{}, err
	}
	view.Current, view.Blocked = route.endpointID, err != nil
	index := slices.IndexFunc(view.Endpoints, func(e stationEndpoint) bool { return e.ID == view.Current })
	if index < 0 {
		view.Current, view.Blocked = 0, true
	} else if e := view.Endpoints[index]; !e.Authorized || !e.Enabled || !e.Verified {
		view.Blocked = true
	}
	view.Backups = countRanked(site.siteEgress, site.inputs.targets, time.Now(), site.EndpointID)
	return view, nil
}

func (s *store) modifyEndpoint(ctx context.Context, in endpointAction) error {
	err := s.workbenchWrite(ctx, configChanged, func(ctx context.Context, tx *sql.Tx) error {
		list, err := s.stationEndpoints(ctx, tx, in.StationID, true)
		if err != nil {
			return err
		}
		i := slices.IndexFunc(list, func(e stationEndpoint) bool { return e.ID == in.ID && e.editVersion() == in.Version })
		if i < 0 {
			return endpointChanged
		}
		e := list[i]
		switch in.Action {
		case "rename":
			e.Name = strings.TrimSpace(in.Name)
			if utf8.RuneCountInString(e.Name) > 80 || strings.ContainsAny(e.Name, "\r\n\x00") {
				return validationError("端点名称限 80 个字符，不能换行。")
			}
			if e.canFreezeTarget() {
				// The row is locked and the edit tag was checked above. Do not
				// advance the version frozen by probes and multi-round tasks.
				if err := checkEndpointWritePhase(ctx, tx); err != nil {
					return err
				}
				_, err := tx.ExecContext(ctx, `UPDATE station_endpoints SET name=? WHERE station_id=? AND id=? AND version=?`, e.Name, e.StationID, e.ID, e.Version)
				return err
			}
			return s.saveStationEndpoint(ctx, tx, &e)
		case "default":
			if !e.Enabled || e.LegacyGeneration {
				return validationError("请先启用目标端点。")
			}
			for _, old := range list {
				if old.Default && old.ID != e.ID {
					old.Default = false
					if err := s.saveStationEndpoint(ctx, tx, &old); err != nil {
						return err
					}
				}
			}
			e.Default = true
			return s.saveStationEndpoint(ctx, tx, &e)
		case "enable":
			if !e.Authorized || !e.Verified || e.LegacyGeneration {
				return validationError("请先授权并通过目录验证。")
			}
			e.Enabled = true
		case "delete", "disable":
			if e.Default || e.Enabled && !slices.ContainsFunc(list, func(other stationEndpoint) bool { return other.ID != e.ID && other.Enabled }) {
				return validationError("请先启用另一端点并设为默认，至少保留一个启用端点。")
			}
			if in.Action == "delete" {
				e.Status = "deleted"
			} else if !e.Enabled {
				return endpointChanged
			}
			e.Enabled = false
		case "revoke":
			e.Authorized, e.Verified, e.ProbeAllowed, e.LegacyGeneration = false, false, false, false
			e.Status = "revoked"
			if j := slices.Index(e.Sources, "manual"); j >= 0 {
				e.Sources[j] = "manual-input"
			}
		default:
			return validationError("端点操作无效。")
		}
		if err := s.saveStationEndpoint(ctx, tx, &e); err != nil {
			return err
		}
		return nil
	})
	if err == nil && in.Action != "rename" {
		if in.Action != "default" {
			if in.Action != "enable" {
				s.cancelEndpointTasks(in.ID)
			}
			s.probes.invalidate(false)
		}
		s.wakeScheduler()
	}
	return err
}
