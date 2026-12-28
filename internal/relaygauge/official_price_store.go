package relaygauge

import (
	"crypto/rand"
	"fmt"
	"time"
)

type modelPrice struct {
	Model       string     `json:"model"`
	Active      *priceRate `json:"active"`
	Version     string     `json:"version"`
	Kind        string     `json:"kind"`
	ObservedAt  string     `json:"observed_at"`
	EnabledAt   string     `json:"enabled_at"`
	FirstAt     string     `json:"first_at"`
	CheckedAt   string     `json:"checked_at"`
	Candidate   *priceRate `json:"candidate"`
	CandidateID string     `json:"candidate_id"`
	Status      string     `json:"status"`
	Rejected    *priceRate `json:"rejected,omitempty"`
	Missing     int        `json:"missing"`
	Backfilled  int        `json:"backfilled"`
}
type priceChange struct {
	Model      string     `json:"model"`
	Price      *priceRate `json:"price"`
	Previous   *priceRate `json:"previous"`
	Event      string     `json:"event"`
	Version    string     `json:"version"`
	At         string     `json:"at"`
	Backfilled int        `json:"backfilled"`
}

func priceID() string { var b [12]byte; rand.Read(b[:]); return fmt.Sprintf("%x", b) }
func (p *modelPrice) activate(rate *priceRate, kind, id, at string) priceChange {
	change := priceChange{Model: p.Model, Previous: p.Active, Price: rate, Version: id, At: at, Event: kind}
	if p.Active == nil {
		p.FirstAt = at
	}
	p.Active, p.Version, p.Kind, p.EnabledAt, p.ObservedAt = rate, id, kind, at, p.CheckedAt
	p.Status, p.Candidate, p.CandidateID, p.Rejected = "active", nil, "", nil
	return change
}
func (p *modelPrice) observe(rate *priceRate, at string) (changes []priceChange) {
	p.CheckedAt = at
	if p.Active == nil {
		return []priceChange{p.activate(rate, "enabled", priceID(), at)}
	}
	// Old snapshots predate cache tracking. Populate absent metadata without changing billable rates.
	if p.Kind == "seed" && rate != nil && p.Active.Cached == "" && p.Active.LongCached == "" {
		enriched := *p.Active
		enriched.Cached, enriched.LongCached = rate.Cached, rate.LongCached
		if enriched == *rate {
			p.Active = rate
		}
	}
	if p.Candidate != nil {
		if rate != nil && *rate == *p.Candidate {
			return
		}
		changes = append(changes, priceChange{Model: p.Model, Price: p.Candidate, Previous: p.Active, Event: "superseded", Version: p.CandidateID, At: at})
		p.Candidate, p.CandidateID = nil, ""
	}
	switch {
	case rate == nil:
		p.Status = "absent"
	case *rate == *p.Active:
		p.Status = "active"
		p.Rejected = nil
	case p.Rejected != nil && *rate == *p.Rejected:
		p.Status = "rejected"
	default:
		p.Rejected = nil
		p.Status, p.Candidate, p.CandidateID = "pending", rate, priceID()
		changes = append(changes, priceChange{Model: p.Model, Price: rate, Previous: p.Active, Version: p.CandidateID, Event: "pending", At: at})
	}
	return
}
func (p *modelPrice) decide(id string, confirm bool, at string) (priceChange, error) {
	if id == "" || p.CandidateID != id || p.Candidate == nil {
		return priceChange{}, validationError("报价已变化或已处理，请刷新后再试。")
	}
	if confirm {
		return p.activate(p.Candidate, "confirmed", id, at), nil
	}
	p.Rejected, p.Status, p.Candidate, p.CandidateID = p.Candidate, "rejected", nil, ""
	return priceChange{Model: p.Model, Price: p.Rejected, Previous: p.Active, Version: id, Event: "rejected", At: at}, nil
}

func priceTime(t time.Time) string { return t.UTC().Format(time.RFC3339Nano) }
