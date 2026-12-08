package netboxdiodeplugin_test

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/netboxlabs/diode/diode-server/gen/diode/v1/diodepb"
	"github.com/netboxlabs/diode/diode-server/netboxdiodeplugin"
)

func newDeviceConfigsClient(t *testing.T, handler http.HandlerFunc) *netboxdiodeplugin.Client {
	t.Helper()
	cleanUpEnvVars()

	authTokenURL := "/diode/auth/token"
	oauth := newMockOAuth2Server(authTokenURL, requireCredentials("id", "secret"), "token")
	t.Cleanup(oauth.Close)

	mux := http.NewServeMux()
	mux.HandleFunc("/api/diode/device-configs/", handler)
	ts := httptest.NewServer(mux)
	t.Cleanup(ts.Close)

	client, err := netboxdiodeplugin.NewClient(netboxdiodeplugin.ClientOptions{
		Logger:            slog.New(slog.DiscardHandler),
		BaseURL:           ts.URL + "/api/diode",
		ClientID:          "id",
		ClientSecret:      "secret",
		TokenURL:          oauth.URL + authTokenURL,
		RateLimitRPS:      10,
		RateLimitBurstRPS: 10,
	})
	require.NoError(t, err)
	return client
}

func TestEncodeDeviceConfigsRequestKeepsHTMLCharacters(t *testing.T) {
	entity := &diodepb.Entity{Entity: &diodepb.Entity_Device{Device: &diodepb.Device{
		Name:        new("leaf1"),
		Description: new("R&D <core>"),
	}}}
	entityJSON, err := netboxdiodeplugin.MarshalEntity(entity)
	require.NoError(t, err)

	body, err := netboxdiodeplugin.EncodeDeviceConfigsRequest(netboxdiodeplugin.DeviceConfigsRequest{
		Entities: []netboxdiodeplugin.BulkPlanEntity{{ID: "0", ObjectType: "dcim.device", EntityJSON: entityJSON}},
	})
	require.NoError(t, err)

	// protojson adds spaces at random and the encoder compacts them, so the
	// body is never larger than the entity JSON that senders count.
	var compact bytes.Buffer
	require.NoError(t, json.Compact(&compact, entityJSON))
	require.Contains(t, string(body), "R&D <core>")
	require.Equal(t, `{"entities":[{"id":"0","object_type":"dcim.device","entity":`+compact.String()+`}]}`, string(body))
}

func TestDeliverDeviceConfigs(t *testing.T) {
	entity := &diodepb.Entity{Entity: &diodepb.Entity_Device{Device: &diodepb.Device{
		Name:   new("leaf1"),
		Config: &diodepb.DeviceConfig{Running: []byte("hostname leaf1\n")},
	}}}
	entityJSON, err := netboxdiodeplugin.MarshalEntity(entity)
	require.NoError(t, err)

	var gotBody map[string]any
	var gotBranch string
	client := newDeviceConfigsClient(t, func(w http.ResponseWriter, r *http.Request) {
		require.Equal(t, http.MethodPost, r.Method)
		gotBranch = r.Header.Get(netboxdiodeplugin.NetBoxBranchHeader)
		body, _ := io.ReadAll(r.Body)
		require.NoError(t, json.Unmarshal(body, &gotBody))
		_, _ = w.Write([]byte(`{"results":[{"id":"0","status":"stored","device_id":7}]}`))
	})

	resp, err := client.DeliverDeviceConfigs(context.Background(), netboxdiodeplugin.DeviceConfigsRequest{
		Entities: []netboxdiodeplugin.BulkPlanEntity{{ID: "0", ObjectType: "dcim.device", EntityJSON: entityJSON}},
	})
	require.NoError(t, err)
	require.Len(t, resp.Results, 1)
	require.Equal(t, netboxdiodeplugin.DeviceConfigStatusStored, resp.Results[0].Status)
	require.Equal(t, 7, *resp.Results[0].DeviceID)
	require.Empty(t, gotBranch, "device configs are never sent on a branch")

	// The plugin expects proto field names and base64 bytes.
	entities := gotBody["entities"].([]any)
	device := entities[0].(map[string]any)["entity"].(map[string]any)["device"].(map[string]any)
	require.Equal(t, "aG9zdG5hbWUgbGVhZjEK", device["config"].(map[string]any)["running"])
}

func TestDeliverDeviceConfigsErrors(t *testing.T) {
	tests := []struct {
		name    string
		status  int
		wantErr error
	}{
		{name: "older plugin", status: http.StatusNotFound, wantErr: netboxdiodeplugin.ErrDeviceConfigsNotSupported},
		{name: "body too large", status: http.StatusRequestEntityTooLarge, wantErr: netboxdiodeplugin.ErrDeviceConfigsTooLarge},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			client := newDeviceConfigsClient(t, func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(tt.status)
			})
			_, err := client.DeliverDeviceConfigs(context.Background(), netboxdiodeplugin.DeviceConfigsRequest{})
			require.ErrorIs(t, err, tt.wantErr)
		})
	}

	t.Run("other error status", func(t *testing.T) {
		client := newDeviceConfigsClient(t, func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"errors":{"request":{"branch":["device configs are stored on main only"]}}}`))
		})
		_, err := client.DeliverDeviceConfigs(context.Background(), netboxdiodeplugin.DeviceConfigsRequest{})
		require.ErrorContains(t, err, "status 400")
		require.ErrorContains(t, err, "main only")
	})
}
