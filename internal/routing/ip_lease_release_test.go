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
	"github.com/Resinat/Resin/internal/state"
)

func TestReleaseIPLeasesMovesEveryAffectedLeaseAcrossRestart(t *testing.T) {
	old := netip.MustParseAddr("192.0.2.1")
	historical := []netip.Addr{netip.MustParseAddr("192.0.2.2"), netip.MustParseAddr("192.0.2.3")}
	unused := netip.MustParseAddr("192.0.2.4")
	r, p := historyTestRouter(t, old.String(), old.String())
	p.StickyReuseIP = true
	pool := r.pool.(*routerTestPool)
	engine, closer, err := state.PersistenceBootstrap(t.TempDir(), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer closer.Close()
	configure := func(r *Router) {
		r.releaseStore = engine
		r.saveStickyIP = engine.SaveStickyIP
		r.ipHistory.save = engine.SaveIPHistory
	}
	configure(r)

	var stale []model.Lease
	for i := range 162 {
		account := fmt.Sprintf("account-%d", i)
		if _, err := r.RouteRequest(p.Name, account, ""); err != nil {
			t.Fatal(err)
		}
		if i >= 112 {
			r.DeleteLease(p.ID, account)
			continue
		}
		if err := r.ipHistory.record(account, historical[i%len(historical)], nil); err != nil {
			t.Fatal(err)
		}
		lease := *r.ReadLease(model.LeaseKey{PlatformID: p.ID, Account: account})
		stale = append(stale, lease)
		if i < 5 {
			lease.PlatformID = "deleted-platform"
			r.RestoreLeases([]model.Lease{lease})
			stale = append(stale, lease)
		}
	}
	if r.HistoricalIPCount(old) != 162 || r.LeaseIPCount(old) != 117 {
		t.Fatal("incorrect initial history or lease count")
	}
	result, err := r.ReleaseIPLeases(netip.MustParseAddr("::ffff:192.0.2.1"), true)
	if err != nil || result != (IPLeaseReleaseResult{117, 112, true}) || r.HistoricalIPCount(old) != 0 || r.LeaseIPCount(old) != 0 {
		t.Fatalf("release=%+v err=%v", result, err)
	}
	restarted := newTestRouter(pool, nil)
	configure(restarted)
	if err := engine.WalkIPLeaseReleases(restarted.RestoreLeaseReleaseCutoff, restarted.RestoreLeaseReassignment); err != nil {
		t.Fatal(err)
	}
	if err := engine.WalkStickyIPs(restarted.RestoreStickyIP); err != nil {
		t.Fatal(err)
	}
	if restarted.stickyIPs.Size() != 50 {
		t.Fatalf("expected 50 idle accounts to keep their remembered IP, got %d", restarted.stickyIPs.Size())
	}
	entries, err := engine.LoadIPHistory()
	if err != nil || len(entries) != 112 {
		t.Fatalf("persisted history after reset: %d %v", len(entries), err)
	}
	restarted.RestoreIPHistory(entries)
	if restarted.HistoricalIPCount(old) != 0 {
		t.Fatal("restored cleared history for the old IP")
	}
	restarted.RestoreLeases(stale)
	if restarted.LeaseIPCount(old) != 0 {
		t.Fatal("weak cache restored released leases")
	}
	if _, err := restarted.RouteRequest(p.Name, "account-0", ""); !errors.Is(err, ErrNoAvailableNodes) {
		t.Fatalf("only the released IP available: %v", err)
	}
	if unchanged, err := restarted.RouteRequest(p.Name, "new-account", ""); err != nil || unchanged.EgressIP != old {
		t.Fatalf("unrelated account affected: %+v %v", unchanged, err)
	}
	for i, ip := range append(historical, unused) {
		h, e := newRoutableEntry(t, fmt.Sprintf(`{"id":"alternate-%d"}`, i), ip.String())
		pool.addEntry(h, e)
	}
	pool.rebuildPlatformView(p)
	var group sync.WaitGroup
	for i := range 112 {
		group.Go(func() {
			got, err := restarted.RouteRequest(p.Name, fmt.Sprintf("account-%d", i), "")
			if want := historical[i%len(historical)]; err != nil || got.EgressIP != want {
				t.Errorf("account-%d replacement=%+v err=%v, want %s", i, got, err, want)
			}
		})
	}
	group.Wait()
	for _, ip := range historical {
		if leases, count := restarted.LeaseIPCount(ip), restarted.HistoricalIPCount(ip); leases != 56 || count != 56 {
			t.Errorf("%s replacement leases=%d historical count=%d", ip, leases, count)
		}
	}
	if restarted.LeaseIPCount(unused) != 0 || restarted.pendingReassignments.Size() != 0 {
		t.Fatalf("unused exit leases=%d pending=%d", restarted.LeaseIPCount(unused), restarted.pendingReassignments.Size())
	}
	if err := engine.WalkIPLeaseReleases(func(netip.Addr, int64) {}, func(model.LeaseReassignment) { t.Error("completed move still pending") }); err != nil {
		t.Fatal(err)
	}
}

func TestReleaseIPLeasesRespectsOtherBindingsAndEachPlatform(t *testing.T) {
	old := netip.MustParseAddr("192.0.2.1")
	other := netip.MustParseAddr("192.0.2.2")
	for _, policy := range []platform.AllocationPolicy{platform.AllocationPolicyBalanced, platform.AllocationPolicyPreferIdleIP, platform.AllocationPolicyPreferLowLatency} {
		t.Run(string(policy), func(t *testing.T) {
			r, p := historyTestRouter(t, old.String())
			p.StickyReuseIP = true
			pool := r.pool.(*routerTestPool)
			second := platform.NewPlatform("second", "Second", nil, nil)
			second.AllocationPolicy = policy
			pool.addPlatform(second)
			pool.rebuildPlatformView(second)
			for _, plat := range []*platform.Platform{p, second} {
				if _, err := r.RouteRequest(plat.Name, "alice", ""); err != nil {
					t.Fatal(err)
				}
			}
			alice := sha256.Sum256([]byte("alice"))
			r.RestoreStickyIP(model.StickyIP{AccountHash: alice, EgressIP: other, UpdatedAtNs: time.Now().UnixNano()})
			result, err := r.ReleaseIPLeases(old, false)
			if err != nil || result != (IPLeaseReleaseResult{2, 1, false}) || r.HistoricalIPCount(old) != 1 {
				t.Fatalf("release=%+v err=%v", result, err)
			}
			if got, ok := r.stickyIPs.Load(alice); !ok || got.IP != other {
				t.Fatalf("lost newer binding on another IP: %+v", got)
			}
			h, e := newRoutableEntry(t, `{"id":"alternate"}`, other.String())
			pool.addEntry(h, e)
			pool.rebuildPlatformView(p)
			if got, err := r.RouteRequest(p.Name, "alice", ""); err != nil || got.EgressIP != other {
				t.Fatalf("first platform: %+v %v", got, err)
			}
			if _, err := r.RouteRequest(second.Name, "alice", ""); !errors.Is(err, ErrNoAvailableNodes) {
				t.Fatalf("second platform silently reused the old IP: %v", err)
			}
			pool.rebuildPlatformView(second)
			if got, err := r.RouteRequest(second.Name, "alice", ""); err != nil || got.EgressIP != other {
				t.Fatalf("second platform: %+v %v", got, err)
			}
		})
	}
}

func TestIPLeaseReassignmentRanksRecordedExitsByAdjustedHistoryThenActiveLoad(t *testing.T) {
	old := netip.MustParseAddr("192.0.2.1")
	remembered := netip.MustParseAddr("192.0.2.2")
	busier := netip.MustParseAddr("192.0.2.3")
	unused := netip.MustParseAddr("192.0.2.4")
	for _, tc := range []struct {
		name  string
		count int64
		want  netip.Addr
	}{
		{"lower adjusted count wins", 30, busier},
		{"active load breaks a tie", 3, remembered},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, p := historyTestRouter(t, old.String())
			p.StickyReuseIP = true
			if _, err := r.RouteRequest(p.Name, "alice", ""); err != nil {
				t.Fatal(err)
			}
			r.RestoreIPHistory([]model.IPHistory{
				historyEntry("alice", remembered, 1),
				historyEntry("alice", busier, 1),
				historyEntry("bob", busier, 1),
				historyEntry("carol", busier, 1),
			})
			r.RestoreStickyIP(model.StickyIP{AccountHash: sha256.Sum256([]byte("alice")), EgressIP: remembered, UpdatedAtNs: time.Now().UnixNano()})
			if _, err := r.UpdateIPHistory(map[netip.Addr]int64{old: 9, remembered: tc.count}); err != nil {
				t.Fatal(err)
			}
			pool := r.pool.(*routerTestPool)
			for i, ip := range []netip.Addr{remembered, busier, unused} {
				h, e := newRoutableEntry(t, fmt.Sprintf(`{"id":"alternative-%d"}`, i), ip.String())
				pool.addEntry(h, e)
				if ip == busier {
					r.RestoreLeases([]model.Lease{{PlatformID: p.ID, Account: "bob", NodeHash: h.Hex(), EgressIP: busier.String(),
						CreatedAtNs: 1, ExpiryNs: time.Now().Add(time.Hour).UnixNano()}})
				}
			}
			pool.rebuildPlatformView(p)
			if got, err := r.RouteRequest(p.Name, "alice", ""); err != nil || got.EgressIP != tc.want {
				t.Fatalf("replacement=%+v err=%v, want %s", got, err, tc.want)
			}
			if r.HistoricalIPCount(remembered) != tc.count || r.HistoricalIPCount(busier) != 3 || r.HistoricalIPCount(unused) != 0 {
				t.Fatal("reuse changed historical counts")
			}
		})
	}
}

