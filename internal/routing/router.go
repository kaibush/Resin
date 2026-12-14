package routing

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"math"
	"net/netip"
	"strings"
	"sync"
	"time"

	"github.com/Resinat/Resin/internal/model"
	"github.com/Resinat/Resin/internal/netutil"
	"github.com/Resinat/Resin/internal/node"
	"github.com/Resinat/Resin/internal/platform"
	"github.com/puzpuzpuz/xsync/v4"
)

var (
	ErrPlatformNotFound = errors.New("platform not found")
)

type PoolAccessor interface {
	GetEntry(hash node.Hash) (*node.NodeEntry, bool)
	GetPlatform(id string) (*platform.Platform, bool)
	GetPlatformByName(name string) (*platform.Platform, bool)
	RangePlatforms(fn func(*platform.Platform) bool)
}

// Router handles route selection and lease management.
type Router struct {
	releaseMu            sync.Mutex         // serialize admin releases
	leaseMaintenance     [1024]sync.RWMutex // an IP release locks only shards containing affected accounts
	leaseReleaseCutoffs  map[netip.Addr]int64
	pendingReassignments *xsync.Map[[sha256.Size]byte, leaseExclusions]
	releaseStore         IPLeaseReleaseStore
	stickyIPs            *xsync.Map[[sha256.Size]byte, stickyIPBinding]
	saveStickyIP         func(model.StickyIP) error
	prepareRoute         func(*platform.Platform, node.Hash) error
	verifyNode           func(*platform.Platform, node.Hash) error
	pool                 PoolAccessor
	states               *xsync.Map[string, *PlatformRoutingState]
	globalIPStats        *IPLoadStats
	ipHistory            *ipHistory
	exposures            *ipExposures
	accountExclusions    *accountExclusions
	ipQuarantines        *ipQuarantines
	emergencyNewIPs      *emergencyNewIPs
	anomalyTracker       *anomalyTracker
	degradedTracker      *degradedTracker
	governanceStore      IPGovernanceStore
	quarantineWriteMu    sync.Mutex
	governanceCfgFn      func() GovernanceRuntimeConfig
	staticGovernanceCfg  GovernanceRuntimeConfig
	allocationMu         sync.Mutex // serializes short cross-platform IP reservations
	authorities          func() []string
	p2cWindow            func() time.Duration
	onLeaseEvent         LeaseEventFunc
	nodeTagResolver      func(node.Hash) string
}

type RouterConfig struct {
	AccountIPLimit   int
	IPAccountLimit   int
	IPActiveLimit    int
	NewIPCooldown    time.Duration
	GovernanceConfig func() GovernanceRuntimeConfig
	GovernanceStore  IPGovernanceStore
	SaveIPExposure   func(model.IPHistory) error
	ReleaseStore     IPLeaseReleaseStore
	SaveStickyIP     func(model.StickyIP) error
	SaveIPHistory    func([]model.IPHistory) error
	DeleteIPHistory  func(string) error
	PrepareRoute     func(*platform.Platform, node.Hash) error
	VerifyNode       func(*platform.Platform, node.Hash) error
	Pool             PoolAccessor
	Authorities      func() []string
	P2CWindow        func() time.Duration
	// OnLeaseEvent is called synchronously; handlers must stay lightweight.
	OnLeaseEvent LeaseEventFunc
	// NodeTagResolver resolves a node hash to its display tag ("<Sub>/<Tag>").
	// If nil, NodeTag will be empty.
	NodeTagResolver func(node.Hash) string
}

func NewRouter(cfg RouterConfig) *Router {
	staticCfg := DefaultGovernanceRuntimeConfig()
	if cfg.AccountIPLimit > 0 {
		staticCfg.AccountIPLimit = cfg.AccountIPLimit
	}
	if cfg.IPAccountLimit > 0 {
		staticCfg.IPAccountLimit = cfg.IPAccountLimit
	}
	if cfg.IPActiveLimit > 0 {
		staticCfg.IPActiveLimit = cfg.IPActiveLimit
	}
	if cfg.NewIPCooldown > 0 {
		staticCfg.NewIPCooldown = cfg.NewIPCooldown
	}
	r := &Router{
		leaseReleaseCutoffs:  make(map[netip.Addr]int64),
		pendingReassignments: xsync.NewMap[[sha256.Size]byte, leaseExclusions](),
		releaseStore:         cfg.ReleaseStore,
		stickyIPs:            xsync.NewMap[[sha256.Size]byte, stickyIPBinding](),
		saveStickyIP:         cfg.SaveStickyIP,
		prepareRoute:         cfg.PrepareRoute,
		verifyNode:           cfg.VerifyNode,
		pool:                 cfg.Pool,
		states:               xsync.NewMap[string, *PlatformRoutingState](),
		globalIPStats:        NewIPLoadStats(),
		accountExclusions:    newAccountExclusions(),
		ipQuarantines:        newIPQuarantines(),
		emergencyNewIPs:      newEmergencyNewIPs(),
		anomalyTracker:       newAnomalyTracker(),
		degradedTracker:      newDegradedTracker(),
		governanceStore:      cfg.GovernanceStore,
		governanceCfgFn:      cfg.GovernanceConfig,
		staticGovernanceCfg:  normalizeGovernanceConfig(staticCfg),
		authorities:          cfg.Authorities,
		p2cWindow:            cfg.P2CWindow,
		onLeaseEvent:         cfg.OnLeaseEvent,
		nodeTagResolver:      cfg.NodeTagResolver,
	}
	r.ipHistory = newIPHistory(cfg.SaveIPHistory, cfg.DeleteIPHistory, &r.allocationMu)
	r.exposures = newIPExposures(cfg)
	r.ipHistory.exposures = r.exposures
	return r
}

