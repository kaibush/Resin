package routing

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"net/netip"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Resinat/Resin/internal/model"
	"github.com/Resinat/Resin/internal/platform"
)

func TestExposureReservationsEnforceBothLimitsConcurrently(t *testing.T) {
	h := newIPExposures(RouterConfig{AccountIPLimit: 2, IPAccountLimit: 2})
	gcfg := GovernanceRuntimeConfig{AccountIPLimit: 2, IPAccountLimit: 2, IPActiveLimit: 10, NewIPCooldown: 24 * time.Hour}
	var wg sync.WaitGroup
	var accepted atomic.Int64
	for i := 0; i < 64; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			if h.reserve("alice", netip.MustParseAddr(fmt.Sprintf("192.0.2.%d", i+1)), gcfg) {
				accepted.Add(1)
			}
		}(i)
	}
	wg.Wait()
	if accepted.Load() != 2 {
		t.Fatalf("account reserved %d different IPs", accepted.Load())
	}
	for i := 0; i < 64; i++ {
		h.release("alice", netip.MustParseAddr(fmt.Sprintf("192.0.2.%d", i+1)))
	}
	accepted.Store(0)
	ip := netip.MustParseAddr("198.51.100.1")
	for i := 0; i < 64; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			if h.reserve(fmt.Sprint(i), ip, gcfg) {
				accepted.Add(1)
			}
		}(i)
	}
	wg.Wait()
	if accepted.Load() != 2 {
		t.Fatalf("IP reserved %d different accounts", accepted.Load())
	}
	for i := 0; i < 64; i++ {
		h.release(fmt.Sprint(i), ip)
	}
	if len(h.pending) != 0 || h.accountReserved[sha256.Sum256([]byte("alice"))] != 0 || h.ipReserved[ip] != 0 {
		t.Fatal("failed reservations leaked quota")
	}
}

func TestExposureSamePairDeduplicatesAndFailedSaveReleasesQuota(t *testing.T) {
	h := newIPExposures(RouterConfig{AccountIPLimit: 1, IPAccountLimit: 1})
	gcfg := GovernanceRuntimeConfig{AccountIPLimit: 1, IPAccountLimit: 1, IPActiveLimit: 10, NewIPCooldown: 24 * time.Hour}
	ip := netip.MustParseAddr("192.0.2.1")
	var wg sync.WaitGroup
	for i := 0; i < 32; i++ {
		if !h.reserve("alice", ip, gcfg) {
			t.Fatal("same pair consumed extra quota")
		}
	}
	for i := 0; i < 32; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := h.record("alice", ip); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	if h.countAccount("alice") != 1 || h.countIP(ip) != 1 || len(h.pending) != 0 || h.ipReserved[ip] != 0 {
		t.Fatal("same pair was counted more than once")
	}
	if h.reserve("bob", ip, gcfg) || h.reserve("alice", netip.MustParseAddr("192.0.2.2"), gcfg) {
		t.Fatal("hard historical limit exceeded")
	}
	h = newIPExposures(RouterConfig{AccountIPLimit: 1, IPAccountLimit: 1, SaveIPExposure: func(model.IPHistory) error { return errors.New("disk error") }})
	if !h.reserve("alice", ip, gcfg) || h.record("alice", ip) == nil {
		t.Fatal("failed save accepted")
	}
	if h.countIP(ip) != 0 || h.countAccount("alice") != 0 || len(h.pending) != 0 {
		t.Fatal("failed save consumed lifetime quota")
	}
}

func TestReplacingNodesReusesRecordedExitsAndSurvivesReimport(t *testing.T) {
	r, p := historyTestRouter(t, "192.0.2.1", "192.0.2.2", "192.0.2.3")
	p.AllocationPolicy, p.StickyReuseIP = platform.AllocationPolicyPreferIdleIP, true
	pool := r.pool.(*routerTestPool)
	s := r.ensurePlatformState(p.ID)
	nodes := s.IPLoadStats.candidateNodes(p.View(), pool)
	old, other, third := netip.MustParseAddr("192.0.2.1"), netip.MustParseAddr("192.0.2.2"), netip.MustParseAddr("192.0.2.3")
	for account, ip := range map[string]netip.Addr{"alice": old, "bob": old, "carol": other} {
		s.Leases.CreateLease(account, Lease{NodeHash: nodes[ip][0], EgressIP: ip, CreatedAtNs: time.Now().UnixNano(), ExpiryNs: time.Now().Add(time.Hour).UnixNano()})
		if err := r.ipHistory.record(account, ip, nil); err != nil {
			t.Fatal(err)
		}
		r.RestoreStickyIP(model.StickyIP{AccountHash: sha256.Sum256([]byte(account)), EgressIP: ip})
	}
	for account, ip := range map[string]netip.Addr{"alice": other, "bob": third} {
		if err := r.ipHistory.record(account, ip, nil); err != nil {
			t.Fatal(err)
		}
	}
	removed, _ := pool.GetEntry(nodes[old][0])
	pool.removeEntry(nodes[old][0])
	h, entry := newRoutableEntry(t, `{"replacement":true}`, "192.0.2.4")
	pool.addEntry(h, entry)
	pool.rebuildPlatformView(p)
	for account, want := range map[string]netip.Addr{"alice": other, "bob": third} {
		got, err := r.RouteRequest(p.Name, account, "")
		if err != nil || got.EgressIP != want || r.AccountExposureCount(account) != 2 {
			t.Fatalf("replacement increased history: %s %+v %v", account, got, err)
		}
	}
	if err := r.ResetIPHistory(other); err != nil {
		t.Fatal(err)
	}
	if r.exposures.countIP(other) != 2 || r.AccountExposureCount("alice") != 2 {
		t.Fatal("policy reset deleted true exposure")
	}
	pool.addEntry(nodes[old][0], removed)
	pool.rebuildPlatformView(p)
	if r.exposures.countIP(old) != 2 || r.AccountExposureCount("alice") != 2 {
		t.Fatal("reimport reset old exit's exposure")
	}
	got, err := r.RouteRequest(p.Name, "alice", "")
	if err != nil || !r.exposures.known("alice", got.EgressIP) || r.AccountExposureCount("alice") != 2 {
		t.Fatalf("reimport did not reuse recorded history: %+v %v", got, err)
	}
	stable, err := r.RouteRequest(p.Name, "alice", "")
	if err != nil || stable.EgressIP != got.EgressIP || stable.LeaseCreated {
		t.Fatalf("balanced binding changed unnecessarily: %+v %v", stable, err)
	}
}

