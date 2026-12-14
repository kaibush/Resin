package routing

import (
	"crypto/sha256"
	"fmt"
	"net/netip"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/Resinat/Resin/internal/model"
	"github.com/Resinat/Resin/internal/platform"
)

func BenchmarkRestartRouting(bench *testing.B) {
	const accounts, exits, edges, workers = 8830, 5219, 330121, 64
	pool := newRouterTestPool()
	plat := platform.NewPlatform("restart", "Restart", nil, nil)
	plat.StickyTTLNs = int64(time.Hour)
	plat.StickyReuseIP = true
	plat.AllocationPolicy = platform.AllocationPolicyPreferIdleIP
	pool.addPlatform(plat)
	addresses := make([]netip.Addr, exits)
	hashes := make([]string, exits)
	for index := range addresses {
		ip := netip.AddrFrom4([4]byte{10, 1, byte(index >> 8), byte(index)})
		hash, entry := newRoutableEntry(bench, fmt.Sprintf(`{"id":%d}`, index), ip.String())
		pool.addEntry(hash, entry)
		addresses[index], hashes[index] = ip, hash.Hex()
	}
	pool.rebuildPlatformView(plat)
	for _, scenario := range []string{"restored", "missing", "stickyOnly", "concentrated"} {
		bench.Run(scenario, func(bench *testing.B) {
			bench.StopTimer()
			var latencies []time.Duration
			for range bench.N {
				router := newTestRouter(pool, nil)
				leases := make([]model.Lease, accounts)
				now := time.Now()
				for index := range leases {
					account := fmt.Sprintf("test-%05d", index)
					initial := index % exits
					if scenario == "concentrated" {
						initial = index % 2489
					}
					if scenario == "stickyOnly" {
						router.RestoreStickyIP(model.StickyIP{AccountHash: sha256.Sum256([]byte(account)), EgressIP: addresses[index%exits], UpdatedAtNs: now.UnixNano()})
					}
					leases[index] = model.Lease{PlatformID: plat.ID, Account: account, NodeHash: hashes[initial], EgressIP: addresses[initial].String(), CreatedAtNs: now.UnixNano(), LastAccessedNs: now.UnixNano(), ExpiryNs: now.Add(time.Hour).UnixNano()}
					for edge := index; edge < edges; edge += accounts {
						address := addresses[edge%exits]
						if edge == index {
							address = addresses[initial]
						}
						router.exposures.restore(historyEntry(account, address, now.Add(-30*24*time.Hour).UnixNano()))
					}
				}
				if scenario == "restored" || scenario == "concentrated" {
					router.RestoreLeases(leases)
				}
				elapsed := make([]time.Duration, accounts)
				var group sync.WaitGroup
				bench.StartTimer()
				for worker := range workers {
					group.Go(func() {
						for index := worker; index < accounts; index += workers {
							start := time.Now()
							_, err := router.RouteRequest(plat.Name, leases[index].Account, "")
							elapsed[index] = time.Since(start)
							if err != nil {
								bench.Error(err)
								return
							}
						}
					})
				}
				group.Wait()
				bench.StopTimer()
				latencies = append(latencies, elapsed...)
				if router.LeaseCount(plat.ID) != accounts {
					bench.Fatal("incomplete lease set")
				}
				for _, address := range addresses {
					if router.globalIPStats.Reserved(address) != 0 || router.LeaseIPCount(address) > int64(router.GovernanceConfig().IPActiveLimit) {
						bench.Fatalf("invalid final load on %v", address)
					}
				}
			}
			slices.Sort(latencies)
			bench.ReportMetric(float64(latencies[len(latencies)*99/100])/1e6, "ms/p99")
			bench.ReportMetric(float64(latencies[len(latencies)-1])/1e6, "ms/max")
		})
	}
}
