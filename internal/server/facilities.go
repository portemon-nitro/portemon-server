package server

import (
	"context"
	"encoding/json/v2"
	"net/http"
	"sort"
	"strconv"
)

// participantWire is the public projection of one live presence.
// It contains no account, device, playthrough, or friend-code data.
type participantWire struct {
	ParticipantID string          `json:"participant_id"`
	PlazaSlot     *int            `json:"plaza_slot"`
	Profile       presenceProfile `json:"profile"`
	ReportRef     string          `json:"report_ref"`
	Status        string          `json:"status"`
	Advertisement advertisement   `json:"advertisement"`
	GroupID       *string         `json:"group_id"`
}

type participantListWire struct {
	Participants []participantWire `json:"participants"`
	NextAfter    *string           `json:"next_after"`
}

type friendRowWire struct {
	FriendCode  string           `json:"friend_code"`
	DisplayName string           `json:"display_name"`
	Participant *participantWire `json:"participant"`
}

type friendListWire struct {
	Friends   []friendRowWire `json:"friends"`
	NextAfter *string         `json:"next_after"`
}

type groupSummaryWire struct {
	GroupID     string          `json:"group_id"`
	Leader      participantWire `json:"leader"`
	Kind        string          `json:"kind"`
	Format      string          `json:"format"`
	MemberCount int             `json:"member_count"`
	Capacity    int             `json:"capacity"`
	Revision    string          `json:"revision"`
}

type groupListWire struct {
	Groups    []groupSummaryWire `json:"groups"`
	NextAfter *string            `json:"next_after"`
}

func normalizedAdvertisement(ad advertisement) advertisement {
	out := cloneAdvertisement(ad)
	if out.Capabilities == nil {
		out.Capabilities = map[string]string{}
	}
	if out.AcceptedRulesets == nil {
		out.AcceptedRulesets = []string{}
	}
	return out
}

// entitledGroupLocked decides whether the viewer may learn the
// target's group id: group members always may, and so may facility
// peers for a public group they can actually use (mutual-friend
// leader for the club, anyone in the Colosseum).
func (m *onlineManager) entitledGroupLocked(viewer, target *presence, viewerMutuals map[string]bool) bool {
	if target.groupID == "" {
		return false
	}
	grp, ok := m.groups[target.groupID]
	if !ok {
		return false
	}
	if viewer.id == target.id {
		return true
	}
	if grpSeatOf(grp, viewer.id) >= 0 {
		return true
	}
	if grp.visibility != "public" || viewer.facility != string(grp.facility) {
		return false
	}
	if grp.facility == facilityWifiClub {
		leader := grp.seats[0]
		return leader != nil && viewerMutuals[leader.accountID]
	}
	return true
}

func (m *onlineManager) participantViewLocked(viewer, target *presence, viewerMutuals map[string]bool) participantWire {
	view := participantWire{
		ParticipantID: target.id,
		Profile:       target.profile,
		ReportRef:     target.reportRef,
		Status:        m.statusOfLocked(target),
		Advertisement: normalizedAdvertisement(target.advertisement),
	}
	// plazaID is the plaza presence marker: a union_room presence
	// always holds a plaza, and slot 0 is a real slot only then.
	if target.facility == "union_room" && target.plazaID != "" {
		view.PlazaSlot = intPtr(target.plazaSlot)
	}
	if m.entitledGroupLocked(viewer, target, viewerMutuals) && target.groupID != "" {
		view.GroupID = strPtr(target.groupID)
	}
	return view
}

// visibleToLocked is the facility discovery policy for a direct
// target. Wi-Fi mutuality is decided by the caller from its SQL
// result; this only applies the in-memory facility rule.
func (m *onlineManager) visibleToLocked(viewer, target *presence) bool {
	if target.closing || target.closed {
		return false
	}
	switch viewer.facility {
	case "union_room":
		return target.facility == "union_room" && viewer.plazaID != "" && target.plazaID != "" &&
			viewer.plazaID == target.plazaID
	case "colosseum", "battle_frontier":
		return target.facility == viewer.facility
	case "wifi_club":
		return target.facility == "wifi_club"
	}
	return false
}

