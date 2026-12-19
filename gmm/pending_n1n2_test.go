// Copyright (C) 2026 Intel Corporation
// SPDX-License-Identifier: Apache-2.0

package gmm

import (
	"cmp"
	"slices"
	"strings"
	"testing"

	"github.com/omec-project/amf/context"
	"github.com/omec-project/nas/v2/nasMessage"
	"github.com/omec-project/ngap/v2/ngapType"
	"github.com/omec-project/openapi/v2/models"
	"github.com/omec-project/util/fsm"
	"go.uber.org/zap"
)

// The target PLMN is always a discovery filter for an AMF set, since AMF Region and Set IDs
// are only unique within a PLMN; the requester PLMN only when the target is another PLMN.
func TestAmfSetDiscoveryPlmnLists(t *testing.T) {
	serving := *models.NewPlmnIdNid("208", "93")

	for name, tc := range map[string]struct {
		target        models.PlmnId
		wantRequester bool
	}{
		"same PLMN":     {target: *models.NewPlmnId("208", "93")},
		"other PLMN":    {target: *models.NewPlmnId("001", "01"), wantRequester: true},
		"same MCC only": {target: *models.NewPlmnId("208", "01"), wantRequester: true},
		"same MNC only": {target: *models.NewPlmnId("001", "93"), wantRequester: true},
	} {
		t.Run(name, func(t *testing.T) {
			targetList, requesterList := amfSetDiscoveryPlmnLists(serving, tc.target)

			if len(targetList) != 1 || targetList[0].GetMcc() != tc.target.GetMcc() ||
				targetList[0].GetMnc() != tc.target.GetMnc() {
				t.Errorf("target PLMN list = %+v, want only the target PLMN", targetList)
			}
			switch {
			case !tc.wantRequester && requesterList != nil:
				t.Errorf("requester PLMN list = %+v, want none within the serving PLMN", requesterList)
			case tc.wantRequester && (len(requesterList) != 1 || requesterList[0].GetMcc() != "208" ||
				requesterList[0].GetMnc() != "93"):
				t.Errorf("requester PLMN list = %+v, want only the serving PLMN 208/93", requesterList)
			}
		})
	}
}

