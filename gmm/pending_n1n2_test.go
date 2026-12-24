// Copyright (C) 2026 Intel Corporation
// SPDX-License-Identifier: Apache-2.0

package gmm

import (
	ctxt "context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/omec-project/amf/context"
	"github.com/omec-project/amf/factory"
	"github.com/omec-project/amf/protos/sdcoreAmfServer"
	"github.com/omec-project/nas/v2/nasMessage"
	"github.com/omec-project/nas/v2/nasType"
	"github.com/omec-project/ngap/v2"
	"github.com/omec-project/ngap/v2/ngapType"
	"github.com/omec-project/openapi/v2/models"
	"github.com/omec-project/util/fsm"
	"go.uber.org/zap"
)

const pendingPduSessionID = int32(5)

// recordingConn is a RAN connection that keeps the NGAP messages written to it, except the
// first failWrites, which it refuses.
type recordingConn struct {
	written    [][]byte
	failWrites int
}

func (c *recordingConn) Write(b []byte) (int, error) {
	if c.failWrites > 0 {
		c.failWrites--
		return 0, net.ErrClosed
	}
	c.written = append(c.written, slices.Clone(b))
	return len(b), nil
}
func (c *recordingConn) Read([]byte) (int, error) { return 0, net.ErrClosed }
func (c *recordingConn) Close() error             { return nil }
func (c *recordingConn) LocalAddr() net.Addr      { return &net.IPAddr{IP: net.IPv4(192, 0, 2, 2)} }

func (c *recordingConn) RemoteAddr() net.Addr             { return &net.IPAddr{IP: net.IPv4(192, 0, 2, 1)} }
func (c *recordingConn) SetDeadline(time.Time) error      { return nil }
func (c *recordingConn) SetReadDeadline(time.Time) error  { return nil }
func (c *recordingConn) SetWriteDeadline(time.Time) error { return nil }

// pendingSetupUe is a registered UE with a 3GPP access session and a pending PDU Session Resource
// Setup Request for it, held as the producer queues it: JSON data and captured bytes, no file
// handles. The request's own pduSessionId, which is optional, is set only if withRequestID.
func pendingSetupUe(t *testing.T, withRequestID bool) (*context.AmfUe, *recordingConn) {
	t.Helper()
	const anType = models.ACCESSTYPE__3_GPP_ACCESS
	// An Initial Context Setup Request needs the served GUAMI, and from the UE its UE-AMBR, allowed
	// NSSAI, security capability, serving PLMN and policy association.
	self := context.AMF_Self()
	servedGuamiList := self.ServedGuamiList
	self.ServedGuamiList = []models.Guami{*models.NewGuami(*models.NewPlmnIdNid("001", "01"), "cafe00")}
	t.Cleanup(func() { self.ServedGuamiList = servedGuamiList })
	ue := &context.AmfUe{
		GmmLog: zap.NewNop().Sugar(),
		NASLog: zap.NewNop().Sugar(),
		TxLog:  zap.NewNop().Sugar(),
		RanUe:  make(map[models.AccessType]*context.RanUe),
		AllowedNssai: map[models.AccessType][]models.AllowedSnssai{
			anType: {*models.NewAllowedSnssai(*models.NewSnssai(1))},
		},
		AccessAndMobilitySubscriptionData: models.NewAccessAndMobilitySubscriptionData(),
		AmPolicyAssociation:               &models.PolicyAssociation{},
		PlmnId:                            *models.NewPlmnId("001", "01"),
		OnGoing:                           make(map[models.AccessType]*context.OnGoingProcedureWithPrio),
		RegistrationArea:                  make(map[models.AccessType][]models.Tai),
		State:                             make(map[models.AccessType]*fsm.State),
		ReleaseCause:                      make(map[models.AccessType]*context.CauseAll),
		SubscriptionDataValid:             true,
		SecurityContextAvailable:          true,
		Pei:                               testPei,
		SubscribedNssai: []models.SubscribedSnssai{{
			SubscribedSnssai:  *models.NewSnssai(1),
			DefaultIndication: new(true),
		}},
	}
	ue.State[anType] = fsm.NewState(context.Registered)
	ue.State[models.ACCESSTYPE_NON_3_GPP_ACCESS] = fsm.NewState(context.Deregistered)
	ue.OnGoing[anType] = &context.OnGoingProcedureWithPrio{Procedure: context.OnGoingProcedureNothing}
	ue.NgKsi.SetKsi(1)
	ue.UESecurityCapability.SetLen(2)
	ue.AccessAndMobilitySubscriptionData.SetSubscribedUeAmbr(*models.NewAmbr("1 Gbps", "1 Gbps"))
	ue.Kgnb = make([]byte, 32)

	conn := &recordingConn{}
	ran := context.NewAmfRanDefault()
	ran.AnType = anType
	ran.Conn = conn
	ran.Log = zap.NewNop().Sugar()
	ranUe := &context.RanUe{
		AmfUe: ue, Ran: ran, Log: zap.NewNop().Sugar(),
		Tai: *models.NewTai(*models.NewPlmnId("001", "01"), "000001"),
	}
	ue.RanUe[anType] = ranUe
	ue.Tai = ranUe.Tai
	ue.Location.SetNrLocation(models.NrLocation{})

	smContext := context.NewSmContext(pendingPduSessionID)
	smContext.SetAccessType(anType)
	smContext.SetSnssai(*models.NewSnssai(1))
	ue.SmContextList.Store(pendingPduSessionID, smContext)

	content := models.NewN2InfoContent(*models.NewRefToBinaryData("n2"))
	content.SetNgapIeType(models.NGAPIETYPE_PDU_RES_SETUP_REQ)
	smInfo := models.NewN2SmInformation(pendingPduSessionID)
	smInfo.SetN2InfoContent(*content)
	smInfo.SetSNssai(*models.NewSnssai(1))
	container := models.NewN2InfoContainer(models.N2INFORMATIONCLASS_SM)
	container.SetSmInfo(*smInfo)
	data := models.NewN1N2MessageTransferReqData()
	data.SetN2InfoContainer(*container)
	if withRequestID {
		data.SetPduSessionId(pendingPduSessionID)
	}
	request := models.NewN1N2MessageTransferRequest()
	request.SetJsonData(*data)
	ue.N1N2Message = &context.N1N2Message{Request: *request, N2Info: []byte{0x00, 0x01}}
	return ue, conn
}

// A Mobile Terminated Services request delivers the pending setup once, also when the UE has
// uplink data for the same session and when the transfer named the session only in its SM
// information. A Data request does not deliver it, so there the session is reactivated.
func TestHandleServiceRequestSetsPendingSessionUpOnce(t *testing.T) {
	originalActivate := sendUpdateSmContextActivateUpCnxState
	originalAccept := sendServiceAcceptForServiceRequest
	t.Cleanup(func() {
		sendUpdateSmContextActivateUpCnxState = originalActivate
		sendServiceAcceptForServiceRequest = originalAccept
	})

	for name, tc := range map[string]struct {
		serviceType     uint8
		withRequestID   bool
		uplinkData      bool
		wantActivations int
	}{
		"mobile terminated":                            {nasMessage.ServiceTypeMobileTerminatedServices, true, false, 0},
		"mobile terminated with uplink data":           {nasMessage.ServiceTypeMobileTerminatedServices, true, true, 0},
		"mobile terminated, session in SM information": {nasMessage.ServiceTypeMobileTerminatedServices, false, true, 0},
		"data":                 {nasMessage.ServiceTypeData, true, true, 1},
		"high priority access": {nasMessage.ServiceTypeHighPriorityAccess, true, true, 1},
	} {
		t.Run(name, func(t *testing.T) {
			activations := 0
			sendUpdateSmContextActivateUpCnxState = func(ctxt.Context, *context.AmfUe, *context.SmContext, models.AccessType) (
				*models.UpdateSmContext200Response, *models.UpdateSmContext400Response, *models.ProblemDetails, error,
			) {
				activations++
				response := models.NewUpdateSmContext200Response()
				response.BinaryDataN2SmInformation = tempBinaryFile(t, "n2.bin", []byte{0x00, 0x01})
				return response, nil, nil, nil
			}
			var setups []int64
			sendServiceAcceptForServiceRequest = func(_ *context.AmfUe, _ models.AccessType, _ uint8,
				ctxList ngapType.PDUSessionResourceSetupListCxtReq, _ ngapType.PDUSessionResourceSetupListSUReq,
				_, _ *[16]bool, _, _ []uint8,
			) error {
				for _, item := range ctxList.List {
					setups = append(setups, item.PDUSessionID.Value)
				}
				return nil
			}

			ue, _ := pendingSetupUe(t, tc.withRequestID)
			serviceRequest := nasMessage.NewServiceRequest(0)
			serviceRequest.SetServiceTypeValue(tc.serviceType)
			if tc.uplinkData {
				status := nasType.NewUplinkDataStatus(nasMessage.ServiceRequestUplinkDataStatusType)
				status.SetLen(2)
				status.Buffer[0] = 1 << pendingPduSessionID
				serviceRequest.UplinkDataStatus = status
			}

			if err := HandleServiceRequest(t.Context(), ue, models.ACCESSTYPE__3_GPP_ACCESS, serviceRequest); err != nil {
				t.Fatalf("HandleServiceRequest error %v, want none", err)
			}
			if activations != tc.wantActivations {
				t.Errorf("%d user plane activations asked of the SMF, want %d", activations, tc.wantActivations)
			}
			if !slices.Equal(setups, []int64{int64(pendingPduSessionID)}) {
				t.Errorf("setup items for sessions %v, want one for %d", setups, pendingPduSessionID)
			}
			if ue.N1N2Message != nil {
				t.Error("the pending message was kept")
			}
		})
	}
}

