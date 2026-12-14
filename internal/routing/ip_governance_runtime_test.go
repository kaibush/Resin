package routing

import (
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

func TestRotateAccountLeaseNeverReturnsExcludedIPAcrossBalancePlan(t *testing.T) {
	r, p := historyTestRouter(t, "192.0.2.1", "192.0.2.2", "192.0.2.3")
	p.AllocationPolicy, p.StickyReuseIP = platform.AllocationPolicyPreferIdleIP, true

	first, err := r.RouteRequest(p.Name, "alice", "")
	if err != nil {
		t.Fatal(err)
	}
	// Force balancePlan creation pointing alice to first.EgressIP.
	r.prepareIPBalancePlan(p, r.ensurePlatformState(p.ID))

	res, err := r.RotateAccountLease(RotateAccountLeaseRequest{
		PlatformID:     p.ID,
		Account:        "alice",
		ExcludeCurrent: true,
		Reason:         "missing_thinking",
		Attempt:        1,
	})
	if err != nil {
		t.Fatal(err)
	}
	if res.ReleasedLeases != 1 || res.PreviousIP != first.EgressIP.String() {
		t.Fatalf("unexpected rotate result: %+v", res)
	}

	second, err := r.RouteRequest(p.Name, "alice", "")
	if err != nil {
		t.Fatal(err)
	}
	if second.EgressIP == first.EgressIP {
		t.Fatalf("rotated route snapped back to excluded IP %s", first.EgressIP)
	}

	// Even while old balancePlan is cached, subsequent requests stay on second.EgressIP.
	third, err := r.RouteRequest(p.Name, "alice", "")
	if err != nil {
		t.Fatal(err)
	}
	if third.EgressIP != second.EgressIP {
		t.Fatalf("expected sticky stay on %s, got %s", second.EgressIP, third.EgressIP)
	}

	// After balancePlan invalidation and rebuild, still must not snap back to excluded IP.
	r.InvalidateBalancePlans()
	r.prepareIPBalancePlan(p, r.ensurePlatformState(p.ID))
	fourth, err := r.RouteRequest(p.Name, "alice", "")
	if err != nil {
		t.Fatal(err)
	}
	if fourth.EgressIP == first.EgressIP {
		t.Fatalf("after plan rebuild, snapped back to excluded IP %s", first.EgressIP)
	}
}

func TestRotateAccountLeaseMultiAttemptNoOscillation(t *testing.T) {
	r, p := historyTestRouter(t, "192.0.2.1", "192.0.2.2", "192.0.2.3")
	p.AllocationPolicy, p.StickyReuseIP = platform.AllocationPolicyPreferIdleIP, true

	r1, err := r.RouteRequest(p.Name, "alice", "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.RotateAccountLease(RotateAccountLeaseRequest{
		PlatformID:     p.ID,
		Account:        "alice",
		ExcludeCurrent: true,
		Reason:         "missing_thinking",
		Attempt:        1,
	}); err != nil {
		t.Fatal(err)
	}
	r2, err := r.RouteRequest(p.Name, "alice", "")
	if err != nil {
		t.Fatal(err)
	}
	if r2.EgressIP == r1.EgressIP {
		t.Fatalf("attempt 1 did not switch IP: %s", r2.EgressIP)
	}
	if _, err := r.RotateAccountLease(RotateAccountLeaseRequest{
		PlatformID:     p.ID,
		Account:        "alice",
		ExcludeCurrent: true,
		ExcludeIPs:     []netip.Addr{r1.EgressIP, r2.EgressIP},
		Reason:         "missing_thinking",
		Attempt:        2,
	}); err != nil {
		t.Fatal(err)
	}
	r3, err := r.RouteRequest(p.Name, "alice", "")
	if err != nil {
		t.Fatal(err)
	}
	if r3.EgressIP == r1.EgressIP || r3.EgressIP == r2.EgressIP {
		t.Fatalf("oscillated back to tried IP: r1=%s r2=%s r3=%s", r1.EgressIP, r2.EgressIP, r3.EgressIP)
	}
}

