package relaygauge

import (
	"maps"
	"reflect"
	"slices"
)

// Compare the transaction's own changes against the node's original values.
// Never publish a fresh database row merely because it shared a query with
// the edited field. Callers use a private shallow copy of the generation.
type configMerge struct{ conflict bool }

// A full form carries unchanged fields too. Preserve their current SQL
// values, and reject stale edits before writing any dependent rows.
func editedField[T comparable](m *configMerge, original, current, input T) T {
	if input == original {
		return current
	}
	if original != current {
		m.conflict = true
	}
	return input
}

func mergeField[T any](m *configMerge, dst *T, before, after T) {
	if reflect.DeepEqual(before, after) {
		return
	}
	if !reflect.DeepEqual(*dst, before) {
		m.conflict = true
		return
	}
	*dst = after
}

func mergeEntries[K comparable, V any](m *configMerge, dst *map[K]V, before, after map[K]V) {
	merged := maps.Clone(*dst)
	for key, old := range before {
		v, ok := after[key]
		if ok && reflect.DeepEqual(old, v) {
			continue
		}
		if current, exists := merged[key]; !exists || !reflect.DeepEqual(old, current) {
			m.conflict = true
			return
		}
		if ok {
			merged[key] = v
		} else {
			delete(merged, key)
		}
	}
	for key, v := range after {
		if _, ok := before[key]; ok {
			continue
		}
		if _, exists := merged[key]; exists {
			m.conflict = true
			return
		}
		merged[key] = v
	}
	*dst = merged
}

func (c *nodeConfig) merge(scope configScope, b, a *nodeConfig) error {
	var m configMerge
	if scope&configRoutes != 0 {
		// The digest is the authorization. Damage to the optional encrypted
		// display copy must not prevent revocation of that exact authorization.
		if !slices.Equal(b.digest, a.digest) {
			mergeField(&m, &c.digest, b.digest, a.digest)
			c.clientSecret = a.clientSecret
		}
		mergeField(&m, &c.groupID, b.groupID, a.groupID)
		mergeEntries(&m, &c.channels, b.channels, a.channels)
	}
	if scope&configSettings != 0 {
		mergeField(&m, &c.auto, b.auto, a.auto)
		mergeField(&m, &c.quality, b.quality, a.quality)
		mergeField(&m, &c.fingerprint, b.fingerprint, a.fingerprint)
		mergeField(&m, &c.fingerprintCycle, b.fingerprintCycle, a.fingerprintCycle)
		mergeField(&m, &c.defaultModel, b.defaultModel, a.defaultModel)
		mergeField(&m, &c.reminders, b.reminders, a.reminders)
		mergeField(&m, &c.feishu, b.feishu, a.feishu)
		mergeEntries(&m, &c.notifications, b.notifications, a.notifications)
		c.proxyURL, c.timeouts = a.proxyURL, a.timeouts // node-specific
	}
	if scope&configNetwork != 0 {
		// Node-scoped tables have one owner, protected by the process lease.
		c.nodes, c.subscriptions, c.priceProxy, c.egress = a.nodes, a.subscriptions, a.priceProxy, a.egress
	}
	if scope&configEgress != 0 {
		c.egress = a.egress
	}
	if scope&configPrices != 0 {
		mergeEntries(&m, &c.prices, b.prices, a.prices)
	}
	if scope&configReviews != 0 {
		mergeEntries(&m, &c.judgments, b.judgments, a.judgments)
	}
	if scope&configStations != 0 {
		c.mergeStations(&m, b, a)
	}
	if m.conflict {
		return errConfigConflict
	}
	return nil
}

func groupOrder(st stationView) []int64 {
	ids := make([]int64, len(st.Groups))
	for i, g := range st.Groups {
		ids[i] = g.ID
	}
	return ids
}

func (c *nodeConfig) mergeStations(m *configMerge, b, a *nodeConfig) {
	mergeField(m, &c.phase, b.phase, a.phase)
	mergeEntries(m, &c.catalogs, b.catalogs, a.catalogs)
	mergeEntries(m, &c.endpoints, b.endpoints, a.endpoints)
	mergeEntries(m, &c.connections, b.connections, a.connections)
	mergeEntries(m, &c.quoteSites, b.quoteSites, a.quoteSites)
	// Group preferences are independent of the credential/catalog tuple.
	for id, old := range b.groups {
		updated, exists := a.groups[id]
		if !exists || reflect.DeepEqual(old, updated) {
			continue
		}
		local := c.groups[id]
		if local.stationID != old.stationID || c.stations[old.stationID].BaseURL != b.stations[old.stationID].BaseURL {
			m.conflict = true
			return
		}
		if old.active && updated.active {
			// Clear unchanged independent columns on both sides of the
			// transaction diff by substituting the node's own value.
			if old.Name == updated.Name {
				old.Name, updated.Name = local.Name, local.Name
			}
			if old.Multiplier == updated.Multiplier {
				old.Multiplier, updated.Multiplier = local.Multiplier, local.Multiplier
			}
			if old.Model == updated.Model {
				old.Model, updated.Model = local.Model, local.Model
			}
			if old.DefaultGenerationModel == updated.DefaultGenerationModel {
				old.DefaultGenerationModel, updated.DefaultGenerationModel = local.DefaultGenerationModel, local.DefaultGenerationModel
			}
			b.groups[id], a.groups[id] = old, updated
		}
	}
	mergeEntries(m, &c.groups, b.groups, a.groups)
	c.stations = maps.Clone(c.stations)
	for id, old := range b.stations {
		local, ok := c.stations[id]
		updated, exists := a.stations[id]
		if !exists {
			if !ok || !reflect.DeepEqual(local, old) {
				m.conflict = true
				return
			}
			delete(c.stations, id)
			continue
		}
		if reflect.DeepEqual(old, updated) {
			continue
		}
		if !ok {
			m.conflict = true
			return
		}
		mergeField(m, &local.Name, old.Name, updated.Name)
		mergeField(m, &local.BaseURL, old.BaseURL, updated.BaseURL)
		mergeField(m, &local.GenerationBaseURL, old.GenerationBaseURL, updated.GenerationBaseURL)
		mergeField(m, &local.Imported, old.Imported, updated.Imported)
		mergeField(m, &local.OfficialURL, old.OfficialURL, updated.OfficialURL)
		local.EgressMode, local.EgressNode, local.UseUpstreamProxy = updated.EgressMode, updated.EgressNode, updated.UseUpstreamProxy
		order := groupOrder(local)
		if !slices.Equal(groupOrder(old), groupOrder(updated)) {
			mergeField(m, &order, groupOrder(old), groupOrder(updated))
		}
		local.Groups = make([]groupView, len(order))
		for i, gid := range order {
			local.Groups[i] = c.groups[gid].groupView
		}
		if len(order) > 0 {
			local.Model = local.Groups[0].Model
		}
		c.stations[id] = local
	}
	for id, st := range a.stations {
		if _, exists := b.stations[id]; !exists {
			c.stations[id] = st
		}
	}
}
