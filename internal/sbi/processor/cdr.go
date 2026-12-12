package processor

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"sort"
	"strings"
	"time"

	"github.com/free5gc/chf/cdr/asn"
	"github.com/free5gc/chf/cdr/cdrConvert"
	"github.com/free5gc/chf/cdr/cdrFile"
	"github.com/free5gc/chf/cdr/cdrType"
	"github.com/free5gc/chf/internal/cgf"
	"github.com/free5gc/chf/internal/charging"
	chf_context "github.com/free5gc/chf/internal/context"
	"github.com/free5gc/chf/internal/logger"
	"github.com/free5gc/openapi/models"
)

func buildCdrFileName(ueid string) string {
	sum := sha256.Sum256([]byte(ueid))
	return "/tmp/chf-" + hex.EncodeToString(sum[:]) + ".cdr"
}

func (p *Processor) OpenCDR(
	chargingData models.Chf_ConvCharging_ChargingDataRequest,
	ue *chf_context.ChfUe,
	sessionId string,
	partialRecord bool,
) (*cdrType.CHFRecord, error) {
	// 32.298 5.1.5.0.1 for CHF CDR field
	var chfCdr cdrType.ChargingRecord
	logger.ChargingdataPostLog.Tracef("Open CDR")

	self := chf_context.GetSelf()

	// Record Sequence Number(Conditional IE): Partial record sequence number, only present in case of partial records.
	// Partial CDR: Fragments of CDR, for long session charging
	if partialRecord {
		cdr, ok := ue.Cdr[sessionId]
		if !ok || cdr == nil {
			return nil, fmt.Errorf("charging session[%s] not found", sessionId)
		}
		if cdr.ChargingFunctionRecord == nil {
			return nil, fmt.Errorf("charging session[%s] has invalid CDR", sessionId)
		}

		return nextPartialCDR(cdr, time.Now())
	}

	chfCdr.RecordType = cdrType.RecordType{
		Value: 200,
	}

	// TODO IA5 string coversion
	chfCdr.RecordingNetworkFunctionID = cdrType.NetworkFunctionName{
		Value: asn.IA5String(self.NfId),
	}

	// RecordOpeningTime:
	//  Time stamp when the PDU session is activated in the SMF or record opening time on subsequent partial records.
	// TODO:
	//  identify charging event is SMF PDU session
	t := time.Now()
	chfCdr.RecordOpeningTime = cdrConvert.TimeStampToCdr(&t)

	// Initial CDR duration
	chfCdr.Duration = cdrType.CallDuration{
		Value: 0,
	}

	// 32.298 5.1.5.1.5 Local Record Sequence Number
	// TODO determine local record sequnece number
	self.Lock()
	self.LocalRecordSequenceNumber++
	chfCdr.LocalRecordSequenceNumber = &cdrType.LocalSequenceNumber{
		Value: int64(self.LocalRecordSequenceNumber),
	}
	self.Unlock()
	// Skip Record Extensions: operator/manufacturer specific extensions

	supiType := strings.Split(ue.Supi, "-")[0]
	switch supiType {
	case "imsi":
		chfCdr.SubscriberIdentifier = &cdrType.SubscriptionID{
			SubscriptionIDType: cdrType.SubscriptionIDType{Value: cdrType.SubscriptionIDTypePresentENDUSERIMSI},
			SubscriptionIDData: asn.UTF8String(ue.Supi[5:]),
		}
	case "nai":
		chfCdr.SubscriberIdentifier = &cdrType.SubscriptionID{
			SubscriptionIDType: cdrType.SubscriptionIDType{Value: cdrType.SubscriptionIDTypePresentENDUSERNAI},
			SubscriptionIDData: asn.UTF8String(ue.Supi[4:]),
		}
	case "gci":
		chfCdr.SubscriberIdentifier = &cdrType.SubscriptionID{
			SubscriptionIDType: cdrType.SubscriptionIDType{Value: cdrType.SubscriptionIDTypePresentENDUSERNAI},
			SubscriptionIDData: asn.UTF8String(ue.Supi[4:]),
		}
	case "gli":
		chfCdr.SubscriberIdentifier = &cdrType.SubscriptionID{
			SubscriptionIDType: cdrType.SubscriptionIDType{Value: cdrType.SubscriptionIDTypePresentENDUSERNAI},
			SubscriptionIDData: asn.UTF8String(ue.Supi[4:]),
		}
	}

	if sessionId != "" {
		chfCdr.ChargingSessionIdentifier = &cdrType.ChargingSessionIdentifier{
			Value: asn.OctetString(sessionId),
		}
	}

	chfCdr.ChargingID = &cdrType.ChargingID{
		Value: int64(chargingData.ChargingId),
	}

	if chargingData.NfConsumerIdentification == nil {
		logger.ChargingdataPostLog.Warnln("nFConsumerIdentification is not presented")
		return nil, fmt.Errorf("nFConsumerIdentification is not presented")
	}
	consumerIdentity := chargingData.NfConsumerIdentification

	var consumerInfo cdrType.NetworkFunctionInformation
	if consumerName := consumerIdentity.NFName; consumerName != "" {
		consumerInfo.NetworkFunctionName = &cdrType.NetworkFunctionName{
			Value: asn.IA5String(consumerIdentity.NFName),
		}
	}
	if consumerV4Addr := consumerIdentity.NFIPv4Address; consumerV4Addr != "" {
		consumerInfo.NetworkFunctionIPv4Address = &cdrType.IPAddress{
			Present:         3,
			IPTextV4Address: (*asn.IA5String)(&consumerV4Addr),
		}
	}
	if consumerV6Addr := consumerIdentity.NFIPv6Address; consumerV6Addr != "" {
		consumerInfo.NetworkFunctionIPv6Address = &cdrType.IPAddress{
			Present:         4,
			IPTextV6Address: (*asn.IA5String)(&consumerV6Addr),
		}
	}
	if consumerFqdn := consumerIdentity.NFFqdn; consumerFqdn != "" {
		consumerInfo.NetworkFunctionFQDN = &cdrType.NodeAddress{
			Present:    2,
			DomainName: (*asn.GraphicString)(&consumerFqdn),
		}
	}
	if consumerPlmnId := chargingData.NfConsumerIdentification.NFPLMNID; consumerPlmnId != nil {
		plmnIdByte, err := cdrConvert.PlmnIdToCdr(*consumerPlmnId)
		if err != nil {
			logger.ChargingdataPostLog.Warnf("invalid nFPLMNID: %v", err)
			return nil, err
		}
		consumerInfo.NetworkFunctionPLMNIdentifier = &cdrType.PLMNId{
			Value: plmnIdByte.Value,
		}
	}
	logger.ChargingdataPostLog.Infof("%s charging event", consumerIdentity.NodeFunctionality)
	switch consumerIdentity.NodeFunctionality {
	case "SMF":
		consumerInfo.NetworkFunctionality.Value = cdrType.NetworkFunctionalityPresentSMF
	case "AMF":
		consumerInfo.NetworkFunctionality.Value = cdrType.NetworkFunctionalityPresentAMF
	case "SMSF":
		consumerInfo.NetworkFunctionality.Value = cdrType.NetworkFunctionalityPresentSMSF
	case "PGW_C_SMF":
		consumerInfo.NetworkFunctionality.Value = cdrType.NetworkFunctionalityPresentPGWCSMF
	case "NEF":
		consumerInfo.NetworkFunctionality.Value = cdrType.NetworkFunctionalityPresentNEF
	case "SGW":
		consumerInfo.NetworkFunctionality.Value = cdrType.NetworkFunctionalityPresentSGW
	case "I_SMF":
		consumerInfo.NetworkFunctionality.Value = cdrType.NetworkFunctionalityPresentISMF
	case "ePDG":
		consumerInfo.NetworkFunctionality.Value = cdrType.NetworkFunctionalityPresentEPDG
	case "CEF":
		consumerInfo.NetworkFunctionality.Value = cdrType.NetworkFunctionalityPresentCEF
	case "MnS_Producer":
		consumerInfo.NetworkFunctionality.Value = cdrType.NetworkFunctionalityPresentMnSProducer
	}
	chfCdr.NFunctionConsumerInformation = consumerInfo

	if serviceSpecInfo := asn.OctetString(chargingData.ServiceSpecificationInfo); len(serviceSpecInfo) != 0 {
		chfCdr.ServiceSpecificationInformation = &serviceSpecInfo
	}

	// TODO: encode service specific data to CDR
	if registerInfo := chargingData.RegistrationChargingInformation; registerInfo != nil {
		logger.ChargingdataPostLog.Debugln("Registration Charging Event")
		chfCdr.RegistrationChargingInformation = &cdrType.RegistrationChargingInformation{
			RegistrationMessagetype: cdrType.RegistrationMessageType{Value: cdrType.RegistrationMessageTypePresentInitial},
		}
	}
	if pduSessionInfo := chargingData.PDUSessionChargingInformation; pduSessionInfo != nil {
		logger.ChargingdataPostLog.Debugln("PDU Session Charging Event")
		pduInfo := pduSessionInfo.PduSessionInformation
		if pduInfo == nil {
			logger.ChargingdataPostLog.Warnln("PDU Session Information is nil")
			return nil, fmt.Errorf("PDU Session Information is not presented")
		}

		if pduInfo.PduSessionID == 0 {
			logger.ChargingdataPostLog.Warnln("PDU Session ID is nil")
			return nil, fmt.Errorf("PDU Session ID is not presented")
		}

		if pduInfo.DnnId == "" {
			logger.ChargingdataPostLog.Warnln("DNN ID is nil")
			return nil, fmt.Errorf("DNN ID is not presented")
		}

		if pduInfo.NetworkSlicingInfo == nil {
			logger.ChargingdataPostLog.Warnln("Network Slicing Info is nil")
			return nil, fmt.Errorf("network Slicing Info is not presented")
		}

		if pduInfo.NetworkSlicingInfo.SNSSAI == nil {
			logger.ChargingdataPostLog.Warnln("SNSSAI is nil")
			return nil, fmt.Errorf("SNSSAI is not presented")
		}

		chfCdr.PDUSessionChargingInformation = &cdrType.PDUSessionChargingInformation{
			PDUSessionChargingID: cdrType.ChargingID{
				Value: int64(pduSessionInfo.ChargingId),
			},
			PDUSessionId: cdrType.PDUSessionId{
				Value: int64(pduInfo.PduSessionID),
			},
			NetworkSliceInstanceID: &cdrType.SingleNSSAI{
				SST: cdrType.SliceServiceType{
					Value: int64(pduInfo.NetworkSlicingInfo.SNSSAI.Sst),
				},
				SD: &cdrType.SliceDifferentiator{
					Value: []byte(pduInfo.NetworkSlicingInfo.SNSSAI.Sd),
				},
			},
			DataNetworkNameIdentifier: &cdrType.DataNetworkNameIdentifier{
				Value: asn.IA5String(pduInfo.DnnId),
			},
		}
	}

	chfCdr.ChargingID.Value = int64(chargingData.ChargingId)

	cdr := cdrType.CHFRecord{
		Present:                1,
		ChargingFunctionRecord: &chfCdr,
	}

	return &cdr, nil
}

