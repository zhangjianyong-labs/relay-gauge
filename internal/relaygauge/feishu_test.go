package relaygauge

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"
)

const (
	robotPath   = "/api/notifications/feishu"
	robotURL    = "https://open.feishu.cn/open-apis/bot/v2/hook/fixture-only"
	robotConfig = `{"webhook":"` + robotURL + `","secret":"fixture-signature"}`
)

type robotResult struct {
	Version    string `json:"version"`
	Configured bool   `json:"configured"`
	Signed     bool   `json:"signed"`
	Origin     string `json:"origin"`
	LastResult string `json:"last_result"`
	LastMS     int64  `json:"last_ms"`
}

func mockRobot(t *testing.T, receive http.HandlerFunc) {
	t.Helper()
	previous := safeRelayTransport
	safeRelayTransport = relayTestTransport(func(req *http.Request) (*http.Response, error) {
		defer req.Body.Close()
		if req.URL.String() != robotURL || req.Method != http.MethodPost || req.Header.Get("Content-Type") != "application/json" {
			t.Error("unexpected outbound request")
		}
		response := httptest.NewRecorder()
		receive(response, req)
		if err := req.Context().Err(); err != nil {
			return nil, err
		}
		return response.Result(), nil
	})
	t.Cleanup(func() { safeRelayTransport = previous })
}

func robotText(t *testing.T, req *http.Request, signed bool) string {
	t.Helper()
	var message struct {
		MsgType string `json:"msg_type"`
		Content struct {
			Text string `json:"text"`
		} `json:"content"`
		Timestamp string `json:"timestamp"`
		Sign      string `json:"sign"`
	}
	decoder := json.NewDecoder(req.Body)
	decoder.DisallowUnknownFields()
	if decoder.Decode(&message) != nil || decoder.Decode(new(any)) != io.EOF || message.MsgType != "text" || message.Content.Text == "" || strings.Contains(message.Content.Text, "fixture-") {
		t.Error("expected only a credential-free text message")
	}
	if signed {
		stamp, err := strconv.ParseInt(message.Timestamp, 10, 64)
		sig, decodeErr := base64.StdEncoding.DecodeString(message.Sign)
		key := []byte(message.Timestamp + "\nfixture-signature")
		if err != nil || decodeErr != nil || time.Since(time.Unix(stamp, 0)).Abs() > time.Minute || !hmac.Equal(sig, hmac.New(sha256.New, key).Sum(nil)) {
			t.Error("invalid robot signature or timestamp")
		}
	} else if message.Timestamp != "" || message.Sign != "" {
		t.Error("unsigned robot must omit signature")
	}
	return message.Content.Text
}

func TestFeishuTestSendMySQL(t *testing.T) {
	count := 0
	mockRobot(t, func(w http.ResponseWriter, req *http.Request) {
		count++
		if !strings.Contains(robotText(t, req, count == 1), "测试") {
			t.Error("test message must be labeled")
		}
		io.WriteString(w, `{"code":0,"msg":"success"}`)
	})
	entry, _ := openRelayTestStore(t)
	admin := robotAdmin(t, entry)
	admin(robotPath+"/test", `{}`, 400)
	configured := admin(robotPath, robotConfig, 200)
	if tested := admin(robotPath+"/test", `{}`, 200); tested.Version == "" || tested.Version != configured.Version {
		t.Fatal("test delivery must not change the robot configuration version")
	}
	if saved := admin(robotPath, "", 200); saved.LastMS <= 0 || !strings.Contains(saved.LastResult, "成功") {
		t.Fatal("latest successful test not visible")
	}
	admin(robotPath, `{"secret":""}`, 200)
	admin(robotPath+"/test", `{}`, 200)
	if count != 2 {
		t.Fatalf("expected two requests, got %d", count)
	}
}

func TestFeishuSafeFailuresMySQL(t *testing.T) {
	responses := []struct {
		status int
		body   string
		want   string
	}{
		{200, `{"code":19021,"msg":"fixture-signature"}`, "签名"},
		{307, `{"code":0}`, "307"},
		{429, `{"msg":"` + robotURL + `"}`, "429"},
		{200, `{"msg":"fixture-only"}`, "响应异常"},
		{200, `{"code":0}` + strings.Repeat(" ", 8192), "响应异常"},
		{0, "", "超时"},
	}
	count := 0
	mockRobot(t, func(w http.ResponseWriter, req *http.Request) {
		count++
		if count > len(responses) {
			t.Error("unexpected extra attempt")
			return
		}
		reply := responses[count-1]
		if reply.status == 0 {
			select {
			case <-req.Context().Done():
			case <-time.After(7 * time.Second):
				t.Error("missing outbound deadline")
			}
			return
		}
		if reply.status == 307 {
			w.Header().Set("Location", "https://redirect.example.test")
		}
		w.WriteHeader(reply.status)
		io.WriteString(w, reply.body)
	})
	entry, _ := openRelayTestStore(t)
	admin := robotAdmin(t, entry)
	admin(robotPath, robotConfig, 200)
	for _, reply := range responses {
		result := admin(robotPath+"/test", `{}`, 200)
		if !strings.Contains(result.LastResult, reply.want) || result.LastResult != admin(robotPath, "", 200).LastResult {
			t.Errorf("missing safe failure detail: %s", reply.want)
		}
	}
}

