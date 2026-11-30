package processor

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strings"
	"time"

	"github.com/free5gc/chf/cdr/asn"
	"github.com/free5gc/chf/cdr/cdrConvert"
	"github.com/free5gc/chf/cdr/cdrFile"
	"github.com/free5gc/chf/cdr/cdrType"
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

		next := int64(1)
		if previous := cdr.ChargingFunctionRecord.RecordSequenceNumber; previous != nil {
			next = *previous + 1
		}
		cdr.ChargingFunctionRecord.RecordSequenceNumber = &next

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
	if record == nil {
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
		chfCdr.CauseForRecClosing = cdrType.CauseForRecClosing{Value: 1}
	} else {
		chfCdr.CauseForRecClosing = cdrType.CauseForRecClosing{Value: 0}
	}

	return nil
}

func dumpCdrFile(ueid string, records []*cdrType.CHFRecord) error {
	var cdrfile cdrFile.CDRFile
	cdrfile.Hdr.LengthOfCdrRouteingFilter = 0
	cdrfile.Hdr.LengthOfPrivateExtension = 0
	cdrfile.Hdr.HeaderLength = uint32(52 + cdrfile.Hdr.LengthOfCdrRouteingFilter + cdrfile.Hdr.LengthOfPrivateExtension)
	if cdrfile.Hdr.HighReleaseIdentifier == 7 {
		cdrfile.Hdr.HeaderLength++
	}
	if cdrfile.Hdr.LowReleaseIdentifier == 7 {
		cdrfile.Hdr.HeaderLength++
	}
	cdrfile.Hdr.NumberOfCdrsInFile = uint32(len(records))
	cdrfile.Hdr.FileLength = cdrfile.Hdr.HeaderLength
	logger.ChargingdataPostLog.Traceln("cdrfile.Hdr.NumberOfCdrsInFile:", uint32(len(records)))

	for _, record := range records {
		cdrBytes, err := asn.BerMarshalWithParams(&record, "explicit,choice")
		if err != nil {
			logger.ChargingdataPostLog.Errorln(err)
		}

		var cdrHdr cdrFile.CdrHeader
		cdrHdr.CdrLength = uint16(len(cdrBytes))
		cdrHdr.DataRecordFormat = cdrFile.BasicEncodingRules
		tmpCdr := cdrFile.CDR{
			Hdr:     cdrHdr,
			CdrByte: cdrBytes,
		}
		cdrfile.CdrList = append(cdrfile.CdrList, tmpCdr)

		cdrfile.Hdr.FileLength += uint32(len(cdrBytes)) + 4
		if cdrHdr.ReleaseIdentifier == 7 {
			cdrfile.Hdr.FileLength++
		}
	}

	if err := cdrfile.Encoding(buildCdrFileName(ueid)); err != nil {
		return fmt.Errorf("failed to write CDR file: %w", err)
	}

	return nil
}