func (p *Processor) UpdateCDR(
	record *cdrType.CHFRecord, chargingData models.Chf_ConvCharging_ChargingDataRequest,
) error {
	if record == nil || record.ChargingFunctionRecord == nil {
		return fmt.Errorf("CHFRecord is nil")
	}

	// map SBI IE to CDR field
	chfCdr := record.ChargingFunctionRecord

	if len(chargingData.MultipleUnitUsage) != 0 {
		// NOTE: quota info needn't be encoded to cdr, refer 32.291 Ch7.1
		cdrMultiUnitUsage := cdrConvert.MultiUnitUsageToCdr(chargingData.MultipleUnitUsage)
		chfCdr.ListOfMultipleUnitUsage = append(chfCdr.ListOfMultipleUnitUsage, cdrMultiUnitUsage...)
	}

	if len(chargingData.Triggers) != 0 {
		triggers := cdrConvert.TriggersToCdr(chargingData.Triggers)
		chfCdr.Triggers = append(chfCdr.Triggers, triggers...)
	}

	return nil
}

// TS 32.298 causeForRecClosing abnormalRelease.
const cdrCauseAbnormalRelease = 4

func (p *Processor) CloseCDR(record *cdrType.CHFRecord, partial bool) error {
	logger.ChargingdataPostLog.Infof("Close CDR")

	chfCdr := record.ChargingFunctionRecord

	// Initial Cause for record closing
	// 	normalRelease  (0),
	// partialRecord  (1),
	// abnormalRelease  (4),
	// cAMELInitCallRelease  (5),
	// volumeLimit	 (16),
	// timeLimit	 (17),
	// servingNodeChange	 (18),
	// maxChangeCond	 (19),
	// managementIntervention	 (20),
	// intraSGSNIntersystemChange	 (21),
	// rATChange	 (22),
	// mSTimeZoneChange	 (23),
	// sGSNPLMNIDChange	 (24),
	// sGWChange	 (25),
	// aPNAMBRChange	 (26),
	// mOExceptionDataCounterReceipt	 (27),
	// unauthorizedRequestingNetwork	 (52),
	// unauthorizedLCSClient	 (53),
	// positionMethodFailure	 (54),
	// unknownOrUnreachableLCSClient	 (58),
	// listofDownstreamNodeChange	 (59)
	if partial {
		if chfCdr.RecordSequenceNumber == nil {
			sequence := int64(1)
			chfCdr.RecordSequenceNumber = &sequence
		}
		chfCdr.CauseForRecClosing = cdrType.CauseForRecClosing{Value: 1}
	} else {
		chfCdr.CauseForRecClosing = cdrType.CauseForRecClosing{Value: 0}
	}

	return nil
}

