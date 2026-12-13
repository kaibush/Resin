CREATE TABLE IF NOT EXISTS ip_exposures (
    egress_ip TEXT NOT NULL,
    account_hash TEXT NOT NULL,
    first_seen_ns INTEGER NOT NULL,
    PRIMARY KEY (egress_ip, account_hash)
) WITHOUT ROWID;
INSERT OR IGNORE INTO ip_exposures SELECT egress_ip, account_hash, first_seen_ns FROM ip_history;
