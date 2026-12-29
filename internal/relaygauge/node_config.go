package relaygauge

import (
	"context"
	"crypto/rand"
	"database/sql"
	"errors"
	"maps"
	"reflect"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"relaygauge/internal/proxysub"
)

// Readers retain a single immutable generation. Only the publisher waits for
// MySQL; neither readers nor callbacks should mutate published maps or slices.
type configPublisher struct {
	mu      sync.Mutex
	current atomic.Pointer[nodeConfig]
}

type configStatus struct {
	Node     string `json:"node"`
	LastSync string `json:"last_sync"`
	Error    string `json:"error,omitempty"`
	Pending  bool   `json:"pending,omitempty"`
}

type nodeCatalog struct {
	models    []string
	observed  int64
	confirmed bool
}

type nodeConfig struct {
	release                fingerprintReleaseControl
	catalogRevision        int64
	catalogs               map[[2]int64]nodeCatalog
	status                 configStatus
	revision               int64
	stations               map[int64]stationView
	groups                 map[int64]nodeGroup
	endpoints              map[int64][]stationEndpoint
	connections            map[int64]relayConnection
	quoteSites             map[int64]quoteSite
	phase                  string
	egress                 map[int64]siteEgress
	nodes                  map[string]*proxysub.Node
	subscriptions          map[int64]proxySubscriptionView
	priceProxy             priceProxyView
	priceSchedule          priceSchedule
	dailyTime              string
	digest, clientSecret   []byte
	groupID                int64
	channels               map[string][]int64
	prices                 map[string]*modelPrice
	fpProgress             map[detectionTarget]fingerprintProgress
	closures               map[qualityKey]qualityClosure
	qualityWrite           *qualityWrite
	fpWrite                *fingerprintWrite
	judgments              map[qualityKey]detectionConclusion
	fingerprint            fingerprintPolicy
	fingerprintCycle       int64
	auto                   autoPelicanSettings
	timeouts               detectionTimeoutSettings
	defaultModel, proxyURL string
	reminders              reviewReminderSettings
	notifications          map[string]notificationSubscription
	feishu                 feishuRobot
}

type nodeGroup struct {
	identity        []byte
	quoteExact      sql.NullString
	staleEndpointID int64
	groupView
	stationID                       int64
	key                             string
	credential                      [32]byte
	fingerprintSeal                 []byte // only for the existing evidence identity, never exposed
	connectionID                    int64
	remoteID, remoteKeyID, provider string
	active, stableID                bool
	qualityAlias                    []byte
	quote                           sql.NullFloat64
	quoteAt                         string
}

type configScope uint8

const (
	configStations configScope = 1 << iota
	configRoutes
	configNetwork
	configPrices
	configSettings
	configReviews
	configEgress
	configAll = configStations | configRoutes | configNetwork | configPrices | configSettings | configReviews
)

const (
	errConfigConflict = validationError("配置或关联条件已更改，请先同步配置后重试。")
	errConfigPending  = validationError("配置提交结果待核实，已暂停敏感发送，请先同步配置。")
)

func (s *store) currentConfig() (*nodeConfig, error) {
	c := s.config.current.Load()
	if c == nil || s.ctx == nil || s.ctx.Err() != nil || s.guard != nil && s.guard.ctx.Err() != nil {
		return nil, errStoreUnavailable
	}
	if c.status.Pending {
		return nil, errConfigPending
	}
	return c, nil
}

func (s *store) configView() (any, error) {
	s.probes.mu.Lock()
	defer s.probes.mu.Unlock()
	c, err := s.currentConfig()
	if errors.Is(err, errConfigPending) {
		c = s.config.current.Load()
	} else if err != nil {
		return nil, err
	}
	stations := make([]stationView, 0, len(c.stations))
	for _, id := range slices.Sorted(maps.Keys(c.stations)) {
		station := c.stations[id]
		if site := s.probes.sites[id]; site != nil {
			station.EgressMode, station.EgressNode, station.UseUpstreamProxy = site.Mode, "", false
			if n := c.nodes[site.Current]; n != nil {
				station.EgressNode, station.UseUpstreamProxy = n.Name, true
			}
		}
		stations = append(stations, station)
	}
	return map[string]any{"stations": stations, "prompt": fixedPrompt, "config": c.catalogRevision, "node_config": c.status}, nil
}