const (
	cdrFileHeaderLength = 52
	// TS 32.297 file header offsets of the file length and the CDR count.
	cdrFileLengthOffset = 0
	cdrFileCountOffset  = 18
)

func encodeCDRs(records []*cdrType.CHFRecord) ([]byte, error) {
	var out []byte
	for _, record := range records {
		if _, err := charging.CDRIdentity(record); err != nil {
			return nil, err
		}
		body, err := asn.BerMarshalWithParams(record, "explicit,choice")
		if err != nil {
			return nil, fmt.Errorf("encode CDR: %w", err)
		}
		if len(body) > math.MaxUint16 {
			return nil, fmt.Errorf("CDR exceeds the record size limit")
		}
		hdr := cdrFile.CdrHeader{CdrLength: uint16(len(body)), DataRecordFormat: cdrFile.BasicEncodingRules}
		out = append(out, hdr.Encoding()...)
		out = append(out, body...)
	}
	return out, nil
}

// readCDRFileState reads only the fixed header; history is never decoded.
func readCDRFileState(file *os.File) (charging.CDRFileState, error) {
	info, err := file.Stat()
	if err != nil {
		return charging.CDRFileState{}, err
	}
	if info.Size() == 0 {
		return charging.CDRFileState{Known: true}, nil
	}
	header := make([]byte, cdrFileHeaderLength)
	if _, err = file.ReadAt(header, 0); err != nil {
		return charging.CDRFileState{}, fmt.Errorf("invalid local CDR file header: %w", err)
	}
	length := int64(binary.BigEndian.Uint32(header[cdrFileLengthOffset:]))
	if binary.BigEndian.Uint32(header[4:8]) != cdrFileHeaderLength || length < cdrFileHeaderLength ||
		length > info.Size() {
		return charging.CDRFileState{}, fmt.Errorf("invalid local CDR file header")
	}
	return charging.CDRFileState{
		Known: true, End: length, Count: binary.BigEndian.Uint32(header[cdrFileCountOffset:]),
	}, nil
}

