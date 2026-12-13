package routing

import (
	"github.com/Resinat/Resin/internal/node"
	"github.com/Resinat/Resin/internal/platform"
	"net/netip"
)

// A stable supply plan comes first; fallback reuses historical exits within
// active capacity before spending a new lifetime account-IP relationship.
func (r *Router) selectBalancedStickyRoute(plat *platform.Platform, stats *IPLoadStats, account, target string, previous Lease, unavailableIPs map[netip.Addr]bool) (node.Hash, netip.Addr, error) {
	if unavailableIPs == nil {
		unavailableIPs = make(map[netip.Addr]bool)
	}
	retireIP := previous.EgressIP
	remembered := netip.Addr{}
	if plat.StickyReuseIP {
		remembered = r.preferredStickyIP(account, previous)
	}
	historical := r.exposures.previous(account)
	for attempt := 0; attempt < livePickAttempts; attempt++ {
		byIP := stats.candidateNodes(plat.View(), r.pool)
		r.allocationMu.Lock()
		stats.allocationMu.Lock()
		if retireIP.IsValid() {
			stats.Dec(retireIP)
			retireIP = netip.Addr{}
		}
		var selected netip.Addr
		proactive := len(byIP[previous.EgressIP]) > 0 && !unavailableIPs[previous.EgressIP] && r.exposures.safeIP(previous.EgressIP)
		pick := func(ip netip.Addr) bool {
			if !ip.IsValid() || len(byIP[ip]) == 0 || unavailableIPs[ip] || stats.allocationLoad(ip) >= int64(r.exposures.activeLimit) || !r.exposures.canAdd(account, ip, proactive) || !r.exposures.reserve(account, ip) {
				return false
			}
			selected = ip
			return true
		}
		if plan := stats.balancePlan.Load(); plan != nil {
			if ip, ok := plan.assignments[account]; ok {
				pick(ip)
			}
		}
		var total int64
		eligible := 0
		for ip := range byIP {
			if !unavailableIPs[ip] && r.exposures.safeIP(ip) {
				eligible++
				total += max(int64(0), stats.allocationLoad(ip))
			}
		}
		capacity := int64(1)
		if eligible > 0 {
			capacity = max(int64(1), (total+1+int64(eligible)-1)/int64(eligible))
		}
		capacity = min(capacity, int64(r.exposures.activeLimit))
		if !selected.IsValid() && r.exposures.known(account, remembered) && stats.allocationLoad(remembered) < capacity {
			pick(remembered)
		}
		for slack := int64(0); slack <= 1 && !selected.IsValid(); slack++ {
			bestLoad := int64(^uint64(0) >> 1)
			var best netip.Addr
			for _, ip := range historical {
				load := stats.allocationLoad(ip)
				if len(byIP[ip]) > 0 && !unavailableIPs[ip] && load < min(capacity+slack, int64(r.exposures.activeLimit)) && load < bestLoad && r.exposures.canAdd(account, ip, false) {
					best, bestLoad = ip, load
				}
			}
			if best.IsValid() {
				pick(best)
			}
		}
		if !selected.IsValid() {
			bestLoad := int64(^uint64(0) >> 1)
			bestHistory := int(^uint(0) >> 1)
			var best netip.Addr
			for ip := range byIP {
				load := stats.allocationLoad(ip)
				history := r.exposures.countIP(ip)
				if !unavailableIPs[ip] && load < capacity && (load < bestLoad || load == bestLoad && history < bestHistory) && r.exposures.canAdd(account, ip, proactive) {
					best, bestLoad, bestHistory = ip, load, history
				}
			}
			if best.IsValid() {
				pick(best)
			}
		}
		if selected.IsValid() {
			stats.Reserve(selected)
			r.globalIPStats.Reserve(selected)
			if plat.IPGovernanceEnabled {
				r.ipHistory.counts.Reserve(selected)
			}
		}
		stats.allocationMu.Unlock()
		r.allocationMu.Unlock()
		if !selected.IsValid() {
			if attempt == 0 && r.prepareRoute != nil {
				if err := r.prepareRoute(plat, node.Zero); err != nil {
					return node.Zero, netip.Addr{}, err
				}
				continue
			}
			return node.Zero, netip.Addr{}, ErrIPExposureLimit
		}
		if h, _, ok := r.selectStickyIPRoute(plat, stats, selected, target); ok {
			return h, selected, nil
		}
		r.releaseSelectionReservation(stats, selected, plat.IPGovernanceEnabled)
		r.exposures.release(account, selected)
		unavailableIPs[selected] = true
		stats.InvalidateCandidateSnapshot()
		if r.prepareRoute != nil {
			if err := r.prepareRoute(plat, node.Zero); err != nil {
				return node.Zero, netip.Addr{}, err
			}
		}
	}
	return node.Zero, netip.Addr{}, ErrNoAvailableNodes
}