// A configuration update queued next to the pending setup does not send the setup a second time.
func TestHandleServiceRequestSendsSetupOnceWithConfigurationUpdate(t *testing.T) {
	ue, conn := pendingSetupUe(t, true)
	ue.ConfigurationUpdateMessage = []byte{0x7e, 0x00, 0x54}
	serviceRequest := nasMessage.NewServiceRequest(0)
	serviceRequest.SetServiceTypeValue(nasMessage.ServiceTypeMobileTerminatedServices)

	if err := HandleServiceRequest(t.Context(), ue, models.ACCESSTYPE__3_GPP_ACCESS, serviceRequest); err != nil {
		t.Fatalf("HandleServiceRequest error %v, want none", err)
	}
	contextSetups, resourceSetups := sentSetups(t, conn)
	if !slices.Equal(contextSetups, []int64{int64(pendingPduSessionID)}) || len(resourceSetups) != 0 {
		t.Errorf("setup items for sessions %v in context setups and %v in resource setups, want one for %d in a context setup",
			contextSetups, resourceSetups, pendingPduSessionID)
	}
	if ue.ConfigurationUpdateMessage != nil {
		t.Error("the configuration update was kept")
	}
}

// sentSetups returns the sessions of the setup items written to conn, those of the Initial Context
// Setup Requests and those of the PDU Session Resource Setup Requests.
func sentSetups(t *testing.T, conn *recordingConn) (contextSetups, resourceSetups []int64) {
	t.Helper()
	for _, packet := range conn.written {
		pdu, err := ngap.Decoder(packet)
		if err != nil {
			t.Fatalf("decode NGAP message: %v", err)
		}
		if pdu.InitiatingMessage == nil {
			continue
		}
		if request := pdu.InitiatingMessage.Value.InitialContextSetup; request != nil {
			for _, ie := range request.ProtocolIEs.List {
				if list := ie.Value.PDUSessionResourceSetupListCxtReq; list != nil {
					for _, item := range list.List {
						contextSetups = append(contextSetups, item.PDUSessionID.Value)
					}
				}
			}
		}
		if request := pdu.InitiatingMessage.Value.PDUSessionResourceSetup; request != nil {
			for _, ie := range request.ProtocolIEs.List {
				if list := ie.Value.PDUSessionResourceSetupListSUReq; list != nil {
					for _, item := range list.List {
						resourceSetups = append(resourceSetups, item.PDUSessionID.Value)
					}
				}
			}
		}
	}
	return contextSetups, resourceSetups
}

// A registration update with an Allowed PDU session status delivers the pending setup once: in the
// message that carries the Registration Accept, whether or not the RAN asked for the UE context,
// also when the UE has uplink data for the same session, and not again on the next update. Without
// that IE it does not deliver the setup: the session is reactivated, which takes the setup's place.
func TestRegistrationUpdateDeliversPendingSetupOnce(t *testing.T) {
	originalConfig := factory.AmfConfig.Configuration
	factory.AmfConfig.Configuration = &factory.Configuration{}
	originalActivate := sendUpdateSmContextActivateUpCnxState
	t.Cleanup(func() {
		factory.AmfConfig.Configuration = originalConfig
		sendUpdateSmContextActivateUpCnxState = originalActivate
	})

	for name, tc := range map[string]struct {
		withRequestID    bool
		ueContextRequest bool
		uplinkData       bool
		allowedStatus    bool
		wantActivations  int
	}{
		"session in the request":                            {withRequestID: true, allowedStatus: true},
		"session in SM information":                         {allowedStatus: true},
		"session in SM information, UE context requested":   {ueContextRequest: true, allowedStatus: true},
		"uplink data":                                       {uplinkData: true, allowedStatus: true},
		"uplink data, UE context requested":                 {ueContextRequest: true, uplinkData: true, allowedStatus: true},
		"uplink data, no allowed status":                    {uplinkData: true, wantActivations: 1},
		"uplink data, no allowed status, context requested": {ueContextRequest: true, uplinkData: true, wantActivations: 1},
	} {
		t.Run(name, func(t *testing.T) {
			activations := 0
			sendUpdateSmContextActivateUpCnxState = func(ctxt.Context, *context.AmfUe, *context.SmContext, models.AccessType) (
				*models.UpdateSmContext200Response, *models.UpdateSmContext400Response, *models.ProblemDetails, error,
			) {
				activations++
				response := models.NewUpdateSmContext200Response()
				response.BinaryDataN2SmInformation = tempBinaryFile(t, "n2.bin", []byte{0x00, 0x01})
				return response, nil, nil, nil
			}

			ue, conn := pendingSetupUe(t, tc.withRequestID)
			ue.GetRanUe(models.ACCESSTYPE__3_GPP_ACCESS).UeContextRequest = tc.ueContextRequest
			capability := nasType.NewCapability5GMM(nasMessage.RegistrationRequestCapability5GMMType)
			capability.SetLen(13)
			ue.RegistrationRequest = &nasMessage.RegistrationRequest{Capability5GMM: capability}
			if tc.allowedStatus {
				allowed := nasType.NewAllowedPDUSessionStatus(nasMessage.RegistrationRequestAllowedPDUSessionStatusType)
				allowed.SetLen(2)
				ue.RegistrationRequest.AllowedPDUSessionStatus = allowed
			}
			if tc.uplinkData {
				status := nasType.NewUplinkDataStatus(nasMessage.RegistrationRequestUplinkDataStatusType)
				status.SetLen(2)
				status.Buffer[0] = 1 << pendingPduSessionID
				ue.RegistrationRequest.UplinkDataStatus = status
			}

			if err := HandleMobilityAndPeriodicRegistrationUpdating(t.Context(), ue, models.ACCESSTYPE__3_GPP_ACCESS); err != nil {
				t.Fatalf("registration update error %v, want none", err)
			}
			if activations != tc.wantActivations {
				t.Errorf("%d user plane activations asked of the SMF, want %d", activations, tc.wantActivations)
			}
			contextSetups, resourceSetups := sentSetups(t, conn)
			got, other := resourceSetups, contextSetups
			if tc.ueContextRequest {
				got, other = contextSetups, resourceSetups
			}
			if !slices.Equal(got, []int64{int64(pendingPduSessionID)}) || len(other) != 0 {
				t.Errorf("setup items for sessions %v in context setups and %v in resource setups, want one for %d (context setup: %t)",
					contextSetups, resourceSetups, pendingPduSessionID, tc.ueContextRequest)
			}
			if ue.N1N2Message != nil {
				t.Error("the pending message was kept")
			}

			// The next update has nothing left to deliver.
			conn.written = nil
			if !tc.allowedStatus {
				allowPendingSession(ue)
			}
			ue.RegistrationRequest.UplinkDataStatus = nil
			if err := HandleMobilityAndPeriodicRegistrationUpdating(t.Context(), ue, models.ACCESSTYPE__3_GPP_ACCESS); err != nil {
				t.Fatalf("second registration update error %v, want none", err)
			}
			if contextSetups, resourceSetups := sentSetups(t, conn); len(contextSetups)+len(resourceSetups) != 0 {
				t.Errorf("the second update set up sessions %v and %v again", contextSetups, resourceSetups)
			}
		})
	}
}

// A pending setup for a non-3GPP access session the UE allows on 3GPP access is delivered with the
// N2 information the SMF answers the access change with, in the message that carries the
// Registration Accept, and once.
func TestRegistrationUpdateMovesPendingNon3GppSessionOnce(t *testing.T) {
	originalConfig := factory.AmfConfig.Configuration
	factory.AmfConfig.Configuration = &factory.Configuration{}
	originalChange := sendUpdateSmContextChangeAccessType
	t.Cleanup(func() {
		factory.AmfConfig.Configuration = originalConfig
		sendUpdateSmContextChangeAccessType = originalChange
	})

	for name, ueContextRequest := range map[string]bool{
		"UE context requested":     true,
		"UE context not requested": false,
	} {
		t.Run(name, func(t *testing.T) {
			sendUpdateSmContextChangeAccessType = func(ctxt.Context, *context.AmfUe, *context.SmContext, bool) (
				*models.UpdateSmContext200Response, *models.UpdateSmContext400Response, *models.ProblemDetails, error,
			) {
				data := models.NewSmContextUpdatedData()
				data.SetN2SmInfoType(models.N2SMINFOTYPE_PDU_RES_SETUP_REQ)
				response := models.NewUpdateSmContext200Response()
				response.SetJsonData(*data)
				response.BinaryDataN2SmInformation = tempBinaryFile(t, "n2.bin", []byte{0x00, 0x01})
				return response, nil, nil, nil
			}

			ue, conn := pendingSetupUe(t, false)
			ue.GetRanUe(models.ACCESSTYPE__3_GPP_ACCESS).UeContextRequest = ueContextRequest
			smContext, _ := ue.SmContextFindByPDUSessionID(pendingPduSessionID)
			smContext.SetAccessType(models.ACCESSTYPE_NON_3_GPP_ACCESS)
			capability := nasType.NewCapability5GMM(nasMessage.RegistrationRequestCapability5GMMType)
			capability.SetLen(13)
			allowed := nasType.NewAllowedPDUSessionStatus(nasMessage.RegistrationRequestAllowedPDUSessionStatusType)
			allowed.SetLen(2)
			allowed.Buffer[0] = 1 << pendingPduSessionID
			ue.RegistrationRequest = &nasMessage.RegistrationRequest{Capability5GMM: capability, AllowedPDUSessionStatus: allowed}

			if err := HandleMobilityAndPeriodicRegistrationUpdating(t.Context(), ue, models.ACCESSTYPE__3_GPP_ACCESS); err != nil {
				t.Fatalf("registration update error %v, want none", err)
			}
			contextSetups, resourceSetups := sentSetups(t, conn)
			got, other := resourceSetups, contextSetups
			if ueContextRequest {
				got, other = contextSetups, resourceSetups
			}
			if !slices.Equal(got, []int64{int64(pendingPduSessionID)}) || len(other) != 0 {
				t.Errorf("setup items for sessions %v in context setups and %v in resource setups, want one for %d (context setup: %t)",
					contextSetups, resourceSetups, pendingPduSessionID, ueContextRequest)
			}
			if ue.N1N2Message != nil {
				t.Error("the pending message was kept")
			}
		})
	}
}

