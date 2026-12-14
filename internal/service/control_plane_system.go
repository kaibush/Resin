package service

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Resinat/Resin/internal/config"
	"github.com/Resinat/Resin/internal/geoip"
	"github.com/Resinat/Resin/internal/netutil"
	"github.com/Resinat/Resin/internal/probe"
	"github.com/Resinat/Resin/internal/proxy"
	"github.com/Resinat/Resin/internal/routing"
	"github.com/Resinat/Resin/internal/state"
	"github.com/Resinat/Resin/internal/topology"
)

// ServiceError wraps an error with a code for API response mapping.
type ServiceError struct {
	Code    string // INVALID_ARGUMENT, NOT_FOUND, CONFLICT, INTERNAL
	Message string
	Err     error
}

func (e *ServiceError) Error() string { return e.Message }
func (e *ServiceError) Unwrap() error { return e.Err }

func invalidArg(msg string) *ServiceError {
	return &ServiceError{Code: "INVALID_ARGUMENT", Message: msg}
}

func notFound(msg string) *ServiceError {
	return &ServiceError{Code: "NOT_FOUND", Message: msg}
}

func conflict(msg string) *ServiceError {
	return &ServiceError{Code: "CONFLICT", Message: msg}
}

func internal(msg string, err error) *ServiceError {
	return &ServiceError{Code: "INTERNAL", Message: msg, Err: err}
}

// --- ControlPlaneService ---

// ControlPlaneService provides all control plane operations.
// Handlers call its methods; business logic lives here, not in handlers.
type ControlPlaneService struct {
	Engine          *state.StateEngine
	Pool            *topology.GlobalNodePool
	SubMgr          *topology.SubscriptionManager
	Scheduler       *topology.SubscriptionScheduler
	Router          *routing.Router
	GeoIP           *geoip.Service
	ProbeMgr        *probe.ProbeManager
	MatcherRuntime  *proxy.AccountMatcherRuntime
	RuntimeCfg      *atomic.Pointer[config.RuntimeConfig]
	EnvCfg          *config.EnvConfig
	EndpointRuntime EndpointRuntime

	configMu      sync.Mutex
	configVersion int
	endpointMu    sync.RWMutex
}

// ------------------------------------------------------------------
// System Config
// ------------------------------------------------------------------

// runtimeConfigAllowedFields is the set of JSON field names that can be patched.
var runtimeConfigAllowedFields = map[string]bool{
	"ip_exposure_alert_percent":                true,
	"account_max_historical_ips":               true,
	"ip_max_historical_accounts":               true,
	"ip_max_active_accounts":                   true,
	"ip_new_binding_cooldown":                  true,
	"ip_governance_strict_fail_closed":         true,
	"account_ip_avoid_ttl":                     true,
	"account_rotation_new_ip_max":              true,
	"protect_virgin_ips_on_rotation":           true,
	"ip_auto_quarantine_mode":                  true,
	"ip_anomaly_window":                        true,
	"ip_quarantine_weight_threshold":           true,
	"ip_auto_quarantine_ttl":                   true,
	"ip_auto_quarantine_max_percent":           true,
	"probe_failure_retry_enabled":              true,
	"probe_concurrency":                        true,
	"probe_timeout":                            true,
	"request_log_enabled":                      true,
	"reverse_proxy_log_detail_enabled":         true,
	"reverse_proxy_log_req_headers_max_bytes":  true,
	"reverse_proxy_log_req_body_max_bytes":     true,
	"reverse_proxy_log_resp_headers_max_bytes": true,
	"reverse_proxy_log_resp_body_max_bytes":    true,
	"max_consecutive_failures":                 true,
	"max_latency_test_interval":                true,
	"max_authority_latency_test_interval":      true,
	"max_egress_test_interval":                 true,
	"latency_test_url":                         true,
	"latency_authorities":                      true,
	"p2c_latency_window":                       true,
	"latency_decay_window":                     true,
	"cache_flush_interval":                     true,
	"cache_flush_dirty_threshold":              true,
}

