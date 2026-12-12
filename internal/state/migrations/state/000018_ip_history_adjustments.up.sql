CREATE TABLE IF NOT EXISTS ip_history_adjustments (
    egress_ip TEXT PRIMARY KEY,
    count_offset INTEGER NOT NULL
) WITHOUT ROWID;