// deliveryFailures are the ways an accept, and the pending setup with it, can fail to reach the RAN.
// Each breaks the UE or its connection and returns the function that repairs it.
var deliveryFailures = map[string]func(ue *context.AmfUe, conn *recordingConn) func(){
	"accept not built": func(ue *context.AmfUe, _ *recordingConn) func() {
		// A restriction with no area cannot be encoded as a service area list.
		restriction := models.NewServiceAreaRestriction()
		restriction.SetRestrictionType(models.RESTRICTIONTYPE_NOT_ALLOWED_AREAS)
		ue.AmPolicyAssociation.SetServAreaRes(*restriction)
		return func() { ue.AmPolicyAssociation = &models.PolicyAssociation{} }
	},
	"not written to the RAN": func(_ *context.AmfUe, conn *recordingConn) func() {
		conn.failWrites = 1
		return func() {}
	},
}

// allowPendingSession makes the UE's registration request one that has the pending message delivered.
func allowPendingSession(ue *context.AmfUe) {
	capability := nasType.NewCapability5GMM(nasMessage.RegistrationRequestCapability5GMMType)
	capability.SetLen(13)
	allowed := nasType.NewAllowedPDUSessionStatus(nasMessage.RegistrationRequestAllowedPDUSessionStatusType)
	allowed.SetLen(2)
	allowed.Buffer[0] = 1 << pendingPduSessionID
	ue.RegistrationRequest = &nasMessage.RegistrationRequest{Capability5GMM: capability, AllowedPDUSessionStatus: allowed}
}

// A pending setup that did not reach the RAN with the Registration Accept stays pending, and the
// next registration update delivers it.
func TestRegistrationUpdateKeepsPendingSetupUntilSent(t *testing.T) {
	originalConfig := factory.AmfConfig.Configuration
	factory.AmfConfig.Configuration = &factory.Configuration{}
	t.Cleanup(func() { factory.AmfConfig.Configuration = originalConfig })

	for name, fail := range deliveryFailures {
		for _, ueContextRequest := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, UE context requested %t", name, ueContextRequest), func(t *testing.T) {
				ue, conn := pendingSetupUe(t, false)
				ue.GetRanUe(models.ACCESSTYPE__3_GPP_ACCESS).UeContextRequest = ueContextRequest
				allowPendingSession(ue)

				repair := fail(ue, conn)
				// The update fails if it cannot build the accept itself; SendRegistrationAccept, which
				// it uses when the UE context was requested, only logs that.
				wantErr := name == "accept not built" && !ueContextRequest
				if err := HandleMobilityAndPeriodicRegistrationUpdating(t.Context(), ue, models.ACCESSTYPE__3_GPP_ACCESS); (err != nil) != wantErr {
					t.Errorf("registration update error %v, want one: %t", err, wantErr)
				}
				if len(conn.written) != 0 {
					t.Errorf("%d messages sent without the accept", len(conn.written))
				}
				if ue.N1N2Message == nil {
					t.Fatal("the pending message was dropped without being delivered")
				}

				repair()
				if err := HandleMobilityAndPeriodicRegistrationUpdating(t.Context(), ue, models.ACCESSTYPE__3_GPP_ACCESS); err != nil {
					t.Fatalf("second registration update error %v, want none", err)
				}
				contextSetups, resourceSetups := sentSetups(t, conn)
				if got := slices.Concat(contextSetups, resourceSetups); !slices.Equal(got, []int64{int64(pendingPduSessionID)}) {
					t.Errorf("setup items for sessions %v, want one for %d", got, pendingPduSessionID)
				}
				if ue.N1N2Message != nil {
					t.Error("the pending message was kept after its delivery")
				}
			})
		}
	}
}

// A pending N1 message is not sent, and stays pending, if the Registration Accept it follows was
// not sent.
func TestRegistrationUpdateKeepsPendingN1MessageUntilAccept(t *testing.T) {
	originalConfig := factory.AmfConfig.Configuration
	factory.AmfConfig.Configuration = &factory.Configuration{}
	t.Cleanup(func() { factory.AmfConfig.Configuration = originalConfig })

	ue, conn := pendingSetupUe(t, false)
	ue.N1N2Message = pendingSms()
	allowPendingSession(ue)

	repair := deliveryFailures["accept not built"](ue, conn)
	if err := HandleMobilityAndPeriodicRegistrationUpdating(t.Context(), ue, models.ACCESSTYPE__3_GPP_ACCESS); err != nil {
		t.Fatalf("registration update error %v, want none", err)
	}
	if len(conn.written) != 0 || ue.N1N2Message == nil {
		t.Fatalf("%d messages sent without the accept, message kept %t; want none and kept",
			len(conn.written), ue.N1N2Message != nil)
	}

	repair()
	if err := HandleMobilityAndPeriodicRegistrationUpdating(t.Context(), ue, models.ACCESSTYPE__3_GPP_ACCESS); err != nil {
		t.Fatalf("second registration update error %v, want none", err)
	}
	if len(conn.written) != 2 || ue.N1N2Message != nil {
		t.Errorf("%d messages sent, message kept %t; want the accept and the N1 message, and not kept",
			len(conn.written), ue.N1N2Message != nil)
	}
}

// The same for a Mobile Terminated Services request and its Service Accept.
func TestHandleServiceRequestKeepsPendingSetupUntilSent(t *testing.T) {
	ue, conn := pendingSetupUe(t, true)
	serviceRequest := nasMessage.NewServiceRequest(0)
	serviceRequest.SetServiceTypeValue(nasMessage.ServiceTypeMobileTerminatedServices)

	conn.failWrites = 1
	if err := HandleServiceRequest(t.Context(), ue, models.ACCESSTYPE__3_GPP_ACCESS, serviceRequest); err == nil {
		t.Error("no error for a Service Accept that was not sent")
	}
	if ue.N1N2Message == nil {
		t.Fatal("the pending message was dropped without being delivered")
	}

	if err := HandleServiceRequest(t.Context(), ue, models.ACCESSTYPE__3_GPP_ACCESS, serviceRequest); err != nil {
		t.Fatalf("second service request error %v, want none", err)
	}
	contextSetups, _ := sentSetups(t, conn)
	if !slices.Equal(contextSetups, []int64{int64(pendingPduSessionID)}) || ue.N1N2Message != nil {
		t.Errorf("setup items for sessions %v, message kept %t; want one for %d and not kept",
			contextSetups, ue.N1N2Message != nil, pendingPduSessionID)
	}
}

// When a pending setup for a non-3GPP access session could not be sent, what stays pending is the
// setup the SMF answered the access change with, and no N1 message.
func TestRegistrationUpdateKeepsSmfSetupAfterAccessChange(t *testing.T) {
	originalConfig := factory.AmfConfig.Configuration
	factory.AmfConfig.Configuration = &factory.Configuration{}
	originalChange := sendUpdateSmContextChangeAccessType
	t.Cleanup(func() {
		factory.AmfConfig.Configuration = originalConfig
		sendUpdateSmContextChangeAccessType = originalChange
	})
	answer := []byte{0x0a, 0x0b}
	sendUpdateSmContextChangeAccessType = func(ctxt.Context, *context.AmfUe, *context.SmContext, bool) (
		*models.UpdateSmContext200Response, *models.UpdateSmContext400Response, *models.ProblemDetails, error,
	) {
		data := models.NewSmContextUpdatedData()
		data.SetN2SmInfoType(models.N2SMINFOTYPE_PDU_RES_SETUP_REQ)
		response := models.NewUpdateSmContext200Response()
		response.SetJsonData(*data)
		response.BinaryDataN2SmInformation = tempBinaryFile(t, "n2.bin", answer)
		return response, nil, nil, nil
	}

	ue, conn := pendingSetupUe(t, false)
	smContext, _ := ue.SmContextFindByPDUSessionID(pendingPduSessionID)
	smContext.SetAccessType(models.ACCESSTYPE_NON_3_GPP_ACCESS)
	data, _ := ue.N1N2Message.Request.GetJsonDataOk()
	data.SetN1MessageContainer(*models.NewN1MessageContainer(models.N1MESSAGECLASS_SM, *models.NewRefToBinaryData("n1")))
	ue.N1N2Message.N1Msg = []byte{0x01}
	allowPendingSession(ue)

	conn.failWrites = 1
	if err := HandleMobilityAndPeriodicRegistrationUpdating(t.Context(), ue, models.ACCESSTYPE__3_GPP_ACCESS); err != nil {
		t.Fatalf("registration update error %v, want none", err)
	}
	if ue.N1N2Message == nil {
		t.Fatal("the pending message was dropped without being delivered")
	}
	n1Msg, n2Info, err := ue.N1N2Message.Payloads()
	if err != nil || n1Msg != nil || !slices.Equal(n2Info, answer) {
		t.Errorf("pending payloads N1 %x, N2 %x, error %v; want no N1, the SMF's N2 %x and no error",
			n1Msg, n2Info, err, answer)
	}
}