func TestSoftFallbackKeepsAccountAliveWhenStrictFailClosedDisabled(t *testing.T) {
	r, p := historyTestRouter(t, "192.0.2.1", "192.0.2.2")
	p.AllocationPolicy, p.StickyReuseIP = platform.AllocationPolicyPreferIdleIP, true

	// Default StrictFailClosed is false.
	r.staticGovernanceCfg.AccountIPLimit = 1
	r.staticGovernanceCfg.IPAccountLimit = 1
	r.staticGovernanceCfg.IPActiveLimit = 1
	r.staticGovernanceCfg.AccountRotationNewIPMax = 0
	r.staticGovernanceCfg.StrictFailClosed = false

	// Give alice historical exposure to 192.0.2.1.
	if _, err := r.RouteRequest(p.Name, "alice", ""); err != nil {
		t.Fatal(err)
	}
	// Rotate & exclude r1.EgressIP; alice has D(a)=1==limit and no other historical IP.
	if _, err := r.RotateAccountLease(RotateAccountLeaseRequest{
		PlatformID:     p.ID,
		Account:        "alice",
		ExcludeCurrent: true,
		Reason:         "missing_thinking",
		Attempt:        1,
	}); err != nil {
		t.Fatal(err)
	}

	// Should soft-fallback via 4c FALLBACK_EXCLUDED_IP instead of failing with 503.
	r2, err := r.RouteRequest(p.Name, "alice", "")
	if err != nil {
		t.Fatalf("expected soft fallback to keep account alive, got err: %v", err)
	}
	if r2.DegradedReason != DegradedFallbackExcludedIP {
		t.Fatalf("expected %s, got %q", DegradedFallbackExcludedIP, r2.DegradedReason)
	}
	// Within 60s debounce window, next request should reuse lease without re-selecting.
	r3, err := r.RouteRequest(p.Name, "alice", "")
	if err != nil {
		t.Fatal(err)
	}
	if r3.LeaseCreated {
		t.Fatal("expected 60s degraded debounce to prevent immediate re-selection")
	}

	if r3.DegradedReason != r2.DegradedReason {
		t.Fatalf("cached lease lost degradation reason: %+v", r3)
	}
	r.staticGovernanceCfg.StrictFailClosed = true
	r.InvalidateBalancePlans()
	if _, err := r.RouteRequest(p.Name, "alice", ""); !errors.Is(err, ErrIPRotationExhausted) {
		t.Fatalf("expected ErrIPRotationExhausted in strict mode, got %v", err)
	}
}

func TestRotationAndManualIsolationAcrossPolicies(test *testing.T) {
	for _, policy := range []platform.AllocationPolicy{platform.AllocationPolicyBalanced, platform.AllocationPolicyPreferLowLatency, platform.AllocationPolicyPreferIdleIP} {
		test.Run(string(policy), func(test *testing.T) {
			router, plat := historyTestRouter(test, "192.0.2.10", "192.0.2.20")
			plat.AllocationPolicy, plat.StickyReuseIP = policy, true
			first, err := router.RouteRequest(plat.Name, "alice", "")
			if err != nil {
				test.Fatal(err)
			}
			if _, err := router.RotateAccountLease(RotateAccountLeaseRequest{PlatformID: plat.ID, Account: "alice", ExcludeCurrent: true}); err != nil {
				test.Fatal(err)
			}
			second, err := router.RouteRequest(plat.Name, "alice", "")
			if err != nil || first.EgressIP == second.EgressIP {
				test.Fatalf("rotation failed: %+v %v", second, err)
			}
			if _, err := router.QuarantineIPs([]netip.Addr{first.EgressIP, second.EgressIP}, "manual", "test", 0, false); err != nil {
				test.Fatal(err)
			}
			for _, account := range []string{"alice", "bob", ""} {
				if result, err := router.RouteRequest(plat.Name, account, ""); err == nil {
					test.Fatalf("manual isolation bypassed for %q: %+v", account, result)
				}
			}
		})
	}
}

