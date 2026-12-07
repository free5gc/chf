package processor

import (
	"encoding/binary"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/free5gc/chf/cdr/asn"
	"github.com/free5gc/chf/cdr/cdrFile"
	"github.com/free5gc/chf/cdr/cdrType"
	"github.com/free5gc/chf/internal/charging"
	chf_context "github.com/free5gc/chf/internal/context"
	"github.com/free5gc/openapi/models"
)

func TestCDRFileUsesBoundedNameForLongSubscriber(t *testing.T) {
	ueid := "imsi-" + strings.Repeat("b", 1024)
	fileName := buildCdrFileName(ueid)
	require.True(t, strings.HasPrefix(fileName, "/tmp/chf-"))
	require.True(t, strings.HasSuffix(fileName, ".cdr"))
	require.LessOrEqual(t, len(filepath.Base(fileName)), 255)
	t.Cleanup(func() {
		err := os.Remove(fileName)
		if err != nil && !os.IsNotExist(err) {
			t.Errorf("remove %s: %v", fileName, err)
		}
	})

	err := writeCDRFile(&charging.CDRFileState{}, ueid, nil, nil)
	require.NoError(t, err)

	_, err = os.Stat(fileName)
	require.NoError(t, err)
}

func TestOpenCDRPartialRecordReturnsErrorWhenSessionMissing(t *testing.T) {
	p := &Processor{}

	ue := &chf_context.ChfUe{
		Supi: "imsi-208930000000951",
		Cdr:  map[string]*cdrType.CHFRecord{},
	}

	cdr, err := p.OpenCDR(models.Chf_ConvCharging_ChargingDataRequest{}, ue, "missing-session", true)
	require.Nil(t, cdr)
	require.Error(t, err)
}

func cdrUsageTotals(records []*cdrType.CHFRecord) (int64, int) {
	var volume int64
	var entries int
	for _, record := range records {
		for _, usage := range record.ChargingFunctionRecord.ListOfMultipleUnitUsage {
			for _, used := range usage.UsedUnitContainers {
				entries++
				if used.DataTotalVolume != nil {
					volume += used.DataTotalVolume.Value
				}
			}
		}
	}
	return volume, entries
}

func TestCDRRolloverPreservesUsageAndRejectsOversizedSingleEntry(t *testing.T) {
	p, request, ref := chargingRequestSession(t)
	ue, _ := chf_context.GetSelf().ChfUeFindBySupi(request.SubscriberIdentifier)
	state := &charging.CDRState{Subscriber: ue.Supi, Current: ue.Cdr[ref]}
	usage := onlineQuotaUsage(strings.Repeat("u", 12000), 1, false)
	request.MultipleUnitUsage = nil
	for range 7 {
		request.MultipleUnitUsage = append(request.MultipleUnitUsage, usage)
	}
	stamp := time.Now().UTC()
	change, err := p.prepareCDRChange(state, request, chargingUpdateOperation, false, false, stamp)
	require.NoError(t, err)
	require.NotEmpty(t, change.Closed)
	records := append(change.Closed, change.After.Current)
	volume, entries := cdrUsageTotals(records)
	require.Equal(t, int64(7), volume)
	require.Equal(t, 7, entries)
	for _, record := range records {
		encoded, encodeErr := asn.BerMarshalWithParams(record, "explicit,choice")
		require.NoError(t, encodeErr)
		require.LessOrEqual(t, len(encoded), math.MaxUint16)
	}
	var fileState charging.CDRFileState
	require.NoError(t, writeCDRFile(&fileState, ue.Supi, records, nil))
	before, err := os.ReadFile(buildCdrFileName(ue.Supi))
	require.NoError(t, err)
	request.MultipleUnitUsage = []models.Chf_ConvCharging_MultipleUnitUsage{
		onlineQuotaUsage(strings.Repeat("u", 70000), 1, false),
	}
	_, err = p.prepareCDRChange(
		state, request, chargingUpdateOperation, false, false, stamp)
	require.Error(t, err)
	require.Empty(t, state.Current.ChargingFunctionRecord.ListOfMultipleUnitUsage)
	err = writeCDRFile(&fileState, ue.Supi, nil, []*cdrType.CHFRecord{nil})
	require.Error(t, err)
	after, err := os.ReadFile(buildCdrFileName(ue.Supi))
	require.NoError(t, err)
	require.Equal(t, before, after, "a failed write preserves the previous output")
}

