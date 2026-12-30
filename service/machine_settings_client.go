package service

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"

	"github.com/tfkr-ae/marasi"
)

// MachineSettingsAPIError reports a non-200 refusal returned by a machine
// settings control API route.
type MachineSettingsAPIError struct {
	StatusCode int
	Code       string
	Message    string
}

func (e *MachineSettingsAPIError) Error() string {
	switch {
	case e.Code != "" && e.Message != "":
		return fmt.Sprintf("machine settings api %d (%s): %s", e.StatusCode, e.Code, e.Message)
	case e.Code != "":
		return fmt.Sprintf("machine settings api %d (%s)", e.StatusCode, e.Code)
	default:
		return fmt.Sprintf("machine settings api %d", e.StatusCode)
	}
}

// GetMachineSettings reads machine-level service settings (configured
// overrides, effective values, and built-in defaults) from GET /service/settings.
func (c *Client) GetMachineSettings(ctx context.Context) (MachineSettingsSnapshot, error) {
	var snapshot MachineSettingsSnapshot
	if err := c.doMachineSettingsJSON(ctx, http.MethodGet, nil, &snapshot); err != nil {
		return MachineSettingsSnapshot{}, err
	}
	return snapshot, nil
}

// UpdateMachineSettings updates one or more machine-level service settings
// via PUT /service/settings and returns the updated snapshot.
func (c *Client) UpdateMachineSettings(ctx context.Context, update marasi.MachineSettingsUpdate) (MachineSettingsSnapshot, error) {
	var snapshot MachineSettingsSnapshot
	if err := c.doMachineSettingsJSON(ctx, http.MethodPut, update, &snapshot); err != nil {
		return MachineSettingsSnapshot{}, err
	}
	return snapshot, nil
}

func (c *Client) doMachineSettingsJSON(ctx context.Context, method string, reqBody any, dst any) error {
	var bodyReader io.Reader
	if reqBody != nil {
		encoded, err := json.Marshal(reqBody)
		if err != nil {
			return fmt.Errorf("encoding machine settings request: %w", err)
		}
		bodyReader = bytes.NewReader(encoded)
	}
	req, err := http.NewRequestWithContext(ctx, method, "http://marasi/service/settings", bodyReader)
	if err != nil {
		return fmt.Errorf("creating machine settings request: %w", err)
	}
	if reqBody != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	res, err := c.Do(req)
	if err != nil {
		return fmt.Errorf("sending machine settings request: %w", err)
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return decodeMachineSettingsAPIError(res)
	}
	if dst == nil {
		return nil
	}
	if err := json.NewDecoder(res.Body).Decode(dst); err != nil {
		return fmt.Errorf("decoding machine settings response: %w", err)
	}
	return nil
}

func decodeMachineSettingsAPIError(res *http.Response) error {
	apiErr := &MachineSettingsAPIError{StatusCode: res.StatusCode}
	body, err := io.ReadAll(io.LimitReader(res.Body, documentErrorBodyMaxBytes))
	if err != nil || len(body) == 0 {
		return apiErr
	}
	var payload controlRefusalBody
	if json.Unmarshal(body, &payload) == nil {
		apiErr.Code = payload.Error
		apiErr.Message = payload.Message
	}
	return apiErr
}