func TestManualQuarantineSurvivesReleaseFailureAndAutoUpdate(test *testing.T) {
	router, plat := historyTestRouter(test, "192.0.2.10")
	result, err := router.RouteRequest(plat.Name, "alice", "")
	if err != nil {
		test.Fatal(err)
	}
	failure := errors.New("release failed")
	router.releaseStore = &failingReleaseStore{releaseErr: failure}
	ips := []netip.Addr{result.EgressIP}
	partial, err := router.QuarantineIPs(ips, "manual", "manual", 0, true)
	if !errors.Is(err, failure) || len(partial.QuarantinedIPs) != 1 {
		test.Fatalf("partial success not reported: %+v %v", partial, err)
	}
	applied, err := router.QuarantineIPs(ips, "auto", "automatic", time.Hour, true)
	if err != nil || len(applied.QuarantinedIPs) != 0 || !router.isManuallyQuarantined(result.EgressIP, time.Now().Add(2*time.Hour).UnixNano()) {
		test.Fatalf("manual quarantine overwritten: %+v %v", applied, err)
	}
}

func TestHistoricalCapacityTracksLoadAndQuarantineExpiry(test *testing.T) {
	router, plat := historyTestRouter(test, "192.0.2.10", "192.0.2.20", "192.0.2.30")
	plat.AllocationPolicy = platform.AllocationPolicyPreferIdleIP
	state := router.ensurePlatformState(plat.ID)
	stats := state.IPLoadStats
	nodes := stats.candidateNodes(plat.View(), router.pool)
	busy, idle := netip.MustParseAddr("192.0.2.10"), netip.MustParseAddr("192.0.2.20")
	check := func(now time.Time, expected int64) {
		test.Helper()
		router.prepareIPBalancePlan(plat, state)
		if got := router.historicalCapacity(stats, nodes, router.GovernanceConfig(), now.UnixNano()); got != expected {
			test.Fatalf("capacity=%d expected=%d", got, expected)
		}
	}
	stats.Inc(busy)
	check(time.Now(), 1)
	stats.Inc(busy)
	check(time.Now(), 1)
	router.globalIPStats.Reserve(idle)
	check(time.Now(), 2)
	router.globalIPStats.Unreserve(idle)
	check(time.Now(), 1)
	if _, err := router.QuarantineIPs([]netip.Addr{idle}, "manual", "test", time.Hour, false); err != nil {
		test.Fatal(err)
	}
	check(time.Now(), 2)
	check(time.Now().Add(2*time.Hour), 1)
}

func TestPendingEmergencyBudgetAcrossPlatforms(test *testing.T) {
	router, first := historyTestRouter(test, "192.0.2.10", "192.0.2.20", "192.0.2.30")
	pool := router.pool.(*routerTestPool)
	second := platform.NewPlatform("second", "Second", nil, nil)
	pool.addPlatform(second)
	pool.rebuildPlatformView(second)
	for _, plat := range []*platform.Platform{first, second} {
		plat.StickyTTLNs = int64(time.Hour)
		plat.AllocationPolicy = platform.AllocationPolicyPreferIdleIP
	}
	router.staticGovernanceCfg.StrictFailClosed = true
	router.staticGovernanceCfg.AccountRotationNewIPMax = 1
	if _, err := router.RouteRequest(first.Name, "alice", ""); err != nil {
		test.Fatal(err)
	}
	if _, err := router.RotateAccountLease(RotateAccountLeaseRequest{PlatformID: first.ID, Account: "alice", ExcludeCurrent: true}); err != nil {
		test.Fatal(err)
	}
	started, release, finished := make(chan struct{}), make(chan struct{}), make(chan error, 1)
	router.verifyNode = func(plat *platform.Platform, _ node.Hash) error {
		if plat == first {
			close(started)
			<-release
		}
		return nil
	}
	go func() {
		_, err := router.RouteRequest(first.Name, "alice", "")
		finished <- err
	}()
	select {
	case <-started:
	case <-time.After(3 * time.Second):
		close(release)
		test.Fatal("verification did not start")
	}
	_, secondErr := router.RouteRequest(second.Name, "alice", "")
	close(release)
	if firstErr := <-finished; firstErr != nil || !errors.Is(secondErr, ErrIPRotationExhausted) {
		test.Fatalf("first=%v second=%v", firstErr, secondErr)
	}
	if used := router.emergencyNewIPs.count24h("alice", time.Now().UnixNano()); used != 1 || router.AccountExposureCount("alice") != 2 {
		test.Fatalf("used=%d history=%d", used, router.AccountExposureCount("alice"))
	}
}

