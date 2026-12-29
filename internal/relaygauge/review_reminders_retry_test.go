package relaygauge

import (
	"bytes"
	"database/sql"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/go-sql-driver/mysql"
)

func activeReminder(t *testing.T, s *store) (int64, time.Time) {
	t.Helper()
	at := time.Date(2030, 1, 2, 9, 1, 0, 0, time.UTC)
	target := detectionTarget{11, 22, "gpt-5"}
	id := reminderWork(t, s, at, target, "first")
	reminderUse(t, s, at.Add(time.Minute), target, "active")
	return id, at.Add(15 * time.Minute)
}

func reminderFaultStore(t *testing.T) (*store, *alertFault, *sql.DB) {
	t.Helper()
	db := newTestDatabase(t)
	key := bytes.Repeat([]byte{73}, 32)
	target := enrollTestDatabase(t, db, key)
	settings := preflightTestTarget(t, db)
	cfg := mysql.NewConfig()
	cfg.Net, cfg.Addr = "unix", settings.Socket
	cfg.DBName, cfg.User, cfg.Passwd = settings.Database, settings.User, settings.Password
	cfg.InterpolateParams, cfg.ParseTime = true, true
	connector, err := mysql.NewConnector(cfg)
	if err != nil {
		t.Fatal(err)
	}
	fault := &alertFault{Connector: connector}
	fault.writes.Store(1) // Leave the first round untouched.
	pool := sql.OpenDB(fault)
	t.Cleanup(func() { pool.Close() })
	s, err := startTestStoreOnNode(t, pool, target, key, "writer")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.close)
	return s, fault, db
}

func TestReviewReminderRollbackMySQL(t *testing.T) {
	for _, scenario := range []string{"transient", "repeated"} {
		t.Run(scenario, func(t *testing.T) {
			s, fault, db := reminderFaultStore(t)
			id, due := activeReminder(t, s)
			admin := rankingTestAdmin(t, db)
			defer admin.Close()
			// The session variable survives a failed statement and rollback.
			reject := "1"
			if scenario == "transient" {
				reject = "@rejected IS NULL"
			}
			if _, err := admin.Exec(`CREATE TRIGGER reject_reminder BEFORE INSERT ON workspace_notifications FOR EACH ROW
				BEGIN IF NEW.kind='review_reminder' AND ` + reject + ` THEN
					SET @rejected=1;
					SIGNAL SQLSTATE '45000' SET MESSAGE_TEXT='fixture';
				END IF; END`); err != nil {
				t.Fatal(err)
			}
			before := fault.writes.Load()
			err := s.processReviewReminders(due)
			if (err != nil) != (scenario == "repeated") {
				t.Fatalf("unexpected result after rollback: %v", err)
			}
			if err := s.processReviewReminders(due.Add(time.Hour)); err != nil {
				t.Fatal(err)
			}
			if attempts := fault.writes.Load() - before; attempts != 2 {
				t.Fatalf("got %d writes, want one attempt and one retry", attempts)
			}
			items := reminderFeed(t, s, 0)
			if scenario == "repeated" {
				if len(items) != 1 || items[0].Round != 1 {
					t.Fatal("only the initial notification should remain")
				}
			} else if len(items) != 2 || items[1].Run.ID != id || items[1].Round != 2 {
				t.Fatalf("expected a single second round after rollback, got %d total notifications", len(items))
			}
		})
	}
}

func TestReviewReminderReceiptMySQL(t *testing.T) {
	for _, scenario := range []string{"committed", "rolled_back", "unverified"} {
		t.Run(scenario, func(t *testing.T) {
			messages := make(chan string, 4)
			mockRobot(t, func(w http.ResponseWriter, r *http.Request) {
				messages <- robotText(t, r, true)
				io.WriteString(w, `{"code":0}`)
			})
			s, fault, _ := reminderFaultStore(t)
			id, due := activeReminder(t, s)
			admin := robotAdmin(t, s)
			admin(robotPath, robotConfig, 200)
			admin(subscriptionsPath, robotSubscription, 200)

			fault.writes.Store(0)
			fault.reads.Store(0)
			fault.rollback.Store(scenario == "rolled_back")
			fault.failRead.Store(scenario == "unverified")
			err := s.processReviewReminders(due)
			if (err != nil) != (scenario == "unverified") {
				t.Fatalf("unexpected resolution of lost receipt: %v", err)
			}
			if err := s.processReviewReminders(due.Add(time.Hour)); err != nil {
				t.Fatal(err)
			}
			wantWrites := int32(1)
			if scenario == "rolled_back" {
				wantWrites++
			}
			if fault.writes.Load() != wantWrites || fault.reads.Load() == 0 || fault.failRead.Load() {
				t.Fatalf("after receipt loss: %d notification writes, %d reads", fault.writes.Load(), fault.reads.Load())
			}
			var summary notificationSummary
			historyReader(t, s)("/api/notifications/summary", false, 200, &summary)
			items := reminderFeed(t, s, 0)
			if len(items) != 2 || items[1].Run.ID != id || items[1].Round != 2 {
				t.Fatalf("expected one second round, got %d total notifications", len(items))
			}
			if scenario != "unverified" && (summary.Unread != 2 || summary.Latest != items[1].ID) {
				t.Fatal("confirmed reminder missing or counted twice in the workbench")
			}
			// A later notification provides a FIFO barrier without a sleep.
			robotWork(t, s, 77, "first", "success")
			if scenario != "unverified" && !strings.HasSuffix(nextRobotText(t, messages), items[1].Link) {
				t.Fatal("missing confirmed second round")
			}
			if !strings.Contains(nextRobotText(t, messages), "分组77") {
				t.Fatal("duplicate or unverified delivery")
			}
		})
	}
}
