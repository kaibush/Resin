package routing

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"net/netip"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/Resinat/Resin/internal/model"
	"github.com/Resinat/Resin/internal/platform"
)

var ErrIPRotationExhausted = fmt.Errorf("%w: IP rotation candidates exhausted", ErrNoAvailableNodes)

const (
	DegradedFallbackOverCapacity   = "FALLBACK_OVER_CAPACITY"
	DegradedFallbackRotationBudget = "FALLBACK_ROTATION_BUDGET"
	DegradedFallbackExcludedIP     = "FALLBACK_EXCLUDED_IP"
	DegradedFallbackExposureLimit  = "FALLBACK_EXPOSURE_LIMIT"

	maxActiveExclusionsPerAccount = 32
	degradedLeaseDebounceWindow   = 60 * time.Second
	autoQuarantineHardCap         = 50
	autoQuarantineMaxPerHour      = 10
	waveStrikeWindow              = 15 * time.Minute
	waveStrikeDistinctIPThreshold = 15
	waveSuspendDuration           = time.Hour
	emergencyNewIPWindow          = 24 * time.Hour
	degradedStatsWindow           = 24 * time.Hour
)

// GovernanceRuntimeConfig is a lock-free snapshot of hot-updatable IP governance settings.
type GovernanceRuntimeConfig struct {
	AccountIPLimit             int
	IPAccountLimit             int
	IPActiveLimit              int
	NewIPCooldown              time.Duration
	StrictFailClosed           bool
	AccountIPAvoidTTL          time.Duration
	AccountRotationNewIPMax    int
	ProtectVirginIPsOnRotation bool
	AutoQuarantineMode         string
	AnomalyWindow              time.Duration
	QuarantineWeightThreshold  int
	AutoQuarantineTTL          time.Duration
	AutoQuarantineMaxPercent   int
}

func DefaultGovernanceRuntimeConfig() GovernanceRuntimeConfig {
	return GovernanceRuntimeConfig{
		AccountIPLimit:             150,
		IPAccountLimit:             100,
		IPActiveLimit:              10,
		NewIPCooldown:              24 * time.Hour,
		StrictFailClosed:           false,
		AccountIPAvoidTTL:          48 * time.Hour,
		AccountRotationNewIPMax:    2,
		ProtectVirginIPsOnRotation: true,
		AutoQuarantineMode:         "audit",
		AnomalyWindow:              24 * time.Hour,
		QuarantineWeightThreshold:  3,
		AutoQuarantineTTL:          48 * time.Hour,
		AutoQuarantineMaxPercent:   2,
	}
}

func normalizeGovernanceConfig(cfg GovernanceRuntimeConfig) GovernanceRuntimeConfig {
	def := DefaultGovernanceRuntimeConfig()
	if cfg.AccountIPLimit <= 0 {
		cfg.AccountIPLimit = def.AccountIPLimit
	}
	if cfg.IPAccountLimit <= 0 {
		cfg.IPAccountLimit = def.IPAccountLimit
	}
	if cfg.IPActiveLimit <= 0 {
		cfg.IPActiveLimit = def.IPActiveLimit
	}
	if cfg.NewIPCooldown <= 0 {
		cfg.NewIPCooldown = def.NewIPCooldown
	}
	if cfg.AccountIPAvoidTTL <= 0 {
		cfg.AccountIPAvoidTTL = def.AccountIPAvoidTTL
	}
	if cfg.AccountRotationNewIPMax < 0 {
		cfg.AccountRotationNewIPMax = def.AccountRotationNewIPMax
	}
	mode := strings.TrimSpace(strings.ToLower(cfg.AutoQuarantineMode))
	if mode != "off" && mode != "audit" && mode != "enforce" {
		mode = def.AutoQuarantineMode
	}
	cfg.AutoQuarantineMode = mode
	if cfg.AnomalyWindow <= 0 {
		cfg.AnomalyWindow = def.AnomalyWindow
	}
	if cfg.QuarantineWeightThreshold <= 0 {
		cfg.QuarantineWeightThreshold = def.QuarantineWeightThreshold
	}
	if cfg.AutoQuarantineTTL <= 0 {
		cfg.AutoQuarantineTTL = def.AutoQuarantineTTL
	}
	if cfg.AutoQuarantineMaxPercent <= 0 {
		cfg.AutoQuarantineMaxPercent = def.AutoQuarantineMaxPercent
	}
	return cfg
}

// IPGovernanceStore persists account exclusions, IP quarantines, and emergency new-IP records.
type IPGovernanceStore interface {
	UpsertAccountIPExclusions(entries []model.AccountIPExclusion) error
	DeleteAccountIPExclusions(accountHash [sha256.Size]byte, egressIP string) error
	DeleteExpiredAccountIPExclusions(nowNs int64) error
	UpsertIPQuarantines(entries []model.IPQuarantine) error
	DeleteIPQuarantine(egressIP string) error
	DeleteExpiredIPQuarantines(nowNs int64) error
	SaveAccountEmergencyNewIP(entry model.AccountEmergencyNewIP) error
	DeleteOldAccountEmergencyNewIPs(beforeNs int64) error
}

// --- accountExclusions (leaf lock) ---

type accountExclusions struct {
	mu        sync.RWMutex
	byAccount map[[sha256.Size]byte]map[netip.Addr]model.AccountIPExclusion
}

func newAccountExclusions() *accountExclusions {
	return &accountExclusions{
		byAccount: make(map[[sha256.Size]byte]map[netip.Addr]model.AccountIPExclusion),
	}
}

func (e *accountExclusions) restore(entry model.AccountIPExclusion) {
	if !entry.EgressIP.IsValid() {
		return
	}
	ip := entry.EgressIP.Unmap()
	entry.EgressIP = ip
	e.mu.Lock()
	defer e.mu.Unlock()
	m := e.byAccount[entry.AccountHash]
	if m == nil {
		m = make(map[netip.Addr]model.AccountIPExclusion)
		e.byAccount[entry.AccountHash] = m
	}
	m[ip] = entry
	e.enforceLimitLocked(entry.AccountHash, m)
}

