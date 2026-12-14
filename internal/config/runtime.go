package config

import (
	"bytes"
	"encoding/json"
	"strings"
	"time"
)

const (
	// DefaultProbeConcurrency is the initial probe worker count, sized for
	// about 0.75 core. The live value is the persisted runtime setting.
	DefaultProbeConcurrency = 8
	// MaxProbeConcurrency is the inclusive upper bound for probe workers.
	MaxProbeConcurrency = 10000
	// DefaultProbeTimeout is the initial per-probe timeout.
	DefaultProbeTimeout = 15 * time.Second
	// MaxProbeTimeout is the inclusive upper bound for the runtime probe timeout.
	MaxProbeTimeout = 2 * time.Minute
)

// RuntimeConfig holds all hot-updatable global settings.
// These are persisted in the database and served via GET /system/config.
type RuntimeConfig struct {
	IPExposureAlertPercent int `json:"ip_exposure_alert_percent"`

	// IP exposure governance & rotation
	AccountMaxHistoricalIPs      int      `json:"account_max_historical_ips"`
	IPMaxHistoricalAccounts      int      `json:"ip_max_historical_accounts"`
	IPMaxActiveAccounts          int      `json:"ip_max_active_accounts"`
	IPNewBindingCooldown         Duration `json:"ip_new_binding_cooldown"`
	IPGovernanceStrictFailClosed bool     `json:"ip_governance_strict_fail_closed"`
	AccountIPAvoidTTL            Duration `json:"account_ip_avoid_ttl"`
	AccountRotationNewIPMax      int      `json:"account_rotation_new_ip_max"`
	ProtectVirginIPsOnRotation   bool     `json:"protect_virgin_ips_on_rotation"`
	IPAutoQuarantineMode         string   `json:"ip_auto_quarantine_mode"`
	IPAnomalyWindow              Duration `json:"ip_anomaly_window"`
	IPQuarantineWeightThreshold  int      `json:"ip_quarantine_weight_threshold"`
	IPAutoQuarantineTTL          Duration `json:"ip_auto_quarantine_ttl"`
	IPAutoQuarantineMaxPercent   int      `json:"ip_auto_quarantine_max_percent"`

	// Request log
	RequestLogEnabled                  bool `json:"request_log_enabled"`
	ReverseProxyLogDetailEnabled       bool `json:"reverse_proxy_log_detail_enabled"`
	ReverseProxyLogReqHeadersMaxBytes  int  `json:"reverse_proxy_log_req_headers_max_bytes"`
	ReverseProxyLogReqBodyMaxBytes     int  `json:"reverse_proxy_log_req_body_max_bytes"`
	ReverseProxyLogRespHeadersMaxBytes int  `json:"reverse_proxy_log_resp_headers_max_bytes"`
	ReverseProxyLogRespBodyMaxBytes    int  `json:"reverse_proxy_log_resp_body_max_bytes"`

	// Health check
	MaxConsecutiveFailures          int      `json:"max_consecutive_failures"`
	MaxLatencyTestInterval          Duration `json:"max_latency_test_interval"`
	MaxAuthorityLatencyTestInterval Duration `json:"max_authority_latency_test_interval"`
	MaxEgressTestInterval           Duration `json:"max_egress_test_interval"`

	// Probe
	ProbeFailureRetryEnabled bool     `json:"probe_failure_retry_enabled"`
	ProbeConcurrency         int      `json:"probe_concurrency"`
	ProbeTimeout             Duration `json:"probe_timeout"`
	LatencyTestURL           string   `json:"latency_test_url"`
	LatencyAuthorities       []string `json:"latency_authorities"`

	// P2C
	P2CLatencyWindow   Duration `json:"p2c_latency_window"`
	LatencyDecayWindow Duration `json:"latency_decay_window"`

	// Persistence
	CacheFlushInterval       Duration `json:"cache_flush_interval"`
	CacheFlushDirtyThreshold int      `json:"cache_flush_dirty_threshold"`
}

// NewDefaultRuntimeConfig returns a RuntimeConfig populated with the default
// values specified in DESIGN.md §运行时全局设置项.
func NewDefaultRuntimeConfig() *RuntimeConfig {
	return &RuntimeConfig{
		AccountMaxHistoricalIPs:      150,
		IPMaxHistoricalAccounts:      100,
		IPMaxActiveAccounts:          10,
		IPNewBindingCooldown:         Duration(24 * time.Hour),
		IPGovernanceStrictFailClosed: false,
		AccountIPAvoidTTL:            Duration(48 * time.Hour),
		AccountRotationNewIPMax:      2,
		ProtectVirginIPsOnRotation:   true,
		IPAutoQuarantineMode:         "audit",
		IPAnomalyWindow:              Duration(24 * time.Hour),
		IPQuarantineWeightThreshold:  3,
		IPAutoQuarantineTTL:          Duration(48 * time.Hour),
		IPAutoQuarantineMaxPercent:   2,

		RequestLogEnabled:                  true,
		ReverseProxyLogDetailEnabled:       false,
		ReverseProxyLogReqHeadersMaxBytes:  4096,
		ReverseProxyLogReqBodyMaxBytes:     1024,
		ReverseProxyLogRespHeadersMaxBytes: 1024,
		ReverseProxyLogRespBodyMaxBytes:    1024,

		MaxConsecutiveFailures:          3,
		MaxLatencyTestInterval:          Duration(1 * time.Hour),
		MaxAuthorityLatencyTestInterval: Duration(3 * time.Hour),
		MaxEgressTestInterval:           Duration(24 * time.Hour),

		ProbeFailureRetryEnabled: true,
		ProbeConcurrency:         DefaultProbeConcurrency,
		ProbeTimeout:             Duration(DefaultProbeTimeout),
		LatencyTestURL:           "https://www.gstatic.com/generate_204",
		LatencyAuthorities:       []string{"gstatic.com", "google.com", "cloudflare.com", "github.com"},

		P2CLatencyWindow:   Duration(10 * time.Minute),
		LatencyDecayWindow: Duration(10 * time.Minute),

		CacheFlushInterval:       Duration(5 * time.Minute),
		CacheFlushDirtyThreshold: 1000,
	}
}