func TestIPLeaseReassignmentFallsBackAfterHistoricalExitFailsVerification(t *testing.T) {
	old := netip.MustParseAddr("192.0.2.1")
	historical := netip.MustParseAddr("192.0.2.2")
	fallback := netip.MustParseAddr("192.0.2.3")
	r, p := historyTestRouter(t, old.String())
	if _, err := r.RouteRequest(p.Name, "alice", ""); err != nil {
		t.Fatal(err)
	}
	r.RestoreIPHistory([]model.IPHistory{
		historyEntry("alice", historical, 1),
		historyEntry("bob", fallback, 1),
		historyEntry("carol", fallback, 1),
	})
	if _, err := r.ReleaseIPLeases(old, false); err != nil {
		t.Fatal(err)
	}
	pool := r.pool.(*routerTestPool)
	failedHash, failedEntry := newRoutableEntry(t, `{"id":"historical"}`, historical.String())
	fallbackHash, fallbackEntry := newRoutableEntry(t, `{"id":"fallback"}`, fallback.String())
	pool.addEntry(failedHash, failedEntry)
	pool.addEntry(fallbackHash, fallbackEntry)
	pool.rebuildPlatformView(p)
	attempts := 0
	r.verifyNode = func(_ *platform.Platform, h node.Hash) error {
		if h == failedHash {
			attempts++
			return errors.New("historical exit failed verification")
		}
		return nil
	}
	if got, err := r.RouteRequest(p.Name, "alice", ""); err != nil || got.EgressIP != fallback || attempts != 1 {
		t.Fatalf("replacement=%+v verification attempts=%d err=%v", got, attempts, err)
	}
	if r.HistoricalIPCount(historical) != 1 || r.HistoricalIPCount(fallback) != 3 {
		t.Fatal("fallback did not record the newly used exit exactly once")
	}
}