type RouteResult struct {
	Governed       bool
	PlatformID     string
	PlatformName   string
	NodeHash       node.Hash
	EgressIP       netip.Addr
	NodeTag        string // display tag: "<Subscription>/<Tag>" (DESIGN.md §601)
	LeaseCreated   bool
	DegradedReason string
}

const livePickAttempts = 2 // first pick + one retry

type leaseInvalidationReason int

const (
	leaseInvalidationNone leaseInvalidationReason = iota
	leaseInvalidationExpire
	leaseInvalidationRemove
	leaseInvalidationRebalance
)

func (r *Router) RouteRequest(platName, account, target string) (RouteResult, error) {
	plat, err := r.resolvePlatform(platName)
	if err != nil {
		return RouteResult{}, err
	}

	targetDomain := netutil.ExtractDomain(target)
	state := r.ensurePlatformState(plat.ID)
	var result RouteResult
	if account == "" {
		result, err = r.routeRandom(plat, state, targetDomain)
	} else {
		result, err = r.routeSticky(plat, state, account, targetDomain, time.Now())
	}
	if err != nil {
		return RouteResult{}, err
	}
	result = withPlatformContext(plat, result)
	if r.nodeTagResolver != nil {
		result.NodeTag = r.nodeTagResolver(result.NodeHash)
	}
	return result, nil
}

func withPlatformContext(plat *platform.Platform, res RouteResult) RouteResult {
	res.PlatformID = plat.ID
	res.PlatformName = plat.Name
	return res
}

func (r *Router) resolvePlatform(platName string) (*platform.Platform, error) {
	if platName == "" {
		if p, ok := r.pool.GetPlatform(platform.DefaultPlatformID); ok {
			return p, nil
		}
		return nil, ErrPlatformNotFound
	}
	p, ok := r.pool.GetPlatformByName(platName)
	if !ok {
		return nil, ErrPlatformNotFound
	}
	return p, nil
}

func (r *Router) ensurePlatformState(platformID string) *PlatformRoutingState {
	state, _ := r.states.LoadOrCompute(platformID, func() (*PlatformRoutingState, bool) {
		return r.newPlatformRoutingState(), false
	})
	return state
}

func (r *Router) newPlatformRoutingState() *PlatformRoutingState {
	state := NewPlatformRoutingState()
	state.IPLoadStats.global = r.globalIPStats
	state.IPLoadStats.loadAcrossPlatforms = r.globalIPStats.GetForAllocation
	state.IPLoadStats.historyLoad = r.ipHistory.counts.GetForAllocation
	return state
}

func (r *Router) routeRandom(
	plat *platform.Platform,
	state *PlatformRoutingState,
	targetDomain string,
) (RouteResult, error) {
	if r.prepareRoute != nil {
		if err := r.prepareRoute(plat, node.Zero); err != nil {
			return RouteResult{}, err
		}
	}
	h, ip, err := r.selectLiveRandomRoute(plat, state.IPLoadStats, targetDomain, false, netip.Addr{}, r.unavailableIPs("", nil))
	if err != nil {
		return RouteResult{}, err
	}
	return RouteResult{
		NodeHash:     h,
		EgressIP:     ip,
		LeaseCreated: false,
	}, nil
}

func (r *Router) routeSticky(
	plat *platform.Platform,
	state *PlatformRoutingState,
	account string,
	targetDomain string,
	now time.Time,
) (RouteResult, error) {
	r.prepareIPBalancePlan(plat, state)
	gate := &r.leaseMaintenance[r.leaseShard(account)]
	gate.RLock()
	defer gate.RUnlock()
	nowNs := now.UnixNano()
	var result RouteResult
	var routeErr error

	state.Leases.Compute(account, func(current Lease, loaded bool) (Lease, xsync.ComputeOp) {
		excluded := r.exclusionsFor(plat.ID, account)
		gcfg := r.GovernanceConfig()
		// Try remembered or recorded exits before warming a new node for a miss.
		inDegradedDebounce := loaded && current.allowDegradedReuse(gcfg, nowNs) && !r.isManuallyQuarantined(current.EgressIP, nowNs)
		useCurrent := loaded && !current.IsExpired(time.Now()) && !excluded.excludes(current.EgressIP) && (inDegradedDebounce || (!r.isAccountExcluded(account, current.EgressIP, nowNs) && !r.isQuarantined(current.EgressIP, nowNs)))
		if useCurrent && r.shouldRebalanceLease(plat, state.IPLoadStats, current, account, gcfg, nowNs) {
			useCurrent = false
		}
		if r.prepareRoute != nil && (useCurrent || (!plat.StickyReuseIP && len(excluded) == 0)) {
			h := node.Zero
			if useCurrent {
				h = current.NodeHash
			}
			if err := r.prepareRoute(plat, h); err != nil {
				routeErr = err
				return current, xsync.CancelOp
			}
		}
		// Verification can block; start the new lease TTL after it completes.
		now = time.Now()
		nowNs = now.UnixNano()
		newLease, op, routeResult, err := r.decideStickyLease(
			plat,
			state,
			account,
			targetDomain,
			now,
			nowNs,
			current,
			loaded,
			excluded,
		)
		if err != nil {
			routeErr = err
			return newLease, op
		}
		result = routeResult
		// The replacement lease is valid even if cleanup must be retried on its next hit.
		routeErr = r.completeReassignments(excluded)
		return newLease, op
	})

	return result, routeErr
}

