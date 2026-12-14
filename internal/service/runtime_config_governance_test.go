package service

import (
	"encoding/json"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Resinat/Resin/internal/config"
	"github.com/Resinat/Resin/internal/routing"
	"github.com/Resinat/Resin/internal/state"
)

func TestRuntimeConfigHotUpdatesGovernanceLimitsAndInvalidatesPlan(t *testing.T) {
	dir := t.TempDir()
	engine, closer, err := state.PersistenceBootstrap(dir, dir)
	if err != nil {
		t.Fatal(err)
	}
	defer closer.Close()

	runtimeCfg := &atomic.Pointer[config.RuntimeConfig]{}
	runtimeCfg.Store(config.NewDefaultRuntimeConfig())

	router := routing.NewRouter(routing.RouterConfig{
		GovernanceConfig: func() routing.GovernanceRuntimeConfig {
			cfg := runtimeCfg.Load()
			return routing.GovernanceRuntimeConfig{
				AccountIPLimit:             cfg.AccountMaxHistoricalIPs,
				IPAccountLimit:             cfg.IPMaxHistoricalAccounts,
				IPActiveLimit:              cfg.IPMaxActiveAccounts,
				NewIPCooldown:              time.Duration(cfg.IPNewBindingCooldown),
				StrictFailClosed:           cfg.IPGovernanceStrictFailClosed,
				AccountIPAvoidTTL:          time.Duration(cfg.AccountIPAvoidTTL),
				AccountRotationNewIPMax:    cfg.AccountRotationNewIPMax,
				ProtectVirginIPsOnRotation: cfg.ProtectVirginIPsOnRotation,
				AutoQuarantineMode:         cfg.IPAutoQuarantineMode,
				AnomalyWindow:              time.Duration(cfg.IPAnomalyWindow),
				QuarantineWeightThreshold:  cfg.IPQuarantineWeightThreshold,
				AutoQuarantineTTL:          time.Duration(cfg.IPAutoQuarantineTTL),
				AutoQuarantineMaxPercent:   cfg.IPAutoQuarantineMaxPercent,
			}
		},
	})

	cp := &ControlPlaneService{
		Engine:     engine,
		RuntimeCfg: runtimeCfg,
		Router:     router,
	}

	patch := json.RawMessage(`{
		"account_max_historical_ips": 120,
		"ip_max_historical_accounts": 80,
		"ip_max_active_accounts": 6,
		"ip_new_binding_cooldown": "12h",
		"ip_governance_strict_fail_closed": true,
		"account_ip_avoid_ttl": "24h",
		"account_rotation_new_ip_max": 3,
		"protect_virgin_ips_on_rotation": false,
		"ip_auto_quarantine_mode": "enforce",
		"ip_anomaly_window": "12h",
		"ip_quarantine_weight_threshold": 4,
		"ip_auto_quarantine_ttl": "24h",
		"ip_auto_quarantine_max_percent": 5
	}`)
	updated, err := cp.PatchRuntimeConfig(patch)
	if err != nil {
		t.Fatalf("PatchRuntimeConfig failed: %v", err)
	}
	if updated.AccountMaxHistoricalIPs != 120 || updated.IPMaxHistoricalAccounts != 80 || !updated.IPGovernanceStrictFailClosed || updated.IPAutoQuarantineMode != "enforce" {
		t.Fatalf("unexpected updated config: %+v", updated)
	}
	gcfg := router.GovernanceConfig()
	if gcfg.AccountIPLimit != 120 || gcfg.IPAccountLimit != 80 || gcfg.IPActiveLimit != 6 || !gcfg.StrictFailClosed || gcfg.AutoQuarantineMode != "enforce" {
		t.Fatalf("router did not observe hot-updated governance config: %+v", gcfg)
	}
}