func robotAdmin(t *testing.T, entry *store) func(string, string, int) robotResult {
	t.Helper()
	handler := newHandler(entry, true)
	session := &http.Cookie{Name: sessionCookie, Value: handler.createSession()}
	if callWeb(handler, httptest.NewRequest(http.MethodGet, robotPath, nil), nil).Code != http.StatusUnauthorized {
		t.Fatal("robot settings require login")
	}
	return func(path, body string, status int) robotResult {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, path, nil)
		if body != "" {
			req = newWebJSON(path, body)
			req.Host = "workspace.example.test"
			req.Header.Set("Origin", "https://workspace.example.test")
		}
		response := callWeb(handler, req, session)
		var result robotResult
		if response.Code != status || json.Unmarshal(response.Body.Bytes(), &result) != nil || strings.Contains(response.Body.String(), "fixture-") {
			t.Fatalf("unexpected or unsafe response for %s: HTTP %d, want %d", path, response.Code, status)
		}
		return result
	}
}

func TestFeishuSettingsMySQL(t *testing.T) {
	first, second, _ := testNodePair(t)
	admin, other := robotAdmin(t, first), robotAdmin(t, second)
	if admin(robotPath, "", 200).Configured {
		t.Fatal("robot must be unconfigured by default")
	}
	admin(robotPath, robotConfig, 200)
	for _, invalid := range []string{
		strings.Replace(robotURL, "https:", "http:", 1), strings.Replace(robotURL, "open.feishu.cn", "127.0.0.1", 1),
		strings.Replace(robotURL, ".cn", ".cn.example.test", 1), strings.Replace(robotURL, ".cn", ".cn:8443", 1),
		strings.Replace(robotURL, "open.feishu", "fixture-user@open.feishu", 1), robotURL + "?key=fixture-only",
		robotURL + "#fragment", robotURL + "/..", robotURL + "%2Fother", "https://open.feishu.cn/other",
	} {
		admin(robotPath, `{"webhook":"`+invalid+`"}`, 400)
	}
	if other(robotPath, "", 200).Configured {
		t.Fatal("peer adopted robot before sync")
	}
	if err := second.syncConfig(t.Context()); err != nil {
		t.Fatal(err)
	}
	if saved := other(robotPath, "", 200); !saved.Configured || !saved.Signed || saved.Origin != "https://workspace.example.test" {
		t.Fatal("expected shared masked settings and the authenticated workbench origin")
	}
	changed := other(robotPath, `{"secret":""}`, 200)
	if changed.Signed || !changed.Configured {
		t.Fatal("clearing signature must keep the webhook")
	}
	if err := first.syncConfig(t.Context()); err != nil {
		t.Fatal(err)
	}
	synced := admin(robotPath, "", 200)
	if synced.Version == "" || synced.Version != changed.Version {
		t.Fatal("sync must publish the replacement version")
	}
	if admin(robotPath, synced.removal(), 200).Configured {
		t.Fatal("removing the webhook must clear the robot")
	}
}

func (r robotResult) removal() string {
	body, _ := json.Marshal(map[string]string{"webhook": "", "version": r.Version})
	return string(body)
}

func TestFeishuRemovalMySQL(t *testing.T) {
	first, second, _ := testNodePair(t)
	admin, other := robotAdmin(t, first), robotAdmin(t, second)
	admin(robotPath, robotConfig, 200)
	pending := admin(robotPath, "", 200)
	if pending.Version == "" {
		t.Fatal("configured robot must expose a removal version")
	}
	if err := second.syncConfig(t.Context()); err != nil {
		t.Fatal(err)
	}
	replacement := other(robotPath, `{"secret":""}`, 200)

	admin(robotPath, `{"webhook":""}`, 409)
	admin(robotPath, pending.removal(), 409)
	if stale := admin(robotPath, "", 200); stale.Version != pending.Version || !stale.Signed {
		t.Fatal("a conflict must not silently sync the local robot")
	}
	if err := first.syncConfig(t.Context()); err != nil {
		t.Fatal(err)
	}
	current := admin(robotPath, "", 200)
	if !current.Configured || current.Signed || current.Version == "" || current.Version != replacement.Version {
		t.Fatal("stale removal must preserve the replacement robot")
	}
	other(robotPath, current.removal(), 200)
	recreated := other(robotPath, robotConfig, 200)
	admin(robotPath, pending.removal(), 409)
	admin(robotPath, current.removal(), 409)
	if err := first.syncConfig(t.Context()); err != nil {
		t.Fatal(err)
	}
	rebuilt := admin(robotPath, "", 200)
	if !rebuilt.Configured || !rebuilt.Signed || rebuilt.Version == pending.Version || rebuilt.Version != recreated.Version {
		t.Fatal("recreating identical settings must invalidate the original confirmation")
	}
	if removed := admin(robotPath, rebuilt.removal(), 200); removed.Configured || removed.Version != "" {
		t.Fatal("fresh confirmation must remove the robot and its version")
	}
	admin(robotPath, rebuilt.removal(), 409)
	if stale := other(robotPath, "", 200); stale.Version != rebuilt.Version {
		t.Fatal("peer adopted removal before sync")
	}
	if err := second.syncConfig(t.Context()); err != nil {
		t.Fatal(err)
	}
	if synced := other(robotPath, "", 200); synced.Configured || synced.Version != "" {
		t.Fatal("sync must clear the removed robot and its version")
	}
}