func TestCDRHistorySurvivesCompactionReleaseAndNewResource(t *testing.T) {
	p, request, ref := chargingRequestSession(t)
	ue, _ := chf_context.GetSelf().ChfUeFindBySupi(request.SubscriberIdentifier)
	request.MultipleUnitUsage = []models.Chf_ConvCharging_MultipleUnitUsage{
		onlineQuotaUsage(strings.Repeat("u", 12000), 1, false),
	}
	for range 24 {
		request.InvocationSequenceNumber++
		_, problem := p.ChargingDataUpdate(request, ref)
		require.Nil(t, problem)
		require.Len(t, ue.Records, 1, "completed CDR segments must leave memory")
		require.LessOrEqual(t, len(ue.Records[0].ChargingFunctionRecord.ListOfMultipleUnitUsage), 5)
	}
	request.InvocationSequenceNumber++
	require.Nil(t, p.ChargingDataRelease(request, ref))
	require.Empty(t, ue.Records)
	require.Empty(t, ue.Cdr)
	// Start another resource after UE removal. Writing it must not overwrite
	// the old resource's closed history in the subscriber's CDR output.
	nextUE := &chf_context.ChfUe{Supi: ue.Supi, Cdr: make(map[string]*cdrType.CHFRecord)}
	nextRef := ref + "-new"
	nextCDR, err := p.OpenCDR(request, nextUE, nextRef, false)
	require.NoError(t, err)
	require.NoError(t, writeCDRFile(&nextUE.CDRFile, ue.Supi, nil, []*cdrType.CHFRecord{nextCDR}))
	// Retrying an identical write must replace its segment, not append a duplicate.
	require.NoError(t, writeCDRFile(&nextUE.CDRFile, ue.Supi, nil, []*cdrType.CHFRecord{nextCDR}))
	records := decodeCDRFile(t, buildCdrFileName(ue.Supi))
	require.Greater(t, len(records), 2, "the test must exercise CDR rollover")
	volume, entries := cdrUsageTotals(records)
	require.Equal(t, int64(25), volume)
	require.Equal(t, 25, entries)
}

func decodeCDRFile(t *testing.T, name string) []*cdrType.CHFRecord {
	t.Helper()
	var file cdrFile.CDRFile
	require.NoError(t, file.Decoding(name))
	var records []*cdrType.CHFRecord
	ids := make(map[string]bool)
	for _, encoded := range file.CdrList {
		var record cdrType.CHFRecord
		require.NoError(t, asn.UnmarshalWithParams(encoded.CdrByte, &record, "explicit,choice"))
		id, identityErr := charging.CDRIdentity(&record)
		require.NoError(t, identityErr)
		require.False(t, ids[id], "no duplicate resource/segment")
		ids[id] = true
		records = append(records, &record)
	}
	return records
}

// C5: a corrupted CDR file must not block charging. It is kept aside for the
// billing domain and a new file is started; the history is never decoded.
func TestCDRCorruptFileIsSetAsideAndChargingContinues(t *testing.T) {
	p, request, ref := chargingRequestSession(t)
	ue, _ := chf_context.GetSelf().ChfUeFindBySupi(request.SubscriberIdentifier)
	name := buildCdrFileName(ue.Supi)
	t.Cleanup(func() {
		aside, globErr := filepath.Glob(name + ".corrupt-*")
		require.NoError(t, globErr)
		for _, path := range aside {
			require.NoError(t, os.Remove(path))
		}
	})
	require.NoError(t, os.WriteFile(name, []byte("truncated"), 0o600))
	ue.CDRFile = charging.CDRFileState{}
	_, problem := p.ChargingDataUpdate(request, ref)
	require.Nil(t, problem)
	aside, err := filepath.Glob(name + ".corrupt-*")
	require.NoError(t, err)
	require.Len(t, aside, 1)
	preserved, err := os.ReadFile(aside[0])
	require.NoError(t, err)
	require.Equal(t, "truncated", string(preserved))
	require.Len(t, decodeCDRFile(t, name), 1)
}

// History written by an earlier UE context is kept as-is: a new context only
// reads the header, then appends after it.
func TestCDRAppendsAfterHistoryWithoutDecodingIt(t *testing.T) {
	p, request, ref := chargingRequestSession(t)
	ue, _ := chf_context.GetSelf().ChfUeFindBySupi(request.SubscriberIdentifier)
	name := buildCdrFileName(ue.Supi)
	require.Nil(t, p.ChargingDataRelease(request, ref))
	history, err := os.ReadFile(name)
	require.NoError(t, err)
	require.Len(t, decodeCDRFile(t, name), 1)
	// Bytes after the header-described history are not part of the file.
	require.NoError(t, os.WriteFile(name, append(history, []byte("stale")...), 0o600))

	nextUE := &chf_context.ChfUe{Supi: ue.Supi, Cdr: make(map[string]*cdrType.CHFRecord)}
	nextCDR, err := p.OpenCDR(request, nextUE, ref+"-new", false)
	require.NoError(t, err)
	require.NoError(t, writeCDRFile(&nextUE.CDRFile, ue.Supi, nil, []*cdrType.CHFRecord{nextCDR}))
	after, err := os.ReadFile(name)
	require.NoError(t, err)
	require.Equal(t, history[cdrFileHeaderLength:], after[cdrFileHeaderLength:len(history)],
		"existing records are not rewritten")
	require.Len(t, decodeCDRFile(t, name), 2)
}