func TestEmergencyReservationReleasedOnSaveFailure(test *testing.T) {
	router, plat := historyTestRouter(test, "192.0.2.10", "192.0.2.20")
	plat.AllocationPolicy = platform.AllocationPolicyPreferIdleIP
	router.staticGovernanceCfg.StrictFailClosed = true
	router.staticGovernanceCfg.AccountRotationNewIPMax = 1
	if _, err := router.RotateAccountLease(RotateAccountLeaseRequest{PlatformID: plat.ID, Account: "alice", ExcludeIPs: []netip.Addr{netip.MustParseAddr("192.0.2.10")}}); err != nil {
		test.Fatal(err)
	}
	failure := errors.New("storage unavailable")
	router.exposures.save = func(model.IPHistory) error { return failure }
	if _, err := router.RouteRequest(plat.Name, "alice", ""); !errors.Is(err, failure) {
		test.Fatalf("save failure lost: %v", err)
	}
	if router.exposures.countAccountWithReserved("alice") != 0 || router.LeaseCount(plat.ID) != 0 || !router.emergencyNewIPs.available("alice", time.Now().UnixNano(), 1) {
		test.Fatal("failed allocation kept reservations or lease")
	}
	router.exposures.save = nil
	if _, err := router.RouteRequest(plat.Name, "alice", ""); err != nil {
		test.Fatal(err)
	}
}

func TestRecoveryScoreRequiresDistinctIPAndMatchingEpisode(test *testing.T) {
	router, plat := historyTestRouter(test, "192.0.2.10", "192.0.2.20")
	source := netip.MustParseAddr("192.0.2.10")
	request := RotationOutcomeRequest{PlatformID: plat.ID, Account: "alice", Outcome: "recovered", EpisodeID: "episode", FromIPs: []netip.Addr{source}, ActiveIP: source}
	router.anomalyTracker.recordTentative(source, "alice", "episode", time.Hour, time.Now().UnixNano())
	check := func(expected int) {
		test.Helper()
		if _, err := router.ReportRotationOutcome(request); err != nil {
			test.Fatal(err)
		}
		if got := router.IPGovernanceStatus(source).RecentAnomalyWeight; got != expected {
			test.Fatalf("weight=%d expected=%d", got, expected)
		}
	}
	check(0)
	request.ActiveIP = netip.MustParseAddr("192.0.2.20")
	router.anomalyTracker.recordTentative(source, "alice", "next", time.Hour, time.Now().UnixNano())
	check(1)
	request.EpisodeID = "next"
	check(2)
	check(2)
}

func TestRotatePrefersCleanLowLoadHistoricalIPOverNewExposure(t *testing.T) {
	r, p := historyTestRouter(t, "192.0.2.1", "192.0.2.2", "192.0.2.3", "192.0.2.4")
	p.AllocationPolicy, p.StickyReuseIP = platform.AllocationPolicyPreferIdleIP, true

	ip1 := netip.MustParseAddr("192.0.2.1")
	ip2 := netip.MustParseAddr("192.0.2.2")
	ip3 := netip.MustParseAddr("192.0.2.3")
	// Alice has historical exposures on ip1, ip2 (H=5), ip3 (H=1). ip4 is brand new.
	_ = r.exposures.record("alice", ip1)
	_ = r.exposures.record("alice", ip2)
	_ = r.exposures.record("alice", ip3)
	for i := 0; i < 4; i++ {
		_ = r.exposures.record(fmt.Sprintf("other-%d", i), ip2)
	}
	// Exclude ip1.
	if _, err := r.RotateAccountLease(RotateAccountLeaseRequest{
		PlatformID: p.ID,
		Account:    "alice",
		ExcludeIPs: []netip.Addr{ip1},
		Reason:     "missing_thinking",
		Attempt:    1,
	}); err != nil {
		t.Fatal(err)
	}
	beforeD := r.AccountExposureCount("alice")
	got, err := r.RouteRequest(p.Name, "alice", "")
	if err != nil {
		t.Fatal(err)
	}
	if got.EgressIP != ip3 {
		t.Fatalf("expected lower H(i) historical IP %s, got %s", ip3, got.EgressIP)
	}
	if r.AccountExposureCount("alice") != beforeD {
		t.Fatalf("D(a) increased from %d to %d", beforeD, r.AccountExposureCount("alice"))
	}
}

