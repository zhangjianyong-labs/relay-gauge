package relaygauge

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
)

type fingerprintWorkspace interface {
	fingerprintTargets() ([]fingerprintGroup, error)
	workbenchRead(*http.Request, workbenchQuery) (any, error)
	startFingerprintBatch(fingerprintBatchInput) (fingerprintBatch, error)
	cancelFingerprintBatch(fingerprintCancelBatch) error
}

func (h *benchmarkHandler) getFingerprintWorkspace(w http.ResponseWriter, r *http.Request) {
	store, ok := h.store.(fingerprintWorkspace)
	if !ok {
		writeError(w, http.StatusServiceUnavailable, "模型指纹检测暂不可用。")
		return
	}
	if r.URL.EscapedPath() == "/api/model-fingerprint/targets" {
		targets, err := store.fingerprintTargets()
		writeStoreResult(w, http.StatusOK, targets, err)
		return
	}
	values := r.URL.Query()
	q := fingerprintHistoryQuery{Known: values.Get("known"), Summary: values.Get("view") == "summary",
		Source: values.Get("source"), Model: values.Get("model"), BatchID: values.Get("batch_id")}
	for name, id := range map[string]*int64{"group_id": &q.GroupID, "before_id": &q.BeforeID, "run_id": &q.RunID} {
		if !values.Has(name) {
			continue
		}
		n, err := strconv.ParseInt(values.Get(name), 10, 64)
		if err != nil || n <= 0 {
			writeError(w, http.StatusBadRequest, "指纹历史筛选编号无效。")
			return
		}
		*id = n
	}
	view := values.Get("view")
	if !q.validView(view) {
		writeError(w, http.StatusBadRequest, "指纹历史视图无效。")
		return
	}
	page, err := store.workbenchRead(r, func(ctx context.Context, tx *sql.Tx) (any, error) {
		if view == "latest" {
			return latestFingerprintStatuses(ctx, tx, q.Model)
		}
		return readFingerprintHistory(ctx, tx, q)
	})
	writeStoreResult(w, http.StatusOK, page, err)
}

func (q fingerprintHistoryQuery) validView(view string) bool {
	switch q.Source {
	case "", "work", "manual", "batch", fpFirst, fpCount, fpExpired, fpReview, fpRecovery:
	default:
		return false
	}
	filtered := q.GroupID != 0 || q.BeforeID != 0 || q.BatchID != "" || q.Source != ""
	switch view {
	case "":
		return q.Known == "" && (q.RunID == 0 || !filtered && q.Model == "")
	case "latest":
		return q.RunID == 0 && q.Known == "" && !filtered && validateGPTModel(q.Model) == nil
	case "summary":
		if q.RunID != 0 || len(q.Known) > 300*fingerprintVersionWidth || len(q.Known)%fingerprintVersionWidth != 0 {
			return false
		}
		_, err := base64.RawURLEncoding.DecodeString(q.Known)
		return err == nil
	default:
		return false
	}
}

func decodeFingerprintInput(data map[string]json.RawMessage, dst any) error {
	body, err := json.Marshal(data)
	if err != nil {
		return err
	}
	decoder := json.NewDecoder(bytes.NewReader(body))
	decoder.DisallowUnknownFields()
	return decoder.Decode(dst)
}

func (h *benchmarkHandler) postFingerprintBatch(w http.ResponseWriter, path string, data map[string]json.RawMessage) {
	store, ok := h.store.(fingerprintWorkspace)
	if !ok {
		writeError(w, http.StatusServiceUnavailable, "模型指纹检测暂不可用。")
		return
	}
	if path == "/api/model-fingerprint/batches/cancel" {
		var in fingerprintCancelBatch
		if decodeFingerprintInput(data, &in) != nil || len(data) != 1 && len(data) != 3 || len(data) == 3 && (in.GroupID <= 0 || in.Model == "") {
			writeError(w, http.StatusBadRequest, "批次或取消目标无效。")
			return
		}
		err := store.cancelFingerprintBatch(in)
		if errors.Is(err, sql.ErrNoRows) {
			writeError(w, http.StatusNotFound, "未找到对应检测批次或目标。")
			return
		}
		writeStoreResult(w, http.StatusOK, map[string]bool{"cancelled": true}, err)
		return
	}
	var in fingerprintBatchInput
	if decodeFingerprintInput(data, &in) != nil {
		writeError(w, http.StatusBadRequest, "指纹检测参数无效。")
		return
	}
	batch, err := store.startFingerprintBatch(in)
	writeStoreResult(w, http.StatusAccepted, batch, err)
}
