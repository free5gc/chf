package processor

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/free5gc/chf/cdr/asn"
	"github.com/free5gc/chf/cdr/cdrConvert"
	"github.com/free5gc/chf/cdr/cdrFile"
	"github.com/free5gc/chf/cdr/cdrType"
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

		partialRecordSeqNum := self.RecordSequenceNumber[sessionId]
		partialRecordSeqNum++
		cdr.ChargingFunctionRecord.RecordSequenceNumber = &(partialRecordSeqNum)

		return cdr, nil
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
			sequence := int64(0)
			chfCdr.RecordSequenceNumber = &sequence
		}
		chfCdr.CauseForRecClosing = cdrType.CauseForRecClosing{Value: 1}
	} else {
		chfCdr.CauseForRecClosing = cdrType.CauseForRecClosing{Value: 0}
	}

	return nil
}

// Replace current segments while streaming completed history from the existing
// CDR output. History is billing output, not a source for restoring runtime state.
func dumpCdrFile(ueid string, records []*cdrType.CHFRecord) error {
	pending := make(map[string][]byte, len(records))
	var order []string
	for _, record := range records {
		id, err := charging.CDRIdentity(record)
		if err != nil {
			return err
		}
		body, err := asn.BerMarshalWithParams(record, "explicit,choice")
		if err != nil {
			return fmt.Errorf("encode CDR: %w", err)
		}
		if len(body) > math.MaxUint16 {
			return fmt.Errorf("CDR exceeds the record size limit")
		}
		hdr := cdrFile.CdrHeader{CdrLength: uint16(len(body)), DataRecordFormat: cdrFile.BasicEncodingRules}
		if _, exists := pending[id]; !exists {
			order = append(order, id)
		}
		pending[id] = append(hdr.Encoding(), body...)
	}
	name := buildCdrFileName(ueid)
	temporary, err := os.CreateTemp(filepath.Dir(name), ".chf-cdr-*")
	if err != nil {
		return err
	}
	defer func() {
		if closeErr := temporary.Close(); closeErr != nil && !errors.Is(closeErr, os.ErrClosed) {
			logger.ChargingdataPostLog.Warnf("Close temporary CDR: %v", closeErr)
		}
		if removeErr := os.Remove(temporary.Name()); removeErr != nil && !os.IsNotExist(removeErr) {
			logger.ChargingdataPostLog.Warnf("Remove temporary CDR: %v", removeErr)
		}
	}()
	header := (cdrFile.CdrFileHeader{HeaderLength: 52, FileLength: 52}).Encoding()
	if _, err = temporary.Write(header); err != nil {
		return err
	}
	var count uint32
	size := uint64(len(header))
	writeRecord := func(encoded []byte) error {
		size += uint64(len(encoded))
		if size > math.MaxUint32 || count == math.MaxUint32 {
			return fmt.Errorf("CDR file size limit reached")
		}
		if _, writeErr := temporary.Write(encoded); writeErr != nil {
			return writeErr
		}
		count++
		return nil
	}
	if err = copyCDRHistory(name, pending, writeRecord); err != nil {
		return err
	}
	for _, id := range order {
		if encoded, exists := pending[id]; exists {
			if err = writeRecord(encoded); err != nil {
				return err
			}
		}
	}
	binary.BigEndian.PutUint32(header[0:4], uint32(size))
	binary.BigEndian.PutUint32(header[18:22], count)
	if _, err = temporary.WriteAt(header, 0); err != nil {
		return err
	}
	if err = temporary.Close(); err != nil {
		return err
	}
	return os.Rename(temporary.Name(), name)
}

func copyCDRHistory(name string, pending map[string][]byte, writeRecord func([]byte) error) error {
	previous, err := os.Open(name)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	defer func() {
		if closeErr := previous.Close(); closeErr != nil {
			logger.ChargingdataPostLog.Warnf("Close previous CDR: %v", closeErr)
		}
	}()
	// All local files use this fixed header. Reject corrupt input without replacing
	// it; only one bounded (uint16 length) CDR is decoded at any time.
	header := make([]byte, 52)
	if _, err = io.ReadFull(previous, header); err != nil {
		return err
	}
	if binary.BigEndian.Uint32(header[4:8]) != uint32(len(header)) {
		return fmt.Errorf("invalid local CDR file header")
	}
	count := binary.BigEndian.Uint32(header[18:22])
	for range count {
		recordHeader := make([]byte, 4, 5)
		if _, err = io.ReadFull(previous, recordHeader); err != nil {
			return err
		}
		if recordHeader[2]>>5 == 7 {
			recordHeader = recordHeader[:5]
			if _, err = io.ReadFull(previous, recordHeader[4:]); err != nil {
				return err
			}
		}
		body := make([]byte, int(binary.BigEndian.Uint16(recordHeader[:2])))
		if _, err = io.ReadFull(previous, body); err != nil {
			return err
		}
		var record cdrType.CHFRecord
		if err = asn.UnmarshalWithParams(body, &record, "explicit,choice"); err != nil {
			return fmt.Errorf("decode previous CDR: %w", err)
		}
		id, identityErr := charging.CDRIdentity(&record)
		if identityErr != nil {
			return identityErr
		}
		encoded := append(recordHeader, body...)
		if replacement, exists := pending[id]; exists {
			encoded = replacement
			delete(pending, id)
		}
		if err = writeRecord(encoded); err != nil {
			return err
		}
	}
	var trailing [1]byte
	if n, readErr := previous.Read(trailing[:]); n != 0 || readErr != io.EOF {
		return fmt.Errorf("invalid trailing CDR data")
	}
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
	body, err := charging.EncodeSnapshot(change.After.Current)
	if err != nil {
		return err
	}
	var next cdrType.CHFRecord
	if err = charging.DecodeSnapshot(body, &next); err != nil {
		return err
	}
	record := next.ChargingFunctionRecord
	sequence := *record.RecordSequenceNumber
	if sequence == math.MaxInt64 {
		return fmt.Errorf("CDR sequence exhausted")
	}
	sequence++
	record.RecordSequenceNumber = &sequence
	record.ListOfMultipleUnitUsage, record.Triggers = nil, nil
	record.CauseForRecClosing.Value = 0
	record.RecordOpeningTime = cdrConvert.TimeStampToCdr(&change.stamp)
	self := chf_context.GetSelf()
	self.Lock()
	self.LocalRecordSequenceNumber++
	local := int64(self.LocalRecordSequenceNumber)
	self.Unlock()
	record.LocalRecordSequenceNumber = &cdrType.LocalSequenceNumber{Value: local}
	change.After.Current = &next
	return nil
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
		Subscriber: ue.Supi, NotifyURI: ue.NotifyUri, Current: ue.Cdr[record.Session], Closed: progress.Closed,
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
	ue.NotifyUri = change.After.NotifyURI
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

func (p *Processor) writeCDRs(subscriber string, records []*cdrType.CHFRecord) error {
	if p.cdrWriter != nil {
		return p.cdrWriter(subscriber, records)
	}
	return dumpCdrFile(subscriber, records)
}

func (p *Processor) flushCDRs(ue *chf_context.ChfUe) error {
	if err := p.writeCDRs(ue.Supi, ue.Records); err != nil {
		return err
	}
	// Closed segments are already in the CDR output. Keep only the current
	// segment of each live resource, never the subscriber's entire history.
	ue.Records = nil
	for _, current := range ue.Cdr {
		ue.Records = append(ue.Records, current)
	}
	return nil
}
