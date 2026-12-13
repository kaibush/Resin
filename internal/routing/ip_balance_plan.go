package routing

import (
	"net/netip"
	"sort"
	"time"

	"github.com/Resinat/Resin/internal/platform"
)

type ipBalancePlan struct {
	view        platform.ReadOnlyView
	revision    uint64
	createdAt   time.Time
	capacity    int
	assignments map[string]netip.Addr
}

// Build outside any account lease bucket or allocation lock. Keep the plan
// stable between supply changes so ordinary requests never chase an idle IP.
func (r *Router) prepareIPBalancePlan(plat *platform.Platform, state *PlatformRoutingState) {
	if plat.AllocationPolicy != platform.AllocationPolicyPreferIdleIP {
		return
	}
	stats := state.IPLoadStats
	view := plat.View()
	old := stats.balancePlan.Load()
	if old != nil && old.view == view && old.revision == view.Revision() && time.Since(old.createdAt) < 30*time.Minute {
		return
	}
	stats.balancePlanMu.Lock()
	defer stats.balancePlanMu.Unlock()
	old = stats.balancePlan.Load()
	if old != nil && old.view == view && old.revision == view.Revision() && time.Since(old.createdAt) < 30*time.Minute {
		return
	}
	byIP := stats.candidateNodes(view, r.pool)
	var ips []netip.Addr
	for ip := range byIP {
		if r.exposures.safeIP(ip) {
			ips = append(ips, ip)
		}
	}
	sort.Slice(ips, func(i, j int) bool { return ips[i].Less(ips[j]) })
	current := make(map[string]Lease)
	var accounts []string
	state.Leases.Range(func(account string, lease Lease) bool {
		current[account] = lease
		accounts = append(accounts, account)
		return true
	})
	sort.Strings(accounts)
	capacity := 1
	other := make(map[netip.Addr]int)
	total := len(accounts)
	for _, ip := range ips {
		n := max(0, int(stats.allocationLoad(ip)-stats.GetForAllocation(ip)))
		other[ip] = n
		total += n
	}
	if len(ips) > 0 {
		capacity = max(1, (total+len(ips)-1)/len(ips))
	}
	capacity = min(capacity, r.exposures.activeLimit)
	plan := &ipBalancePlan{view: view, revision: view.Revision(), createdAt: time.Now(), capacity: capacity, assignments: make(map[string]netip.Addr)}
	slots := make(map[netip.Addr][]string)
	eligible := func(ip netip.Addr) bool { return len(byIP[ip]) > 0 && r.exposures.safeIP(ip) && other[ip] < capacity }
	candidates := make(map[string][]netip.Addr)
	for _, account := range accounts {
		lease := current[account]
		previous := lease.EgressIP
		if old != nil {
			if desired, ok := old.assignments[account]; ok && eligible(desired) && r.exposures.canAdd(account, desired, true) {
				previous = desired
			}
		}
		if eligible(previous) && r.exposures.canAdd(account, previous, false) && len(slots[previous])+other[previous] < capacity {
			slots[previous] = append(slots[previous], account)
			plan.assignments[account] = previous
		}
		for _, ip := range r.exposures.previous(account) {
			if eligible(ip) {
				candidates[account] = append(candidates[account], ip)
			}
		}
		sort.Slice(candidates[account], func(i, j int) bool { return candidates[account][i].Less(candidates[account][j]) })
	}
	// Augment historical matches before adding any unfamiliar account-IP edge.
	var augment func(string, map[netip.Addr]bool, map[string]bool) bool
	matchingCapacity := capacity
	augment = func(account string, seenIP map[netip.Addr]bool, seenAccount map[string]bool) bool {
		if seenAccount[account] {
			return false
		}
		seenAccount[account] = true
		for _, ip := range candidates[account] {
			if seenIP[ip] {
				continue
			}
			seenIP[ip] = true
			if len(slots[ip])+other[ip] < matchingCapacity {
				slots[ip] = append(slots[ip], account)
				plan.assignments[account] = ip
				return true
			}
			for j, occupant := range slots[ip] {
				if augment(occupant, seenIP, seenAccount) {
					slots[ip][j] = account
					plan.assignments[account] = ip
					return true
				}
			}
		}
		return false
	}
	for _, account := range accounts {
		if _, ok := plan.assignments[account]; !ok {
			augment(account, make(map[netip.Addr]bool), make(map[string]bool))
		}
	}
	// A small active-load difference is preferable to another lifetime IP.
	matchingCapacity = min(capacity+1, r.exposures.activeLimit)
	for _, account := range accounts {
		if _, ok := plan.assignments[account]; !ok {
			augment(account, make(map[netip.Addr]bool), make(map[string]bool))
		}
	}
	newPerIP := make(map[netip.Addr]int)
	for _, account := range accounts {
		if _, ok := plan.assignments[account]; ok {
			continue
		}
		original := current[account].EgressIP
		proactive := eligible(original)
		var best netip.Addr
		bestLoad := int(^uint(0) >> 1)
		for _, ip := range ips {
			load := len(slots[ip]) + other[ip]
			if load < capacity && load < bestLoad && r.exposures.countIP(ip)+newPerIP[ip] < r.exposures.ipLimit && r.exposures.canAdd(account, ip, proactive) {
				best, bestLoad = ip, load
			}
		}
		if best.IsValid() {
			slots[best] = append(slots[best], account)
			plan.assignments[account] = best
			if !r.exposures.known(account, best) {
				newPerIP[best]++
			}
		}
	}
	// Fresh replacement supply can accept one controlled move per account.
	// Prefer accounts with less lifetime exposure; never move a singleton just
	// to fill an empty exit or override the account's new-IP cooldown.
	sort.SliceStable(accounts, func(i, j int) bool {
		return r.exposures.countAccount(accounts[i]) < r.exposures.countAccount(accounts[j])
	})
	moved := make(map[string]bool)
	for _, ip := range ips {
		if len(slots[ip]) > 0 || r.exposures.countIP(ip) != 0 {
			continue
		}
		chosen := ""
		mostLoaded := 1
		for _, account := range accounts {
			from, ok := plan.assignments[account]
			load := len(slots[from]) + other[from]
			if !ok || moved[account] || load <= mostLoaded || !r.exposures.canAdd(account, ip, true) {
				continue
			}
			chosen, mostLoaded = account, load
		}
		if chosen != "" {
			from := plan.assignments[chosen]
			for j, a := range slots[from] {
				if a == chosen {
					slots[from] = append(slots[from][:j], slots[from][j+1:]...)
					break
				}
			}
			slots[ip] = append(slots[ip], chosen)
			plan.assignments[chosen] = ip
			moved[chosen] = true
		}
	}
	stats.balancePlan.Store(plan)
}

func (r *Router) shouldRebalanceLease(plat *platform.Platform, stats *IPLoadStats, lease Lease, account string) bool {
	if plat.AllocationPolicy != platform.AllocationPolicyPreferIdleIP {
		return false
	}
	if !r.exposures.canAdd(account, lease.EgressIP, false) {
		return true
	}
	if stats.allocationLoad(lease.EgressIP) > int64(r.exposures.activeLimit) {
		return true
	}
	if plan := stats.balancePlan.Load(); plan != nil {
		if desired, ok := plan.assignments[account]; ok {
			return desired != lease.EgressIP
		}
	}
	return stats.allocationLoad(lease.EgressIP) > int64(r.exposures.activeLimit)
}