// When the first Registration Accept could not be sent, T3550's retransmission of it delivers what
// went with it, on the UE's event channel, and only then is the pending message cleared. A session
// the update reactivated instead of delivering its message is retransmitted too, and its message kept.
func TestT3550DeliversPendingMessageWithUnsentAccept(t *testing.T) {
	originalConfig := factory.AmfConfig.Configuration
	factory.AmfConfig.Configuration = &factory.Configuration{}
	self := context.AMF_Self()
	originalT3550 := self.T3550Cfg
	originalActivate := sendUpdateSmContextActivateUpCnxState
	sendUpdateSmContextActivateUpCnxState = func(ctxt.Context, *context.AmfUe, *context.SmContext, models.AccessType) (
		*models.UpdateSmContext200Response, *models.UpdateSmContext400Response, *models.ProblemDetails, error,
	) {
		return models.NewUpdateSmContext200Response(), nil, nil, nil
	}
	self.T3550Cfg = factory.TimerValue{Enable: true, ExpireTime: 6 * time.Second, MaxRetryTimes: 4}
	t.Cleanup(func() {
		factory.AmfConfig.Configuration = originalConfig
		self.T3550Cfg = originalT3550
		sendUpdateSmContextActivateUpCnxState = originalActivate
	})

	const reactivated = pendingPduSessionID + 1
	for name, tc := range map[string]struct {
		n1Only, noAllowedStatus, earlierSetup bool
		wantSetups                            []int64
		wantMessages                          int
		wantKept                              bool
	}{
		"pending setup": {
			wantSetups: []int64{int64(reactivated), int64(pendingPduSessionID)}, wantMessages: 1,
		},
		"pending setup, RAN answered an earlier context setup": {
			earlierSetup: true, wantSetups: []int64{int64(reactivated), int64(pendingPduSessionID)}, wantMessages: 1,
		},
		"pending N1 message": {
			n1Only: true, wantSetups: []int64{int64(pendingPduSessionID), int64(reactivated)}, wantMessages: 2,
		},
		"pending session reactivated": {
			noAllowedStatus: true, wantSetups: []int64{int64(pendingPduSessionID), int64(reactivated)},
			wantMessages: 1, wantKept: true,
		},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ue, conn := pendingSetupUe(t, false)
				ue.TxLog = zap.NewNop().Sugar()
				ranUe := ue.GetRanUe(models.ACCESSTYPE__3_GPP_ACCESS)
				ranUe.UeContextRequest = true
				ranUe.RecvdInitialContextSetupResponse = tc.earlierSetup
				if tc.n1Only {
					ue.N1N2Message = pendingSms()
				}
				allowPendingSession(ue)
				if tc.noAllowedStatus {
					ue.RegistrationRequest.AllowedPDUSessionStatus = nil
				}
				smContext := context.NewSmContext(reactivated)
				smContext.SetAccessType(models.ACCESSTYPE__3_GPP_ACCESS)
				smContext.SetSnssai(*models.NewSnssai(1))
				ue.SmContextList.Store(reactivated, smContext)
				status := nasType.NewUplinkDataStatus(nasMessage.RegistrationRequestUplinkDataStatusType)
				status.SetLen(2)
				status.Buffer[0] = 1<<pendingPduSessionID | 1<<reactivated
				ue.RegistrationRequest.UplinkDataStatus = status

				// The UE's NAS messages and T3550 run on its event channel, so the test does too.
				onChannel := func(fn func()) {
					ue.RunSerialized(fn)
					synctest.Wait()
				}
				conn.failWrites = 1
				onChannel(func() {
					if err := HandleMobilityAndPeriodicRegistrationUpdating(t.Context(), ue, models.ACCESSTYPE__3_GPP_ACCESS); err != nil {
						t.Errorf("registration update error %v, want none", err)
					}
					if ue.N1N2Message == nil {
						t.Error("the pending message was dropped before it was sent")
					}
				})

				time.Sleep(7 * time.Second)
				onChannel(func() {
					if len(conn.written) != tc.wantMessages {
						t.Errorf("%d messages sent, want %d", len(conn.written), tc.wantMessages)
					}
					if contextSetups, _ := sentSetups(t, conn); !slices.Equal(contextSetups, tc.wantSetups) {
						t.Errorf("the retransmission sets up sessions %v, want %v", contextSetups, tc.wantSetups)
					}
					if kept := ue.N1N2Message != nil; kept != tc.wantKept {
						t.Errorf("pending message kept %t, want %t", kept, tc.wantKept)
					}
					// Once the RAN has answered, a retransmission carries the accept alone.
					conn.written = nil
					ranUe.RecvdInitialContextSetupResponse = true
				})

				time.Sleep(6 * time.Second)
				onChannel(func() {
					ue.T3550.Stop()
					if contextSetups, _ := sentSetups(t, conn); len(conn.written) != 1 || len(contextSetups) != 0 {
						t.Errorf("%d messages with setups for %v sent, want the accept alone", len(conn.written), contextSetups)
					}
				})
				ue.EventChannel.Event <- "quit"
			})
		})
	}
}

// When the Registration Accept is sent but the pending N1 message after it is not, the message is sent
// again with the next retransmission of the accept, whether or not that still carries the accept's
// setups, or once the UE has answered the accept, which stops T3550.
func TestPendingN1MessageIsRetriedAfterSentAccept(t *testing.T) {
	originalConfig := factory.AmfConfig.Configuration
	factory.AmfConfig.Configuration = &factory.Configuration{KafkaInfo: factory.KafkaInfo{EnableKafka: new(false)}}
	self := context.AMF_Self()
	originalT3550 := self.T3550Cfg
	originalActivate, originalSend := sendUpdateSmContextActivateUpCnxState, sendPendingDLNASTransport
	sendUpdateSmContextActivateUpCnxState = func(ctxt.Context, *context.AmfUe, *context.SmContext, models.AccessType) (
		*models.UpdateSmContext200Response, *models.UpdateSmContext400Response, *models.ProblemDetails, error,
	) {
		return models.NewUpdateSmContext200Response(), nil, nil, nil
	}
	self.T3550Cfg = factory.TimerValue{Enable: true, ExpireTime: 6 * time.Second, MaxRetryTimes: 4}
	t.Cleanup(func() {
		factory.AmfConfig.Configuration = originalConfig
		self.T3550Cfg = originalT3550
		sendUpdateSmContextActivateUpCnxState, sendPendingDLNASTransport = originalActivate, originalSend
	})

	for name, tc := range map[string]struct{ ranAnswers, ueAnswers bool }{
		"retransmitted accept":                     {},
		"retransmitted accept, RAN answered":       {ranAnswers: true},
		"registration complete before T3550 fires": {ranAnswers: true, ueAnswers: true},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ue, conn := pendingSetupUe(t, false)
				ue.TxLog = zap.NewNop().Sugar()
				ue.State[models.ACCESSTYPE__3_GPP_ACCESS] = fsm.NewState(context.ContextSetup)
				ranUe := ue.GetRanUe(models.ACCESSTYPE__3_GPP_ACCESS)
				ranUe.UeContextRequest = true
				ue.N1N2Message = pendingSms()
				allowPendingSession(ue)
				status := nasType.NewUplinkDataStatus(nasMessage.RegistrationRequestUplinkDataStatusType)
				status.SetLen(2)
				status.Buffer[0] = 1 << pendingPduSessionID
				ue.RegistrationRequest.UplinkDataStatus = status

				attempts, delivered, afterDelivery := 0, 0, 0
				sendPendingDLNASTransport = func(ranUe *context.RanUe, anType models.AccessType, containerType uint8, payload []byte,
					pduSessionID int32, cause uint8, backOffTimerUnit *uint8, backOffTimer uint8,
				) bool {
					attempts++
					if attempts == 1 {
						conn.failWrites = 1
					}
					sent := originalSend(ranUe, anType, containerType, payload, pduSessionID, cause, backOffTimerUnit, backOffTimer)
					if sent {
						delivered++
						afterDelivery = len(conn.written)
					}
					return sent
				}

				onChannel := func(fn func()) {
					ue.RunSerialized(fn)
					synctest.Wait()
				}
				onChannel(func() {
					if err := HandleMobilityAndPeriodicRegistrationUpdating(t.Context(), ue, models.ACCESSTYPE__3_GPP_ACCESS); err != nil {
						t.Errorf("registration update error %v, want none", err)
					}
					if attempts != 1 || delivered != 0 || ue.N1N2Message == nil {
						t.Errorf("%d attempts, %d delivered, message kept %t; want one failed attempt and the message kept",
							attempts, delivered, ue.N1N2Message != nil)
					}
					ranUe.RecvdInitialContextSetupResponse = tc.ranAnswers
					if tc.ueAnswers {
						// Without uplink data or a follow-on request, the UE is released next.
						ue.RegistrationRequest.UplinkDataStatus = nil
						if err := HandleRegistrationComplete(t.Context(), ue, models.ACCESSTYPE__3_GPP_ACCESS, nil); err != nil {
							t.Errorf("registration complete error %v, want none", err)
						}
						if len(conn.written) != afterDelivery+1 {
							t.Errorf("%d messages sent after the N1 message, want the UE context release only",
								len(conn.written)-afterDelivery)
						}
					}
				})

				// Long enough for two retransmissions: the second must not deliver the message again.
				time.Sleep(13 * time.Second)
				onChannel(func() {
					if ue.T3550 != nil {
						ue.T3550.Stop()
					}
					if attempts != 2 || delivered != 1 || ue.N1N2Message != nil {
						t.Errorf("%d attempts, %d delivered, message kept %t; want the second to deliver it",
							attempts, delivered, ue.N1N2Message != nil)
					}
				})
				ue.EventChannel.Event <- "quit"
			})
		})
	}
}

