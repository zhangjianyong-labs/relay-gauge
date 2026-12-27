package relaygauge

import "time"

// finishProbe checks mode, sequence, version and fingerprint under lock before
// publishing. Never reuse a recovery score as part of a normal comparison.
func (s *store) finishEmergency(e *siteEgress, j *probeJob, result probeResult, now time.Time) {
	e.SettleEmergency(j.limit, result.coverage.Requests, now)
	e.ApplyEmergency(now, j.recovery, j.paused, result.recovered, result.routes, result.health)
}