// setAsideCDRFile keeps an unusable or full CDR file for the billing domain
// under another name, so charging continues with a new file.
func setAsideCDRFile(name, reason string) error {
	aside := fmt.Sprintf("%s.%s-%d", name, reason, time.Now().UnixNano())
	if err := os.Rename(name, aside); err != nil && !os.IsNotExist(err) {
		return err
	}
	logger.ChargingdataPostLog.Warnf("Local CDR file %s moved to %s (%s)", name, aside, reason)
	// Deliver it to the billing domain without holding the UE lock.
	go func() {
		if err := cgf.SendSetAsideCDR(aside); err != nil {
			logger.ChargingdataPostLog.Errorf("Upload set-aside CDR file %s: %v", aside, err)
		}
	}()
	return nil
}

// writeCDRFile appends closed segments to the subscriber's history and
// replaces the current segments after it. The work is proportional to the
// changed segments, not to the history. The header, which readers use to
// find the records, is updated last; state advances only on success, so a
// retry after a failure rewrites the same region.
func writeCDRFile(state *charging.CDRFileState, ueid string, closed, current []*cdrType.CHFRecord) error {
	closedBytes, err := encodeCDRs(closed)
	if err != nil {
		return err
	}
	currentBytes, err := encodeCDRs(current)
	if err != nil {
		return err
	}
	name := buildCdrFileName(ueid)
	file, err := os.OpenFile(name, os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return err
	}
	defer func() {
		if file != nil {
			if closeErr := file.Close(); closeErr != nil {
				logger.ChargingdataPostLog.Warnf("Close CDR file: %v", closeErr)
			}
		}
	}()
	reopen := func(reason string) error {
		if closeErr := file.Close(); closeErr != nil {
			logger.ChargingdataPostLog.Warnf("Close CDR file: %v", closeErr)
		}
		file = nil
		if asideErr := setAsideCDRFile(name, reason); asideErr != nil {
			return asideErr
		}
		opened, openErr := os.OpenFile(name, os.O_RDWR|os.O_CREATE|os.O_TRUNC, 0o600)
		if openErr != nil {
			return openErr
		}
		file = opened
		*state = charging.CDRFileState{Known: true}
		return nil
	}
	if state.Known {
		// The file can be moved, deleted or truncated while the CHF runs
		// (collector, tmp cleanup). Never write past its end into a hole.
		info, statErr := file.Stat()
		if statErr != nil {
			return statErr
		}
		if info.Size() < state.End {
			logger.ChargingdataPostLog.Warnf("Local CDR file %s shrank to %d bytes (expected %d); rereading it",
				name, info.Size(), state.End)
			*state = charging.CDRFileState{}
		}
	}
	if !state.Known {
		read, readErr := readCDRFileState(file)
		if readErr != nil {
			logger.ChargingdataPostLog.Errorf("Local CDR file %s: %v", name, readErr)
			if err = reopen("corrupt"); err != nil {
				return err
			}
		} else {
			*state = read
		}
	}
	records := uint64(len(closed) + len(current))
	if state.End+int64(len(closedBytes)+len(currentBytes)) > math.MaxUint32 ||
		uint64(state.Count)+records > math.MaxUint32 {
		if err = reopen("full"); err != nil {
			return err
		}
	}
	next := *state
	if next.End == 0 {
		header := (cdrFile.CdrFileHeader{
			HeaderLength: cdrFileHeaderLength, FileLength: cdrFileHeaderLength,
		}).Encoding()
		if _, err = file.WriteAt(header, 0); err != nil {
			return err
		}
		next.End = cdrFileHeaderLength
	}
	if _, err = file.WriteAt(append(closedBytes, currentBytes...), next.End); err != nil {
		return err
	}
	length := next.End + int64(len(closedBytes)+len(currentBytes))
	var field [4]byte
	binary.BigEndian.PutUint32(field[:], next.Count+uint32(records))
	if _, err = file.WriteAt(field[:], cdrFileCountOffset); err != nil {
		return err
	}
	binary.BigEndian.PutUint32(field[:], uint32(length))
	if _, err = file.WriteAt(field[:], cdrFileLengthOffset); err != nil {
		return err
	}
	if err = file.Truncate(length); err != nil {
		return err
	}
	err = file.Close()
	file = nil
	if err != nil {
		return err
	}
	next.End += int64(len(closedBytes))
	next.Count += uint32(len(closed))
	*state = next
	return nil
}

