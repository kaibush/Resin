package api

import (
	"fmt"
	"net/http"
	"net/netip"
	"testing"
	"time"

	"github.com/Resinat/Resin/internal/model"
	"github.com/Resinat/Resin/internal/node"
	"github.com/Resinat/Resin/internal/subscription"
	"github.com/Resinat/Resin/internal/testutil"
)

func TestIPHistoryAPIIncludesZeroCountsFiltersAndReset(t *testing.T) {
	srv, cp, _ := newControlPlaneTestServer(t)
	id := mustCreatePlatform(t, srv, "ip-history-api")
	p, _ := cp.Pool.GetPlatform(id)
	p.IPGovernanceEnabled = true
	p.IPGovernanceMaxAccountsPerIP = 1
	sub := subscription.NewSubscription("history-sub", "History", "https://example.com/sub", true, false)
	cp.SubMgr.Register(sub)
	for i, ip := range []string{"192.0.2.1", "192.0.2.1", "192.0.2.2"} {
		raw := []byte(fmt.Sprintf(`{"type":"ss","server":"1.1.1.1","port":%d}`, 443+i))
		hash := node.HashFromRawOptions(raw)
		cp.Pool.AddNodeFromSub(hash, raw, sub.ID)
		sub.ManagedNodes().StoreNode(hash, subscription.ManagedNode{Tags: []string{"seed"}})
		entry, _ := cp.Pool.GetEntry(hash)
		entry.SetEgressIP(netip.MustParseAddr(ip))
		entry.LatencyTable.Update("example.com", time.Millisecond, time.Minute)
		ob := testutil.NewNoopOutbound()
		entry.Outbound.Store(&ob)
		cp.Pool.RecordResult(hash, true)
	}
	cp.Pool.RebuildPlatform(p)
	cp.Router.RestoreIPHistory([]model.IPHistory{{EgressIP: "192.0.2.1", AccountHash: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", FirstSeenNs: 1}})
	base := "/api/v1/platforms/" + id + "/ip-history"
	rec := doJSONRequest(t, srv, http.MethodGet, base+"?limit=1", nil, true)
	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d %s", rec.Code, rec.Body)
	}
	body := decodeJSONMap(t, rec)
	summary := body["summary"].(map[string]any)
	if body["total"] != float64(2) || summary["available_ips"] != float64(2) || summary["unused_ips"] != float64(1) || summary["reached_ips"] != float64(1) {
		t.Fatalf("summary=%v", body)
	}
	items := body["items"].([]any)
	row := items[0].(map[string]any)
	if len(items) != 1 || row["egress_ip"] != "192.0.2.1" || row["node_count"] != float64(2) || row["threshold_status"] != "reached" {
		t.Fatalf("rows=%v", items)
	}
	for _, query := range []string{"?status=unused", "?egress_ip=192.0.2.2", "?offset=1&limit=1"} {
		rec = doJSONRequest(t, srv, http.MethodGet, base+query, nil, true)
		if rec.Code != http.StatusOK {
			t.Fatalf("query=%s status=%d", query, rec.Code)
		}
		rows := decodeJSONMap(t, rec)["items"].([]any)
		if len(rows) != 1 || rows[0].(map[string]any)["historical_accounts"] != float64(0) {
			t.Fatalf("unused missing: %v", rows)
		}
	}
	p.IPGovernanceEnabled = false
	rec = doJSONRequest(t, srv, http.MethodGet, base, nil, true)
	rows := decodeJSONMap(t, rec)["items"].([]any)
	if rows[0].(map[string]any)["threshold_status"] != "disabled" {
		t.Fatal("disabled threshold not shown")
	}
	rec = doJSONRequest(t, srv, http.MethodDelete, base+"?egress_ip=192.0.2.1", nil, false)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated reset status=%d", rec.Code)
	}
	rec = doJSONRequest(t, srv, http.MethodDelete, base+"?egress_ip=192.0.2.1", nil, true)
	if rec.Code != http.StatusNoContent || cp.Router.HistoricalIPCount(netip.MustParseAddr("192.0.2.1")) != 0 {
		t.Fatalf("reset=%d %s", rec.Code, rec.Body)
	}
}

func TestReleaseIPLeasesAPI(t *testing.T) {
	srv, cp, _ := newControlPlaneTestServer(t)
	id := mustCreatePlatform(t, srv, "release-api")
	path := "/api/v1/platforms/" + id + "/actions/release-ip-leases"
	ip := netip.MustParseAddr("192.0.2.10")
	cp.Router.RestoreLeases([]model.Lease{{PlatformID: id, Account: "alice", EgressIP: ip.String(),
		NodeHash: node.Zero.Hex(), CreatedAtNs: 1, ExpiryNs: time.Now().Add(time.Hour).UnixNano()}})
	cp.Router.RestoreIPHistory([]model.IPHistory{{EgressIP: ip.String(), AccountHash: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}})
	body := map[string]any{"egress_ip": "::ffff:192.0.2.10"}
	for _, tc := range []struct {
		body   any
		authed bool
		want   int
	}{
		{body, false, http.StatusUnauthorized},
		{map[string]any{"egress_ip": "bad"}, true, http.StatusBadRequest},
		{map[string]any{"egress_ip": ip.String(), "reset_history": "yes"}, true, http.StatusBadRequest},
	} {
		if rec := doJSONRequest(t, srv, http.MethodPost, path, tc.body, tc.authed); rec.Code != tc.want {
			t.Fatalf("status=%d body=%s", rec.Code, rec.Body)
		}
	}
	rec := doJSONRequest(t, srv, http.MethodPost, path, body, true)
	if rec.Code != http.StatusOK {
		t.Fatal(rec.Body)
	}
	result := decodeJSONMap(t, rec)
	if result["released_leases"] != float64(1) || result["affected_accounts"] != float64(1) || result["history_reset"] != false || cp.Router.HistoricalIPCount(ip) != 1 {
		t.Fatalf("release without reset: %v", result)
	}
	body["reset_history"] = true
	rec = doJSONRequest(t, srv, http.MethodPost, path, body, true)
	result = decodeJSONMap(t, rec)
	if rec.Code != http.StatusOK || result["released_leases"] != float64(0) || result["history_reset"] != true || cp.Router.HistoricalIPCount(ip) != 0 {
		t.Fatalf("reset after release: %v", result)
	}
}

func TestIPHistoryBatchAPIValidatesAllEditsBeforeReleasingLeases(t *testing.T) {
	srv, cp, _ := newControlPlaneTestServer(t)
	id := mustCreatePlatform(t, srv, "bulk-edit")
	base := "/api/v1/platforms/" + id
	a := netip.MustParseAddr("192.0.2.1")
	b := netip.MustParseAddr("2001:db8::2")
	seed := func() {
		for _, ip := range []netip.Addr{a, b} {
			cp.Router.RestoreLeases([]model.Lease{{PlatformID: id, Account: ip.String(), NodeHash: node.Zero.Hex(),
				EgressIP: ip.String(), CreatedAtNs: time.Now().UnixNano(), ExpiryNs: time.Now().Add(time.Hour).UnixNano()}})
		}
	}
	seed()
	first := map[string]any{"egress_ip": a.String(), "historical_accounts": 3}
	patch := func(items []map[string]any, auth bool, want int) map[string]any {
		t.Helper()
		rec := doJSONRequest(t, srv, http.MethodPatch, base+"/ip-history", map[string]any{"items": items}, auth)
		if rec.Code != want {
			t.Fatalf("status=%d for %v: %s", rec.Code, items, rec.Body)
		}
		return decodeJSONMap(t, rec)
	}
	patch([]map[string]any{first}, false, http.StatusUnauthorized)
	patch(nil, true, http.StatusBadRequest)
	for _, invalid := range []map[string]any{
		{"egress_ip": "::ffff:192.0.2.1", "historical_accounts": 1},
		{"egress_ip": "bad", "historical_accounts": 0},
		{"egress_ip": b.String()}, {"egress_ip": b.String(), "historical_accounts": nil},
		{"egress_ip": b.String(), "historical_accounts": -1}, {"egress_ip": b.String(), "historical_accounts": 1.5},
		{"egress_ip": b.String(), "historical_accounts": 1 << 53},
	} {
		patch([]map[string]any{first, invalid}, true, http.StatusBadRequest)
	}
	if cp.Router.LeaseIPCount(a) != 1 || cp.Router.HistoricalIPCount(a) != 0 {
		t.Fatal("a rejected batch partially applied")
	}
	body := patch([]map[string]any{first, {"egress_ip": b.String(), "historical_accounts": 7}}, true, http.StatusOK)
	if body["updated_ips"] != float64(2) || body["released_leases"] != float64(2) || body["affected_accounts"] != float64(2) ||
		cp.Router.HistoricalIPCount(a) != 3 || cp.Router.HistoricalIPCount(b) != 7 {
		t.Fatalf("edit result=%v", body)
	}
	seed()
	rec := doJSONRequest(t, srv, http.MethodPost, base+"/actions/release-ip-leases",
		map[string]any{"egress_ips": []string{a.String(), b.String()}}, true)
	if rec.Code != http.StatusOK || decodeJSONMap(t, rec)["released_leases"] != float64(2) ||
		cp.Router.HistoricalIPCount(a) != 3 || cp.Router.HistoricalIPCount(b) != 7 {
		t.Fatalf("bulk release: %d %s", rec.Code, rec.Body)
	}
}