func (r *Router) decideStickyLease(
	plat *platform.Platform,
	state *PlatformRoutingState,
	account string,
	targetDomain string,
	now time.Time,
	nowNs int64,
	current Lease,
	loaded bool,
	excluded leaseExclusions,
) (Lease, xsync.ComputeOp, RouteResult, error) {
	hadPreviousLease := loaded
	invalidation := leaseInvalidationNone
	gcfg := r.GovernanceConfig()

	inDegradedDebounce := loaded && current.allowDegradedReuse(gcfg, nowNs) && !r.isManuallyQuarantined(current.EgressIP, nowNs)
	if loaded && (excluded.excludes(current.EgressIP) || (!inDegradedDebounce && (r.isAccountExcluded(account, current.EgressIP, nowNs) || r.isQuarantined(current.EgressIP, nowNs))) || r.isManuallyQuarantined(current.EgressIP, nowNs)) {
		invalidation = leaseInvalidationRemove
		loaded = false
	}
	if loaded && current.IsExpired(now) {
		invalidation = leaseInvalidationExpire
		loaded = false
	}
	if loaded && r.shouldRebalanceLease(plat, state.IPLoadStats, current, account, gcfg, nowNs) {
		invalidation = leaseInvalidationRebalance
		loaded = false
	}

	if loaded {
		if newLease, hitResult, ok := r.tryLeaseHit(plat, account, current, nowNs); ok {
			if plat.AllocationPolicy == platform.AllocationPolicyPreferIdleIP && !r.exposures.known(account, newLease.EgressIP) {
				if !r.exposures.reserve(account, newLease.EgressIP, gcfg) {
					return current, xsync.CancelOp, RouteResult{}, ErrIPExposureLimit
				}
				if err := r.exposures.record(account, newLease.EgressIP); err != nil {
					return current, xsync.CancelOp, RouteResult{}, err
				}
			}
			if err := r.rememberStickyIP(plat, account, newLease.EgressIP, newLease.CreatedAtNs); err != nil {
				return current, xsync.CancelOp, RouteResult{}, err
			}
			if plat.IPGovernanceEnabled {
				if err := r.ipHistory.record(account, newLease.EgressIP, nil); err != nil {
					return current, xsync.CancelOp, RouteResult{}, err
				}
			}
			return newLease, xsync.UpdateOp, hitResult, nil
		}
		if newLease, rotatedResult, ok := r.tryLeaseSameIPRotation(plat, account, current, targetDomain, nowNs); ok {
			if plat.AllocationPolicy == platform.AllocationPolicyPreferIdleIP && !r.exposures.known(account, newLease.EgressIP) {
				if !r.exposures.reserve(account, newLease.EgressIP, gcfg) {
					return current, xsync.CancelOp, RouteResult{}, ErrIPExposureLimit
				}
				if err := r.exposures.record(account, newLease.EgressIP); err != nil {
					return current, xsync.CancelOp, RouteResult{}, err
				}
			}
			if err := r.rememberStickyIP(plat, account, newLease.EgressIP, newLease.CreatedAtNs); err != nil {
				return current, xsync.CancelOp, RouteResult{}, err
			}
			if plat.IPGovernanceEnabled {
				if err := r.ipHistory.record(account, newLease.EgressIP, nil); err != nil {
					return current, xsync.CancelOp, RouteResult{}, err
				}
			}
			return newLease, xsync.UpdateOp, rotatedResult, nil
		}
		invalidation = leaseInvalidationRemove
	}

	// New bindings reserve their IP atomically across platform views in
	// selectLiveRandomRoute. Node verification runs after that short lock is
	// released, so one slow proxy probe cannot block other account allocations.
	return r.createOrAbortStickyLease(
		plat,
		state,
		account,
		targetDomain,
		current,
		hadPreviousLease,
		invalidation,
		excluded,
	)
}

