package relaygauge

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"maps"
	"slices"
	"time"

	"relaygauge/internal/relayprotocol"
)

type quoteRequest struct {
	ConnectionID int64 `json:"connection_id"`
	StationID    int64 `json:"station_id,omitempty"` // explicit manual check
}
type quoteResult struct {
	ConnectionID      int64               `json:"connection_id"`
	TaskID            string              `json:"task_id"`
	AccountID         string              `json:"account_id"`
	OfficialAccountID string              `json:"official_account_id"`
	Groups            []browserRelayGroup `json:"groups"`
	Failure           string              `json:"failure"`
	RetryUntil        int64               `json:"retry_until"`
	quotaRecorded     bool                `json:"-"`
}
type quoteTask struct {
	relaySyncBrowserTask
	TaskID string `json:"task_id"`
	Reason string `json:"reason"`
}
type quoteOutcome struct {
	Task     *quoteTask `json:"task,omitempty"`
	Failure  string     `json:"failure,omitempty"`
	Verified int        `json:"verified"`
	Changed  int        `json:"changed"`
	Missing  []string   `json:"missing,omitempty"`
	Cooldown int64      `json:"cooldown_ms,omitempty"`
}

func (r quoteResult) key() browserStationKey {
	return browserStationKey{jobID: "quote", owner: r.TaskID, connectionID: r.ConnectionID}
}

func (s *relayService) startQuote(ctx context.Context, in quoteRequest, session string, personal bool) (quoteOutcome, error) {
	var out quoteOutcome
	if in.ConnectionID <= 0 || in.StationID < 0 {
		return out, validationError("请选择需要核价的连接。")
	}
	var nonce [16]byte
	rand.Read(nonce[:])
	r := quoteResult{ConnectionID: in.ConnectionID, TaskID: hex.EncodeToString(nonce[:])}
	key := r.key()
	ok, err := s.renewBrowserStation(key, session)
	if err != nil || !ok {
		return out, err
	}
	keep := false
	defer func() {
		if !keep {
			s.releaseBrowserStation(key, session)
		}
	}()
	ctx, release, err := s.useBrowserStation(ctx, key, session)
	if err != nil {
		return out, err
	}
	defer release()
	if s.relaySyncBusy(in.ConnectionID) {
		return out, nil
	}
	job, out, err := s.db.claimQuote(in, personal, r.TaskID)
	if err != nil || job == nil {
		return out, err
	}
	conn := job.conn
	until, err := s.db.browserQuota(ctx, conn.PanelURL, "check", 0)
	switch {
	case err != nil:
		r.Failure = "unavailable"
	case until > 0:
		r.Failure = "rate_limited"
		r.RetryUntil = until
		r.quotaRecorded = true // The shared limiter already owns this cooldown.
	case !personal:
		if err := s.db.checkQuoteSource(job); err != nil {
			s.db.endQuote(job, quoteOutcome{Failure: "unavailable"}, 0)
			return quoteOutcome{}, err
		}
		keep = true
		return out, nil
	default:
		remote, cancel := context.WithTimeout(ctx, 90*time.Second)
		defer cancel()
		s.personalQuotes(remote, job, &r)
	}
	return s.saveQuoteResult(ctx, r, personal)
}

func (s *store) claimQuote(in quoteRequest, personal bool, taskID string) (*quoteJob, quoteOutcome, error) {
	s.quotes.mu.Lock()
	defer s.quotes.mu.Unlock()
	var out quoteOutcome
	config, err := s.currentConfig()
	if err != nil {
		return nil, out, err
	}
	c, ok := config.quoteConnection(in.ConnectionID)
	if !ok || c.Personal != personal || in.StationID != 0 && in.StationID != c.StationID {
		return nil, out, relayConnectionChanged
	}
	now := s.quotes.now()
	s.quotes.prune(config, now)
	q := s.quoteStatusLocked(config, c, now)
	if q.Failure == "token" {
		return nil, quoteOutcome{Failure: "token"}, nil
	}
	if q.Running || in.StationID == 0 && !q.Ready {
		return nil, out, nil
	}
	running := 0
	for _, state := range s.quotes.stations {
		if state.job != nil {
			running++
		}
	}
	if running >= 2 {
		return nil, out, nil
	}
	q.Reason = "periodic"
	if q.Deviation {
		q.Reason = "deviation"
	}
	if in.StationID != 0 {
		q.Reason = "manual"
	}
	q.Failure = ""
	job := &quoteJob{taskID: taskID, conn: c, expires: now + quoteLease.Milliseconds(), sealed: config.quoteSites[c.ID].sealed, groups: config.quoteGroups(c), reason: q.Reason}
	if s.quotes.stations == nil {
		s.quotes.stations = make(map[int64]stationQuote)
	}
	s.quotes.stations[c.ID] = stationQuote{status: q, revision: c.Revision, job: job}
	out.Task = &quoteTask{relaySyncBrowserTask: q.relaySyncBrowserTask, TaskID: taskID, Reason: q.Reason}
	return job, out, nil
}