type failingReleaseStore struct {
	releaseErr, completeErr error
}

func (s *failingReleaseStore) SaveIPLeaseReleases([]model.IPLeaseRelease, int64, []model.LeaseReassignment) error {
	return s.releaseErr
}

func (s *failingReleaseStore) CompleteLeaseReassignments([]model.LeaseReassignment) error {
	return s.completeErr
}

func TestIPLeaseReleasePersistenceFailureCanRetry(t *testing.T) {
	r, p := historyTestRouter(t, "192.0.2.1", "192.0.2.2")
	p.StickyReuseIP = true
	old, err := r.RouteRequest(p.Name, "alice", "")
	if err != nil {
		t.Fatal(err)
	}
	store := &failingReleaseStore{releaseErr: errors.New("disk full")}
	r.releaseStore = store
	if _, err := r.ReleaseIPLeases(old.EgressIP, true); err == nil || r.LeaseIPCount(old.EgressIP) != 1 || r.HistoricalIPCount(old.EgressIP) != 1 || r.stickyIPs.Size() != 1 {
		t.Fatalf("failed release changed state: %v", err)
	}
	store.releaseErr = nil
	if _, err := r.ReleaseIPLeases(old.EgressIP, true); err != nil {
		t.Fatal(err)
	}
	store.completeErr = errors.New("disk full")
	if _, err := r.RouteRequest(p.Name, "alice", ""); err == nil || r.pendingReassignments.Size() != 1 {
		t.Fatal("completion failure lost the exclusion")
	}
	store.completeErr = nil
	got, err := r.RouteRequest(p.Name, "alice", "")
	if err != nil || got.EgressIP == old.EgressIP || r.LeaseIPCount(got.EgressIP) != 1 || r.pendingReassignments.Size() != 0 {
		t.Fatalf("retry=%+v %v", got, err)
	}
}

