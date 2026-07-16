package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"

	"github.com/multica-ai/multica/server/internal/usageingest"
)

const usageV2MaxRequestBytes = 2 << 20

type UsageV2SourceSetConflictError struct {
	CurrentSourceSetHash string
}

func (e *UsageV2SourceSetConflictError) Error() string {
	return "usage v2 source-set rotation is required"
}

func (c *Client) UsageIngestVersions(ctx context.Context) ([]string, error) {
	var response struct {
		Versions []string `json:"usage_ingest_versions"`
	}
	if err := c.getJSON(ctx, "/api/config", &response); err != nil {
		var requestErr *requestError
		if errors.As(err, &requestErr) && requestErr.StatusCode == http.StatusNotFound {
			return []string{"legacy_v1"}, nil
		}
		return nil, err
	}
	if len(response.Versions) == 0 {
		return []string{"legacy_v1"}, nil
	}
	return response.Versions, nil
}

func (c *Client) RegisterUsageV2Source(
	ctx context.Context,
	runtimeID string,
	registration usageingest.Registration,
) (usageingest.RegistrationResponse, error) {
	var response usageingest.RegistrationResponse
	err := c.postJSON(ctx, fmt.Sprintf("/api/daemon/runtimes/%s/usage-v2/sources", runtimeID), registration, &response)
	if err != nil {
		var requestErr *requestError
		if errors.As(err, &requestErr) && requestErr.StatusCode == http.StatusConflict {
			var conflict struct {
				Code                 string `json:"code"`
				CurrentSourceSetHash string `json:"current_source_set_hash"`
			}
			if json.Unmarshal([]byte(requestErr.Body), &conflict) == nil &&
				conflict.Code == "source_set_rotation_required" && conflict.CurrentSourceSetHash != "" {
				return response, &UsageV2SourceSetConflictError{CurrentSourceSetHash: conflict.CurrentSourceSetHash}
			}
		}
	}
	if err == nil && (response.SchemaVersion != usageingest.SchemaVersion || !slices.Contains(response.UsageIngestVersions, "v2")) {
		return response, errors.New("usage v2 registration returned an incompatible capability")
	}
	return response, err
}

func (c *Client) UploadUsageV2(
	ctx context.Context,
	runtimeID string,
	request usageingest.Request,
) (usageingest.Response, error) {
	var response usageingest.Response
	if len(request.Rows) == 0 || len(request.Rows) > 500 {
		return response, errors.New("usage v2 upload must contain between 1 and 500 rows")
	}
	encoded, err := json.Marshal(request)
	if err != nil {
		return response, err
	}
	if len(encoded) > usageV2MaxRequestBytes {
		return response, fmt.Errorf("usage v2 upload is %d bytes; limit is %d", len(encoded), usageV2MaxRequestBytes)
	}
	err = c.postJSON(ctx, fmt.Sprintf("/api/daemon/runtimes/%s/usage-v2/ingest", runtimeID), request, &response)
	if err == nil && response.SchemaVersion != usageingest.SchemaVersion {
		return response, errors.New("usage v2 upload returned an incompatible schema")
	}
	return response, err
}

func (c *Client) ReportUsageV2Coverage(
	ctx context.Context,
	runtimeID string,
	request usageingest.CoverageRequest,
) (usageingest.CoverageResponse, error) {
	var response usageingest.CoverageResponse
	if err := usageingest.ValidateCoverage(request); err != nil {
		return response, err
	}
	err := c.postJSON(ctx, fmt.Sprintf("/api/daemon/runtimes/%s/usage-v2/coverage", runtimeID), request, &response)
	if err == nil && response.SchemaVersion != usageingest.SchemaVersion {
		return response, errors.New("usage v2 coverage returned an incompatible schema")
	}
	return response, err
}

func (c *Client) RotateUsageV2SourceSet(
	ctx context.Context,
	runtimeID string,
	request usageingest.SourceSetRotationRequest,
) (usageingest.SourceSetRotationResponse, error) {
	var response usageingest.SourceSetRotationResponse
	if err := usageingest.ValidateSourceSetRotation(request); err != nil {
		return response, err
	}
	err := c.postJSON(ctx, fmt.Sprintf("/api/daemon/runtimes/%s/usage-v2/source-set/rotate", runtimeID), request, &response)
	if err == nil && response.SchemaVersion != usageingest.SchemaVersion {
		return response, errors.New("usage v2 source-set rotation returned an incompatible schema")
	}
	return response, err
}

func (c *Client) RevokeUsageV2SourceSet(
	ctx context.Context,
	runtimeID string,
	request usageingest.SourceSetRevokeRequest,
) (usageingest.SourceSetRevokeResponse, error) {
	var response usageingest.SourceSetRevokeResponse
	if err := usageingest.ValidateSourceSetRevoke(request); err != nil {
		return response, err
	}
	err := c.postJSON(ctx, fmt.Sprintf("/api/daemon/runtimes/%s/usage-v2/source-set/revoke", runtimeID), request, &response)
	if err == nil && response.SchemaVersion != usageingest.SchemaVersion {
		return response, errors.New("usage v2 source-set revoke returned an incompatible schema")
	}
	return response, err
}
