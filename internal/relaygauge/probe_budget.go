package relaygauge

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http"

	"relaygauge/internal/routeprobe"
)

type budgetInput struct {
	Station int64             `json:"station_id"`
	Version int64             `json:"config_version"`
	Budget  routeprobe.Budget `json:"budget"`
	Save    bool              `json:"save"`
}

func (h *benchmarkHandler) probeBudget(w http.ResponseWriter, data map[string]json.RawMessage) {
	if h.workspace == nil {
		writeError(w, 503, "站点出站暂不可用。")
		return
	}
	var in budgetInput
	body, err := json.Marshal(data)
	if err != nil || len(data) != 4 || json.Unmarshal(body, &in) != nil || in.Station <= 0 || in.Budget.Preset == "" {
		writeError(w, 400, "探测预算配置无效。")
		return
	}
	b, ok := in.Budget.Resolve()
	if !ok {
		writeError(w, 400, "请核对周期、初筛和正式名额及目录请求上限。")
		return
	}
	s := h.workspace
	var estimate routeprobe.Estimate
	write := s.transaction
	if in.Save {
		write = func(action func(context.Context, *sql.Tx) error) error {
			return s.configTransaction(context.Background(), configEgress, action)
		}
	}
	err = write(func(ctx context.Context, tx *sql.Tx) error {
		e, err := s.readEgress(ctx, tx, in.Station, in.Save)
		if err != nil {
			return err
		}
		if e.Version != in.Version {
			return endpointChanged
		}
		inputs, err := s.probeInputs(ctx, tx, in.Station, false)
		if err != nil {
			return err
		}
		if !inputs.joint || inputs.frozen {
			return validationError("多端点探测尚未激活或已冻结。")
		}
		count := len(inputs.nodes) * len(inputs.endpoints)
		for key, r := range e.Routes {
			node, id := routeprobe.SplitRouteKey(key)
			_, ok := inputs.nodes[node]
			if r.Until != 0 && ok && inputs.endpoints[id].ID != 0 {
				count--
			}
		}
		n := inputs.required()
		estimate = b.Preview(count, n, len(inputs.targets)-n)
		if !in.Save || e.Budget == b {
			return nil
		}
		e.Budget = b
		e.Version++
		if e.Mode == "auto" && !e.Probe.AwaitingMigrationProbe() {
			e.Next = 0
			e.Early = false
		}
		return s.writeEgress(ctx, tx, e)
	})
	if err == nil && in.Save {
		s.probes.invalidate(false)
	}
	writeStoreResult(w, 200, estimate, err)
}
