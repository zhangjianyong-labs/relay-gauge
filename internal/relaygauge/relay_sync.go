package relaygauge

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"sync"
	"time"

	"relaygauge/internal/relayprotocol"
	"relaygauge/internal/relaytransport"
)

type relaySyncResult struct {
	ConnectionID    int64  `json:"connection_id,omitempty"`
	StationName     string `json:"station_name"`
	StationID       int64  `json:"station_id,omitempty"`
	SiteID          string `json:"site_id,omitempty"`
	Origin          string `json:"origin,omitempty"`
	LoginPath       string `json:"login_path,omitempty"`
	GroupName       string `json:"group_name,omitempty"`
	Kind            string `json:"kind,omitempty"`
	Status          string `json:"status"`
	Code            string `json:"code,omitempty"`
	RetryUntil      int64  `json:"retry_until,omitempty"`
	ProcessedGroups int    `json:"processed_groups,omitempty"`
	TotalGroups     int    `json:"total_groups,omitempty"`
	Recoveries      int    `json:"recoveries,omitempty"`
	Message         string `json:"message,omitempty"`
	Error           string `json:"error,omitempty"`
	Detail          string `json:"detail,omitempty"`
	OldValue        string `json:"old_value,omitempty"`
	NewValue        string `json:"new_value,omitempty"`
}

const relaySyncConcurrency = 3

type relaySyncStation struct {
	StationID    int64              `json:"station_id,omitempty"`
	ConnectionID int64              `json:"connection_id"`
	StationName  string             `json:"station_name"`
	GroupName    string             `json:"group_name,omitempty"`
	Cooldown     *relaySyncCooldown `json:"cooldown,omitempty"`
}

type relaySyncCooldown struct {
	RetryUntil      int64 `json:"retry_until"`
	Paced           bool  `json:"paced,omitempty"`
	ProcessedGroups int   `json:"processed_groups"`
	TotalGroups     int   `json:"total_groups"`
	Recoveries      int   `json:"recoveries"`
}

type relaySyncJob struct {
	only             int64
	pauseWhenIdle    bool
	accessChanged    bool
	finishedStations map[int64]relayStationSyncStatus
	RetryStationID   int64
	mu               sync.RWMutex
	ID               string
	Status           string
	Processed        int
	Total            int
	Results          []relaySyncResult
	UpdatedAt        time.Time
	active           []relaySyncStation
	pending          []relayConnection
	browser          map[int64]*relaySyncBrowserWork
	browserParallel  bool
	browserOwner     string
	browserAbandoned map[string]bool
	browserDone      map[int64]string
	clock            time.Time
}

func (job *relaySyncJob) view() map[string]any {
	job.mu.RLock()
	defer job.mu.RUnlock()
	return job.viewLocked()
}

func relayRateLimit(err error) (bool, int64) {
	var upstream *relayprotocol.HTTPError
	if !errors.As(err, &upstream) || upstream.StatusCode != http.StatusTooManyRequests {
		return false, 0
	}
	if !upstream.HasRetryAfter && upstream.RetryAfter <= 0 {
		return true, 0
	}
	return true, time.Now().Add(upstream.RetryAfter).UnixMilli()
}

func (job *relaySyncJob) viewLocked() map[string]any {
	active := make([]relaySyncStation, 0, len(job.active))
	for _, station := range job.active {
		if work := job.browser[station.ConnectionID]; work != nil && work.expired {
			continue
		}
		if work := job.browser[station.ConnectionID]; work != nil && work.cooldown != nil {
			cooldown := *work.cooldown
			station.Cooldown = &cooldown
		}
		active = append(active, station)
	}
	for _, c := range job.pending {
		if job.Status == "running" && (job.only == 0 || c.ID == job.only) && c.ResumeAt > 0 {
			active = append(active, relaySyncStation{ConnectionID: c.ID, StationID: c.StationID, StationName: c.Name, Cooldown: &relaySyncCooldown{RetryUntil: c.ResumeAt, Paced: c.Recoveries == 0, Recoveries: c.Recoveries}})
		}
	}
	current := relaySyncStation{}
	if len(active) > 0 {
		current = active[0]
	}
	// Older browsers may still report channel results.
	results := slices.DeleteFunc(slices.Clone(job.Results), func(result relaySyncResult) bool {
		return result.Status == "channel_pending" || result.Kind == "channel"
	})
	var paused []int64
	if job.Status == "paused" {
		for _, c := range job.pending {
			paused = append(paused, c.StationID)
		}
		for _, w := range job.browser {
			if w.expired {
				paused = append(paused, w.task.StationID)
			}
		}
		slices.Sort(paused)
	}
	return map[string]any{"paused_stations": paused, "retry_station_id": job.RetryStationID, "job_id": job.ID, "status": job.Status, "processed": job.Processed,
		"total": job.Total, "current_station": current.StationName, "current_group": current.GroupName,
		"active_stations": active, "results": results, "updated_at": job.UpdatedAt.UTC().Format(time.RFC3339),
		"browser_pending": len(job.browser) > 0, "browser_parallel": job.browserParallel}
}