var platformPatchAllowedFields = map[string]bool{
	"sticky_reuse_ip":                      true,
	"name":                                 true,
	"sticky_ttl":                           true,
	"regex_filters":                        true,
	"region_filters":                       true,
	"reverse_proxy_miss_action":            true,
	"reverse_proxy_empty_account_behavior": true,
	"reverse_proxy_fixed_account_header":   true,
	"allocation_policy":                    true,
	"ip_governance_enabled":                true,
	"ip_governance_max_accounts_per_ip":    true,
	"passive_circuit_breaker_disabled":     true,
	"egress_verification_max_age":          true,
}

var subscriptionPatchAllowedFields = map[string]bool{
	"probe_policy":               true,
	"name":                       true,
	"url":                        true,
	"content":                    true,
	"update_interval":            true,
	"enabled":                    true,
	"ephemeral":                  true,
	"incremental_alive_nodes":    true,
	"ephemeral_node_evict_delay": true,
}

func parseRuntimeConfigPatch(patchJSON json.RawMessage, out *config.RuntimeConfig) *ServiceError {
	var rawPatch map[string]json.RawMessage
	if err := json.Unmarshal(patchJSON, &rawPatch); err != nil {
		return invalidArg("invalid JSON: " + err.Error())
	}
	if len(rawPatch) == 0 {
		return invalidArg("empty patch")
	}
	for key, raw := range rawPatch {
		if !runtimeConfigAllowedFields[key] {
			return invalidArg(fmt.Sprintf("unknown or read-only field: %q", key))
		}
		if bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
			return invalidArg(fmt.Sprintf("null value not allowed for field: %q", key))
		}
	}

	dec := json.NewDecoder(bytes.NewReader(patchJSON))
	dec.DisallowUnknownFields()
	if err := dec.Decode(out); err != nil {
		return invalidArg("validation failed: " + err.Error())
	}
	return nil
}

func copyRuntimeConfig(cfg *config.RuntimeConfig) *config.RuntimeConfig {
	if cfg == nil {
		return config.NewDefaultRuntimeConfig()
	}
	out := *cfg
	out.LatencyAuthorities = append([]string(nil), cfg.LatencyAuthorities...)
	return &out
}

// PatchRuntimeConfig applies a constrained partial patch to the runtime config.
// This is not RFC 7396 JSON Merge Patch: patch must be a non-empty object and
// null values are rejected.
// Pipeline: validate → persist → atomic swap.
func (s *ControlPlaneService) PatchRuntimeConfig(patchJSON json.RawMessage) (*config.RuntimeConfig, error) {
	s.configMu.Lock()
	defer s.configMu.Unlock()

	// 3. Deep-copy current config → apply patch.
	newCfg := copyRuntimeConfig(s.RuntimeCfg.Load())
	if verr := parseRuntimeConfigPatch(patchJSON, newCfg); verr != nil {
		return nil, verr
	}

	// 4. Additional validation.
	if err := validateRuntimeConfig(newCfg); err != nil {
		return nil, err
	}

	// On process start, initialize local configVersion from persisted state
	// so PATCH keeps monotonically increasing versions across restarts.
	if s.configVersion == 0 && s.Engine != nil {
		_, persistedVersion, err := s.Engine.GetSystemConfig()
		if err != nil {
			return nil, internal("load persisted config version", err)
		}
		if persistedVersion > s.configVersion {
			s.configVersion = persistedVersion
		}
	}

	// 5. Persist.
	newVersion := s.configVersion + 1
	if err := s.Engine.SaveSystemConfig(newCfg, newVersion, time.Now().UnixNano()); err != nil {
		return nil, internal("persist config", err)
	}

	// 6. Atomic swap.
	prevCfg := s.RuntimeCfg.Load()
	s.RuntimeCfg.Store(newCfg)
	s.configVersion = newVersion
	if s.ProbeMgr != nil {
		s.ProbeMgr.SetConcurrency(newCfg.ProbeConcurrency)
	}
	if s.Router != nil && governanceConfigChanged(prevCfg, newCfg) {
		s.Router.InvalidateBalancePlans()
	}

	return newCfg, nil
}

