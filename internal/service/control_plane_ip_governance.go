package service

import (
	"net/netip"
	"strings"
	"time"

	"github.com/Resinat/Resin/internal/routing"
)

type RotateAccountLeaseInput struct {
	ExcludeCurrent  bool     `json:"exclude_current"`
	ExcludeIPs      []string `json:"exclude_ips"`
	Reason          string   `json:"reason"`
	AvoidTTLSeconds int64    `json:"avoid_ttl_seconds"`
	EpisodeID       string   `json:"episode_id"`
	Attempt         int      `json:"attempt"`
}

func (s *ControlPlaneService) RotateAccountLease(platformID, account string, input RotateAccountLeaseInput) (routing.RotateAccountLeaseResult, error) {
	if _, ok := s.Pool.GetPlatform(platformID); !ok {
		return routing.RotateAccountLeaseResult{}, notFound("platform not found")
	}
	account = strings.TrimSpace(account)
	if account == "" {
		return routing.RotateAccountLeaseResult{}, invalidArg("account: must be non-empty")
	}
	var ips []netip.Addr
	for _, raw := range input.ExcludeIPs {
		ip, err := parseEgressIP(raw)
		if err != nil {
			return routing.RotateAccountLeaseResult{}, err
		}
		ips = append(ips, ip)
	}
	res, err := s.Router.RotateAccountLease(routing.RotateAccountLeaseRequest{
		PlatformID:      platformID,
		Account:         account,
		ExcludeCurrent:  input.ExcludeCurrent,
		ExcludeIPs:      ips,
		Reason:          input.Reason,
		AvoidTTLSeconds: input.AvoidTTLSeconds,
		EpisodeID:       input.EpisodeID,
		Attempt:         input.Attempt,
	})
	if err != nil {
		return routing.RotateAccountLeaseResult{}, internal("rotate account lease", err)
	}
	return res, nil
}

type RotationOutcomeInput struct {
	EpisodeID string   `json:"episode_id"`
	Outcome   string   `json:"outcome"`
	FromIPs   []string `json:"from_ips"`
	ActiveIP  string   `json:"active_ip"`
}

func (s *ControlPlaneService) ReportRotationOutcome(platformID, account string, input RotationOutcomeInput) (routing.RotationOutcomeResult, error) {
	if _, ok := s.Pool.GetPlatform(platformID); !ok {
		return routing.RotationOutcomeResult{}, notFound("platform not found")
	}
	account = strings.TrimSpace(account)
	if account == "" {
		return routing.RotationOutcomeResult{}, invalidArg("account: must be non-empty")
	}
	outcome := strings.TrimSpace(strings.ToLower(input.Outcome))
	if outcome != "recovered" && outcome != "exhausted" && outcome != "cancelled" {
		return routing.RotationOutcomeResult{}, invalidArg("outcome: must be recovered, exhausted, or cancelled")
	}
	var fromIPs []netip.Addr
	for _, raw := range input.FromIPs {
		ip, err := parseEgressIP(raw)
		if err != nil {
			return routing.RotationOutcomeResult{}, err
		}
		fromIPs = append(fromIPs, ip)
	}
	var activeIP netip.Addr
	if strings.TrimSpace(input.ActiveIP) != "" {
		ip, err := parseEgressIP(input.ActiveIP)
		if err != nil {
			return routing.RotationOutcomeResult{}, err
		}
		activeIP = ip
	}
	res, err := s.Router.ReportRotationOutcome(routing.RotationOutcomeRequest{
		PlatformID: platformID,
		Account:    account,
		EpisodeID:  strings.TrimSpace(input.EpisodeID),
		Outcome:    outcome,
		FromIPs:    fromIPs,
		ActiveIP:   activeIP,
	})
	if err != nil {
		return routing.RotationOutcomeResult{}, internal("report rotation outcome", err)
	}
	return res, nil
}

func (s *ControlPlaneService) ListIPQuarantines() routing.IPQuarantinesSnapshot {
	return s.Router.ListIPQuarantines()
}

type CreateIPQuarantinesInput struct {
	EgressIPs     []string `json:"egress_ips"`
	Reason        string   `json:"reason"`
	TTLSeconds    int64    `json:"ttl_seconds"`
	ReleaseLeases bool     `json:"release_leases"`
}

func (s *ControlPlaneService) QuarantineIPs(input CreateIPQuarantinesInput) (routing.QuarantineIPsResult, error) {
	if len(input.EgressIPs) == 0 {
		return routing.QuarantineIPsResult{}, invalidArg("egress_ips: must contain at least one IP")
	}
	if input.TTLSeconds < 0 {
		return routing.QuarantineIPsResult{}, invalidArg("ttl_seconds: must be non-negative")
	}
	ips := make([]netip.Addr, 0, len(input.EgressIPs))
	seen := make(map[netip.Addr]bool, len(input.EgressIPs))
	for _, raw := range input.EgressIPs {
		ip, err := parseEgressIP(raw)
		if err != nil {
			return routing.QuarantineIPsResult{}, err
		}
		if seen[ip] {
			continue
		}
		seen[ip] = true
		ips = append(ips, ip)
	}
	reason := strings.TrimSpace(input.Reason)
	if reason == "" {
		reason = "manual_quarantine"
	}
	res, err := s.Router.QuarantineIPs(ips, "manual", reason, time.Duration(input.TTLSeconds)*time.Second, input.ReleaseLeases)
	if err != nil {
		if len(res.QuarantinedIPs) != 0 {
			return res, internal("IP quarantine applied but lease release failed", err)
		}
		return routing.QuarantineIPsResult{}, internal("quarantine IPs", err)
	}
	return res, nil
}

func (s *ControlPlaneService) UnquarantineIP(address string) error {
	ip, err := parseEgressIP(address)
	if err != nil {
		return err
	}
	if err := s.Router.UnquarantineIP(ip); err != nil {
		return internal("unquarantine IP", err)
	}
	return nil
}

func (s *ControlPlaneService) GetAccountIPGovernance(account string) (routing.AccountIPGovernance, error) {
	account = strings.TrimSpace(account)
	if account == "" {
		return routing.AccountIPGovernance{}, invalidArg("account: must be non-empty")
	}
	return s.Router.GetAccountIPGovernance(account), nil
}

func (s *ControlPlaneService) ClearAccountIPExclusions(account, address string) error {
	account = strings.TrimSpace(account)
	if account == "" {
		return invalidArg("account: must be non-empty")
	}
	var ip netip.Addr
	if strings.TrimSpace(address) != "" {
		parsed, err := parseEgressIP(address)
		if err != nil {
			return err
		}
		ip = parsed
	}
	if err := s.Router.ClearAccountIPExclusions(account, ip); err != nil {
		return internal("clear account IP exclusions", err)
	}
	return nil
}
