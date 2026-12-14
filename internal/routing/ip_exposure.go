package routing

import (
	"crypto/sha256"
	"fmt"
	"net/netip"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Resinat/Resin/internal/model"
)

var ErrIPExposureLimit = fmt.Errorf("%w: IP exposure limit or safe capacity exhausted", ErrNoAvailableNodes)

type exposurePair struct {
	account [sha256.Size]byte
	ip      netip.Addr
}
type exposureReservation struct {
	refs     int
	budgeted bool
}
type ipExposures struct {
	revision                           atomic.Uint64
	mu                                 sync.RWMutex
	byIP                               map[netip.Addr]map[[sha256.Size]byte]struct{}
	byAccount                          map[[sha256.Size]byte]map[netip.Addr]struct{}
	latest                             map[[sha256.Size]byte]int64
	pending                            map[exposurePair]*exposureReservation
	ipReserved                         map[netip.Addr]int
	accountReserved                    map[[sha256.Size]byte]int
	accountLimit, ipLimit, activeLimit int
	cooldown                           time.Duration
	save                               func(model.IPHistory) error
}

func newIPExposures(cfg RouterConfig) *ipExposures {
	a, i, c := cfg.AccountIPLimit, cfg.IPAccountLimit, cfg.IPActiveLimit
	if a <= 0 {
		a = 150
	}
	if i <= 0 {
		i = 100
	}
	if c <= 0 {
		c = 10
	}
	cooldown := cfg.NewIPCooldown
	if cooldown <= 0 {
		cooldown = 24 * time.Hour
	}
	return &ipExposures{byIP: make(map[netip.Addr]map[[sha256.Size]byte]struct{}), byAccount: make(map[[sha256.Size]byte]map[netip.Addr]struct{}), latest: make(map[[sha256.Size]byte]int64), pending: make(map[exposurePair]*exposureReservation), ipReserved: make(map[netip.Addr]int), accountReserved: make(map[[sha256.Size]byte]int), accountLimit: a, ipLimit: i, activeLimit: c, cooldown: cooldown, save: cfg.SaveIPExposure}
}

func (h *ipExposures) restore(entry model.IPHistory) {
	digest, ok := decodeHistoryDigest(entry.AccountHash)
	if !ok {
		return
	}
	ip, err := netip.ParseAddr(entry.EgressIP)
	if err != nil {
		return
	}
	ip = ip.Unmap()
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.byIP[ip] == nil {
		h.byIP[ip] = make(map[[sha256.Size]byte]struct{})
	}
	if h.byAccount[digest] == nil {
		h.byAccount[digest] = make(map[netip.Addr]struct{})
	}
	_, alreadyKnown := h.byIP[ip][digest]
	h.byIP[ip][digest] = struct{}{}
	h.byAccount[digest][ip] = struct{}{}
	if !alreadyKnown {
		h.revision.Add(1)
		h.latest[digest] = max(h.latest[digest], entry.FirstSeenNs)
	}
	if pending := h.pending[exposurePair{digest, ip}]; pending != nil && pending.budgeted {
		pending.budgeted = false
		h.ipReserved[ip]--
		h.accountReserved[digest]--
	}
}

func (h *ipExposures) countIP(ip netip.Addr) int {
	h.mu.RLock()
	defer h.mu.RUnlock()
	return len(h.byIP[ip.Unmap()])
}
func (h *ipExposures) countIPWithReserved(ip netip.Addr) int {
	ip = ip.Unmap()
	h.mu.RLock()
	defer h.mu.RUnlock()
	return len(h.byIP[ip]) + h.ipReserved[ip]
}
func (h *ipExposures) countAccount(account string) int {
	h.mu.RLock()
	defer h.mu.RUnlock()
	return len(h.byAccount[sha256.Sum256([]byte(account))])
}
func (h *ipExposures) countAccountWithReserved(account string) int {
	d := sha256.Sum256([]byte(account))
	h.mu.RLock()
	defer h.mu.RUnlock()
	return len(h.byAccount[d]) + h.accountReserved[d]
}
func (h *ipExposures) latestAccountExposure(account string) int64 {
	d := sha256.Sum256([]byte(account))
	h.mu.RLock()
	defer h.mu.RUnlock()
	return h.latest[d]
}
func (h *ipExposures) safeIP(ip netip.Addr, gcfg GovernanceRuntimeConfig) bool {
	return h.countIP(ip) <= gcfg.IPAccountLimit
}
func (h *ipExposures) previous(account string) []netip.Addr {
	h.mu.RLock()
	defer h.mu.RUnlock()
	history := h.byAccount[sha256.Sum256([]byte(account))]
	ips := make([]netip.Addr, 0, len(history))
	for ip := range history {
		ips = append(ips, ip)
	}
	return ips
}
func (h *ipExposures) known(account string, ip netip.Addr) bool {
	h.mu.RLock()
	defer h.mu.RUnlock()
	_, ok := h.byAccount[sha256.Sum256([]byte(account))][ip.Unmap()]
	return ok
}
func (h *ipExposures) canAdd(account string, ip netip.Addr, gcfg GovernanceRuntimeConfig, proactive bool) bool {
	d := sha256.Sum256([]byte(account))
	ip = ip.Unmap()
	h.mu.RLock()
	defer h.mu.RUnlock()
	if len(h.byIP[ip]) > gcfg.IPAccountLimit {
		return false
	}
	if _, ok := h.byAccount[d][ip]; ok {
		return true
	}
	if proactive && time.Now().UnixNano()-h.latest[d] < int64(gcfg.NewIPCooldown) {
		return false
	}
	return len(h.byAccount[d])+h.accountReserved[d] < gcfg.AccountIPLimit && len(h.byIP[ip])+h.ipReserved[ip] < gcfg.IPAccountLimit
}