// Leave room for partial sequence/closing metadata added when the segment closes.
const maxCDRContentSize = math.MaxUint16 - 32

// A transient change is built in memory; it is never saved as a DB snapshot.
type cdrChange struct {
	After  charging.CDRState
	Closed []*cdrType.CHFRecord
	stamp  time.Time
}

// abnormal closes a released record with abnormalRelease (4) instead of normalRelease.
func (p *Processor) prepareCDRChange(
	state *charging.CDRState, data models.Chf_ConvCharging_ChargingDataRequest,
	operation string, partial, abnormal bool, stamp time.Time,
) (*cdrChange, error) {
	if state.Closed || state.Subscriber != data.SubscriberIdentifier ||
		(operation != chargingUpdateOperation && operation != chargingReleaseOperation) {
		return nil, charging.ErrConflict
	}
	body, err := charging.EncodeSnapshot(state)
	if err != nil {
		return nil, err
	}
	change := &cdrChange{stamp: stamp}
	if err = charging.DecodeSnapshot(body, &change.After); err != nil {
		return nil, err
	}
	if err = p.UpdateCDR(change.After.Current, data); err != nil {
		return nil, err
	}
	if encoded, encodeErr := asn.BerMarshalWithParams(change.After.Current, "explicit,choice"); encodeErr != nil {
		return nil, encodeErr
	} else if len(encoded) > maxCDRContentSize {
		if err = charging.DecodeSnapshot(body, &change.After); err != nil {
			return nil, err
		}
		for _, usage := range data.MultipleUnitUsage {
			piece := models.Chf_ConvCharging_ChargingDataRequest{
				MultipleUnitUsage: []models.Chf_ConvCharging_MultipleUnitUsage{usage},
			}
			if err = p.appendCDRPiece(change, piece); err != nil {
				return nil, err
			}
		}
		for _, trigger := range data.Triggers {
			piece := models.Chf_ConvCharging_ChargingDataRequest{Triggers: []models.Chf_ConvCharging_Trigger{trigger}}
			if err = p.appendCDRPiece(change, piece); err != nil {
				return nil, err
			}
		}
	}
	if operation == chargingReleaseOperation {
		if err = p.CloseCDR(change.After.Current, false); err != nil {
			return nil, err
		}
		if abnormal {
			change.After.Current.ChargingFunctionRecord.CauseForRecClosing.Value = cdrCauseAbnormalRelease
		}
		change.Closed = append(change.Closed, change.After.Current)
		change.After.Closed = true
	} else if partial {
		if err = p.rotateCDR(change); err != nil {
			return nil, err
		}
	}
	// TS 32.291 6.1.5.2.2: an Update may replace this resource's callback.
	if operation == chargingUpdateOperation && data.NotifyUri != "" {
		change.After.NotifyURI = data.NotifyUri
	}
	return change, nil
}

