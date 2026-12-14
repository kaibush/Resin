package config

import (
	"encoding/json"
	"testing"
	"time"
)

func TestNewDefaultRuntimeConfig(t *testing.T) {
	cfg := NewDefaultRuntimeConfig()

	if cfg.RequestLogEnabled != true {
		t.Errorf("RequestLogEnabled: got %v, want true", cfg.RequestLogEnabled)
	}
	if cfg.MaxConsecutiveFailures != 3 {
		t.Errorf("MaxConsecutiveFailures: got %d, want 3", cfg.MaxConsecutiveFailures)
	}
	if cfg.CacheFlushDirtyThreshold != 1000 {
		t.Errorf("CacheFlushDirtyThreshold: got %d, want 1000", cfg.CacheFlushDirtyThreshold)
	}
	if cfg.ProbeConcurrency != DefaultProbeConcurrency {
		t.Errorf("ProbeConcurrency: got %d, want %d", cfg.ProbeConcurrency, DefaultProbeConcurrency)
	}
	if time.Duration(cfg.ProbeTimeout) != DefaultProbeTimeout {
		t.Errorf("ProbeTimeout: got %s, want %s", time.Duration(cfg.ProbeTimeout), DefaultProbeTimeout)
	}
	if len(cfg.LatencyAuthorities) != 4 {
		t.Errorf("LatencyAuthorities: got %d items, want 4", len(cfg.LatencyAuthorities))
	}
}

func TestRuntimeConfig_JSONRoundTrip(t *testing.T) {
	original := NewDefaultRuntimeConfig()

	data, err := json.Marshal(original)
	if err != nil {
		t.Fatalf("marshal error: %v", err)
	}

	var decoded RuntimeConfig
	if err := json.Unmarshal(data, &decoded); err != nil {
		t.Fatalf("unmarshal error: %v", err)
	}

	// Spot-check key fields after round-trip
	if decoded.MaxConsecutiveFailures != original.MaxConsecutiveFailures {
		t.Errorf("MaxConsecutiveFailures: got %d, want %d", decoded.MaxConsecutiveFailures, original.MaxConsecutiveFailures)
	}
}

func TestDuration_JSON(t *testing.T) {
	d := Duration(5 * time.Minute)

	data, err := json.Marshal(d)
	if err != nil {
		t.Fatalf("marshal error: %v", err)
	}
	if string(data) != `"5m0s"` {
		t.Errorf("marshal: got %s, want %q", data, "5m0s")
	}

	var decoded Duration
	if err := json.Unmarshal(data, &decoded); err != nil {
		t.Fatalf("unmarshal error: %v", err)
	}
	if time.Duration(decoded) != 5*time.Minute {
		t.Errorf("unmarshal: got %v, want 5m", time.Duration(decoded))
	}
}

func TestDuration_JSONInvalid(t *testing.T) {
	var d Duration
	err := json.Unmarshal([]byte(`"not-a-duration"`), &d)
	if err == nil {
		t.Fatal("expected error for invalid duration string")
	}

	err = json.Unmarshal([]byte(`123`), &d)
	if err == nil {
		t.Fatal("expected error for non-string duration")
	}
}

func TestRuntimeConfig_JSONFieldNames(t *testing.T) {
	cfg := NewDefaultRuntimeConfig()
	data, err := json.Marshal(cfg)
	if err != nil {
		t.Fatalf("marshal error: %v", err)
	}

	var m map[string]any
	if err := json.Unmarshal(data, &m); err != nil {
		t.Fatalf("unmarshal to map error: %v", err)
	}

	// Check that JSON keys match the DESIGN.md GET /system/config response
	expectedKeys := []string{
		"ip_exposure_alert_percent",
		"account_max_historical_ips",
		"ip_max_historical_accounts",
		"ip_max_active_accounts",
		"ip_new_binding_cooldown",
		"ip_governance_strict_fail_closed",
		"account_ip_avoid_ttl",
		"account_rotation_new_ip_max",
		"protect_virgin_ips_on_rotation",
		"ip_auto_quarantine_mode",
		"ip_anomaly_window",
		"ip_quarantine_weight_threshold",
		"ip_auto_quarantine_ttl",
		"ip_auto_quarantine_max_percent",
		"request_log_enabled",
		"reverse_proxy_log_detail_enabled",
		"reverse_proxy_log_req_headers_max_bytes",
		"reverse_proxy_log_req_body_max_bytes",
		"reverse_proxy_log_resp_headers_max_bytes",
		"reverse_proxy_log_resp_body_max_bytes",
		"max_consecutive_failures",
		"max_latency_test_interval",
		"max_authority_latency_test_interval",
		"max_egress_test_interval",
		"latency_test_url",
		"latency_authorities",
		"p2c_latency_window",
		"latency_decay_window",
		"cache_flush_interval",
		"cache_flush_dirty_threshold",
		"probe_concurrency",
		"probe_timeout",
	}

	for _, key := range expectedKeys {
		if _, ok := m[key]; !ok {
			t.Errorf("missing JSON key: %q", key)
		}
	}
}

func TestApplyMissingProbeSettings(t *testing.T) {
	cfg := NewDefaultRuntimeConfig()
	if ApplyMissingProbeSettings(cfg, nil, 32, 20*time.Second) {
		t.Fatal("in-range env values should not clamp")
	}
	if cfg.ProbeConcurrency != 32 || time.Duration(cfg.ProbeTimeout) != 20*time.Second {
		t.Fatalf("missing config: concurrency=%d timeout=%s", cfg.ProbeConcurrency, time.Duration(cfg.ProbeTimeout))
	}

	persisted := NewDefaultRuntimeConfig()
	raw := []byte(`{"probe_concurrency":4,"probe_timeout":"9s","max_consecutive_failures":7}`)
	if err := json.Unmarshal(raw, persisted); err != nil {
		t.Fatal(err)
	}
	if ApplyMissingProbeSettings(persisted, raw, 32, 3*time.Minute) {
		t.Fatal("saved keys must not be replaced or clamped")
	}
	if persisted.ProbeConcurrency != 4 || time.Duration(persisted.ProbeTimeout) != 9*time.Second {
		t.Fatalf("saved values changed: concurrency=%d timeout=%s", persisted.ProbeConcurrency, time.Duration(persisted.ProbeTimeout))
	}

	partial := NewDefaultRuntimeConfig()
	if !ApplyMissingProbeSettings(partial, []byte(`{"max_consecutive_failures":7}`), 10001, 3*time.Minute) {
		t.Fatal("expected out-of-range env init to clamp")
	}
	if partial.ProbeConcurrency != MaxProbeConcurrency || time.Duration(partial.ProbeTimeout) != MaxProbeTimeout {
		t.Fatalf("clamped: concurrency=%d timeout=%s", partial.ProbeConcurrency, time.Duration(partial.ProbeTimeout))
	}
}
