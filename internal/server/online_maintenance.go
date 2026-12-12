package server

import (
	"time"
)

func (m *onlineManager) appendInvalidationLocked(p *presence) {
	if p.closed {
		return
	}
	if len(p.events) > 0 {
		last := p.events[len(p.events)-1]
		if last.typ == "presence_changed" && last.seq > p.deliveredThrough {
			m.notifyLocked(p)
			return
		}
	}
	m.appendEventLocked(p, "presence_changed", []byte(`{}`))
}

func (m *onlineManager) invalidateFacilityLocked(facility, excludeID string) {
	for _, pres := range m.byFacility[facility] {
		if pres.closing || pres.id == excludeID {
			continue
		}
		m.appendInvalidationLocked(pres)
	}
}

// sweepLocked applies clock-driven expiry. It returns close work for
// sessions it newly marked closing; the caller dispatches that work
// after releasing the manager mutex.
func (m *onlineManager) sweepLocked(now time.Time) []closeWork {
	var works []closeWork
	for id, pres := range m.closedPresences {
		if now.After(pres.closedAt.Add(closedRetention)) {
			delete(m.closedPresences, id)
		}
	}
	for id, sess := range m.sessions {
		if sess.state == sessionClosed && now.After(sess.closedAt.Add(closedRetention)) {
			delete(m.sessions, id)
			for groupID, consumed := range m.consumedGroups {
				if consumed.sessionID == id {
					delete(m.consumedGroups, groupID)
				}
			}
		}
	}
	for _, grp := range m.groups {
		if !now.Before(grp.deadline) {
			m.disbandGroupLocked(grp)
		}
	}
	for _, sess := range m.sessions {
		if sess.state == sessionActive && sess.frontier != nil && sess.frontier.phase != frontierPhaseTerminal {
			ch := sess.frontier
			if !now.Before(ch.hardDeadline) || (ch.activeBattleID == "" && !now.Before(ch.progressDeadline)) {
				works = append(works, m.closeSessionLocked(sess, "session_timeout"))
				continue
			}
		}
		if sess.state == sessionActive && sess.reservation == nil && !now.Before(sess.idleDeadline) {
			works = append(works, m.closeSessionLocked(sess, "session_timeout"))
		}
	}
	// Collect first: expiry handling mutates the live maps.
	var expired []*presence
	for _, pres := range m.byPresence {
		if !pres.closing && !now.Before(pres.leaseDeadline) {
			expired = append(expired, pres)
		}
	}
	for _, pres := range expired {
		pres.closing = true
		pres.closeReason = "presence_expired"
		works = append(works, m.detachPresenceLocked(pres, now, "presence_expired")...)
		if pres.sessionID == "" {
			m.removePresenceLocked(pres, now)
		}
	}
	return works
}

// --- maintenance and invalidation ---

func (s *Server) onlineMaintenanceLoop() {
	ticker := time.NewTicker(5 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-s.rootCtx.Done():
			return
		case <-ticker.C:
			s.identityMu.Lock()
			m := s.online
			m.mu.Lock()
			works := m.sweepLocked(m.now())
			// Retry fenced reservations one bounded pass per tick.
			// Trade sessions are retried too, including browse-only
			// closes whose durable proof may not have landed yet.
			for _, sess := range m.sessions {
				if sess.state == sessionClosing && sess.reservation != nil {
					works = append(works, cloneCloseWork(closeWork{
						SessionID:   sess.id,
						Kind:        sess.contract.Kind,
						Reason:      reasonOr(sess.closeReason, "user_leave"),
						Reservation: sess.reservation,
					}))
				} else if sess.state == sessionClosing && sess.contract.Kind == "trade" {
					works = append(works, cloneCloseWork(closeWork{
						SessionID: sess.id,
						Kind:      sess.contract.Kind,
						Reason:    reasonOr(sess.closeReason, "user_leave"),
					}))
				}
			}
			m.mu.Unlock()
			s.dispatchCloseWorks(works)
			// Between bounded passes, honor shutdown promptly so the
			// maintenance join is not held by a stale tick: root
			// cancellation (checked here) ends the pass early.
			cleanupDone := func() bool {
				select {
				case <-s.rootCtx.Done():
					return true
				default:
					return false
				}
			}
			if !cleanupDone() {
				s.runBattleMaintenance()
			}
			if !cleanupDone() {
				s.runTradeExpiryPass()
			}
			if !cleanupDone() {
				s.runDurableCleanup()
			}
			s.identityMu.Unlock()
		}
	}
}

func reasonOr(reason *string, fallback string) string {
	if reason == nil {
		return fallback
	}
	return *reason
}

// invalidateAccountLocked closes the live presence bound to one
// account (optionally only one device) after a durable credential
// change. The caller holds identityMu; the returned work is
// dispatched outside the manager mutex but inside the gate.
func (s *Server) invalidateAccountLocked(accountID, deviceID string) []closeWork {
	m := s.online
	m.mu.Lock()
	defer m.mu.Unlock()
	works := m.sweepLocked(m.now())
	var targets []*presence
	for _, pres := range m.byPresence {
		if pres.accountID == accountID && (deviceID == "" || pres.deviceID == deviceID) && !pres.closing {
			targets = append(targets, pres)
		}
	}
	for _, pres := range targets {
		pres.closing = true
		pres.closeReason = "device_revoked"
		works = append(works, m.detachPresenceLocked(pres, m.now(), "device_revoked")...)
		if pres.sessionID == "" {
			m.removePresenceLocked(pres, m.now())
		}
	}
	return works
}
