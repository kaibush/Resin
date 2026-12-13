package service

import (
	"fmt"
	"net/netip"
	"strings"

	"github.com/Resinat/Resin/internal/platform"
	"github.com/Resinat/Resin/internal/routing"
)

type IPHistoryEntry struct {
	routing.IPHistoryLoad
	ThresholdStatus string `json:"threshold_status"`
}

type IPHistorySummary struct {
	ExposureProtection       bool `json:"exposure_protection"`
	AccountHistoricalIPLimit int  `json:"account_historical_ip_limit"`
	IPHistoricalAccountLimit int  `json:"ip_historical_account_limit"`
	IPActiveAccountLimit     int  `json:"ip_active_account_limit"`
	BlockedIPs               int  `json:"blocked_ips"`
	AvailableIPs             int  `json:"available_ips"`
	UsedIPs                  int  `json:"used_ips"`
	UnusedIPs                int  `json:"unused_ips"`
	ActiveIPs                int  `json:"active_ips"`
	ReachedIPs               int  `json:"reached_ips"`
	Enabled                  bool `json:"enabled"`
	SoftLimit                int  `json:"soft_limit"`
}

func (s *ControlPlaneService) GetIPHistory(platformID string) ([]IPHistoryEntry, IPHistorySummary, error) {
	p, ok := s.Pool.GetPlatform(platformID)
	if !ok {
		return nil, IPHistorySummary{}, notFound("platform not found")
	}
	loads, err := s.Router.SnapshotIPHistory(platformID)
	if err != nil {
		return nil, IPHistorySummary{}, err
	}
	summary := IPHistorySummary{AvailableIPs: len(loads), Enabled: p.IPGovernanceEnabled, SoftLimit: p.IPGovernanceMaxAccountsPerIP}
	summary.ExposureProtection = p.AllocationPolicy == platform.AllocationPolicyPreferIdleIP
	summary.AccountHistoricalIPLimit, summary.IPHistoricalAccountLimit, summary.IPActiveAccountLimit = s.Router.ExposureLimits()
	entries := make([]IPHistoryEntry, 0, len(loads))
	for _, load := range loads {
		status := "below"
		if load.HistoricalAccounts == 0 {
			summary.UnusedIPs++
		} else {
			summary.UsedIPs++
		}
		if load.ActiveAccounts > 0 {
			summary.ActiveIPs++
		}
		switch {
		case !p.IPGovernanceEnabled:
			status = "disabled"
		case p.IPGovernanceMaxAccountsPerIP == 0:
			status = "unlimited"
		case load.HistoricalAccounts >= int64(p.IPGovernanceMaxAccountsPerIP):
			status = "reached"
			summary.ReachedIPs++
		}
		entries = append(entries, IPHistoryEntry{load, status})
		if summary.ExposureProtection && load.ExposureAccounts > summary.IPHistoricalAccountLimit {
			entries[len(entries)-1].ThresholdStatus = "blocked"
			summary.BlockedIPs++
		}
	}
	return entries, summary, nil
}

func (s *ControlPlaneService) ResetIPHistory(platformID, address string) error {
	if _, ok := s.Pool.GetPlatform(platformID); !ok {
		return notFound("platform not found")
	}
	ip, err := parseEgressIP(address)
	if err != nil {
		return err
	}
	return s.Router.ResetIPHistory(ip)
}

func (s *ControlPlaneService) ReleaseIPLeases(platformID, address string, resetHistory bool) (routing.IPLeaseReleaseResult, error) {
	return s.ReleaseIPLeaseBatch(platformID, []string{address}, resetHistory)
}

func (s *ControlPlaneService) ReleaseIPLeaseBatch(platformID string, addresses []string, resetHistory bool) (routing.IPLeaseReleaseResult, error) {
	if _, ok := s.Pool.GetPlatform(platformID); !ok {
		return routing.IPLeaseReleaseResult{}, notFound("platform not found")
	}
	if len(addresses) == 0 {
		return routing.IPLeaseReleaseResult{}, invalidArg("egress_ips: select at least one IP")
	}
	ips := make([]netip.Addr, 0, len(addresses))
	seen := make(map[netip.Addr]bool, len(addresses))
	for _, address := range addresses {
		ip, err := parseEgressIP(address)
		if err != nil {
			return routing.IPLeaseReleaseResult{}, err
		}
		if seen[ip] {
			return routing.IPLeaseReleaseResult{}, invalidArg("duplicate egress_ip: " + ip.String())
		}
		seen[ip] = true
		ips = append(ips, ip)
	}
	return s.Router.ReleaseIPLeaseBatch(ips, resetHistory)
}

type IPHistoryEdit struct {
	EgressIP           string `json:"egress_ip"`
	HistoricalAccounts *int64 `json:"historical_accounts"`
}

func (s *ControlPlaneService) UpdateIPHistory(platformID string, edits []IPHistoryEdit) (routing.IPHistoryUpdateResult, error) {
	if _, ok := s.Pool.GetPlatform(platformID); !ok {
		return routing.IPHistoryUpdateResult{}, notFound("platform not found")
	}
	if len(edits) == 0 {
		return routing.IPHistoryUpdateResult{}, invalidArg("items: select at least one IP")
	}
	targets := make(map[netip.Addr]int64, len(edits))
	for _, edit := range edits {
		ip, err := parseEgressIP(edit.EgressIP)
		if err != nil {
			return routing.IPHistoryUpdateResult{}, err
		}
		if _, duplicate := targets[ip]; duplicate {
			return routing.IPHistoryUpdateResult{}, invalidArg("duplicate egress_ip: " + ip.String())
		}
		if edit.HistoricalAccounts == nil || *edit.HistoricalAccounts < 0 || *edit.HistoricalAccounts > routing.MaxEditableHistoryCount {
			return routing.IPHistoryUpdateResult{}, invalidArg(fmt.Sprintf("historical_accounts: expected an integer from 0 to %d for %s", routing.MaxEditableHistoryCount, ip))
		}
		targets[ip] = *edit.HistoricalAccounts
	}
	return s.Router.UpdateIPHistory(targets)
}

func parseEgressIP(address string) (netip.Addr, error) {
	ip, err := netip.ParseAddr(strings.TrimSpace(address))
	if err != nil || ip.Zone() != "" {
		return netip.Addr{}, invalidArg("egress_ip: must be a valid IP address")
	}
	return ip.Unmap(), nil
}