func TestRotateConcurrentWaveDoesNotConcentrate(t *testing.T) {
	ips := make([]string, 20)
	for i := range ips {
		ips[i] = fmt.Sprintf("192.0.2.%d", i+1)
	}
	r, p := historyTestRouter(t, ips...)
	p.AllocationPolicy, p.StickyReuseIP = platform.AllocationPolicyPreferIdleIP, true

	// Seed 50 accounts with shared historical pool.
	for i := 0; i < 50; i++ {
		acct := fmt.Sprintf("acct-%02d", i)
		for j := 0; j < 10; j++ {
			_ = r.exposures.record(acct, netip.MustParseAddr(ips[(i+j)%len(ips)]))
		}
	}

	var wg sync.WaitGroup
	counts := make(map[netip.Addr]int)
	var mu sync.Mutex
	for i := 0; i < 50; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			acct := fmt.Sprintf("acct-%02d", idx)
			_, _ = r.RotateAccountLease(RotateAccountLeaseRequest{
				PlatformID: p.ID,
				Account:    acct,
				ExcludeIPs: []netip.Addr{netip.MustParseAddr(ips[idx%len(ips)])},
				Reason:     "missing_thinking",
				Attempt:    1,
			})
			res, err := r.RouteRequest(p.Name, acct, "")
			if err != nil {
				t.Errorf("route %s: %v", acct, err)
				return
			}
			mu.Lock()
			counts[res.EgressIP]++
			mu.Unlock()
		}(i)
	}
	wg.Wait()

	maxPerIP := 0
	for _, c := range counts {
		if c > maxPerIP {
			maxPerIP = c
		}
	}
	// 50 accounts across 20 IPs -> average 2.5; should not pile up on one IP.
	if maxPerIP > 6 {
		t.Fatalf("concurrent wave concentrated too heavily: maxPerIP=%d counts=%v", maxPerIP, counts)
	}
}

func TestNewIPCapacityNotPollutedByFullHistoryIPs(t *testing.T) {
	r, p := historyTestRouter(t, "192.0.2.1", "192.0.2.2")
	p.AllocationPolicy, p.StickyReuseIP = platform.AllocationPolicyPreferIdleIP, true
	r.staticGovernanceCfg.IPAccountLimit = 2
	r.staticGovernanceCfg.StrictFailClosed = true

	fullIP := netip.MustParseAddr("192.0.2.1")
	openIP := netip.MustParseAddr("192.0.2.2")
	// Fill fullIP to H=2 (at limit, load=0).
	_ = r.exposures.record("old1", fullIP)
	_ = r.exposures.record("old2", fullIP)
	// Put 1 active lease on openIP (load=1, H=1).
	if _, err := r.RouteRequest(p.Name, "bob", ""); err != nil {
		t.Fatal(err)
	}
	// Now alice (new account) should still be able to allocate openIP because capacity_new excludes fullIP!
	got, err := r.RouteRequest(p.Name, "alice", "")
	if err != nil {
		t.Fatalf("full-history IP polluted capacity_new: %v", err)
	}
	if got.EgressIP != openIP {
		t.Fatalf("expected %s, got %s", openIP, got.EgressIP)
	}
}

func TestUpsertLeaseRespectsExclusionsAndQuarantines(t *testing.T) {
	r, p := historyTestRouter(t, "192.0.2.1", "192.0.2.2")
	p.AllocationPolicy, p.StickyReuseIP = platform.AllocationPolicyPreferIdleIP, true

	ip1 := netip.MustParseAddr("192.0.2.1")
	if _, err := r.QuarantineIPs([]netip.Addr{ip1}, "manual", "test_quarantine", 0, true); err != nil {
		t.Fatal(err)
	}
	nowNs := time.Now().UnixNano()
	err := r.UpsertLease(model.Lease{
		PlatformID:     p.ID,
		Account:        "alice",
		NodeHash:       "00000000000000000000000000000001",
		EgressIP:       ip1.String(),
		CreatedAtNs:    nowNs,
		ExpiryNs:       nowNs + int64(time.Hour),
		LastAccessedNs: nowNs,
	})
	if err != nil {
		t.Fatal(err)
	}
	lease := r.ReadLease(model.LeaseKey{PlatformID: p.ID, Account: "alice"})
	if lease == nil || lease.EgressIP == ip1.String() {
		t.Fatalf("UpsertLease bypassed quarantine and bound to %v", lease)
	}
}