// Reserve both sides together, including concurrent cross-platform picks.
func (h *ipExposures) reserve(account string, ip netip.Addr, gcfg GovernanceRuntimeConfig) bool {
	d := sha256.Sum256([]byte(account))
	ip = ip.Unmap()
	h.mu.Lock()
	defer h.mu.Unlock()
	if len(h.byIP[ip]) > gcfg.IPAccountLimit {
		return false
	}
	if _, ok := h.byAccount[d][ip]; ok {
		return true
	}
	key := exposurePair{d, ip}
	if pending := h.pending[key]; pending != nil {
		pending.refs++
		return true
	}
	if len(h.byAccount[d])+h.accountReserved[d] >= gcfg.AccountIPLimit || len(h.byIP[ip])+h.ipReserved[ip] >= gcfg.IPAccountLimit {
		return false
	}
	h.pending[key] = &exposureReservation{refs: 1, budgeted: true}
	h.ipReserved[ip]++
	h.accountReserved[d]++
	return true
}

// reserveForce reserves an exposure edge without enforcing limits (used only for Tier 4d keep-alive fallback).
func (h *ipExposures) reserveForce(account string, ip netip.Addr) {
	d := sha256.Sum256([]byte(account))
	ip = ip.Unmap()
	h.mu.Lock()
	defer h.mu.Unlock()
	if _, ok := h.byAccount[d][ip]; ok {
		return
	}
	key := exposurePair{d, ip}
	if pending := h.pending[key]; pending != nil {
		pending.refs++
		return
	}
	h.pending[key] = &exposureReservation{refs: 1, budgeted: true}
	h.ipReserved[ip]++
	h.accountReserved[d]++
}
func (h *ipExposures) release(account string, ip netip.Addr) {
	d := sha256.Sum256([]byte(account))
	ip = ip.Unmap()
	h.mu.Lock()
	defer h.mu.Unlock()
	key := exposurePair{d, ip}
	if pending := h.pending[key]; pending != nil {
		pending.refs--
		if pending.refs == 0 {
			if pending.budgeted {
				h.ipReserved[ip]--
				h.accountReserved[d]--
			}
			delete(h.pending, key)
		}
	}
}
func (h *ipExposures) record(account string, ip netip.Addr) error {
	if h.known(account, ip) {
		h.release(account, ip)
		return nil
	}
	entry := historyEntry(account, ip, time.Now().UnixNano())
	if h.save != nil {
		if err := h.save(entry); err != nil {
			h.release(account, ip)
			return err
		}
	}
	h.restore(entry)
	h.release(account, ip)
	return nil
}

func (r *Router) RestoreIPExposures(entries []model.IPHistory) {
	for _, entry := range entries {
		r.exposures.restore(entry)
	}
}

func (r *Router) commitEmergencyExposure(account string, lease Lease) error {
	ip := lease.EgressIP
	committedAt := int64(0)
	defer func() {
		r.emergencyNewIPs.finish(account, ip, committedAt)
		r.exposures.release(account, ip)
	}()
	if r.exposures.known(account, ip) {
		return nil
	}
	entry := historyEntry(account, ip, lease.CreatedAtNs)
	if r.governanceStore != nil {
		err := r.governanceStore.SaveAccountEmergencyNewIP(model.AccountEmergencyNewIP{
			AccountHash: sha256.Sum256([]byte(account)), EgressIP: ip, CreatedAtNs: lease.CreatedAtNs,
		})
		if err != nil {
			return fmt.Errorf("save emergency exposure: %w", err)
		}
	} else if r.exposures.save != nil {
		if err := r.exposures.save(entry); err != nil {
			return err
		}
	}
	r.exposures.restore(entry)
	committedAt = lease.CreatedAtNs
	return nil
}
func (r *Router) AccountExposureCount(account string) int { return r.exposures.countAccount(account) }

func (r *Router) ExposureLimits() (int, int, int) {
	gcfg := r.GovernanceConfig()
	return gcfg.AccountIPLimit, gcfg.IPAccountLimit, gcfg.IPActiveLimit
}
