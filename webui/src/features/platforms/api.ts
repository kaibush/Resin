import { apiRequest } from "../../lib/api-client";
import type {
  IPHistoryEdit,
  IPHistoryPage,
  ListIPHistoryInput,
  ListPlatformLeasesInput,
  PageResponse,
  Platform,
  PlatformCreateInput,
  PlatformLease,
  PlatformUpdateInput,
} from "./types";

const basePath = "/api/v1/platforms";

export function listPlatformIPHistory(id: string, input: ListIPHistoryInput): Promise<IPHistoryPage> {
  const query = new URLSearchParams(Object.entries(input).map(([key, value]) => [key, String(value)]));
  return apiRequest<IPHistoryPage>(`${basePath}/${id}/ip-history?${query.toString()}`);
}

export function resetPlatformIPHistory(id: string, ip: string): Promise<void> {
  const query = new URLSearchParams({ egress_ip: ip });
  return apiRequest<void>(`${basePath}/${id}/ip-history?${query.toString()}`, { method: "DELETE" });
}

export function releasePlatformIPLeases(id: string, ips: string[], resetHistory: boolean) {
  return apiRequest<{ released_leases: number; affected_accounts: number; history_reset: boolean }>(
    `${basePath}/${id}/actions/release-ip-leases`,
    { method: "POST", body: { egress_ips: ips, reset_history: resetHistory } },
  );
}

export function updatePlatformIPHistory(id: string, items: IPHistoryEdit[]) {
  return apiRequest<{ updated_ips: number; released_leases: number; affected_accounts: number }>(
    `${basePath}/${id}/ip-history`, { method: "PATCH", body: { items } },
  );
}

type ApiPlatform = Omit<Platform, "regex_filters" | "region_filters"> & {
  regex_filters?: string[] | null;
  region_filters?: string[] | null;
  routable_node_count?: number | null;
  reverse_proxy_miss_action?: Platform["reverse_proxy_miss_action"] | null;
  reverse_proxy_empty_account_behavior?: Platform["reverse_proxy_empty_account_behavior"] | null;
  reverse_proxy_fixed_account_header?: string | null;
  passive_circuit_breaker_disabled?: boolean | null;
};

type ApiPlatformLease = Partial<PlatformLease>;

function parseMissAction(raw: ApiPlatform["reverse_proxy_miss_action"]): Platform["reverse_proxy_miss_action"] {
  if (raw === "TREAT_AS_EMPTY" || raw === "REJECT") {
    return raw;
  }
  throw new Error(`invalid reverse_proxy_miss_action: ${String(raw)}`);
}

function normalizePlatform(raw: ApiPlatform): Platform {
  return {
    ...raw,
    ip_governance_enabled: raw.ip_governance_enabled === true,
    ip_governance_max_accounts_per_ip:
      typeof raw.ip_governance_max_accounts_per_ip === "number" ? raw.ip_governance_max_accounts_per_ip : 3,
    egress_verification_max_age: raw.egress_verification_max_age || "0s",
    reverse_proxy_miss_action: parseMissAction(raw.reverse_proxy_miss_action),
    regex_filters: Array.isArray(raw.regex_filters) ? raw.regex_filters : [],
    region_filters: Array.isArray(raw.region_filters) ? raw.region_filters : [],
    routable_node_count: typeof raw.routable_node_count === "number" ? raw.routable_node_count : 0,
    reverse_proxy_empty_account_behavior:
      raw.reverse_proxy_empty_account_behavior === "RANDOM" ||
      raw.reverse_proxy_empty_account_behavior === "FIXED_HEADER" ||
      raw.reverse_proxy_empty_account_behavior === "ACCOUNT_HEADER_RULE"
        ? raw.reverse_proxy_empty_account_behavior
        : "RANDOM",
    reverse_proxy_fixed_account_header:
      typeof raw.reverse_proxy_fixed_account_header === "string" ? raw.reverse_proxy_fixed_account_header : "",
    passive_circuit_breaker_disabled:
      typeof raw.passive_circuit_breaker_disabled === "boolean" ? raw.passive_circuit_breaker_disabled : false,
  };
}

function normalizePlatformPage(raw: PageResponse<ApiPlatform>): PageResponse<Platform> {
  return {
    ...raw,
    items: raw.items.map(normalizePlatform),
  };
}

function normalizeLease(raw: ApiPlatformLease): PlatformLease {
  return {
    historical_ip_count: raw.historical_ip_count ?? 0,
    platform_id: typeof raw.platform_id === "string" ? raw.platform_id : "",
    account: typeof raw.account === "string" ? raw.account : "",
    node_hash: typeof raw.node_hash === "string" ? raw.node_hash : "",
    node_tag: typeof raw.node_tag === "string" ? raw.node_tag : "",
    egress_ip: typeof raw.egress_ip === "string" ? raw.egress_ip : "",
    egress_verified_at: typeof raw.egress_verified_at === "string" ? raw.egress_verified_at : "",
    expiry: typeof raw.expiry === "string" ? raw.expiry : "",
    last_accessed: typeof raw.last_accessed === "string" ? raw.last_accessed : "",
  };
}

