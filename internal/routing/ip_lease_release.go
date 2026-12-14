package routing

import (
	"cmp"
	"crypto/sha256"
	"errors"
	"hash/maphash"
	"net/netip"
	"slices"
	"time"

	"github.com/Resinat/Resin/internal/model"
	"github.com/Resinat/Resin/internal/node"
	"github.com/Resinat/Resin/internal/platform"
	"github.com/puzpuzpuz/xsync/v4"
)

type IPLeaseReleaseStore interface {
	SaveIPLeaseReleases([]model.IPLeaseRelease, int64, []model.LeaseReassignment) error
	CompleteLeaseReassignments([]model.LeaseReassignment) error
}

type IPLeaseReleaseResult struct {
	ReleasedLeases   int  `json:"released_leases"`
	AffectedAccounts int  `json:"affected_accounts"`
	HistoryReset     bool `json:"history_reset"`
}

type IPHistoryUpdateResult struct {
	UpdatedIPs       int `json:"updated_ips"`
	ReleasedLeases   int `json:"released_leases"`
	AffectedAccounts int `json:"affected_accounts"`
}

type historyChange int

const (
	keepIPHistory historyChange = iota
	setIPHistory
	clearIPHistory
)

// The API and the browser must agree on an exact integer for an absolute edit.
const MaxEditableHistoryCount = 1<<53 - 1

type leaseExclusions []model.LeaseReassignment

func (entries leaseExclusions) excludes(ip netip.Addr) bool {
	for _, entry := range entries {
		if entry.EgressIP == ip.Unmap() {
			return true
		}
	}
	return false
}

func (r *Router) RestoreLeaseReleaseCutoff(ip netip.Addr, ns int64) {
	r.leaseReleaseCutoffs[ip] = ns
}

func (r *Router) RestoreLeaseReassignment(entry model.LeaseReassignment) {
	entries, _ := r.pendingReassignments.Load(entry.AccountHash)
	if !slices.Contains(entries, entry) {
		r.pendingReassignments.Store(entry.AccountHash, append(entries, entry))
	}
}

func (r *Router) leaseShard(account string) int {
	return int(maphash.String(leaseExpirySeed, account) % uint64(len(r.leaseMaintenance)))
}

func (r *Router) ReleaseIPLeases(ip netip.Addr, resetHistory bool) (IPLeaseReleaseResult, error) {
	return r.ReleaseIPLeaseBatch([]netip.Addr{ip}, resetHistory)
}

func (r *Router) ReleaseIPLeaseBatch(ips []netip.Addr, resetHistory bool) (IPLeaseReleaseResult, error) {
	targets := make(map[netip.Addr]int64, len(ips))
	for _, ip := range ips {
		targets[ip.Unmap()] = 0
	}
	mode := keepIPHistory
	if resetHistory {
		mode = clearIPHistory
	}
	result, err := r.applyIPLeaseChanges(targets, mode)
	if err != nil {
		return IPLeaseReleaseResult{}, err
	}
	return IPLeaseReleaseResult{result.ReleasedLeases, result.AffectedAccounts, resetHistory}, nil
}

// UpdateIPHistory sets absolute counts and releases the leases of changed exits.
func (r *Router) UpdateIPHistory(targets map[netip.Addr]int64) (IPHistoryUpdateResult, error) {
	return r.applyIPLeaseChanges(targets, setIPHistory)
}

