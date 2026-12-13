package state

import (
	"github.com/Resinat/Resin/internal/model"
	"testing"
)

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