func (r *Router) createOrAbortStickyLease(
	plat *platform.Platform,
	state *PlatformRoutingState,
	account string,
	targetDomain string,
	previous Lease,
	hadPreviousLease bool,
	invalidation leaseInvalidationReason,
	excluded leaseExclusions,
) (Lease, xsync.ComputeOp, RouteResult, error) {
	gcfg := r.GovernanceConfig()
	newLease, createdResult, isEmergencyNew, err := r.createLease(plat, state, account, targetDomain, previous, excluded)
	if err == nil && plat.AllocationPolicy == platform.AllocationPolicyPreferIdleIP {
		if isEmergencyNew {
			err = r.commitEmergencyExposure(account, newLease)
		} else {
			err = r.exposures.record(account, newLease.EgressIP)
		}
		if err != nil {
			r.releaseSelectionReservation(state.IPLoadStats, newLease.EgressIP, plat.IPGovernanceEnabled)
		}
	}
	if err == nil && createdResult.DegradedReason != "" {
		r.degradedTracker.record(createdResult.DegradedReason, newLease.CreatedAtNs)
	}
	if err == nil {
		err = r.rememberStickyIP(plat, account, newLease.EgressIP, newLease.CreatedAtNs)
		if err != nil {
			r.releaseSelectionReservation(state.IPLoadStats, newLease.EgressIP, plat.IPGovernanceEnabled)
		}
	}
	if err == nil && plat.IPGovernanceEnabled {
		err = r.ipHistory.record(account, newLease.EgressIP, func() {
			state.IPLoadStats.CommitReservation(newLease.EgressIP)
			r.ipHistory.counts.Unreserve(newLease.EgressIP)
		})
		if err != nil {
			r.releaseSelectionReservation(state.IPLoadStats, newLease.EgressIP, true)
		}
	}
	if err != nil {
		// Balancing is optional maintenance. If selecting a replacement fails,
		// retain a still-valid original lease instead of breaking its request.
		nowNs := time.Now().UnixNano()
		canRetain := r.isSafeIP(previous.EgressIP, gcfg, nowNs) && !r.isAccountExcluded(account, previous.EgressIP, nowNs) && r.exposures.canAdd(account, previous.EgressIP, gcfg, false) && state.IPLoadStats.allocationLoad(previous.EgressIP) < int64(gcfg.IPActiveLimit)
		if invalidation == leaseInvalidationRebalance && previous.DegradedUntilNs == 0 && !newLease.EgressIP.IsValid() && canRetain {
			if kept, hit, ok := r.tryLeaseHit(plat, account, previous, nowNs); ok {
				r.allocationMu.Lock()
				canKeep := state.IPLoadStats.allocationLoad(previous.EgressIP) < int64(gcfg.IPActiveLimit) && r.exposures.reserve(account, previous.EgressIP, gcfg)
				if canKeep {
					state.IPLoadStats.Inc(previous.EgressIP)
				}
				r.allocationMu.Unlock()
				if canKeep {
					if saveErr := r.exposures.record(account, previous.EgressIP); saveErr == nil {
						return kept, xsync.UpdateOp, hit, nil
					} else {
						err = saveErr
						state.IPLoadStats.Dec(previous.EgressIP)
					}
				}
			}
		}
		r.cleanupPreviousLease(previous, hadPreviousLease, invalidation, plat.ID, account)
		lease, op := abortLeaseCreate(previous, hadPreviousLease)
		return lease, op, RouteResult{}, err
	}

	r.cleanupPreviousLease(previous, hadPreviousLease, invalidation, plat.ID, account)
	if !plat.IPGovernanceEnabled {
		state.IPLoadStats.CommitReservation(newLease.EgressIP)
	}
	r.emitLeaseEvent(LeaseEvent{
		Type:       LeaseCreate,
		PlatformID: plat.ID,
		Account:    account,
		NodeHash:   newLease.NodeHash,
		EgressIP:   newLease.EgressIP,
	})
	return newLease, xsync.UpdateOp, createdResult, nil
}

func (r *Router) tryLeaseHit(
	plat *platform.Platform,
	account string,
	current Lease,
	nowNs int64,
) (Lease, RouteResult, bool) {
	entry, ok := r.pool.GetEntry(current.NodeHash)
	if !ok || !plat.View().Contains(current.NodeHash) || entry.GetEgressIP().Unmap() != current.EgressIP.Unmap() {
		return Lease{}, RouteResult{}, false
	}

	newLease := current
	newLease.LastAccessedNs = nowNs
	r.emitLeaseEvent(LeaseEvent{
		Type:       LeaseTouch,
		PlatformID: plat.ID,
		Account:    account,
		NodeHash:   current.NodeHash,
		EgressIP:   current.EgressIP,
	})
	return newLease, RouteResult{
		NodeHash:       current.NodeHash,
		EgressIP:       current.EgressIP,
		DegradedReason: current.DegradedReason,
		LeaseCreated:   false,
	}, true
}

