package server

import (
	"log"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/kaenova/http-tunnels/internal/protocol"
)

// TunnelSessionStore groups live connections by domain for request routing.
type TunnelSessionStore struct {
	mu    sync.RWMutex
	pools map[string]*tunnelPool
}

type tunnelPool struct {
	sessions []*TunnelSession
	next     int // index of the next round-robin candidate
}

func NewTunnelSessionStore() *TunnelSessionStore {
	return &TunnelSessionStore{pools: make(map[string]*tunnelPool)}
}

func (s *TunnelSessionStore) Add(session *TunnelSession) {
	s.mu.Lock()
	defer s.mu.Unlock()
	pool := s.pools[session.Domain]
	if pool == nil {
		pool = &tunnelPool{}
		s.pools[session.Domain] = pool
	}
	pool.sessions = append(pool.sessions, session)
}

// Remove removes only this connection, leaving other members of the domain active.
func (s *TunnelSessionStore) Remove(session *TunnelSession) {
	s.mu.Lock()
	defer s.mu.Unlock()
	pool := s.pools[session.Domain]
	if pool == nil {
		return
	}
	for i, candidate := range pool.sessions {
		if candidate != session {
			continue
		}
		pool.sessions = slices.Delete(pool.sessions, i, i+1)
		if len(pool.sessions) == 0 {
			delete(s.pools, session.Domain)
			return
		}
		if i < pool.next {
			pool.next--
		}
		pool.next %= len(pool.sessions)
		return
	}
}

// RemoveTunnel detaches all connections belonging to a deleted tunnel record.
func (s *TunnelSessionStore) RemoveTunnel(tunnelID string) []*TunnelSession {
	s.mu.Lock()
	defer s.mu.Unlock()
	for domain, pool := range s.pools {
		if pool.sessions[0].TunnelID == tunnelID {
			delete(s.pools, domain)
			return pool.sessions
		}
	}
	return nil
}

// matchPool prefers the exact host, then the closest parent domain. Caller holds mu.
func (s *TunnelSessionStore) matchPool(host string) *tunnelPool {
	for host != "" {
		if pool := s.pools[host]; pool != nil {
			for _, session := range pool.sessions {
				if !session.isClosed() {
					return pool
				}
			}
		}
		_, host, _ = strings.Cut(host, ".")
	}
	return nil
}

func (s *TunnelSessionStore) HasHost(host string) bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.matchPool(host) != nil
}

// Reserve selects and reserves a slot together so concurrent requests cannot
// exceed a connection's limit. A nil session with found=true means the pool is full.
func (s *TunnelSessionStore) Reserve(host string) (session *TunnelSession, found bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	pool := s.matchPool(host)
	if pool == nil {
		return nil, false
	}
	for offset := range pool.sessions {
		i := (pool.next + offset) % len(pool.sessions)
		candidate := pool.sessions[i]
		if !candidate.isClosed() && candidate.canAcceptRequest() {
			candidate.activeCount.Add(1)
			pool.next = (i + 1) % len(pool.sessions)
			return candidate, true
		}
	}
	return nil, true
}

func (s *TunnelSessionStore) ActiveTunnelIDs() []string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	ids := make([]string, 0, len(s.pools))
	for _, pool := range s.pools {
		for _, session := range pool.sessions {
			if !session.isClosed() {
				ids = append(ids, session.TunnelID)
				break
			}
		}
	}
	return ids
}

// HasLiveSession tests the exact domain without falling back to a parent.
func (s *TunnelSessionStore) HasLiveSession(domain string) bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if pool := s.pools[domain]; pool != nil {
		for _, session := range pool.sessions {
			if !session.isClosed() {
				return true
			}
		}
	}
	return false
}

func (s *TunnelSessionStore) Count() int {
	s.mu.RLock()
	defer s.mu.RUnlock()
	count := 0
	for _, pool := range s.pools {
		for _, session := range pool.sessions {
			if !session.isClosed() {
				count++
			}
		}
	}
	return count
}

func (s *TunnelSessionStore) ActiveRequestCount() int {
	s.mu.RLock()
	defer s.mu.RUnlock()
	total := 0
	for _, pool := range s.pools {
		for _, session := range pool.sessions {
			if !session.isClosed() {
				total += int(session.activeCount.Load())
			}
		}
	}
	return total
}