func parseOnlineLimit(r *http.Request) (int, *apiError) {
	values := r.URL.Query()
	if _, present := values["limit"]; !present {
		return 10, nil
	}
	parsed, ok := parseDecimalString(values.Get("limit"))
	if !ok || parsed < 1 || parsed > 20 {
		return 0, invalidRequest("limit must be between 1 and 20")
	}
	return int(parsed), nil
}

func parseUUIDCursor(r *http.Request) (string, *apiError) {
	values := r.URL.Query()
	if _, present := values["after"]; !present {
		return "", nil
	}
	after := values.Get("after")
	if !canonicalUUID(after) {
		return "", invalidRequest("after must be a canonical UUID")
	}
	return after, nil
}

// parseFriendCodeCursor validates the friends cursor, whose values
// are friend codes rather than UUIDs. An absent parameter means the
// first page; a present-but-empty or malformed value is refused.
// normalizeFriendCode uppercases its input, and stored friend codes
// are uppercase, so a normalized cursor compares correctly against
// the stored codes and round-trips through next_after.
func parseFriendCodeCursor(r *http.Request) (string, *apiError) {
	values := r.URL.Query()
	if _, present := values["after"]; !present {
		return "", nil
	}
	code, ok := normalizeFriendCode(values.Get("after"))
	if !ok {
		return "", invalidRequest("after must be a friend code")
	}
	return code, nil
}

// mutualAccountSet returns the mutual-friend rows for accountID
// together with their account IDs as a lookup set.
func (s *Server) mutualAccountSet(ctx context.Context, accountID string) (map[string]bool, []friendIdentity, error) {
	rows, err := s.mutualFriends(ctx, accountID)
	if err != nil {
		return nil, nil, err
	}
	set := make(map[string]bool, len(rows))
	for _, row := range rows {
		set[row.accountID] = true
	}
	return set, rows, nil
}

// pagePresencesLocked applies exclusive-cursor paging in lexical
// participant order, stopping before the shared response byte cap.
func (m *onlineManager) pageParticipantsLocked(viewer *presence, candidates []*presence, after string, limit int, mutuals map[string]bool) participantListWire {
	sorted := make([]*presence, len(candidates))
	copy(sorted, candidates)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i].id < sorted[j].id })
	out := participantListWire{Participants: []participantWire{}}
	total := 0
	remaining := false
	for _, candidate := range sorted {
		if after != "" && candidate.id <= after {
			continue
		}
		if len(out.Participants) >= limit {
			remaining = true
			break
		}
		view := m.participantViewLocked(viewer, candidate, mutuals)
		encoded, _ := json.Marshal(view)
		if len(out.Participants) > 0 && total+len(encoded) > maxPollPageBytes {
			remaining = true
			break
		}
		total += len(encoded)
		out.Participants = append(out.Participants, view)
	}
	if remaining && len(out.Participants) > 0 {
		out.NextAfter = strPtr(out.Participants[len(out.Participants)-1].ParticipantID)
	}
	return out
}