func (s *store) syncConfig(parent context.Context) error {
	s.config.mu.Lock()
	defer s.config.mu.Unlock()
	previous := s.config.current.Load()
	next := &nodeConfig{}
	var settled *fingerprintWrite
	err := s.withConnection(func(ctx context.Context, conn *sql.Conn) error {
		ctx, cancel := context.WithCancel(ctx)
		defer cancel()
		stop := context.AfterFunc(parent, cancel)
		defer stop()
		if previous != nil && previous.status.Pending {
			if _, err := configWitness(ctx, conn); err != nil {
				return err
			}
		}
		tx, err := conn.BeginTx(ctx, &sql.TxOptions{ReadOnly: true, Isolation: sql.LevelRepeatableRead})
		if err != nil {
			return err
		}
		defer tx.Rollback()
		if s.target.DatabaseID != "" {
			if err := s.checkWorkbenchSession(ctx, tx, nil); err != nil {
				return err
			}
		}
		if err = s.readConfig(ctx, tx, next, configAll); err != nil {
			return err
		}
		if previous != nil {
			next.fpProgress = previous.fpProgress
		}
		if err = next.loadClosures(ctx, tx, previous); err != nil {
			return err
		}
		if previous != nil && previous.fpWrite != nil {
			w := previous.fpWrite
			committed, err := w.committed(ctx, tx, s)
			if err != nil {
				return err
			}
			if committed {
				next.fpProgress = maps.Clone(next.fpProgress)
				if next.fpProgress == nil {
					next.fpProgress = make(map[detectionTarget]fingerprintProgress)
				}
				next.fpProgress[w.target] = w.progress
				settled = w
			}
		}
		if err = next.release.load(ctx, tx); err != nil {
			return err
		}
		if next.clientSecret != nil {
			key, err := s.openRelayValue("codex-client-key", next.digest, next.clientSecret)
			if err != nil || checkCodexKey(string(key), next.digest) != nil {
				return errConfigConflict
			}
		}
		if err = next.validate(); err != nil {
			return err
		}
		if err = parent.Err(); err != nil {
			return err
		}
		return tx.Commit()
	})
	if err != nil {
		const failed = validationError("配置加载失败，请检查数据库连接、配置关联和凭据。")
		if previous == nil {
			return failed
		}
		old := *previous
		old.status.Error = failed.Error()
		s.config.current.Store(&old)
		return failed
	}
	next.status = configStatus{Node: s.node, LastSync: time.Now().UTC().Format(time.RFC3339Nano)}
	if next.status.Node == "" {
		next.status.Node = shortNodeID(s.nodeID)
	}
	if previous != nil {
		next.revision = previous.revision + 1
		next.catalogRevision = previous.catalogRevision + 1
	}
	s.publishConfigWithFingerprintControl(previous, next)
	if settled != nil {
		s.observeFingerprintDecision(*settled)
	}
	s.wakePrices()
	signalBackground(s.rankingWake)
	if previous != nil {
		s.retireEndpoints(previous, next)
		signalBackground(s.proxyWake)
		signalBackground(s.autoWake)
		s.probes.invalidate(true)
		s.wakeScheduler()
		s.signalPublishedConfig(previous, next)
	}
	return nil
}

// Publish a restriction and stop affected work under the same lock as
// admission and terminal decisions. Even a subsequent resume must not restart
// a frozen round. Never wait for the queue while holding a database connection.
func (s *store) publishConfigWithFingerprintControl(previous, next *nodeConfig) {
	if previous != nil && previous.notifications["feishu"].Enabled && !next.notifications["feishu"].Enabled {
		s.feishu.disabledAt.Store(next.revision)
	}
	if previous != nil && (previous.reminders != next.reminders || previous.status.Pending) {
		defer s.reviews.reschedule(next.reminders.Enabled)
	}
	if previous != nil && (previous.fingerprintCycle != next.fingerprintCycle || previous.fingerprint.ConfidencePercent != next.fingerprint.ConfidencePercent || previous.fingerprint.MismatchThreshold != next.fingerprint.MismatchThreshold) {
		next.fpProgress = nil
	} else if previous != nil && previous.fingerprint.WindowHours != next.fingerprint.WindowHours {
		next.fpProgress = maps.Clone(next.fpProgress)
		now := time.Now().UnixMilli()
		for t, v := range next.fpProgress {
			v.expire(previous.fingerprint, now)
			v.expire(next.fingerprint, now)
			next.fpProgress[t] = v
		}
	}
	if previous == nil || previous.release.enabled == next.release.enabled && maps.Equal(previous.release.revoked, next.release.revoked) {
		s.publishConfig(next)
		return
	}
	s.queueMu.Lock()
	defer s.queueMu.Unlock()
	s.publishConfig(next)
	for _, task := range s.fingerprintPending {
		if err := next.release.check(task.Package); err != nil {
			s.stopFingerprintLocked(task, err.Error())
		}
	}
}

