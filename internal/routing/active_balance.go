package routing

import (
	"math/rand/v2"
	"net/netip"
	"time"

	"github.com/Resinat/Resin/internal/node"
	"github.com/Resinat/Resin/internal/platform"
)

const balancedPickAttempts = 4

type capacitySample struct {
	plan             *ipBalancePlan
	exposureRevision uint64
	changes          uint64
	validUntilNs     int64
	count, load      int64
	ipLimit          int
}

func (r *Router) historicalCapacity(stats *IPLoadStats, nodes map[netip.Addr][]node.Hash, cfg GovernanceRuntimeConfig, nowNs int64) int64 {
	plan := stats.balancePlan.Load()
	sample := &stats.historicalCapacity
	changes := r.globalIPStats.loadChanges.Load()
	revision := r.exposures.revision.Load()
	cacheable := plan != nil && plan.revision == plan.view.Revision() && plan.nodeCount == len(nodes)
	if cacheable && sample.plan == plan && sample.exposureRevision == revision && sample.ipLimit == cfg.IPAccountLimit && sample.count > 0 {
		delta := int64(changes - sample.changes)
		low := max(0, sample.load-delta) / sample.count
		high := (sample.load + delta) / sample.count
		if low == high && nowNs < sample.validUntilNs {
			return min(1+low, int64(cfg.IPActiveLimit))
		}
	}
	next := capacitySample{exposureRevision: revision, changes: changes, ipLimit: cfg.IPAccountLimit, validUntilNs: 1<<63 - 1}
	for ip := range nodes {
		if entry, blocked := r.ipQuarantines.get(ip, nowNs); blocked {
			if entry.ExpiresAtNs > 0 {
				next.validUntilNs = min(next.validUntilNs, entry.ExpiresAtNs)
			}
			continue
		}
		if r.exposures.countIP(ip) <= cfg.IPAccountLimit {
			next.count++
			next.load += max(0, stats.allocationLoad(ip))
		}
	}
	if cacheable {
		next.plan = plan
		*sample = next
	}
	return min(1+next.load/max(next.count, 1), int64(cfg.IPActiveLimit))
}

func (r *Router) rotationCapacity(stats *IPLoadStats, nodes map[netip.Addr][]node.Hash, account string, excluded func(netip.Addr) bool, cfg GovernanceRuntimeConfig, nowNs int64, rotating bool) (int64, int64, bool) {
	canAdd := r.exposures.countAccountWithReserved(account) < cfg.AccountIPLimit &&
		(!rotating || r.emergencyNewIPs.available(account, nowNs, cfg.AccountRotationNewIPMax))
	var historicalCount, historicalLoad, newCount, newLoad int64
	for ip := range nodes {
		if excluded(ip) || !r.isSafeIP(ip, cfg, nowNs) {
			continue
		}
		load := max(int64(0), stats.allocationLoad(ip))
		historicalCount++
		historicalLoad += load
		if canAdd && !r.exposures.known(account, ip) && r.exposures.countIPWithReserved(ip) < cfg.IPAccountLimit {
			newCount++
			newLoad += load
		}
	}
	capacity := func(load, count int64) int64 {
		return min(1+load/max(count, 1), int64(cfg.IPActiveLimit))
	}
	return capacity(historicalLoad, historicalCount), capacity(newLoad, newCount), canAdd
}