func (s *Server) listParticipants(w http.ResponseWriter, r *http.Request, presenceID string) {
	limit, limitErr := parseOnlineLimit(r)
	if limitErr != nil {
		s.writeError(w, r, limitErr)
		return
	}
	after, afterErr := parseUUIDCursor(r)
	if afterErr != nil {
		s.writeError(w, r, afterErr)
		return
	}
	unlock := s.lockIdentity()
	defer unlock()
	out := func() onlineOutcome {
		p, gateErr, retry := s.gateCheck(r, false)
		if gateErr != nil {
			return onlineOutcome{err: gateErr, retryAfter: retry}
		}
		m := s.online
		m.mu.Lock()
		works := m.sweepLocked(m.now())
		viewer := m.boundPresenceLocked(p, presenceID)
		if viewer == nil {
			m.mu.Unlock()
			s.dispatchCloseWorks(works)
			return onlineOutcome{err: notFoundError()}
		}
		if viewer.facility == "wifi_club" {
			m.mu.Unlock()
			s.dispatchCloseWorks(works)
			return onlineOutcome{err: conflictError("facility_mismatch", "the Wi-Fi Club has no public participant list")}
		}
		m.touchLocked(viewer, m.now())
		var candidates []*presence
		for _, candidate := range m.byPresence {
			if candidate.id == viewer.id || !m.visibleToLocked(viewer, candidate) {
				continue
			}
			candidates = append(candidates, candidate)
		}
		page := m.pageParticipantsLocked(viewer, candidates, after, limit, nil)
		m.mu.Unlock()
		s.dispatchCloseWorks(works)
		body, encErr := encodeOnline(page)
		if encErr != nil {
			return onlineOutcome{err: encErr}
		}
		return onlineOutcome{status: http.StatusOK, body: body}
	}()
	unlock()
	s.finishOnline(w, r, out)
}

func (s *Server) listOnlineFriends(w http.ResponseWriter, r *http.Request, presenceID string) {
	limit, limitErr := parseOnlineLimit(r)
	if limitErr != nil {
		s.writeError(w, r, limitErr)
		return
	}
	after, afterErr := parseFriendCodeCursor(r)
	if afterErr != nil {
		s.writeError(w, r, afterErr)
		return
	}
	unlock := s.lockIdentity()
	defer unlock()
	out := func() onlineOutcome {
		p, gateErr, retry := s.gateCheck(r, false)
		if gateErr != nil {
			return onlineOutcome{err: gateErr, retryAfter: retry}
		}
		m := s.online
		m.mu.Lock()
		works := m.sweepLocked(m.now())
		viewer := m.boundPresenceLocked(p, presenceID)
		if viewer == nil {
			m.mu.Unlock()
			s.dispatchCloseWorks(works)
			return onlineOutcome{err: notFoundError()}
		}
		if viewer.facility != "wifi_club" {
			m.mu.Unlock()
			s.dispatchCloseWorks(works)
			return onlineOutcome{err: conflictError("facility_mismatch", "the friend roster belongs to the Wi-Fi Club")}
		}
		m.mu.Unlock()
		s.dispatchCloseWorks(works)

		// The mutual set is durable SQL state, read under the gate
		// but outside the manager mutex; failure fails closed.
		mutualAccounts, mutuals, err := s.mutualAccountSet(r.Context(), p.accountID)
		if err != nil {
			return onlineOutcome{err: unavailableError()}
		}

		m.mu.Lock()
		works = m.sweepLocked(m.now())
		viewer = m.boundPresenceLocked(p, presenceID)
		if viewer == nil {
			m.mu.Unlock()
			s.dispatchCloseWorks(works)
			return onlineOutcome{err: notFoundError()}
		}
		m.touchLocked(viewer, m.now())
		page := friendListWire{Friends: []friendRowWire{}}
		// Empty-page envelopes are measured once, with and without a
		// reserved cursor (a twelve-symbol friend code, the fixed
		// length of every next_after this handler emits). A cursor is
		// reserved whenever further entries remain beyond the
		// candidate, so the maxOutcomeBodyLimit cap holds for the
		// final body including next_after; the first entry is always
		// accepted, matching history pagination.
		withCursor := page
		withCursor.NextAfter = strPtr("000000000000")
		accumulator := pageEntryAccumulator{envelopes: measurePageEnvelopes(page, withCursor)}
		remaining := false
		for idx, row := range mutuals {
			if after != "" && row.friendCode <= after {
				continue
			}
			if len(page.Friends) >= limit {
				remaining = true
				break
			}
			entry := friendRowWire{FriendCode: row.friendCode, DisplayName: row.displayName}
			if pid, online := m.byAccount[row.accountID]; online {
				if friendPres, live := m.byPresence[pid]; live && friendPres.facility == "wifi_club" && !friendPres.closing {
					view := m.participantViewLocked(viewer, friendPres, mutualAccounts)
					entry.Participant = &view
				}
			}
			entrySize := encodedEntrySize(entry)
			if !accumulator.accepts(entrySize, idx < len(mutuals)-1) {
				remaining = true
				break
			}
			page.Friends = append(page.Friends, entry)
			accumulator.add(entrySize)
		}
		if remaining && len(page.Friends) > 0 {
			page.NextAfter = strPtr(page.Friends[len(page.Friends)-1].FriendCode)
		}
		m.mu.Unlock()
		s.dispatchCloseWorks(works)
		body, encErr := encodeOnline(page)
		if encErr != nil {
			return onlineOutcome{err: encErr}
		}
		return onlineOutcome{status: http.StatusOK, body: body}
	}()
	unlock()
	s.finishOnline(w, r, out)
}

