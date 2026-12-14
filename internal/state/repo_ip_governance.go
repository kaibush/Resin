package state

import (
	"crypto/sha256"
	"encoding/hex"
	"net/netip"

	"github.com/Resinat/Resin/internal/model"
)

func (r *StateRepo) WalkAccountIPExclusions(nowNs int64, fn func(model.AccountIPExclusion)) error {
	r.mu.Lock()
	if _, err := r.db.Exec("DELETE FROM account_ip_exclusions WHERE expires_at_ns <= ?", nowNs); err != nil {
		r.mu.Unlock()
		return err
	}
	r.mu.Unlock()

	rows, err := r.db.Query(
		"SELECT account_hash, egress_ip, reason, created_at_ns, expires_at_ns FROM account_ip_exclusions WHERE expires_at_ns > ?",
		nowNs,
	)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var rawHash []byte
		var rawIP string
		var entry model.AccountIPExclusion
		if err := rows.Scan(&rawHash, &rawIP, &entry.Reason, &entry.CreatedAtNs, &entry.ExpiresAtNs); err != nil {
			return err
		}
		if len(rawHash) != sha256.Size {
			continue
		}
		ip, err := netip.ParseAddr(rawIP)
		if err != nil {
			continue
		}
		copy(entry.AccountHash[:], rawHash)
		entry.EgressIP = ip.Unmap()
		if fn != nil {
			fn(entry)
		}
	}
	return rows.Err()
}

func (r *StateRepo) UpsertAccountIPExclusions(entries []model.AccountIPExclusion) error {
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
	stmt, err := tx.Prepare(`
		INSERT INTO account_ip_exclusions (account_hash, egress_ip, reason, created_at_ns, expires_at_ns)
		VALUES (?, ?, ?, ?, ?)
		ON CONFLICT(account_hash, egress_ip) DO UPDATE SET
			reason = excluded.reason,
			created_at_ns = excluded.created_at_ns,
			expires_at_ns = excluded.expires_at_ns
	`)
	if err != nil {
		return err
	}
	defer stmt.Close()
	for _, entry := range entries {
		if !entry.EgressIP.IsValid() {
			continue
		}
		if _, err := stmt.Exec(entry.AccountHash[:], entry.EgressIP.Unmap().String(), entry.Reason, entry.CreatedAtNs, entry.ExpiresAtNs); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func (r *StateRepo) DeleteAccountIPExclusions(accountHash [sha256.Size]byte, egressIP string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if egressIP == "" {
		_, err := r.db.Exec("DELETE FROM account_ip_exclusions WHERE account_hash = ?", accountHash[:])
		return err
	}
	_, err := r.db.Exec("DELETE FROM account_ip_exclusions WHERE account_hash = ? AND egress_ip = ?", accountHash[:], egressIP)
	return err
}

func (r *StateRepo) DeleteExpiredAccountIPExclusions(nowNs int64) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	_, err := r.db.Exec("DELETE FROM account_ip_exclusions WHERE expires_at_ns <= ?", nowNs)
	return err
}

func (r *StateRepo) WalkIPQuarantines(nowNs int64, fn func(model.IPQuarantine)) error {
	r.mu.Lock()
	if _, err := r.db.Exec("DELETE FROM ip_quarantines WHERE expires_at_ns > 0 AND expires_at_ns <= ?", nowNs); err != nil {
		r.mu.Unlock()
		return err
	}
	r.mu.Unlock()

	rows, err := r.db.Query(
		"SELECT egress_ip, mode, reason, created_at_ns, expires_at_ns FROM ip_quarantines WHERE expires_at_ns = 0 OR expires_at_ns > ?",
		nowNs,
	)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var rawIP string
		var entry model.IPQuarantine
		if err := rows.Scan(&rawIP, &entry.Mode, &entry.Reason, &entry.CreatedAtNs, &entry.ExpiresAtNs); err != nil {
			return err
		}
		ip, err := netip.ParseAddr(rawIP)
		if err != nil {
			continue
		}
		entry.EgressIP = ip.Unmap()
		if fn != nil {
			fn(entry)
		}
	}
	return rows.Err()
}