// A stable supply plan comes first; fallback reuses historical exits within
// active capacity before spending a new lifetime account-IP relationship.
func (r *Router) selectBalancedStickyRoute(
	plat *platform.Platform,
	stats *IPLoadStats,
	account, target string,
	previous Lease,
	unavailableIPs map[netip.Addr]bool,
) (node.Hash, netip.Addr, string, bool, error) {
	if unavailableIPs == nil {
		unavailableIPs = make(map[netip.Addr]bool)
	}
	gcfg := r.GovernanceConfig()
	nowNs := time.Now().UnixNano()
	activeAccountExclusions := r.accountExclusions.activeMap(account, nowNs)

	isExcluded := func(ip netip.Addr) bool {
		if unavailableIPs[ip] {
			return true
		}
		if len(activeAccountExclusions) > 0 {
			if _, ok := activeAccountExclusions[ip]; ok {
				return true
			}
		}
		return false
	}

	retireIP := previous.EgressIP
	remembered := netip.Addr{}
	if plat.StickyReuseIP {
		remembered = r.preferredStickyIP(account, previous)
	}
	historical := r.exposures.previous(account)
	for attempt := 0; attempt < balancedPickAttempts; attempt++ {
		byIP := stats.candidateNodes(plat.View(), r.pool)
		nowNs = time.Now().UnixNano()
		r.allocationMu.Lock()
		stats.allocationMu.Lock()
		if retireIP.IsValid() {
			stats.Dec(retireIP)
			retireIP = netip.Addr{}
		}
		var selected netip.Addr
		var degradedReason string
		var isEmergencyNew bool

		proactive := len(byIP[previous.EgressIP]) > 0 && !isExcluded(previous.EgressIP) && r.isSafeIP(previous.EgressIP, gcfg, nowNs)
		isAccountRotation := len(activeAccountExclusions) > 0 && !proactive

		pickWithProactive := func(ip netip.Addr, checkProactive bool) bool {
			if !ip.IsValid() || len(byIP[ip]) == 0 || isExcluded(ip) || !r.isSafeIP(ip, gcfg, nowNs) || stats.allocationLoad(ip) >= int64(gcfg.IPActiveLimit) || !r.exposures.canAdd(account, ip, gcfg, checkProactive) || !r.exposures.reserve(account, ip, gcfg) {
				return false
			}
			selected = ip
			return true
		}

		// Tier 0: stable balance plan
		if plan := stats.balancePlan.Load(); plan != nil {
			if ip, ok := plan.assignments[account]; ok && (!isAccountRotation || r.exposures.known(account, ip)) {
				pickWithProactive(ip, proactive)
			}
		}

		var capacityHist, capacityNew int64
		var canTier3New bool
		capacityReady := false
		loadCapacity := func() {
			if capacityReady {
				return
			}
			capacityHist, capacityNew, canTier3New = r.rotationCapacity(stats, byIP, account, isExcluded, gcfg, nowNs, isAccountRotation)
			capacityReady = true
		}

		// Tier 1: remembered sticky IP
		if !selected.IsValid() && len(byIP[remembered]) > 0 && !isExcluded(remembered) && r.isSafeIP(remembered, gcfg, nowNs) && r.exposures.known(account, remembered) {
			load := stats.allocationLoad(remembered)
			if load > 0 && load < int64(gcfg.IPActiveLimit) {
				if len(unavailableIPs) == 0 && len(activeAccountExclusions) == 0 {
					capacityHist = r.historicalCapacity(stats, byIP, gcfg, nowNs)
				} else {
					loadCapacity()
				}
			}
			if load == 0 || load < capacityHist {
				pickWithProactive(remembered, false)
			}
		}

		// Tier 2: historical IP reuse with 4-level sort (load ASC, H(i) ASC, anomaly ASC, random reservoir)
		if !selected.IsValid() {
			bestLoad := int64(^uint64(0) >> 1)
			bestHist := int(^uint(0) >> 1)
			bestAnom := int(^uint(0) >> 1)
			ties := 0
			var best netip.Addr
			for _, ip := range historical {
				if len(byIP[ip]) == 0 || isExcluded(ip) || !r.isSafeIP(ip, gcfg, nowNs) {
					continue
				}
				load := stats.allocationLoad(ip)
				if load >= int64(gcfg.IPActiveLimit) || load > bestLoad {
					continue
				}
				hist := r.exposures.countIP(ip)
				anom := r.anomalyTracker.weight(ip, gcfg.AnomalyWindow, nowNs)
				if load < bestLoad ||
					(load == bestLoad && hist < bestHist) ||
					(load == bestLoad && hist == bestHist && anom < bestAnom) {
					best, bestLoad, bestHist, bestAnom, ties = ip, load, hist, anom, 1
				} else if load == bestLoad && hist == bestHist && anom == bestAnom {
					ties++
					if rand.IntN(ties) == 0 {
						best = ip
					}
				}
			}
			if best.IsValid() && bestLoad >= 2 {
				loadCapacity()
			}
			slack := int64(1)
			if !canTier3New {
				slack++
			}
			if best.IsValid() && (bestLoad < 2 || bestLoad < capacityHist+slack) {
				pickWithProactive(best, false)
			}
		}

		// Tier 3: controlled new IP allocation
		if !selected.IsValid() {
			loadCapacity()
		}
		if !selected.IsValid() && canTier3New {
			maxPass := int64(0)
			if !proactive {
				maxPass = 1
			}
			for pass := int64(0); pass <= maxPass && !selected.IsValid(); pass++ {
				capLimit := min(capacityNew+pass, int64(gcfg.IPActiveLimit))
				bestLoad := int64(^uint64(0) >> 1)
				bestVirginPenalty := 2
				bestHist := int(^uint(0) >> 1)
				bestAnom := int(^uint(0) >> 1)
				ties := 0
				var best netip.Addr
				for ip := range byIP {
					if isExcluded(ip) || !r.isSafeIP(ip, gcfg, nowNs) {
						continue
					}
					if r.exposures.countIPWithReserved(ip) >= gcfg.IPAccountLimit {
						continue
					}
					load := stats.allocationLoad(ip)
					if load >= capLimit {
						continue
					}
					if !r.exposures.canAdd(account, ip, gcfg, proactive) {
						continue
					}
					hist := r.exposures.countIP(ip)
					virginPenalty := 0
					if isAccountRotation && gcfg.ProtectVirginIPsOnRotation && hist == 0 {
						virginPenalty = 1
					}
					anom := r.anomalyTracker.weight(ip, gcfg.AnomalyWindow, nowNs)
					better := load < bestLoad ||
						(load == bestLoad && virginPenalty < bestVirginPenalty) ||
						(load == bestLoad && virginPenalty == bestVirginPenalty && hist < bestHist) ||
						(load == bestLoad && virginPenalty == bestVirginPenalty && hist == bestHist && anom < bestAnom)
					if better {
						best, bestLoad, bestVirginPenalty, bestHist, bestAnom, ties = ip, load, virginPenalty, hist, anom, 1
					} else if load == bestLoad && virginPenalty == bestVirginPenalty && hist == bestHist && anom == bestAnom {
						ties++
						if rand.IntN(ties) == 0 {
							best = ip
						}
					}
				}
				if best.IsValid() {
					pickWithProactive(best, proactive)
				}
			}
		}

		// Tier 4: Soft-fallback keep-alive ladder (when StrictFailClosed == false)
		if !selected.IsValid() && !gcfg.StrictFailClosed {
			// 4a: FALLBACK_OVER_CAPACITY (historical, non-excluded, safe, relax capacity/activeLimit)
			{
				bestLoad := int64(^uint64(0) >> 1)
				bestHist := int(^uint(0) >> 1)
				ties := 0
				var best netip.Addr
				for _, ip := range historical {
					if len(byIP[ip]) == 0 || isExcluded(ip) || !r.isSafeIP(ip, gcfg, nowNs) {
						continue
					}
					load := stats.allocationLoad(ip)
					hist := r.exposures.countIP(ip)
					if load < bestLoad || (load == bestLoad && hist < bestHist) {
						best, bestLoad, bestHist, ties = ip, load, hist, 1
					} else if load == bestLoad && hist == bestHist {
						ties++
						if rand.IntN(ties) == 0 {
							best = ip
						}
					}
				}
				if best.IsValid() && r.exposures.reserve(account, best, gcfg) {
					selected = best
					degradedReason = DegradedFallbackOverCapacity
				}
			}
			// 4b: FALLBACK_ROTATION_BUDGET (relax rotation budget/cooldown, keep D(a)<limit, H(i)<limit, non-excluded, non-quarantined)
			if !selected.IsValid() && r.exposures.countAccountWithReserved(account) < gcfg.AccountIPLimit {
				bestLoad := int64(^uint64(0) >> 1)
				bestHist := int(^uint(0) >> 1)
				ties := 0
				var best netip.Addr
				for ip := range byIP {
					if isExcluded(ip) || !r.isSafeIP(ip, gcfg, nowNs) {
						continue
					}
					if r.exposures.countIPWithReserved(ip) >= gcfg.IPAccountLimit {
						continue
					}
					load := stats.allocationLoad(ip)
					hist := r.exposures.countIP(ip)
					if load < bestLoad || (load == bestLoad && hist < bestHist) {
						best, bestLoad, bestHist, ties = ip, load, hist, 1
					} else if load == bestLoad && hist == bestHist {
						ties++
						if rand.IntN(ties) == 0 {
							best = ip
						}
					}
				}
				if best.IsValid() && r.exposures.reserve(account, best, gcfg) {
					selected = best
					degradedReason = DegradedFallbackRotationBudget
				}
			}
			// 4c: FALLBACK_EXCLUDED_IP (account's excluded historical IPs, non-quarantined, H(i)<=limit; oldest exclusion first)
			if !selected.IsValid() && len(activeAccountExclusions) > 0 {
				var best netip.Addr
				var bestCreated int64 = 1<<63 - 1
				bestLoad := int64(^uint64(0) >> 1)
				for _, ip := range historical {
					if len(byIP[ip]) == 0 || unavailableIPs[ip] || !r.isSafeIP(ip, gcfg, nowNs) {
						continue
					}
					excl, ok := activeAccountExclusions[ip]
					if !ok {
						continue
					}
					load := stats.allocationLoad(ip)
					if excl.CreatedAtNs < bestCreated || (excl.CreatedAtNs == bestCreated && load < bestLoad) {
						best, bestCreated, bestLoad = ip, excl.CreatedAtNs, load
					}
				}
				if best.IsValid() && r.exposures.reserve(account, best, gcfg) {
					selected = best
					degradedReason = DegradedFallbackExcludedIP
				}
			}
			// 4d: FALLBACK_EXPOSURE_LIMIT (relax exposure limits & auto quarantine; respect manual hard quarantine)
			if !selected.IsValid() {
				pick4d := func(candidates []netip.Addr) netip.Addr {
					bestLoad := int64(^uint64(0) >> 1)
					bestHist := int(^uint(0) >> 1)
					ties := 0
					var best netip.Addr
					for _, ip := range candidates {
						if len(byIP[ip]) == 0 || unavailableIPs[ip] || r.isManuallyQuarantined(ip, nowNs) {
							continue
						}
						load := stats.allocationLoad(ip)
						hist := r.exposures.countIP(ip)
						if load < bestLoad || (load == bestLoad && hist < bestHist) {
							best, bestLoad, bestHist, ties = ip, load, hist, 1
						} else if load == bestLoad && hist == bestHist {
							ties++
							if rand.IntN(ties) == 0 {
								best = ip
							}
						}
					}
					return best
				}
				best := pick4d(historical)
				if !best.IsValid() {
					allIPs := make([]netip.Addr, 0, len(byIP))
					for ip := range byIP {
						allIPs = append(allIPs, ip)
					}
					best = pick4d(allIPs)
				}
				if best.IsValid() {
					r.exposures.reserveForce(account, best)
					selected = best
					degradedReason = DegradedFallbackExposureLimit
				}
			}
		}

		if selected.IsValid() && isAccountRotation && !r.exposures.known(account, selected) {
			limit := gcfg.AccountRotationNewIPMax
			if degradedReason != "" && !gcfg.StrictFailClosed {
				limit = -1
			}
			isEmergencyNew = r.emergencyNewIPs.reserve(account, selected, nowNs, limit)
			if !isEmergencyNew {
				r.exposures.release(account, selected)
				selected = netip.Addr{}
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
					return node.Zero, netip.Addr{}, "", false, err
				}
				continue
			}
			if gcfg.StrictFailClosed {
				if isAccountRotation {
					return node.Zero, netip.Addr{}, "", false, ErrIPRotationExhausted
				}
				return node.Zero, netip.Addr{}, "", false, ErrIPExposureLimit
			}
			return node.Zero, netip.Addr{}, "", false, ErrNoAvailableNodes
		}
		if h, _, ok := r.selectStickyIPRoute(plat, stats, selected, target); ok {
			return h, selected, degradedReason, isEmergencyNew, nil
		}
		r.releaseSelectionReservation(stats, selected, plat.IPGovernanceEnabled)
		r.exposures.release(account, selected)
		if isEmergencyNew {
			r.emergencyNewIPs.finish(account, selected, 0)
		}
		unavailableIPs[selected] = true
		stats.InvalidateCandidateSnapshot()
		if r.prepareRoute != nil {
			if err := r.prepareRoute(plat, node.Zero); err != nil {
				return node.Zero, netip.Addr{}, "", false, err
			}
		}
	}
	return node.Zero, netip.Addr{}, "", false, ErrNoAvailableNodes
}