func (s *Server) listFacilityGroups(w http.ResponseWriter, r *http.Request, presenceID string) {
	limit, limitErr := parseOnlineLimit(r)
	if limitErr != nil {
		s.writeError(w, r, limitErr)
		return
	}
	after, afterErr := parseUUIDCursor(r)
	if afterErr != nil {
		s.writeError(w, r, afterErr)
		return
	}
	unlock := s.lockIdentity()
	defer unlock()
	out := func() onlineOutcome {
		p, gateErr, retry := s.gateCheck(r, false)
		if gateErr != nil {
			return onlineOutcome{err: gateErr, retryAfter: retry}
		}
		m := s.online
		m.mu.Lock()
		works := m.sweepLocked(m.now())
		viewer := m.boundPresenceLocked(p, presenceID)
		if viewer == nil {
			m.mu.Unlock()
			s.dispatchCloseWorks(works)
			return onlineOutcome{err: notFoundError()}
		}
		m.mu.Unlock()
		s.dispatchCloseWorks(works)

		var mutualAccounts map[string]bool
		if viewer.facility == "wifi_club" {
			set, _, err := s.mutualAccountSet(r.Context(), p.accountID)
			if err != nil {
				return onlineOutcome{err: unavailableError()}
			}
			mutualAccounts = set
		}

		m.mu.Lock()
		works = m.sweepLocked(m.now())
		viewer = m.boundPresenceLocked(p, presenceID)
		if viewer == nil {
			m.mu.Unlock()
			s.dispatchCloseWorks(works)
			return onlineOutcome{err: notFoundError()}
		}
		m.touchLocked(viewer, m.now())
		type facilityGroupCandidate struct {
			grp         *group
			leader      *presence
			memberCount int
		}
		var candidates []facilityGroupCandidate
		if viewer.facility != "union_room" {
			for _, grp := range m.groups {
				if string(grp.facility) != viewer.facility || grp.visibility != "public" {
					continue
				}
				memberCount := grpMemberCount(grp)
				if memberCount >= grp.capacity {
					continue
				}
				leader := grp.seats[0]
				if leader == nil || leader.closing {
					continue
				}
				if viewer.facility == "wifi_club" && !mutualAccounts[leader.accountID] {
					continue
				}
				candidates = append(candidates, facilityGroupCandidate{grp: grp, leader: leader, memberCount: memberCount})
			}
		}
		sort.Slice(candidates, func(i, j int) bool { return candidates[i].grp.id < candidates[j].grp.id })
		probed := make([]facilityGroupCandidate, 0, limit+1)
		for _, candidate := range candidates {
			if after != "" && candidate.grp.id <= after {
				continue
			}
			probed = append(probed, candidate)
			if len(probed) > limit {
				break
			}
		}
		remaining := len(probed) > limit
		if remaining {
			probed = probed[:limit]
		}
		page := groupListWire{Groups: []groupSummaryWire{}}
		for _, candidate := range probed {
			grp := candidate.grp
			page.Groups = append(page.Groups, groupSummaryWire{
				GroupID:     grp.id,
				Leader:      m.participantViewLocked(viewer, candidate.leader, mutualAccounts),
				Kind:        grp.kind,
				Format:      grp.format,
				MemberCount: candidate.memberCount,
				Capacity:    grp.capacity,
				Revision:    strconv.FormatInt(grp.revision, 10),
			})
		}
		if remaining && len(page.Groups) > 0 {
			page.NextAfter = strPtr(page.Groups[len(page.Groups)-1].GroupID)
		}
		m.mu.Unlock()
		s.dispatchCloseWorks(works)
		body, encErr := encodeOnline(page)
		if encErr != nil {
			return onlineOutcome{err: encErr}
		}
		return onlineOutcome{status: http.StatusOK, body: body}
	}()
	unlock()
	s.finishOnline(w, r, out)
}