func TestEditIPHistoryBatchReassignsChangedExitsAndKeepsDistinctMarkersAcrossRestart(t *testing.T) {
	a := netip.MustParseAddr("192.0.2.1")
	b := netip.MustParseAddr("2001:db8::2")
	untouched := netip.MustParseAddr("192.0.2.3")
	r, first := historyTestRouter(t, a.String(), b.String(), untouched.String())
	pool := r.pool.(*routerTestPool)
	second := platform.NewPlatform("second", "Second", nil, nil)
	pool.addPlatform(second)
	pool.rebuildPlatformView(second)
	first.StickyReuseIP, second.StickyReuseIP, second.IPGovernanceEnabled = true, true, true
	engine, closer, err := state.PersistenceBootstrap(t.TempDir(), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer closer.Close()
	configure := func(router *Router) {
		router.ipHistory.save, router.ipHistory.remove = engine.SaveIPHistory, engine.DeleteIPHistory
		router.saveStickyIP, router.releaseStore = engine.SaveStickyIP, engine
	}
	configure(r)
	for _, ip := range []netip.Addr{a, b} {
		for _, account := range []string{"shared", "idle"} {
			if err := r.ipHistory.record(account, ip, nil); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := r.ipHistory.record("another", untouched, nil); err != nil {
		t.Fatal(err)
	}
	leases := []model.Lease{
		{PlatformID: first.ID, Account: "shared", EgressIP: a.String()},
		{PlatformID: second.ID, Account: "shared", EgressIP: b.String()},
		{PlatformID: first.ID, Account: "another", EgressIP: untouched.String()},
	}
	for i := range leases {
		leases[i].NodeHash = node.Zero.Hex()
		leases[i].CreatedAtNs, leases[i].ExpiryNs = 1, time.Now().Add(time.Hour).UnixNano()
	}
	r.RestoreLeases(leases)
	targets := map[netip.Addr]int64{a: 9, b: 0, untouched: 1}
	// Even a multi-IP persistence failure cannot release the first exit or set its count.
	r.releaseStore = &failingReleaseStore{releaseErr: errors.New("disk full")}
	if _, err := r.UpdateIPHistory(targets); err == nil || r.HistoricalIPCount(a) != 2 || r.HistoricalIPCount(b) != 2 ||
		r.LeaseIPCount(a) != 1 || r.LeaseIPCount(b) != 1 || r.pendingReassignments.Size() != 0 {
		t.Fatalf("failed batch changed state: %v", err)
	}
	r.releaseStore = engine
	got, err := r.UpdateIPHistory(targets)
	if err != nil || got != (IPHistoryUpdateResult{2, 2, 1}) || r.LeaseIPCount(untouched) != 1 {
		t.Fatalf("batch=%+v err=%v untouched=%d", got, err, r.LeaseIPCount(untouched))
	}
	restarted := newTestRouter(pool, nil)
	configure(restarted)
	history, err := engine.LoadIPHistory()
	if err != nil || len(history) != 5 {
		t.Fatalf("real markers=%d err=%v", len(history), err)
	}
	restarted.RestoreIPHistory(history)
	if err := engine.WalkIPHistoryAdjustments(restarted.RestoreIPHistoryAdjustment); err != nil {
		t.Fatal(err)
	}
	if err := engine.WalkIPLeaseReleases(restarted.RestoreLeaseReleaseCutoff, restarted.RestoreLeaseReassignment); err != nil {
		t.Fatal(err)
	}
	restarted.RestoreLeases(leases)
	if restarted.LeaseIPCount(a) != 0 || restarted.LeaseIPCount(b) != 0 || restarted.LeaseIPCount(untouched) != 1 {
		t.Fatal("restored stale leases or lost untouched lease")
	}
	for _, tc := range []struct {
		name string
		want netip.Addr
	}{{first.Name, b}, {second.Name, a}} {
		got, err := restarted.RouteRequest(tc.name, "shared", "")
		if err != nil || got.EgressIP != tc.want {
			t.Fatalf("new lease for %s: %+v %v", tc.name, got, err)
		}
	}
	if restarted.HistoricalIPCount(a) != 9 || restarted.HistoricalIPCount(b) != 0 {
		t.Fatal("returning account incremented an edited count")
	}
	if got, err := restarted.UpdateIPHistory(targets); err != nil || got != (IPHistoryUpdateResult{}) ||
		restarted.LeaseIPCount(a) != 1 || restarted.LeaseIPCount(b) != 1 {
		t.Fatalf("replaying identical targets moved a replacement lease: %+v %v", got, err)
	}
	if got, err := restarted.RouteRequest(first.Name, "new", ""); err != nil || got.EgressIP != b || restarted.HistoricalIPCount(b) != 1 {
		t.Fatalf("new account did not use edited counts: %+v %v", got, err)
	}
	if err := restarted.ResetIPHistory(b); err != nil {
		t.Fatal(err)
	}
	if _, err := restarted.ReleaseIPLeases(a, true); err != nil {
		t.Fatal(err)
	}
	if err := engine.WalkIPHistoryAdjustments(func(netip.Addr, int64) { t.Error("cleared offset still persisted") }); err != nil {
		t.Fatal(err)
	}
	if _, err := restarted.RouteRequest(first.Name, "new", ""); err != nil || restarted.HistoricalIPCount(b) != 1 {
		t.Fatalf("explicit reset did not restart deduplication: %v", err)
	}
}

func TestConcurrentIPReleaseAndRoutingKeepLeaseCounts(t *testing.T) {
	r, p := historyTestRouter(t, "192.0.2.1", "192.0.2.2")
	p.StickyReuseIP = true
	old := netip.MustParseAddr("192.0.2.1")
	start := make(chan struct{})
	var group sync.WaitGroup
	for i := range 24 {
		account := fmt.Sprintf("user-%d", i)
		group.Go(func() {
			<-start
			for range 20 {
				if _, err := r.RouteRequest(p.Name, account, ""); err != nil {
					t.Error(err)
					return
				}
			}
		})
	}
	group.Go(func() {
		<-start
		for range 12 {
			if _, err := r.ReleaseIPLeases(old, true); err != nil {
				t.Error(err)
				return
			}
		}
	})
	close(start)
	group.Wait()
	counts := make(map[netip.Addr]int64)
	r.RangeLeases(p.ID, func(_ string, l Lease) bool { counts[l.EgressIP]++; return true })
	for _, ip := range []netip.Addr{old, netip.MustParseAddr("192.0.2.2")} {
		if r.LeaseIPCount(ip) != counts[ip] || r.ipHistory.counts.Reserved(ip) != 0 {
			t.Errorf("%s leases=%d counter=%d history reservations=%d", ip, counts[ip], r.LeaseIPCount(ip), r.ipHistory.counts.Reserved(ip))
		}
	}
}
