package state

import (
	"net/netip"
	"testing"

	"github.com/Resinat/Resin/internal/model"
)

func TestIPHistoryPersistsDeduplicatesAndResetSurvivesRestart(t *testing.T) {
	stateDir, cacheDir := t.TempDir(), t.TempDir()
	engine, closer, err := PersistenceBootstrap(stateDir, cacheDir)
	if err != nil {
		t.Fatal(err)
	}
	entries := []model.IPHistory{{EgressIP: "192.0.2.1", AccountHash: "marker-a", FirstSeenNs: 1}, {EgressIP: "192.0.2.2", AccountHash: "marker-a", FirstSeenNs: 2}}
	if err := engine.SaveIPHistory(entries); err != nil {
		t.Fatal(err)
	}
	if err := engine.SaveIPHistory(entries); err != nil {
		t.Fatal(err)
	}
	if err := engine.MarkIPHistoryInitialized(); err != nil {
		t.Fatal(err)
	}
	closer.Close()
	engine, closer, err = PersistenceBootstrap(stateDir, cacheDir)
	if err != nil {
		t.Fatal(err)
	}
	got, err := engine.LoadIPHistory()
	if err != nil || len(got) != 2 {
		t.Fatalf("history=%+v err=%v", got, err)
	}
	if err := engine.DeleteIPHistory("192.0.2.1"); err != nil {
		t.Fatal(err)
	}
	closer.Close()
	engine, closer, err = PersistenceBootstrap(stateDir, cacheDir)
	if err != nil {
		t.Fatal(err)
	}
	defer closer.Close()
	got, err = engine.LoadIPHistory()
	if err != nil || len(got) != 1 || got[0].EgressIP != "192.0.2.2" {
		t.Fatalf("reset history=%+v err=%v", got, err)
	}
	initialized, err := engine.IPHistoryInitialized()
	if err != nil || !initialized {
		t.Fatalf("bootstrap marker lost: %v", err)
	}
}

func TestIPHistoryBatchRollsBackOffsetsAndReleaseCutoffs(t *testing.T) {
	repo := newTestStateRepo(t)
	first := netip.MustParseAddr("192.0.2.1")
	second := netip.MustParseAddr("192.0.2.2")
	if _, err := repo.db.Exec(`CREATE TRIGGER fail_second BEFORE INSERT ON ip_history_adjustments
		WHEN NEW.egress_ip = '192.0.2.2' BEGIN SELECT RAISE(ABORT, 'test failure'); END`); err != nil {
		t.Fatal(err)
	}
	offset := int64(12)
	changes := []model.IPLeaseRelease{{EgressIP: first, HistoryOffset: &offset}, {EgressIP: second, HistoryOffset: &offset}}
	if err := repo.SaveIPLeaseReleases(changes, 100, nil); err == nil {
		t.Fatal("expected second update to fail")
	}
	if err := repo.WalkIPHistoryAdjustments(func(netip.Addr, int64) { t.Error("partial count adjustment") }); err != nil {
		t.Fatal(err)
	}
	if err := repo.WalkIPLeaseReleases(func(netip.Addr, int64) { t.Error("partial lease cutoff") }, nil); err != nil {
		t.Fatal(err)
	}
}