func (r *Router) applyIPLeaseChanges(targets map[netip.Addr]int64, mode historyChange) (IPHistoryUpdateResult, error) {
	for ip, target := range targets {
		if !ip.IsValid() || ip.Zone() != "" || ip != ip.Unmap() {
			return IPHistoryUpdateResult{}, errors.New("invalid egress IP")
		}
		if target < 0 || target > MaxEditableHistoryCount {
			return IPHistoryUpdateResult{}, errors.New("invalid historical account count")
		}
	}
	r.releaseMu.Lock()
	defer r.releaseMu.Unlock()

	// Scan once for the batch, then recheck under the affected account shards.
	cutoff := time.Now().UnixNano()
	var candidates []model.LeaseKey
	var shards [len(r.leaseMaintenance)]bool
	r.states.Range(func(platformID string, state *PlatformRoutingState) bool {
		state.Leases.Range(func(account string, lease Lease) bool {
			if _, selected := targets[lease.EgressIP.Unmap()]; selected && lease.CreatedAtNs <= cutoff {
				candidates = append(candidates, model.LeaseKey{PlatformID: platformID, Account: account})
				shards[r.leaseShard(account)] = true
			}
			return true
		})
		return true
	})
	for i, needed := range shards {
		if needed {
			r.leaseMaintenance[i].Lock()
			defer r.leaseMaintenance[i].Unlock()
		}
	}

	byIP := make(map[netip.Addr][]model.LeaseKey)
	for _, key := range candidates {
		state, _ := r.states.Load(key.PlatformID)
		lease, ok := state.Leases.GetLease(key.Account)
		ip := lease.EgressIP.Unmap()
		if _, selected := targets[ip]; ok && selected && lease.CreatedAtNs <= cutoff {
			byIP[ip] = append(byIP[ip], key)
		}
	}
	result, leases, err := r.commitIPLeaseChanges(targets, mode, cutoff, byIP)
	if err != nil {
		return IPHistoryUpdateResult{}, err
	}
	// No history lock here: another account can hold a lease-map bucket while recording history.
	for _, key := range leases {
		r.deleteLease(key.PlatformID, key.Account)
	}
	return result, nil
}

func (r *Router) commitIPLeaseChanges(targets map[netip.Addr]int64, mode historyChange, cutoff int64, byIP map[netip.Addr][]model.LeaseKey) (IPHistoryUpdateResult, []model.LeaseKey, error) {
	if mode != keepIPHistory {
		r.ipHistory.maintenance.Lock()
		defer r.ipHistory.maintenance.Unlock()
	}

	var changes []model.IPLeaseRelease
	var leases []model.LeaseKey
	var pending leaseExclusions
	accounts := make(map[[sha256.Size]byte]bool)
	for ip, target := range targets {
		if mode == setIPHistory && target == r.HistoricalIPCount(ip) || mode == keepIPHistory && len(byIP[ip]) == 0 {
			continue
		}
		change := model.IPLeaseRelease{EgressIP: ip, ResetHistory: mode == clearIPHistory}
		if mode == setIPHistory {
			offset := target - r.ipHistory.recordedAccounts(ip)
			change.HistoryOffset = &offset
		}
		changes = append(changes, change)
		leases = append(leases, byIP[ip]...)
		seen := make(map[[sha256.Size]byte]bool)
		for _, key := range byIP[ip] {
			digest := sha256.Sum256([]byte(key.Account))
			entry := model.LeaseReassignment{AccountHash: digest, EgressIP: ip}
			if !seen[digest] {
				pending = append(pending, entry)
				seen[digest], accounts[digest] = true, true
			}
			if _, registered := r.pool.GetPlatform(key.PlatformID); registered {
				entry.PlatformID = key.PlatformID
				pending = append(pending, entry)
			}
		}
	}
	if len(changes) == 0 {
		return IPHistoryUpdateResult{}, nil, nil
	}
	if r.releaseStore != nil {
		if err := r.releaseStore.SaveIPLeaseReleases(changes, cutoff, pending); err != nil {
			return IPHistoryUpdateResult{}, nil, err
		}
	} else if mode != keepIPHistory && (r.ipHistory.remove != nil || r.ipHistory.save != nil) {
		if len(changes) != 1 || mode != clearIPHistory || r.ipHistory.remove == nil {
			return IPHistoryUpdateResult{}, nil, errors.New("missing transactional IP history store")
		}
		if err := r.ipHistory.remove(changes[0].EgressIP.String()); err != nil {
			return IPHistoryUpdateResult{}, nil, err
		}
	}
	// All governed allocations see the complete set of new counts together.
	r.allocationMu.Lock()
	for _, change := range changes {
		ip := change.EgressIP
		r.RestoreLeaseReleaseCutoff(ip, cutoff)
		switch mode {
		case setIPHistory:
			r.ipHistory.setCount(ip, targets[ip])
		case clearIPHistory:
			r.ipHistory.clearCounts(ip)
		}
	}
	r.allocationMu.Unlock()
	for _, entry := range pending {
		r.RestoreLeaseReassignment(entry)
		if entry.PlatformID == "" {
			if old, ok := r.stickyIPs.Load(entry.AccountHash); ok && old.IP == entry.EgressIP {
				r.stickyIPs.Delete(entry.AccountHash)
			}
		}
	}
	return IPHistoryUpdateResult{len(changes), len(leases), len(accounts)}, leases, nil
}

