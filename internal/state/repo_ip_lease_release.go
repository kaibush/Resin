package state

import (
	"fmt"
	"net/netip"

	"github.com/Resinat/Resin/internal/model"
)

// Commit the whole batch before publishing new counts or removing in-memory leases.
func (r *StateRepo) SaveIPLeaseReleases(changes []model.IPLeaseRelease, cutoff int64, pending []model.LeaseReassignment) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	tx, err := r.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, change := range changes {
		address := change.EgressIP.String()
		if _, err := tx.Exec(`INSERT INTO ip_lease_releases (egress_ip, released_at_ns) VALUES (?, ?) ON CONFLICT(egress_ip)
			DO UPDATE SET released_at_ns = max(released_at_ns, excluded.released_at_ns)`, address, cutoff); err != nil {
			return err
		}
		switch {
		case change.ResetHistory:
			err = deleteIPHistory(tx, address)
		case change.HistoryOffset != nil:
			_, err = tx.Exec(`INSERT INTO ip_history_adjustments (egress_ip, count_offset) VALUES (?, ?)
				ON CONFLICT(egress_ip) DO UPDATE SET count_offset = excluded.count_offset`, address, *change.HistoryOffset)
		}
		if err != nil {
			return err
		}
	}
	for _, entry := range pending {
		if _, err := tx.Exec("INSERT INTO pending_lease_reassignments (platform_id, account_hash, egress_ip) VALUES (?, ?, ?) ON CONFLICT DO NOTHING",
			entry.PlatformID, entry.AccountHash[:], entry.EgressIP.String()); err != nil {
			return err
		}
		if entry.PlatformID == "" {
			if _, err := tx.Exec("DELETE FROM sticky_ips WHERE account_hash = ? AND egress_ip = ?", entry.AccountHash[:], entry.EgressIP.AsSlice()); err != nil {
				return err
			}
		}
	}
	return tx.Commit()
}

func (r *StateRepo) CompleteLeaseReassignments(entries []model.LeaseReassignment) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	tx, err := r.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, entry := range entries {
		if _, err := tx.Exec("DELETE FROM pending_lease_reassignments WHERE platform_id = ? AND account_hash = ? AND egress_ip = ?",
			entry.PlatformID, entry.AccountHash[:], entry.EgressIP.String()); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// WalkIPLeaseReleases runs during bootstrap, before loading the weak lease cache.
func (r *StateRepo) WalkIPLeaseReleases(cutoff func(netip.Addr, int64), pending func(model.LeaseReassignment)) error {
	rows, err := r.db.Query("SELECT egress_ip, released_at_ns FROM ip_lease_releases")
	if err != nil {
		return err
	}
	for rows.Next() {
		var ns int64
		var addr string
		if err := rows.Scan(&addr, &ns); err != nil {
			rows.Close()
			return err
		}
		ip, err := netip.ParseAddr(addr)
		if err != nil {
			rows.Close()
			return err
		}
		cutoff(ip.Unmap(), ns)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	rows, err = r.db.Query("SELECT platform_id, account_hash, egress_ip FROM pending_lease_reassignments")
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var entry model.LeaseReassignment
		var digest []byte
		var addr string
		if err := rows.Scan(&entry.PlatformID, &digest, &addr); err != nil {
			return err
		}
		ip, err := netip.ParseAddr(addr)
		if err != nil || len(digest) != len(entry.AccountHash) {
			return fmt.Errorf("invalid persisted lease reassignment")
		}
		copy(entry.AccountHash[:], digest)
		entry.EgressIP = ip.Unmap()
		pending(entry)
	}
	return rows.Err()
}
