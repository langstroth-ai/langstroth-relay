package relay

import (
	"sync"
	"sync/atomic"
)

// Change tracking for the memory store's snapshot.
//
// Every change to the memory store's state happens under the write side of
// one of its mutexes (s.mu, the tunnel's tmu, the contacts' cmu). These
// mutexes count their write acquisitions, so the sum of the counts moves
// whenever the state may have changed, and the periodic snapshot flush can
// skip the write when it hasn't. A write lock taken only to read counts too:
// that costs a redundant snapshot write, never a lost one.

// genRWMutex is a sync.RWMutex whose Lock also bumps a generation counter.
type genRWMutex struct {
	sync.RWMutex
	gen atomic.Uint64
}

func (m *genRWMutex) Lock() {
	m.RWMutex.Lock()
	m.gen.Add(1)
}

// genMutex is a sync.Mutex whose Lock also bumps a generation counter.
type genMutex struct {
	sync.Mutex
	gen atomic.Uint64
}

func (m *genMutex) Lock() {
	m.Mutex.Lock()
	m.gen.Add(1)
}

// stateGen returns a number that changes whenever the persisted state may
// have changed. Read it before building the snapshot: a change racing the
// build then shows as a newer generation, and the next flush writes again.
func (s *memoryStore) stateGen() uint64 {
	g := s.mu.gen.Load()
	if s.memTunnel != nil {
		g += s.memTunnel.tmu.gen.Load()
	}
	if s.memContacts != nil {
		g += s.memContacts.cmu.gen.Load()
	}
	return g
}
