package relaygauge

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/netip"
	"net/url"
	"regexp"
	"slices"
	"strings"
)

const feishuSchema = `CREATE TABLE IF NOT EXISTS feishu_robot (
	id TINYINT PRIMARY KEY,
	credentials BLOB NOT NULL,
	cursor_id BIGINT NOT NULL,
	revision BIGINT NOT NULL DEFAULT 1,
	last_ms BIGINT NOT NULL DEFAULT 0,
	last_result VARCHAR(160) NOT NULL DEFAULT ''
) ENGINE=InnoDB`

var feishuWebhook = regexp.MustCompile(`^https://open\.feishu\.cn/open-apis/bot/v2/hook/[a-zA-Z0-9_-]{1,128}$`)

type feishuRobot struct {
	Webhook string
	Secret  string
	Origin  string
	sealed  []byte
}

const feishuChanged = validationError("飞书机器人配置已变化，请刷新后重新确认。")

// 删除重建会复用 revision；每次保存重新加密，同值重建也不会复用密文版本。
func (robot feishuRobot) version() string {
	if len(robot.sealed) == 0 {
		return ""
	}
	return fmt.Sprintf("%x", credentialVersion(robot.sealed))
}

type feishuStatus struct {
	Version    string `json:"version,omitempty"`
	Configured bool   `json:"configured"`
	Signed     bool   `json:"signed"`
	Origin     string `json:"origin"`
	LastMS     int64  `json:"last_ms"`
	LastResult string `json:"last_result"`
}

func (s *store) feishuConfig(origin string, data map[string]json.RawMessage) (feishuRobot, feishuStatus, error) {
	var robot feishuRobot
	var status feishuStatus
	write := s.transaction
	if data != nil {
		write = func(action func(context.Context, *sql.Tx) error) error {
			return s.configTransaction(context.Background(), configSettings, action)
		}
	}
	err := write(func(ctx context.Context, tx *sql.Tx) error {
		err := tx.QueryRowContext(ctx, `SELECT credentials,last_ms,last_result FROM feishu_robot WHERE id=1 FOR UPDATE`).Scan(&robot.sealed, &status.LastMS, &status.LastResult)
		if err == nil {
			payload, err := s.openRelayValue("feishu", nil, robot.sealed)
			if err != nil {
				return err
			}
			if err := json.Unmarshal(payload, &robot); err != nil {
				return err
			}
		} else if err != sql.ErrNoRows {
			return err
		}
		if data == nil {
			c, err := s.currentConfig()
			if err != nil {
				return err
			}
			if !slices.Equal(robot.sealed, c.feishu.sealed) {
				status = feishuStatus{}
			}
			robot = c.feishu
			return nil
		}
		status = feishuStatus{}
		var version string
		for key, raw := range data {
			var value *string
			if json.Unmarshal(raw, &value) != nil || value == nil {
				return validationError("飞书机器人设置无效。")
			}
			switch key {
			case "webhook":
				robot.Webhook = strings.TrimSpace(*value)
			case "secret":
				robot.Secret = strings.TrimSpace(*value)
			case "version":
				version = *value
			default:
				return validationError("飞书机器人设置无效。")
			}
		}
		if _, ok := data["webhook"]; ok && robot.Webhook == "" {
			if version == "" || version != robot.version() {
				return feishuChanged
			}
			robot = feishuRobot{}
			_, err := tx.ExecContext(ctx, `DELETE FROM feishu_robot WHERE id=1`)
			return err
		}
		if _, ok := data["version"]; ok {
			return validationError("飞书机器人设置无效。")
		}
		if !feishuWebhook.MatchString(robot.Webhook) {
			return validationError("请填写飞书群自定义机器人的 HTTPS Webhook 地址。")
		}
		if len(robot.Secret) > 256 || strings.ContainsAny(robot.Secret, "\r\n\x00") {
			return validationError("飞书签名密钥格式无效。")
		}
		robot.Origin = origin
		payload, err := json.Marshal(robot)
		if err != nil {
			return err
		}
		robot.sealed, err = s.sealRelayValue("feishu", nil, payload)
		if err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO feishu_robot(id,credentials,cursor_id)
			VALUES(1,?,0)
			ON DUPLICATE KEY UPDATE credentials=?,revision=revision+1,last_ms=0,last_result=''`, robot.sealed, robot.sealed)
		return err
	})
	status.Version = robot.version()
	status.Configured = robot.Webhook != ""
	status.Signed = robot.Secret != ""
	status.Origin = robot.Origin
	return robot, status, err
}

func (h *benchmarkHandler) feishuSettings(w http.ResponseWriter, r *http.Request, data map[string]json.RawMessage) {
	if h.workspace == nil {
		writeStoreResult(w, http.StatusOK, nil, errStoreUnavailable)
		return
	}
	if r.URL.Path == "/api/notifications/feishu/test" {
		if len(data) != 0 {
			writeError(w, http.StatusBadRequest, "请先保存飞书机器人，再测试发送。")
			return
		}
		if err := h.sendFeishu(r.Context(), nil, notification{}); err != nil {
			writeStoreResult(w, http.StatusOK, nil, err)
			return
		}
		data = nil
	}
	origin, secure, valid := canonicalOrigin(r.Header.Get("Origin"))
	if data != nil {
		parsed, err := url.Parse(origin)
		if !valid || err != nil || (!secure && !loopbackHost(parsed.Hostname())) {
			writeError(w, http.StatusBadRequest, "请从 HTTPS 工作台或本机回环地址保存机器人设置。")
			return
		}
	}
	_, status, err := h.workspace.feishuConfig(origin, data)
	if err == feishuChanged {
		writeError(w, http.StatusConflict, err.Error())
		return
	}
	writeStoreResult(w, http.StatusOK, status, err)
}

func loopbackHost(host string) bool {
	addr, err := netip.ParseAddr(host)
	return host == "localhost" || err == nil && addr.IsLoopback()
}
