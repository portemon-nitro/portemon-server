package server

import (
	"context"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/portemon-nitro/portemon-server/internal/store"
	"github.com/portemon-nitro/portemon-server/internal/uuid"
)

type contextKey string

const requestIDKey contextKey = "request_id"

// protocolVersion is the only numeric wire counter in the core envelope;
// growing counters elsewhere are decimal strings.
const protocolVersion = 1

type errorBody struct {
	Code      string            `json:"code"`
	Message   string            `json:"message"`
	Retryable bool              `json:"retryable"`
	RequestID string            `json:"request_id"`
	Details   map[string]string `json:"details"`
}

type errorEnvelope struct {
	Error errorBody `json:"error"`
}

type statusResponse struct {
	Status string `json:"status"`
}

type buildBody struct {
	Version   string `json:"version"`
	Commit    string `json:"commit"`
	SourceURL string `json:"source_url"`
}

type infoResponse struct {
	ProtocolVersion int       `json:"protocol_version"`
	ServiceID       string    `json:"service_id"`
	RecoveryEpoch   string    `json:"recovery_epoch"`
	BootID          string    `json:"boot_id"`
	Build           buildBody `json:"build"`
	Features        []string  `json:"features"`
}

// dispatch is the single request boundary: request ID, deadline,
// recovery-epoch header, structured logging, panic containment, and
// envelope-shaped method/route errors (never net/http defaults).
func (s *Server) dispatch(w http.ResponseWriter, r *http.Request) {
	requestID := uuid.New().String()
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()
	r = r.WithContext(context.WithValue(ctx, requestIDKey, requestID))

	rec := &responseRecorder{ResponseWriter: w, status: http.StatusOK}
	rec.Header().Set("Cache-Control", "no-store")
	rec.Header().Set("X-Portemon-Recovery-Epoch", s.meta.RecoveryEpoch)
	rec.Header().Set("X-Request-Id", requestID)

	start := time.Now()
	defer func() {
		if recovered := recover(); recovered != nil {
			s.log.Error("http handler panic",
				slog.String("request_id", requestID),
				slog.String("method", r.Method),
				slog.String("path", logPath(r.URL.Path)),
				slog.Any("panic", recovered))
			if !rec.wroteHeader {
				s.writeError(rec, r, internalError())
			}
			return
		}
	}()
	defer func() {
		s.log.Info("http request",
			slog.String("request_id", requestID),
			slog.String("method", r.Method),
			slog.String("path", logPath(r.URL.Path)),
			slog.Int("status", rec.status),
			slog.Duration("duration", time.Since(start)))
	}()

	if handler, ok := s.extraRoutes[r.URL.Path]; ok {
		handler(rec, r)
		return
	}

	if s.routeFeature(rec, r) {
		return
	}

	switch r.URL.Path {
	case "/healthz":
		if !s.requireGet(rec, r) {
			return
		}
		// Liveness deliberately does not touch storage.
		s.writeJSON(rec, r, http.StatusOK, statusResponse{Status: "ok"})
	case "/readyz":
		if !s.requireGet(rec, r) {
			return
		}
		s.handleReady(rec, r)
	case "/v1/info":
		if !s.requireGet(rec, r) {
			return
		}
		s.writeJSON(rec, r, http.StatusOK, infoResponse{
			ProtocolVersion: protocolVersion,
			ServiceID:       s.meta.ServiceID,
			RecoveryEpoch:   s.meta.RecoveryEpoch,
			BootID:          s.bootID,
			Build: buildBody{
				Version:   s.build.Version,
				Commit:    s.build.Commit,
				SourceURL: s.build.SourceURL,
			},
			Features: []string{"presence", "facilities", "recruitment", "negotiation", "events", "trades", "battles", "moderation", "mystery_gift", "gts", "global_terminal", "wifi_battle_tower", "cooperative_frontier"},
		})
	default:
		s.writeError(rec, r, notFoundError())
	}
}

func (s *Server) requireGet(w http.ResponseWriter, r *http.Request) bool {
	if r.Method == http.MethodGet {
		return true
	}
	w.Header().Set("Allow", http.MethodGet)
	s.writeError(w, r, methodNotAllowedError())
	return false
}