func TestExposureCapBlocksUnsafeOriginalAndAccountExpansion(t *testing.T) {
	r, p := historyTestRouter(t, "192.0.2.1", "192.0.2.2")
	p.AllocationPolicy, p.StickyReuseIP = platform.AllocationPolicyPreferIdleIP, true
	r.staticGovernanceCfg.IPAccountLimit = 2
	r.staticGovernanceCfg.AccountIPLimit = 2
	r.staticGovernanceCfg.StrictFailClosed = true
	old := netip.MustParseAddr("192.0.2.1")
	for _, account := range []string{"alice", "bob", "carol"} {
		if err := r.ipHistory.record(account, old, nil); err != nil {
			t.Fatal(err)
		}
	}
	r.ipHistory.setCount(old, 0)
	got, err := r.RouteRequest(p.Name, "alice", "")
	if err != nil || got.EgressIP == old {
		t.Fatalf("adjusted count hid unsafe IP: %+v %v", got, err)
	}
	if r.AccountExposureCount("alice") != 2 {
		t.Fatal("new safe exit not recorded")
	}
	pool := r.pool.(*routerTestPool)
	for _, ip := range []netip.Addr{old, got.EgressIP} {
		for _, hash := range r.ensurePlatformState(p.ID).IPLoadStats.candidateNodes(p.View(), pool)[ip] {
			pool.removeEntry(hash)
		}
	}
	h, entry := newRoutableEntry(t, `{"fresh":true}`, "192.0.2.3")
	pool.addEntry(h, entry)
	pool.rebuildPlatformView(p)
	if _, err := r.RouteRequest(p.Name, "alice", ""); !errors.Is(err, ErrIPExposureLimit) {
		t.Fatalf("account's lifetime IP cap exceeded: %v", err)
	}
	if r.AccountExposureCount("alice") != 2 || r.exposures.countIP(entry.GetEgressIP()) != 0 {
		t.Fatal("rejected route recorded a new exposure")
	}
}

func TestFreshSupplyRespectsNewIPCooldown(t *testing.T) {
	r, p := historyTestRouter(t, "192.0.2.1", "192.0.2.2")
	p.AllocationPolicy, p.StickyReuseIP = platform.AllocationPolicyPreferIdleIP, true
	old := netip.MustParseAddr("192.0.2.1")
	s := r.ensurePlatformState(p.ID)
	nodes := s.IPLoadStats.candidateNodes(p.View(), r.pool)
	for _, account := range []string{"alice", "bob"} {
		s.Leases.CreateLease(account, Lease{NodeHash: nodes[old][0], EgressIP: old, ExpiryNs: time.Now().Add(time.Hour).UnixNano()})
		if err := r.ipHistory.record(account, old, nil); err != nil {
			t.Fatal(err)
		}
	}
	for _, account := range []string{"alice", "bob"} {
		got, err := r.RouteRequest(p.Name, account, "")
		if err != nil || got.EgressIP != old || r.AccountExposureCount(account) != 1 {
			t.Fatalf("cooldown ignored: %+v %v", got, err)
		}
	}
	r.exposures.mu.Lock()
	for a := range r.exposures.latest {
		r.exposures.latest[a] = time.Now().Add(-48 * time.Hour).UnixNano()
	}
	r.exposures.mu.Unlock()
	r.pool.(*routerTestPool).rebuildPlatformView(p)
	moved := 0
	for _, account := range []string{"alice", "bob"} {
		got, err := r.RouteRequest(p.Name, account, "")
		if err != nil {
			t.Fatal(err)
		}
		if got.EgressIP != old {
			moved++
		}
	}
	if moved != 1 {
		t.Fatalf("fresh exit should receive one controlled account, moved=%d", moved)
	}
}
