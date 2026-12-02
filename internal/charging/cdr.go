package charging

import (
	"fmt"
	"time"

	"github.com/free5gc/chf/cdr/cdrType"
)

type CDRState struct {
	Subscriber string
	NotifyURI  string
	Current    *cdrType.CHFRecord
	Closed     bool
}

// CDRFileState locates the end of a subscriber's completed CDR history in its
// local CDR file. Closed segments are appended there once and never rewritten;
// only the current segments of live resources after it are replaced. Unknown
// state is read from the file header, treating the whole file as history.
type CDRFileState struct {
	Known bool
	End   int64
	Count uint32
}

// CDRProgress prevents a local retry from appending usage to the CDR twice.
type CDRProgress struct {
	Sequence int32
	// For an unnumbered SMF resource, the last accepted client invocation timestamp.
	LegacyTime time.Time
	EventID    string
	Closed     bool
}

func CDRIdentity(record *cdrType.CHFRecord) (string, error) {
	if record == nil || record.ChargingFunctionRecord == nil ||
		record.ChargingFunctionRecord.ChargingSessionIdentifier == nil {
		return "", fmt.Errorf("CDR has no charging resource identity")
	}
	cdr := record.ChargingFunctionRecord
	sequence := int64(0)
	if cdr.RecordSequenceNumber != nil {
		sequence = *cdr.RecordSequenceNumber
	}
	return Digest([]any{string(cdr.ChargingSessionIdentifier.Value), sequence})
}
