package server

import (
	"net/http"
	"strconv"
)

func parseDecimalString(value string) (int64, bool) {
	if value == "" {
		return 0, false
	}
	if len(value) > 1 && value[0] == '0' {
		return 0, false
	}
	for i := 0; i < len(value); i++ {
		if value[i] < '0' || value[i] > '9' {
			return 0, false
		}
	}
	parsed, err := strconv.ParseInt(value, 10, 64)
	if err != nil {
		return 0, false
	}
	return parsed, true
}

func validOpaqueIdentifier(value string) bool {
	if len(value) < 1 || len(value) > 96 {
		return false
	}
	for i := 0; i < len(value); i++ {
		c := value[i]
		isAlnum := (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9')
		if i == 0 {
			if !isAlnum {
				return false
			}
			continue
		}
		if isAlnum || c == ':' || c == '.' || c == '_' || c == '/' || c == '@' || c == '-' {
			continue
		}
		return false
	}
	return true
}

func validSHA256Hex(value string) bool {
	if len(value) != 64 {
		return false
	}
	for i := 0; i < len(value); i++ {
		c := value[i]
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

// acquireDownloadSlot takes one shared large-response admission
// slot for the expensive authenticated reads (save downloads,
// trade outcome/history, battle report/team, party reads). The
// slot is held from before the load through response delivery;
// contention refuses before any expensive work starts.
func (s *Server) acquireDownloadSlot(w http.ResponseWriter, r *http.Request) bool {
	if s.downloadSem == nil {
		return true
	}
	select {
	case s.downloadSem <- struct{}{}:
		return true
	default:
		w.Header().Set("Retry-After", "5")
		s.writeError(w, r, newAPIError(http.StatusServiceUnavailable, "download_busy", "too many downloads are in flight", true))
		return false
	}
}

func (s *Server) releaseDownloadSlot() {
	if s.downloadSem != nil {
		<-s.downloadSem
	}
}