func (s *Server) handleReady(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), time.Second)
	defer cancel()
	if err := s.db.PingContext(ctx); err != nil {
		s.logReadinessFailure(r, err)
		s.writeError(w, r, unavailableError())
		return
	}
	if _, err := store.ReadMeta(ctx, s.db, true); err != nil {
		s.logReadinessFailure(r, err)
		s.writeError(w, r, unavailableError())
		return
	}
	s.writeJSON(w, r, http.StatusOK, statusResponse{Status: "ok"})
}

func (s *Server) logReadinessFailure(r *http.Request, err error) {
	s.log.Warn("readiness check failed",
		slog.String("request_id", requestIDFrom(r)),
		slog.String("error", err.Error()))
}

func (s *Server) writeJSON(w http.ResponseWriter, r *http.Request, status int, v any) {
	if err := encodeJSON(w, status, v); err != nil {
		s.log.Error("encode response failed",
			slog.String("request_id", requestIDFrom(r)),
			slog.String("error", err.Error()))
		if rec, ok := w.(*responseRecorder); ok && !rec.wroteHeader {
			s.writeError(w, r, internalError())
		}
	}
}

func (s *Server) writeError(w http.ResponseWriter, r *http.Request, err error) {
	apiErr := asAPIError(err)
	body := errorEnvelope{Error: errorBody{
		Code:      apiErr.Code,
		Message:   apiErr.Message,
		Retryable: apiErr.Retryable,
		RequestID: requestIDFrom(r),
		Details:   apiErr.Details,
	}}
	if body.Error.Details == nil {
		body.Error.Details = map[string]string{}
	}
	if encErr := encodeJSON(w, apiErr.Status, body); encErr != nil {
		s.log.Error("encode error response failed",
			slog.String("request_id", requestIDFrom(r)),
			slog.String("error", encErr.Error()))
	}
}

func requestIDFrom(r *http.Request) string {
	if id, ok := r.Context().Value(requestIDKey).(string); ok {
		return id
	}
	return ""
}

// responseRecorder tracks whether headers were written so error handling
// never attempts a second response.
type responseRecorder struct {
	http.ResponseWriter
	status      int
	wroteHeader bool
}

func (r *responseRecorder) WriteHeader(status int) {
	if r.wroteHeader {
		return
	}
	r.wroteHeader = true
	r.status = status
	r.ResponseWriter.WriteHeader(status)
}

func (r *responseRecorder) Write(p []byte) (int, error) {
	if !r.wroteHeader {
		r.WriteHeader(http.StatusOK)
	}
	return r.ResponseWriter.Write(p)
}

// Unwrap exposes the underlying writer so http.ResponseController
// deadlines reach the real connection through this recorder.
func (r *responseRecorder) Unwrap() http.ResponseWriter {
	return r.ResponseWriter
}

// logPath keeps friend codes and playthrough IDs out of request logs.
func logPath(path string) string {
	if strings.HasPrefix(path, "/v1/friends/") {
		return "/v1/friends/{friend_code}"
	}
	if strings.HasPrefix(path, "/v1/playthroughs/") {
		return "/v1/playthroughs/{id}/trades"
	}
	if strings.HasPrefix(path, "/v1/devices/") {
		return "/v1/devices/{device_id}"
	}
	if strings.HasPrefix(path, "/v1/battles/") {
		return "/v1/battles/{id}"
	}
	return path
}