func (p *Processor) appendCDRPiece(change *cdrChange, data models.Chf_ConvCharging_ChargingDataRequest) error {
	current := change.After.Current.ChargingFunctionRecord
	usageCount, triggerCount := len(current.ListOfMultipleUnitUsage), len(current.Triggers)
	if err := p.UpdateCDR(change.After.Current, data); err != nil {
		return err
	}
	encoded, err := asn.BerMarshalWithParams(change.After.Current, "explicit,choice")
	if err != nil {
		return err
	}
	if len(encoded) <= maxCDRContentSize {
		return nil
	}
	current.ListOfMultipleUnitUsage = current.ListOfMultipleUnitUsage[:usageCount]
	current.Triggers = current.Triggers[:triggerCount]
	if usageCount == 0 && triggerCount == 0 {
		return fmt.Errorf("one CDR usage or trigger exceeds the record size limit")
	}
	if err = p.rotateCDR(change); err != nil {
		return err
	}
	return p.appendCDRPiece(change, data)
}

func (p *Processor) rotateCDR(change *cdrChange) error {
	if err := p.CloseCDR(change.After.Current, true); err != nil {
		return err
	}
	change.Closed = append(change.Closed, change.After.Current)
	next, err := nextPartialCDR(change.After.Current, change.stamp)
	if err != nil {
		return err
	}
	change.After.Current = next
	return nil
}

func nextPartialCDR(closed *cdrType.CHFRecord, stamp time.Time) (*cdrType.CHFRecord, error) {
	body, err := charging.EncodeSnapshot(closed)
	if err != nil {
		return nil, err
	}
	var next cdrType.CHFRecord
	if err = charging.DecodeSnapshot(body, &next); err != nil {
		return nil, err
	}
	record := next.ChargingFunctionRecord
	var sequence int64
	if record.RecordSequenceNumber != nil {
		sequence = *record.RecordSequenceNumber
	}
	if sequence == math.MaxInt64 {
		return nil, fmt.Errorf("CDR sequence exhausted")
	}
	sequence++
	record.RecordSequenceNumber = &sequence
	record.ListOfMultipleUnitUsage, record.Triggers = nil, nil
	record.Duration.Value = 0
	record.CauseForRecClosing.Value = 0
	record.RecordOpeningTime = cdrConvert.TimeStampToCdr(&stamp)
	self := chf_context.GetSelf()
	self.Lock()
	self.LocalRecordSequenceNumber++
	local := int64(self.LocalRecordSequenceNumber)
	self.Unlock()
	record.LocalRecordSequenceNumber = &cdrType.LocalSequenceNumber{Value: local}
	return &next, nil
}