type friendShareRequestWire struct {
	RecipientID *string `json:"recipient_id"`
}

func (s *Server) shareFriendCode(w http.ResponseWriter, r *http.Request, presenceID string) {
	rawBody, err := readRawBody(w, r, defaultBodyLimit)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	var req friendShareRequestWire
	if err := decodeJSONBytes(rawBody, &req); err != nil {
		s.writeError(w, r, err)
		return
	}
	if req.RecipientID == nil || !canonicalUUID(*req.RecipientID) {
		s.writeError(w, r, invalidRequest("recipient_id must be a canonical UUID"))
		return
	}
	unlock := s.lockIdentity()
	defer unlock()
	out := func() onlineOutcome {
		p, gateErr, retry := s.gateCheck(r, true)
		if gateErr != nil {
			return onlineOutcome{err: gateErr, retryAfter: retry}
		}
		if _, keyErr := onlineKey(r); keyErr != nil {
			return onlineOutcome{err: keyErr}
		}
		key, _ := onlineKey(r)
		allowed, shareRetry := s.limiter.allowKeysAt([]rateKey{
			{key: "friend-share:account:" + p.accountID, burst: 5, perMinute: 5},
		}, s.now())
		if !allowed {
			return onlineOutcome{err: rateLimitedError(), retryAfter: shareRetry}
		}
		m := s.online
		// The append runs inside the receipt owner: an exact
		// retry replays the stored reply and never publishes a
		// second friend_code_shared event.
		reply, receiptErr := m.withReceipt(p, http.MethodPost, r.URL.Path, key, rawBody, func() (onlineReply, error) {
			m.mu.Lock()
			works := m.sweepLocked(m.now())
			viewer := m.boundPresenceLocked(p, presenceID)
			recipient := m.byPresence[*req.RecipientID]
			if viewer == nil || recipient == nil || recipient.closing {
				m.mu.Unlock()
				s.dispatchCloseWorks(works)
				return onlineReply{}, notFoundError()
			}
			coSession := viewer.sessionID != "" && recipient.sessionID != "" &&
				viewer.sessionID == recipient.sessionID
			eligible := coSession || m.visibleToLocked(viewer, recipient)
			recipientAccount := recipient.accountID
			recipientFacility := recipient.facility
			m.mu.Unlock()
			s.dispatchCloseWorks(works)
			if !eligible {
				return onlineReply{}, notFoundError()
			}
			if viewer.facility == "wifi_club" && !coSession {
				mutualAccounts, _, err := s.mutualAccountSet(r.Context(), p.accountID)
				if err != nil {
					return onlineReply{}, unavailableError()
				}
				if !mutualAccounts[recipientAccount] || recipientFacility != "wifi_club" {
					return onlineReply{}, notFoundError()
				}
			}
			code, err := s.ownFriendCode(r.Context(), p.accountID)
			if err != nil {
				return onlineReply{}, unavailableError()
			}
			m.mu.Lock()
			works = m.sweepLocked(m.now())
			viewer = m.boundPresenceLocked(p, presenceID)
			recipient = m.byPresence[*req.RecipientID]
			if viewer == nil || recipient == nil || recipient.closing {
				m.mu.Unlock()
				s.dispatchCloseWorks(works)
				return onlineReply{}, notFoundError()
			}
			m.touchLocked(viewer, m.now())
			payload, encErr := encodeOnline(struct {
				FromParticipantID string `json:"from_participant_id"`
				FriendCode        string `json:"friend_code"`
			}{FromParticipantID: viewer.id, FriendCode: code})
			if encErr != nil {
				m.mu.Unlock()
				s.dispatchCloseWorks(works)
				return onlineReply{}, encErr
			}
			m.appendEventLocked(recipient, "friend_code_shared", payload)
			m.mu.Unlock()
			s.dispatchCloseWorks(works)
			return onlineReply{status: http.StatusNoContent, body: []byte{}}, nil
		})
		if receiptErr != nil {
			return onlineOutcome{err: receiptErr}
		}
		return onlineOutcome{status: reply.status, body: reply.body}
	}()
	unlock()
	s.finishOnline(w, r, out)
}