func (r *Router) tryLeaseSameIPRotation(
	plat *platform.Platform,
	account string,
	current Lease,
	targetDomain string,
	nowNs int64,
) (Lease, RouteResult, bool) {
	bestHash, ok := chooseSameIPRotationCandidate(
		plat,
		r.pool,
		current.EgressIP,
		targetDomain,
		r.authorities(),
		r.p2cWindow(),
	)
	if !ok {
		return Lease{}, RouteResult{}, false
	}

	if r.verifyNode != nil {
		if err := r.verifyNode(plat, bestHash); err != nil {
			return Lease{}, RouteResult{}, false
		}
		entry, exists := r.pool.GetEntry(bestHash)
		if !exists || !plat.View().Contains(bestHash) || entry.GetEgressIP().Unmap() != current.EgressIP.Unmap() {
			return Lease{}, RouteResult{}, false
		}
	}
	if r.isManuallyQuarantined(current.EgressIP, time.Now().UnixNano()) {
		return Lease{}, RouteResult{}, false
	}
	newLease := current
	newLease.NodeHash = bestHash
	newLease.LastAccessedNs = nowNs
	r.emitLeaseEvent(LeaseEvent{
		Type:       LeaseReplace,
		PlatformID: plat.ID,
		Account:    account,
		NodeHash:   bestHash,
		EgressIP:   current.EgressIP,
	})
	return newLease, RouteResult{
		NodeHash:       bestHash,
		EgressIP:       current.EgressIP,
		DegradedReason: current.DegradedReason,
		LeaseCreated:   false,
	}, true
}

func (r *Router) createLease(
	plat *platform.Platform,
	state *PlatformRoutingState,
	account string,
	targetDomain string,
	previous Lease,
	excluded leaseExclusions,
) (Lease, RouteResult, bool, error) {
	stats := state.IPLoadStats
	retireIP := previous.EgressIP
	var h node.Hash
	var selectedIP netip.Addr
	var degradedReason string
	var isEmergencyNew bool
	var unavailableIPs map[netip.Addr]bool
	if plat.AllocationPolicy != platform.AllocationPolicyPreferIdleIP {
		unavailableIPs = r.unavailableIPs(account, excluded)
	} else if len(excluded) > 0 {
		unavailableIPs = make(map[netip.Addr]bool, len(excluded))
		for _, entry := range excluded {
			unavailableIPs[entry.EgressIP] = true
		}
	}
	if plat.AllocationPolicy == platform.AllocationPolicyPreferIdleIP {
		var err error
		h, selectedIP, degradedReason, isEmergencyNew, err = r.selectBalancedStickyRoute(plat, stats, account, targetDomain, previous, unavailableIPs)
		if err != nil {
			return Lease{}, RouteResult{}, false, err
		}
		retireIP = netip.Addr{}
	} else if plat.StickyReuseIP || len(excluded) > 0 {
		// Retire exactly once, including when preparation or persistence fails.
		if retireIP.IsValid() {
			r.allocationMu.Lock()
			stats.allocationMu.Lock()
			stats.Dec(retireIP)
			stats.allocationMu.Unlock()
			r.allocationMu.Unlock()
			retireIP = netip.Addr{}
		}
		var preferredIP netip.Addr
		if plat.StickyReuseIP {
			preferredIP = r.preferredStickyIP(account, previous)
			if unavailableIPs[preferredIP] {
				preferredIP = netip.Addr{}
			}
		}
		if len(excluded) > 0 {
			h, selectedIP = r.selectReassignmentRoute(plat, stats, account, excluded[0].AccountHash, preferredIP, targetDomain, unavailableIPs)
		} else if reused, _, ok := r.selectStickyIPRoute(plat, stats, preferredIP, targetDomain); ok {
			h, selectedIP = reused, preferredIP
		}
		if !selectedIP.IsValid() && r.prepareRoute != nil {
			view := plat.View()
			revision := view.Revision()
			if err := r.prepareRoute(plat, node.Zero); err != nil {
				return Lease{}, RouteResult{}, false, err
			}
			if current := plat.View(); len(excluded) > 0 && (current != view || current.Revision() != revision) {
				h, selectedIP = r.selectReassignmentRoute(plat, stats, account, excluded[0].AccountHash, preferredIP, targetDomain, unavailableIPs)
			}
		}
		if selectedIP.IsValid() {
			r.reserveStickyIP(plat, stats, selectedIP)
		}
	}
	if !selectedIP.IsValid() {
		var err error
		h, selectedIP, err = r.selectLiveRandomRoute(plat, stats, targetDomain, true, retireIP, unavailableIPs)
		if err != nil {
			return Lease{}, RouteResult{}, false, err
		}
	}
	// Start a full TTL after potentially slow verification.
	now := time.Now()
	nowNs := now.UnixNano()
	ttl := plat.StickyTTLNs
	if ttl <= 0 {
		ttl = int64(24 * time.Hour) // Default safeguard
	}

	lease := Lease{
		NodeHash:       h,
		EgressIP:       selectedIP,
		CreatedAtNs:    nowNs,
		ExpiryNs:       now.Add(time.Duration(ttl)).UnixNano(),
		LastAccessedNs: nowNs,
	}
	if degradedReason != "" {
		lease.DegradedUntilNs = nowNs + int64(degradedLeaseDebounceWindow)
		lease.DegradedReason = degradedReason
	}
	return lease, RouteResult{
		NodeHash:       lease.NodeHash,
		EgressIP:       lease.EgressIP,
		LeaseCreated:   true,
		DegradedReason: degradedReason,
	}, isEmergencyNew, nil
}

