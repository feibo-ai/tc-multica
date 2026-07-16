package handler

import (
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"

	"github.com/go-chi/chi/v5"
	"github.com/multica-ai/multica/server/internal/usageingest"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

const maxUsageV2RequestBytes = 2 << 20

func (h *Handler) RegisterUsageV2Source(w http.ResponseWriter, r *http.Request) {
	runtime, ok := h.requireDaemonRuntimeAccess(w, r, chi.URLParam(r, "runtimeId"))
	if !ok {
		return
	}
	var req usageingest.Registration
	if err := decodeUsageV2JSON(w, r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if err := usageingest.ValidateRegistration(req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	response, err := h.UsageIngest.RegisterSource(r.Context(), usageIngestRuntime(runtime), req)
	if err != nil {
		handleUsageV2Error(w, err)
		return
	}
	writeJSON(w, http.StatusOK, response)
}

func (h *Handler) IngestUsageV2(w http.ResponseWriter, r *http.Request) {
	runtime, ok := h.requireDaemonRuntimeAccess(w, r, chi.URLParam(r, "runtimeId"))
	if !ok {
		return
	}
	var req usageingest.Request
	if err := decodeUsageV2JSON(w, r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if err := usageingest.ValidateRequest(req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	response, err := h.UsageIngest.Ingest(r.Context(), usageIngestRuntime(runtime), req)
	if err != nil {
		handleUsageV2Error(w, err)
		return
	}
	writeJSON(w, http.StatusOK, response)
}

func (h *Handler) ReportUsageV2Coverage(w http.ResponseWriter, r *http.Request) {
	runtime, ok := h.requireDaemonRuntimeAccess(w, r, chi.URLParam(r, "runtimeId"))
	if !ok {
		return
	}
	var req usageingest.CoverageRequest
	if err := decodeUsageV2JSON(w, r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if err := usageingest.ValidateCoverage(req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	response, err := h.UsageIngest.RecordCoverage(r.Context(), usageIngestRuntime(runtime), req)
	if err != nil {
		handleUsageV2Error(w, err)
		return
	}
	writeJSON(w, http.StatusOK, response)
}

func (h *Handler) TransferUsageV2Claim(w http.ResponseWriter, r *http.Request) {
	runtime, ok := h.requireDaemonRuntimeAccess(w, r, chi.URLParam(r, "runtimeId"))
	if !ok {
		return
	}
	var req usageingest.ClaimTransferRequest
	if err := decodeUsageV2JSON(w, r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	req.EventKey = chi.URLParam(r, "eventKey")
	if err := usageingest.ValidateClaimTransfer(req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	response, err := h.UsageIngest.TransferClaim(r.Context(), usageIngestRuntime(runtime), req)
	if err != nil {
		handleUsageV2Error(w, err)
		return
	}
	writeJSON(w, http.StatusOK, response)
}

func (h *Handler) RevokeUsageV2Generation(w http.ResponseWriter, r *http.Request) {
	runtime, ok := h.requireDaemonRuntimeAccess(w, r, chi.URLParam(r, "runtimeId"))
	if !ok {
		return
	}
	var req usageingest.GenerationRevokeRequest
	if err := decodeUsageV2JSON(w, r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if req.GenerationID != chi.URLParam(r, "generationId") {
		writeError(w, http.StatusBadRequest, "generation_id does not match route")
		return
	}
	if err := usageingest.ValidateGenerationRevoke(req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	response, err := h.UsageIngest.RevokeGeneration(r.Context(), usageIngestRuntime(runtime), req)
	if err != nil {
		handleUsageV2Error(w, err)
		return
	}
	writeJSON(w, http.StatusOK, response)
}

func (h *Handler) RotateUsageV2SourceSet(w http.ResponseWriter, r *http.Request) {
	runtime, ok := h.requireDaemonRuntimeAccess(w, r, chi.URLParam(r, "runtimeId"))
	if !ok {
		return
	}
	var req usageingest.SourceSetRotationRequest
	if err := decodeUsageV2JSON(w, r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if err := usageingest.ValidateSourceSetRotation(req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	response, err := h.UsageIngest.RotateSourceSet(r.Context(), usageIngestRuntime(runtime), req)
	if err != nil {
		handleUsageV2Error(w, err)
		return
	}
	writeJSON(w, http.StatusOK, response)
}

func (h *Handler) RevokeUsageV2SourceSet(w http.ResponseWriter, r *http.Request) {
	runtime, ok := h.requireDaemonRuntimeAccess(w, r, chi.URLParam(r, "runtimeId"))
	if !ok {
		return
	}
	var req usageingest.SourceSetRevokeRequest
	if err := decodeUsageV2JSON(w, r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if err := usageingest.ValidateSourceSetRevoke(req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	response, err := h.UsageIngest.RevokeSourceSet(r.Context(), usageIngestRuntime(runtime), req)
	if err != nil {
		handleUsageV2Error(w, err)
		return
	}
	writeJSON(w, http.StatusOK, response)
}

func usageIngestRuntime(runtime db.AgentRuntime) usageingest.Runtime {
	return usageingest.Runtime{
		WorkspaceID: uuidToString(runtime.WorkspaceID),
		RuntimeID:   uuidToString(runtime.ID),
		Provider:    runtime.Provider,
		OwnerID:     uuidToString(runtime.OwnerID),
	}
}

func decodeUsageV2JSON(w http.ResponseWriter, r *http.Request, target any) error {
	r.Body = http.MaxBytesReader(w, r.Body, maxUsageV2RequestBytes)
	decoder := json.NewDecoder(r.Body)
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(target); err != nil {
		return errors.New("invalid request body")
	}
	if err := decoder.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		return errors.New("invalid request body")
	}
	return nil
}

func handleUsageV2Error(w http.ResponseWriter, err error) {
	var requestErr *usageingest.RequestError
	if errors.As(err, &requestErr) {
		if requestErr.Code != "" {
			writeJSON(w, requestErr.Status, map[string]string{
				"error":                   requestErr.Message,
				"code":                    requestErr.Code,
				"current_source_set_hash": requestErr.CurrentSourceSetHash,
			})
			return
		}
		writeError(w, requestErr.Status, requestErr.Message)
		return
	}
	slog.Error("usage v2 request failed", "error", err)
	writeError(w, http.StatusInternalServerError, "failed to process usage v2 request")
}
