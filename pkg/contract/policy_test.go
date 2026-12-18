package contract

import "testing"

func TestLocalFallback(t *testing.T) {
	owner := Member{Actor: Actor{ID: "me", Kind: Human}, Role: Owner}
	a := Member{Actor: Actor{ID: "a", Kind: Bot}, HostID: "here"}
	b := Member{Actor: Actor{ID: "b", Kind: Bot, HostID: "here"}}
	remote := Member{Actor: Actor{ID: "c", Kind: Bot}, HostID: "away"}
	human := Member{Actor: Actor{ID: "user", Kind: Human}}
	for _, tc := range []struct {
		name, host string
		members    []Member
		want       bool
	}{
		{"dm", "here", []Member{owner, a}, true},
		{"channel", "here", []Member{owner, a, b}, true},
		{"remote", "here", []Member{owner, a, remote}, false},
		{"human", "here", []Member{owner, a, human}, false},
		{"no host", "", []Member{owner, a}, false},
		{"unknown placement", "here", []Member{owner, {Actor: Actor{ID: "x", Kind: Bot}}}, false},
		{"no owner", "here", []Member{a}, false},
		{"empty", "here", nil, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if IsLocalFallbackEligible(tc.members, tc.host) != tc.want {
				t.Fatal("wrong eligibility")
			}
		})
	}
}

func TestRetryable(t *testing.T) {
	for code, want := range map[ErrorCode]bool{Invalid: false, Forbidden: false, NotFound: false, Conflict: false, Internal: true, Unavailable: true, Network: true} {
		if (&Error{Code: code}).Retryable() != want {
			t.Errorf("wrong classification for %s", code)
		}
	}
}