func (r *Router) cleanupPreviousLease(
	lease Lease,
	hadPreviousLease bool,
	invalidation leaseInvalidationReason,
	platformID string,
	account string,
) {
	if !hadPreviousLease {
		return
	}
	// The old lease's load was removed under allocationMu before choosing its
	// replacement, so it cannot bias the new least-loaded-IP decision.
	switch invalidation {
	case leaseInvalidationExpire:
		r.emitLeaseEvent(LeaseEvent{
			Type:        LeaseExpire,
			PlatformID:  platformID,
			Account:     account,
			NodeHash:    lease.NodeHash,
			EgressIP:    lease.EgressIP,
			CreatedAtNs: lease.CreatedAtNs,
		})
	case leaseInvalidationRemove, leaseInvalidationRebalance:
		r.emitLeaseEvent(LeaseEvent{
			Type:        LeaseRemove,
			PlatformID:  platformID,
			Account:     account,
			NodeHash:    lease.NodeHash,
			EgressIP:    lease.EgressIP,
			CreatedAtNs: lease.CreatedAtNs,
		})
	}
}

func abortLeaseCreate(current Lease, hadPreviousLease bool) (Lease, xsync.ComputeOp) {
	if hadPreviousLease {
		return current, xsync.DeleteOp
	}
	return current, xsync.CancelOp
}

func (r *Router) emitLeaseEvent(event LeaseEvent) {
	if r.onLeaseEvent != nil {
		r.onLeaseEvent(event)
	}
}

func (r *Router) selectLiveRandomRoute(
	plat *platform.Platform,
	stats *IPLoadStats,
	targetDomain string,
	reserveLease bool,
	retireIP netip.Addr,
	unavailableIPs map[netip.Addr]bool,
) (node.Hash, netip.Addr, error) {
	var lastMissing node.Hash
	reserveHistory := reserveLease && plat.IPGovernanceEnabled
	balanceIPs := reserveHistory || len(unavailableIPs) > 0 || plat.AllocationPolicy == platform.AllocationPolicyPreferIdleIP
	if balanceIPs {
		// A cold pool snapshot can range over all routable nodes. Build it before
		// taking the allocator mutex so one initial request does not hold up all
		// concurrent sticky allocations while it groups unique IPs.
		stats.candidateNodes(plat.View(), r.pool)
	}
	for i := 0; i < livePickAttempts; i++ {
		// Historical balancing is opt-in. Disabled platforms keep their
		// configured node policy, including PREFER_IDLE_IP when selected.
		reserve := reserveLease
		if reserve {
			r.allocationMu.Lock()
			stats.allocationMu.Lock()
			if retireIP.IsValid() {
				stats.Dec(retireIP)
				retireIP = netip.Addr{}
			}
		}
		h, err := randomRoute(plat, stats, r.pool, targetDomain, r.authorities(), r.p2cWindow(), reserveLease, unavailableIPs)
		if err != nil {
			if reserve {
				stats.allocationMu.Unlock()
				r.allocationMu.Unlock()
			}
			return node.Zero, netip.Addr{}, err
		}
		entry, ok := r.pool.GetEntry(h)
		if ok {
			selectedIP := entry.GetEgressIP().Unmap()
			if reserve {
				stats.Reserve(selectedIP)
				r.globalIPStats.Reserve(selectedIP)
				if reserveHistory {
					r.ipHistory.counts.Reserve(selectedIP)
				}
				stats.allocationMu.Unlock()
				r.allocationMu.Unlock()
			}
			if balanceIPs && (!selectedIP.IsValid() || unavailableIPs[selectedIP] || !plat.View().Contains(h)) {
				stats.InvalidateCandidateSnapshot()
				if reserve {
					r.releaseSelectionReservation(stats, selectedIP, reserveHistory)
				}
				continue
			}
			if r.verifyNode != nil {
				if err := r.verifyNode(plat, h); err != nil {
					if reserve {
						r.releaseSelectionReservation(stats, selectedIP, reserveHistory)
					}
					return node.Zero, netip.Addr{}, err
				}
			}
			currentIP := entry.GetEgressIP().Unmap()
			if !currentIP.IsValid() || r.isQuarantined(currentIP, time.Now().UnixNano()) || (balanceIPs && (!plat.View().Contains(h) || currentIP != selectedIP)) || (r.verifyNode != nil && !entry.IsHealthy()) {
				if balanceIPs {
					stats.InvalidateCandidateSnapshot()
				}
				if reserve {
					r.releaseSelectionReservation(stats, selectedIP, reserveHistory)
				}
				continue
			}
			return h, currentIP, nil
		}
		if reserve {
			stats.allocationMu.Unlock()
			r.allocationMu.Unlock()
		}
		lastMissing = h
	}
	if lastMissing != node.Zero {
		return node.Zero, netip.Addr{}, fmt.Errorf("%w: selected node %s no longer in pool", ErrNoAvailableNodes, lastMissing.Hex())
	}
	return node.Zero, netip.Addr{}, ErrNoAvailableNodes
}

