package routing

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"net/netip"
	"sync"
	"testing"
	"time"

	"github.com/Resinat/Resin/internal/model"
	"github.com/Resinat/Resin/internal/node"
	"github.com/Resinat/Resin/internal/platform"
)

func TestActiveBalanceUsesIdleExitDespiteHistoricalLoad(t *testing.T) {
	r, p := historyTestRouter(t, "192.0.2.1", "192.0.2.2")
	p.AllocationPolicy = platform.AllocationPolicyPreferIdleIP
	p.StickyReuseIP = true
	busy, idle := netip.MustParseAddr("192.0.2.1"), netip.MustParseAddr("192.0.2.2")
	for i := 0; i < 39; i++ {
		if err := r.ipHistory.record(fmt.Sprintf("old-%d", i), idle, nil); err != nil {
			t.Fatal(err)
		}
	}
	s := r.ensurePlatformState(p.ID)
	s.Leases.CreateLease("busy", Lease{EgressIP: busy, ExpiryNs: time.Now().Add(time.Hour).UnixNano()})
	r.RestoreStickyIP(model.StickyIP{AccountHash: sha256.Sum256([]byte("returning")), EgressIP: busy})
	got, err := r.RouteRequest(p.Name, "returning", "")
	if err != nil || got.EgressIP != idle || r.HistoricalIPCount(idle) != 40 {
		t.Fatalf("idle exit blocked by history or affinity: %+v %v", got, err)
	}
}

func TestActiveBalancePrefersRecordedExitAndKeepsBalancedLease(t *testing.T) {
	r, p := historyTestRouter(t, "192.0.2.1", "192.0.2.2", "192.0.2.3")
	p.AllocationPolicy, p.StickyReuseIP = platform.AllocationPolicyPreferIdleIP, true
	old, recorded := netip.MustParseAddr("192.0.2.1"), netip.MustParseAddr("192.0.2.2")
	r.RestoreStickyIP(model.StickyIP{AccountHash: sha256.Sum256([]byte("alice")), EgressIP: old})
	r.ensurePlatformState(p.ID).Leases.CreateLease("busy", Lease{EgressIP: old, ExpiryNs: time.Now().Add(time.Hour).UnixNano()})
	if err := r.ipHistory.record("alice", recorded, nil); err != nil {
		t.Fatal(err)
	}
	got, err := r.RouteRequest(p.Name, "alice", "")
	if err != nil || got.EgressIP != recorded || r.HistoricalIPCount(recorded) != 1 {
		t.Fatalf("did not reuse recorded least-loaded exit: %+v %v", got, err)
	}
	for i := 0; i < 3; i++ {
		hit, err := r.RouteRequest(p.Name, "alice", "")
		if err != nil || hit.EgressIP != recorded || hit.LeaseCreated {
			t.Fatalf("balanced lease moved: %+v %v", hit, err)
		}
	}
	expireStickyTestLease(t, r, p, "alice", true)
	renewed, err := r.RouteRequest(p.Name, "alice", "")
	if err != nil || renewed.EgressIP != recorded || !renewed.LeaseCreated {
		t.Fatalf("renewal did not prefer latest exit: %+v %v", renewed, err)
	}
}

