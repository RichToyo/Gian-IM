package contract

import "strings"

type ErrorCode string

const (
	Unauthenticated    ErrorCode = "unauthenticated"
	OfflineUnsupported ErrorCode = "offline_unsupported"
	Invalid            ErrorCode = "invalid_argument"
	Forbidden          ErrorCode = "forbidden"
	NotFound           ErrorCode = "not_found"
	Conflict           ErrorCode = "conflict"
	Unavailable        ErrorCode = "unavailable"
	Internal           ErrorCode = "internal"
	Network            ErrorCode = "network"
)

type Error struct {
	Code    ErrorCode `json:"code"`
	Message string    `json:"message"`
}

func (e *Error) Error() string { return string(e.Code) + ": " + e.Message }

// Map transport failures to Network and server failures to Internal or Unavailable.
func (e *Error) Retryable() bool {
	return e.Code == Network || e.Code == Unavailable || e.Code == Internal
}

// IsLocalFallbackEligible fails closed on incomplete or contradictory membership.
// Presence is not placement: an offline bot can still be woken on its own host.
func IsLocalFallbackEligible(members []Member, localHostID string) bool {
	if strings.TrimSpace(localHostID) == "" {
		return false
	}
	owners, bots := 0, 0
	seen := map[string]bool{}
	for _, m := range members {
		if strings.TrimSpace(m.Actor.ID) == "" || seen[m.Actor.ID] {
			return false
		}
		seen[m.Actor.ID] = true
		switch m.Actor.Kind {
		case Human:
			if m.Role != Owner {
				return false
			}
			owners++
		case Bot:
			host := m.HostID
			if host == "" {
				host = m.Actor.HostID
			}
			if host != localHostID || (m.Actor.HostID != "" && m.Actor.HostID != host) {
				return false
			}
			bots++
		default:
			return false
		}
	}
	return owners == 1 && bots > 0
}