func governanceConfigChanged(oldCfg, newCfg *config.RuntimeConfig) bool {
	if oldCfg == nil || newCfg == nil {
		return true
	}
	return oldCfg.AccountMaxHistoricalIPs != newCfg.AccountMaxHistoricalIPs ||
		oldCfg.IPMaxHistoricalAccounts != newCfg.IPMaxHistoricalAccounts ||
		oldCfg.IPMaxActiveAccounts != newCfg.IPMaxActiveAccounts ||
		oldCfg.IPNewBindingCooldown != newCfg.IPNewBindingCooldown ||
		oldCfg.IPGovernanceStrictFailClosed != newCfg.IPGovernanceStrictFailClosed ||
		oldCfg.AccountIPAvoidTTL != newCfg.AccountIPAvoidTTL ||
		oldCfg.AccountRotationNewIPMax != newCfg.AccountRotationNewIPMax ||
		oldCfg.ProtectVirginIPsOnRotation != newCfg.ProtectVirginIPsOnRotation ||
		oldCfg.IPAutoQuarantineMode != newCfg.IPAutoQuarantineMode ||
		oldCfg.IPAnomalyWindow != newCfg.IPAnomalyWindow ||
		oldCfg.IPQuarantineWeightThreshold != newCfg.IPQuarantineWeightThreshold ||
		oldCfg.IPAutoQuarantineTTL != newCfg.IPAutoQuarantineTTL ||
		oldCfg.IPAutoQuarantineMaxPercent != newCfg.IPAutoQuarantineMaxPercent
}