func (e *accountExclusions) upsert(entries []model.AccountIPExclusion) {
	if len(entries) == 0 {
		return
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	for _, entry := range entries {
		if !entry.EgressIP.IsValid() {
			continue
		}
		ip := entry.EgressIP.Unmap()
		entry.EgressIP = ip
		m := e.byAccount[entry.AccountHash]
		if m == nil {
			m = make(map[netip.Addr]model.AccountIPExclusion)
			e.byAccount[entry.AccountHash] = m
		}
		m[ip] = entry
		e.enforceLimitLocked(entry.AccountHash, m)
	}
}

func (e *accountExclusions) enforceLimitLocked(digest [sha256.Size]byte, m map[netip.Addr]model.AccountIPExclusion) {
	for len(m) > maxActiveExclusionsPerAccount {
		var earliestIP netip.Addr
		var earliestExp int64 = 1<<63 - 1
		for ip, item := range m {
			if item.ExpiresAtNs < earliestExp || (item.ExpiresAtNs == earliestExp && (!earliestIP.IsValid() || ip.Less(earliestIP))) {
				earliestExp = item.ExpiresAtNs
				earliestIP = ip
			}
		}
		if !earliestIP.IsValid() {
			break
		}
		delete(m, earliestIP)
	}
	if len(m) == 0 {
		delete(e.byAccount, digest)
	}
}

func (e *accountExclusions) isExcluded(account string, ip netip.Addr, nowNs int64) bool {
	if !ip.IsValid() {
		return false
	}
	digest := sha256.Sum256([]byte(account))
	ip = ip.Unmap()
	e.mu.RLock()
	defer e.mu.RUnlock()
	item, ok := e.byAccount[digest][ip]
	return ok && item.ExpiresAtNs > nowNs
}

func (e *accountExclusions) activeMap(account string, nowNs int64) map[netip.Addr]model.AccountIPExclusion {
	digest := sha256.Sum256([]byte(account))
	e.mu.RLock()
	defer e.mu.RUnlock()
	m := e.byAccount[digest]
	if len(m) == 0 {
		return nil
	}
	out := make(map[netip.Addr]model.AccountIPExclusion, len(m))
	for ip, item := range m {
		if item.ExpiresAtNs > nowNs {
			out[ip] = item
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func (e *accountExclusions) activeList(account string, nowNs int64) []model.AccountIPExclusion {
	m := e.activeMap(account, nowNs)
	if len(m) == 0 {
		return nil
	}
	out := make([]model.AccountIPExclusion, 0, len(m))
	for _, item := range m {
		out = append(out, item)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].CreatedAtNs != out[j].CreatedAtNs {
			return out[i].CreatedAtNs < out[j].CreatedAtNs
		}
		return out[i].EgressIP.Less(out[j].EgressIP)
	})
	return out
}

func (e *accountExclusions) clear(account string, ip netip.Addr) {
	digest := sha256.Sum256([]byte(account))
	e.mu.Lock()
	defer e.mu.Unlock()
	if !ip.IsValid() {
		delete(e.byAccount, digest)
		return
	}
	if m := e.byAccount[digest]; m != nil {
		delete(m, ip.Unmap())
		if len(m) == 0 {
			delete(e.byAccount, digest)
		}
	}
}

func (e *accountExclusions) cleanup(nowNs int64) {
	e.mu.Lock()
	defer e.mu.Unlock()
	for digest, m := range e.byAccount {
		for ip, item := range m {
			if item.ExpiresAtNs <= nowNs {
				delete(m, ip)
			}
		}
		if len(m) == 0 {
			delete(e.byAccount, digest)
		}
	}
}

// --- ipQuarantines (leaf lock) ---

type ipQuarantines struct {
	mu   sync.RWMutex
	byIP map[netip.Addr]model.IPQuarantine
}

func newIPQuarantines() *ipQuarantines {
	return &ipQuarantines{
		byIP: make(map[netip.Addr]model.IPQuarantine),
	}
}

func (q *ipQuarantines) restore(entry model.IPQuarantine) {
	if !entry.EgressIP.IsValid() {
		return
	}
	ip := entry.EgressIP.Unmap()
	entry.EgressIP = ip
	q.mu.Lock()
	defer q.mu.Unlock()
	q.byIP[ip] = entry
}

func (q *ipQuarantines) upsert(entries []model.IPQuarantine) {
	q.mu.Lock()
	defer q.mu.Unlock()
	for _, entry := range entries {
		if !entry.EgressIP.IsValid() {
			continue
		}
		ip := entry.EgressIP.Unmap()
		entry.EgressIP = ip
		q.byIP[ip] = entry
	}
}

func (q *ipQuarantines) get(ip netip.Addr, nowNs int64) (model.IPQuarantine, bool) {
	if !ip.IsValid() {
		return model.IPQuarantine{}, false
	}
	ip = ip.Unmap()
	q.mu.RLock()
	defer q.mu.RUnlock()
	entry, ok := q.byIP[ip]
	if !ok {
		return model.IPQuarantine{}, false
	}
	if entry.ExpiresAtNs > 0 && entry.ExpiresAtNs <= nowNs {
		return model.IPQuarantine{}, false
	}
	return entry, true
}

func (q *ipQuarantines) isQuarantined(ip netip.Addr, nowNs int64) bool {
	_, ok := q.get(ip, nowNs)
	return ok
}

func (q *ipQuarantines) isManuallyQuarantined(ip netip.Addr, nowNs int64) bool {
	entry, ok := q.get(ip, nowNs)
	return ok && entry.Mode == "manual"
}

func (q *ipQuarantines) delete(ip netip.Addr) {
	if !ip.IsValid() {
		return
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	delete(q.byIP, ip.Unmap())
}

func (q *ipQuarantines) list(nowNs int64) []model.IPQuarantine {
	q.mu.RLock()
	defer q.mu.RUnlock()
	out := make([]model.IPQuarantine, 0, len(q.byIP))
	for _, entry := range q.byIP {
		if entry.ExpiresAtNs == 0 || entry.ExpiresAtNs > nowNs {
			out = append(out, entry)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		return out[i].EgressIP.Less(out[j].EgressIP)
	})
	return out
}

func (q *ipQuarantines) autoCount(nowNs int64) int {
	q.mu.RLock()
	defer q.mu.RUnlock()
	n := 0
	for _, entry := range q.byIP {
		if entry.Mode == "auto" && (entry.ExpiresAtNs == 0 || entry.ExpiresAtNs > nowNs) {
			n++
		}
	}
	return n
}

func (q *ipQuarantines) cleanup(nowNs int64) {
	q.mu.Lock()
	defer q.mu.Unlock()
	for ip, entry := range q.byIP {
		if entry.ExpiresAtNs > 0 && entry.ExpiresAtNs <= nowNs {
			delete(q.byIP, ip)
		}
	}
}

// --- emergencyNewIPs (leaf lock) ---

type emergencyNewIPs struct {
	mu        sync.RWMutex
	byAccount map[[sha256.Size]byte][]model.AccountEmergencyNewIP
	pending   map[[sha256.Size]byte]map[netip.Addr]bool
}

func newEmergencyNewIPs() *emergencyNewIPs {
	return &emergencyNewIPs{
		byAccount: make(map[[sha256.Size]byte][]model.AccountEmergencyNewIP),
		pending:   make(map[[sha256.Size]byte]map[netip.Addr]bool),
	}
}

func (e *emergencyNewIPs) restore(entry model.AccountEmergencyNewIP) {
	if !entry.EgressIP.IsValid() {
		return
	}
	entry.EgressIP = entry.EgressIP.Unmap()
	e.mu.Lock()
	defer e.mu.Unlock()
	e.byAccount[entry.AccountHash] = append(e.byAccount[entry.AccountHash], entry)
}

func (e *emergencyNewIPs) reserve(account string, ip netip.Addr, nowNs int64, limit int) bool {
	digest := sha256.Sum256([]byte(account))
	e.mu.Lock()
	defer e.mu.Unlock()
	pending := e.pending[digest]
	if pending[ip] || (limit >= 0 && len(pending)+e.usedLocked(digest, nowNs) >= limit) {
		return false
	}
	if pending == nil {
		pending = make(map[netip.Addr]bool)
		e.pending[digest] = pending
	}
	pending[ip] = true
	return true
}

func (e *emergencyNewIPs) finish(account string, ip netip.Addr, committedAt int64) {
	digest := sha256.Sum256([]byte(account))
	e.mu.Lock()
	defer e.mu.Unlock()
	delete(e.pending[digest], ip)
	if len(e.pending[digest]) == 0 {
		delete(e.pending, digest)
	}
	if committedAt > 0 {
		e.byAccount[digest] = append(e.byAccount[digest], model.AccountEmergencyNewIP{AccountHash: digest, EgressIP: ip, CreatedAtNs: committedAt})
	}
}

func (e *emergencyNewIPs) count24h(account string, nowNs int64) int {
	digest := sha256.Sum256([]byte(account))
	e.mu.RLock()
	defer e.mu.RUnlock()
	return e.usedLocked(digest, nowNs)
}

func (e *emergencyNewIPs) available(account string, nowNs int64, limit int) bool {
	digest := sha256.Sum256([]byte(account))
	e.mu.RLock()
	defer e.mu.RUnlock()
	return len(e.pending[digest])+e.usedLocked(digest, nowNs) < limit
}

func (e *emergencyNewIPs) usedLocked(digest [sha256.Size]byte, nowNs int64) int {
	cutoff := nowNs - int64(emergencyNewIPWindow)
	n := 0
	for _, item := range e.byAccount[digest] {
		if item.CreatedAtNs >= cutoff {
			n++
		}
	}
	return n
}

func (e *emergencyNewIPs) cleanup(nowNs int64) {
	cutoff := nowNs - int64(emergencyNewIPWindow)
	e.mu.Lock()
	defer e.mu.Unlock()
	for digest, items := range e.byAccount {
		kept := items[:0]
		for _, item := range items {
			if item.CreatedAtNs >= cutoff {
				kept = append(kept, item)
			}
		}
		if len(kept) == 0 {
			delete(e.byAccount, digest)
		} else {
			e.byAccount[digest] = kept
		}
	}
}

// --- anomalyTracker (leaf lock) ---

type anomalyStrike struct {
	episodeID string
	weight    int
	tsNs      int64
}

type anomalyTracker struct {
	mu                    sync.Mutex
	byIP                  map[netip.Addr]map[[sha256.Size]byte]anomalyStrike
	recentAutoQuarantines []int64
	recentStrikeIPs       map[netip.Addr]int64
	suspendedUntilNs      int64
}

func newAnomalyTracker() *anomalyTracker {
	return &anomalyTracker{
		byIP:            make(map[netip.Addr]map[[sha256.Size]byte]anomalyStrike),
		recentStrikeIPs: make(map[netip.Addr]int64),
	}
}

func (a *anomalyTracker) recordTentative(ip netip.Addr, account string, episodeID string, window time.Duration, nowNs int64) int {
	if !ip.IsValid() {
		return 0
	}
	ip = ip.Unmap()
	digest := sha256.Sum256([]byte(account))
	a.mu.Lock()
	defer a.mu.Unlock()
	a.pruneLocked(window, nowNs)

	a.recentStrikeIPs[ip] = nowNs
	if len(a.recentStrikeIPs) > waveStrikeDistinctIPThreshold {
		a.suspendedUntilNs = max(a.suspendedUntilNs, nowNs+int64(waveSuspendDuration))
	}

	m := a.byIP[ip]
	if m == nil {
		m = make(map[[sha256.Size]byte]anomalyStrike)
		a.byIP[ip] = m
	}
	if existing, ok := m[digest]; ok {
		if existing.weight < 1 {
			existing.weight = 1
		}
		if episodeID != "" {
			existing.episodeID = episodeID
		}
		existing.tsNs = nowNs
		m[digest] = existing
	} else {
		m[digest] = anomalyStrike{episodeID: episodeID, weight: 1, tsNs: nowNs}
	}
	return a.weightLocked(ip, window, nowNs)
}

func (a *anomalyTracker) recordRecovered(ips []netip.Addr, account string, episodeID string, window time.Duration, nowNs int64) map[netip.Addr]int {
	digest := sha256.Sum256([]byte(account))
	a.mu.Lock()
	defer a.mu.Unlock()
	a.pruneLocked(window, nowNs)
	weights := make(map[netip.Addr]int, len(ips))
	for _, rawIP := range ips {
		if !rawIP.IsValid() {
			continue
		}
		ip := rawIP.Unmap()
		strike, found := a.byIP[ip][digest]
		if !found || strike.episodeID != episodeID || strike.weight != 1 {
			continue
		}
		a.recentStrikeIPs[ip] = nowNs
		if len(a.recentStrikeIPs) > waveStrikeDistinctIPThreshold {
			a.suspendedUntilNs = max(a.suspendedUntilNs, nowNs+int64(waveSuspendDuration))
		}
		a.byIP[ip][digest] = anomalyStrike{episodeID: episodeID, weight: 2, tsNs: nowNs}
		weights[ip] = a.weightLocked(ip, window, nowNs)
	}
	return weights
}

func (a *anomalyTracker) revokeEpisode(account string, episodeID string) {
	if episodeID == "" {
		return
	}
	digest := sha256.Sum256([]byte(account))
	a.mu.Lock()
	defer a.mu.Unlock()
	for ip, m := range a.byIP {
		if strike, ok := m[digest]; ok && strike.episodeID == episodeID && strike.weight == 1 {
			delete(m, digest)
			if len(m) == 0 {
				delete(a.byIP, ip)
			}
		}
	}
}

func (a *anomalyTracker) clearIP(ip netip.Addr) {
	if !ip.IsValid() {
		return
	}
	ip = ip.Unmap()
	a.mu.Lock()
	defer a.mu.Unlock()
	delete(a.byIP, ip)
	delete(a.recentStrikeIPs, ip)
}

func (a *anomalyTracker) weight(ip netip.Addr, window time.Duration, nowNs int64) int {
	if !ip.IsValid() {
		return 0
	}
	ip = ip.Unmap()
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.weightLocked(ip, window, nowNs)
}

func (a *anomalyTracker) weightLocked(ip netip.Addr, window time.Duration, nowNs int64) int {
	cutoff := nowNs - int64(window)
	total := 0
	for _, strike := range a.byIP[ip] {
		if strike.tsNs >= cutoff {
			total += strike.weight
		}
	}
	return total
}

func (a *anomalyTracker) isSuspended(nowNs int64) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.suspendedUntilNs > nowNs
}

func (a *anomalyTracker) tryConsumeAutoQuarantineBudget(nowNs int64, currentAutoCount, safePoolSize, maxPercent int) (allowed bool, suspended bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.pruneLocked(24*time.Hour, nowNs)
	if a.suspendedUntilNs > nowNs {
		return false, true
	}
	if currentAutoCount >= autoQuarantineHardCap {
		return false, false
	}
	if len(a.recentAutoQuarantines) >= autoQuarantineMaxPerHour {
		return false, false
	}
	if safePoolSize > 0 {
		maxAllowed := min(autoQuarantineHardCap, max(1, safePoolSize*maxPercent/100))
		if currentAutoCount >= maxAllowed {
			return false, false
		}
	}
	a.recentAutoQuarantines = append(a.recentAutoQuarantines, nowNs)
	return true, false
}

func (a *anomalyTracker) pruneLocked(window time.Duration, nowNs int64) {
	cutoff := nowNs - int64(window)
	for ip, m := range a.byIP {
		for digest, strike := range m {
			if strike.tsNs < cutoff {
				delete(m, digest)
			}
		}
		if len(m) == 0 {
			delete(a.byIP, ip)
		}
	}
	strikeCutoff := nowNs - int64(waveStrikeWindow)
	for ip, ts := range a.recentStrikeIPs {
		if ts < strikeCutoff {
			delete(a.recentStrikeIPs, ip)
		}
	}
	hourCutoff := nowNs - int64(time.Hour)
	kept := a.recentAutoQuarantines[:0]
	for _, ts := range a.recentAutoQuarantines {
		if ts >= hourCutoff {
			kept = append(kept, ts)
		}
	}
	a.recentAutoQuarantines = kept
}

// --- degradedTracker (leaf lock) ---

type degradedEvent struct {
	tsNs   int64
	reason string
}

type degradedTracker struct {
	mu     sync.Mutex
	events []degradedEvent
}

func newDegradedTracker() *degradedTracker {
	return &degradedTracker{}
}

func (d *degradedTracker) record(reason string, nowNs int64) {
	if reason == "" {
		return
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	d.pruneLocked(nowNs)
	d.events = append(d.events, degradedEvent{tsNs: nowNs, reason: reason})
}

func (d *degradedTracker) summary24h(nowNs int64) (int, map[string]int) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.pruneLocked(nowNs)
	byReason := make(map[string]int)
	for _, ev := range d.events {
		byReason[ev.reason]++
	}
	return len(d.events), byReason
}

func (d *degradedTracker) pruneLocked(nowNs int64) {
	cutoff := nowNs - int64(degradedStatsWindow)
	idx := 0
	for idx < len(d.events) && d.events[idx].tsNs < cutoff {
		idx++
	}
	if idx > 0 {
		d.events = append(d.events[:0], d.events[idx:]...)
	}
}

// --- Router governance helpers & API methods ---

func (r *Router) GovernanceConfig() GovernanceRuntimeConfig {
	if r.governanceCfgFn != nil {
		return normalizeGovernanceConfig(r.governanceCfgFn())
	}
	return r.staticGovernanceCfg
}

func (r *Router) InvalidateBalancePlans() {
	r.states.Range(func(_ string, state *PlatformRoutingState) bool {
		if state != nil && state.IPLoadStats != nil {
			state.IPLoadStats.balancePlan.Store(nil)
		}
		return true
	})
}

func (r *Router) isQuarantined(ip netip.Addr, nowNs int64) bool {
	return r.ipQuarantines != nil && r.ipQuarantines.isQuarantined(ip, nowNs)
}

func (r *Router) unavailableIPs(account string, excluded leaseExclusions) map[netip.Addr]bool {
	nowNs := time.Now().UnixNano()
	blocked := make(map[netip.Addr]bool, len(excluded))
	for _, entry := range excluded {
		blocked[entry.EgressIP.Unmap()] = true
	}
	if account != "" {
		for ip := range r.accountExclusions.activeMap(account, nowNs) {
			blocked[ip] = true
		}
	}
	quarantines := r.ipQuarantines
	quarantines.mu.RLock()
	defer quarantines.mu.RUnlock()
	for ip, entry := range quarantines.byIP {
		if entry.ExpiresAtNs == 0 || entry.ExpiresAtNs > nowNs {
			blocked[ip] = true
		}
	}
	return blocked
}

func (r *Router) isManuallyQuarantined(ip netip.Addr, nowNs int64) bool {
	return r.ipQuarantines != nil && r.ipQuarantines.isManuallyQuarantined(ip, nowNs)
}

func (r *Router) isAccountExcluded(account string, ip netip.Addr, nowNs int64) bool {
	return r.accountExclusions != nil && r.accountExclusions.isExcluded(account, ip, nowNs)
}

func (r *Router) isSafeIP(ip netip.Addr, gcfg GovernanceRuntimeConfig, nowNs int64) bool {
	return ip.IsValid() && r.exposures.countIP(ip) <= gcfg.IPAccountLimit && !r.isQuarantined(ip, nowNs)
}

func (r *Router) RestoreAccountIPExclusion(entry model.AccountIPExclusion) {
	r.accountExclusions.restore(entry)
}

func (r *Router) RestoreIPQuarantine(entry model.IPQuarantine) {
	r.ipQuarantines.restore(entry)
}

func (r *Router) RestoreAccountEmergencyNewIP(entry model.AccountEmergencyNewIP) {
	r.emergencyNewIPs.restore(entry)
}

func (r *Router) CleanupGovernanceState(nowNs int64) {
	r.accountExclusions.cleanup(nowNs)
	r.ipQuarantines.cleanup(nowNs)
	r.emergencyNewIPs.cleanup(nowNs)
	if r.governanceStore != nil {
		_ = r.governanceStore.DeleteExpiredAccountIPExclusions(nowNs)
		_ = r.governanceStore.DeleteExpiredIPQuarantines(nowNs)
		_ = r.governanceStore.DeleteOldAccountEmergencyNewIPs(nowNs - int64(emergencyNewIPWindow))
	}
}

func (r *Router) safePoolCount(gcfg GovernanceRuntimeConfig, nowNs int64) int {
	seen := make(map[netip.Addr]struct{})
	r.pool.RangePlatforms(func(p *platform.Platform) bool {
		state, ok := r.states.Load(p.ID)
		if !ok {
			return true
		}
		for ip := range state.IPLoadStats.candidateNodes(p.View(), r.pool) {
			if r.isSafeIP(ip, gcfg, nowNs) {
				seen[ip] = struct{}{}
			}
		}
		return true
	})
	return len(seen)
}

// RotateAccountLeaseRequest defines the input for atomic account lease rotation.
type RotateAccountLeaseRequest struct {
	PlatformID      string
	Account         string
	ExcludeCurrent  bool
	ExcludeIPs      []netip.Addr
	Reason          string
	AvoidTTLSeconds int64
	EpisodeID       string
	Attempt         int
}

// RotateAccountLeaseResult defines the output of atomic account lease rotation.
type RotateAccountLeaseResult struct {
	PlatformID                    string   `json:"platform_id"`
	Account                       string   `json:"account"`
	ReleasedLeases                int      `json:"released_leases"`
	PreviousIP                    string   `json:"previous_ip"`
	ExcludedIPs                   []string `json:"excluded_ips"`
	AvoidUntil                    string   `json:"avoid_until"`
	HistoricalCandidatesRemaining int      `json:"historical_candidates_remaining"`
	CanAllocateNewIP              bool     `json:"can_allocate_new_ip"`
	StrictFailClosed              bool     `json:"strict_fail_closed"`
	WouldDegradeNextRoute         bool     `json:"would_degrade_next_route"`
	IPQuarantineTriggered         bool     `json:"ip_quarantine_triggered"`
	QuarantinedIPs                []string `json:"quarantined_ips"`
	AutoQuarantineSuspended       bool     `json:"auto_quarantine_suspended"`
}

func (r *Router) RotateAccountLease(req RotateAccountLeaseRequest) (RotateAccountLeaseResult, error) {
	plat, ok := r.pool.GetPlatform(req.PlatformID)
	if !ok {
		return RotateAccountLeaseResult{}, ErrPlatformNotFound
	}
	account := strings.TrimSpace(req.Account)
	if account == "" {
		return RotateAccountLeaseResult{}, errors.New("account is required")
	}
	gcfg := r.GovernanceConfig()
	now := time.Now()
	nowNs := now.UnixNano()
	ttl := gcfg.AccountIPAvoidTTL
	if req.AvoidTTLSeconds > 0 {
		ttl = time.Duration(req.AvoidTTLSeconds) * time.Second
	}
	expiresAtNs := nowNs + int64(ttl)
	reason := strings.TrimSpace(req.Reason)
	if reason == "" {
		reason = "manual_rotate"
	}

	var previousIP netip.Addr
	released := 0
	excludeSet := make(map[netip.Addr]struct{})
	for _, ip := range req.ExcludeIPs {
		if ip.IsValid() {
			excludeSet[ip.Unmap()] = struct{}{}
		}
	}

	// Lock order: leaseMaintenance[shard].Lock -> state.Leases -> leaf locks.
	// Unlock before anomaly/quarantine evaluation.
	gate := &r.leaseMaintenance[r.leaseShard(account)]
	gate.Lock()
	if state, ok := r.states.Load(plat.ID); ok {
		if cur, exists := state.Leases.leases.Load(account); exists && cur.EgressIP.IsValid() {
			previousIP = cur.EgressIP.Unmap()
		}
	}
	if req.ExcludeCurrent {
		if previousIP.IsValid() {
			excludeSet[previousIP] = struct{}{}
		} else if len(excludeSet) == 0 {
			if saved, ok := r.stickyIPs.Load(sha256.Sum256([]byte(account))); ok && saved.IP.IsValid() {
				excludeSet[saved.IP.Unmap()] = struct{}{}
				previousIP = saved.IP.Unmap()
			}
		}
	}

	digest := sha256.Sum256([]byte(account))
	excludedList := make([]netip.Addr, 0, len(excludeSet))
	for ip := range excludeSet {
		excludedList = append(excludedList, ip)
	}
	sort.Slice(excludedList, func(i, j int) bool { return excludedList[i].Less(excludedList[j]) })

	entries := make([]model.AccountIPExclusion, 0, len(excludedList))
	for _, ip := range excludedList {
		entries = append(entries, model.AccountIPExclusion{
			AccountHash: digest,
			EgressIP:    ip,
			Reason:      reason,
			CreatedAtNs: nowNs,
			ExpiresAtNs: expiresAtNs,
		})
	}
	if r.governanceStore != nil && len(entries) > 0 {
		if err := r.governanceStore.UpsertAccountIPExclusions(entries); err != nil {
			gate.Unlock()
			return RotateAccountLeaseResult{}, err
		}
	}
	r.accountExclusions.upsert(entries)
	if r.deleteLease(plat.ID, account) {
		released = 1
	}
	gate.Unlock()

	// Update anomaly weights & evaluate auto-quarantine OUTSIDE leaseMaintenance lock.
	var quarantinedIPs []string
	autoSuspended := r.anomalyTracker.isSuspended(nowNs)
	if reason == "missing_thinking" && req.Attempt == 1 && len(excludedList) == 1 && gcfg.AutoQuarantineMode != "off" {
		for _, ip := range excludedList {
			w := r.anomalyTracker.recordTentative(ip, account, req.EpisodeID, gcfg.AnomalyWindow, nowNs)
			if gcfg.AutoQuarantineMode == "enforce" && w >= gcfg.QuarantineWeightThreshold && !r.isQuarantined(ip, nowNs) {
				allowed, susp := r.anomalyTracker.tryConsumeAutoQuarantineBudget(nowNs, r.ipQuarantines.autoCount(nowNs), r.safePoolCount(gcfg, nowNs), gcfg.AutoQuarantineMaxPercent)
				if susp {
					autoSuspended = true
				}
				if allowed {
					applied, _ := r.QuarantineIPs([]netip.Addr{ip}, "auto", "auto_anomaly_threshold", gcfg.AutoQuarantineTTL, true)
					quarantinedIPs = append(quarantinedIPs, applied.QuarantinedIPs...)
				}
			}
		}
	}

	// Compute remaining candidates & degrade precheck.
	histRemaining, canAllocNew := r.evaluateRotationCandidates(plat, account, gcfg, nowNs)

	excludedStrs := make([]string, 0, len(excludedList))
	for _, ip := range excludedList {
		excludedStrs = append(excludedStrs, ip.String())
	}
	if quarantinedIPs == nil {
		quarantinedIPs = []string{}
	}
	prevStr := ""
	if previousIP.IsValid() {
		prevStr = previousIP.String()
	}
	return RotateAccountLeaseResult{
		PlatformID:                    plat.ID,
		Account:                       account,
		ReleasedLeases:                released,
		PreviousIP:                    prevStr,
		ExcludedIPs:                   excludedStrs,
		AvoidUntil:                    time.Unix(0, expiresAtNs).UTC().Format(time.RFC3339),
		HistoricalCandidatesRemaining: histRemaining,
		CanAllocateNewIP:              canAllocNew,
		StrictFailClosed:              gcfg.StrictFailClosed,
		WouldDegradeNextRoute:         histRemaining == 0 && !canAllocNew,
		IPQuarantineTriggered:         len(quarantinedIPs) > 0,
		QuarantinedIPs:                quarantinedIPs,
		AutoQuarantineSuspended:       autoSuspended,
	}, nil
}

func (r *Router) evaluateRotationCandidates(plat *platform.Platform, account string, gcfg GovernanceRuntimeConfig, nowNs int64) (histRemaining int, canAllocNew bool) {
	state := r.ensurePlatformState(plat.ID)
	byIP := state.IPLoadStats.candidateNodes(plat.View(), r.pool)
	activeExcl := r.accountExclusions.activeMap(account, nowNs)
	pending := r.exclusionsFor(plat.ID, account)
	excluded := func(ip netip.Addr) bool {
		_, found := activeExcl[ip]
		return found || pending.excludes(ip)
	}
	histCap, newCap, canAdd := r.rotationCapacity(state.IPLoadStats, byIP, account, excluded, gcfg, nowNs, len(activeExcl) > 0)
	histCap++
	if !canAdd {
		histCap++
	}
	plan := state.IPLoadStats.balancePlan.Load()

	for _, ip := range r.exposures.previous(account) {
		if len(byIP[ip]) == 0 {
			continue
		}
		if excluded(ip) {
			continue
		}
		if !r.isSafeIP(ip, gcfg, nowNs) {
			continue
		}
		load := state.IPLoadStats.allocationLoad(ip)
		if load < int64(gcfg.IPActiveLimit) && (load < histCap || (plan != nil && plan.assignments[account] == ip)) {
			histRemaining++
		}
	}

	if canAdd {
		for ip := range byIP {
			if excluded(ip) {
				continue
			}
			if !r.isSafeIP(ip, gcfg, nowNs) {
				continue
			}
			if r.exposures.known(account, ip) {
				continue
			}
			if r.exposures.countIPWithReserved(ip) < gcfg.IPAccountLimit &&
				state.IPLoadStats.allocationLoad(ip) < min(newCap+1, int64(gcfg.IPActiveLimit)) {
				canAllocNew = true
				break
			}
		}
	}
	return histRemaining, canAllocNew
}

// RotationOutcomeRequest defines input for POST /rotation-outcome.
type RotationOutcomeRequest struct {
	PlatformID string
	Account    string
	EpisodeID  string
	Outcome    string // "recovered", "exhausted", "cancelled"
	FromIPs    []netip.Addr
	ActiveIP   netip.Addr
}

// RotationOutcomeResult defines output for POST /rotation-outcome.
type RotationOutcomeResult struct {
	Recorded                bool     `json:"recorded"`
	IPQuarantineTriggered   bool     `json:"ip_quarantine_triggered"`
	QuarantinedIPs          []string `json:"quarantined_ips"`
	AutoQuarantineSuspended bool     `json:"auto_quarantine_suspended"`
}

func (r *Router) ReportRotationOutcome(req RotationOutcomeRequest) (RotationOutcomeResult, error) {
	if _, ok := r.pool.GetPlatform(req.PlatformID); !ok {
		return RotationOutcomeResult{}, ErrPlatformNotFound
	}
	account := strings.TrimSpace(req.Account)
	if account == "" {
		return RotationOutcomeResult{}, errors.New("account is required")
	}
	gcfg := r.GovernanceConfig()
	nowNs := time.Now().UnixNano()
	var quarantinedIPs []string
	autoSuspended := r.anomalyTracker.isSuspended(nowNs)

	switch req.Outcome {
	case "recovered":
		if len(req.FromIPs) != 1 || req.FromIPs[0].Unmap() == req.ActiveIP.Unmap() {
			r.anomalyTracker.revokeEpisode(account, req.EpisodeID)
		} else if gcfg.AutoQuarantineMode != "off" {
			weights := r.anomalyTracker.recordRecovered(req.FromIPs, account, req.EpisodeID, gcfg.AnomalyWindow, nowNs)
			if gcfg.AutoQuarantineMode == "enforce" {
				for ip, w := range weights {
					if w >= gcfg.QuarantineWeightThreshold && !r.isQuarantined(ip, nowNs) {
						allowed, susp := r.anomalyTracker.tryConsumeAutoQuarantineBudget(nowNs, r.ipQuarantines.autoCount(nowNs), r.safePoolCount(gcfg, nowNs), gcfg.AutoQuarantineMaxPercent)
						if susp {
							autoSuspended = true
						}
						if allowed {
							applied, _ := r.QuarantineIPs([]netip.Addr{ip}, "auto", "auto_anomaly_recovered_confirm", gcfg.AutoQuarantineTTL, true)
							quarantinedIPs = append(quarantinedIPs, applied.QuarantinedIPs...)
						}
					}
				}
			}
		}
	case "exhausted":
		r.anomalyTracker.revokeEpisode(account, req.EpisodeID)
	case "cancelled":
		// No-op on anomaly weights.
	default:
		return RotationOutcomeResult{}, fmt.Errorf("invalid outcome: %q", req.Outcome)
	}

	if quarantinedIPs == nil {
		quarantinedIPs = []string{}
	}
	return RotationOutcomeResult{
		Recorded:                true,
		IPQuarantineTriggered:   len(quarantinedIPs) > 0,
		QuarantinedIPs:          quarantinedIPs,
		AutoQuarantineSuspended: autoSuspended,
	}, nil
}

// QuarantineIPsResult summarizes a quarantine operation.
type QuarantineIPsResult struct {
	QuarantinedIPs []string `json:"quarantined_ips"`
	ReleasedLeases int      `json:"released_leases"`
}

func (r *Router) QuarantineIPs(ips []netip.Addr, mode, reason string, ttl time.Duration, releaseLeases bool) (QuarantineIPsResult, error) {
	if len(ips) == 0 {
		return QuarantineIPsResult{QuarantinedIPs: []string{}}, nil
	}
	if mode != "auto" && mode != "manual" {
		return QuarantineIPsResult{}, fmt.Errorf("invalid quarantine mode: %q", mode)
	}
	r.quarantineWriteMu.Lock()
	defer r.quarantineWriteMu.Unlock()
	nowNs := time.Now().UnixNano()
	var expiresAtNs int64
	if mode == "auto" {
		if ttl <= 0 {
			ttl = r.GovernanceConfig().AutoQuarantineTTL
		}
		expiresAtNs = nowNs + int64(ttl)
	} else if ttl > 0 {
		expiresAtNs = nowNs + int64(ttl)
	}

	entries := make([]model.IPQuarantine, 0, len(ips))
	ipStrs := make([]string, 0, len(ips))
	for _, rawIP := range ips {
		if !rawIP.IsValid() {
			continue
		}
		ip := rawIP.Unmap()
		if mode == "auto" && r.isManuallyQuarantined(ip, nowNs) {
			continue
		}
		entries = append(entries, model.IPQuarantine{
			EgressIP:    ip,
			Mode:        mode,
			Reason:      reason,
			CreatedAtNs: nowNs,
			ExpiresAtNs: expiresAtNs,
		})
		ipStrs = append(ipStrs, ip.String())
	}
	if len(entries) == 0 {
		return QuarantineIPsResult{QuarantinedIPs: ipStrs}, nil
	}
	if r.governanceStore != nil {
		if err := r.governanceStore.UpsertIPQuarantines(entries); err != nil {
			return QuarantineIPsResult{}, err
		}
	}
	r.ipQuarantines.upsert(entries)
	r.InvalidateBalancePlans()

	released := 0
	if releaseLeases && len(entries) > 0 {
		releaseIPs := make([]netip.Addr, 0, len(entries))
		for _, e := range entries {
			releaseIPs = append(releaseIPs, e.EgressIP)
		}
		res, err := r.ReleaseIPLeaseBatch(releaseIPs, false)
		if err != nil {
			return QuarantineIPsResult{QuarantinedIPs: ipStrs}, fmt.Errorf("quarantine applied but lease release failed: %w", err)
		}
		released = res.ReleasedLeases
	}
	return QuarantineIPsResult{
		QuarantinedIPs: ipStrs,
		ReleasedLeases: released,
	}, nil
}

func (r *Router) UnquarantineIP(ip netip.Addr) error {
	r.quarantineWriteMu.Lock()
	defer r.quarantineWriteMu.Unlock()
	if !ip.IsValid() {
		return errors.New("invalid IP")
	}
	ip = ip.Unmap()
	if r.governanceStore != nil {
		if err := r.governanceStore.DeleteIPQuarantine(ip.String()); err != nil {
			return err
		}
	}
	r.ipQuarantines.delete(ip)
	r.anomalyTracker.clearIP(ip)
	r.InvalidateBalancePlans()
	return nil
}

type IPQuarantineItem struct {
	EgressIP            string `json:"egress_ip"`
	Mode                string `json:"mode"`
	Reason              string `json:"reason"`
	CreatedAt           string `json:"created_at"`
	ExpiresAt           string `json:"expires_at,omitempty"`
	RecentAnomalyWeight int    `json:"recent_anomaly_weight"`
}

type IPQuarantinesSnapshot struct {
	Items                   []IPQuarantineItem `json:"items"`
	AutoQuarantineMode      string             `json:"auto_quarantine_mode"`
	AutoQuarantineSuspended bool               `json:"auto_quarantine_suspended"`
	DegradedAllocations24h  int                `json:"degraded_allocations_24h"`
	DegradedByReason24h     map[string]int     `json:"degraded_by_reason_24h"`
	StrictFailClosed        bool               `json:"strict_fail_closed"`
}

func (r *Router) ListIPQuarantines() IPQuarantinesSnapshot {
	gcfg := r.GovernanceConfig()
	nowNs := time.Now().UnixNano()
	raw := r.ipQuarantines.list(nowNs)
	items := make([]IPQuarantineItem, 0, len(raw))
	for _, q := range raw {
		item := IPQuarantineItem{
			EgressIP:            q.EgressIP.String(),
			Mode:                q.Mode,
			Reason:              q.Reason,
			CreatedAt:           time.Unix(0, q.CreatedAtNs).UTC().Format(time.RFC3339),
			RecentAnomalyWeight: r.anomalyTracker.weight(q.EgressIP, gcfg.AnomalyWindow, nowNs),
		}
		if q.ExpiresAtNs > 0 {
			item.ExpiresAt = time.Unix(0, q.ExpiresAtNs).UTC().Format(time.RFC3339)
		}
		items = append(items, item)
	}
	totalDeg, byReason := r.degradedTracker.summary24h(nowNs)
	return IPQuarantinesSnapshot{
		Items:                   items,
		AutoQuarantineMode:      gcfg.AutoQuarantineMode,
		AutoQuarantineSuspended: r.anomalyTracker.isSuspended(nowNs),
		DegradedAllocations24h:  totalDeg,
		DegradedByReason24h:     byReason,
		StrictFailClosed:        gcfg.StrictFailClosed,
	}
}

type AccountExclusionItem struct {
	EgressIP  string `json:"egress_ip"`
	Reason    string `json:"reason"`
	CreatedAt string `json:"created_at"`
	ExpiresAt string `json:"expires_at"`
}

type AccountIPGovernance struct {
	Account               string                 `json:"account"`
	HistoricalIPCount     int                    `json:"historical_ip_count"`
	AccountIPLimit        int                    `json:"account_ip_limit"`
	EmergencyNewIPUsed24h int                    `json:"emergency_new_ip_used_24h"`
	EmergencyNewIPMax24h  int                    `json:"emergency_new_ip_max_24h"`
	NextProactiveNewIPAt  string                 `json:"next_proactive_new_ip_at,omitempty"`
	ActiveExclusions      []AccountExclusionItem `json:"active_exclusions"`
}

func (r *Router) GetAccountIPGovernance(account string) AccountIPGovernance {
	gcfg := r.GovernanceConfig()
	nowNs := time.Now().UnixNano()
	excls := r.accountExclusions.activeList(account, nowNs)
	items := make([]AccountExclusionItem, 0, len(excls))
	for _, e := range excls {
		items = append(items, AccountExclusionItem{
			EgressIP:  e.EgressIP.String(),
			Reason:    e.Reason,
			CreatedAt: time.Unix(0, e.CreatedAtNs).UTC().Format(time.RFC3339),
			ExpiresAt: time.Unix(0, e.ExpiresAtNs).UTC().Format(time.RFC3339),
		})
	}
	nextProactive := ""
	if latest := r.exposures.latestAccountExposure(account); latest > 0 {
		nextAt := latest + int64(gcfg.NewIPCooldown)
		if nextAt > nowNs {
			nextProactive = time.Unix(0, nextAt).UTC().Format(time.RFC3339)
		}
	}
	return AccountIPGovernance{
		Account:               account,
		HistoricalIPCount:     r.exposures.countAccount(account),
		AccountIPLimit:        gcfg.AccountIPLimit,
		EmergencyNewIPUsed24h: r.emergencyNewIPs.count24h(account, nowNs),
		EmergencyNewIPMax24h:  gcfg.AccountRotationNewIPMax,
		NextProactiveNewIPAt:  nextProactive,
		ActiveExclusions:      items,
	}
}

func (r *Router) ClearAccountIPExclusions(account string, ip netip.Addr) error {
	digest := sha256.Sum256([]byte(account))
	ipStr := ""
	if ip.IsValid() {
		ipStr = ip.Unmap().String()
	}
	if r.governanceStore != nil {
		if err := r.governanceStore.DeleteAccountIPExclusions(digest, ipStr); err != nil {
			return err
		}
	}
	r.accountExclusions.clear(account, ip)
	return nil
}

// IPGovernanceStatus returns per-IP quarantine and anomaly metadata for IP history API.
type IPGovernanceStatus struct {
	Quarantined              bool
	QuarantineMode           string
	QuarantineUntil          string
	RecentAnomalyWeight      int
	AuditQuarantineSuggested bool
}

func (r *Router) IPGovernanceStatus(ip netip.Addr) IPGovernanceStatus {
	gcfg := r.GovernanceConfig()
	nowNs := time.Now().UnixNano()
	var st IPGovernanceStatus
	if q, ok := r.ipQuarantines.get(ip, nowNs); ok {
		st.Quarantined = true
		st.QuarantineMode = q.Mode
		if q.ExpiresAtNs > 0 {
			st.QuarantineUntil = time.Unix(0, q.ExpiresAtNs).UTC().Format(time.RFC3339)
		}
	}
	st.RecentAnomalyWeight = r.anomalyTracker.weight(ip, gcfg.AnomalyWindow, nowNs)
	if gcfg.AutoQuarantineMode == "audit" && !st.Quarantined && st.RecentAnomalyWeight >= gcfg.QuarantineWeightThreshold {
		st.AuditQuarantineSuggested = true
	}
	return st
}

func (r *Router) DegradedSummary24h() (int, map[string]int, bool) {
	nowNs := time.Now().UnixNano()
	total, byReason := r.degradedTracker.summary24h(nowNs)
	return total, byReason, r.anomalyTracker.isSuspended(nowNs)
}