func TestAutoQuarantineAuditModeAndWaveCircuitBreaker(t *testing.T) {
	ips := make([]string, 30)
	for i := range ips {
		ips[i] = fmt.Sprintf("192.0.2.%d", i+1)
	}
	r, p := historyTestRouter(t, ips...)
	p.AllocationPolicy, p.StickyReuseIP = platform.AllocationPolicyPreferIdleIP, true

	// 1. Audit mode: reaches threshold=3, marks AuditQuarantineSuggested, does NOT quarantine.
	r.staticGovernanceCfg.AutoQuarantineMode = "audit"
	r.staticGovernanceCfg.QuarantineWeightThreshold = 3
	targetIP := netip.MustParseAddr(ips[0])
	_, _ = r.RotateAccountLease(RotateAccountLeaseRequest{
		PlatformID: p.ID, Account: "a1", ExcludeIPs: []netip.Addr{targetIP}, Reason: "missing_thinking", EpisodeID: "ep1", Attempt: 1,
	})
	_, _ = r.ReportRotationOutcome(RotationOutcomeRequest{
		PlatformID: p.ID, Account: "a1", EpisodeID: "ep1", Outcome: "recovered", FromIPs: []netip.Addr{targetIP},
	})
	_, _ = r.RotateAccountLease(RotateAccountLeaseRequest{
		PlatformID: p.ID, Account: "a2", ExcludeIPs: []netip.Addr{targetIP}, Reason: "missing_thinking", EpisodeID: "ep2", Attempt: 1,
	})
	st := r.IPGovernanceStatus(targetIP)
	if st.Quarantined || !st.AuditQuarantineSuggested || st.RecentAnomalyWeight < 3 {
		t.Fatalf("audit mode mismatch: %+v", st)
	}

	// 2. Enforce mode: exhausted revokes tentative strike; recovered + strike triggers auto quarantine.
	r.staticGovernanceCfg.AutoQuarantineMode = "enforce"
	r.staticGovernanceCfg.AutoQuarantineMaxPercent = 10
	badIP := netip.MustParseAddr(ips[1])
	_, _ = r.RotateAccountLease(RotateAccountLeaseRequest{
		PlatformID: p.ID, Account: "bad-acct", ExcludeIPs: []netip.Addr{badIP}, Reason: "missing_thinking", EpisodeID: "ep-bad", Attempt: 1,
	})
	_, _ = r.ReportRotationOutcome(RotationOutcomeRequest{
		PlatformID: p.ID, Account: "bad-acct", EpisodeID: "ep-bad", Outcome: "exhausted", FromIPs: []netip.Addr{badIP},
	})
	if w := r.IPGovernanceStatus(badIP).RecentAnomalyWeight; w != 0 {
		t.Fatalf("exhausted should revoke tentative strike, got weight=%d", w)
	}

	// Trigger auto quarantine on ips[2]: a3 recovers (+2) + a4 strikes (+1) = 3.
	qIP := netip.MustParseAddr(ips[2])
	_, _ = r.RotateAccountLease(RotateAccountLeaseRequest{
		PlatformID: p.ID, Account: "a3", ExcludeIPs: []netip.Addr{qIP}, Reason: "missing_thinking", EpisodeID: "ep3", Attempt: 1,
	})
	_, _ = r.ReportRotationOutcome(RotationOutcomeRequest{
		PlatformID: p.ID, Account: "a3", EpisodeID: "ep3", Outcome: "recovered", FromIPs: []netip.Addr{qIP},
	})
	rotRes, err := r.RotateAccountLease(RotateAccountLeaseRequest{
		PlatformID: p.ID, Account: "a4", ExcludeIPs: []netip.Addr{qIP}, Reason: "missing_thinking", EpisodeID: "ep4", Attempt: 1,
	})
	if err != nil {
		t.Fatal(err)
	}
	if !rotRes.IPQuarantineTriggered || !r.isQuarantined(qIP, time.Now().UnixNano()) {
		t.Fatalf("expected auto quarantine on %s, got %+v", qIP, rotRes)
	}

	// 3. Wave circuit breaker: >15 distinct IPs reporting strikes in 15m suspends auto quarantine.
	for i := 3; i < 20; i++ {
		_, _ = r.RotateAccountLease(RotateAccountLeaseRequest{
			PlatformID: p.ID,
			Account:    fmt.Sprintf("wave-%d", i),
			ExcludeIPs: []netip.Addr{netip.MustParseAddr(ips[i])},
			Reason:     "missing_thinking",
			EpisodeID:  fmt.Sprintf("wave-ep-%d", i),
			Attempt:    1,
		})
	}
	if !r.anomalyTracker.isSuspended(time.Now().UnixNano()) {
		t.Fatal("expected wave circuit breaker to suspend auto quarantine")
	}
}