func (r *Router) releaseSelectionReservation(stats *IPLoadStats, ip netip.Addr, history bool) {
	stats.ReleaseReservation(ip)
	r.globalIPStats.ReleaseReservation(ip)
	if history {
		r.ipHistory.counts.ReleaseReservation(ip)
	}
}

func chooseSameIPRotationCandidate(
	plat *platform.Platform,
	pool PoolAccessor,
	targetIP netip.Addr,
	targetDomain string,
	authorities []string,
	window time.Duration,
) (node.Hash, bool) {
	bestKnownHash := node.Zero
	bestKnownLatency := time.Duration(math.MaxInt64)
	fallbackHash := node.Zero

	plat.View().Range(func(h node.Hash) bool {
		entry, ok := pool.GetEntry(h)
		if !ok || entry.GetEgressIP().Unmap() != targetIP.Unmap() {
			return true
		}
		if fallbackHash == node.Zero {
			fallbackHash = h
		}

		latency, hasLatency := sameIPCandidateLatency(entry, targetDomain, authorities, window)
		if hasLatency && latency < bestKnownLatency {
			bestKnownLatency = latency
			bestKnownHash = h
		}
		return true
	})

	if bestKnownHash != node.Zero {
		return bestKnownHash, true
	}
	if fallbackHash != node.Zero {
		return fallbackHash, true
	}
	return node.Zero, false
}

func sameIPCandidateLatency(
	entry *node.NodeEntry,
	targetDomain string,
	authorities []string,
	window time.Duration,
) (time.Duration, bool) {
	now := time.Now()
	if latency, ok := lookupRecentDomainLatency(entry, targetDomain, now, window); ok {
		return latency, true
	}

	if latency, ok := averageRecentAuthorityLatency(entry, authorities, now, window); ok {
		return latency, true
	}
	return 0, false
}

// ReadLease implements weak persistence read.
func (r *Router) ReadLease(key model.LeaseKey) *model.Lease {
	state, ok := r.states.Load(key.PlatformID)
	if !ok {
		return nil
	}
	lease, ok := state.Leases.GetLease(key.Account)
	if !ok {
		return nil
	}
	return &model.Lease{
		PlatformID:     key.PlatformID,
		Account:        key.Account,
		NodeHash:       lease.NodeHash.Hex(),
		EgressIP:       lease.EgressIP.String(),
		CreatedAtNs:    lease.CreatedAtNs,
		ExpiryNs:       lease.ExpiryNs,
		LastAccessedNs: lease.LastAccessedNs,
	}
}

// UpsertLease writes or replaces a lease for (platform_id, account).
// It updates per-IP lease counters and emits LeaseCreate/LeaseReplace events.
func (r *Router) UpsertLease(ml model.Lease) error {
	platformID := strings.TrimSpace(ml.PlatformID)
	if platformID == "" {
		return errors.New("platform_id is required")
	}
	account := strings.TrimSpace(ml.Account)
	if account == "" {
		return errors.New("account is required")
	}
	gate := &r.leaseMaintenance[r.leaseShard(account)]
	gate.RLock()
	// Explicit lease inheritance must also respect an outstanding move.
	excluded := r.exclusionsFor(platformID, account)
	parsedIP, _ := netip.ParseAddr(ml.EgressIP)
	nowNs := time.Now().UnixNano()
	isPreferIdle := false
	if p, ok := r.pool.GetPlatform(platformID); ok && p != nil && p.AllocationPolicy == platform.AllocationPolicyPreferIdleIP {
		isPreferIdle = true
	}
	if r.governsPlatform(platformID) || isPreferIdle || len(excluded) > 0 || (parsedIP.IsValid() && (r.isQuarantined(parsedIP, nowNs) || r.isAccountExcluded(account, parsedIP, nowNs))) {
		gate.RUnlock()
		p, ok := r.pool.GetPlatform(platformID)
		if !ok {
			return ErrPlatformNotFound
		}
		// The external Grok policy callback was removed. Resin owns allocation
		// and chooses from this platform's current routable IP pool locally.
		_, err := r.RouteRequest(p.Name, account, "")
		return err
	}

	defer gate.RUnlock()
	h, err := node.ParseHex(ml.NodeHash)
	if err != nil {
		return fmt.Errorf("parse node_hash: %w", err)
	}
	ip, err := netip.ParseAddr(ml.EgressIP)
	if err != nil {
		return fmt.Errorf("parse egress_ip: %w", err)
	}

	state := r.ensurePlatformState(platformID)
	lease := Lease{
		NodeHash:       h,
		EgressIP:       ip,
		CreatedAtNs:    ml.CreatedAtNs,
		ExpiryNs:       ml.ExpiryNs,
		LastAccessedNs: ml.LastAccessedNs,
	}

	var saveErr error
	eventType := LeaseCreate
	state.Leases.Compute(account, func(current Lease, loaded bool) (Lease, xsync.ComputeOp) {
		if plat, ok := r.pool.GetPlatform(platformID); ok {
			if saveErr = r.rememberStickyIP(plat, account, lease.EgressIP, lease.CreatedAtNs); saveErr != nil {
				return current, xsync.CancelOp
			}
		}
		if loaded {
			state.Leases.stats.Dec(current.EgressIP)
			eventType = LeaseReplace
		}
		state.Leases.stats.Inc(lease.EgressIP)
		return lease, xsync.UpdateOp
	})

	if saveErr != nil {
		return saveErr
	}
	r.emitLeaseEvent(LeaseEvent{
		Type:       eventType,
		PlatformID: platformID,
		Account:    account,
		NodeHash:   lease.NodeHash,
		EgressIP:   lease.EgressIP,
	})
	return nil
}