func (job *quoteJob) matches(config *nodeConfig) bool {
	c := job.conn
	current, ok := config.quoteConnection(c.ID)
	site := config.quoteSites[c.ID]
	return ok && current.Revision == c.Revision && current.StationID == c.StationID && current.Provider == c.Provider &&
		current.AccountID == c.AccountID && current.PanelURL == c.PanelURL && current.BaseURL == c.BaseURL && site.sealed == job.sealed && !site.issue
}

func (s *store) checkQuoteSource(job *quoteJob) error {
	config, err := s.currentConfig()
	if err != nil {
		return err
	}
	if !job.matches(config) {
		return relayConnectionChanged
	}
	return nil
}

func (s *relayService) personalQuotes(ctx context.Context, job *quoteJob, r *quoteResult) {
	c := job.conn
	r.Failure = "unavailable"
	raw, err := s.db.openRelayValue(accessKind(c.Provider), relaySessionIdentity(c), []byte(job.sealed.String))
	if err != nil {
		return
	}
	session := relayprotocol.PersonalSession(string(raw))
	api, err := s.accessProtocol(c)
	if err != nil {
		return
	}
	ctx = s.db.pacePersonalChecked(ctx, c.PanelURL, func() error { return s.db.checkQuoteSource(job) })
	uid, err := api.Account(ctx, session)
	if err == nil && browserAccountID(accessSiteID(c.Provider), uid) != c.AccountID {
		err = relayprotocol.ErrUnauthorized
	}
	var groups []relayprotocol.Group
	if err == nil {
		groups, err = api.Groups(ctx, session)
	}
	if err != nil {
		var cooldown *accessCooldown
		if errors.Is(err, relayprotocol.ErrUnauthorized) || errors.Is(err, relayprotocol.ErrRejected) {
			r.Failure = "token"
		} else if errors.As(err, &cooldown) {
			r.Failure = "rate_limited"
			r.RetryUntil = cooldown.until
		} else if limited, until := relayRateLimit(err); limited {
			r.Failure = "rate_limited"
			r.RetryUntil = until
		}
		return
	}
	r.Failure = ""
	r.AccountID = c.AccountID
	r.OfficialAccountID = uid
	r.Groups = []browserRelayGroup{}
	for _, g := range groups {
		if g.Ineligible {
			continue
		}
		group := browserRelayGroup{ID: g.ID, OfficialID: g.ID, Name: g.ID}
		if !g.MultiplierMissing {
			group.Multiplier = &g.Multiplier
		}
		r.Groups = append(r.Groups, group)
	}
}

func (s *relayService) finishQuote(ctx context.Context, r quoteResult, session string) (quoteOutcome, error) {
	if len(r.TaskID) != 32 || r.ConnectionID <= 0 {
		return quoteOutcome{}, validationError("核价任务无效。")
	}
	key := r.key()
	ctx, release, err := s.useBrowserStation(ctx, key, session)
	if err != nil {
		return quoteOutcome{}, validationError("核价任务已过期，请重新核价。")
	}
	defer s.releaseBrowserStation(key, session)
	defer release()
	return s.saveQuoteResult(ctx, r, false)
}

func (s *store) completingQuote(r quoteResult, personal bool) (*quoteJob, error) {
	s.quotes.mu.Lock()
	defer s.quotes.mu.Unlock()
	job := s.quotes.stations[r.ConnectionID].job
	if job == nil || job.taskID != r.TaskID || job.conn.Personal != personal || job.finishing || job.expires <= s.quotes.now() {
		return nil, validationError("核价任务已过期，请重新核价。")
	}
	job.finishing = true
	return job, nil
}

func (s *store) endQuote(job *quoteJob, out quoteOutcome, retryUntil int64) int64 {
	s.quotes.mu.Lock()
	defer s.quotes.mu.Unlock()
	state := s.quotes.stations[job.conn.ID]
	if state.job != job {
		return 0
	}
	q := &state.status
	now := s.quotes.now()
	q.Cooldown = now + quoteCooldown
	if out.Failure == "rate_limited" {
		q.Cooldown = max(q.Cooldown, min(retryUntil, now+int64(24*time.Hour/time.Millisecond)))
	}
	q.Due = q.Cooldown
	if out.Verified > 0 {
		q.Checked = now
		q.Due = now + quoteInterval
	}
	q.Changed, q.Verified, q.Failure = out.Changed, out.Verified, out.Failure
	state.job = nil
	s.quotes.stations[job.conn.ID] = state
	return q.Cooldown
}

