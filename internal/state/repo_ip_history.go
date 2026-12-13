package state

import (
	"database/sql"
	"net/netip"
	"time"

	"github.com/Resinat/Resin/internal/model"
)

func (r *StateRepo) IPHistoryInitialized() (bool, error) {
	var n int
	err := r.db.QueryRow("SELECT COUNT(*) FROM ip_history_bootstrap WHERE id = 1").Scan(&n)
	return n > 0, err
}

func (r *StateRepo) MarkIPHistoryInitialized() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	_, err := r.db.Exec("INSERT INTO ip_history_bootstrap (id, seeded_at_ns) VALUES (1, ?) ON CONFLICT DO NOTHING", time.Now().UnixNano())
	return err
}

// LoadIPHistory is used only at startup; routing reads in-memory counters.
func (r *StateRepo) LoadIPHistory() ([]model.IPHistory, error) {
	rows, err := r.db.Query("SELECT egress_ip, account_hash, first_seen_ns FROM ip_history")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var entries []model.IPHistory
	for rows.Next() {
		var entry model.IPHistory
		if err := rows.Scan(&entry.EgressIP, &entry.AccountHash, &entry.FirstSeenNs); err != nil {
			return nil, err
		}
		entries = append(entries, entry)
	}
	return entries, rows.Err()
}

// SaveIPHistory durably records new markers before a governed route is used.
// Duplicate requests never write; startup seeding uses one batch transaction.
func (r *StateRepo) SaveIPHistory(entries []model.IPHistory) error {
	if len(entries) == 0 {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	tx, err := r.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	stmt, err := tx.Prepare("INSERT INTO ip_history (egress_ip, account_hash, first_seen_ns) VALUES (?, ?, ?) ON CONFLICT DO NOTHING")
	if err != nil {
		return err
	}
	defer stmt.Close()
	for _, entry := range entries {
		if _, err := stmt.Exec(entry.EgressIP, entry.AccountHash, entry.FirstSeenNs); err != nil {
			return err
		}
		if _, err := tx.Exec("INSERT INTO ip_exposures (egress_ip, account_hash, first_seen_ns) VALUES (?, ?, ?) ON CONFLICT DO NOTHING", entry.EgressIP, entry.AccountHash, entry.FirstSeenNs); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// Exposure history is immutable; resetting policy history never deletes it.
func (r *StateRepo) LoadIPExposures() ([]model.IPHistory, error) {
	rows, err := r.db.Query("SELECT egress_ip, account_hash, first_seen_ns FROM ip_exposures")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var entries []model.IPHistory
	for rows.Next() {
		var entry model.IPHistory
		if err := rows.Scan(&entry.EgressIP, &entry.AccountHash, &entry.FirstSeenNs); err != nil {
			return nil, err
		}
		entries = append(entries, entry)
	}
	return entries, rows.Err()
}

func (r *StateRepo) SaveIPExposure(entry model.IPHistory) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	_, err := r.db.Exec("INSERT INTO ip_exposures (egress_ip, account_hash, first_seen_ns) VALUES (?, ?, ?) ON CONFLICT DO NOTHING", entry.EgressIP, entry.AccountHash, entry.FirstSeenNs)
	return err
}

func (r *StateRepo) DeleteIPHistory(ip string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	tx, err := r.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := deleteIPHistory(tx, ip); err != nil {
		return err
	}
	return tx.Commit()
}

func deleteIPHistory(tx *sql.Tx, ip string) error {
	if _, err := tx.Exec("DELETE FROM ip_history WHERE egress_ip = ?", ip); err != nil {
		return err
	}
	_, err := tx.Exec("DELETE FROM ip_history_adjustments WHERE egress_ip = ?", ip)
	return err
}

// WalkIPHistoryAdjustments runs after the distinct markers have been restored at startup.
func (r *StateRepo) WalkIPHistoryAdjustments(restore func(netip.Addr, int64)) error {
	rows, err := r.db.Query("SELECT egress_ip, count_offset FROM ip_history_adjustments")
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var address string
		var offset int64
		if err := rows.Scan(&address, &offset); err != nil {
			return err
		}
		ip, err := netip.ParseAddr(address)
		if err != nil {
			return err
		}
		restore(ip.Unmap(), offset)
	}
	return rows.Err()
}
