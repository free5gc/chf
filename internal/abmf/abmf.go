package abmf

import (
	"fmt"
	"strconv"
	"time"

	"github.com/fiorix/go-diameter/diam"
	"github.com/fiorix/go-diameter/diam/datatype"
	"github.com/fiorix/go-diameter/diam/dict"
	"github.com/fiorix/go-diameter/diam/sm"
	"github.com/fiorix/go-diameter/diam/sm/smpeer"

	charging_code "github.com/free5gc/chf/ccs_diameter/code"
	charging_datatype "github.com/free5gc/chf/ccs_diameter/datatype"
	"github.com/free5gc/chf/internal/charging"
	chf_context "github.com/free5gc/chf/internal/context"
	"github.com/free5gc/chf/internal/logger"
	"github.com/free5gc/chf/pkg/factory"
)

func SendAccountDebitRequest(
	ue *chf_context.ChfUe,
	ccr *charging_datatype.AccountDebitRequest,
) (*charging_datatype.AccountDebitResponse, error) {
	answers := make(chan *diam.Message, 1)
	client := *ue.AbmfClient
	client.Handler = sm.New(ue.AbmfMux.Settings())
	client.Handler.Handle("CCA", HandleCCA(answers))
	abmfDiameter := factory.ChfConfig.Configuration.AbmfDiameter
	addr := abmfDiameter.HostIPv4 + ":" + strconv.Itoa(abmfDiameter.Port)
	conn, err := client.DialNetworkTLS(abmfDiameter.Protocol, addr, abmfDiameter.Tls.Pem, abmfDiameter.Tls.Key)
	if err != nil {
		return nil, err
	}

	defer conn.Close()

	meta, ok := smpeer.FromContext(conn.Context())
	if !ok {
		return nil, fmt.Errorf("peer metadata unavailable")
	}

	request := *ccr
	ccr = &request
	ccr.DestinationRealm = datatype.DiameterIdentity(meta.OriginRealm)
	ccr.DestinationHost = datatype.DiameterIdentity(meta.OriginHost)

	msg := diam.NewRequest(charging_code.ABMF_CreditControl, charging_code.Re_interface, dict.Default)

	err = msg.Marshal(ccr)
	if err != nil {
		return nil, fmt.Errorf("marshal CCR Failed: %s", err)
	}

	_, err = msg.WriteTo(conn)
	if err != nil {
		return nil, fmt.Errorf("failed to send message from %s: %s",
			conn.RemoteAddr(), err)
	}

	select {
	case m := <-answers:
		return decodeAccountAnswer(ccr, m)

	case <-time.After(5 * time.Second):
		return nil, fmt.Errorf("timeout: no rate answer received")
	}
}

func HandleCCA(abmfChan chan *diam.Message) diam.HandlerFunc {
	return func(c diam.Conn, m *diam.Message) {
		logger.AcctLog.Tracef("Received CCA from %s", c.RemoteAddr())

		select {
		case abmfChan <- m:
		default:
		}
	}
}

// An error CCA, or a late answer for a different request, is not an acknowledgement.
func validateAccountAnswer(
	request *charging_datatype.AccountDebitRequest, response *charging_datatype.AccountDebitResponse,
) error {
	if response.SessionId != request.SessionId || response.CcRequestNumber != request.CcRequestNumber ||
		response.CcRequestType != request.CcRequestType {
		return fmt.Errorf("ABMF answer does not match account request")
	}
	switch response.ResultCode {
	case charging_code.DiameterUserUnknown:
		return fmt.Errorf("%w: no account for rating group %d",
			charging.ErrChargingDataNotFound, request.MultipleServicesCreditControl.RatingGroup)
	case diam.TooBusy:
		// The ABMF refused the operation before touching the account.
		return fmt.Errorf("%w: ABMF too busy for rating group %d",
			charging.ErrCongested, request.MultipleServicesCreditControl.RatingGroup)
	case diam.Success:
	default:
		return fmt.Errorf("ABMF rejected account operation: result=%d", response.ResultCode)
	}
	return nil
}

func decodeAccountAnswer(
	request *charging_datatype.AccountDebitRequest, message *diam.Message,
) (*charging_datatype.AccountDebitResponse, error) {
	var response charging_datatype.AccountDebitResponse
	if err := message.Unmarshal(&response); err != nil {
		return nil, fmt.Errorf("decode account answer: %w", err)
	}
	if err := validateAccountAnswer(request, &response); err != nil {
		return nil, err
	}
	return &response, nil
}
