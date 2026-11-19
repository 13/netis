package scan

import "sync"

// moveTracker tells a device that moved to another subnet from one that went
// down. Both are missed in the old subnet; only the moved one is seen
// somewhere else afterwards. So a miss leaves a strike holding the iface's
// sighting count, and a later miss in the same subnet finds the count
// advanced only if some sweep saw the iface in between. A device that is
// down is missed everywhere and its count stands still.
//
// Counts live in memory: a restart only costs one more miss before a moved
// device's old address is retired. The zero value is ready to use.
type moveTracker struct {
	mu      sync.Mutex
	seen    map[int64]uint64 // iface -> sightings by any sweep
	strikes map[strikeKey]uint64
}

type strikeKey struct{ iface, subnet int64 }

// sighted records that a sweep saw the iface.
func (m *moveTracker) sighted(iface int64) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.seen == nil {
		m.seen = make(map[int64]uint64)
	}
	m.seen[iface]++
}

// missed records a miss of the iface in subnet and reports whether it was
// seen elsewhere since its previous miss there: it has moved away. A miss
// that does not report a move leaves a strike for the next one.
func (m *moveTracker) missed(iface, subnet int64) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.strikes == nil {
		m.strikes = make(map[strikeKey]uint64)
	}
	k := strikeKey{iface, subnet}
	prev, struck := m.strikes[k]
	now := m.seen[iface]
	if struck && now > prev {
		delete(m.strikes, k)
		return true
	}
	m.strikes[k] = now
	return false
}

// present clears the iface's strike in subnet: it answered there.
func (m *moveTracker) present(iface, subnet int64) {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.strikes, strikeKey{iface, subnet})
}