// pendingSms is a pending message with an N1 message only.
func pendingSms() *context.N1N2Message {
	data := models.NewN1N2MessageTransferReqData()
	data.SetN1MessageContainer(*models.NewN1MessageContainer(models.N1MESSAGECLASS_SMS, *models.NewRefToBinaryData("n1")))
	request := models.NewN1N2MessageTransferRequest()
	request.SetJsonData(*data)
	return &context.N1N2Message{Request: *request, N1Msg: []byte{0x01}}
}

// deliverPending sends the request that has ue's pending message delivered: a registration update or
// a Mobile Terminated Services request, whose UE allows the pending session on 3GPP access or not.
var deliverPending = map[string]func(t *testing.T, ue *context.AmfUe, allow bool) error{
	"registration update": func(t *testing.T, ue *context.AmfUe, allow bool) error {
		allowPendingSession(ue)
		if !allow {
			ue.RegistrationRequest.AllowedPDUSessionStatus.Buffer[0] = 0
		}
		return HandleMobilityAndPeriodicRegistrationUpdating(t.Context(), ue, models.ACCESSTYPE__3_GPP_ACCESS)
	},
	"service request": func(t *testing.T, ue *context.AmfUe, allow bool) error {
		serviceRequest := nasMessage.NewServiceRequest(0)
		serviceRequest.SetServiceTypeValue(nasMessage.ServiceTypeMobileTerminatedServices)
		allowed := nasType.NewAllowedPDUSessionStatus(nasMessage.ServiceRequestAllowedPDUSessionStatusType)
		allowed.SetLen(2)
		if allow {
			allowed.Buffer[0] = 1 << pendingPduSessionID
		}
		serviceRequest.AllowedPDUSessionStatus = allowed
		return HandleServiceRequest(t.Context(), ue, models.ACCESSTYPE__3_GPP_ACCESS, serviceRequest)
	},
}

// Once the SMF has moved the session to 3GPP access, the setup queued for its old access is not
// delivered, now or on a retry, if the SMF's answer has no usable setup in its place.
func TestPendingSetupIsDroppedWithoutSmfReplacement(t *testing.T) {
	originalConfig := factory.AmfConfig.Configuration
	factory.AmfConfig.Configuration = &factory.Configuration{}
	originalChange := sendUpdateSmContextChangeAccessType
	t.Cleanup(func() {
		factory.AmfConfig.Configuration = originalConfig
		sendUpdateSmContextChangeAccessType = originalChange
	})

	for request, deliver := range deliverPending {
		for answer, prepare := range map[string]func(t *testing.T, response *models.UpdateSmContext200Response){
			"empty setup": func(t *testing.T, response *models.UpdateSmContext200Response) {
				response.BinaryDataN2SmInformation = tempBinaryFile(t, "n2.bin", nil)
			},
			"unreadable setup": func(t *testing.T, response *models.UpdateSmContext200Response) {
				file := tempBinaryFile(t, "n2.bin", []byte{0x01})
				if err := errors.Join((*file).Close(), os.Remove((*file).Name())); err != nil {
					t.Fatal(err)
				}
				response.BinaryDataN2SmInformation = file
			},
			"missing setup": func(*testing.T, *models.UpdateSmContext200Response) {},
			"no setup asked for": func(_ *testing.T, response *models.UpdateSmContext200Response) {
				response.SetJsonData(*models.NewSmContextUpdatedData())
			},
		} {
			t.Run(request+", "+answer, func(t *testing.T) {
				sendUpdateSmContextChangeAccessType = func(ctxt.Context, *context.AmfUe, *context.SmContext, bool) (
					*models.UpdateSmContext200Response, *models.UpdateSmContext400Response, *models.ProblemDetails, error,
				) {
					data := models.NewSmContextUpdatedData()
					data.SetN2SmInfoType(models.N2SMINFOTYPE_PDU_RES_SETUP_REQ)
					response := models.NewUpdateSmContext200Response()
					response.SetJsonData(*data)
					prepare(t, response)
					return response, nil, nil, nil
				}
				ue, conn := pendingSetupUe(t, false)
				smContext, _ := ue.SmContextFindByPDUSessionID(pendingPduSessionID)
				smContext.SetAccessType(models.ACCESSTYPE_NON_3_GPP_ACCESS)

				conn.failWrites = 1
				if err := deliver(t, ue, true); err != nil && !errors.Is(err, errServiceAcceptNotSent) {
					t.Fatalf("first request error %v", err)
				}
				if ue.N1N2Message != nil {
					t.Error("the setup queued for the old access is still pending")
				}
				if err := deliver(t, ue, true); err != nil {
					t.Fatalf("second request error %v, want none", err)
				}
				contextSetups, resourceSetups := sentSetups(t, conn)
				if got := slices.Concat(contextSetups, resourceSetups); len(got) != 0 {
					t.Errorf("setup items for sessions %v, want none", got)
				}
			})
		}
	}
}

// An SMF setup that cannot be used is answered to the UE as a failed reactivation, and one the SMF
// did not ask for is not.
func TestUnusableSmfSetupIsReportedToTheUe(t *testing.T) {
	originalChange := sendUpdateSmContextChangeAccessType
	originalAccept := sendServiceAcceptForServiceRequest
	t.Cleanup(func() {
		sendUpdateSmContextChangeAccessType = originalChange
		sendServiceAcceptForServiceRequest = originalAccept
	})

	for name, setupAsked := range map[string]bool{"setup without content": true, "no setup asked for": false} {
		t.Run(name, func(t *testing.T) {
			sendUpdateSmContextChangeAccessType = func(ctxt.Context, *context.AmfUe, *context.SmContext, bool) (
				*models.UpdateSmContext200Response, *models.UpdateSmContext400Response, *models.ProblemDetails, error,
			) {
				data := models.NewSmContextUpdatedData()
				if setupAsked {
					data.SetN2SmInfoType(models.N2SMINFOTYPE_PDU_RES_SETUP_REQ)
				}
				response := models.NewUpdateSmContext200Response()
				response.SetJsonData(*data)
				return response, nil, nil, nil
			}
			var failed []uint8
			var result [16]bool
			sendServiceAcceptForServiceRequest = func(_ *context.AmfUe, _ models.AccessType, _ uint8,
				_ ngapType.PDUSessionResourceSetupListCxtReq, _ ngapType.PDUSessionResourceSetupListSUReq,
				_, reactivationResult *[16]bool, errPduSessionId, _ []uint8,
			) error {
				failed, result = errPduSessionId, *reactivationResult
				return nil
			}

			ue, _ := pendingSetupUe(t, false)
			smContext, _ := ue.SmContextFindByPDUSessionID(pendingPduSessionID)
			smContext.SetAccessType(models.ACCESSTYPE_NON_3_GPP_ACCESS)
			if err := deliverPending["service request"](t, ue, true); err != nil {
				t.Fatalf("service request error %v, want none", err)
			}
			if got := slices.Contains(failed, uint8(pendingPduSessionID)); got != setupAsked || result[pendingPduSessionID] != setupAsked {
				t.Errorf("failed sessions %v, reactivation result %t; want session %d failed: %t",
					failed, result[pendingPduSessionID], pendingPduSessionID, setupAsked)
			}
		})
	}
}

// A pending message whose payloads are still in files, which the first attempt removes, can be
// delivered by the next one.
func TestFileBackedPendingSetupIsDeliveredOnRetry(t *testing.T) {
	originalConfig := factory.AmfConfig.Configuration
	factory.AmfConfig.Configuration = &factory.Configuration{}
	t.Cleanup(func() { factory.AmfConfig.Configuration = originalConfig })

	for request, deliver := range deliverPending {
		t.Run(request, func(t *testing.T) {
			ue, conn := pendingSetupUe(t, false)
			data, _ := ue.N1N2Message.Request.GetJsonDataOk()
			data.SetN1MessageContainer(*models.NewN1MessageContainer(models.N1MESSAGECLASS_SM, *models.NewRefToBinaryData("n1")))
			ue.N1N2Message.N2Info = nil
			ue.N1N2Message.Request.BinaryDataN1Message = tempBinaryFile(t, "n1.bin", []byte{0x01})
			ue.N1N2Message.Request.BinaryDataN2Information = tempBinaryFile(t, "n2.bin", []byte{0x00, 0x01})

			conn.failWrites = 1
			if err := deliver(t, ue, true); err != nil && !errors.Is(err, errServiceAcceptNotSent) {
				t.Fatalf("first request error %v", err)
			}
			if err := deliver(t, ue, true); err != nil {
				t.Fatalf("second request error %v, want none", err)
			}
			contextSetups, resourceSetups := sentSetups(t, conn)
			if got := slices.Concat(contextSetups, resourceSetups); !slices.Equal(got, []int64{int64(pendingPduSessionID)}) {
				t.Errorf("setup items for sessions %v, want one for %d", got, pendingPduSessionID)
			}
			if ue.N1N2Message != nil {
				t.Error("the pending message was kept after its delivery")
			}
		})
	}
}

