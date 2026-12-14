package state

import (
	"crypto/sha256"
	"encoding/hex"
	"net/netip"
	"testing"

	"github.com/Resinat/Resin/internal/model"
)

func TestEmergencyExposureTransactionAndRestart(test *testing.T) {
	stateDir, cacheDir := test.TempDir(), test.TempDir()
	engine, closer, err := PersistenceBootstrap(stateDir, cacheDir)
	if err != nil {
		test.Fatal(err)
	}
	entry := model.AccountEmergencyNewIP{AccountHash: sha256.Sum256([]byte("alice")), EgressIP: netip.MustParseAddr("192.0.2.10"), CreatedAtNs: 123}
	if _, err := engine.StateRepo.db.Exec(`CREATE TRIGGER reject_emergency BEFORE INSERT ON account_emergency_new_ips BEGIN SELECT RAISE(ABORT, 'injected failure'); END`); err != nil {
		test.Fatal(err)
	}
	if err := engine.SaveAccountEmergencyNewIP(entry); err == nil {
		test.Fatal("injected failure ignored")
	}
	if rows, err := engine.LoadIPExposures(); err != nil || len(rows) != 0 {
		test.Fatalf("partial commit: %+v %v", rows, err)
	}
	if _, err := engine.StateRepo.db.Exec("DROP TRIGGER reject_emergency"); err != nil {
		test.Fatal(err)
	}
	for range 2 {
		if err := engine.SaveAccountEmergencyNewIP(entry); err != nil {
			test.Fatal(err)
		}
	}
	if err := closer.Close(); err != nil {
		test.Fatal(err)
	}
	engine, closer, err = PersistenceBootstrap(stateDir, cacheDir)
	if err != nil {
		test.Fatal(err)
	}
	defer closer.Close()
	var records []model.AccountEmergencyNewIP
	if err := engine.WalkAccountEmergencyNewIPs(0, func(record model.AccountEmergencyNewIP) { records = append(records, record) }); err != nil || len(records) != 1 || records[0] != entry {
		test.Fatalf("emergency records after restart: %+v %v", records, err)
	}
	want := model.IPHistory{EgressIP: entry.EgressIP.String(), AccountHash: hex.EncodeToString(entry.AccountHash[:]), FirstSeenNs: entry.CreatedAtNs}
	if rows, err := engine.LoadIPExposures(); err != nil || len(rows) != 1 || rows[0] != want {
		test.Fatalf("exposure after restart: %+v %v", rows, err)
	}
}

func TestExposureLedgerSurvivesPolicyResetAndRestart(t *testing.T) {
	stateDir, cacheDir := t.TempDir(), t.TempDir()
	engine, closer, err := PersistenceBootstrap(stateDir, cacheDir)
	if err != nil {
		t.Fatal(err)
	}
	entry := model.IPHistory{EgressIP: "192.0.2.1", AccountHash: "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef", FirstSeenNs: 1}
	if err := engine.SaveIPHistory([]model.IPHistory{entry}); err != nil {
		t.Fatal(err)
	}
	if err := engine.DeleteIPHistory(entry.EgressIP); err != nil {
		t.Fatal(err)
	}
	if history, err := engine.LoadIPHistory(); err != nil || len(history) != 0 {
		t.Fatalf("policy reset failed: %v", err)
	}
	if err := engine.SaveIPExposure(entry); err != nil {
		t.Fatal(err)
	}
	if err := closer.Close(); err != nil {
		t.Fatal(err)
	}
	engine, closer, err = PersistenceBootstrap(stateDir, cacheDir)
	if err != nil {
		t.Fatal(err)
	}
	defer closer.Close()
	exposures, err := engine.LoadIPExposures()
	if err != nil || len(exposures) != 1 || exposures[0] != entry {
		t.Fatalf("immutable history lost after reset/restart: %+v %v", exposures, err)
	}
}