func validateRuntimeConfig(cfg *config.RuntimeConfig) *ServiceError {
	if cfg.IPExposureAlertPercent < 0 || cfg.IPExposureAlertPercent > 100 {
		return invalidArg("ip_exposure_alert_percent: must be between 0 and 100")
	}
	if cfg.AccountMaxHistoricalIPs < 1 || cfg.AccountMaxHistoricalIPs > 10000 {
		return invalidArg("account_max_historical_ips: must be between 1 and 10000")
	}
	if cfg.IPMaxHistoricalAccounts < 1 || cfg.IPMaxHistoricalAccounts > 10000 {
		return invalidArg("ip_max_historical_accounts: must be between 1 and 10000")
	}
	if cfg.IPMaxActiveAccounts < 1 || cfg.IPMaxActiveAccounts > 1000 {
		return invalidArg("ip_max_active_accounts: must be between 1 and 1000")
	}
	if d := time.Duration(cfg.IPNewBindingCooldown); d < time.Minute || d > 720*time.Hour {
		return invalidArg("ip_new_binding_cooldown: must be between 1m and 720h")
	}
	if d := time.Duration(cfg.AccountIPAvoidTTL); d < 5*time.Minute || d > 720*time.Hour {
		return invalidArg("account_ip_avoid_ttl: must be between 5m and 720h")
	}
	if cfg.AccountRotationNewIPMax < 0 || cfg.AccountRotationNewIPMax > 20 {
		return invalidArg("account_rotation_new_ip_max: must be between 0 and 20")
	}
	cfg.IPAutoQuarantineMode = strings.TrimSpace(strings.ToLower(cfg.IPAutoQuarantineMode))
	if cfg.IPAutoQuarantineMode != "off" && cfg.IPAutoQuarantineMode != "audit" && cfg.IPAutoQuarantineMode != "enforce" {
		return invalidArg("ip_auto_quarantine_mode: must be off, audit, or enforce")
	}
	if d := time.Duration(cfg.IPAnomalyWindow); d < time.Hour || d > 168*time.Hour {
		return invalidArg("ip_anomaly_window: must be between 1h and 168h")
	}
	if cfg.IPQuarantineWeightThreshold < 2 || cfg.IPQuarantineWeightThreshold > 20 {
		return invalidArg("ip_quarantine_weight_threshold: must be between 2 and 20")
	}
	if d := time.Duration(cfg.IPAutoQuarantineTTL); d < time.Hour || d > 336*time.Hour {
		return invalidArg("ip_auto_quarantine_ttl: must be between 1h and 336h")
	}
	if cfg.IPAutoQuarantineMaxPercent < 1 || cfg.IPAutoQuarantineMaxPercent > 10 {
		return invalidArg("ip_auto_quarantine_max_percent: must be between 1 and 10")
	}
	latencyURL := strings.TrimSpace(cfg.LatencyTestURL)
	u, verr := parseHTTPAbsoluteURL("latency_test_url", latencyURL)
	if verr != nil {
		return verr
	}
	latencyDomain := strings.ToLower(netutil.ExtractDomain(u.Host))
	if cfg.MaxConsecutiveFailures < 0 {
		return invalidArg("max_consecutive_failures: must be non-negative")
	}
	if cfg.ProbeConcurrency < 1 || cfg.ProbeConcurrency > config.MaxProbeConcurrency {
		return invalidArg(fmt.Sprintf("probe_concurrency: must be between 1 and %d", config.MaxProbeConcurrency))
	}
	probeTimeout := time.Duration(cfg.ProbeTimeout)
	if probeTimeout <= 0 || probeTimeout > config.MaxProbeTimeout {
		return invalidArg("probe_timeout: must be > 0 and <= 2m")
	}
	if cfg.CacheFlushDirtyThreshold < 0 {
		return invalidArg("cache_flush_dirty_threshold: must be non-negative")
	}
	// Request log bytes fields must be non-negative.
	if cfg.ReverseProxyLogReqHeadersMaxBytes < 0 {
		return invalidArg("reverse_proxy_log_req_headers_max_bytes: must be non-negative")
	}
	if cfg.ReverseProxyLogReqBodyMaxBytes < 0 {
		return invalidArg("reverse_proxy_log_req_body_max_bytes: must be non-negative")
	}
	if cfg.ReverseProxyLogRespHeadersMaxBytes < 0 {
		return invalidArg("reverse_proxy_log_resp_headers_max_bytes: must be non-negative")
	}
	if cfg.ReverseProxyLogRespBodyMaxBytes < 0 {
		return invalidArg("reverse_proxy_log_resp_body_max_bytes: must be non-negative")
	}
	minProbeInterval := 30 * time.Second
	// Probe intervals must be at least 30s (DESIGN.md).
	if time.Duration(cfg.MaxLatencyTestInterval) < minProbeInterval {
		return invalidArg("max_latency_test_interval: must be >= 30s")
	}
	if time.Duration(cfg.MaxAuthorityLatencyTestInterval) < minProbeInterval {
		return invalidArg("max_authority_latency_test_interval: must be >= 30s")
	}
	if time.Duration(cfg.MaxEgressTestInterval) < minProbeInterval {
		return invalidArg("max_egress_test_interval: must be >= 30s")
	}
	if cfg.P2CLatencyWindow < 0 {
		return invalidArg("p2c_latency_window: must be non-negative")
	}
	if cfg.LatencyDecayWindow < 0 {
		return invalidArg("latency_decay_window: must be non-negative")
	}
	minCacheFlushInterval := 5 * time.Second
	if time.Duration(cfg.CacheFlushInterval) < minCacheFlushInterval {
		return invalidArg("cache_flush_interval: must be >= 5s")
	}

	// LatencyTestURL domain must be in LatencyAuthorities.
	// If absent, append it instead of returning an error.
	if latencyDomain != "" {
		found := false
		for _, authority := range cfg.LatencyAuthorities {
			if strings.EqualFold(strings.TrimSpace(authority), latencyDomain) {
				found = true
				break
			}
		}
		if !found {
			cfg.LatencyAuthorities = append(cfg.LatencyAuthorities, latencyDomain)
		}
	}
	return nil
}
