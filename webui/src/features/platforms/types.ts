export type PlatformMissAction = "TREAT_AS_EMPTY" | "REJECT";
export type PlatformEmptyAccountBehavior = "RANDOM" | "FIXED_HEADER" | "ACCOUNT_HEADER_RULE";
export type PlatformAllocationPolicy = "BALANCED" | "PREFER_LOW_LATENCY" | "PREFER_IDLE_IP";

export type Platform = {
  id: string;
  name: string;
  sticky_ttl: string;
  sticky_reuse_ip: boolean;
  regex_filters: string[];
  region_filters: string[];
  routable_node_count: number;
  reverse_proxy_miss_action: PlatformMissAction;
  reverse_proxy_empty_account_behavior: PlatformEmptyAccountBehavior;
  reverse_proxy_fixed_account_header: string;
  allocation_policy: PlatformAllocationPolicy;
  passive_circuit_breaker_disabled: boolean;
  ip_governance_enabled: boolean;
  ip_governance_max_accounts_per_ip: number;
  egress_verification_max_age: string;
  updated_at: string;
};

export type PageResponse<T> = {
  items: T[];
  total: number;
  limit: number;
  offset: number;
};

export type PlatformCreateInput = {
  name: string;
  sticky_ttl?: string;
  sticky_reuse_ip?: boolean;
  regex_filters?: string[];
  region_filters?: string[];
  reverse_proxy_miss_action?: PlatformMissAction;
  reverse_proxy_empty_account_behavior?: PlatformEmptyAccountBehavior;
  reverse_proxy_fixed_account_header?: string;
  allocation_policy?: PlatformAllocationPolicy;
  passive_circuit_breaker_disabled?: boolean;
  ip_governance_enabled?: boolean;
  ip_governance_max_accounts_per_ip?: number;
  egress_verification_max_age?: string;
};

export type PlatformUpdateInput = {
  name?: string;
  sticky_ttl?: string;
  sticky_reuse_ip?: boolean;
  regex_filters?: string[];
  region_filters?: string[];
  reverse_proxy_miss_action?: PlatformMissAction;
  reverse_proxy_empty_account_behavior?: PlatformEmptyAccountBehavior;
  reverse_proxy_fixed_account_header?: string;
  allocation_policy?: PlatformAllocationPolicy;
  passive_circuit_breaker_disabled?: boolean;
  ip_governance_enabled?: boolean;
  ip_governance_max_accounts_per_ip?: number;
  egress_verification_max_age?: string;
};

export type PlatformLease = {
  historical_ip_count?: number;
  egress_verified_at?: string;
  platform_id: string;
  account: string;
  node_hash: string;
  node_tag: string;
  egress_ip: string;
  expiry: string;
  last_accessed: string;
};

export type PlatformLeaseSortBy = "account" | "expiry" | "last_accessed";
export type SortOrder = "asc" | "desc";

export type PlatformIPHistory = {
  exposure_accounts: number;
  egress_ip: string;
  historical_accounts: number;
  recorded_accounts: number;
  active_accounts: number;
  node_count: number;
  threshold_status: "disabled" | "unlimited" | "below" | "reached" | "blocked";
  exposure_alert?: boolean;
  remaining_historical_accounts?: number;
  remaining_exposure_capacity?: number;
  quarantined?: boolean;
  quarantine_mode?: string;
  quarantine_until?: string;
  recent_anomaly_weight?: number;
  audit_quarantine_suggested?: boolean;
};

export type IPHistoryEdit = Pick<PlatformIPHistory, "egress_ip" | "historical_accounts">;

export type IPHistoryPage = PageResponse<PlatformIPHistory> & {
  summary: {
    exposure_alert_percent?: number;
    exposure_alert_ips?: number;
    exposure_protection: boolean;
    account_historical_ip_limit: number;
    ip_historical_account_limit: number;
    ip_active_account_limit: number;
    blocked_ips: number;
    quarantined_ips?: number;
    suggested_quarantine_ips?: number;
    auto_quarantine_suspended?: boolean;
    degraded_allocations_24h?: number;
    strict_fail_closed?: boolean;
    available_ips: number;
    used_ips: number;
    unused_ips: number;
    active_ips: number;
    reached_ips: number;
    enabled: boolean;
    soft_limit: number;
  };
};

export type ListIPHistoryInput = {
  limit: number;
  offset: number;
  egress_ip: string;
  status: "" | "unused" | "reached" | "exposure_alert" | "blocked" | "quarantined" | "suggested_quarantine";
  sort_by: "historical_accounts" | "active_accounts" | "egress_ip";
  sort_order: SortOrder;
};

export type RotateAccountLeaseResult = {
  platform_id: string;
  account: string;
  released_leases: number;
  previous_ip: string;
  excluded_ips: string[];
  avoid_until: string;
  historical_candidates_remaining: number;
  can_allocate_new_ip: boolean;
  strict_fail_closed: boolean;
  would_degrade_next_route: boolean;
  ip_quarantine_triggered: boolean;
  quarantined_ips: string[];
  auto_quarantine_suspended: boolean;
};

export type AccountExclusionItem = {
  egress_ip: string;
  reason: string;
  created_at: string;
  expires_at: string;
};

export type AccountIPGovernance = {
  account: string;
  historical_ip_count: number;
  account_ip_limit: number;
  emergency_new_ip_used_24h: number;
  emergency_new_ip_max_24h: number;
  next_proactive_new_ip_at?: string;
  active_exclusions: AccountExclusionItem[];
};

export type ListPlatformLeasesInput = {
  limit?: number;
  offset?: number;
  account?: string;
  fuzzy?: boolean;
  sort_by?: PlatformLeaseSortBy;
  sort_order?: SortOrder;
};