// The caller holds job.mu.
func (job *relaySyncJob) setStationGroup(connectionID int64, groupName string) {
	for i := range job.active {
		if job.active[i].ConnectionID == connectionID {
			job.active[i].GroupName = groupName
			return
		}
	}
}

func (job *relaySyncJob) update(fn func(*relaySyncJob)) {
	job.mu.Lock()
	fn(job)
	job.UpdatedAt = time.Now()
	job.mu.Unlock()
}

type relaySyncStart struct {
	ResumeStation   bool   `json:"resume_station"`
	ForceFull       bool   `json:"force_full"`
	StationID       int64  `json:"station_id"`
	JobID           string `json:"job_id"`
	BrowserParallel bool   `json:"browser_parallel"`
	Owner           string `json:"owner"`
}

// Seed a fresh execution from the last completed snapshot. Its new ID fences
// delayed finish calls and retries submitted from stale tabs.
func (job *relaySyncJob) seedRetry(input relaySyncStart, previous *relaySyncJob, connections []relayConnection) error {
	if previous == nil || previous.Status != "completed" || previous.ID != input.JobID {
		return validationError("更新批次已变化，请刷新后重试。")
	}
	var target relayConnection
	names := make(map[string]int64)
	for _, c := range connections {
		if c.StationID == input.StationID {
			target = c
		}
		if _, ok := names[c.Name]; ok {
			names[c.Name] = 0
		} else {
			names[c.Name] = c.StationID
		}
	}
	if target.ID == 0 {
		return validationError("该站点已不在更新范围，请重新全量更新。")
	}
	results := slices.Clone(previous.Results)
	found := false
	for i := range results {
		r := &results[i]
		if r.Kind == "channel" || r.Status == "channel_pending" {
			continue
		}
		if r.StationID == 0 {
			r.StationID = names[r.StationName]
			if r.StationID == 0 {
				return validationError("旧批次无法匹配站点，请重新全量更新。")
			}
		}
		if r.StationID == target.StationID {
			found = true
		}
	}
	if !found || previous.Total < 1 {
		return validationError("未找到该站的批次结果，请重新全量更新。")
	}
	job.Total, job.Processed = previous.Total, previous.Total-1
	job.Results, job.RetryStationID = results, target.StationID
	job.pending = []relayConnection{target}
	return nil
}

