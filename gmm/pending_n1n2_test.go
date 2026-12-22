// Copyright (C) 2026 Intel Corporation
// SPDX-License-Identifier: Apache-2.0

package gmm

import (
	ctxt "context"
	"net"
	"slices"
	"testing"
	"time"

	"github.com/omec-project/amf/context"
	"github.com/omec-project/amf/factory"
	"github.com/omec-project/nas/v2/nasMessage"
	"github.com/omec-project/nas/v2/nasType"
	"github.com/omec-project/ngap/v2"
	"github.com/omec-project/ngap/v2/ngapType"
	"github.com/omec-project/openapi/v2/models"
	"github.com/omec-project/util/fsm"
	"go.uber.org/zap"
)

const pendingPduSessionID = int32(5)

// recordingConn is a RAN connection that keeps the NGAP messages written to it.
type recordingConn struct {
	written [][]byte
}

func (c *recordingConn) Write(b []byte) (int, error) {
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
	ue := &context.AmfUe{
		GmmLog:                   zap.NewNop().Sugar(),
		NASLog:                   zap.NewNop().Sugar(),
		RanUe:                    make(map[models.AccessType]*context.RanUe),
		AllowedNssai:             make(map[models.AccessType][]models.AllowedSnssai),
		OnGoing:                  make(map[models.AccessType]*context.OnGoingProcedureWithPrio),
		RegistrationArea:         make(map[models.AccessType][]models.Tai),
		State:                    make(map[models.AccessType]*fsm.State),
		ReleaseCause:             make(map[models.AccessType]*context.CauseAll),
		SubscriptionDataValid:    true,
		SecurityContextAvailable: true,
		Pei:                      testPei,
		SubscribedNssai: []models.SubscribedSnssai{{
			SubscribedSnssai:  *models.NewSnssai(1),
			DefaultIndication: new(true),
		}},
	}
	ue.State[anType] = fsm.NewState(context.Registered)
	ue.State[models.ACCESSTYPE_NON_3_GPP_ACCESS] = fsm.NewState(context.Deregistered)
	ue.OnGoing[anType] = &context.OnGoingProcedureWithPrio{Procedure: context.OnGoingProcedureNothing}
	ue.NgKsi.SetKsi(1)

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
				return models.NewUpdateSmContext200Response(), nil, nil, nil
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

			if err := HandleServiceRequest(ctxt.Background(), ue, models.ACCESSTYPE__3_GPP_ACCESS, serviceRequest); err != nil {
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

// A registration update delivers a pending setup whose transfer named the session only in its SM
// information. It was dropped with an error, after the sender had been answered 202.
func TestRegistrationUpdateDeliversSetupNamedInSmInformation(t *testing.T) {
	originalConfig := factory.AmfConfig.Configuration
	factory.AmfConfig.Configuration = &factory.Configuration{}
	t.Cleanup(func() { factory.AmfConfig.Configuration = originalConfig })

	ue, conn := pendingSetupUe(t, false)
	capability := nasType.NewCapability5GMM(nasMessage.RegistrationRequestCapability5GMMType)
	capability.SetLen(13)
	allowed := nasType.NewAllowedPDUSessionStatus(nasMessage.RegistrationRequestAllowedPDUSessionStatusType)
	allowed.SetLen(2)
	ue.RegistrationRequest = &nasMessage.RegistrationRequest{Capability5GMM: capability, AllowedPDUSessionStatus: allowed}

	if err := HandleMobilityAndPeriodicRegistrationUpdating(ctxt.Background(), ue, models.ACCESSTYPE__3_GPP_ACCESS); err != nil {
		t.Fatalf("registration update error %v, want none", err)
	}

	var setups []int64
	for _, packet := range conn.written {
		pdu, err := ngap.Decoder(packet)
		if err != nil {
			t.Fatalf("decode NGAP message: %v", err)
		}
		if pdu.InitiatingMessage == nil || pdu.InitiatingMessage.Value.PDUSessionResourceSetup == nil {
			continue
		}
		for _, ie := range pdu.InitiatingMessage.Value.PDUSessionResourceSetup.ProtocolIEs.List {
			if list := ie.Value.PDUSessionResourceSetupListSUReq; list != nil {
				for _, item := range list.List {
					setups = append(setups, item.PDUSessionID.Value)
				}
			}
		}
	}
	if !slices.Equal(setups, []int64{int64(pendingPduSessionID)}) {
		t.Errorf("setup items for sessions %v, want one for %d", setups, pendingPduSessionID)
	}
}