// SnapshotIPLoad returns a best-effort point-in-time IP load snapshot for a platform.
// If the platform has no routing state yet, it returns an empty snapshot.
func (r *Router) SnapshotIPLoad(platformID string) map[netip.Addr]int64 {
	state, ok := r.states.Load(platformID)
	if !ok {
		return map[netip.Addr]int64{}
	}
	return state.IPLoadStats.Snapshot()
}

// LeaseIPCount returns the best-effort active lease count for an IP across all
// platforms. It reads per-IP atomic counters and never walks account leases.
// Expired entries are removed by the bounded lease sweeper.
func (r *Router) LeaseIPCount(ip netip.Addr) int64 {
	if !ip.IsValid() {
		return 0
	}
	return r.globalIPStats.Get(ip.Unmap())
}

// RestoreLeases restores leases from persistence during bootstrap.
func (r *Router) RestoreLeases(leases []model.Lease) {
	nowNs := time.Now().UnixNano()
	for _, ml := range leases {
		h, err := node.ParseHex(ml.NodeHash)
		if err != nil {
			continue
		}
		ip, err := netip.ParseAddr(ml.EgressIP)
		if err != nil {
			continue
		}

		if cutoff, ok := r.leaseReleaseCutoffs[ip.Unmap()]; ok && ml.CreatedAtNs <= cutoff {
			continue
		}
		if r.isQuarantined(ip, nowNs) || r.isAccountExcluded(ml.Account, ip, nowNs) {
			continue
		}

		state, _ := r.states.LoadOrCompute(ml.PlatformID, func() (*PlatformRoutingState, bool) {
			return r.newPlatformRoutingState(), false
		})

		// The durable global binding is authoritative over the weak lease
		// cache. A delayed lease flush on another platform must not undo it.
		if plat, ok := r.pool.GetPlatform(ml.PlatformID); ok && plat.StickyReuseIP {
			if saved, ok := r.stickyIPs.Load(sha256.Sum256([]byte(ml.Account))); ok && saved.IP != ip.Unmap() {
				continue
			}
		}

		l := Lease{
			NodeHash:       h,
			EgressIP:       ip,
			CreatedAtNs:    ml.CreatedAtNs,
			ExpiryNs:       ml.ExpiryNs,
			LastAccessedNs: ml.LastAccessedNs,
		}
		// Directly insert into table and stats
		state.Leases.CreateLease(ml.Account, l)
	}
}

// LeaseCount returns the current number of sticky leases without walking the
// account map. Periodic metric collection uses this constant-time count.
func (r *Router) LeaseCount(platformID string) int {
	state, ok := r.states.Load(platformID)
	if !ok {
		return 0
	}
	return state.Leases.Size()
}

// RangeLeases iterates over all leases for a platform.
// Returns false if the platform has no routing state.
func (r *Router) RangeLeases(platformID string, fn func(account string, lease Lease) bool) bool {
	state, ok := r.states.Load(platformID)
	if !ok {
		return false
	}
	state.Leases.Range(fn)
	return true
}

// DeleteLease removes a single lease by platform and account.
// Returns true if a lease was deleted. Emits a LeaseRemove event.
func (r *Router) DeleteLease(platformID, account string) bool {
	gate := &r.leaseMaintenance[r.leaseShard(account)]
	gate.RLock()
	defer gate.RUnlock()
	return r.deleteLease(platformID, account)
}

func (r *Router) deleteLease(platformID, account string) bool {
	state, ok := r.states.Load(platformID)
	if !ok {
		return false
	}
	lease, deleted := state.Leases.DeleteLease(account)
	if !deleted {
		return false
	}
	r.emitLeaseEvent(LeaseEvent{
		Type:        LeaseRemove,
		PlatformID:  platformID,
		Account:     account,
		NodeHash:    lease.NodeHash,
		EgressIP:    lease.EgressIP,
		CreatedAtNs: lease.CreatedAtNs,
	})
	return true
}

// DeleteAllLeases removes all leases for a platform.
// Returns the number of leases deleted. Emits a LeaseRemove event for each.
func (r *Router) DeleteAllLeases(platformID string) int {
	count := 0
	r.RangeLeases(platformID, func(account string, _ Lease) bool {
		if r.DeleteLease(platformID, account) {
			count++
		}
		return true
	})
	return count
}
