package model

import (
	"crypto/sha256"
	"net/netip"
)

// AccountIPExclusion records a temporary account-level IP avoidance entry.
type AccountIPExclusion struct {
	AccountHash [sha256.Size]byte
	EgressIP    netip.Addr
	Reason      string
	CreatedAtNs int64
	ExpiresAtNs int64
}

// IPQuarantine records a global IP quarantine entry (auto soft or manual hard).
type IPQuarantine struct {
	EgressIP    netip.Addr
	Mode        string // "auto" or "manual"
	Reason      string
	CreatedAtNs int64
	ExpiresAtNs int64 // 0 only for manual permanent quarantine; >0 for auto or timed manual
}

// AccountEmergencyNewIP records an emergency new-IP allocation caused by account rotation.
type AccountEmergencyNewIP struct {
	AccountHash [sha256.Size]byte
	EgressIP    netip.Addr
	CreatedAtNs int64
}