// routeFeature dispatches the account, pairing, friend, and save
// routes through the same request boundary. It reports whether the
// path matched a feature route.
func (s *Server) routeFeature(w http.ResponseWriter, r *http.Request) bool {
	path := r.URL.Path
	segments := strings.Split(strings.TrimPrefix(path, "/"), "/")
	if len(segments) == 0 || segments[0] != "v1" {
		return false
	}
	rest := segments[1:]
	switch {
	case len(rest) == 1 && rest[0] == "accounts":
		if r.Method != http.MethodPost {
			s.methodNotAllowed(w, r, http.MethodPost)
			return true
		}
		s.createAccount(w, r)
		return true
	case len(rest) == 2 && rest[0] == "accounts" && rest[1] == "recover":
		if r.Method != http.MethodPost {
			s.methodNotAllowed(w, r, http.MethodPost)
			return true
		}
		s.recoverAccount(w, r)
		return true
	case len(rest) == 1 && rest[0] == "account":
		if r.Method != http.MethodGet {
			s.methodNotAllowed(w, r, http.MethodGet)
			return true
		}
		s.getAccount(w, r)
		return true
	case len(rest) == 1 && rest[0] == "devices":
		if r.Method != http.MethodGet {
			s.methodNotAllowed(w, r, http.MethodGet)
			return true
		}
		s.listDevices(w, r)
		return true
	case len(rest) == 2 && rest[0] == "devices":
		if r.Method != http.MethodDelete {
			s.methodNotAllowed(w, r, http.MethodDelete)
			return true
		}
		s.revokeDevice(w, r, rest[1])
		return true
	case len(rest) == 1 && rest[0] == "device-pairings":
		if r.Method != http.MethodPost {
			s.methodNotAllowed(w, r, http.MethodPost)
			return true
		}
		s.createPairing(w, r)
		return true
	case len(rest) == 2 && rest[0] == "device-pairings" && rest[1] == "approve":
		if r.Method != http.MethodPost {
			s.methodNotAllowed(w, r, http.MethodPost)
			return true
		}
		s.approvePairing(w, r)
		return true
	case len(rest) == 2 && rest[0] == "device-pairings":
		if r.Method != http.MethodGet {
			s.methodNotAllowed(w, r, http.MethodGet)
			return true
		}
		s.getPairing(w, r, rest[1])
		return true
	case len(rest) == 3 && rest[0] == "device-pairings" && rest[2] == "claim":
		if r.Method != http.MethodPost {
			s.methodNotAllowed(w, r, http.MethodPost)
			return true
		}
		s.claimPairing(w, r, rest[1])
		return true
	case len(rest) == 1 && rest[0] == "friends":
		if r.Method != http.MethodGet {
			s.methodNotAllowed(w, r, http.MethodGet)
			return true
		}
		s.listFriends(w, r)
		return true
	case len(rest) == 2 && rest[0] == "friends":
		switch r.Method {
		case http.MethodPut:
			s.putFriend(w, r, rest[1])
		case http.MethodDelete:
			s.deleteFriend(w, r, rest[1])
		default:
			s.methodNotAllowed(w, r, "PUT, DELETE")
		}
		return true
	case len(rest) == 1 && rest[0] == "saves":
		if r.Method != http.MethodGet {
			s.methodNotAllowed(w, r, http.MethodGet)
			return true
		}
		s.listSaves(w, r)
		return true
	case len(rest) == 2 && rest[0] == "saves":
		switch r.Method {
		case http.MethodGet:
			s.getSave(w, r, rest[1])
		case http.MethodPut:
			s.putSave(w, r, rest[1])
		case http.MethodDelete:
			s.deleteSave(w, r, rest[1])
		default:
			s.methodNotAllowed(w, r, "GET, PUT, DELETE")
		}
		return true
	case len(rest) == 3 && rest[0] == "saves" && rest[2] == "versions":
		if r.Method != http.MethodGet {
			s.methodNotAllowed(w, r, http.MethodGet)
			return true
		}
		s.listVersions(w, r, rest[1])
		return true
	case len(rest) == 1 && rest[0] == "presences":
		if r.Method != http.MethodPost {
			s.methodNotAllowed(w, r, http.MethodPost)
			return true
		}
		s.createPresence(w, r)
		return true
	case len(rest) == 1 && rest[0] == "presence":
		if r.Method != http.MethodGet {
			s.methodNotAllowed(w, r, http.MethodGet)
			return true
		}
		s.getOwnPresence(w, r)
		return true
	case len(rest) == 2 && rest[0] == "presences":
		switch r.Method {
		case http.MethodGet:
			s.getPresenceSnapshot(w, r, rest[1])
		case http.MethodDelete:
			s.deletePresence(w, r, rest[1])
		default:
			s.methodNotAllowed(w, r, "GET, DELETE")
		}
		return true
	case len(rest) == 3 && rest[0] == "presences" && rest[2] == "advertisement":
		if r.Method != http.MethodPut {
			s.methodNotAllowed(w, r, http.MethodPut)
			return true
		}
		s.putAdvertisement(w, r, rest[1])
		return true
	case len(rest) == 3 && rest[0] == "presences" && rest[2] == "participants":
		if r.Method != http.MethodGet {
			s.methodNotAllowed(w, r, http.MethodGet)
			return true
		}
		s.listParticipants(w, r, rest[1])
		return true
	case len(rest) == 3 && rest[0] == "presences" && rest[2] == "friends":
		if r.Method != http.MethodGet {
			s.methodNotAllowed(w, r, http.MethodGet)
			return true
		}
		s.listOnlineFriends(w, r, rest[1])
		return true
	case len(rest) == 3 && rest[0] == "presences" && rest[2] == "friend-code-shares":
		if r.Method != http.MethodPost {
			s.methodNotAllowed(w, r, http.MethodPost)
			return true
		}
		s.shareFriendCode(w, r, rest[1])
		return true
	case len(rest) == 3 && rest[0] == "presences" && rest[2] == "groups":
		switch r.Method {
		case http.MethodPost:
			s.createGroup(w, r, rest[1])
		case http.MethodGet:
			s.listFacilityGroups(w, r, rest[1])
		default:
			s.methodNotAllowed(w, r, "POST, GET")
		}
		return true
	case len(rest) == 3 && rest[0] == "presences" && rest[2] == "requests":
		if r.Method != http.MethodGet {
			s.methodNotAllowed(w, r, http.MethodGet)
			return true
		}
		s.listRequests(w, r, rest[1])
		return true
	case len(rest) == 3 && rest[0] == "presences" && rest[2] == "events":
		if r.Method != http.MethodGet {
			s.methodNotAllowed(w, r, http.MethodGet)
			return true
		}
		s.pollEvents(w, r, rest[1])
		return true
	case len(rest) == 2 && rest[0] == "groups":
		if r.Method != http.MethodGet {
			s.methodNotAllowed(w, r, http.MethodGet)
			return true
		}
		s.getGroup(w, r, rest[1])
		return true
	case len(rest) == 4 && rest[0] == "groups" && rest[2] == "members":
		if r.Method != http.MethodDelete {
			s.methodNotAllowed(w, r, http.MethodDelete)
			return true
		}
		s.deleteGroupMember(w, r, rest[1], rest[3])
		return true
	case len(rest) == 3 && rest[0] == "groups" && rest[2] == "invitations":
		if r.Method != http.MethodPost {
			s.methodNotAllowed(w, r, http.MethodPost)
			return true
		}
		s.createInvitation(w, r, rest[1])
		return true
	case len(rest) == 3 && rest[0] == "groups" && rest[2] == "applications":
		if r.Method != http.MethodPost {
			s.methodNotAllowed(w, r, http.MethodPost)
			return true
		}
		s.createApplication(w, r, rest[1])
		return true
	case len(rest) == 3 && rest[0] == "groups" && rest[2] == "renegotiate":
		if r.Method != http.MethodPost {
			s.methodNotAllowed(w, r, http.MethodPost)
			return true
		}
		s.renegotiateGroup(w, r, rest[1])
		return true
	case len(rest) == 3 && rest[0] == "groups" && rest[2] == "ack":
		if r.Method != http.MethodPost {
			s.methodNotAllowed(w, r, http.MethodPost)
			return true
		}
		s.ackGroup(w, r, rest[1])
		return true
	case len(rest) == 3 && rest[0] == "groups" && rest[2] == "start":
		if r.Method != http.MethodPost {
			s.methodNotAllowed(w, r, http.MethodPost)
			return true
		}
		s.startGroup(w, r, rest[1])
		return true
	case len(rest) == 3 && rest[0] == "requests" && rest[2] == "reply":
		if r.Method != http.MethodPost {
			s.methodNotAllowed(w, r, http.MethodPost)
			return true
		}
		s.replyRequest(w, r, rest[1])
		return true
	case len(rest) == 2 && rest[0] == "requests":
		if r.Method != http.MethodDelete {
			s.methodNotAllowed(w, r, http.MethodDelete)
			return true
		}
		s.deleteRequest(w, r, rest[1])
		return true
	case len(rest) == 2 && rest[0] == "sessions":
		switch r.Method {
		case http.MethodGet:
			s.getSession(w, r, rest[1])
		case http.MethodDelete:
			s.deleteSession(w, r, rest[1])
		default:
			s.methodNotAllowed(w, r, "GET, DELETE")
		}
		return true
	case len(rest) == 2 && rest[0] == "gifts" && rest[1] == "active":
		if r.Method != http.MethodGet {
			s.methodNotAllowed(w, r, http.MethodGet)
			return true
		}
		s.getActiveGift(w, r)
		return true
	case len(rest) == 3 && rest[0] == "playthroughs" && rest[2] == "gifts":
		if r.Method != http.MethodGet {
			s.methodNotAllowed(w, r, http.MethodGet)
			return true
		}
		s.listGiftReceipts(w, r, rest[1])
		return true
	case len(rest) == 4 && rest[0] == "playthroughs" && rest[2] == "gifts":
		switch r.Method {
		case http.MethodGet:
			s.getGiftReceipt(w, r, rest[1], rest[3])
		case http.MethodPost:
			s.claimGift(w, r, rest[1], rest[3])
		default:
			s.methodNotAllowed(w, r, "GET, POST")
		}
		return true
	case len(rest) == 2 && rest[0] == "gts" && rest[1] == "listings":
		switch r.Method {
		case http.MethodPost:
			s.createGTSListing(w, r)
		case http.MethodGet:
			s.searchGTSListings(w, r)
		default:
			s.methodNotAllowed(w, r, "POST, GET")
		}
		return true
	case len(rest) == 3 && rest[0] == "gts" && rest[1] == "listings":
		if r.Method != http.MethodGet {
			s.methodNotAllowed(w, r, http.MethodGet)
			return true
		}
		s.readGTSListing(w, r, rest[2])
		return true
	case len(rest) == 4 && rest[0] == "gts" && rest[1] == "listings" &&
		(rest[3] == "exchange" || rest[3] == "withdraw" || rest[3] == "claim"):
		if r.Method != http.MethodPost {
			s.methodNotAllowed(w, r, http.MethodPost)
			return true
		}
		switch rest[3] {
		case "exchange":
			s.exchangeGTSListing(w, r, rest[2])
		case "withdraw":
			s.gtsTerminalOperation(w, r, rest[2], gtsKindWithdraw)
		case "claim":
			s.gtsTerminalOperation(w, r, rest[2], gtsKindClaim)
		}
		return true
	case len(rest) == 3 && rest[0] == "gts" && rest[1] == "operations":
		if r.Method != http.MethodGet {
			s.methodNotAllowed(w, r, http.MethodGet)
			return true
		}
		s.readGTSOperation(w, r, rest[2])
		return true
	case len(rest) == 4 && rest[0] == "gts" && rest[1] == "operations" && rest[3] == "cancel":
		if r.Method != http.MethodPost {
			s.methodNotAllowed(w, r, http.MethodPost)
			return true
		}
		s.cancelGTSOperation(w, r, rest[2])
		return true
	case len(rest) == 4 && rest[0] == "gts" && rest[1] == "operations" && rest[3] == "applied":
		if r.Method != http.MethodPost {
			s.methodNotAllowed(w, r, http.MethodPost)
			return true
		}
		s.applyGTSOperation(w, r, rest[2])
		return true
	case len(rest) == 3 && rest[0] == "playthroughs" && rest[2] == "gts":
		if r.Method != http.MethodGet {
			s.methodNotAllowed(w, r, http.MethodGet)
			return true
		}
		s.readOwnGTSListing(w, r, rest[1])
		return true
	case len(rest) == 3 && rest[0] == "playthroughs" && rest[2] == "transfers":
		if r.Method != http.MethodGet {
			s.methodNotAllowed(w, r, http.MethodGet)
			return true
		}
		s.listGTSTransfers(w, r, rest[1])
		return true
	case len(rest) == 3 && rest[0] == "playthroughs" && rest[2] == "online-state":
		switch r.Method {
		case http.MethodGet:
			s.getOnlineState(w, r, rest[1])
		case http.MethodPost:
			s.registerOnlineState(w, r, rest[1])
		default:
			s.methodNotAllowed(w, r, "GET, POST")
		}
		return true
	case len(rest) == 3 && rest[0] == "playthroughs" && rest[2] == "trades":
		if r.Method != http.MethodGet {
			s.methodNotAllowed(w, r, http.MethodGet)
			return true
		}
		s.listTradeHistory(w, r, rest[1])
		return true
	case len(rest) == 3 && rest[0] == "sessions" && rest[2] == "trade":
		if r.Method != http.MethodGet {
			s.methodNotAllowed(w, r, http.MethodGet)
			return true
		}
		s.tradeBrowseState(w, r, rest[1])
		return true
	case len(rest) == 4 && rest[0] == "sessions" && rest[2] == "trade" && rest[3] == "party":
		if r.Method != http.MethodPut {
			s.methodNotAllowed(w, r, http.MethodPut)
			return true
		}
		s.putTradeParty(w, r, rest[1])
		return true
	case len(rest) == 4 && rest[0] == "sessions" && rest[2] == "trade" && rest[3] == "cursor":
		if r.Method != http.MethodPut {
			s.methodNotAllowed(w, r, http.MethodPut)
			return true
		}
		s.putTradeCursor(w, r, rest[1])
		return true
	case len(rest) == 5 && rest[0] == "sessions" && rest[2] == "trade" && rest[3] == "parties":
		if r.Method != http.MethodGet {
			s.methodNotAllowed(w, r, http.MethodGet)
			return true
		}
		s.readTradeParty(w, r, rest[1], rest[4])
		return true
	case len(rest) == 3 && rest[0] == "sessions" && rest[2] == "frontier":
		switch r.Method {
		case http.MethodPost:
			s.startFrontierChallengeHandler(w, r, rest[1])
		case http.MethodGet:
			s.getFrontierChallenge(w, r, rest[1])
		default:
			s.methodNotAllowed(w, r, "POST, GET")
		}
		return true
	case len(rest) == 4 && rest[0] == "sessions" && rest[2] == "frontier" && rest[3] == "boundaries":
		if r.Method != http.MethodPost {
			s.methodNotAllowed(w, r, http.MethodPost)
			return true
		}
		s.postFrontierBoundary(w, r, rest[1])
		return true
	case len(rest) == 4 && rest[0] == "sessions" && rest[2] == "frontier" && rest[3] == "choices":
		if r.Method != http.MethodPost {
			s.methodNotAllowed(w, r, http.MethodPost)
			return true
		}
		s.postFrontierChoice(w, r, rest[1])
		return true
	case len(rest) == 4 && rest[0] == "sessions" && rest[2] == "frontier" && rest[3] == "abort":
		if r.Method != http.MethodPost {
			s.methodNotAllowed(w, r, http.MethodPost)
			return true
		}
		s.postFrontierAbort(w, r, rest[1])
		return true
	case len(rest) == 3 && rest[0] == "sessions" && rest[2] == "battles":
		if r.Method != http.MethodPost {
			s.methodNotAllowed(w, r, http.MethodPost)
			return true
		}
		s.createBattle(w, r, rest[1])
		return true
	case len(rest) == 2 && rest[0] == "battles":
		if r.Method != http.MethodGet {
			s.methodNotAllowed(w, r, http.MethodGet)
			return true
		}
		s.getBattleSnapshot(w, r, rest[1])
		return true
	case len(rest) == 3 && rest[0] == "battles" && rest[2] == "setup":
		if r.Method != http.MethodPut {
			s.methodNotAllowed(w, r, http.MethodPut)
			return true
		}
		s.putBattleSetup(w, r, rest[1])
		return true
	case len(rest) == 3 && rest[0] == "battles" && rest[2] == "boundaries":
		if r.Method != http.MethodPost {
			s.methodNotAllowed(w, r, http.MethodPost)
			return true
		}
		s.postBattleBoundary(w, r, rest[1])
		return true
	case len(rest) == 3 && rest[0] == "battles" && rest[2] == "choices":
		if r.Method != http.MethodPost {
			s.methodNotAllowed(w, r, http.MethodPost)
			return true
		}
		s.postBattleChoices(w, r, rest[1])
		return true
	case len(rest) == 3 && rest[0] == "battles" && rest[2] == "forfeit":
		if r.Method != http.MethodPost {
			s.methodNotAllowed(w, r, http.MethodPost)
			return true
		}
		s.postBattleForfeit(w, r, rest[1])
		return true
	case len(rest) == 3 && rest[0] == "battles" && rest[2] == "abort":
		if r.Method != http.MethodPost {
			s.methodNotAllowed(w, r, http.MethodPost)
			return true
		}
		s.postBattleAbort(w, r, rest[1])
		return true
	case len(rest) == 3 && rest[0] == "battles" && rest[2] == "report":
		if r.Method != http.MethodGet {
			s.methodNotAllowed(w, r, http.MethodGet)
			return true
		}
		s.getBattleReport(w, r, rest[1])
		return true
	case len(rest) == 4 && rest[0] == "battles" && rest[2] == "teams":
		if r.Method != http.MethodGet {
			s.methodNotAllowed(w, r, http.MethodGet)
			return true
		}
		s.getBattleTeam(w, r, rest[1], rest[3])
		return true
	case len(rest) == 2 && rest[0] == "terminal" && rest[1] == "boxes":
		switch r.Method {
		case http.MethodPost:
			s.publishTerminalBox(w, r)
		case http.MethodGet:
			s.listTerminalPublications(w, r, terminalKindBox)
		default:
			s.methodNotAllowed(w, r, "POST, GET")
		}
		return true
	case len(rest) == 3 && rest[0] == "terminal" && rest[1] == "boxes":
		switch r.Method {
		case http.MethodGet:
			s.getTerminalBox(w, r, rest[2])
		case http.MethodDelete:
			s.deleteTerminalPublication(w, r, terminalKindBox, "id", rest[2])
		default:
			s.methodNotAllowed(w, r, "GET, DELETE")
		}
		return true
	case len(rest) == 4 && rest[0] == "terminal" && rest[1] == "boxes" && rest[3] == "view":
		if r.Method != http.MethodPost {
			s.methodNotAllowed(w, r, http.MethodPost)
			return true
		}
		s.recordTerminalMark(w, r, terminalKindBox, "id", rest[2], "view")
		return true
	case len(rest) == 2 && rest[0] == "terminal" && rest[1] == "dress-up":
		switch r.Method {
		case http.MethodPost:
			s.publishTerminalDressUp(w, r)
		case http.MethodGet:
			s.listTerminalPublications(w, r, terminalKindDressUp)
		default:
			s.methodNotAllowed(w, r, "POST, GET")
		}
		return true
	case len(rest) == 3 && rest[0] == "terminal" && rest[1] == "dress-up":
		switch r.Method {
		case http.MethodGet:
			s.getTerminalDressUp(w, r, rest[2])
		case http.MethodDelete:
			s.deleteTerminalPublication(w, r, terminalKindDressUp, "id", rest[2])
		default:
			s.methodNotAllowed(w, r, "GET, DELETE")
		}
		return true
	case len(rest) == 4 && rest[0] == "terminal" && rest[1] == "dress-up" && rest[3] == "view":
		if r.Method != http.MethodPost {
			s.methodNotAllowed(w, r, http.MethodPost)
			return true
		}
		s.recordTerminalMark(w, r, terminalKindDressUp, "id", rest[2], "view")
		return true
	case len(rest) == 2 && rest[0] == "terminal" && rest[1] == "videos":
		switch r.Method {
		case http.MethodPost:
			s.publishTerminalVideo(w, r)
		case http.MethodGet:
			s.listTerminalPublications(w, r, terminalKindVideo)
		default:
			s.methodNotAllowed(w, r, "POST, GET")
		}
		return true
	case len(rest) == 3 && rest[0] == "terminal" && rest[1] == "videos" && rest[2] == "top":
		if r.Method != http.MethodGet {
			s.methodNotAllowed(w, r, http.MethodGet)
			return true
		}
		s.listTerminalTopVideos(w, r)
		return true
	case len(rest) == 3 && rest[0] == "terminal" && rest[1] == "videos":
		switch r.Method {
		case http.MethodGet:
			s.getTerminalVideo(w, r, rest[2])
		case http.MethodDelete:
			s.deleteTerminalPublication(w, r, terminalKindVideo, "video_number", rest[2])
		default:
			s.methodNotAllowed(w, r, "GET, DELETE")
		}
		return true
	case len(rest) == 4 && rest[0] == "terminal" && rest[1] == "videos" && (rest[3] == "view" || rest[3] == "saved"):
		if r.Method != http.MethodPost {
			s.methodNotAllowed(w, r, http.MethodPost)
			return true
		}
		s.recordTerminalMark(w, r, terminalKindVideo, "video_number", rest[2], rest[3])
		return true
	case len(rest) == 2 && rest[0] == "terminal" && rest[1] == "rankings":
		if r.Method != http.MethodGet {
			s.methodNotAllowed(w, r, http.MethodGet)
			return true
		}
		s.getTerminalRankings(w, r)
		return true
	case len(rest) == 3 && rest[0] == "terminal" && rest[1] == "rankings":
		if r.Method != http.MethodPut {
			s.methodNotAllowed(w, r, "PUT")
			return true
		}
		s.submitTerminalRankings(w, r, rest[2])
		return true
	case len(rest) == 2 && rest[0] == "terminal" && rest[1] == "geonet":
		switch r.Method {
		case http.MethodGet:
			s.getTerminalGeonet(w, r)
		case http.MethodPut:
			s.putTerminalGeonet(w, r)
		default:
			s.methodNotAllowed(w, r, "GET, PUT")
		}
		return true
	case len(rest) == 2 && rest[0] == "wifi-tower" && rest[1] == "rooms":
		if r.Method != http.MethodGet {
			s.methodNotAllowed(w, r, http.MethodGet)
			return true
		}
		s.listTowerRooms(w, r)
		return true
	case len(rest) == 2 && rest[0] == "wifi-tower" && rest[1] == "leaders":
		if r.Method != http.MethodGet {
			s.methodNotAllowed(w, r, http.MethodGet)
			return true
		}
		s.listTowerLeaders(w, r)
		return true
	case len(rest) == 3 && rest[0] == "playthroughs" && rest[2] == "wifi-tower":
		if r.Method != http.MethodGet {
			s.methodNotAllowed(w, r, http.MethodGet)
			return true
		}
		s.getTowerState(w, r, rest[1])
		return true
	case len(rest) == 4 && rest[0] == "playthroughs" && rest[2] == "wifi-tower" && rest[3] == "challenges":
		if r.Method != http.MethodPost {
			s.methodNotAllowed(w, r, http.MethodPost)
			return true
		}
		s.createTowerChallenge(w, r, rest[1])
		return true
	case len(rest) == 3 && rest[0] == "wifi-tower" && rest[1] == "challenges":
		if r.Method != http.MethodGet {
			s.methodNotAllowed(w, r, http.MethodGet)
			return true
		}
		s.getTowerChallenge(w, r, rest[2])
		return true
	case len(rest) == 4 && rest[0] == "wifi-tower" && rest[1] == "challenges" && rest[3] == "result":
		if r.Method != http.MethodPost {
			s.methodNotAllowed(w, r, http.MethodPost)
			return true
		}
		s.submitTowerResult(w, r, rest[2])
		return true
	case len(rest) == 4 && rest[0] == "wifi-tower" && rest[1] == "challenges" && rest[3] == "abandon":
		if r.Method != http.MethodPost {
			s.methodNotAllowed(w, r, http.MethodPost)
			return true
		}
		s.abandonTowerChallenge(w, r, rest[2])
		return true
	case len(rest) == 3 && rest[0] == "sessions" && rest[2] == "trades":
		if r.Method != http.MethodPost {
			s.methodNotAllowed(w, r, http.MethodPost)
			return true
		}
		s.createTrade(w, r, rest[1])
		return true
	case len(rest) == 2 && rest[0] == "trades":
		if r.Method != http.MethodGet {
			s.methodNotAllowed(w, r, http.MethodGet)
			return true
		}
		s.readTradeOutcome(w, r, rest[1])
		return true
	case len(rest) == 3 && rest[0] == "trades" && rest[2] == "offer":
		if r.Method != http.MethodPut {
			s.methodNotAllowed(w, r, http.MethodPut)
			return true
		}
		s.putTradeOffer(w, r, rest[1])
		return true
	case len(rest) == 3 && rest[0] == "trades" && rest[2] == "confirm":
		if r.Method != http.MethodPost {
			s.methodNotAllowed(w, r, http.MethodPost)
			return true
		}
		s.confirmTrade(w, r, rest[1])
		return true
	case len(rest) == 3 && rest[0] == "trades" && rest[2] == "abort":
		if r.Method != http.MethodPost {
			s.methodNotAllowed(w, r, http.MethodPost)
			return true
		}
		s.abortTrade(w, r, rest[1])
		return true
	case len(rest) == 3 && rest[0] == "trades" && rest[2] == "outcome":
		if r.Method != http.MethodGet {
			s.methodNotAllowed(w, r, http.MethodGet)
			return true
		}
		s.readTradeOutcome(w, r, rest[1])
		return true
	case len(rest) == 3 && rest[0] == "trades" && rest[2] == "applied":
		if r.Method != http.MethodPost {
			s.methodNotAllowed(w, r, http.MethodPost)
			return true
		}
		s.acknowledgeTradeApplication(w, r, rest[1])
		return true
	}
	return false
}

func (s *Server) methodNotAllowed(w http.ResponseWriter, r *http.Request, allow string) {
	w.Header().Set("Allow", allow)
	s.writeError(w, r, methodNotAllowedError())
}
