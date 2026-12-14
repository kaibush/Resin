package api

import (
	"encoding/json"
	"io"
	"net/http"
	"strings"

	"github.com/Resinat/Resin/internal/service"
)

func decodeJSONBody(r *http.Request, dst any) error {
	if r == nil || r.Body == nil {
		return io.EOF
	}
	return json.NewDecoder(r.Body).Decode(dst)
}

// HandleRotateAccountLease handles POST /api/v1/platforms/{id}/leases/{account}/rotate.
func HandleRotateAccountLease(cp *service.ControlPlaneService) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		platformID, ok := requireUUIDPathParam(w, r, "id", "platform_id")
		if !ok {
			return
		}
		account, err := validateAccountPath(r)
		if err != nil {
			writeServiceError(w, err)
			return
		}
		var req service.RotateAccountLeaseInput
		if err := decodeJSONBody(r, &req); err != nil && err != io.EOF {
			writeInvalidArgument(w, err.Error())
			return
		}
		res, err := cp.RotateAccountLease(platformID, account, req)
		if err != nil {
			writeServiceError(w, err)
			return
		}
		WriteJSON(w, http.StatusOK, res)
	}
}

// HandleReportRotationOutcome handles POST /api/v1/platforms/{id}/leases/{account}/rotation-outcome.
func HandleReportRotationOutcome(cp *service.ControlPlaneService) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		platformID, ok := requireUUIDPathParam(w, r, "id", "platform_id")
		if !ok {
			return
		}
		account, err := validateAccountPath(r)
		if err != nil {
			writeServiceError(w, err)
			return
		}
		var req service.RotationOutcomeInput
		if err := decodeJSONBody(r, &req); err != nil {
			writeInvalidArgument(w, err.Error())
			return
		}
		res, err := cp.ReportRotationOutcome(platformID, account, req)
		if err != nil {
			writeServiceError(w, err)
			return
		}
		WriteJSON(w, http.StatusOK, res)
	}
}

// HandleListIPQuarantines handles GET /api/v1/ip-quarantines.
func HandleListIPQuarantines(cp *service.ControlPlaneService) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		WriteJSON(w, http.StatusOK, cp.ListIPQuarantines())
	}
}

// HandleCreateIPQuarantines handles POST /api/v1/ip-quarantines.
func HandleCreateIPQuarantines(cp *service.ControlPlaneService) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var req service.CreateIPQuarantinesInput
		if err := decodeJSONBody(r, &req); err != nil {
			writeInvalidArgument(w, err.Error())
			return
		}
		res, err := cp.QuarantineIPs(req)
		if err != nil {
			writeServiceError(w, err)
			return
		}
		WriteJSON(w, http.StatusOK, res)
	}
}

// HandleDeleteIPQuarantine handles DELETE /api/v1/ip-quarantines/{ip}.
func HandleDeleteIPQuarantine(cp *service.ControlPlaneService) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		ip := strings.TrimSpace(r.PathValue("ip"))
		if err := cp.UnquarantineIP(ip); err != nil {
			writeServiceError(w, err)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}
}

// HandleGetAccountIPGovernance handles GET /api/v1/accounts/{account}/ip-governance.
func HandleGetAccountIPGovernance(cp *service.ControlPlaneService) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		account, err := validateAccountPath(r)
		if err != nil {
			writeServiceError(w, err)
			return
		}
		res, err := cp.GetAccountIPGovernance(account)
		if err != nil {
			writeServiceError(w, err)
			return
		}
		WriteJSON(w, http.StatusOK, res)
	}
}

// HandleDeleteAccountIPExclusions handles DELETE /api/v1/accounts/{account}/ip-exclusions.
func HandleDeleteAccountIPExclusions(cp *service.ControlPlaneService) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		account, err := validateAccountPath(r)
		if err != nil {
			writeServiceError(w, err)
			return
		}
		egressIP := strings.TrimSpace(r.URL.Query().Get("egress_ip"))
		if err := cp.ClearAccountIPExclusions(account, egressIP); err != nil {
			writeServiceError(w, err)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}
}
