package model

import (
	"crypto/sha256"
	"net/netip"
)

// An empty PlatformID applies to the account's next allocation on any platform.
type LeaseReassignment struct {
	PlatformID  string
	AccountHash [sha256.Size]byte
	EgressIP    netip.Addr
}

// IPLeaseRelease describes the durable history change accompanying an exit's lease cutoff.
type IPLeaseRelease struct {
	EgressIP      netip.Addr
	HistoryOffset *int64
	ResetHistory  bool
}