func (r *Router) exclusionsFor(platformID, account string) leaseExclusions {
	entries, ok := r.pendingReassignments.Load(sha256.Sum256([]byte(account)))
	if !ok {
		return nil
	}
	var local, fallback leaseExclusions
	for _, entry := range entries {
		if entry.PlatformID == platformID {
			local = append(local, entry)
			continue
		}
		if entry.PlatformID != "" {
			if _, exists := r.pool.GetPlatform(entry.PlatformID); exists {
				continue
			}
		}
		fallback = append(fallback, entry)
	}
	if len(local) == 0 {
		return fallback
	}
	// The account can have a different original exit on each platform in a batch.
	// Consume only the global exclusions matching this platform's released leases.
	for _, entry := range fallback {
		if local.excludes(entry.EgressIP) {
			local = append(local, entry)
		}
	}
	return local
}

// Rank recorded exits by historical count, then by active load. A remembered
// exit with no record remains a fallback. Failed exits are skipped for this request.
func (r *Router) selectReassignmentRoute(plat *platform.Platform, stats *IPLoadStats, account string, digest [sha256.Size]byte, preferredIP netip.Addr, target string, unavailableIPs map[netip.Addr]bool) (node.Hash, netip.Addr) {
	gcfg := r.GovernanceConfig()
	nowNs := time.Now().UnixNano()
	byIP := stats.candidateNodes(plat.View(), r.pool)
	type candidate struct {
		ip              netip.Addr
		historicalCount int64
		activeLoad      int64
	}
	var candidates []candidate
	for ip := range byIP {
		if !unavailableIPs[ip] && !r.isAccountExcluded(account, ip, nowNs) && r.isSafeIP(ip, gcfg, nowNs) && r.ipHistory.hasAccount(ip, digest) {
			candidates = append(candidates, candidate{ip: ip})
		}
	}
	if len(candidates) > 1 {
		// Capture the adjusted counts together with the allocator's reservations.
		r.allocationMu.Lock()
		for i := range candidates {
			candidates[i].historicalCount = r.HistoricalIPCount(candidates[i].ip)
			candidates[i].activeLoad = stats.allocationLoad(candidates[i].ip)
		}
		r.allocationMu.Unlock()
		slices.SortStableFunc(candidates, func(a, b candidate) int {
			return cmp.Or(cmp.Compare(a.historicalCount, b.historicalCount), cmp.Compare(a.activeLoad, b.activeLoad))
		})
	}
	for _, candidate := range candidates {
		if candidate.activeLoad >= int64(gcfg.IPActiveLimit) {
			continue
		}
		if h, _, ok := r.selectStickyIPRoute(plat, stats, candidate.ip, target); ok {
			return h, candidate.ip
		}
		unavailableIPs[candidate.ip] = true
	}
	if len(byIP[preferredIP]) > 0 && !unavailableIPs[preferredIP] && !r.isAccountExcluded(account, preferredIP, nowNs) && r.isSafeIP(preferredIP, gcfg, nowNs) {
		if h, _, ok := r.selectStickyIPRoute(plat, stats, preferredIP, target); ok {
			return h, preferredIP
		}
		unavailableIPs[preferredIP] = true
	}
	if !gcfg.StrictFailClosed {
		for _, candidate := range candidates {
			if unavailableIPs[candidate.ip] || r.isManuallyQuarantined(candidate.ip, nowNs) {
				continue
			}
			if h, _, ok := r.selectStickyIPRoute(plat, stats, candidate.ip, target); ok {
				return h, candidate.ip
			}
			unavailableIPs[candidate.ip] = true
		}
	}
	return node.Zero, netip.Addr{}
}

func (r *Router) completeReassignments(done leaseExclusions) error {
	if len(done) == 0 {
		return nil
	}
	if r.releaseStore != nil {
		if err := r.releaseStore.CompleteLeaseReassignments(done); err != nil {
			return err
		}
	}
	r.pendingReassignments.Compute(done[0].AccountHash, func(entries leaseExclusions, loaded bool) (leaseExclusions, xsync.ComputeOp) {
		remaining := slices.DeleteFunc(slices.Clone(entries), func(e model.LeaseReassignment) bool { return slices.Contains(done, e) })
		if len(remaining) == 0 {
			return nil, xsync.DeleteOp
		}
		return remaining, xsync.UpdateOp
	})
	return nil
}