// Take the config writer row before any business locks. It orders writers on
// different nodes *before* the first consistent read. The nonce also provides
// a commit witness if the server's COMMIT response is lost.
func (s *store) configTransaction(parent context.Context, scope configScope, action func(context.Context, *sql.Tx) error) error {
	return s.editConfig(parent, scope, func(ctx context.Context, tx *sql.Tx, _, _ *nodeConfig) error { return action(ctx, tx) })
}

func (s *store) editConfig(parent context.Context, scope configScope, action func(context.Context, *sql.Tx, *nodeConfig, *nodeConfig) error) error {
	return s.commitConfig(parent, func(ctx context.Context, tx *sql.Tx, next *nodeConfig) error {
		var before, after nodeConfig
		if err := s.readConfig(ctx, tx, &before, scope&^(configNetwork|configEgress)); err != nil {
			return err
		}
		if err := action(ctx, tx, next, &before); err != nil {
			return err
		}
		if err := s.readConfig(ctx, tx, &after, scope); err != nil {
			return err
		}
		return next.merge(scope, &before, &after)
	})
}

func (s *store) commitConfig(parent context.Context, apply func(context.Context, *sql.Tx, *nodeConfig) error) error {
	s.config.mu.Lock()
	defer s.config.mu.Unlock()
	current, err := s.currentConfig()
	if err != nil {
		return err
	}
	next := *current
	var ready bool
	var witness [16]byte
	rand.Read(witness[:])
	err = s.relayStationTransaction(parent, func(ctx context.Context, tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, "INSERT INTO config_commit(id,stamp) VALUES(1,?) ON DUPLICATE KEY UPDATE stamp=VALUES(stamp)", witness[:]); err != nil {
			return err
		}
		if err := apply(ctx, tx, &next); err != nil {
			return err
		}
		if err := next.validate(); err != nil {
			return err
		}
		ready = true
		return nil
	})
	if err != nil {
		if !ready {
			return err
		}
		if !s.confirmConfig(witness, next.fpWrite) {
			old := *current
			old.qualityWrite = next.qualityWrite
			old.fpWrite = next.fpWrite
			old.status.Pending = true
			old.status.Error = errConfigPending.Error()
			s.config.current.Store(&old)
			s.signalWorkbench()
			return errConfigPending
		}
	}
	settled := next.fpWrite
	next.fpWrite = nil
	next.qualityWrite = nil
	next.revision++
	if !reflect.DeepEqual(current.stations, next.stations) {
		next.catalogRevision++
	}
	s.publishConfigWithFingerprintControl(current, &next)
	if settled != nil {
		s.observeFingerprintDecision(*settled)
	}
	s.retireEndpoints(current, &next)
	s.signalPublishedConfig(current, &next)
	return nil
}

// The price list also changes without a check or backfill (e.g. reject).
// Publish the topic with the existing config wake, after the new view is live.
func (s *store) signalPublishedConfig(previous, next *nodeConfig) {
	if previous.priceSchedule != next.priceSchedule || previous.priceProxy != next.priceProxy ||
		!reflect.DeepEqual(previous.prices, next.prices) {
		s.workbench.advance(&s.workbench.prices)
		return
	}
	s.signalWorkbench()
}

func (s *store) confirmConfig(stamp [16]byte, fp *fingerprintWrite) bool {
	ctx, cancel := context.WithTimeout(context.Background(), storeTimeout)
	defer cancel()
	conn, err := s.db.Conn(ctx)
	if err != nil {
		return false
	}
	defer conn.Close()
	if s.checkWorkbenchSession(ctx, conn, nil) != nil {
		return false
	}
	saved, err := configWitness(ctx, conn)
	if err != nil {
		return false
	}
	if fp != nil {
		committed, err := fp.committed(ctx, conn, s)
		return err == nil && committed
	}
	return slices.Equal(saved, stamp[:])
}

func configWitness(ctx context.Context, conn *sql.Conn) ([]byte, error) {
	var saved []byte
	err := conn.QueryRowContext(ctx, "SELECT stamp FROM config_commit WHERE id=1 FOR SHARE").Scan(&saved)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return saved, err
}

// A session already in flight must not survive replacement of its binding.
func (s *store) retireEndpoints(old, next *nodeConfig) {
	for station, eps := range old.endpoints {
		if reflect.DeepEqual(eps, next.endpoints[station]) {
			continue
		}
		for _, ep := range eps {
			if !slices.ContainsFunc(next.endpoints[station], func(current stationEndpoint) bool {
				return ep.ID == current.ID && ep.AccountID == current.AccountID && ep.ConnectionID == current.ConnectionID && ep.BaseURL == current.BaseURL && ep.Authorized == current.Authorized && ep.Enabled == current.Enabled && ep.Verified == current.Verified && ep.ProbeAllowed == current.ProbeAllowed
			}) {
				s.cancelEndpointTasks(ep.ID)
			}
		}
	}
}
