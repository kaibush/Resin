import { apiRequest } from "../../lib/api-client";
import type { EnvConfig, RuntimeConfig, RuntimeConfigPatch } from "./types";

const path = "/api/v1/system/config";

const DEFAULT_CONFIG: RuntimeConfig = {
  ip_exposure_alert_percent: 0,
  account_max_historical_ips: 150,
  ip_max_historical_accounts: 100,
  ip_max_active_accounts: 10,
  ip_new_binding_cooldown: "24h0m0s",
  ip_governance_strict_fail_closed: false,
  account_ip_avoid_ttl: "48h0m0s",
  account_rotation_new_ip_max: 2,
  protect_virgin_ips_on_rotation: true,
  ip_auto_quarantine_mode: "audit",
  ip_anomaly_window: "24h0m0s",
  ip_quarantine_weight_threshold: 3,
  ip_auto_quarantine_ttl: "48h0m0s",
  ip_auto_quarantine_max_percent: 2,
  request_log_enabled: true,
  reverse_proxy_log_detail_enabled: false,
  reverse_proxy_log_req_headers_max_bytes: 0,
  reverse_proxy_log_req_body_max_bytes: 0,
  reverse_proxy_log_resp_headers_max_bytes: 0,
  reverse_proxy_log_resp_body_max_bytes: 0,
  max_consecutive_failures: 0,
  max_latency_test_interval: "",
  max_authority_latency_test_interval: "",
  probe_failure_retry_enabled: true,
  probe_concurrency: 8,
  probe_timeout: "15s",
  max_egress_test_interval: "",
  latency_test_url: "",
  latency_authorities: [],
  p2c_latency_window: "",
  latency_decay_window: "",
  cache_flush_interval: "",
  cache_flush_dirty_threshold: 0,
};

function asNumber(raw: unknown, fallback: number): number {
  const value = Number(raw);
  if (!Number.isFinite(value)) {
    return fallback;
  }
  return value;
}

function asString(raw: unknown, fallback: string): string {
  if (typeof raw !== "string") {
    return fallback;
  }
  return raw;
}