// A pending N1N2 message that carries an N2 payload is checked for what its delivery
// dereferences, instead of panicking on the first missing piece.
func TestPendingSmInfo(t *testing.T) {
	const noN2Container = "no N2 container"
	snssai := models.NewSnssai(1)
	setupContent := models.NewN2InfoContent(*models.NewRefToBinaryData("n2"))
	setupContent.SetNgapIeType(models.NGAPIETYPE_PDU_RES_SETUP_REQ)

	smInfoWith := func(content *models.N2InfoContent, withSnssai bool) *models.N2SmInformation {
		smInfo := models.NewN2SmInformation(5)
		if content != nil {
			smInfo.SetN2InfoContent(*content)
		}
		if withSnssai {
			smInfo.SetSNssai(*snssai)
		}
		return smInfo
	}
	requestWith := func(class models.N2InformationClass, smInfo *models.N2SmInformation) *models.N1N2MessageTransferReqData {
		data := models.NewN1N2MessageTransferReqData()
		if class != "" {
			container := models.NewN2InfoContainer(class)
			if smInfo != nil {
				container.SetSmInfo(*smInfo)
			}
			data.SetN2InfoContainer(*container)
		}
		return data
	}

	for name, tc := range map[string]struct {
		request *models.N1N2MessageTransferReqData
		wantErr string
	}{
		"no request data":       {request: nil, wantErr: noN2Container},
		"no N2 container":       {request: requestWith("", nil), wantErr: noN2Container},
		"non-SM class":          {request: requestWith(models.N2INFORMATIONCLASS_NRPPA, nil), wantErr: "non SM N2Info"},
		"no SmInfo":             {request: requestWith(models.N2INFORMATIONCLASS_SM, nil), wantErr: "no SmInfo"},
		"no N2 content":         {request: requestWith(models.N2INFORMATIONCLASS_SM, smInfoWith(nil, true)), wantErr: "no N2 content"},
		"setup without S-NSSAI": {request: requestWith(models.N2INFORMATIONCLASS_SM, smInfoWith(setupContent, false)), wantErr: "no S-NSSAI"},
		"complete setup":        {request: requestWith(models.N2INFORMATIONCLASS_SM, smInfoWith(setupContent, true))},
	} {
		t.Run(name, func(t *testing.T) {
			smInfo, err := pendingSmInfo(tc.request)

			if tc.wantErr == "" {
				if err != nil {
					t.Fatalf("pendingSmInfo error %v, want none", err)
				}
				if smInfo.GetPduSessionId() != 5 {
					t.Errorf("PDU session ID = %d, want 5", smInfo.GetPduSessionId())
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("pendingSmInfo error %v, want one about %q", err, tc.wantErr)
			}
		})
	}
}

// pendingSetupUe is a UE with a pending PDU Session Resource Setup Request for PDU session 5,
// held as captured bytes, as a queued transfer keeps it.
func pendingSetupUe(withSmInfo bool) *context.AmfUe {
	return pendingN2Ue(withSmInfo, models.NGAPIETYPE_PDU_RES_SETUP_REQ)
}

// pendingN2Ue is pendingSetupUe with a pending N2 SM message of the given NGAP type.
func pendingN2Ue(withSmInfo bool, ngapIeType models.NgapIeType) *context.AmfUe {
	content := models.NewN2InfoContent(*models.NewRefToBinaryData("n2"))
	content.SetNgapIeType(ngapIeType)
	smInfo := models.NewN2SmInformation(5)
	smInfo.SetN2InfoContent(*content)
	smInfo.SetSNssai(*models.NewSnssai(1))
	container := models.NewN2InfoContainer(models.N2INFORMATIONCLASS_SM)
	if withSmInfo {
		container.SetSmInfo(*smInfo)
	}
	data := models.NewN1N2MessageTransferReqData()
	data.SetPduSessionId(5)
	data.SetN2InfoContainer(*container)
	request := models.NewN1N2MessageTransferRequest()
	request.SetJsonData(*data)
	return &context.AmfUe{
		GmmLog:      zap.NewNop().Sugar(),
		N1N2Message: &context.N1N2Message{Request: *request, N2Info: []byte{0x00, 0x01}},
	}
}

// A Service Request delivers the pending setup whatever its service type, so it is held back
// from the UplinkDataStatus reactivation. A Data or High Priority Access request does so only
// over 3GPP access and for a 3GPP access session; and only a Setup Request is delivered, so a
// pending message of another type holds nothing back.
func TestPendingServicePduSessionID(t *testing.T) {
	for name, tc := range map[string]struct {
		anType      models.AccessType
		serviceType uint8
		sessionAn   models.AccessType
		ngapIeType  models.NgapIeType
		want        int32
	}{
		"mobile terminated services": {serviceType: nasMessage.ServiceTypeMobileTerminatedServices, want: 5},
		"data":                       {serviceType: nasMessage.ServiceTypeData, want: 5},
		"high priority access":       {serviceType: nasMessage.ServiceTypeHighPriorityAccess, want: 5},
		"signalling":                 {serviceType: nasMessage.ServiceTypeSignalling},
		"data over non-3GPP access": {
			anType: models.ACCESSTYPE_NON_3_GPP_ACCESS, serviceType: nasMessage.ServiceTypeData,
		},
		"data for a non-3GPP session": {
			serviceType: nasMessage.ServiceTypeData, sessionAn: models.ACCESSTYPE_NON_3_GPP_ACCESS,
		},
		"pending modify request": {
			serviceType: nasMessage.ServiceTypeMobileTerminatedServices, ngapIeType: models.NGAPIETYPE_PDU_RES_MOD_REQ,
		},
	} {
		t.Run(name, func(t *testing.T) {
			ue := pendingN2Ue(true, cmp.Or(tc.ngapIeType, models.NGAPIETYPE_PDU_RES_SETUP_REQ))
			sessionAn := cmp.Or(tc.sessionAn, models.ACCESSTYPE__3_GPP_ACCESS)
			smContext := context.NewSmContext(5)
			smContext.SetAccessType(sessionAn)
			ue.SmContextList.Store(int32(5), smContext)

			got, err := pendingServicePduSessionID(ue, cmp.Or(tc.anType, models.ACCESSTYPE__3_GPP_ACCESS), tc.serviceType)
			if err != nil {
				t.Fatalf("pendingServicePduSessionID error %v, want none", err)
			}
			if got != tc.want {
				t.Errorf("PDU session ID = %d, want %d", got, tc.want)
			}
			if ue.N1N2Message == nil {
				t.Error("the pending message was dropped")
			}
		})
	}

	t.Run("no pending message", func(t *testing.T) {
		got, err := pendingServicePduSessionID(&context.AmfUe{}, models.ACCESSTYPE__3_GPP_ACCESS,
			nasMessage.ServiceTypeMobileTerminatedServices)
		if got != 0 || err != nil {
			t.Errorf("got %d, %v; want 0 and no error", got, err)
		}
	})

	// An unusable pending message is dropped by a request that would deliver it, failing only a
	// Mobile Terminated Services request; a Signalling request doesn't look at it.
	t.Run("unusable message", func(t *testing.T) {
		ue := pendingSetupUe(false)
		if _, err := pendingServicePduSessionID(ue, models.ACCESSTYPE__3_GPP_ACCESS,
			nasMessage.ServiceTypeSignalling); err != nil || ue.N1N2Message == nil {
			t.Fatalf("signalling request: error %v, message kept %t; want no error and the message kept",
				err, ue.N1N2Message != nil)
		}
		if _, err := pendingServicePduSessionID(ue, models.ACCESSTYPE__3_GPP_ACCESS,
			nasMessage.ServiceTypeData); err != nil || ue.N1N2Message != nil {
			t.Fatalf("data request: error %v, message kept %t; want no error and the message dropped",
				err, ue.N1N2Message != nil)
		}
		ue = pendingSetupUe(false)
		if _, err := pendingServicePduSessionID(ue, models.ACCESSTYPE__3_GPP_ACCESS,
			nasMessage.ServiceTypeMobileTerminatedServices); err == nil || ue.N1N2Message != nil {
			t.Fatalf("mobile terminated request: error %v, message kept %t; want an error and the message dropped",
				err, ue.N1N2Message != nil)
		}
	})
}

// A Data Service Request also answers paging, so it delivers the transfer stored for the UE: a
// pending setup goes in the message that carries the Service Accept, a pending N1 message
// follows it, and a transfer it can't deliver is reported to its sender rather than cleared
// silently. It used to be cleared without either.
func TestHandleServiceRequestDataDeliversPendingTransfer(t *testing.T) {
	originalSendServiceAccept := sendServiceAcceptForServiceRequest
	originalSendDLNASTransport := sendDLNASTransport
	originalSendFailureNotification := sendN1N2TransferFailureNotification
	t.Cleanup(func() {
		sendServiceAcceptForServiceRequest = originalSendServiceAccept
		sendDLNASTransport = originalSendDLNASTransport
		sendN1N2TransferFailureNotification = originalSendFailureNotification
	})

	for name, tc := range map[string]struct {
		pending       func() *context.AmfUe
		sessionAn     models.AccessType
		wantSetups    int
		wantN1        bool
		wantFailCause models.N1N2MessageTransferCause
	}{
		"pending setup": {pending: func() *context.AmfUe { return pendingSetupUe(true) }, wantSetups: 1},
		"pending N1 message": {pending: func() *context.AmfUe {
			container := models.NewN1MessageContainer(models.N1MESSAGECLASS_SM, *models.NewRefToBinaryData("n1"))
			data := models.NewN1N2MessageTransferReqData()
			data.SetPduSessionId(5)
			data.SetN1MessageContainer(*container)
			request := models.NewN1N2MessageTransferRequest()
			request.SetJsonData(*data)
			return &context.AmfUe{N1N2Message: &context.N1N2Message{Request: *request, N1Msg: []byte{0x2e}}}
		}, wantN1: true},
		"setup for a non-3GPP session": {
			pending:       func() *context.AmfUe { return pendingSetupUe(true) },
			sessionAn:     models.ACCESSTYPE_NON_3_GPP_ACCESS,
			wantFailCause: models.N1N2MESSAGETRANSFERCAUSE_UE_NOT_REACHABLE_FOR_SESSION,
		},
	} {
		t.Run(name, func(t *testing.T) {
			ue := tc.pending()
			ue.GmmLog = zap.NewNop().Sugar()
			ue.NASLog = zap.NewNop().Sugar()
			ue.RanUe = map[models.AccessType]*context.RanUe{}
			ue.OnGoing = map[models.AccessType]*context.OnGoingProcedureWithPrio{
				models.ACCESSTYPE__3_GPP_ACCESS: {Procedure: context.OnGoingProcedurePaging},
			}
			ue.State = map[models.AccessType]*fsm.State{models.ACCESSTYPE__3_GPP_ACCESS: fsm.NewState(context.Registered)}
			ue.SubscriptionDataValid = true
			ue.SecurityContextAvailable = true
			ue.NgKsi.SetKsi(1)
			ue.Tai = *models.NewTai(*models.NewPlmnId("001", "01"), "000001")
			ran := context.NewAmfRanDefault()
			ran.AnType = models.ACCESSTYPE__3_GPP_ACCESS
			ue.RanUe[models.ACCESSTYPE__3_GPP_ACCESS] = &context.RanUe{
				AmfUe: ue, Log: zap.NewNop().Sugar(), Ran: ran, Tai: ue.Tai,
			}
			smContext := context.NewSmContext(5)
			smContext.SetAccessType(cmp.Or(tc.sessionAn, models.ACCESSTYPE__3_GPP_ACCESS))
			smContext.SetSnssai(*models.NewSnssai(1))
			ue.SmContextList.Store(int32(5), smContext)

			var events []string
			setups := -1
			sendServiceAcceptForServiceRequest = func(_ *context.AmfUe, _ models.AccessType, _ uint8,
				ctxList ngapType.PDUSessionResourceSetupListCxtReq, _ ngapType.PDUSessionResourceSetupListSUReq,
				_, _ *[16]bool, _, _ []uint8,
			) error {
				events = append(events, "accept")
				setups = len(ctxList.List)
				return nil
			}
			sendDLNASTransport = func(*context.RanUe, models.AccessType, uint8, []byte, int32, uint8,
				*uint8, uint8,
			) {
				events = append(events, "n1")
			}
			var failCause models.N1N2MessageTransferCause
			sendN1N2TransferFailureNotification = func(_ *context.AmfUe, cause models.N1N2MessageTransferCause) {
				failCause = cause
			}

			serviceRequest := nasMessage.NewServiceRequest(0)
			serviceRequest.SetServiceTypeValue(nasMessage.ServiceTypeData)
			if err := HandleServiceRequest(t.Context(), ue, models.ACCESSTYPE__3_GPP_ACCESS, serviceRequest); err != nil {
				t.Fatalf("HandleServiceRequest: %v", err)
			}

			if setups != tc.wantSetups {
				t.Errorf("the Service Accept carried %d setups, want %d", setups, tc.wantSetups)
			}
			wantEvents := []string{"accept"}
			if tc.wantN1 {
				wantEvents = append(wantEvents, "n1")
			}
			if !slices.Equal(events, wantEvents) {
				t.Errorf("sent %v, want %v", events, wantEvents)
			}
			if failCause != tc.wantFailCause {
				t.Errorf("failure notification cause %q, want %q", failCause, tc.wantFailCause)
			}
			if ue.N1N2Message != nil {
				t.Error("the pending message was kept after the Service Request")
			}
		})
	}
}
