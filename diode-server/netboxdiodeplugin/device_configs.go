package netboxdiodeplugin

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"

	"google.golang.org/protobuf/proto"
)

var (
	// ErrDeviceConfigsNotSupported means the plugin has no device-configs endpoint (an older plugin).
	ErrDeviceConfigsNotSupported = errors.New("netbox diode plugin does not support device-configs")
	// ErrDeviceConfigsTooLarge means NetBox refused the request body as too large.
	ErrDeviceConfigsTooLarge = errors.New("device-configs request body too large")
)

// Delivery statuses that the device-configs endpoint reports for each entity.
const (
	DeviceConfigStatusStored         = "stored"
	DeviceConfigStatusUnchanged      = "unchanged"
	DeviceConfigStatusSkipped        = "skipped"
	DeviceConfigStatusDeviceNotFound = "device_not_found"
	DeviceConfigStatusNoHandler      = "no_handler"
	DeviceConfigStatusError          = "error"
)

// DeviceConfigEncodingGzip means each config blob is gzip-compressed before
// its base64 encoding.
const DeviceConfigEncodingGzip = "gzip"

// DeviceConfigsRequest is the payload for /device-configs/. Each entity is a
// dcim.device entity that carries its config. Set EntityJSON (see
// MarshalEntity); the request is not sent on a branch.
type DeviceConfigsRequest struct {
	Entities       []BulkPlanEntity `json:"entities"`
	ConfigEncoding string           `json:"config_encoding,omitempty"`
}

// DeviceConfigResult is the delivery result for one entity.
type DeviceConfigResult struct {
	ID       string `json:"id"`
	Status   string `json:"status"`
	DeviceID *int   `json:"device_id,omitempty"`
	Detail   string `json:"detail,omitempty"`
}

// DeviceConfigsResponse is the response from /device-configs/.
type DeviceConfigsResponse struct {
	Results []DeviceConfigResult `json:"results"`
}

// MarshalEntity encodes an entity as the plugin expects it: proto JSON with
// proto field names, so bytes are standard base64.
func MarshalEntity(entity proto.Message) (json.RawMessage, error) {
	return protoToJSON(entity)
}

// EncodeDeviceConfigsRequest returns the request body for payload. It does not
// escape HTML characters (json.Marshal writes "<" as "\u003c"), so the body is
// the entities' JSON as MarshalEntity returns it plus the keys around it: the
// size that senders count against the batch limit.
func EncodeDeviceConfigsRequest(payload DeviceConfigsRequest) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(payload); err != nil {
		return nil, err
	}
	return bytes.TrimSuffix(buf.Bytes(), []byte("\n")), nil
}

// DeliverDeviceConfigs sends device configs to the plugin, which hands them to
// the config store installed in NetBox. It returns ErrDeviceConfigsNotSupported
// for a plugin without the endpoint and ErrDeviceConfigsTooLarge when NetBox
// refuses the body size.
func (c *Client) DeliverDeviceConfigs(ctx context.Context, payload DeviceConfigsRequest) (*DeviceConfigsResponse, error) {
	endpointURL, err := url.Parse(fmt.Sprintf("%s/device-configs/", c.baseURL.String()))
	if err != nil {
		return nil, err
	}

	for i := range payload.Entities {
		if payload.Entities[i].Entity != nil {
			payload.Entities[i].EntityJSON, err = protoToJSON(payload.Entities[i].Entity)
			if err != nil {
				return nil, fmt.Errorf("marshaling entity %s: %w", payload.Entities[i].ID, err)
			}
		}
	}

	reqBody, err := EncodeDeviceConfigsRequest(payload)
	if err != nil {
		return nil, err
	}

	if err := c.waitForRateLimit(ctx); err != nil {
		return nil, err
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpointURL.String(), bytes.NewBuffer(reqBody))
	if err != nil {
		return nil, err
	}

	resp, err := c.http.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() {
		if closeErr := resp.Body.Close(); closeErr != nil {
			c.logger.Warn("failed to close response body", "error", closeErr)
		}
	}()

	respBytes, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("failed to read response body: %w", err)
	}

	// The request carries raw configs, so only the response is logged.
	c.logger.Debug("device configs", "statusCode", resp.StatusCode, "response", string(respBytes))

	switch {
	case resp.StatusCode == http.StatusNotFound:
		return nil, ErrDeviceConfigsNotSupported
	case resp.StatusCode == http.StatusRequestEntityTooLarge:
		return nil, ErrDeviceConfigsTooLarge
	case resp.StatusCode >= http.StatusBadRequest:
		return nil, fmt.Errorf("device configs failed: status %d: %s", resp.StatusCode, truncate(respBytes, 512))
	}

	var out DeviceConfigsResponse
	if err := json.Unmarshal(respBytes, &out); err != nil {
		return nil, fmt.Errorf("failed to unmarshal response body: %w", err)
	}
	return &out, nil
}

func truncate(b []byte, n int) string {
	if len(b) <= n {
		return string(b)
	}
	return string(b[:n]) + "..."
}