func TestActiveBalanceExistingAccountsUseNewSupplyWithoutNewAccounts(t *testing.T) {
	var ips []string
	for i := 1; i <= 50; i++ {
		ips = append(ips, fmt.Sprintf("192.0.2.%d", i))
	}
	r, p := historyTestRouter(t, ips...)
	p.AllocationPolicy, p.StickyReuseIP = platform.AllocationPolicyPreferIdleIP, true
	pool := r.pool.(*routerTestPool)
	s := r.ensurePlatformState(p.ID)
	byIP := s.IPLoadStats.candidateNodes(p.View(), pool)
	// Existing accounts are concentrated on 20 of the 50 available exits.
	for i := 0; i < 80; i++ {
		account := fmt.Sprintf("account-%d", i)
		ip := netip.MustParseAddr(ips[i%20])
		s.Leases.CreateLease(account, Lease{NodeHash: byIP[ip][0], EgressIP: ip, CreatedAtNs: time.Now().UnixNano(), ExpiryNs: time.Now().Add(time.Hour).UnixNano()})
		r.RestoreStickyIP(model.StickyIP{AccountHash: sha256.Sum256([]byte(account)), EgressIP: ip})
		if err := r.ipHistory.record(account, ip, nil); err != nil {
			t.Fatal(err)
		}
	}
	visitExisting := func() {
		t.Helper()
		for i := 0; i < 80; i++ {
			if _, err := r.RouteRequest(p.Name, fmt.Sprintf("account-%d", i), ""); err != nil {
				t.Fatal(err)
			}
		}
	}
	ageExposure := func() {
		r.exposures.mu.Lock()
		defer r.exposures.mu.Unlock()
		for account := range r.exposures.latest {
			r.exposures.latest[account] = time.Now().Add(-48 * time.Hour).UnixNano()
		}
	}
	assertBalanced := func(wantIPs int) {
		t.Helper()
		loads := r.SnapshotIPLoad(p.ID)
		if len(loads) != wantIPs || r.LeaseCount(p.ID) != 80 {
			t.Fatalf("used=%d want=%d leases=%d", len(loads), wantIPs, r.LeaseCount(p.ID))
		}
		for ip, count := range loads {
			if count < 1 || count > 3 || r.globalIPStats.Reserved(ip) != 0 || r.ipHistory.counts.Reserved(ip) != 0 {
				t.Fatalf("unbalanced or leaked reservation: IP=%s count=%d", ip, count)
			}
		}
	}
	ageExposure()
	visitExisting()
	assertBalanced(50)
	// Add 20 genuinely new exits without creating a single new account.
	for i := 51; i <= 70; i++ {
		h, entry := newRoutableEntry(t, fmt.Sprintf(`{"new":%d}`, i), fmt.Sprintf("192.0.2.%d", i))
		pool.addEntry(h, entry)
	}
	pool.rebuildPlatformView(p)
	ageExposure()
	visitExisting()
	assertBalanced(70)
	var stable = make(map[string]netip.Addr)
	r.RangeLeases(p.ID, func(account string, lease Lease) bool { stable[account] = lease.EgressIP; return true })
	for account, ip := range stable {
		hit, err := r.RouteRequest(p.Name, account, "")
		if err != nil || hit.EgressIP != ip || hit.LeaseCreated {
			t.Fatalf("balanced account moved after convergence: %+v %v", hit, err)
		}
	}
}

func TestActiveBalanceConcurrentRememberedExitsAndPersistenceFailure(t *testing.T) {
	r, p := historyTestRouter(t, "192.0.2.1", "192.0.2.2", "192.0.2.3")
	p.AllocationPolicy, p.StickyReuseIP = platform.AllocationPolicyPreferIdleIP, true
	old := netip.MustParseAddr("192.0.2.1")
	for i := 0; i < 30; i++ {
		account := fmt.Sprintf("account-%d", i)
		r.RestoreStickyIP(model.StickyIP{AccountHash: sha256.Sum256([]byte(account)), EgressIP: old})
	}
	var wg sync.WaitGroup
	for i := 0; i < 30; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			if _, err := r.RouteRequest(p.Name, fmt.Sprintf("account-%d", i), ""); err != nil {
				t.Error(err)
			}
		}(i)
	}
	wg.Wait()
	for ip, count := range r.SnapshotIPLoad(p.ID) {
		if count != 10 || r.globalIPStats.Reserved(ip) != 0 {
			t.Fatalf("concurrent affinity bypassed balance: %s=%d", ip, count)
		}
	}
	r.saveStickyIP = func(model.StickyIP) error { return errors.New("disk unavailable") }
	if _, err := r.RouteRequest(p.Name, "failed", ""); err == nil {
		t.Fatal("failed persistence accepted")
	}
	for _, ip := range []string{"192.0.2.1", "192.0.2.2", "192.0.2.3"} {
		address := netip.MustParseAddr(ip)
		if r.LeaseIPCount(address) != 10 || r.globalIPStats.Reserved(address) != 0 || r.ipHistory.counts.Reserved(address) != 0 {
			t.Fatal("failed persistence leaked load or reservation")
		}
	}
}

