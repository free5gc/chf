package sbi

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestChargingRequestSequenceOnWire(t *testing.T) {
	for _, tc := range []struct {
		body    string
		missing bool
		seq     int32
		invalid bool
	}{
		{`{"subscriberIdentifier":"ue"}`, true, 0, false},
		{`{"subscriberIdentifier":"ue","invocationSequenceNumber":0}`, false, 0, false},
		{`{"subscriberIdentifier":"ue","invocationSequenceNumber":3}`, false, 3, false},
		{`{"invocationSequenceNumber":null}`, false, 0, true},
		{`{"invocationSequenceNumber":"3"}`, false, 0, true},
	} {
		var body chargingRequestBody
		err := json.Unmarshal([]byte(tc.body), &body)
		if tc.invalid {
			require.Error(t, err)
			continue
		}
		require.NoError(t, err)
		require.Equal(t, "ue", body.data.SubscriberIdentifier)
		require.Equal(t, tc.seq, body.data.InvocationSequenceNumber)
		require.Equal(t, tc.missing, body.sequenceMissing)
	}
}
