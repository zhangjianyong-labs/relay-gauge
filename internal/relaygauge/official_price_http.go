package relaygauge

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"sort"
	"strings"
	"time"
)

func (h *benchmarkHandler) priceAction(w http.ResponseWriter, path string, data map[string]json.RawMessage) {
	if h.workspace == nil {
		writeError(w, 503, "价目表不可用")
		return
	}
	action := strings.TrimPrefix(path, "/api/official-prices/")
	if action == "backfill" {
		if len(data) != 0 {
			writeError(w, 400, "补算无需参数")
			return
		}
		if _, err := h.workspace.currentConfig(); err != nil {
			writeStoreResult(w, 200, nil, err)
			return
		}
		h.workspace.requestPriceBackfill()
		writeStoreResult(w, 200, map[string]bool{"ok": true}, nil)
		return
	}
	if action == "schedule" {
		var enabled *bool
		var at string
		if len(data) != 2 || json.Unmarshal(data["enabled"], &enabled) != nil || enabled == nil || json.Unmarshal(data["time"], &at) != nil {
			writeError(w, 400, "请指定是否自动核查及北京时间")
			return
		}
		err := h.workspace.savePriceSchedule(priceSchedule{Enabled: *enabled, Time: at})
		writeStoreResult(w, 200, map[string]bool{"ok": true}, err)
		return
	}
	if action == "sync" || action == "proxy" {
		var binding *string
		sync := action == "sync"
		if action == "proxy" {
			if len(data) != 2 || json.Unmarshal(data["proxy_node_id"], &binding) != nil || binding == nil || string(data["sync"]) == "null" || json.Unmarshal(data["sync"], &sync) != nil {
				writeError(w, 400, "请指定代理节点和是否立即核查")
				return
			}
		}
		err := h.workspace.configurePrices(binding, sync)
		writeStoreResult(w, 200, map[string]bool{"ok": true}, err)
		return
	}
	var model, id string
	if len(data) != 2 || json.Unmarshal(data["model"], &model) != nil || json.Unmarshal(data["candidate_id"], &id) != nil {
		writeError(w, 400, "需要模型和候选价格版本")
		return
	}
	err := h.workspace.changePrice(action, model, id)
	writeStoreResult(w, 200, map[string]bool{"ok": true}, err)
}

func (h *benchmarkHandler) getPrices(w http.ResponseWriter, r *http.Request) {
	if h.workspace == nil {
		writeError(w, 503, "价目表不可用")
		return
	}
	if !strings.HasSuffix(r.URL.Path, "/history") {
		c, err := h.workspace.currentConfig()
		if err != nil {
			writeStoreResult(w, 200, nil, err)
			return
		}
		state := &h.workspace.priceState
		state.mu.Lock()
		next := state.preview(c.effectivePriceSchedule(), time.Now())
		last, counts := state.last, state.counts
		result := map[string]any{"source": priceSource, "proxy": c.priceProxy, "schedule": c.priceSchedule, "running": state.running,
			"last_success": last, "error": state.message, "backfilling": state.filling, "backfill_error": state.fillError}
		state.mu.Unlock()
		if !next.IsZero() {
			result["next_at"] = priceTime(next)
		}
		checked, _ := time.Parse(time.RFC3339Nano, last)
		list := make([]modelPrice, 0, len(c.prices))
		for model, item := range c.prices {
			p := *item
			p.Backfilled, p.Missing = counts[model].backfilled, counts[model].missing
			if saved, _ := time.Parse(time.RFC3339Nano, p.CheckedAt); checked.After(saved) {
				p.CheckedAt = last
			}
			list = append(list, p)
		}
		for model, count := range counts {
			if c.prices[model] == nil {
				list = append(list, modelPrice{Model: model, Status: "missing", Missing: count.missing, Backfilled: count.backfilled})
			}
		}
		sort.Slice(list, func(i, j int) bool { return list[i].Model < list[j].Model })
		result["prices"] = list
		writeStoreResult(w, 200, result, nil)
		return
	}
	var result map[string]any
	err := h.workspace.withCodexChannelRead(r.Context(), func(ctx context.Context, tx *sql.Tx) error {
		result = map[string]any{"source": priceSource}
		model := r.URL.Query().Get("model")
		rows, err := tx.QueryContext(ctx, `SELECT h.data,(SELECT COUNT(*) FROM official_price_backfills b WHERE b.model=h.model AND b.version=JSON_UNQUOTE(JSON_EXTRACT(h.data,'$.version'))) FROM official_model_price_history h WHERE h.model=? ORDER BY h.id DESC`, model)
		if err != nil {
			return err
		}
		defer rows.Close()
		changes := []priceChange{}
		for rows.Next() {
			var c priceChange
			var data []byte
			var count int
			if err = rows.Scan(&data, &count); err != nil {
				return err
			}
			if err = json.Unmarshal(data, &c); err != nil {
				return err
			}
			if c.Event != "pending" {
				c.Backfilled = count
			}
			changes = append(changes, c)
		}
		result["history"] = changes
		return rows.Err()
	})
	writeStoreResult(w, 200, result, err)
}