func TestExclusionsAndQuarantinesSurviveRestartAndBlockStaleCacheLease(t *testing.T) {
	dir := t.TempDir()
	engine, closer, err := state.PersistenceBootstrap(dir, dir)
	if err != nil {
		t.Fatal(err)
	}
	defer closer.Close()

	pool := newRouterTestPool()
	p := platform.NewPlatform("plat-1", "Plat1", nil, nil)
	p.AllocationPolicy, p.StickyReuseIP = platform.AllocationPolicyPreferIdleIP, true
	pool.addPlatform(p)
	h1, e1 := newRoutableEntry(t, `{"n":1}`, "192.0.2.1")
	h2, e2 := newRoutableEntry(t, `{"n":2}`, "192.0.2.2")
	pool.addEntry(h1, e1)
	pool.addEntry(h2, e2)
	pool.rebuildPlatformView(p)

	r1 := NewRouter(RouterConfig{Pool: pool, GovernanceStore: engine, SaveIPExposure: engine.SaveIPExposure})
	ip1 := netip.MustParseAddr("192.0.2.1")
	ip2 := netip.MustParseAddr("192.0.2.2")

	if _, err := r1.RotateAccountLease(RotateAccountLeaseRequest{
		PlatformID: p.ID, Account: "alice", ExcludeIPs: []netip.Addr{ip1}, Reason: "missing_thinking", Attempt: 1,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := r1.QuarantineIPs([]netip.Addr{ip2}, "manual", "bad_ip", 0, false); err != nil {
		t.Fatal(err)
	}

	// Simulate restart with a fresh Router loading from SQLite before RestoreLeases.
	r2 := NewRouter(RouterConfig{Pool: pool, GovernanceStore: engine, SaveIPExposure: engine.SaveIPExposure})
	nowNs := time.Now().UnixNano()
	if err := engine.WalkAccountIPExclusions(nowNs, r2.RestoreAccountIPExclusion); err != nil {
		t.Fatal(err)
	}
	if err := engine.WalkIPQuarantines(nowNs, r2.RestoreIPQuarantine); err != nil {
		t.Fatal(err)
	}
	// Attempt to restore stale cache.db leases pointing to excluded ip1 and quarantined ip2.
	r2.RestoreLeases([]model.Lease{
		{PlatformID: p.ID, Account: "alice", NodeHash: h1.Hex(), EgressIP: ip1.String(), CreatedAtNs: nowNs, ExpiryNs: nowNs + int64(time.Hour)},
		{PlatformID: p.ID, Account: "bob", NodeHash: h2.Hex(), EgressIP: ip2.String(), CreatedAtNs: nowNs, ExpiryNs: nowNs + int64(time.Hour)},
	})
	if l := r2.ReadLease(model.LeaseKey{PlatformID: p.ID, Account: "alice"}); l != nil {
		t.Fatalf("stale excluded lease resurrected after restart: %+v", l)
	}
	if l := r2.ReadLease(model.LeaseKey{PlatformID: p.ID, Account: "bob"}); l != nil {
		t.Fatalf("stale quarantined lease resurrected after restart: %+v", l)
	}
}