function normalizeRuntimeConfig(raw: Partial<RuntimeConfig> | null | undefined): RuntimeConfig {
  if (!raw) {
    return DEFAULT_CONFIG;
  }

  return {
    ip_exposure_alert_percent: asNumber(raw.ip_exposure_alert_percent, DEFAULT_CONFIG.ip_exposure_alert_percent),
    account_max_historical_ips: asNumber(raw.account_max_historical_ips, DEFAULT_CONFIG.account_max_historical_ips),
    ip_max_historical_accounts: asNumber(raw.ip_max_historical_accounts, DEFAULT_CONFIG.ip_max_historical_accounts),
    ip_max_active_accounts: asNumber(raw.ip_max_active_accounts, DEFAULT_CONFIG.ip_max_active_accounts),
    ip_new_binding_cooldown: asString(raw.ip_new_binding_cooldown, DEFAULT_CONFIG.ip_new_binding_cooldown),
    ip_governance_strict_fail_closed: Boolean(raw.ip_governance_strict_fail_closed),
    account_ip_avoid_ttl: asString(raw.account_ip_avoid_ttl, DEFAULT_CONFIG.account_ip_avoid_ttl),
    account_rotation_new_ip_max: asNumber(raw.account_rotation_new_ip_max, DEFAULT_CONFIG.account_rotation_new_ip_max),
    protect_virgin_ips_on_rotation: raw.protect_virgin_ips_on_rotation ?? DEFAULT_CONFIG.protect_virgin_ips_on_rotation,
    ip_auto_quarantine_mode: asString(raw.ip_auto_quarantine_mode, DEFAULT_CONFIG.ip_auto_quarantine_mode),
    ip_anomaly_window: asString(raw.ip_anomaly_window, DEFAULT_CONFIG.ip_anomaly_window),
    ip_quarantine_weight_threshold: asNumber(
      raw.ip_quarantine_weight_threshold,
      DEFAULT_CONFIG.ip_quarantine_weight_threshold,
    ),
    ip_auto_quarantine_ttl: asString(raw.ip_auto_quarantine_ttl, DEFAULT_CONFIG.ip_auto_quarantine_ttl),
    ip_auto_quarantine_max_percent: asNumber(
      raw.ip_auto_quarantine_max_percent,
      DEFAULT_CONFIG.ip_auto_quarantine_max_percent,
    ),
    request_log_enabled: Boolean(raw.request_log_enabled),
    reverse_proxy_log_detail_enabled: Boolean(raw.reverse_proxy_log_detail_enabled),
    reverse_proxy_log_req_headers_max_bytes: asNumber(
      raw.reverse_proxy_log_req_headers_max_bytes,
      DEFAULT_CONFIG.reverse_proxy_log_req_headers_max_bytes,
    ),
    reverse_proxy_log_req_body_max_bytes: asNumber(
      raw.reverse_proxy_log_req_body_max_bytes,
      DEFAULT_CONFIG.reverse_proxy_log_req_body_max_bytes,
    ),
    reverse_proxy_log_resp_headers_max_bytes: asNumber(
      raw.reverse_proxy_log_resp_headers_max_bytes,
      DEFAULT_CONFIG.reverse_proxy_log_resp_headers_max_bytes,
    ),
    reverse_proxy_log_resp_body_max_bytes: asNumber(
      raw.reverse_proxy_log_resp_body_max_bytes,
      DEFAULT_CONFIG.reverse_proxy_log_resp_body_max_bytes,
    ),
    max_consecutive_failures: asNumber(raw.max_consecutive_failures, DEFAULT_CONFIG.max_consecutive_failures),
    max_latency_test_interval: asString(raw.max_latency_test_interval, DEFAULT_CONFIG.max_latency_test_interval),
    max_authority_latency_test_interval: asString(
      raw.max_authority_latency_test_interval,
      DEFAULT_CONFIG.max_authority_latency_test_interval,
    ),
    probe_failure_retry_enabled: raw.probe_failure_retry_enabled ?? true,
    probe_concurrency: asNumber(raw.probe_concurrency, DEFAULT_CONFIG.probe_concurrency),
    probe_timeout: asString(raw.probe_timeout, DEFAULT_CONFIG.probe_timeout),
    max_egress_test_interval: asString(raw.max_egress_test_interval, DEFAULT_CONFIG.max_egress_test_interval),
    latency_test_url: asString(raw.latency_test_url, DEFAULT_CONFIG.latency_test_url),
    latency_authorities: Array.isArray(raw.latency_authorities)
      ? raw.latency_authorities.filter((item): item is string => typeof item === "string")
      : DEFAULT_CONFIG.latency_authorities,
    p2c_latency_window: asString(raw.p2c_latency_window, DEFAULT_CONFIG.p2c_latency_window),
    latency_decay_window: asString(raw.latency_decay_window, DEFAULT_CONFIG.latency_decay_window),
    cache_flush_interval: asString(raw.cache_flush_interval, DEFAULT_CONFIG.cache_flush_interval),
    cache_flush_dirty_threshold: asNumber(
      raw.cache_flush_dirty_threshold,
      DEFAULT_CONFIG.cache_flush_dirty_threshold,
    ),
  };
}

export async function getSystemConfig(): Promise<RuntimeConfig> {
  const data = await apiRequest<RuntimeConfig>(path);
  return normalizeRuntimeConfig(data);
}

export async function getDefaultSystemConfig(): Promise<RuntimeConfig> {
  const data = await apiRequest<RuntimeConfig>(path + "/default");
  return normalizeRuntimeConfig(data);
}

export async function patchSystemConfig(patch: RuntimeConfigPatch): Promise<RuntimeConfig> {
  const data = await apiRequest<RuntimeConfig>(path, {
    method: "PATCH",
    body: patch,
  });
  return normalizeRuntimeConfig(data);
}

export async function getEnvConfig(): Promise<EnvConfig> {
  return await apiRequest<EnvConfig>(path + "/env");
}
