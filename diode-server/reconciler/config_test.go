package reconciler_test

import (
	"os"
	"testing"
	"time"

	"github.com/kelseyhightower/envconfig"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netboxlabs/diode/diode-server/reconciler"
)

func TestConfigDeviationCounterTickInterval(t *testing.T) {
	notPositive := []string{"DEVIATION_COUNTER_TICK_INTERVAL", "must be a positive duration"}
	tests := []struct {
		name    string
		value   string
		unset   bool
		want    time.Duration
		wantErr []string
	}{
		{name: "unset ticks every second", unset: true, want: time.Second},
		{name: "a set value is used", value: "250ms", want: 250 * time.Millisecond},
		{name: "the shortest positive duration is used", value: "1ns", want: time.Nanosecond},
		{name: "zero stops the reconciler at start", value: "0s", wantErr: notPositive},
		{name: "a negative value stops the reconciler at start", value: "-1s", wantErr: notPositive},
		{name: "a non-duration stops the reconciler at start", value: "often", wantErr: []string{"DEVIATION_COUNTER_TICK_INTERVAL", `invalid duration "often"`}},
	}
	for i := range tests {
		tt := &tests[i]
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("NETBOX_DIODE_PLUGIN_API_BASE_URL", "http://netbox")
			t.Setenv("DIODE_AUTH_TOKEN_URL", "http://auth")
			t.Setenv("DIODE_TO_NETBOX_CLIENT_ID", "id")
			t.Setenv("DIODE_TO_NETBOX_CLIENT_SECRET", "secret")
			t.Setenv("DEVIATION_COUNTER_TICK_INTERVAL", tt.value)
			if tt.unset {
				require.NoError(t, os.Unsetenv("DEVIATION_COUNTER_TICK_INTERVAL"))
			}

			var cfg reconciler.Config
			err := envconfig.Process("", &cfg)
			if tt.wantErr != nil {
				require.Error(t, err)
				for _, s := range tt.wantErr {
					assert.Contains(t, err.Error(), s)
				}
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.want, cfg.DeviationCounterTickInterval.Get())
		})
	}

	t.Run("a config built without envconfig ticks every second", func(t *testing.T) {
		assert.Equal(t, time.Second, reconciler.Config{}.DeviationCounterTickInterval.Get())
	})
}