type TunnelSession struct {
	TunnelID      string
	Domain        string
	Conn          *protocol.Connection
	MaxConcurrent int
	activeCount   atomic.Int64

	outbound  *protocol.FrameScheduler
	done      chan struct{}
	closeOnce sync.Once

	activityMu   sync.Mutex
	lastActivity time.Time
	awaitingPong bool
	pingSentAt   time.Time
}

func NewTunnelSession(tunnelID, domain string, conn *protocol.Connection, maxConcurrent int) *TunnelSession {
	return &TunnelSession{
		TunnelID:      tunnelID,
		Domain:        domain,
		Conn:          conn,
		MaxConcurrent: maxConcurrent,
		outbound:      protocol.NewFrameScheduler(protocol.DefaultPerRequestFrameQueue),
		done:          make(chan struct{}),
		lastActivity:  time.Now(),
	}
}

func (s *TunnelSession) Start() {
	go s.writeLoop()
	go s.heartbeatLoop()
}

func (s *TunnelSession) Enqueue(frame *protocol.Frame) error {
	if frame == nil {
		return nil
	}
	if frame.GetRequestId() == "" {
		return s.outbound.EnqueueControl(frame)
	}
	return s.outbound.Enqueue(frame)
}

func (s *TunnelSession) Close() error {
	var err error
	s.closeOnce.Do(func() {
		close(s.done)
		s.outbound.Close()
		err = s.Conn.Close()
	})
	return err
}

func (s *TunnelSession) Done() <-chan struct{} {
	return s.done
}

func (s *TunnelSession) isClosed() bool {
	select {
	case <-s.done:
		return true
	default:
		return false
	}
}

func (s *TunnelSession) canAcceptRequest() bool {
	return s.MaxConcurrent <= 0 || s.activeCount.Load() < int64(s.MaxConcurrent)
}

// Release frees the slot reserved for a request on this session.
func (s *TunnelSession) Release() {
	s.activeCount.Add(-1)
}

func (s *TunnelSession) MarkActivity() {
	s.activityMu.Lock()
	defer s.activityMu.Unlock()
	s.lastActivity = time.Now()
}

func (s *TunnelSession) AckPong() {
	s.activityMu.Lock()
	defer s.activityMu.Unlock()
	s.awaitingPong = false
}

func (s *TunnelSession) shouldPing() bool {
	s.activityMu.Lock()
	defer s.activityMu.Unlock()
	return !s.awaitingPong && time.Since(s.lastActivity) >= protocol.DefaultPingPeriod
}

func (s *TunnelSession) notePingSent() {
	s.activityMu.Lock()
	defer s.activityMu.Unlock()
	s.awaitingPong = true
	s.pingSentAt = time.Now()
}

func (s *TunnelSession) shouldCloseForMissedPong() bool {
	s.activityMu.Lock()
	defer s.activityMu.Unlock()
	return s.awaitingPong && time.Since(s.pingSentAt) > protocol.DefaultPongWait
}

func (s *TunnelSession) writeLoop() {
	for {
		frame, err := s.outbound.Next()
		if err != nil {
			return
		}
		if err := s.Conn.Send(frame); err != nil {
			log.Printf("Tunnel websocket write failed: domain=%s tunnel_id=%s err=%v", s.Domain, s.TunnelID, err)
			s.Close()
			return
		}
		s.MarkActivity()
	}
}

func (s *TunnelSession) heartbeatLoop() {
	ticker := time.NewTicker(protocol.DefaultPingPeriod / 2)
	defer ticker.Stop()
	for {
		select {
		case <-s.done:
			return
		case <-ticker.C:
			if s.shouldCloseForMissedPong() {
				log.Printf("Tunnel websocket heartbeat timed out: domain=%s tunnel_id=%s", s.Domain, s.TunnelID)
				s.Close()
				return
			}
			if s.shouldPing() {
				s.notePingSent()
				if err := s.outbound.EnqueueControl(&protocol.Frame{Type: protocol.FrameType_PING}); err != nil {
					s.Close()
					return
				}
			}
		}
	}
}