// Y5: a CDR file moved away or deleted while the CHF runs must not be
// written at the old offset (leaving a zero-filled hole and no header).
func TestCDRFileRemovedWhileRunningIsRecreated(t *testing.T) {
	p, request, ref := chargingRequestSession(t)
	ue, _ := chf_context.GetSelf().ChfUeFindBySupi(request.SubscriberIdentifier)
	name := buildCdrFileName(ue.Supi)
	_, problem := p.ChargingDataUpdate(request, ref)
	require.Nil(t, problem)
	require.True(t, ue.CDRFile.Known)
	require.NoError(t, os.Remove(name))

	request.InvocationSequenceNumber++
	_, problem = p.ChargingDataUpdate(request, ref)
	require.Nil(t, problem)
	content, err := os.ReadFile(name)
	require.NoError(t, err)
	require.EqualValues(t, len(content), binary.BigEndian.Uint32(content[cdrFileLengthOffset:]),
		"the header describes the whole recreated file")
	require.Len(t, decodeCDRFile(t, name), 1)
}

func TestOpenCDRPartialRecordSequencePerSession(t *testing.T) {
	ue := &chf_context.ChfUe{Cdr: make(map[string]*cdrType.CHFRecord)}
	p := &Processor{}
	req := models.Chf_ConvCharging_ChargingDataRequest{
		NfConsumerIdentification: &models.Chf_ConvCharging_NFIdentification{NodeFunctionality: "SMF"},
	}
	for _, id := range []string{"A", "B"} {
		record, err := p.OpenCDR(req, ue, id, false)
		require.NoError(t, err)
		require.Nil(t, record.ChargingFunctionRecord.RecordSequenceNumber)
		ue.Cdr[id] = record
	}
	for _, step := range []struct {
		id   string
		want int64
	}{{"A", 2}, {"A", 3}, {"B", 2}, {"A", 4}, {"B", 3}} {
		closed := ue.Cdr[step.id]
		require.NoError(t, p.CloseCDR(closed, true))
		record, err := p.OpenCDR(req, ue, step.id, true)
		require.NoError(t, err)
		require.NotNil(t, record.ChargingFunctionRecord.RecordSequenceNumber)
		require.NotSame(t, closed.ChargingFunctionRecord, record.ChargingFunctionRecord)
		require.Equal(t, step.want-1, *closed.ChargingFunctionRecord.RecordSequenceNumber)
		require.Equal(t, step.want, *record.ChargingFunctionRecord.RecordSequenceNumber, step.id)
		ue.Cdr[step.id] = record
	}
}

func TestPartialCDRSequenceOnDisk(t *testing.T) {
	p, request, ref := chargingRequestSession(t)
	p.accountDebit = grantQuotaRequest
	request.MultipleUnitUsage = []models.Chf_ConvCharging_MultipleUnitUsage{onlineQuotaUsage("upf-a", 10, true)}
	request.Triggers = []models.Chf_ConvCharging_Trigger{{
		TriggerType:     models.Chf_ConvCharging_TriggerType_VOLUME_LIMIT,
		TriggerCategory: models.Chf_ConvCharging_TriggerCategory_IMMEDIATE_REPORT,
	}}
	file := buildCdrFileName(request.SubscriberIdentifier)
	for seq := 1; seq <= 2; seq++ {
		request.InvocationSequenceNumber++
		_, problem := p.ChargingDataUpdate(request, ref)
		require.Nil(t, problem)
		// Replay the same request before reading the file to check idempotency.
		_, problem = p.ChargingDataUpdate(request, ref)
		require.Nil(t, problem)
		records := decodeCDRFile(t, file)
		require.Len(t, records, seq+1)
		for i, record := range records {
			fields := record.ChargingFunctionRecord
			require.NotNil(t, fields.RecordSequenceNumber)
			require.EqualValues(t, i+1, *fields.RecordSequenceNumber)
			if i < seq {
				require.EqualValues(t, 1, fields.CauseForRecClosing.Value)
				require.Len(t, fields.ListOfMultipleUnitUsage, 1)
			} else {
				require.Zero(t, fields.CauseForRecClosing.Value)
				require.Empty(t, fields.ListOfMultipleUnitUsage)
			}
		}
	}
	request.InvocationSequenceNumber++
	request.Triggers = nil
	request.MultipleUnitUsage = []models.Chf_ConvCharging_MultipleUnitUsage{onlineQuotaUsage("upf-a", 7, false)}
	require.Nil(t, p.ChargingDataRelease(request, ref))
	records := decodeCDRFile(t, file)
	require.Len(t, records, 3)
	for i, record := range records {
		require.NotNil(t, record.ChargingFunctionRecord.RecordSequenceNumber)
		require.EqualValues(t, i+1, *record.ChargingFunctionRecord.RecordSequenceNumber)
	}
	volume, entries := cdrUsageTotals(records)
	require.EqualValues(t, 27, volume)
	require.Equal(t, 3, entries)
}
