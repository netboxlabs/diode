package postgres_test

import (
	"encoding/json"
	"testing"

	"github.com/jackc/pgx/v5/pgtype"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"

	"github.com/netboxlabs/diode/diode-server/dbstore/postgres"
	"github.com/netboxlabs/diode/diode-server/errors"
	pggen "github.com/netboxlabs/diode/diode-server/gen/dbstore/postgres"
	"github.com/netboxlabs/diode/diode-server/gen/diode/v1/reconcilerpb"
	"github.com/netboxlabs/diode/diode-server/reconciler/changeset"
)

func TestDeviationToProtoError(t *testing.T) {
	storedErr, err := json.Marshal(changeset.Error{
		Message: "failed to generate change set",
		Code:    errors.ErrCodeOpsGenerateDiff,
		Details: json.RawMessage(`{"field":"name"}`),
	})
	require.NoError(t, err)

	tests := []struct {
		name    string
		dbError json.RawMessage
		want    *reconcilerpb.DeviationError
	}{
		{
			name:    "stored error is mapped",
			dbError: storedErr,
			want: &reconcilerpb.DeviationError{
				Message: "failed to generate change set",
				Code:    string(errors.ErrCodeOpsGenerateDiff),
				Details: []byte(`{"field":"name"}`),
			},
		},
		{
			name:    "no stored error leaves error unset",
			dbError: nil,
			want:    nil,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			deviation, err := postgres.DeviationToProto(pggen.VDeviation{
				ExternalID: "deviation-1",
				Entity:     []byte(`{}`),
				State:      pgtype.Int4{Int32: int32(reconcilerpb.State_FAILED), Valid: true},
				Error:      tt.dbError,
			})
			require.NoError(t, err)
			assert.Truef(t, proto.Equal(tt.want, deviation.GetError()), "want %v, got %v", tt.want, deviation.GetError())
		})
	}
}
