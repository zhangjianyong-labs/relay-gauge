package routeprobe

import "time"

// Resolve is shared by preview, save and the scheduler. A zero snapshot is
// the balanced preset; preset names never trust numeric fields from clients.
func (b Budget) Resolve() (Budget, bool) {
	switch b.Preset {
	case "saving":
		return Budget{"saving", 10, 20, 4, 90}, true
	case "", "balanced":
		return Budget{"balanced", 5, 40, 6, 180}, true
	case "performance":
		return Budget{"performance", 3, 100, 12, 360}, true
	case "custom":
		return b, b.Minutes >= 1 && b.Minutes <= 1440 && b.Screen >= 2 && b.Screen <= 1000 && b.Formal >= 2 && b.Formal <= b.Screen && b.Catalog >= 1 && b.Catalog <= 10000
	}
	return Budget{}, false
}

type Estimate struct {
	Headers      int  `json:"headers"`
	Combinations int  `json:"combinations"`
	Requests     int  `json:"requests"`
	Optional     int  `json:"optional"`
	Insufficient bool `json:"insufficient"`
}

// Reserve complete triples for every selected route before admitting any
// optional group. A station with one possible route can still validate it.
func (b Budget) Preview(candidates, required, optional int) Estimate {
	p := Estimate{Headers: min(candidates, b.Screen) * 3}
	if candidates == 0 || required == 0 {
		return p
	}
	p.Combinations = min(candidates, b.Screen, b.Formal, b.Catalog/3/required)
	if p.Combinations < min(2, candidates) {
		p.Combinations = 0
		p.Insufficient = true
		return p
	}
	p.Optional = min(optional, b.Catalog/3/p.Combinations-required)
	p.Requests = 3 * p.Combinations * (required + p.Optional)
	return p
}

// A wakeup can advance Next, not the instance's accounting window. Reserve
// before starting I/O so even a lost worker cannot spend the same slots twice.
func (s *State) ReserveRegular(now time.Time) Budget {
	b, _ := s.Budget.Resolve()
	if s.RegularUntil <= now.UnixMilli() {
		s.RegularUntil = now.Add(b.Period()).UnixMilli()
		s.ScreenUsed, s.FormalUsed, s.CatalogUsed = 0, 0, 0
	}
	b.Screen = max(0, b.Screen-s.ScreenUsed)
	b.Formal = max(0, b.Formal-s.FormalUsed)
	b.Catalog = max(0, b.Catalog-s.CatalogUsed)
	s.ScreenUsed += b.Screen
	s.FormalUsed += b.Formal
	s.CatalogUsed += b.Catalog
	return b
}

func (s *State) SettleRegular(reserved Budget, used Coverage) {
	s.ScreenUsed -= max(0, reserved.Screen-used.Screened)
	s.FormalUsed -= max(0, reserved.Formal-used.Compared)
	s.CatalogUsed -= max(0, reserved.Catalog-used.Requests)
}