// Keep local CDR progress so retrying a failed file write does not append usage twice.
func (p *Processor) applyChargingCDR(ue *chf_context.ChfUe, record *charging.Record, partial, abnormal bool) error {
	if record.State != charging.Processing && record.State != charging.Uncertain {
		return charging.ErrPending
	}
	progress := ue.CDRProgress[record.Session]
	if progress.EventID == record.ID {
		return p.flushCDRs(ue)
	}
	var data models.Chf_ConvCharging_ChargingDataRequest
	if err := json.Unmarshal(record.Request, &data); err != nil {
		return err
	}
	stamp := record.CreatedAt
	if data.InvocationTimeStamp != nil {
		stamp = *data.InvocationTimeStamp
	}
	state := &charging.CDRState{
		Subscriber: ue.Supi, NotifyURI: ue.NotifyURIs[record.Session],
		Current: ue.Cdr[record.Session], Closed: progress.Closed,
	}
	change, err := p.prepareCDRChange(state, data, record.Operation, partial, abnormal, stamp)
	if err != nil {
		return err
	}
	if err = installCDRChange(ue, record.Session, record.ID, change); err != nil {
		return err
	}
	progress = ue.CDRProgress[record.Session]
	progress.Sequence = record.Sequence
	ue.CDRProgress[record.Session] = progress
	return p.flushCDRs(ue)
}

func installCDRChange(ue *chf_context.ChfUe, ref, eventID string, change *cdrChange) error {
	records := append([]*cdrType.CHFRecord(nil), change.Closed...)
	records = append(records, change.After.Current)
	if err := mergeCDRRecords(ue, records); err != nil {
		return err
	}
	if ue.Cdr == nil {
		ue.Cdr = make(map[string]*cdrType.CHFRecord)
	}
	if ue.CDRProgress == nil {
		ue.CDRProgress = make(map[string]charging.CDRProgress)
	}
	ue.Cdr[ref] = change.After.Current
	ue.SetNotifyURI(ref, change.After.NotifyURI)
	ue.CDRProgress[ref] = charging.CDRProgress{
		EventID: eventID, Closed: change.After.Closed,
	}
	return nil
}

func mergeCDRRecords(ue *chf_context.ChfUe, records []*cdrType.CHFRecord) error {
	byID := make(map[string]*cdrType.CHFRecord)
	for _, record := range append(append([]*cdrType.CHFRecord(nil), ue.Records...), records...) {
		id, err := charging.CDRIdentity(record)
		if err != nil {
			return err
		}
		byID[id] = record
	}
	ids := make([]string, 0, len(byID))
	for id := range byID {
		ids = append(ids, id)
	}
	sort.Slice(ids, func(i, j int) bool {
		left, right := byID[ids[i]].ChargingFunctionRecord, byID[ids[j]].ChargingFunctionRecord
		leftRef, rightRef := string(left.ChargingSessionIdentifier.Value), string(right.ChargingSessionIdentifier.Value)
		if leftRef != rightRef {
			return leftRef < rightRef
		}
		leftSequence, rightSequence := int64(0), int64(0)
		if left.RecordSequenceNumber != nil {
			leftSequence = *left.RecordSequenceNumber
		}
		if right.RecordSequenceNumber != nil {
			rightSequence = *right.RecordSequenceNumber
		}
		return leftSequence < rightSequence
	})
	ue.Records = make([]*cdrType.CHFRecord, 0, len(ids))
	for _, id := range ids {
		ue.Records = append(ue.Records, byID[id])
	}
	return nil
}

// splitCDRs separates segments that will never change again from the current
// segments of live resources.
func splitCDRs(ue *chf_context.ChfUe) (closed, current []*cdrType.CHFRecord) {
	for _, record := range ue.Records {
		ref := ""
		if record != nil && record.ChargingFunctionRecord != nil &&
			record.ChargingFunctionRecord.ChargingSessionIdentifier != nil {
			ref = string(record.ChargingFunctionRecord.ChargingSessionIdentifier.Value)
		}
		if ue.Cdr[ref] == record && !ue.CDRProgress[ref].Closed {
			current = append(current, record)
		} else {
			closed = append(closed, record)
		}
	}
	return closed, current
}

func (p *Processor) flushCDRs(ue *chf_context.ChfUe) error {
	closed, current := splitCDRs(ue)
	var err error
	if p.cdrWriter != nil {
		err = p.cdrWriter(ue.Supi, ue.Records)
	} else {
		err = writeCDRFile(&ue.CDRFile, ue.Supi, closed, current)
	}
	if err != nil {
		return err
	}
	// Closed segments are already in the CDR output. Keep only the current
	// segment of each live resource, never the subscriber's entire history.
	ue.Records = current
	return nil
}