function normalizeLeasePage(raw: PageResponse<ApiPlatformLease>): PageResponse<PlatformLease> {
  return {
    ...raw,
    items: raw.items.map(normalizeLease),
  };
}

export type ListPlatformsPageInput = {
  limit?: number;
  offset?: number;
  keyword?: string;
};

export async function listPlatforms(input: ListPlatformsPageInput = {}): Promise<PageResponse<Platform>> {
  const query = new URLSearchParams({
    limit: String(input.limit ?? 50),
    offset: String(input.offset ?? 0),
    sort_by: "name",
    sort_order: "asc",
  });
  const keyword = input.keyword?.trim();
  if (keyword) {
    query.set("keyword", keyword);
  }

  const data = await apiRequest<PageResponse<ApiPlatform>>(`${basePath}?${query.toString()}`);
  return normalizePlatformPage(data);
}

export async function getPlatform(id: string): Promise<Platform> {
  const data = await apiRequest<ApiPlatform>(`${basePath}/${id}`);
  return normalizePlatform(data);
}

export async function createPlatform(input: PlatformCreateInput): Promise<Platform> {
  const data = await apiRequest<ApiPlatform>(basePath, {
    method: "POST",
    body: input,
  });
  return normalizePlatform(data);
}

export async function updatePlatform(id: string, input: PlatformUpdateInput): Promise<Platform> {
  const data = await apiRequest<ApiPlatform>(`${basePath}/${id}`, {
    method: "PATCH",
    body: input,
  });
  return normalizePlatform(data);
}

export async function deletePlatform(id: string): Promise<void> {
  await apiRequest<void>(`${basePath}/${id}`, {
    method: "DELETE",
  });
}

export async function resetPlatform(id: string): Promise<Platform> {
  const data = await apiRequest<ApiPlatform>(`${basePath}/${id}/actions/reset-to-default`, {
    method: "POST",
  });
  return normalizePlatform(data);
}

export async function rebuildPlatform(id: string): Promise<void> {
  await apiRequest<{ status: "ok" }>(`${basePath}/${id}/actions/rebuild-routable-view`, {
    method: "POST",
  });
}

export async function listPlatformLeases(id: string, input: ListPlatformLeasesInput = {}): Promise<PageResponse<PlatformLease>> {
  const query = new URLSearchParams({
    limit: String(input.limit ?? 50),
    offset: String(input.offset ?? 0),
    sort_by: input.sort_by ?? "expiry",
    sort_order: input.sort_order ?? "asc",
  });

  const account = input.account?.trim();
  if (account) {
    query.set("account", account);
  }
  if (input.fuzzy !== undefined) {
    query.set("fuzzy", String(input.fuzzy));
  }

  const data = await apiRequest<PageResponse<ApiPlatformLease>>(`${basePath}/${id}/leases?${query.toString()}`);
  return normalizeLeasePage(data);
}

export async function deletePlatformLease(id: string, account: string): Promise<void> {
  await apiRequest<void>(`${basePath}/${id}/leases/${encodeURIComponent(account)}`, {
    method: "DELETE",
  });
}

export async function clearAllPlatformLeases(id: string): Promise<void> {
  await apiRequest<void>(`${basePath}/${id}/leases`, {
    method: "DELETE",
  });
}

export async function rotatePlatformLease(
  id: string,
  account: string,
  body: { exclude_current?: boolean; exclude_ips?: string[]; reason?: string; avoid_ttl_seconds?: number },
): Promise<import("./types").RotateAccountLeaseResult> {
  return await apiRequest<import("./types").RotateAccountLeaseResult>(
    `${basePath}/${id}/leases/${encodeURIComponent(account)}/rotate`,
    {
      method: "POST",
      body,
    },
  );
}

export async function quarantineIPs(body: {
  egress_ips: string[];
  reason?: string;
  ttl_seconds?: number;
  release_leases?: boolean;
}): Promise<{ quarantined_ips: string[]; released_leases: number }> {
  return await apiRequest<{ quarantined_ips: string[]; released_leases: number }>("/api/v1/ip-quarantines", {
    method: "POST",
    body,
  });
}

export async function unquarantineIP(ip: string): Promise<void> {
  await apiRequest<void>(`/api/v1/ip-quarantines/${encodeURIComponent(ip)}`, {
    method: "DELETE",
  });
}

export async function getAccountIPGovernance(account: string): Promise<import("./types").AccountIPGovernance> {
  return await apiRequest<import("./types").AccountIPGovernance>(
    `/api/v1/accounts/${encodeURIComponent(account)}/ip-governance`,
  );
}

export async function clearAccountIPExclusions(account: string, egressIP?: string): Promise<void> {
  const query = egressIP ? `?egress_ip=${encodeURIComponent(egressIP)}` : "";
  await apiRequest<void>(`/api/v1/accounts/${encodeURIComponent(account)}/ip-exclusions${query}`, {
    method: "DELETE",
  });
}
