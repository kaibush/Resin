package routing

import (
	"hash/maphash"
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
	nodeCount   int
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
	gcfg := r.GovernanceConfig()
	nowNs := time.Now().UnixNano()
	old = stats.balancePlan.Load()
	if old != nil && old.view == view && old.revision == view.Revision() && time.Since(old.createdAt) < 30*time.Minute {
		return
	}
	byIP := stats.candidateNodes(view, r.pool)
	ips := make([]netip.Addr, 0, len(byIP))
	historyCounts := make(map[netip.Addr]int, len(byIP))
	for ip := range byIP {
		count := r.exposures.countIP(ip)
		if ip.IsValid() && count <= gcfg.IPAccountLimit && !r.isQuarantined(ip, nowNs) {
			ips = append(ips, ip)
			historyCounts[ip] = count
		}
	}
	sort.Slice(ips, func(i, j int) bool { return ips[i].Less(ips[j]) })
	current := make(map[string]Lease, state.Leases.Size())
	accounts := make([]string, 0, state.Leases.Size())
	state.Leases.Range(func(account string, lease Lease) bool {
		current[account] = lease
		accounts = append(accounts, account)
		return true
	})
	sort.Strings(accounts)
	capacity := 1
	other := make(map[netip.Addr]int, len(ips))
	total := len(accounts)
	for _, ip := range ips {
		n := max(0, int(stats.allocationLoad(ip)-stats.GetForAllocation(ip)))
		other[ip] = n
		total += n
	}
	if len(ips) > 0 {
		capacity = max(1, (total+len(ips)-1)/len(ips))
	}
	capacity = min(capacity, gcfg.IPActiveLimit)
	plan := &ipBalancePlan{view: view, revision: view.Revision(), createdAt: time.Now(), capacity: capacity, assignments: make(map[string]netip.Addr, len(accounts))}
	plan.nodeCount = len(byIP)
	slots := make(map[netip.Addr][]string, len(ips))
	eligible := func(ip netip.Addr) bool {
		load, ok := other[ip]
		return ok && load < capacity
	}
	for _, account := range accounts {
		lease := current[account]
		previous := lease.EgressIP
		if old != nil {
			if desired, ok := old.assignments[account]; ok && lease.CreatedAtNs <= old.createdAt.UnixNano() && eligible(desired) && !r.isAccountExcluded(account, desired, nowNs) && r.exposures.canAdd(account, desired, gcfg, true) {
				previous = desired
			}
		}
		if eligible(previous) && !r.isAccountExcluded(account, previous, nowNs) && r.exposures.canAdd(account, previous, gcfg, false) && len(slots[previous])+other[previous] < capacity {
			slots[previous] = append(slots[previous], account)
			plan.assignments[account] = previous
		}
	}
	planSeed := maphash.MakeSeed()
	tieKeys := make(map[netip.Addr]uint64)
	candidates := make(map[string][]netip.Addr)
	historicalCandidates := func(account string) []netip.Addr {
		if cached, ok := candidates[account]; ok {
			return cached
		}
		excluded := r.accountExclusions.activeMap(account, nowNs)
		history := r.exposures.previous(account)
		choices := history[:0]
		for _, ip := range history {
			if _, blocked := excluded[ip]; eligible(ip) && !blocked {
				choices = append(choices, ip)
				if _, known := tieKeys[ip]; !known {
					tieKeys[ip] = maphash.String(planSeed, ip.String())
				}
			}
		}
		sort.Slice(choices, func(left, right int) bool {
			ci := historyCounts[choices[left]]
			cj := historyCounts[choices[right]]
			if ci != cj {
				return ci < cj
			}
			hi := tieKeys[choices[left]]
			hj := tieKeys[choices[right]]
			if hi != hj {
				return hi < hj
			}
			return choices[left].Less(choices[right])
		})
		candidates[account] = choices
		return choices
	}
	// Augment historical matches before adding any unfamiliar account-IP edge.
	var augment func(string, map[netip.Addr]bool, map[string]bool) bool
	matchingCapacity := capacity
	augment = func(account string, seenIP map[netip.Addr]bool, seenAccount map[string]bool) bool {
		if seenAccount[account] {
			return false
		}
		seenAccount[account] = true
		for _, ip := range historicalCandidates(account) {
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
	matchingCapacity = min(capacity+1, gcfg.IPActiveLimit)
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
		proactive := eligible(original) && !r.isAccountExcluded(account, original, nowNs)
		var best netip.Addr
		bestLoad := int(^uint(0) >> 1)
		for _, ip := range ips {
			if r.isAccountExcluded(account, ip, nowNs) {
				continue
			}
			load := len(slots[ip]) + other[ip]
			if load < capacity && load < bestLoad && r.exposures.countIP(ip)+newPerIP[ip] < gcfg.IPAccountLimit && r.exposures.canAdd(account, ip, gcfg, proactive) {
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
	var accountCounts map[string]int
	moved := make(map[string]bool)
	for _, ip := range ips {
		if len(slots[ip]) > 0 || historyCounts[ip] != 0 {
			continue
		}
		if accountCounts == nil {
			accountCounts = make(map[string]int, len(accounts))
			for _, account := range accounts {
				accountCounts[account] = r.exposures.countAccount(account)
			}
			sort.SliceStable(accounts, func(left, right int) bool {
				return accountCounts[accounts[left]] < accountCounts[accounts[right]]
			})
		}
		chosen := ""
		mostLoaded := 1
		for _, account := range accounts {
			from, ok := plan.assignments[account]
			load := len(slots[from]) + other[from]
			if !ok || moved[account] || load <= mostLoaded || r.isAccountExcluded(account, ip, nowNs) || !r.exposures.canAdd(account, ip, gcfg, true) {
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

func (r *Router) shouldRebalanceLease(plat *platform.Platform, stats *IPLoadStats, lease Lease, account string, gcfg GovernanceRuntimeConfig, nowNs int64) bool {
	if plat.AllocationPolicy != platform.AllocationPolicyPreferIdleIP {
		return false
	}
	if lease.DegradedUntilNs != 0 {
		return !lease.allowDegradedReuse(gcfg, nowNs) || r.isManuallyQuarantined(lease.EgressIP, nowNs)
	}
	if !r.isSafeIP(lease.EgressIP, gcfg, nowNs) || r.isAccountExcluded(account, lease.EgressIP, nowNs) {
		return true
	}
	if !r.exposures.canAdd(account, lease.EgressIP, gcfg, false) {
		return true
	}
	if stats.allocationLoad(lease.EgressIP) > int64(gcfg.IPActiveLimit) {
		return true
	}
	if plan := stats.balancePlan.Load(); plan != nil {
		if lease.CreatedAtNs > plan.createdAt.UnixNano() {
			return false
		}
		if desired, ok := plan.assignments[account]; ok {
			if !r.isSafeIP(desired, gcfg, nowNs) || r.isAccountExcluded(account, desired, nowNs) {
				return false
			}
			return desired != lease.EgressIP
		}
	}
	return false
}