func (s *relayService) startRelaySync(input relaySyncStart) (map[string]any, error) {
	if (input.ResumeStation && (input.StationID == 0 || input.Owner == "")) || (input.ForceFull && input.StationID == 0) || input.StationID < 0 || (input.StationID > 0) != (input.JobID != "") {
		return nil, validationError("单站重试需要站点和原批次编号。")
	}
	if (input.Owner != "" && !validRelaySyncOwner(input.Owner)) || (input.BrowserParallel && input.Owner == "") {
		return nil, validationError("浏览器更新页面标识无效。")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	old := s.syncJob
	if old != nil {
		old.mu.Lock()
		defer old.mu.Unlock()
	}
	if err := s.syncStateError(); err != nil {
		return nil, err
	}
	if s.db != nil {
		if _, err := s.db.currentConfig(); err != nil {
			return nil, err
		}
	}
	if old != nil {
		old.expireBrowserWork(time.Now())
		if old.Status == "error" && len(old.active) > 0 {
			return nil, validationError("请等待本节点仍在执行的站点结束。")
		}
		if input.ResumeStation || input.StationID == 0 && old.Status == "paused" {
			if old.Status != "paused" || old.browserAbandoned[input.Owner] || input.ResumeStation && old.ID != input.JobID {
				return nil, validationError("更新批次或页面已变化，请刷新后重试。")
			}
			if err := s.resumeRelaySync(old, input); err != nil {
				return nil, err
			}
			s.startQueuedRelaySync(old)
		}
		if input.StationID == 0 && old.Status == "running" || input.ResumeStation {
			state := old.viewLocked()
			state["browser_owned"] = old.browserOwner == input.Owner
			state["concurrency"] = s.syncLimit
			return state, nil
		}
	}
	if input.ResumeStation {
		return nil, validationError("没有找到本节点暂停的批次。")
	}
	connections, err := s.db.listRelaySyncConnections()
	if err != nil {
		return nil, err
	}
	var token [12]byte
	rand.Read(token[:])
	job := &relaySyncJob{ID: hex.EncodeToString(token[:]), Status: "running", Total: len(connections), Results: []relaySyncResult{}, UpdatedAt: time.Now(), pending: connections, browserParallel: input.BrowserParallel, browserOwner: input.Owner}
	if input.StationID > 0 {
		if err := job.seedRetry(input, s.syncJob, connections); err != nil {
			return nil, err
		}
		if input.ForceFull {
			if err := s.resetProgress(job.pending[0].ID); err != nil {
				return nil, err
			}
		}
	}
	if err := s.batchTransaction(s.db.ctx, job, nil); err != nil {
		return nil, err
	}
	s.syncJob = job
	job.mu.Lock()
	defer job.mu.Unlock()
	s.startQueuedRelaySync(job)
	state := job.viewLocked()
	state["browser_owned"] = true
	state["concurrency"] = s.syncLimit
	return state, nil
}

func (s *relayService) relaySyncStatus(id string) (map[string]any, error) {
	s.mu.Lock()
	job := s.syncJob
	s.mu.Unlock()
	if err := s.syncStateError(); err != nil {
		return nil, err
	}
	state := map[string]any{"status": "idle", "processed": 0, "total": 0, "active_stations": []relaySyncStation{}, "results": []relaySyncResult{}}
	if id != "" && (job == nil || id != job.ID) {
		return nil, validationError("没有找到本节点正在运行或最近完成的更新。")
	}
	if job != nil {
		state = job.view()
	}
	if s.db != nil {
		if err := s.syncHistoryView(state); err != nil {
			return nil, err
		}
	}
	return state, nil
}

// The caller holds job.mu. Both kinds of work take a slot in active.
func (s *relayService) startQueuedRelaySync(job *relaySyncJob) {
	job.expireBrowserWork(job.now())
	if job.Status != "running" || s.batchUnverified.Load() {
		return
	}
	if job.pauseWhenIdle {
		if len(job.active) == 0 {
			job.Status = "paused"
		}
		return
	}
	limit := s.syncLimit
	if limit == 0 {
		limit = relaySyncConcurrency
	}
	for i := 0; i < len(job.pending) && len(job.active) < limit; {
		connection := job.pending[i]
		if (job.only != 0 && job.only != connection.ID) || connection.ResumeAt > job.now().UnixMilli() {
			i++
			continue
		}
		task, browser := relaySyncBrowserTaskForConnection(connection)
		if browser && !job.browserParallel && len(job.browser) > 0 {
			i++
			continue
		}
		job.pending = slices.Delete(job.pending, i, i+1)
		job.active = append(job.active, relaySyncStation{StationID: connection.StationID, ConnectionID: connection.ID, StationName: connection.Name})
		if browser {
			if job.browser == nil {
				job.browser = make(map[int64]*relaySyncBrowserWork)
			}
			work := &relaySyncBrowserWork{connection: connection, task: task}
			job.browser[task.ConnectionID] = work
			job.startBrowserWork(work, relaySyncBrowserLease)
		} else {
			go s.runRelaySyncStation(job, connection)
		}
	}
	if len(job.active) == 0 && (job.only != 0 && !slices.ContainsFunc(job.pending, func(c relayConnection) bool { return c.ID == job.only })) {
		job.Status = "paused"
		job.only = 0
	}
	if len(job.active) == 0 && len(job.pending) == 0 {
		job.Status = "completed"
	}
}

// Build the replacement result under job.mu without advancing the live
// batch. A browser can resubmit the finish while its page lease is valid.
func (s *relayService) commitRelaySyncStation(job *relaySyncJob, connectionID int64, results []relaySyncResult, clearManaged bool) error {
	if err := s.syncStateError(); err != nil {
		return err
	}
	if s.db == nil {
		s.finishRelaySyncStation(job, connectionID, results)
		return nil
	}
	next := &relaySyncJob{
		ID: job.ID, Total: job.Total, Processed: job.Processed, RetryStationID: job.RetryStationID,
		Results: job.Results, active: slices.Clone(job.active), pending: job.pending,
		accessChanged: job.accessChanged, clock: job.clock,
	}
	// Only replacement of an earlier retry edits the existing result prefix.
	if next.RetryStationID != 0 {
		next.Results = slices.Clone(job.Results)
	}
	s.finishRelaySyncStation(next, connectionID, results)
	if err := s.persistStationFinish(next, connectionID, clearManaged); err != nil {
		return err
	}
	job.Results, job.active, job.Processed = next.Results, next.active, next.Processed
	job.RetryStationID, job.UpdatedAt, job.accessChanged = next.RetryStationID, next.UpdatedAt, next.accessChanged
	return nil
}

func (s *relayService) finishRelaySyncStation(job *relaySyncJob, connectionID int64, results []relaySyncResult) {
	for _, active := range job.active {
		if active.ConnectionID != connectionID {
			continue
		}
		if len(results) == 0 {
			results = []relaySyncResult{{StationName: active.StationName, Kind: "station", Status: "skipped", Message: "没有需要更新的分组。"}}
		}
		if active.StationID != 0 {
			for i := range results {
				results[i].StationID = active.StationID
			}
			{
				if job.finishedStations == nil {
					job.finishedStations = make(map[int64]relayStationSyncStatus)
				}
				source := "batch"
				if job.RetryStationID != 0 {
					source = "retry"
				}
				visible := slices.DeleteFunc(slices.Clone(results), func(r relaySyncResult) bool { return r.Kind == "channel" || r.Status == "channel_pending" })
				job.finishedStations[active.StationID] = relayStationSyncStatus{Source: source, UpdatedAt: job.now(), Results: visible}
			}
		}
		break
	}
	if job.RetryStationID != 0 {
		retryID := job.RetryStationID
		job.Results = slices.DeleteFunc(job.Results, func(r relaySyncResult) bool { return r.StationID == retryID })
		job.RetryStationID = 0
	}
	job.Results = append(job.Results, results...)
	job.Processed++

	job.active = slices.DeleteFunc(job.active, func(station relaySyncStation) bool { return station.ConnectionID == connectionID })
	job.UpdatedAt = job.now()
}

// A server-side worker has no page to resubmit its result. Leave the
// checkpoint resumable instead of counting a station that did not commit.
func (s *relayService) finishWorkerStation(job *relaySyncJob, c relayConnection, results []relaySyncResult, clearManaged bool) {
	if err := s.commitRelaySyncStation(job, c.ID, results, clearManaged); err != nil {
		job.active = slices.DeleteFunc(job.active, func(a relaySyncStation) bool { return a.ConnectionID == c.ID })
		c.Session, c.EndpointApproval = nil, nil
		job.pending = append(job.pending, c)
		job.pauseWhenIdle = true
	}
	s.startQueuedRelaySync(job)
}

func (s *relayService) runRelaySyncStation(job *relaySyncJob, connection relayConnection) {
	if connection.Personal {
		s.runAccessSync(job, connection)
		return
	}
	finish := func(results []relaySyncResult, clearManaged bool) {
		if s.db.ctx.Err() != nil {
			return
		}
		job.mu.Lock()
		defer job.mu.Unlock()
		s.finishWorkerStation(job, connection, results, clearManaged)
	}
	stationResult := func(status, message string) relaySyncResult {
		result := relaySyncResult{StationName: connection.Name, Kind: "station", Status: status, Message: message, Detail: message}
		if status == "failed" {
			result.Error = message
		}
		return result
	}
	if connection.Provider == browserRelayProvider || connection.Provider == shuaiRelayProvider ||
		connection.Provider == nexoTokenBrowserSite.provider || genericBrowserProvider(connection.Provider) {
		finish([]relaySyncResult{stationResult("unsupported", "此浏览器授权站点的官网或网关配置无效，请重新导入。")}, false)
		return
	}
	ctx, cancel := context.WithTimeout(s.db.ctx, 5*time.Minute)
	defer cancel()
	lock, err := s.lockRelayStation(ctx, connection.ID, true)
	if err != nil {
		finish([]relaySyncResult{stationResult("failed", relaySyncError(err))}, false)
		return
	}
	defer lock.release()
	ctx, cancel = lock.stationContext(ctx)
	defer cancel()
	loaded, err := s.db.loadRelayConnection(connection.ID)
	if err != nil {
		finish([]relaySyncResult{stationResult("failed", relaySyncError(err))}, false)
		return
	}
	connection = loaded
	if !connection.Connected {
		finish([]relaySyncResult{stationResult("disconnected", "未连接，已跳过。")}, false)
		return
	}
	results, err := s.syncRelayConnectionContext(ctx, job, connection)
	if err != nil {
		status, code := relaySyncStationFailure(err, false)
		result := stationResult(status, relaySyncError(err))
		result.Code = code
		results = append(results, result)
	}
	finish(results, err == nil)
}

func (s *relayService) syncRelayConnection(job *relaySyncJob, connection relayConnection) ([]relaySyncResult, error) {
	return s.syncRelayConnectionContext(context.Background(), job, connection)
}

type managedCheckpoint struct {
	Fingerprint    [32]byte
	KeyID, KeyName string
	Results        []relaySyncResult
}

// A saved session may only be used with the connection published on this node.
// A first import has no station until a group is saved.
func (s *relayService) checkSyncConnection(c relayConnection) error {
	config, err := s.db.currentConfig()
	if err != nil {
		return err
	}
	if c.StationID != 0 {
		local := config.connections[c.StationID]
		if local.ID != c.ID || local.Revision != c.Revision || local.Provider != c.Provider || local.PanelURL != c.PanelURL || local.BaseURL != c.BaseURL || local.AccountID != c.AccountID {
			return relayConnectionChanged
		}
	}
	return nil
}

func (s *relayService) syncRelayConnectionContext(ctx context.Context, job *relaySyncJob, connection relayConnection) ([]relaySyncResult, error) {
	ctx, cancel := context.WithTimeout(ctx, 3*time.Minute)
	defer cancel()
	if err := s.checkSyncConnection(connection); err != nil {
		return nil, err
	}
	active, err := s.db.discoveryActive(ctx)
	if err != nil {
		return nil, err
	}
	if active {
		s.syncDiscovery(ctx, connection, nil)
		review, err := s.db.reviewImport(ctx, connection, nil)
		if err != nil {
			return nil, err
		}
		if review != nil {
			return nil, pausedEndpointImport
		}
	}
	var session relayprotocol.Session
	if err := json.Unmarshal(connection.Session, &session); err != nil {
		return nil, relayprotocol.ErrUnauthorized
	}
	protocol, err := s.protocol(connection)
	if err != nil {
		return nil, err
	}
	protocol, err = relayprotocol.ForSession(protocol, &session)
	if err != nil {
		return nil, err
	}
	// One protocol call may send multiple requests (e.g. groups and rates).
	ctx = relayprotocol.WithRequestPacing(ctx, func(context.Context, string) error {
		return s.checkSyncConnection(connection)
	})
	refresh := func() error {
		if err := protocol.Refresh(ctx, &session); err != nil {
			return err
		}
		data, err := json.Marshal(session)
		if err != nil {
			return err
		}
		if err := s.db.updateRelaySession(ctx, connection.ID, connection.Revision, data); err != nil {
			return err
		}
		connection.Session = data
		return nil
	}
	if !session.ExpiresAt.IsZero() && time.Until(session.ExpiresAt) < 15*time.Second {
		if err := refresh(); err != nil {
			return nil, err
		}
	}
	remote, err := protocol.Groups(ctx, &session)
	if relaySyncUnauthorizedHTTP(err, http.StatusUnauthorized) {
		if refreshErr := refresh(); refreshErr != nil {
			return nil, relaySyncSessionRejectedError{err: refreshErr, confirmed: relaySyncUnauthorizedHTTP(refreshErr, http.StatusUnauthorized)}
		}
		remote, err = protocol.Groups(ctx, &session)
	}
	if err != nil {
		return nil, err
	}
	snapshot, err := s.snapshotFromGroups(connection, remote)
	if err != nil {
		return nil, err
	}
	ids := make([]string, 0, len(remote))
	remoteSet := snapshot.present
	for _, group := range remote {
		ids = append(ids, group.ID)
	}
	slices.Sort(ids)
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := s.db.syncRelayGroups(ctx, connection.ID, connection.Revision, ids); err != nil {
		return nil, err
	}
	progress, err := s.db.loadBrowserProgress(ctx, connection.ID)
	if err != nil {
		return nil, err
	}
	previous := progress.Managed
	progress = browserProgress{Run: rand.Text(), Managed: map[string]managedCheckpoint{}}
	fingerprints := map[string][32]byte{}
	for _, g := range remote {
		if g.Ineligible {
			continue
		}
		progress.Plan = append(progress.Plan, g.ID)
		data, _ := json.Marshal(g)
		fp := relayIdentity(connection.AccountID, connection.PanelURL, connection.BaseURL, string(data))
		fingerprints[g.ID] = fp
		if old, ok := previous[g.ID]; ok && old.Fingerprint == fp {
			keys, err := protocol.Keys(ctx, &session, g.ID)
			if err != nil {
				return nil, err
			}
			if slices.ContainsFunc(keys, func(k relayprotocol.Key) bool {
				return k.Usable && k.GroupID == g.ID && k.ID == old.KeyID && k.Name == old.KeyName && relayprotocol.IsDedicatedKey(k.Name)
			}) {
				progress.Managed[g.ID] = old
			}
		}
	}
	var results []relaySyncResult
	for _, group := range remote {
		if group.Ineligible {
			continue
		}
		if err := ctx.Err(); err != nil {
			return results, err
		}
		if saved, ok := progress.Managed[group.ID]; ok {
			results = append(results, saved.Results...)
			continue
		}
		progress.GroupName, progress.Stage = group.Name, "同步模型"
		s.db.showProgress(connection.ID, progress)
		job.update(func(j *relaySyncJob) { j.setStationGroup(connection.ID, group.Name) })
		checkpoint := managedCheckpoint{Fingerprint: fingerprints[group.ID]}
		groupResults, err := s.syncRelayGroup(ctx, protocol, connection, &session, snapshot, group, &checkpoint)
		if err == nil {
			checkpoint.Results = groupResults
			progress.Managed[group.ID] = checkpoint
			if err := s.db.saveBrowserProgress(ctx, connection.ID, progress, 0); err != nil {
				return results, err
			}
		} else {
			if ctx.Err() != nil {
				return results, ctx.Err()
			}
			message := relaySyncError(err)
			failure := relaySyncResult{StationName: connection.Name, GroupName: group.Name, Kind: "group", Status: "failed", Message: message, Error: message, Detail: message}
			results = append(results, failure)
			// Count the attempt in this run, but recheck it after interruption.
			progress.Managed[group.ID] = managedCheckpoint{Results: []relaySyncResult{failure}}
			if err := s.db.saveBrowserProgress(ctx, connection.ID, progress, 0); err != nil {
				return results, err
			}
		}
		results = append(results, groupResults...)
	}
	for _, binding := range snapshot.bindings {
		if !remoteSet[binding.RemoteID] && !binding.Unavailable {
			results = append(results, relaySyncResult{StationName: connection.Name, GroupName: binding.Name, Kind: "group", Status: "unavailable", Message: "远端已下掉此分组。", Detail: "远端已下掉此分组。"})
		}
	}
	// A batch clears its checkpoint in the station result transaction while
	// still holding the local station lock. Direct sync has no batch record.
	if job.ID == "" {
		return results, s.db.saveBrowserProgress(ctx, connection.ID, browserProgress{}, 0)
	}
	return results, nil
}

func (s *relayService) syncRelayGroup(ctx context.Context, protocol relayprotocol.Protocol, connection relayConnection, session *relayprotocol.Session, snapshot relayGroupSnapshot, remote relayprotocol.Group, checkpoint *managedCheckpoint) ([]relaySyncResult, error) {
	binding := snapshot.bindings[remote.ID]
	localID := binding.LocalGroupID
	if localID == 0 {
		matches := snapshot.matchingGroups(remote, connection.Provider == "sub2api")
		if len(matches) == 1 {
			localID = matches[0].ID
		}
	}
	current := ""
	oldMultiplier := ""
	for _, local := range snapshot.local {
		if local.ID == localID {
			current = local.Model
			break
		}
	}
	var oldMultiplierValue float64
	for _, local := range snapshot.local {
		if local.ID == localID {
			oldMultiplierValue = local.Multiplier
			oldMultiplier = formatMultiplier(local.Multiplier)
			break
		}
	}
	input := relayGroupInput{ConnectionID: connection.ID, Revision: connection.Revision, RemoteID: remote.ID,
		LocalGroupID: localID, Name: remote.Name, Model: current, ExpectedModel: current,
		CurrentModel: current, Multiplier: remote.Multiplier, StableID: connection.Provider == "sub2api", ConfirmMatch: localID != 0}
	if remote.MultiplierMissing {
		input.Multiplier = oldMultiplierValue
		input.BrowserMultiplierMissing = true
	}
	key, secret, err := s.ensureRelayKey(ctx, protocol, session, input, "", binding.RemoteKeyID)
	if err != nil {
		return nil, err
	}
	checkpoint.KeyID, checkpoint.KeyName = key.ID, key.Name
	models, err := s.db.relayGroupCatalog(ctx, protocol, &input, secret)
	if err != nil {
		return nil, err
	}
	models, err = normalizeGroupModels(models)
	if err != nil {
		return nil, err
	}
	if len(models) == 0 {
		return []relaySyncResult{{StationName: connection.Name, GroupName: remote.Name, Kind: "group", Status: "skipped", Code: "no_gpt_models", Message: "专用 Key 未返回可用的 GPT 文本模型，已跳过并保留原配置。"}}, nil
	}
	if remote.MultiplierMissing && localID == 0 {
		return nil, validationError("官网未提供倍率，已保留官网专用 Key，但无法新增本地分组。")
	}
	model, err := preferredGPTModel(models, current)
	if err != nil {
		return nil, err
	}
	input.Model, input.Models, input.APIKey, input.RemoteKeyID = model, models, secret, key.ID
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	saved, err := s.db.saveRelayGroup(ctx, input)
	if err != nil {
		return nil, err
	}
	status := "updated"
	if localID == 0 {
		status = "added"
	} else if oldMultiplierValue != saved.Multiplier {
		status = "multiplier_changed"
	}
	return []relaySyncResult{{StationName: connection.Name, GroupName: saved.Name, Kind: "group", Status: status, Message: "分组配置已更新。", OldValue: oldMultiplier, NewValue: formatMultiplier(saved.Multiplier)}}, nil
}

func formatMultiplier(value float64) string { return strconv.FormatFloat(value, 'f', -1, 64) + "×" }

func relaySyncUnauthorizedHTTP(err error, statusCode int) bool {
	var upstream *relayprotocol.HTTPError
	return errors.As(err, &upstream) && upstream.StatusCode == statusCode
}

type relaySyncSessionRejectedError struct {
	err       error
	confirmed bool
}

func (err relaySyncSessionRejectedError) Error() string { return err.err.Error() }
func (err relaySyncSessionRejectedError) Unwrap() error { return err.err }

func relaySyncStationFailure(err error, sessionRejected bool) (string, string) {
	var rejected relaySyncSessionRejectedError
	if errors.Is(err, relayprotocol.ErrUnauthorized) && (sessionRejected || (errors.As(err, &rejected) && rejected.confirmed) || relaySyncUnauthorizedHTTP(err, http.StatusUnauthorized)) {
		return "disconnected", "login_required"
	}
	return "failed", ""
}

func relaySyncError(err error) string {
	if errors.Is(err, relayprotocol.ErrCreateUnknown) {
		msg, _ := relayGroupError(err)
		return msg
	}
	if errors.Is(err, relaytransport.ErrProxyUnavailable) || errors.Is(err, relaytransport.ErrProxyAddress) || errors.Is(err, relaytransport.ErrProxyNotConfigured) {
		return "上游代理连接阶段失败，请检查本节点代理设置和代理服务状态。"
	}
	if errors.Is(err, relayprotocol.ErrUnauthorized) {
		return "未连接或登录已过期，请重新登录。"
	}
	if errors.Is(err, relayprotocol.ErrUnavailable) {
		return "中转站暂时无法读取。"
	}
	if err == nil {
		return ""
	}
	return fmt.Sprint(err)
}