// A pending N1 message that could not be sent after the accept stays pending, and the next request
// delivers it.
func TestPendingN1MessageIsKeptUntilSent(t *testing.T) {
	originalConfig := factory.AmfConfig.Configuration
	factory.AmfConfig.Configuration = &factory.Configuration{}
	originalSend := sendPendingDLNASTransport
	t.Cleanup(func() {
		factory.AmfConfig.Configuration = originalConfig
		sendPendingDLNASTransport = originalSend
	})

	for request, deliver := range deliverPending {
		t.Run(request, func(t *testing.T) {
			ue, _ := pendingSetupUe(t, false)
			ue.N1N2Message = pendingSms()

			for _, sent := range []bool{false, true} {
				attempts := 0
				sendPendingDLNASTransport = func(_ *context.RanUe, _ models.AccessType, _ uint8, _ []byte, _ int32, _ uint8, _ *uint8, _ uint8) bool {
					attempts++
					return sent
				}
				if err := deliver(t, ue, true); err != nil {
					t.Fatalf("request error %v, want none", err)
				}
				if attempts != 1 {
					t.Errorf("the N1 message was handed over %d times, want 1", attempts)
				}
				if kept := ue.N1N2Message != nil; kept == sent {
					t.Errorf("sent %t, message kept %t", sent, kept)
				}
			}
		})
	}
}

// When the UE does not allow the pending session on 3GPP access, the message stays pending until its
// sender has been told, so a later request notifies again. With no one to tell it is dropped.
func TestPendingMessageIsKeptUntilFailureIsNotified(t *testing.T) {
	originalConfig := factory.AmfConfig.Configuration
	factory.AmfConfig.Configuration = &factory.Configuration{}
	t.Cleanup(func() { factory.AmfConfig.Configuration = originalConfig })

	for request, deliver := range deliverPending {
		for _, withURI := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s, notification URI %t", request, withURI), func(t *testing.T) {
				var notifications atomic.Int32
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
					if notifications.Add(1) == 1 {
						w.WriteHeader(http.StatusInternalServerError)
						return
					}
					w.WriteHeader(http.StatusNoContent)
				}))
				defer server.Close()

				ue, conn := pendingSetupUe(t, false)
				smContext, _ := ue.SmContextFindByPDUSessionID(pendingPduSessionID)
				smContext.SetAccessType(models.ACCESSTYPE_NON_3_GPP_ACCESS)
				ue.N1N2Message.Status = models.N1N2MESSAGETRANSFERCAUSE_ATTEMPTING_TO_REACH_UE
				wantNotifications := int32(0)
				if withURI {
					data, _ := ue.N1N2Message.Request.GetJsonDataOk()
					data.SetN1n2FailureTxfNotifURI(server.URL)
					wantNotifications = 2
				}

				if err := deliver(t, ue, false); err != nil {
					t.Fatalf("first request error %v, want none", err)
				}
				awaitNotification(t, ue)
				if kept := ue.N1N2Message != nil; kept != withURI {
					t.Errorf("message kept %t after the first request, want %t", kept, withURI)
				}
				// Allowed now, but the transfer has been given up: its sender is told, not the UE set up.
				if err := deliver(t, ue, true); err != nil {
					t.Fatalf("second request error %v, want none", err)
				}
				awaitNotification(t, ue)
				if ue.N1N2Message != nil {
					t.Error("the message was kept after its sender was notified")
				}
				if got := notifications.Load(); got != wantNotifications {
					t.Errorf("%d notifications sent, want %d", got, wantNotifications)
				}
				contextSetups, resourceSetups := sentSetups(t, conn)
				if got := slices.Concat(contextSetups, resourceSetups); len(got) != 0 {
					t.Errorf("setup items for sessions %v, want none", got)
				}
			})
		}
	}
}

// When the SMF does not accept the change of the pending session to 3GPP access, the session stays on
// its old access and the message pending, so that the UE's next request asks the SMF again. Nothing is
// sent of what is queued for the old access.
func TestPendingMessageIsKeptWhenSmfRefusesAccessChange(t *testing.T) {
	originalConfig := factory.AmfConfig.Configuration
	factory.AmfConfig.Configuration = &factory.Configuration{}
	originalChange := sendUpdateSmContextChangeAccessType
	t.Cleanup(func() {
		factory.AmfConfig.Configuration = originalConfig
		sendUpdateSmContextChangeAccessType = originalChange
	})

	for request, deliver := range deliverPending {
		t.Run(request, func(t *testing.T) {
			ue, conn := pendingSetupUe(t, false)
			smContext, _ := ue.SmContextFindByPDUSessionID(pendingPduSessionID)
			smContext.SetAccessType(models.ACCESSTYPE_NON_3_GPP_ACCESS)

			for _, accepted := range []bool{false, true} {
				sendUpdateSmContextChangeAccessType = func(ctxt.Context, *context.AmfUe, *context.SmContext, bool) (
					*models.UpdateSmContext200Response, *models.UpdateSmContext400Response, *models.ProblemDetails, error,
				) {
					if !accepted {
						return nil, models.NewUpdateSmContext400Response(), nil, nil
					}
					data := models.NewSmContextUpdatedData()
					data.SetN2SmInfoType(models.N2SMINFOTYPE_PDU_RES_SETUP_REQ)
					response := models.NewUpdateSmContext200Response()
					response.SetJsonData(*data)
					response.BinaryDataN2SmInformation = tempBinaryFile(t, "n2.bin", []byte{0x00, 0x01})
					return response, nil, nil, nil
				}
				conn.written = nil
				if err := deliver(t, ue, true); err != nil {
					t.Fatalf("request error %v, want none", err)
				}
				var want []int64
				if accepted {
					want = []int64{int64(pendingPduSessionID)}
				}
				contextSetups, resourceSetups := sentSetups(t, conn)
				if got := slices.Concat(contextSetups, resourceSetups); !slices.Equal(got, want) {
					t.Errorf("SMF accepted %t: setup items for sessions %v, want %v", accepted, got, want)
				}
				if kept := ue.N1N2Message != nil; kept == accepted {
					t.Errorf("SMF accepted %t: message kept %t", accepted, kept)
				}
			}
		})
	}
}

// A request that does not say whether the UE allows the pending non-3GPP session on 3GPP access leaves
// the message pending.
func TestPendingMessageIsKeptWithoutAllowedPduSessionStatus(t *testing.T) {
	originalConfig := factory.AmfConfig.Configuration
	factory.AmfConfig.Configuration = &factory.Configuration{}
	t.Cleanup(func() { factory.AmfConfig.Configuration = originalConfig })

	for request, deliver := range map[string]func(ue *context.AmfUe) error{
		"registration update": func(ue *context.AmfUe) error {
			allowPendingSession(ue)
			ue.RegistrationRequest.AllowedPDUSessionStatus = nil
			return HandleMobilityAndPeriodicRegistrationUpdating(t.Context(), ue, models.ACCESSTYPE__3_GPP_ACCESS)
		},
		"service request": func(ue *context.AmfUe) error {
			serviceRequest := nasMessage.NewServiceRequest(0)
			serviceRequest.SetServiceTypeValue(nasMessage.ServiceTypeMobileTerminatedServices)
			return HandleServiceRequest(t.Context(), ue, models.ACCESSTYPE__3_GPP_ACCESS, serviceRequest)
		},
	} {
		t.Run(request, func(t *testing.T) {
			ue, _ := pendingSetupUe(t, false)
			smContext, _ := ue.SmContextFindByPDUSessionID(pendingPduSessionID)
			smContext.SetAccessType(models.ACCESSTYPE_NON_3_GPP_ACCESS)
			if err := deliver(ue); err != nil {
				t.Fatalf("request error %v, want none", err)
			}
			if ue.N1N2Message == nil {
				t.Error("the pending message was dropped")
			}
		})
	}
}

// Behind the SCTP load balancer, a retransmission on T3550, and the pending N1 message that follows it,
// wait only a bounded time for room in the load balancer's queue: the UE's event channel goes on with
// its next message, and the next retransmission delivers what is still pending.
func TestT3550RetransmissionDoesNotBlockUeOnFullLoadBalancerQueue(t *testing.T) {
	originalConfig := factory.AmfConfig.Configuration
	factory.AmfConfig.Configuration = &factory.Configuration{}
	self := context.AMF_Self()
	originalT3550, originalSctpLb := self.T3550Cfg, self.EnableSctpLb
	self.T3550Cfg = factory.TimerValue{Enable: true, ExpireTime: 6 * time.Second, MaxRetryTimes: 4}
	t.Cleanup(func() {
		factory.AmfConfig.Configuration = originalConfig
		self.T3550Cfg, self.EnableSctpLb = originalT3550, originalSctpLb
	})

	for name, tc := range map[string]struct {
		n1Only bool
		room   int
	}{
		"no room for the accept":                      {},
		"room for the accept, not for the N1 message": {n1Only: true, room: 1},
	} {
		t.Run(name, func(t *testing.T) {
			self.EnableSctpLb = false
			synctest.Test(t, func(t *testing.T) {
				ue, conn := pendingSetupUe(t, false)
				ue.TxLog = zap.NewNop().Sugar()
				ranUe := ue.GetRanUe(models.ACCESSTYPE__3_GPP_ACCESS)
				ranUe.UeContextRequest = true
				if tc.n1Only {
					ue.N1N2Message = pendingSms()
				}
				allowPendingSession(ue)

				queue := make(chan *sdcoreAmfServer.AmfMessage, tc.room)
				conn.failWrites = 1
				ue.RunSerialized(func() {
					if err := HandleMobilityAndPeriodicRegistrationUpdating(t.Context(), ue, models.ACCESSTYPE__3_GPP_ACCESS); err != nil {
						t.Errorf("registration update error %v, want none", err)
					}
					// From here on the UE's messages go to a load balancer that has stopped reading.
					ranUe.Ran.Amf2RanMsgChan = queue
					self.EnableSctpLb = true
				})

				time.Sleep(9 * time.Second)
				handled := make(chan bool, 1)
				ue.RunSerialized(func() { handled <- ue.N1N2Message != nil })
				synctest.Wait()
				select {
				case kept := <-handled:
					if !kept {
						t.Error("the pending message was dropped before it was sent")
					}
				default:
					t.Error("the UE's next message waits for the load balancer's queue")
				}

				stop := make(chan struct{})
				go func() {
					for {
						select {
						case <-queue:
						case <-stop:
							return
						}
					}
				}()
				time.Sleep(6 * time.Second)
				ue.RunSerialized(func() {
					ue.T3550.Stop()
					if ue.N1N2Message != nil {
						t.Error("the pending message was not delivered once the queue had room")
					}
				})
				synctest.Wait()
				close(stop)
				ue.EventChannel.Event <- "quit"
			})
		})
	}
}

