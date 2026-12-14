-- 1. 账号级 IP 排除表（跨平台生效，带 TTL，绝不修改 ip_exposures）
CREATE TABLE IF NOT EXISTS account_ip_exclusions (
    account_hash  BLOB    NOT NULL CHECK(length(account_hash) = 32),
    egress_ip     TEXT    NOT NULL,
    reason        TEXT    NOT NULL,
    created_at_ns INTEGER NOT NULL,
    expires_at_ns INTEGER NOT NULL,
    PRIMARY KEY (account_hash, egress_ip)
) WITHOUT ROWID;

CREATE INDEX IF NOT EXISTS idx_account_ip_exclusions_expires
    ON account_ip_exclusions (expires_at_ns);

-- 2. 全局 IP 隔离表（落地约束 #2：禁止所有账号包括历史已用账号复用）
CREATE TABLE IF NOT EXISTS ip_quarantines (
    egress_ip     TEXT    PRIMARY KEY,
    mode          TEXT    NOT NULL CHECK(mode IN ('auto', 'manual')),
    reason        TEXT    NOT NULL,
    created_at_ns INTEGER NOT NULL,
    expires_at_ns INTEGER NOT NULL DEFAULT 0
) WITHOUT ROWID;

-- 3. 账号应急新增 IP 记录（24h 滑动窗口防重启丢失）
CREATE TABLE IF NOT EXISTS account_emergency_new_ips (
    account_hash  BLOB    NOT NULL CHECK(length(account_hash) = 32),
    egress_ip     TEXT    NOT NULL,
    created_at_ns INTEGER NOT NULL,
    PRIMARY KEY (account_hash, egress_ip, created_at_ns)
) WITHOUT ROWID;

CREATE INDEX IF NOT EXISTS idx_account_emergency_new_ips_ts
    ON account_emergency_new_ips (created_at_ns);