func TestActiveBalanceVerificationDoesNotHoldAllocationLock(t *testing.T) {
	r, p := historyTestRouter(t, "192.0.2.1", "192.0.2.2")
	p.AllocationPolicy, p.StickyReuseIP = platform.AllocationPolicyPreferIdleIP, true
	// Independent lease maps avoid incidental xsync bucket collisions while
	// still exercising the shared allocation and global IP reservation locks.
	second := platform.NewPlatform("second", "Second", nil, nil)
	second.AllocationPolicy, second.StickyReuseIP = platform.AllocationPolicyPreferIdleIP, true
	pool := r.pool.(*routerTestPool)
	pool.addPlatform(second)
	pool.rebuildPlatformView(second)
	verified := make(chan netip.Addr, 2)
	release := make(chan struct{})
	var once sync.Once
	unblock := func() { once.Do(func() { close(release) }) }
	defer unblock()
	r.verifyNode = func(_ *platform.Platform, hash node.Hash) error {
		entry, _ := r.pool.GetEntry(hash)
		verified <- entry.GetEgressIP()
		<-release
		return nil
	}
	errs := make(chan error, 2)
	for i, account := range []string{"alice", "bob"} {
		name := p.Name
		if i == 1 {
			name = second.Name
		}
		go func(name, account string) { _, err := r.RouteRequest(name, account, ""); errs <- err }(name, account)
	}
	var exits []netip.Addr
	for range 2 {
		select {
		case ip := <-verified:
			exits = append(exits, ip)
		case <-time.After(time.Second):
			t.Fatal("verification blocked another allocation")
		}
	}
	if exits[0] == exits[1] {
		t.Fatal("concurrent allocations ignored reserved load")
	}
	unblock()
	for range 2 {
		if err := <-errs; err != nil {
			t.Fatal(err)
		}
	}
}

func TestActiveBalanceFailedMigrationKeepsValidOriginalLease(t *testing.T) {
	r, p := historyTestRouter(t, "192.0.2.1", "192.0.2.2")
	p.AllocationPolicy, p.StickyReuseIP = platform.AllocationPolicyPreferIdleIP, true
	old := netip.MustParseAddr("192.0.2.1")
	s := r.ensurePlatformState(p.ID)
	nodes := s.IPLoadStats.candidateNodes(p.View(), r.pool)
	for _, account := range []string{"alice", "bob", "carol"} {
		s.Leases.CreateLease(account, Lease{NodeHash: nodes[old][0], EgressIP: old, ExpiryNs: time.Now().Add(time.Hour).UnixNano()})
	}
	r.verifyNode = func(*platform.Platform, node.Hash) error { return errors.New("verification unavailable") }
	got, err := r.RouteRequest(p.Name, "alice", "")
	if err != nil || got.EgressIP != old || got.LeaseCreated || r.LeaseCount(p.ID) != 3 || r.LeaseIPCount(old) != 3 {
		t.Fatalf("failed balancing broke valid lease: %+v %v count=%d", got, err, r.LeaseIPCount(old))
	}
	if r.AccountExposureCount("alice") != 1 {
		t.Fatal("fallback did not record original exposure")
	}
	for ip := range nodes {
		if r.globalIPStats.Reserved(ip) != 0 || r.ipHistory.counts.Reserved(ip) != 0 {
			t.Fatal("failed migration leaked reservations")
		}
	}
}

func TestActiveBalanceWarmsAnEmptyView(t *testing.T) {
	r, p := historyTestRouter(t)
	p.AllocationPolicy, p.StickyReuseIP = platform.AllocationPolicyPreferIdleIP, true
	r.prepareRoute = func(*platform.Platform, node.Hash) error {
		h, entry := newRoutableEntry(t, `{"warmed":true}`, "192.0.2.1")
		pool := r.pool.(*routerTestPool)
		pool.addEntry(h, entry)
		pool.rebuildPlatformView(p)
		return nil
	}
	got, err := r.RouteRequest(p.Name, "alice", "")
	if err != nil || got.EgressIP.String() != "192.0.2.1" || r.LeaseCount(p.ID) != 1 {
		t.Fatalf("empty view was not warmed: %+v %v", got, err)
	}
}