// ApplyMissingProbeSettings fills probe concurrency and timeout from the
// environment only when the persisted JSON does not already contain those keys.
// Values above the runtime limits are clamped. A true result means clamping
// happened. Explicit saved values are left unchanged.
func ApplyMissingProbeSettings(cfg *RuntimeConfig, rawJSON []byte, concurrency int, timeout time.Duration) bool {
	if cfg == nil {
		return false
	}
	present := map[string]json.RawMessage{}
	if len(bytes.TrimSpace(rawJSON)) > 0 {
		if err := json.Unmarshal(rawJSON, &present); err != nil {
			return false
		}
	}
	clamped := false
	if _, ok := present["probe_concurrency"]; !ok && concurrency > 0 {
		if concurrency > MaxProbeConcurrency {
			concurrency = MaxProbeConcurrency
			clamped = true
		}
		cfg.ProbeConcurrency = concurrency
	}
	if _, ok := present["probe_timeout"]; !ok && timeout > 0 {
		if timeout > MaxProbeTimeout {
			timeout = MaxProbeTimeout
			clamped = true
		}
		cfg.ProbeTimeout = Duration(timeout)
	}
	return clamped
}

// ApplyMissingGovernanceSettings fills IP exposure governance and rotation
// settings from EnvConfig only when the persisted JSON does not already
// contain those keys. Explicit saved values are left unchanged.
func ApplyMissingGovernanceSettings(cfg *RuntimeConfig, rawJSON []byte, envCfg *EnvConfig) {
	if cfg == nil || envCfg == nil {
		return
	}
	present := map[string]json.RawMessage{}
	if len(bytes.TrimSpace(rawJSON)) > 0 {
		if err := json.Unmarshal(rawJSON, &present); err != nil {
			return
		}
	}
	if _, ok := present["account_max_historical_ips"]; !ok && envCfg.AccountIPLimit > 0 {
		cfg.AccountMaxHistoricalIPs = envCfg.AccountIPLimit
	}
	if _, ok := present["ip_max_historical_accounts"]; !ok && envCfg.IPAccountLimit > 0 {
		cfg.IPMaxHistoricalAccounts = envCfg.IPAccountLimit
	}
	if _, ok := present["ip_max_active_accounts"]; !ok && envCfg.IPActiveLimit > 0 {
		cfg.IPMaxActiveAccounts = envCfg.IPActiveLimit
	}
	if _, ok := present["ip_new_binding_cooldown"]; !ok && envCfg.NewIPCooldown > 0 {
		cfg.IPNewBindingCooldown = Duration(envCfg.NewIPCooldown)
	}
	if _, ok := present["ip_governance_strict_fail_closed"]; !ok {
		cfg.IPGovernanceStrictFailClosed = envCfg.IPGovernanceStrictFailClosed
	}
	if _, ok := present["account_ip_avoid_ttl"]; !ok && envCfg.AccountIPAvoidTTL > 0 {
		cfg.AccountIPAvoidTTL = Duration(envCfg.AccountIPAvoidTTL)
	}
	if _, ok := present["account_rotation_new_ip_max"]; !ok && envCfg.AccountRotationNewIPMax >= 0 {
		cfg.AccountRotationNewIPMax = envCfg.AccountRotationNewIPMax
	}
	if _, ok := present["protect_virgin_ips_on_rotation"]; !ok {
		cfg.ProtectVirginIPsOnRotation = envCfg.ProtectVirginIPsOnRotation
	}
	if _, ok := present["ip_auto_quarantine_mode"]; !ok {
		mode := strings.TrimSpace(strings.ToLower(envCfg.IPAutoQuarantineMode))
		if mode == "off" || mode == "audit" || mode == "enforce" {
			cfg.IPAutoQuarantineMode = mode
		}
	}
	if _, ok := present["ip_anomaly_window"]; !ok && envCfg.IPAnomalyWindow > 0 {
		cfg.IPAnomalyWindow = Duration(envCfg.IPAnomalyWindow)
	}
	if _, ok := present["ip_quarantine_weight_threshold"]; !ok && envCfg.IPQuarantineWeightThreshold > 0 {
		cfg.IPQuarantineWeightThreshold = envCfg.IPQuarantineWeightThreshold
	}
	if _, ok := present["ip_auto_quarantine_ttl"]; !ok && envCfg.IPAutoQuarantineTTL > 0 {
		cfg.IPAutoQuarantineTTL = Duration(envCfg.IPAutoQuarantineTTL)
	}
	if _, ok := present["ip_auto_quarantine_max_percent"]; !ok && envCfg.IPAutoQuarantineMaxPercent > 0 {
		cfg.IPAutoQuarantineMaxPercent = envCfg.IPAutoQuarantineMaxPercent
	}
}