// awaitNotification waits for the sender's answer to a failure notification for ue, if one is on its way.
func awaitNotification(t *testing.T, ue *context.AmfUe) {
	t.Helper()
	ue.SetEventChannel(t.Context())
	for waiting := true; waiting; {
		if !ue.RunOnEventChannel(t.Context(), func() { waiting = ue.N1N2Message != nil && ue.N1N2Message.Notifying }) {
			t.Fatal("the UE's event channel has stopped")
		}
		if waiting {
			time.Sleep(time.Millisecond)
		}
	}
}

// failureCallback makes pending's sender one to be told of a failed transfer. It refuses the first
// notification, and returns the causes of all it was sent.
func failureCallback(t *testing.T, pending *context.N1N2Message) func() []models.N1N2MessageTransferCause {
	t.Helper()
	var mu sync.Mutex
	var causes []models.N1N2MessageTransferCause
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		notification := models.NewN1N2MsgTxfrFailureNotificationWithDefaults()
		if err := json.NewDecoder(r.Body).Decode(notification); err != nil {
			t.Errorf("decode failure notification: %v", err)
		}
		mu.Lock()
		defer mu.Unlock()
		causes = append(causes, notification.GetCause())
		if len(causes) == 1 {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	t.Cleanup(server.Close)
	data, _ := pending.Request.GetJsonDataOk()
	data.SetN1n2FailureTxfNotifURI(server.URL)
	pending.Status = models.N1N2MESSAGETRANSFERCAUSE_ATTEMPTING_TO_REACH_UE
	pending.ResourceUri = "/namf-comm/v1/n1-n2-messages/1"
	return func() []models.N1N2MessageTransferCause {
		mu.Lock()
		defer mu.Unlock()
		return slices.Clone(causes)
	}
}

// The sender of a message that can no longer be delivered is told so. If that fails, only the failure
// is kept: the UE's next request tells the sender again and delivers nothing.
func TestSenderIsToldOfUndeliverablePendingMessage(t *testing.T) {
	originalConfig := factory.AmfConfig.Configuration
	factory.AmfConfig.Configuration = &factory.Configuration{}
	originalChange := sendUpdateSmContextChangeAccessType
	t.Cleanup(func() {
		factory.AmfConfig.Configuration = originalConfig
		sendUpdateSmContextChangeAccessType = originalChange
	})
	sendUpdateSmContextChangeAccessType = func(ctxt.Context, *context.AmfUe, *context.SmContext, bool) (
		*models.UpdateSmContext200Response, *models.UpdateSmContext400Response, *models.ProblemDetails, error,
	) {
		data := models.NewSmContextUpdatedData()
		data.SetN2SmInfoType(models.N2SMINFOTYPE_PDU_RES_SETUP_REQ)
		response := models.NewUpdateSmContext200Response()
		response.SetJsonData(*data)
		return response, nil, nil, nil
	}

	for request, deliver := range deliverPending {
		for name, prepare := range map[string]func(ue *context.AmfUe){
			"no usable setup from the SMF": func(ue *context.AmfUe) {
				smContext, _ := ue.SmContextFindByPDUSessionID(pendingPduSessionID)
				smContext.SetAccessType(models.ACCESSTYPE_NON_3_GPP_ACCESS)
			},
			"session gone":    func(ue *context.AmfUe) { ue.SmContextList.Delete(pendingPduSessionID) },
			"payload missing": func(ue *context.AmfUe) { ue.N1N2Message.N2Info = nil },
		} {
			t.Run(request+", "+name, func(t *testing.T) {
				ue, conn := pendingSetupUe(t, false)
				causes := failureCallback(t, ue.N1N2Message)
				prepare(ue)

				if err := deliver(t, ue, true); err != nil {
					t.Fatalf("first request error %v, want none", err)
				}
				awaitNotification(t, ue)
				if ue.N1N2Message == nil {
					t.Fatal("the failure was dropped before the sender was told")
				}
				if len(conn.written) != 1 {
					t.Errorf("%d messages sent for the first request, want its accept", len(conn.written))
				}
				if err := deliver(t, ue, true); err != nil {
					t.Fatalf("second request error %v, want none", err)
				}
				awaitNotification(t, ue)
				if ue.N1N2Message != nil {
					t.Error("the message was kept after its sender was told")
				}
				if len(conn.written) != 2 {
					t.Errorf("%d messages sent for both requests, want an accept for each", len(conn.written))
				}
				want := models.N1N2MESSAGETRANSFERCAUSE_FAILURE_CAUSE_UNSPECIFIED
				if got := causes(); !slices.Equal(got, []models.N1N2MessageTransferCause{want, want}) {
					t.Errorf("notified causes %v, want %s twice", got, want)
				}
				contextSetups, resourceSetups := sentSetups(t, conn)
				if got := slices.Concat(contextSetups, resourceSetups); len(got) != 0 {
					t.Errorf("setup items for sessions %v, want none", got)
				}
			})
		}
	}
}

// A request that does not deliver the pending message keeps it, except for a setup whose session the
// request has set up instead: delivering that later would set the session up twice.
func TestPendingMessageIsKeptUnlessSuperseded(t *testing.T) {
	originalConfig := factory.AmfConfig.Configuration
	factory.AmfConfig.Configuration = &factory.Configuration{}
	originalActivate := sendUpdateSmContextActivateUpCnxState
	t.Cleanup(func() {
		factory.AmfConfig.Configuration = originalConfig
		sendUpdateSmContextActivateUpCnxState = originalActivate
	})

	uplinkData := func(iei uint8) *nasType.UplinkDataStatus {
		status := nasType.NewUplinkDataStatus(iei)
		status.SetLen(2)
		status.Buffer[0] = 1 << pendingPduSessionID
		return status
	}
	service := func(serviceType uint8) func(*testing.T, *context.AmfUe) error {
		return func(t *testing.T, ue *context.AmfUe) error {
			request := nasMessage.NewServiceRequest(0)
			request.SetServiceTypeValue(serviceType)
			request.UplinkDataStatus = uplinkData(nasMessage.ServiceRequestUplinkDataStatusType)
			return HandleServiceRequest(t.Context(), ue, models.ACCESSTYPE__3_GPP_ACCESS, request)
		}
	}
	requests := map[string]func(*testing.T, *context.AmfUe) error{
		"data":                 service(nasMessage.ServiceTypeData),
		"high priority access": service(nasMessage.ServiceTypeHighPriorityAccess),
		"registration update without allowed sessions": func(t *testing.T, ue *context.AmfUe) error {
			allowPendingSession(ue)
			ue.RegistrationRequest.AllowedPDUSessionStatus = nil
			ue.RegistrationRequest.UplinkDataStatus = uplinkData(nasMessage.RegistrationRequestUplinkDataStatusType)
			return HandleMobilityAndPeriodicRegistrationUpdating(t.Context(), ue, models.ACCESSTYPE__3_GPP_ACCESS)
		},
	}

	withN1 := func(ue *context.AmfUe) {
		ue.N1N2Message.N1Msg = []byte{0x2e}
		data, _ := ue.N1N2Message.Request.GetJsonDataOk()
		data.SetN1MessageContainer(*models.NewN1MessageContainer(models.N1MESSAGECLASS_SM, *models.NewRefToBinaryData("n1")))
	}
	replacement := []byte{0x00, 0x02} // not what is queued

	for request, send := range requests {
		for name, tc := range map[string]struct {
			prepare        func(ue *context.AmfUe)
			reactivates    bool
			writeFails     bool
			keepsN1, keeps bool
		}{
			"SMS":                    {prepare: func(ue *context.AmfUe) { ue.N1N2Message = pendingSms() }, reactivates: true, keeps: true, keepsN1: true},
			"session set up":         {reactivates: true},
			"session not set up":     {keeps: true},
			"session set up, unsent": {reactivates: true, writeFails: true, keeps: true},
			"session set up, N1 message queued with the setup":         {prepare: withN1, reactivates: true, keeps: true, keepsN1: true},
			"session set up, unsent, N1 message queued with the setup": {prepare: withN1, reactivates: true, writeFails: true, keeps: true},
		} {
			t.Run(request+", "+name, func(t *testing.T) {
				sendUpdateSmContextActivateUpCnxState = func(ctxt.Context, *context.AmfUe, *context.SmContext, models.AccessType) (
					*models.UpdateSmContext200Response, *models.UpdateSmContext400Response, *models.ProblemDetails, error,
				) {
					if !tc.reactivates {
						return nil, models.NewUpdateSmContext400Response(), nil, nil
					}
					response := models.NewUpdateSmContext200Response()
					response.BinaryDataN2SmInformation = tempBinaryFile(t, "n2.bin", replacement)
					return response, nil, nil, nil
				}
				ue, conn := pendingSetupUe(t, false)
				if tc.prepare != nil {
					tc.prepare(ue)
				}
				if tc.writeFails {
					conn.failWrites = 1
				}
				queued := ue.N1N2Message
				queuedN1 := queued.N1Msg
				if err := send(t, ue); err != nil && (!tc.writeFails || !errors.Is(err, errServiceAcceptNotSent)) {
					t.Fatalf("request error %v, want none", err)
				}
				if kept := ue.N1N2Message != nil; kept != tc.keeps {
					t.Fatalf("message kept %t, want %t", kept, tc.keeps)
				}
				sent := ue.GetRanUe(models.ACCESSTYPE__3_GPP_ACCESS).SentPendingSetup
				if !tc.keeps && (sent != queued || !slices.Equal(sent.N2Info, replacement)) {
					t.Errorf("connection holds %+v, want the message with the setup sent", sent)
				}
				if tc.writeFails && (!slices.Equal(queued.N2Info, replacement) || !slices.Equal(queued.N1Msg, queuedN1)) {
					t.Errorf("kept N1 message %x and N2 information %x, want %x and the SMF's new %x",
						queued.N1Msg, queued.N2Info, queuedN1, replacement)
				}
				if !tc.keepsN1 {
					return
				}
				n1Msg, n2Info, err := ue.N1N2Message.Payloads()
				if err != nil || len(n1Msg) == 0 || n2Info != nil {
					t.Errorf("kept N1 message %x and N2 information %x, error %v; want the N1 message alone", n1Msg, n2Info, err)
				}
				data, _ := ue.N1N2Message.Request.GetJsonDataOk()
				if class := data.N1MessageContainer.GetN1MessageClass(); class == models.N1MESSAGECLASS_SM && data.GetPduSessionId() != pendingPduSessionID {
					t.Errorf("the N1 SM message is kept for session %d, want %d", data.GetPduSessionId(), pendingPduSessionID)
				}
			})
		}
	}
}

// A Mobile Terminated Services request is accepted once, with the setup of the session the UE has
// uplink data for, also when no message is pending, with or without a configuration update.
func TestServiceRequestWithoutPendingMessageIsAccepted(t *testing.T) {
	originalConfig := factory.AmfConfig.Configuration
	factory.AmfConfig.Configuration = &factory.Configuration{}
	originalActivate := sendUpdateSmContextActivateUpCnxState
	originalAccept := sendServiceAcceptForServiceRequest
	t.Cleanup(func() {
		factory.AmfConfig.Configuration = originalConfig
		sendUpdateSmContextActivateUpCnxState = originalActivate
		sendServiceAcceptForServiceRequest = originalAccept
	})
	sendUpdateSmContextActivateUpCnxState = func(ctxt.Context, *context.AmfUe, *context.SmContext, models.AccessType) (
		*models.UpdateSmContext200Response, *models.UpdateSmContext400Response, *models.ProblemDetails, error,
	) {
		response := models.NewUpdateSmContext200Response()
		response.BinaryDataN2SmInformation = tempBinaryFile(t, "n2.bin", []byte{0x00, 0x01})
		return response, nil, nil, nil
	}

	for name, update := range map[string][]byte{"no configuration update": nil, "configuration update": {0x7e}} {
		t.Run(name, func(t *testing.T) {
			accepts := 0
			sendServiceAcceptForServiceRequest = func(ue *context.AmfUe, anType models.AccessType, serviceType uint8,
				ctxList ngapType.PDUSessionResourceSetupListCxtReq, suList ngapType.PDUSessionResourceSetupListSUReq,
				status, reactivationResult *[16]bool, errPduSessionId, errCause []uint8,
			) error {
				accepts++
				return originalAccept(ue, anType, serviceType, ctxList, suList, status, reactivationResult, errPduSessionId, errCause)
			}
			ue, conn := pendingSetupUe(t, false)
			ue.N1N2Message = nil
			ue.ConfigurationUpdateMessage = update
			request := nasMessage.NewServiceRequest(0)
			request.SetServiceTypeValue(nasMessage.ServiceTypeMobileTerminatedServices)
			status := nasType.NewUplinkDataStatus(nasMessage.ServiceRequestUplinkDataStatusType)
			status.SetLen(2)
			status.Buffer[0] = 1 << pendingPduSessionID
			request.UplinkDataStatus = status

			if err := HandleServiceRequest(t.Context(), ue, models.ACCESSTYPE__3_GPP_ACCESS, request); err != nil {
				t.Fatalf("service request error %v, want none", err)
			}
			if accepts != 1 {
				t.Errorf("%d Service Accepts sent, want 1", accepts)
			}
			if setups, _ := sentSetups(t, conn); !slices.Equal(setups, []int64{int64(pendingPduSessionID)}) {
				t.Errorf("setup items for sessions %v, want one for %d", setups, pendingPduSessionID)
			}
		})
	}
}

// When the SMF cannot be reached for the change of the pending session to 3GPP access, the request is
// accepted, with the session reported as not reactivated, and the message stays pending.
func TestRequestIsAcceptedWhenSmfIsUnreachable(t *testing.T) {
	originalConfig := factory.AmfConfig.Configuration
	factory.AmfConfig.Configuration = &factory.Configuration{}
	originalChange := sendUpdateSmContextChangeAccessType
	t.Cleanup(func() {
		factory.AmfConfig.Configuration = originalConfig
		sendUpdateSmContextChangeAccessType = originalChange
	})
	sendUpdateSmContextChangeAccessType = func(ctxt.Context, *context.AmfUe, *context.SmContext, bool) (
		*models.UpdateSmContext200Response, *models.UpdateSmContext400Response, *models.ProblemDetails, error,
	) {
		return nil, nil, nil, errors.New("SMF unreachable")
	}

	for request, deliver := range deliverPending {
		t.Run(request, func(t *testing.T) {
			ue, conn := pendingSetupUe(t, false)
			smContext, _ := ue.SmContextFindByPDUSessionID(pendingPduSessionID)
			smContext.SetAccessType(models.ACCESSTYPE_NON_3_GPP_ACCESS)
			if err := deliver(t, ue, true); err != nil {
				t.Fatalf("request error %v, want none", err)
			}
			if len(conn.written) != 1 {
				t.Errorf("%d messages sent, want the accept", len(conn.written))
			}
			if ue.N1N2Message == nil {
				t.Error("the pending message was dropped")
			}
		})
	}
}

// A setup that was sent is held by the connection until the gNB answers, whether it was queued for
// 3GPP access or came from the SMF when the session was moved there.
func TestSentSetupIsHeldUntilAnswered(t *testing.T) {
	withConfiguration(t)
	originalChange := sendUpdateSmContextChangeAccessType
	t.Cleanup(func() { sendUpdateSmContextChangeAccessType = originalChange })
	sendUpdateSmContextChangeAccessType = func(ctxt.Context, *context.AmfUe, *context.SmContext, bool) (
		*models.UpdateSmContext200Response, *models.UpdateSmContext400Response, *models.ProblemDetails, error,
	) {
		data := models.NewSmContextUpdatedData()
		data.SetN2SmInfoType(models.N2SMINFOTYPE_PDU_RES_SETUP_REQ)
		response := models.NewUpdateSmContext200Response()
		response.SetJsonData(*data)
		response.BinaryDataN2SmInformation = tempBinaryFile(t, "n2.bin", []byte{0x00, 0x02})
		return response, nil, nil, nil
	}

	for request, deliver := range deliverPending {
		for _, access := range []models.AccessType{models.ACCESSTYPE__3_GPP_ACCESS, models.ACCESSTYPE_NON_3_GPP_ACCESS} {
			t.Run(fmt.Sprintf("%s, session on %s", request, access), func(t *testing.T) {
				ue, _ := pendingSetupUe(t, false)
				smContext, _ := ue.SmContextFindByPDUSessionID(pendingPduSessionID)
				smContext.SetAccessType(access)
				queued := ue.N1N2Message
				if err := deliver(t, ue, true); err != nil {
					t.Fatalf("request error %v, want none", err)
				}
				if ue.N1N2Message != nil {
					t.Error("the message is still pending after its setup was sent")
				}
				if ue.GetRanUe(models.ACCESSTYPE__3_GPP_ACCESS).SentPendingSetup != queued {
					t.Error("the connection does not hold the setup sent on it")
				}
			})
		}
	}
}

// Once the delivery of an N1 message has been given up, T3550 sending it again does not deliver it,
// and leaves it pending for the failure notification.
func TestN1MessageIsNotDeliveredAfterItsFailure(t *testing.T) {
	ue, conn := pendingSetupUe(t, false)
	ue.N1N2Message = pendingSms()
	ue.N1N2Message.FailureCause = models.N1N2MESSAGETRANSFERCAUSE_UE_NOT_RESPONDING
	if !deliverPendingN1(ue, models.ACCESSTYPE__3_GPP_ACCESS, ue.N1N2Message) {
		t.Error("T3550 would try to deliver the message again")
	}
	if len(conn.written) != 0 {
		t.Errorf("%d messages sent, want none", len(conn.written))
	}
	if ue.N1N2Message == nil {
		t.Error("the message was dropped before its sender was told")
	}
}