func (r *StateRepo) UpsertIPQuarantines(entries []model.IPQuarantine) error {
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
	stmt, err := tx.Prepare(`
		INSERT INTO ip_quarantines (egress_ip, mode, reason, created_at_ns, expires_at_ns)
		VALUES (?, ?, ?, ?, ?)
		ON CONFLICT(egress_ip) DO UPDATE SET
			mode = excluded.mode,
			reason = excluded.reason,
			created_at_ns = excluded.created_at_ns,
			expires_at_ns = excluded.expires_at_ns
	`)
	if err != nil {
		return err
	}
	defer stmt.Close()
	for _, entry := range entries {
		if !entry.EgressIP.IsValid() {
			continue
		}
		if _, err := stmt.Exec(entry.EgressIP.Unmap().String(), entry.Mode, entry.Reason, entry.CreatedAtNs, entry.ExpiresAtNs); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func (r *StateRepo) DeleteIPQuarantine(egressIP string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	_, err := r.db.Exec("DELETE FROM ip_quarantines WHERE egress_ip = ?", egressIP)
	return err
}

func (r *StateRepo) DeleteExpiredIPQuarantines(nowNs int64) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	_, err := r.db.Exec("DELETE FROM ip_quarantines WHERE expires_at_ns > 0 AND expires_at_ns <= ?", nowNs)
	return err
}

func (r *StateRepo) WalkAccountEmergencyNewIPs(sinceNs int64, fn func(model.AccountEmergencyNewIP)) error {
	r.mu.Lock()
	if _, err := r.db.Exec("DELETE FROM account_emergency_new_ips WHERE created_at_ns < ?", sinceNs); err != nil {
		r.mu.Unlock()
		return err
	}
	r.mu.Unlock()

	rows, err := r.db.Query(
		"SELECT account_hash, egress_ip, created_at_ns FROM account_emergency_new_ips WHERE created_at_ns >= ?",
		sinceNs,
	)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var rawHash []byte
		var rawIP string
		var entry model.AccountEmergencyNewIP
		if err := rows.Scan(&rawHash, &rawIP, &entry.CreatedAtNs); err != nil {
			return err
		}
		if len(rawHash) != sha256.Size {
			continue
		}
		ip, err := netip.ParseAddr(rawIP)
		if err != nil {
			continue
		}
		copy(entry.AccountHash[:], rawHash)
		entry.EgressIP = ip.Unmap()
		if fn != nil {
			fn(entry)
		}
	}
	return rows.Err()
}

func (r *StateRepo) SaveAccountEmergencyNewIP(entry model.AccountEmergencyNewIP) error {
	if !entry.EgressIP.IsValid() {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	tx, err := r.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.Exec("INSERT INTO ip_exposures (egress_ip, account_hash, first_seen_ns) VALUES (?, ?, ?) ON CONFLICT DO NOTHING",
		entry.EgressIP.Unmap().String(), hex.EncodeToString(entry.AccountHash[:]), entry.CreatedAtNs); err != nil {
		return err
	}
	_, err = tx.Exec(
		"INSERT INTO account_emergency_new_ips (account_hash, egress_ip, created_at_ns) VALUES (?, ?, ?) ON CONFLICT DO NOTHING",
		entry.AccountHash[:],
		entry.EgressIP.Unmap().String(),
		entry.CreatedAtNs,
	)
	if err != nil {
		return err
	}
	return tx.Commit()
}

func (r *StateRepo) DeleteOldAccountEmergencyNewIPs(beforeNs int64) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	_, err := r.db.Exec("DELETE FROM account_emergency_new_ips WHERE created_at_ns < ?", beforeNs)
	return err
}
