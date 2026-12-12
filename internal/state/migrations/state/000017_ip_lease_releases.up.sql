CREATE TABLE IF NOT EXISTS ip_lease_releases (
    egress_ip TEXT PRIMARY KEY,
    released_at_ns INTEGER NOT NULL
) WITHOUT ROWID;

CREATE TABLE IF NOT EXISTS pending_lease_reassignments (
    platform_id TEXT NOT NULL,
    account_hash BLOB NOT NULL CHECK(length(account_hash) = 32),
    egress_ip TEXT NOT NULL,
    PRIMARY KEY (platform_id, account_hash, egress_ip)
) WITHOUT ROWID;
