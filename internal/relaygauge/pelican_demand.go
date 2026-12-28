package relaygauge

import "slices"

type pelicanDemand struct {
	detectionTarget
	Reasons []string `json:"reasons"`
}

func (s *store) pendingPelicanDemands() []pelicanDemand {
	c, err := s.currentConfig()
	if err != nil {
		return nil
	}
	var pending []pelicanDemand
	for k, d := range s.detections.waiting {
		if !k.fingerprint && d.current(c, k, s.detections.now()) {
			pending = append(pending, pelicanDemand{k.detectionTarget, slices.Clone(d.reasons)})
		}
	}
	return pending
}