// invalidateFriendPairLocked applies one durable friend-edge change
// to live Wi-Fi state. The caller holds identityMu; returned work
// is dispatched outside the manager mutex.
func (s *Server) invalidateFriendPairLocked(accountA, accountB string, gained bool) []closeWork {
	m := s.online
	m.mu.Lock()
	defer m.mu.Unlock()
	works := m.sweepLocked(m.now())
	accountOf := func(pres *presence) string {
		if pres == nil {
			return ""
		}
		return pres.accountID
	}
	pair := func(first, second string) bool {
		return (first == accountA && second == accountB) || (first == accountB && second == accountA)
	}
	if !gained {
		// Cancel pending Wi-Fi requests between the pair.
		for _, affected := range m.cancelRequestsWhereLocked(func(req *invitation) bool {
			grp, ok := m.groups[req.groupID]
			if !ok || grp.facility != facilityWifiClub {
				return false
			}
			return pair(accountOf(m.byPresence[req.fromID]), accountOf(m.byPresence[req.toID]))
		}) {
			if other := m.byPresence[affected]; other != nil {
				m.appendInvalidationLocked(other)
			}
		}
		// Remove the non-leader member of a shared Wi-Fi group.
		for _, grp := range m.groups {
			if grp.facility != facilityWifiClub {
				continue
			}
			accounts := map[string]bool{}
			for _, seat := range grp.seats {
				if seat != nil {
					accounts[seat.accountID] = true
				}
			}
			if !accounts[accountA] || !accounts[accountB] {
				continue
			}
			for _, seat := range grp.seats[1:] {
				if seat != nil && (seat.accountID == accountA || seat.accountID == accountB) {
					m.removeMemberLocked(grp, seat)
					m.appendInvalidationLocked(seat)
					break
				}
			}
		}
		// Close shared Wi-Fi sessions through normal cleanup.
		for _, sess := range m.sessions {
			if sess.state != sessionActive || sess.contract.Facility != "wifi_club" {
				continue
			}
			accounts := map[string]bool{}
			for _, member := range sess.bindings {
				accounts[member.AccountID] = true
			}
			if accounts[accountA] && accounts[accountB] {
				works = append(works, m.closeSessionLocked(sess, "friend_removed"))
			}
		}
	}
	for _, pres := range m.byPresence {
		if (pres.accountID == accountA || pres.accountID == accountB) && pres.facility == "wifi_club" && !pres.closing {
			m.appendInvalidationLocked(pres)
		}
	}
	return works
}
