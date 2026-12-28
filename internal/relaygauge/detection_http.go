package relaygauge

import (
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
)

func readDetectionTarget(w http.ResponseWriter, data map[string]json.RawMessage) (detectionTarget, bool) {
	var target detectionTarget
	if len(data) != 3 || json.Unmarshal(data["station_id"], &target.StationID) != nil ||
		json.Unmarshal(data["group_id"], &target.GroupID) != nil ||
		json.Unmarshal(data["model"], &target.Model) != nil || target.StationID <= 0 || target.GroupID <= 0 {
		writeError(w, http.StatusBadRequest, "请选择有效的站点、分组和模型。")
		return target, false
	}
	return target, true
}

func (h *benchmarkHandler) saveDetectionDefaultModel(w http.ResponseWriter, data map[string]json.RawMessage) {
	expected, valid := takeExpected(data)
	if !valid {
		writeError(w, 400, "分组原值无效。")
		return
	}
	target, ok := readDetectionTarget(w, data)
	if !ok {
		return
	}
	if h.workspace == nil {
		writeStoreResult(w, http.StatusOK, nil, errStoreUnavailable)
		return
	}
	_, err := h.workspace.editGroupModel(target, true, expected)
	writeStoreResult(w, http.StatusOK, map[string]string{"default_generation_model": target.Model}, err)
}

func (h *benchmarkHandler) startDetection(w http.ResponseWriter, data map[string]json.RawMessage) {
	target, ok := readDetectionTarget(w, data)
	if !ok {
		return
	}
	if h.workspace == nil {
		writeStoreResult(w, http.StatusAccepted, nil, errStoreUnavailable)
		return
	}
	ids, err := h.workspace.startDetectionRun(target)
	writeStoreResult(w, http.StatusAccepted, map[string][]int64{"ids": ids}, err)
}

func (h *benchmarkHandler) saveJudgment(w http.ResponseWriter, rawID string, data map[string]json.RawMessage) {
	id, err := strconv.ParseInt(rawID, 10, 64)
	if err != nil || id <= 0 {
		writeError(w, http.StatusNotFound, "作品尚未生成或不存在。")
		return
	}
	var expected int64
	if raw, ok := data["judgment_revision"]; ok {
		if string(raw) == "null" || json.Unmarshal(raw, &expected) != nil || expected < 0 {
			writeError(w, http.StatusBadRequest, "判断修订无效。")
			return
		}
		delete(data, "judgment_revision")
	}
	var judgment string
	if len(data) != 1 || json.Unmarshal(data["judgment"], &judgment) != nil || !validJudgment(judgment) {
		writeError(w, http.StatusBadRequest, "请选择过关或不过关。")
		return
	}
	if h.workspace == nil {
		writeStoreResult(w, http.StatusOK, nil, errStoreUnavailable)
		return
	}
	revision, err := h.workspace.saveDetectionJudgmentAt(id, judgment, expected)
	if errors.Is(err, errJudgmentChanged) {
		writeError(w, http.StatusConflict, err.Error())
		return
	}
	if errors.Is(err, sql.ErrNoRows) {
		writeError(w, http.StatusNotFound, "作品尚未生成或不存在。")
		return
	}
	writeStoreResult(w, http.StatusOK, map[string]any{"judgment": judgment, "judgment_revision": revision}, err)
}