func (s *relayService) saveQuoteResult(ctx context.Context, r quoteResult, personal bool) (quoteOutcome, error) {
	job, err := s.db.completingQuote(r, personal)
	if err != nil {
		return quoteOutcome{}, err
	}
	out, err := s.db.applyQuote(ctx, job, r)
	if err != nil {
		failure := "unavailable"
		if errors.Is(err, errConfigConflict) {
			failure = "config_conflict"
		}
		s.db.endQuote(job, quoteOutcome{Failure: failure}, 0)
		return quoteOutcome{}, err
	}
	cooldown := s.db.endQuote(job, out, r.RetryUntil)
	if len(out.Missing) > 0 {
		out.Cooldown = cooldown
	}
	if r.Failure == "rate_limited" && !r.quotaRecorded {
		if _, err = s.db.browserQuota(ctx, job.conn.PanelURL, "limited_other", r.RetryUntil); err != nil {
			return quoteOutcome{}, err
		}
	}
	return out, nil
}

type quoteBinding struct {
	remote     string
	old        sql.NullFloat64
	multiplier float64
}

func (config *nodeConfig) quoteGroups(c relayConnection) map[int64]quoteBinding {
	groups := make(map[int64]quoteBinding)
	for _, v := range config.stations[c.StationID].Groups {
		g := config.groups[v.ID]
		if g.connectionID == c.ID && g.stableID && !g.RelayUnavailable {
			groups[g.ID] = quoteBinding{g.remoteID, g.quote, g.Multiplier}
		}
	}
	return groups
}

func (s *store) applyQuote(ctx context.Context, job *quoteJob, r quoteResult) (quoteOutcome, error) {
	var out quoteOutcome
	config, err := s.currentConfig()
	if err != nil {
		return out, err
	}
	c := job.conn
	if !job.matches(config) || !maps.Equal(job.groups, config.quoteGroups(c)) {
		return out, errConfigConflict
	}
	switch r.Failure {
	case "":
	case "login_required", "permission_required", "account_changed", "site_incompatible", "missing_quote",
		"site_permission_denied", "device_verification_required", "not_ready", "site_timeout", "rate_limited":
		return quoteOutcome{Failure: r.Failure}, nil
	case "token":
		if !c.Personal {
			return out, relayConnectionChanged
		}
		return quoteOutcome{Failure: "token"}, s.accessIssue(ctx, c, "个人资料 · 查看")
	default:
		return quoteOutcome{Failure: "unavailable"}, nil
	}
	site, ok := browserRelaySiteForConnection(c)
	if !ok || c.AccountID != r.AccountID {
		return quoteOutcome{Failure: "account_changed"}, nil
	}
	for i, g := range r.Groups {
		if g.Multiplier != nil && validateMultiplier(*g.Multiplier) != nil {
			r.Groups[i].Multiplier = nil
		}
	}
	input := browserRelayRequest{site: site, StationName: c.Name, AccountID: r.AccountID, OfficialAccountID: r.OfficialAccountID, Groups: r.Groups, Keys: []browserRelayKey{}}
	if _, err := input.validate(); err != nil {
		return quoteOutcome{Failure: "site_incompatible"}, nil
	}
	prices := map[string]float64{}
	for _, g := range r.Groups {
		if g.OfficialID != "" && g.Multiplier != nil {
			prices[g.bindingID(c)] = *g.Multiplier
		}
	}
	var changes []int64
	for _, id := range slices.Sorted(maps.Keys(job.groups)) {
		b := job.groups[id]
		v, ok := prices[b.remote]
		if !ok {
			out.Missing = append(out.Missing, config.groups[id].Name)
			continue
		}
		out.Verified++
		if !b.old.Valid || b.old.Float64 != v || b.multiplier != v {
			changes = append(changes, id)
		}
	}
	if out.Verified == 0 || len(out.Missing) > 0 {
		out.Failure = "missing_quote"
	}
	if len(changes) == 0 {
		return out, nil
	}
	// The full config writer serializes edits. Compare only the association and
	// pricing inputs; a concurrent rename must neither be lost nor adopted.
	err = s.editConfig(ctx, configStations, func(ctx context.Context, tx *sql.Tx, local, db *nodeConfig) error {
		if !job.matches(local) || !job.matches(db) || !maps.Equal(job.groups, local.quoteGroups(c)) || !maps.Equal(job.groups, db.quoteGroups(c)) {
			return errConfigConflict
		}
		if err := allowEndpointWrites(ctx, tx); err != nil {
			return err
		}
		for _, id := range changes {
			b := job.groups[id]
			v := prices[b.remote]
			if b.multiplier != v {
				if _, err := tx.ExecContext(ctx, "UPDATE station_groups SET multiplier=? WHERE id=? AND station_id=?", v, id, c.StationID); err != nil {
					return err
				}
			}
			if _, err := saveRelayQuote(ctx, tx, c.ID, id, v, job.reason); err != nil {
				return err
			}
			out.Changed++
		}
		_, err := tx.ExecContext(ctx, configChanged)
		return err
	})
	return out, err
}
