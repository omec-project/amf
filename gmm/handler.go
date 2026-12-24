// Copyright (c) 2026 Intel Corporation
// SPDX-FileCopyrightText: 2021 Open Networking Foundation <info@opennetworking.org>
// Copyright 2019 free5GC.org
// SPDX-License-Identifier: Apache-2.0

package gmm

import (
	"bytes"
	ctxt "context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"os"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/omec-project/amf/consumer"
	"github.com/omec-project/amf/context"
	gmm_message "github.com/omec-project/amf/gmm/message"
	"github.com/omec-project/amf/lawfulintercept"
	"github.com/omec-project/amf/logger"
	"github.com/omec-project/amf/nas/nas_security"
	"github.com/omec-project/amf/nasconv"
	ngap_message "github.com/omec-project/amf/ngap/message"
	"github.com/omec-project/amf/ngapconv"
	"github.com/omec-project/amf/producer/callback"
	"github.com/omec-project/amf/util"
	"github.com/omec-project/nas/v2"
	"github.com/omec-project/nas/v2/nasConvert"
	"github.com/omec-project/nas/v2/nasMessage"
	"github.com/omec-project/nas/v2/nasType"
	"github.com/omec-project/nas/v2/security"
	"github.com/omec-project/ngap/v2/ngapType"
	"github.com/omec-project/openapi/v2/Nnrf_NFDiscovery"
	"github.com/omec-project/openapi/v2/models"
	"github.com/omec-project/util/fsm"
)

const (
	S_NSSAI_CONGESTION        = "S-NSSAI_CONGESTION"
	DNN_CONGESTION            = "DNN_CONGESTION"
	PRIORITIZED_SERVICES_ONLY = "PRIORITIZED_SERVICES_ONLY"
	OUT_OF_LADN_SERVICE_AREA  = "OUT_OF_LADN_SERVICE_AREA"
	defaultDnn                = "internet"
)

var (
	sendDLNASTransport                    = gmm_message.SendDLNASTransport
	sendPendingDLNASTransport             = gmm_message.SendPendingDLNASTransport
	sendReleaseSmContextRequest           = consumer.SendReleaseSmContextRequest
	selectSmf                             = consumer.SelectSmf
	sendCreateSmContextRequest            = consumer.SendCreateSmContextRequest
	sendUpdateSmContextRequest            = consumer.SendUpdateSmContextRequest
	sendUpdateSmContextActivateUpCnxState = consumer.SendUpdateSmContextActivateUpCnxState
	sendUpdateSmContextChangeAccessType   = consumer.SendUpdateSmContextChangeAccessType
	getSubscribedNssaiForRegistration     = getSubscribedNssai
	communicateWithUDMForRegistration     = communicateWithUDM
	handleRequestedNssaiForRegistration   = handleRequestedNssai
	assignLadnInfoForRegistration         = assignLadnInfo
	sendSearchNFInstancesForRegistration  = consumer.SendSearchNFInstances
	amPolicyControlCreateForRegistration  = consumer.AMPolicyControlCreate
	sendRegistrationAcceptForRegistration = gmm_message.SendRegistrationAccept
	sendRegistrationRejectForRegistration = gmm_message.SendRegistrationReject
	sendServiceAcceptForServiceRequest    = sendServiceAccept
)

// removePendingPayloadFiles deletes the temp files openapi.Decode created for a pending
// message's binary parts.
//
// Payloads prefers the bytes captured when the message was stored and may never touch the
// files, but nothing else removes them: the producer already drains and removes them for
// the common case, so finding them gone here is expected, not a leak to warn about. One
// file per paged UE that predates payload capture, and a UE paged repeatedly leaves one per
// attempt.
func removePendingPayloadFiles(m *context.N1N2Message) {
	if m == nil {
		return
	}

	for _, f := range []*os.File{
		m.Request.GetBinaryDataN1Message(),
		m.Request.GetBinaryDataN2Information(),
	} {
		if err := util.CleanupBinaryTempFile(f); err != nil {
			logger.GmmLog.Warnf("could not remove a pending N1N2 message temp file: %+v", err)
		}
	}
}

// takePendingPayloads has m hold its N1 message and N2 information as bytes, in N1Msg and N2Info, and
// removes the files they may be in, so that m can be delivered again if this delivery fails.
func takePendingPayloads(m *context.N1N2Message) error {
	n1Msg, n2Info, err := m.Payloads()
	if err != nil {
		return err
	}
	m.N1Msg, m.N2Info = n1Msg, n2Info
	removePendingPayloadFiles(m)
	m.Request.BinaryDataN1Message, m.Request.BinaryDataN2Information = nil, nil
	return nil
}

// takeAccessChangeSetup returns the setup in response, the SMF's answer to the change of
// pending's session to 3GPP access: nil if the SMF asks for none, and an error if it asks for one
// but gives none that can be used.
//
// The session has been moved, so what is queued for its old access is out of date, and an N1
// message queued with that is discarded (TS 24.501 clauses 5.5.1.3.4 and 5.6.1.4.1). The setup
// returned replaces it in the pending message, in case it cannot be sent now. If the SMF asks for no
// setup the message is dropped, and if the setup cannot be used its delivery has failed.
func takeAccessChangeSetup(ue *context.AmfUe, pending *context.N1N2Message,
	response *models.UpdateSmContext200Response,
) ([]byte, error) {
	setup, err := util.ReadAndCleanupBinaryTempFile(response.GetBinaryDataN2SmInformation())
	responseJSON, _ := response.GetJsonDataOk()
	if responseJSON.GetN2SmInfoType() != models.N2SMINFOTYPE_PDU_RES_SETUP_REQ {
		clearDelivered(ue, pending)
		return nil, nil
	}
	if err != nil {
		failPending(ue, pending)
		return nil, fmt.Errorf("read N2 SM information: %w", err)
	}
	if len(setup) == 0 {
		failPending(ue, pending)
		return nil, errors.New("PDU session setup without N2 SM information")
	}

	pending.N1Msg, pending.N2Info = nil, setup
	if requestData, ok := pending.Request.GetJsonDataOk(); ok {
		requestData.N1MessageContainer = nil
	}
	return setup, nil
}

// pendingMessage returns the message pending for ue, or nil if there is none to deliver. If all that
// is left of it is to tell its sender that its delivery failed, pendingMessage starts that.
func pendingMessage(ue *context.AmfUe) *context.N1N2Message {
	pending := ue.N1N2Message
	if pending == nil || pending.FailureCause == "" {
		return pending
	}
	if callback.SendN1N2TransferFailureNotification(ue, pending.FailureCause) {
		clearDelivered(ue, pending)
	}
	return nil
}

// failPending gives up the delivery of pending, which has no content that can be delivered, and tells
// its sender. If that fails, pending is kept without its content for pendingMessage to try again.
func failPending(ue *context.AmfUe, pending *context.N1N2Message) {
	pending.FailureCause = models.N1N2MESSAGETRANSFERCAUSE_FAILURE_CAUSE_UNSPECIFIED
	removePendingPayloadFiles(pending)
	pending.Request.BinaryDataN1Message, pending.Request.BinaryDataN2Information = nil, nil
	pending.N1Msg, pending.N2Info = nil, nil
	if requestData, ok := pending.Request.GetJsonDataOk(); ok {
		requestData.N1MessageContainer, requestData.N2InfoContainer = nil, nil
	}
	pendingMessage(ue)
}

// checkPending returns pending with its payloads taken, or nil if there is none. If it cannot be
// delivered, because its content is unusable or its session is gone, checkPending gives it up and
// returns nil: that is no fault of the UE's request, which is answered as if nothing were pending.
func checkPending(ue *context.AmfUe, pending *context.N1N2Message) *context.N1N2Message {
	if pending == nil {
		return nil
	}
	// Take the payloads captured when the message was stored. Re-reading the request's binary fields
	// returns nothing and no error, so an empty payload used to travel to the RAN as a PDU Session
	// Resource Setup with no transfer in it.
	err := takePendingPayloads(pending)
	if err == nil && pending.N2Info != nil {
		requestData, _ := pending.Request.GetJsonDataOk()
		n2InfoContainer, _ := requestData.GetN2InfoContainerOk()
		// The SM information's session ID is mandatory; the request's is optional and may be absent
		// (TS 29.518 clauses 6.1.6.2.18 and 6.1.6.2.26).
		if smInfo, ok := n2InfoContainer.GetSmInfoOk(); !ok {
			err = errors.New("pending N2 information is not SM information")
		} else if _, exist := ue.SmContextFindByPDUSessionID(smInfo.GetPduSessionId()); !exist {
			err = errors.New("pdu session id does not exist")
		}
	}
	if err != nil {
		ue.GmmLog.Errorf("pending N1N2 message unusable: %+v", err)
		failPending(ue, pending)
		return nil
	}
	return pending
}

// pendingSetupSession returns the session that the N2 information in pending is for, or 0.
func pendingSetupSession(pending *context.N1N2Message) int32 {
	requestData, _ := pending.Request.GetJsonDataOk()
	n2InfoContainer, _ := requestData.GetN2InfoContainerOk()
	smInfo, _ := n2InfoContainer.GetSmInfoOk()
	return smInfo.GetPduSessionId()
}

// replacePendingSetup updates the setup in pending if its session is one of reactivated, the sessions
// that the accept about to be sent sets up, with the N2 information the SMF gave for each. What is
// queued is out of date then, and must not be delivered later if the accept cannot be sent.
func replacePendingSetup(ue *context.AmfUe, pending *context.N1N2Message, reactivated map[int32][]byte) {
	if pending == nil || ue.N1N2Message != pending {
		return
	}
	setup, ok := reactivated[pendingSetupSession(pending)]
	if !ok {
		return
	}
	if err := takePendingPayloads(pending); err != nil {
		ue.GmmLog.Errorf("pending N1N2 message unusable: %+v", err)
		failPending(ue, pending)
		return
	}
	pending.N2Info = setup
	requestData, _ := pending.Request.GetJsonDataOk()
	n2InfoContainer, _ := requestData.GetN2InfoContainerOk()
	smInfo, _ := n2InfoContainer.GetSmInfoOk()
	if n2InfoContent, ok := smInfo.GetN2InfoContentOk(); ok {
		n2InfoContent.SetNgapIeType(models.NGAPIETYPE_PDU_RES_SETUP_REQ)
	}
}

// supersedePendingSetup drops the setup in pending if its session is one of reactivated, which the
// accept just sent has set up: delivered later, the setup would set the session up again. An N1 message
// queued with the setup stays pending.
func supersedePendingSetup(ue *context.AmfUe, anType models.AccessType, pending *context.N1N2Message,
	reactivated map[int32][]byte,
) {
	if pending == nil || ue.N1N2Message != pending || pending.FailureCause != "" {
		return
	}
	pduSessionID := pendingSetupSession(pending)
	if _, ok := reactivated[pduSessionID]; !ok {
		return
	}
	if len(pending.N1Msg) == 0 {
		setupSent(ue, anType, pending)
		return
	}
	// The N1 message is sent for the request's session ID, which is optional and may have been given
	// with the N2 information only.
	requestData, _ := pending.Request.GetJsonDataOk()
	requestData.SetPduSessionId(pduSessionID)
	pending.N2Info, requestData.N2InfoContainer = nil, nil
}

// setupSent drops sent, a message whose setup the RAN has been sent, from ue, and keeps it with the
// connection until the gNB answers: that it does not know the UE is only learned then. It does nothing
// if sent is nil or no longer to be delivered.
func setupSent(ue *context.AmfUe, anType models.AccessType, sent *context.N1N2Message) {
	if sent == nil || ue.N1N2Message != sent || sent.FailureCause != "" {
		return
	}
	clearDelivered(ue, sent)
	if ranUe := ue.GetRanUe(anType); ranUe != nil {
		ranUe.SentPendingSetup = sent
	}
}

// clearDelivered drops delivered, a message the RAN has taken, from ue. It does nothing if delivered
// is nil, or if another message has been queued for the UE in the meantime. A message with a setup is
// dropped by setupSent.
//
// This and SendN1N2TransferFailureNotification end a delivery. Until one of them does, the message
// stays pending and whatever comes next delivers it: T3550 sending the accept again, the UE's
// REGISTRATION COMPLETE for an N1 message whose accept was sent, or the UE's next request. Other than
// that it is dropped only when there is nothing left to deliver: the SMF asks for no setup, or has
// given another one (supersedePendingSetup). Content that cannot be delivered is a failure to notify
// (failPending).
func clearDelivered(ue *context.AmfUe, delivered *context.N1N2Message) {
	if delivered != nil && ue.N1N2Message == delivered {
		ue.N1N2Message = nil
	}
}

// deliverPendingN1 sends the N1 message of pending, which has no N2 information, to the UE, and drops
// pending if it was sent. It is called once the accept has been sent, and reports whether pending is
// done with: false if it could not be sent. T3550 calls it again then, by when the delivery may have
// been given up.
func deliverPendingN1(ue *context.AmfUe, anType models.AccessType, pending *context.N1N2Message) bool {
	if ue.N1N2Message != pending || pending.FailureCause != "" {
		return true
	}
	ranUe := ue.GetRanUe(anType)
	requestData, _ := pending.Request.GetJsonDataOk()
	n1MessageContainer, _ := requestData.GetN1MessageContainerOk()
	sent := true
	switch n1MessageContainer.GetN1MessageClass() {
	case models.N1MESSAGECLASS_SM:
		sent = sendPendingDLNASTransport(ranUe, anType, nasMessage.PayloadContainerTypeN1SMInfo,
			pending.N1Msg, requestData.GetPduSessionId(), 0, nil, 0)
	case models.N1MESSAGECLASS_LPP:
		sent = sendPendingDLNASTransport(ranUe, anType, nasMessage.PayloadContainerTypeLPP, pending.N1Msg, 0, 0, nil, 0)
	case models.N1MESSAGECLASS_SMS:
		sent = sendPendingDLNASTransport(ranUe, anType, nasMessage.PayloadContainerTypeSMS, pending.N1Msg, 0, 0, nil, 0)
	case models.N1MESSAGECLASS_UPDP:
		sent = sendPendingDLNASTransport(ranUe, anType, nasMessage.PayloadContainerTypeUEPolicy, pending.N1Msg, 0, 0, nil, 0)
	}
	if sent {
		clearDelivered(ue, pending)
	}
	return sent
}

// deliverPendingN1OnComplete delivers the pending N1 message that could not be sent after the
// Registration Accept the UE has now answered. T3550 has been stopped, so nothing else sends it before
// the UE's next request. Like the accept, it leaves a pending message alone if the UE's registration
// request had no Allowed PDU session status.
func deliverPendingN1OnComplete(ue *context.AmfUe, anType models.AccessType) {
	pending := ue.N1N2Message
	if pending == nil || pending.FailureCause != "" || ue.RegistrationRequest.AllowedPDUSessionStatus == nil {
		return
	}
	if err := takePendingPayloads(pending); err != nil {
		ue.GmmLog.Errorf("pending N1N2 message unusable: %+v", err)
		failPending(ue, pending)
		return
	}
	if pending.N2Info == nil {
		deliverPendingN1(ue, anType, pending)
	}
}

// reportUEPolicyComplete is the Lawful Interception hook for an uplink UE policy container,
// reached through a package variable so a test can observe that the transport handler raises
// it. Production behaviour is the same function.
var reportUEPolicyComplete = lawfulintercept.ReportUEPolicyComplete

// reportRegistration is the Lawful Interception hook for a completed registration, reached
// through a package variable so a test can observe which handler raises it. Production
// behaviour is the same function.
var reportRegistration = lawfulintercept.ReportRegistration

// reportDeregistration and reportIdentifierDeassociation are the Lawful Interception hooks for a
// deregistration and the identifier binding it releases, reached through package variables so a
// test can observe them and the arguments they are handed. Production behaviour is the same
// functions.
var (
	reportDeregistration          = lawfulintercept.ReportDeregistration
	reportIdentifierDeassociation = lawfulintercept.ReportIdentifierDeassociation
)

// reportAbortedRegistration is the Lawful Interception hook for a registration procedure that
// ends with the access deregistered or the UE removed, reached through a package variable so a
// test can observe which paths raise it. Production behaviour is the same function.
var reportAbortedRegistration = lawfulintercept.ReportAbortedRegistration

// reportServiceAccept is the Lawful Interception hook for a SERVICE ACCEPT, reached through a
// package variable so a test can observe the service type it is handed. Production behaviour is
// the same function.
var reportServiceAccept = lawfulintercept.ReportServiceAccept

func HandleULNASTransport(ctx ctxt.Context, ue *context.AmfUe, anType models.AccessType,
	ulNasTransport *nasMessage.ULNASTransport,
) error {
	ue.GmmLog.Infoln("Handle UL NAS Transport")

	if ue.MacFailed {
		return fmt.Errorf("NAS message integrity check failed")
	}

	switch ulNasTransport.GetPayloadContainerType() {
	// TS 24.501 5.4.5.2.3 case a)
	case nasMessage.PayloadContainerTypeN1SMInfo:
		return transport5GSMMessage(ctx, ue, anType, ulNasTransport)
	case nasMessage.PayloadContainerTypeSMS:
		return fmt.Errorf("PayloadContainerTypeSMS has not been implemented yet in UL NAS TRANSPORT")
	case nasMessage.PayloadContainerTypeLPP:
		return fmt.Errorf("PayloadContainerTypeLPP has not been implemented yet in UL NAS TRANSPORT")
	case nasMessage.PayloadContainerTypeSOR:
		return fmt.Errorf("PayloadContainerTypeSOR has not been implemented yet in UL NAS TRANSPORT")
	case nasMessage.PayloadContainerTypeUEPolicy:
		ue.GmmLog.Infoln("AMF Transfer UEPolicy To PCF")
		policy := ulNasTransport.GetPayloadContainerContents()
		callback.SendN1MessageNotify(ue, models.N1MESSAGECLASS_UPDP, policy, nil)
		// Lawful Interception: the uplink half, where a MANAGE UE POLICY COMPLETE triggers
		// the record. The COMMAND it carries is noted on the downlink, in
		// BuildDLNASTransport.
		reportUEPolicyComplete(ue, policy)
	case nasMessage.PayloadContainerTypeUEParameterUpdate:
		ue.GmmLog.Infoln("AMF Transfer UEParameterUpdate To UDM")
		upuMac, err := nasConvert.UpuAckToModels(ulNasTransport.GetPayloadContainerContents())
		if err != nil {
			return err
		}
		err = consumer.PutUpuAck(ctx, ue, upuMac)
		if err != nil {
			return err
		}
		ue.GmmLog.Debugf("UpuMac[%s] in UPU ACK NAS Msg", upuMac)
	case nasMessage.PayloadContainerTypeMultiplePayload:
		return fmt.Errorf("PayloadContainerTypeMultiplePayload has not been implemented yet in UL NAS TRANSPORT")
	}
	return nil
}

func transport5GSMMessage(
	ctx ctxt.Context,
	ue *context.AmfUe,
	anType models.AccessType,
	ulNasTransport *nasMessage.ULNASTransport,
) error {
	ue.GmmLog.Infoln("transport 5GSM Message to SMF")

	smMsg := ulNasTransport.GetPayloadContainerContents()

	pduID, err := pduSessionIDFromUL(ulNasTransport)
	if err != nil {
		return err
	}

	if ulNasTransport.OldPDUSessionID != nil {
		ue.GmmLog.Warnln("ssc mode 3 not supported; not forwarding payload")
		if err := sendNotForwarded(ue, anType, smMsg, pduID); err != nil {
			return fmt.Errorf("ssc mode3 operation has not been implemented yet: %w", err)
		}
		return fmt.Errorf("ssc mode3 operation has not been implemented yet")
	}

	smCtx, has := ue.SmContextFindByPDUSessionID(pduID)
	requestType := ulNasTransport.RequestType

	if isEmergencyRequest(requestType) {
		ue.GmmLog.Warnln("emergency PDU Session is not supported")
		if err := sendNotForwarded(ue, anType, smMsg, pduID); err != nil {
			ue.GmmLog.Warnf("sendNotForwarded failed (anType=%s, pduID=%d): %v", anType, pduID, err)
		}
		return nil
	}

	// A Request type of "initial request" only means "establish a new session" when the
	// payload actually is one. Per TS 24.501 subclause 5.4.5.2.2 the Request type IE is carried
	// on a PDU SESSION MODIFICATION REQUEST as well, so a UE that sets "initial request" there
	// would otherwise have its established session discarded here and released below.
	//
	// Guarded on `has` as well as on the Request type, and in that order: only a request against
	// a session that already exists can be misclassified, and both readers below are reached only
	// when one does. A genuine first establishment is the common case on this hot path and must
	// not pay for a decode whose answer it never consults.
	establishmentOnExistingSession := has && isInitialRequest(requestType) &&
		isEstablishmentRequestFromUE(smMsg, ue)

	if establishmentOnExistingSession {
		ue.SmContextList.Delete(pduID)
		has, smCtx = false, nil
	}

	if !has && is5GSMStatusFromUE(smMsg, ue) {
		return nil
	}

	if has {
		if requestType == nil {
			return forward5GSMMessageToSMF(ctx, ue, anType, pduID, smCtx, smMsg)
		}

		switch requestType.GetRequestTypeValue() {
		case nasMessage.ULNASTransportRequestTypeInitialRequest:
			if !establishmentOnExistingSession {
				// Request type says "initial request" but the payload is not an establishment
				// request. Forward it and let the SMF answer; releasing the session here would
				// punish the subscriber for the UE's malformed signalling.
				//
				// This condition is always true as the code stands: an establishment request on an
				// existing session is consumed by the delete above, which clears `has` and so skips
				// this switch entirely. It is written as a condition rather than dropped because
				// what follows it tears down a working session, and that call should depend on the
				// payload check explicitly rather than on the reachability of a block above it.
				ue.GmmLog.Warnf("request type is initial request but payload is not a PDU session establishment request (pdu session id: %d); forwarding to SMF", pduID)
				return forward5GSMMessageToSMF(ctx, ue, anType, pduID, smCtx, smMsg)
			}
			return releaseDuplicatePDUSession(ctx, ue, anType, pduID, smCtx, smMsg, ulNasTransport)

		case nasMessage.ULNASTransportRequestTypeExistingPduSession:
			if ue.InAllowedNssai(smCtx.Snssai(), anType) {
				return forward5GSMMessageToSMF(ctx, ue, anType, pduID, smCtx, smMsg)
			}
			ue.GmmLog.Errorf("s-nssai[%v] is not allowed for access type[%s] (pdu session id: %d)",
				smCtx.Snssai(), anType, pduID)
			if err := sendNotForwarded(ue, anType, smMsg, pduID); err != nil {
				ue.GmmLog.Warnf("sendNotForwarded failed (anType=%s, pduID=%d): %v", anType, pduID, err)
			}
			return nil

		default:
			return forward5GSMMessageToSMF(ctx, ue, anType, pduID, smCtx, smMsg)
		}
	}

	if requestType == nil {
		return nil
	}

	switch requestType.GetRequestTypeValue() {
	case nasMessage.ULNASTransportRequestTypeInitialRequest:
		snssai, err := pickSnssai(ulNasTransport, ue, anType)
		if err != nil {
			return err
		}
		dnn := pickDNN(ulNasTransport, ue, snssai)

		newSmCtx, cause, err := selectSmf(ctx, ue, anType, pduID, snssai, dnn)
		if err != nil {
			ue.GmmLog.Errorf("select SMF failed: %+v", err)
			m := new(nas.Message)
			if err = m.PlainNasDecode(&smMsg); err != nil {
				ue.GmmLog.Errorf("could not decode NAS message: %v", err)
				return fmt.Errorf("failed SMF selection process: could not decode NAS message: %w", err)
			}
			if m.GsmHeader.GetMessageType() != nas.MsgTypePDUSessionEstablishmentRequest {
				ue.GmmLog.Errorf("expected PDU Session Establishment Request (%+v), got %+v", nas.MsgTypePDUSessionEstablishmentRequest, m.GsmHeader.GetMessageType())
				return fmt.Errorf("failed SMF selection process: expected PDU Session Establishment Request, got %d", m.GsmHeader.GetMessageType())
			}
			pti := m.PDUSessionEstablishmentRequest.GetPTI()
			m.GsmHeader.SetMessageType(nas.MsgTypePDUSessionEstablishmentReject)
			m.PDUSessionEstablishmentRequest = nil
			m.PDUSessionEstablishmentReject = nasMessage.NewPDUSessionEstablishmentReject(0x0)
			m.PDUSessionEstablishmentReject.SetMessageType(nas.MsgTypePDUSessionEstablishmentReject)
			m.PDUSessionEstablishmentReject.SetExtendedProtocolDiscriminator(nasMessage.Epd5GSSessionManagementMessage)
			m.PDUSessionEstablishmentReject.SetPDUSessionID(uint8(pduID))
			m.PDUSessionEstablishmentReject.SetPTI(pti)
			m.PDUSessionEstablishmentReject.SetCauseValue(cause)
			var nasPdu []byte
			nasPdu, err = m.PlainNasEncode()
			if err != nil {
				ue.GmmLog.Errorf("error encoding NAS message: %+v", err)
				return fmt.Errorf("failed SMF selection process: error encoding NAS message: %w", err)
			}
			sendDLNASTransport(ue.GetRanUe(anType), anType, nasMessage.PayloadContainerTypeN1SMInfo,
				nasPdu, pduID, cause, nil, 0)
			return nil
		}

		_, smCtxRef, errResp, prob, err := sendCreateSmContextRequest(ctx, ue, newSmCtx, nil, smMsg)
		if err != nil {
			ue.GmmLog.Errorf("createSmContextRequest Error: %+v", err)
			return nil
		}
		if prob != nil {
			return fmt.Errorf("failed to create smContext[pduSessionID: %d], Error[%v]", pduID, prob)
		}
		if errResp != nil {
			ue.GmmLog.Warnf("pdu session establishment request is rejected by SMF[pduSessionId:%d]", pduID)
			binaryDataN1SmMessage, err := util.ReadAndCleanupBinaryTempFile(errResp.GetBinaryDataN1SmMessage())
			if err != nil {
				ue.GmmLog.Errorf("could not read N1 SM message: %v", err)
				return fmt.Errorf("could not read N1 SM message: %w", err)
			}
			// The SMF can refuse without attaching a reject, in which case its response
			// carries jsonData alone. There is nothing to relay then, and an empty
			// payload container is not a message the UE can act on.
			if len(binaryDataN1SmMessage) == 0 {
				ue.GmmLog.Warnf("SMF rejection carries no N1 SM message[pduSessionId:%d]", pduID)
				return nil
			}
			sendDLNASTransport(ue.GetRanUe(anType), anType, nasMessage.PayloadContainerTypeN1SMInfo,
				binaryDataN1SmMessage, pduID, 0, nil, 0)
			return nil
		}

		newSmCtx.SetSmContextRef(smCtxRef)
		newSmCtx.SetUserLocation(ue.GetLocation())
		ue.StoreSmContext(pduID, newSmCtx)
		ue.GmmLog.Infof("create smContext[pduSessionID: %d] Success", pduID)
		ue.PublishUeCtxtInfo(anType)
		return nil

	case nasMessage.ULNASTransportRequestTypeModificationRequest,
		nasMessage.ULNASTransportRequestTypeExistingPduSession:
		if ue.UeContextInSmfData == nil {
			if err := sendNotForwarded(ue, anType, smMsg, pduID); err != nil {
				ue.GmmLog.Warnf("sendNotForwarded failed (anType=%s, pduID=%d): %v", anType, pduID, err)
			}
			return nil
		}
		pid := fmt.Sprintf("%d", pduID)
		ueInSmf, ok := ue.UeContextInSmfData.GetPduSessions()[pid]
		if !ok {
			if err := sendNotForwarded(ue, anType, smMsg, pduID); err != nil {
				ue.GmmLog.Warnf("sendNotForwarded failed (anType=%s, pduID=%d): %v", anType, pduID, err)
			}
			return nil
		}

		smCtx = context.NewSmContext(pduID)
		smCtx.SetAccessType(anType)
		smCtx.SetSmfID(ueInSmf.GetSmfInstanceId())
		smCtx.SetDnn(ueInSmf.GetDnn())
		smCtx.SetPlmnID(ueInSmf.GetPlmnId())
		ue.StoreSmContext(pduID, smCtx)

		return forward5GSMMessageToSMF(ctx, ue, anType, pduID, smCtx, smMsg)

	default:
		return nil
	}
}

func pduSessionIDFromUL(ul *nasMessage.ULNASTransport) (int32, error) {
	if ul.PduSessionID2Value == nil {
		return 0, errors.New("pdu session id is nil")
	}
	return int32(ul.GetPduSessionID2Value()), nil
}

func isEmergencyRequest(rt *nasType.RequestType) bool {
	if rt == nil {
		return false
	}
	switch rt.GetRequestTypeValue() {
	case nasMessage.ULNASTransportRequestTypeInitialEmergencyRequest,
		nasMessage.ULNASTransportRequestTypeExistingEmergencyPduSession:
		return true
	default:
		return false
	}
}

func isInitialRequest(requestType *nasType.RequestType) bool {
	return requestType != nil && requestType.GetRequestTypeValue() == nasMessage.ULNASTransportRequestTypeInitialRequest
}

func is5GSMStatusFromUE(smMsg []byte, ue *context.AmfUe) bool {
	if len(smMsg) == 0 {
		return false
	}
	msg := new(nas.Message)
	if err := msg.PlainNasDecode(&smMsg); err != nil {
		ue.GmmLog.Errorf("could not decode Nas message: %v", err)
		return false
	}
	if msg.GsmMessage != nil && msg.Status5GSM != nil {
		ue.GmmLog.Warnf("received 5GSM Status message from UE, cause: %d", msg.Status5GSM.GetCauseValue())
		return true
	}
	return false
}

// isEstablishmentRequestFromUE reports whether the N1 SM payload is a PDU SESSION
// ESTABLISHMENT REQUEST. The Request type IE alone cannot answer that: it is carried on a
// PDU SESSION MODIFICATION REQUEST too, and only the payload says which procedure the UE
// is running.
func isEstablishmentRequestFromUE(smMsg []byte, ue *context.AmfUe) bool {
	if len(smMsg) == 0 {
		return false
	}
	msg := new(nas.Message)
	if err := msg.PlainNasDecode(&smMsg); err != nil {
		ue.GmmLog.Errorf("could not decode Nas message: %v", err)
		return false
	}
	// The order of these two operands is load-bearing. nas.Message embeds *GsmMessage, which
	// embeds GsmHeader by value, so msg.GsmHeader dereferences the pointer — reading it when
	// GsmMessage is nil panics. The short circuit is the nil check.
	return msg.GsmMessage != nil &&
		msg.GsmHeader.GetMessageType() == nas.MsgTypePDUSessionEstablishmentRequest
}

func sendNotForwarded(ue *context.AmfUe, anType models.AccessType, smMsg []byte, pduID int32) error {
	ranUe := ue.GetRanUe(anType)
	if ranUe == nil {
		err := fmt.Errorf("no RAN UE for access %s, cannot send DL NAS Transport (pdu=%d)", anType, pduID)
		ue.GmmLog.Warn(err.Error())
		return err
	}
	sendDLNASTransport(ranUe, anType, nasMessage.PayloadContainerTypeN1SMInfo,
		smMsg, pduID, nasMessage.Cause5GMMPayloadWasNotForwarded, nil, 0)
	return nil
}

func releaseDuplicatePDUSession(
	ctx ctxt.Context,
	ue *context.AmfUe,
	anType models.AccessType,
	pduID int32,
	smCtx *context.SmContext,
	smMsg []byte,
	ulNasTransport *nasMessage.ULNASTransport,
) error {
	smCtx.StoreULNASTransport(ulNasTransport)

	update := models.NewSmContextUpdateData()
	update.SetRelease(true)
	update.SetCause(models.CAUSE_REL_DUE_TO_DUPLICATE_SESSION_ID)
	update.SetSmContextStatusUri(fmt.Sprintf("%s/namf-callback/v1/smContextStatus/%s/%d",
		ue.ServingAMF.GetIPv4Uri(), ue.GetGuti(), pduID))
	ue.GmmLog.Warnf("duplicated PDU session ID[%d]", pduID)
	smCtx.SetDuplicatedPduSessionID(true)

	resp, _, _, err := consumer.SendUpdateSmContextRequest(ctx, smCtx, *update, nil, nil)
	if err != nil {
		return err
	}
	if resp == nil {
		err = fmt.Errorf("pdu session ID[%d] can't be released in DUPLICATE_SESSION_ID case", pduID)
		ue.GmmLog.Errorln(err)
		if err = sendNotForwarded(ue, anType, smMsg, pduID); err != nil {
			ue.GmmLog.Warnf("sendNotForwarded failed (anType=%s, pduID=%d): %v", anType, pduID, err)
		}
		return nil
	}

	smCtx.SetUserLocation(ue.GetLocation())
	n2, err := util.ReadAndCleanupBinaryTempFile(resp.GetBinaryDataN2SmInformation())
	if err != nil {
		ue.GmmLog.Errorf("could not read N2 SM information: %v", err)
		return fmt.Errorf("could not read N2 SM information: %w", err)
	}
	if n2 != nil {
		jsonData, _ := resp.GetJsonDataOk()
		switch jsonData.GetN2SmInfoType() {
		case models.N2SMINFOTYPE_PDU_RES_REL_CMD:
			ue.GmmLog.Debugln("AMF transfer NGAP PDU session resource release command from SMF")
			var list ngapType.PDUSessionResourceToReleaseListRelCmd
			ngap_message.AppendPDUSessionResourceToReleaseListRelCmd(&list, pduID, n2)
			ngap_message.SendPDUSessionResourceReleaseCommand(ue.GetRanUe(anType), nil, list)
		}
	}
	return nil
}

func pickSnssai(ulNasTransport *nasMessage.ULNASTransport, ue *context.AmfUe, anType models.AccessType) (models.Snssai, error) {
	if ulNasTransport.SNSSAI != nil {
		return nasconv.SnssaiToModels(ulNasTransport.SNSSAI), nil
	}
	if allowed := ue.GetAllowedNssai(anType); len(allowed) > 0 {
		return allowed[0].GetAllowedSnssai(), nil
	}
	return models.Snssai{}, errors.New("ue doesn't have allowedNssai")
}

func pickDNN(ulNasTransport *nasMessage.ULNASTransport, ue *context.AmfUe, snssai models.Snssai) string {
	if ulNasTransport.DNN != nil {
		return string(ulNasTransport.GetDNN())
	}

	if ue.SmfSelectionData != nil {
		key := util.SnssaiModelsToHex(snssai)
		if info, ok := ue.SmfSelectionData.GetSubscribedSnssaiInfos()[key]; ok {
			for _, d := range info.GetDnnInfos() {
				if d.GetDefaultDnnIndicator() {
					return *d.GetDnn().String
				}
			}
		}
	}

	if len(ue.ServingAMF.SupportDnnLists) > 0 {
		ue.GmmLog.Warnf("subscription context obtained from UDM does not contain the DNN, using %s", ue.ServingAMF.SupportDnnLists[0])
		return ue.ServingAMF.SupportDnnLists[0]
	}
	ue.GmmLog.Warnf("subscription context obtained from UDM does not contain the DNN, using %s", defaultDnn)
	return defaultDnn
}

func forward5GSMMessageToSMF(
	ctx ctxt.Context,
	ue *context.AmfUe,
	accessType models.AccessType,
	pduSessionID int32,
	smContext *context.SmContext,
	smMessage []byte,
) error {
	n1SmMsg := models.NewRefToBinaryData("N1SmMsg")
	smContextUpdateData := models.SmContextUpdateData{
		N1SmMsg: n1SmMsg,
	}
	smContextUpdateData.SetPei(ue.GetPei())
	// A copy, not &ue.Location: that field is guarded by identityMu and read from other goroutines.
	if location := ue.GetLocation(); !context.CompareUserLocation(location, smContext.UserLocation()) {
		smContextUpdateData.SetUeLocation(location)
	}

	if accessType != smContext.AccessType() {
		smContextUpdateData.SetAnType(accessType)
	}

	response, errResponse, problemDetail, err := sendUpdateSmContextRequest(ctx, smContext,
		smContextUpdateData, smMessage, nil)

	if err != nil {
		// TODO: error handling
		ue.GmmLog.Errorf("update SMContext error [pduSessionID: %d], Error[%v]", pduSessionID, err)
		return nil
	} else if problemDetail != nil {
		ue.GmmLog.Errorf("update SMContext failed [pduSessionID: %d], problem[%v]", pduSessionID, problemDetail)
		return nil
	} else if errResponse != nil {
		errJSON := errResponse.GetJsonData()
		errDetail := errJSON.GetError()
		n1Msg, err := util.ReadAndCleanupBinaryTempFile(errResponse.GetBinaryDataN1SmMessage())
		if err != nil {
			ue.GmmLog.Errorf("could not read N1 SM message: %v", err)
			return fmt.Errorf("could not read N1 SM message: %w", err)
		}
		ue.GmmLog.Warnf("PDU Session Modification Procedure is rejected by SMF[pduSessionId:%d], Error[%s]",
			pduSessionID, errDetail.GetCause())
		if len(n1Msg) > 0 {
			sendDLNASTransport(ue.GetRanUe(accessType), accessType, nasMessage.PayloadContainerTypeN1SMInfo,
				n1Msg, pduSessionID, 0, nil, 0)
		}
		// TODO: handle n2 info transfer
	} else if response != nil {
		// update SmContext in AMF
		smContext.SetAccessType(accessType)
		smContext.SetUserLocation(ue.GetLocation())

		responseData := response.GetJsonData()
		var n1Msg []byte
		n2SmInfo, err := util.ReadAndCleanupBinaryTempFile(response.GetBinaryDataN2SmInformation())
		if err != nil {
			ue.GmmLog.Errorf("could not read N2 SM information: %v", err)
			return fmt.Errorf("could not read N2 SM information: %w", err)
		}
		if response.GetBinaryDataN1SmMessage() != nil {
			ue.GmmLog.Debug("Receive N1 SM Message from SMF")
			binaryDataN1SmMessage, err := util.ReadAndCleanupBinaryTempFile(response.GetBinaryDataN1SmMessage())
			if err != nil {
				ue.GmmLog.Errorf("could not read N1 SM message: %v", err)
				return fmt.Errorf("could not read N1 SM message: %w", err)
			}
			n1Msg, err = gmm_message.BuildDLNASTransport(ue, accessType, nasMessage.PayloadContainerTypeN1SMInfo,
				binaryDataN1SmMessage, uint8(pduSessionID), nil, nil, 0)
			if err != nil {
				return err
			}
		}

		if response.HasBinaryDataN2SmInformation() {
			ue.GmmLog.Debugf("Receive N2 SM Information[%s] from SMF", responseData)
			switch responseData.GetN2SmInfoType() {
			case models.N2SMINFOTYPE_PDU_RES_MOD_REQ:
				list := ngapType.PDUSessionResourceModifyListModReq{}
				ngap_message.AppendPDUSessionResourceModifyListModReq(&list, pduSessionID, n1Msg, n2SmInfo)
				ngap_message.SendPDUSessionResourceModifyRequest(ue.GetRanUe(accessType), list)
			case models.N2SMINFOTYPE_PDU_RES_REL_CMD:
				list := ngapType.PDUSessionResourceToReleaseListRelCmd{}
				ngap_message.AppendPDUSessionResourceToReleaseListRelCmd(&list, pduSessionID, n2SmInfo)
				ngap_message.SendPDUSessionResourceReleaseCommand(ue.GetRanUe(accessType), n1Msg, list)
			default:
				return fmt.Errorf("error N2 SM information type[%s]", responseData.GetN2SmInfoType())
			}
		} else if n1Msg != nil {
			ue.GmmLog.Debugf("AMF forward Only N1 SM Message to UE")
			ngap_message.SendDownlinkNasTransport(ue.GetRanUe(accessType), n1Msg, nil)
		}
	}
	ue.PublishUeCtxtInfo(accessType)
	return nil
}

// Handle cleartext IEs of Registration Request, which cleattext IEs defined in TS 24.501 4.4.6
func HandleRegistrationRequest(ctx ctxt.Context, ue *context.AmfUe, anType models.AccessType, procedureCode int64,
	registrationRequest *nasMessage.RegistrationRequest,
) error {
	var guamiFromUeGuti models.Guami
	amfSelf := context.AMF_Self()

	if ue == nil {
		return fmt.Errorf("AmfUe is nil")
	}

	ue.GmmLog.Infoln("handle Registration Request")

	ranUe := ue.GetRanUe(anType)
	if ranUe == nil {
		return fmt.Errorf("RanUe[%v] is nil", anType)
	}

	// MacFailed is set if plain Registration Request message received with GUTI/SUCI or
	// integrity protected Registration Reguest message received but mac verification Failed
	if ue.MacFailed {
		amfSelf.ReAllocateGutiToUe(ue)
		ue.SecurityContextAvailable = false
	}

	ue.SetOnGoing(anType, &context.OnGoingProcedureWithPrio{
		Procedure: context.OnGoingProcedureRegistration,
	})

	if ue.T3513 != nil {
		ue.T3513.Stop()
		ue.T3513 = nil // clear the timer
	}
	if ue.T3565 != nil {
		ue.T3565.Stop()
		ue.T3565 = nil // clear the timer
	}

	// TS 24.501 8.2.6.21: if the UE is sending a REGISTRATION REQUEST message as an initial NAS message,
	// the UE has a valid 5G NAS security context and the UE needs to send non-cleartext IEs
	// TS 24.501 4.4.6: When the UE sends a REGISTRATION REQUEST or SERVICE REQUEST message that includes a NAS message
	// container IE, the UE shall set the security header type of the initial NAS message to "integrity protected"
	if registrationRequest.NASMessageContainer != nil {
		contents := registrationRequest.GetNASMessageContainerContents()

		// TS 24.501 4.4.6: When the UE sends a REGISTRATION REQUEST or SERVICE REQUEST message that includes a NAS
		// message container IE, the UE shall set the security header type of the initial NAS message to
		// "integrity protected"; then the AMF shall decipher the value part of the NAS message container IE
		err := security.NASEncrypt(ue.CipheringAlg, ue.KnasEnc, ue.ULCount.Get(), nas_security.GetBearerType(anType),
			security.DirectionUplink, contents)
		if err != nil {
			ue.SecurityContextAvailable = false
		} else {
			m := nas.NewMessage()
			if err := m.GmmMessageDecode(&contents); err != nil {
				return err
			}

			messageType := m.GmmHeader.GetMessageType()
			if messageType != nas.MsgTypeRegistrationRequest {
				return errors.New("the payload of NAS Message Container is not Registration Request")
			}
			// TS 24.501 4.4.6: The AMF shall consider the NAS message that is obtained from the NAS message container
			// IE as the initial NAS message that triggered the procedure
			registrationRequest = m.RegistrationRequest
		}
		// TS 33.501 6.4.6 step 3: if the initial NAS message was protected but did not pass the integrity check
		ue.RetransmissionOfInitialNASMsg = ue.MacFailed
	}

	ue.RegistrationRequest = registrationRequest
	ue.SetRegistrationType5GS(registrationRequest.GetRegistrationType5GS())
	switch ue.GetRegistrationType5GS() {
	case nasMessage.RegistrationType5GSInitialRegistration:
		ue.GmmLog.Debugf("RegistrationType: Initial Registration")
	case nasMessage.RegistrationType5GSMobilityRegistrationUpdating:
		ue.GmmLog.Debugf("RegistrationType: Mobility Registration Updating")
	case nasMessage.RegistrationType5GSPeriodicRegistrationUpdating:
		ue.GmmLog.Debugf("RegistrationType: Periodic Registration Updating")
	case nasMessage.RegistrationType5GSEmergencyRegistration:
		return fmt.Errorf("not Supportted RegistrationType: Emergency Registration")
	case nasMessage.RegistrationType5GSReserved:
		ue.SetRegistrationType5GS(nasMessage.RegistrationType5GSInitialRegistration)
		ue.GmmLog.Debugf("RegistrationType: Reserved")
	default:
		ue.GmmLog.Debugf("RegistrationType: %v, chage state to InitialRegistration", ue.GetRegistrationType5GS())
		ue.SetRegistrationType5GS(nasMessage.RegistrationType5GSInitialRegistration)
	}

	mobileIdentity5GSContents := registrationRequest.GetMobileIdentity5GSContents()
	if len(mobileIdentity5GSContents) == 0 {
		return fmt.Errorf("empty MobileIdentity5GS contents in Registration Request")
	}
	ue.IdentityTypeUsedForRegistration = nasConvert.GetTypeOfIdentity(mobileIdentity5GSContents[0])
	// A registration by another identity used no SUCI, so the LI records it produces carry none.
	if ue.IdentityTypeUsedForRegistration != nasMessage.MobileIdentity5GSTypeSuci {
		ue.SetSuciRaw(nil)
	}
	switch ue.IdentityTypeUsedForRegistration { // get type of identity
	case nasMessage.MobileIdentity5GSTypeNoIdentity:
		ue.GmmLog.Debugf("No Identity")
	case nasMessage.MobileIdentity5GSTypeSuci:
		var plmnId string
		var err error
		ue.Suci, plmnId, err = nasConvert.SuciToString(mobileIdentity5GSContents)
		if err != nil {
			return fmt.Errorf("decode SUCI failed: %w", err)
		}
		// The LI point of interception needs the SUCI members, and the string above
		// cannot be parsed back into them without loss — see amf/lawfulintercept.
		ue.SetSuciRaw(mobileIdentity5GSContents)
		plmnID, err := util.PlmnIdStringToModels(plmnId)
		if err != nil {
			err = fmt.Errorf("invalid SUCI: %w", err)
			ue.GmmLog.Errorln(err)
			return err
		}
		ue.PlmnId = plmnID
		ue.GmmLog.Debugf("SUCI: %s", ue.Suci)
	case nasMessage.MobileIdentity5GSType5gGuti:
		guamiFromUeGutiTmp, guti := nasconv.GutiToString(mobileIdentity5GSContents)
		guamiFromUeGuti = guamiFromUeGutiTmp
		ue.GmmLog.Debugf("GUTI: %s", guti)
		guamiMatched := false
		for _, servedGuami := range amfSelf.ServedGuamiList {
			if reflect.DeepEqual(guamiFromUeGuti, servedGuami) {
				guamiMatched = true
				break
			}
		}
		if guamiMatched {
			ue.SetGuti(guti)
			ue.ServingAmfChanged = false
		} else {
			ue.GmmLog.Warnf("GUAMI mismatch/not-served GUAMI from UE")
			ue.GmmLog.Debugf("Serving AMF has changed but 5G-Core is not supporting for now")
			ue.ServingAmfChanged = false
		}
	case nasMessage.MobileIdentity5GSTypeImei:
		imei := nasConvert.PeiToString(mobileIdentity5GSContents)
		ue.SetPei(imei)
		ue.GmmLog.Debugf("PEI: %s", imei)
	case nasMessage.MobileIdentity5GSTypeImeisv:
		imeisv := nasConvert.PeiToString(mobileIdentity5GSContents)
		ue.SetPei(imeisv)
		ue.GmmLog.Debugf("PEI: %s", imeisv)
	}

	// NgKsi: TS 24.501 9.11.3.32
	switch registrationRequest.GetTSC() {
	case nasMessage.TypeOfSecurityContextFlagNative:
		ue.NgKsi.SetTsc(models.SCTYPE_NATIVE)
	case nasMessage.TypeOfSecurityContextFlagMapped:
		ue.NgKsi.SetTsc(models.SCTYPE_MAPPED)
	}
	ue.NgKsi.SetKsi(int32(registrationRequest.NgksiAndRegistrationType5GS.GetNasKeySetIdentifiler()))
	if ue.NgKsi.GetTsc() == models.SCTYPE_NATIVE && ue.NgKsi.GetKsi() != 7 {
	} else {
		ue.NgKsi.SetTsc(models.SCTYPE_NATIVE)
		ue.NgKsi.SetKsi(0)
	}

	// Copy UserLocation from ranUe. The setters take identityMu, because the
	// Namf_EventExposure, Namf_Location, Namf_MT and OAM handlers read these fields
	// on their own HTTP goroutines while this procedure runs.
	ue.SetLocation(ranUe.Location)
	ue.SetTai(ranUe.Tai)

	// Set ue.RatType from the access type. Without this, ue.RatType stays
	// empty during normal registration and downstream SBI consumers
	// (Nsmf_PDUSession CreateSMContext, Namf_Communication, location and
	// MT services) send an empty ratType.
	//
	// Decided from ranUe rather than from ue, whose copies were just taken from it,
	// so that the derivation does not read fields this goroutine has published to
	// the handlers. Seeded with the current value because neither switch has a
	// default: an access type that matches no arm must leave RatType as it was.
	ratType := ue.GetRatType()
	switch anType {
	case models.ACCESSTYPE__3_GPP_ACCESS:
		switch {
		case ranUe.Location.HasNrLocation():
			ratType = models.RATTYPE_NR
		case ranUe.Location.HasEutraLocation():
			ratType = models.RATTYPE_EUTRA
		}
	case models.ACCESSTYPE_NON_3_GPP_ACCESS:
		ratType = models.RATTYPE_WLAN
	}

	// Rel-18 NR-NTN: if the serving RAN advertised RATInformation for this
	// TAC at NGSetup, upgrade the generic NR RatType to the orbit-specific
	// value (NR_LEO/NR_MEO/NR_GEO/NR_OTHER_SAT) per 3GPP TS 29.571.
	if ratType == models.RATTYPE_NR && ranUe.Ran != nil {
		if ratInfo := ranUe.Ran.RatInformationForTAC(ranUe.Tai.GetTac()); ratInfo != nil {
			switch ratInfo.Value {
			case ngapType.RATInformationPresentNRLEO:
				ratType = models.RATTYPE_NR_LEO
			case ngapType.RATInformationPresentNRMEO:
				ratType = models.RATTYPE_NR_MEO
			case ngapType.RATInformationPresentNRGEO:
				ratType = models.RATTYPE_NR_GEO
			case ngapType.RATInformationPresentNROTHERSAT:
				ratType = models.RATTYPE_NR_OTHER_SAT
			}
		}
	}
	ue.SetRatType(ratType)

	// Check TAI
	taiList := make([]models.Tai, len(amfSelf.SupportTaiLists))
	copy(taiList, amfSelf.SupportTaiLists)
	for i := range taiList {
		taiList[i].SetTac(util.TACConfigToModels(taiList[i].GetTac()))
	}
	if !context.InTaiList(ue.Tai, taiList) {
		gmm_message.SendRegistrationReject(ranUe, nasMessage.Cause5GMMTrackingAreaNotAllowed, "")
		return fmt.Errorf("registration reject[Tracking area not allowed]")
	}

	if registrationRequest.UESecurityCapability != nil {
		ue.UESecurityCapability = *registrationRequest.UESecurityCapability
	} else {
		gmm_message.SendRegistrationReject(ranUe, nasMessage.Cause5GMMProtocolErrorUnspecified, "")
		return fmt.Errorf("UESecurityCapability is nil")
	}
	// TODO (TS 23.502 4.2.2.2 step 4): if UE's 5g-GUTI is included & serving AMF has changed
	// since last registration procedure, new AMF may invoke Namf_Communication_UEContextTransfer
	// to old AMF, including the complete registration request nas msg, to request UE's SUPI & UE Context
	if ue.ServingAmfChanged {
		var transferReason models.TransferReason
		switch ue.GetRegistrationType5GS() {
		case nasMessage.RegistrationType5GSInitialRegistration:
			transferReason = models.TRANSFERREASON_INIT_REG
		case nasMessage.RegistrationType5GSMobilityRegistrationUpdating:
			fallthrough
		case nasMessage.RegistrationType5GSPeriodicRegistrationUpdating:
			transferReason = models.TRANSFERREASON_MOBI_REG
		}

		searchOpt := func(request Nnrf_NFDiscovery.ApiSearchNFInstancesRequest) Nnrf_NFDiscovery.ApiSearchNFInstancesRequest {
			return request.Guami(guamiFromUeGuti)
		}
		err := consumer.SearchAmfCommunicationInstance(ctx, ue, amfSelf.NrfUri, models.NFTYPE_AMF, models.NFTYPE_AMF, searchOpt)
		if err != nil {
			ue.GmmLog.Errorf("[GMM] %+v", err)
			return err
		}

		ueContextTransferRspData, problemDetails, err := consumer.UEContextTransferRequest(ctx, ue, anType, transferReason)
		if problemDetails != nil {
			if problemDetails.GetCause() == "INTEGRITY_CHECK_FAIL" || problemDetails.GetCause() == "CONTEXT_NOT_FOUND" {
				ue.GmmLog.Warnf("Can not retrieve UE Context from old AMF[Cause: %s]", problemDetails.GetCause())
			} else {
				ue.GmmLog.Warnf("UE Context Transfer Request Failed Problem[%+v]", problemDetails)
			}
			ue.SecurityContextAvailable = false // need to start authentication procedure later
		} else if err != nil {
			ue.GmmLog.Errorf("UE Context Transfer Request Error[%+v]", err)
		} else {
			ue.CopyDataFromUeContextModel(ueContextTransferRspData.GetUeContext())
		}
	}
	return nil
}

func IdentityVerification(ue *context.AmfUe) bool {
	return ue.GetSupi() != "" || len(ue.Suci) != 0
}

func HandleInitialRegistration(ctx ctxt.Context, ue *context.AmfUe, anType models.AccessType) error {
	ue.GmmLog.Infoln("Handle InitialRegistration")

	ranUe := ue.GetRanUe(anType)
	if ranUe == nil {
		return fmt.Errorf("RanUe[%v] is nil", anType)
	}

	registrationRequest := ue.RegistrationRequest
	if registrationRequest == nil {
		ue.GmmLog.Errorln("registration request is nil")
		gmm_message.SendRegistrationReject(ranUe, nasMessage.Cause5GMMProtocolErrorUnspecified, "")
		return fmt.Errorf("registration request is nil")
	}

	amfSelf := context.AMF_Self()

	ue.ClearRegistrationData()

	// update Kgnb/Kn3iwf
	ue.UpdateSecurityContext(anType)

	// Registration with AMF re-allocation (TS 23.502 4.2.2.2.3)
	if len(ue.SubscribedNssai) == 0 {
		if err := getSubscribedNssaiForRegistration(ctx, ue); err != nil {
			// Every Allowed NSSAI, the AMF's own or the NSSF's, is built from the Subscribed
			// S-NSSAIs (TS 23.501 5.15.5.2.1), so without them there is no Allowed NSSAI to
			// accept the registration with, not even through slice selection, which would
			// query the NSSF with none. A UDM that did not answer says nothing about the
			// subscriber, so the answer is congestion: sent without a T3346 value it is an
			// abnormal case (TS 24.501 5.5.1.2.7), and the UE retries on T3511 and then T3502.
			rejectAndTearDownForRegistration(ue, ranUe, anType, nasMessage.Cause5GMMCongestion)

			return fmt.Errorf("slice subscription could not be fetched: %w", err)
		}
	}

	if err := handleRequestedNssaiForRegistration(ctx, ue, registrationRequest, anType); err != nil {
		return err
	}

	if registrationRequest.Capability5GMM != nil {
		ue.Capability5GMM = *registrationRequest.Capability5GMM
	}

	if ue.AllowedNssaiLen(anType) == 0 {
		// Cause #7 tells the UE its USIM is not allowed 5G services on this PLMN: per
		// TS 24.501 5.5.1.2.5 it deletes its 5G-GUTI, TAI list and ngKSI, and treats the
		// USIM as invalid for 5GS until it is switched off, the UICC is removed or T3245
		// expires. It answers an empty allowed NSSAI the UDM actually returned; a UDM that
		// could not be reached was answered above, with congestion.
		rejectAndTearDownForRegistration(ue, ranUe, anType, nasMessage.Cause5GMM5GSServicesNotAllowed)

		return fmt.Errorf("allowed nssai list is nil")
	}

	//TODO: this is commented because Radysis USIM is not sending this IE
	/*else {
		gmm_message.SendRegistrationReject(ue.GetRanUe(anType), nasMessage.Cause5GMMProtocolErrorUnspecified, "")
		return fmt.Errorf("Capability5GMM is nil")
	}*/

	storeLastVisitedRegisteredTAI(ue, registrationRequest.LastVisitedRegisteredTAI)

	if registrationRequest.MICOIndication != nil {
		ue.GmmLog.Warnf("Receive MICO Indication[RAAI: %d], Not Supported",
			registrationRequest.GetRAAI())
	}

	// TODO: Negotiate DRX value if need (TS 23.501 5.4.5)
	negotiateDRXParameters(ue, registrationRequest.RequestedDRXParameters)

	// TODO (step 10 optional): send Namf_Communication_RegistrationCompleteNotify to old AMF if need
	if ue.ServingAmfChanged {
		// If the AMF has changed the new AMF notifies the old AMF that the registration of the UE in the new AMF is completed
		req := models.NewUeRegStatusUpdateReqData(models.UECONTEXTTRANSFERSTATUS_TRANSFERRED)
		// TODO: based on locol policy, decide if need to change serving PCF for UE
		regStatusTransferComplete, problemDetails, err := consumer.RegistrationStatusUpdate(ctx, ue, *req)
		if problemDetails != nil {
			ue.GmmLog.Errorf("Registration Status Update Failed Problem[%+v]", problemDetails)
		} else if err != nil {
			ue.GmmLog.Errorf("Registration Status Update Error[%+v]", err)
		} else {
			if regStatusTransferComplete {
				ue.GmmLog.Infof("Registration Status Transfer complete")
			}
		}
	}

	// TODO: Not supporting IMEI check with EIR. please uncomment when we support EIR check
	/*if len(ue.Pei) == 0 {
		gmm_message.SendIdentityRequest(ue.GetRanUe(anType), nasMessage.MobileIdentity5GSTypeImei)
		return nil
	}*/

	// TODO (step 12 optional): the new AMF initiates ME identity check by invoking the
	// N5g-eir_EquipmentIdentityCheck_Get service operation

	if ue.ServingAmfChanged || ue.State[models.ACCESSTYPE_NON_3_GPP_ACCESS].Is(context.Registered) ||
		!ue.SubscriptionDataValid {
		if err := communicateWithUDMForRegistration(ctx, ue, anType); err != nil {
			return err
		}
	}

	configureSearchPCFRequest := func(request Nnrf_NFDiscovery.ApiSearchNFInstancesRequest) Nnrf_NFDiscovery.ApiSearchNFInstancesRequest {
		return request.Supi(ue.GetSupi())
	}
	for {
		resp, err := sendSearchNFInstancesForRegistration(ctx, amfSelf.NrfUri, models.NFTYPE_PCF, models.NFTYPE_AMF, configureSearchPCFRequest)
		if err != nil {
			ue.GmmLog.Error("AMF can not select an PCF by NRF")
		} else {
			// select the first PCF, TODO: select base on other info
			var pcfUri string
			for _, nfProfile := range resp.GetNfInstances() {
				pcfUri = util.SearchNFServiceUri(nfProfile, models.SERVICENAME_NPCF_AM_POLICY_CONTROL,
					models.NFSERVICESTATUS_REGISTERED)
				if pcfUri != "" {
					ue.PcfId = nfProfile.GetNfInstanceId()
					break
				}
			}
			if ue.PcfUri = pcfUri; ue.PcfUri == "" {
				ue.GmmLog.Error("AMF can not select an PCF by NRF")
			} else {
				break
			}
		}
		time.Sleep(500 * time.Millisecond) // sleep a while when search NF Instance fail
	}

	// A PCF that refused or could not be reached says nothing about whether this
	// subscriber is entitled to 5G service, so it must not be answered with cause #7.
	problemDetails, err := amPolicyControlCreateForRegistration(ctx, ue, anType)
	if problemDetails != nil || err != nil {
		if problemDetails != nil {
			ue.GmmLog.Errorf("AM Policy Control Create Failed Problem[%+v]", problemDetails)
			err = fmt.Errorf("AMPolicy Control Create failed at PCF")
		} else {
			ue.GmmLog.Errorf("AM Policy Control Create Error[%+v]", err)
		}

		rejectAndTearDownForRegistration(ue, ranUe, anType, nasMessage.Cause5GMMCongestion)

		return err
	}

	// Service Area Restriction are applicable only to 3GPP access
	if anType == models.ACCESSTYPE__3_GPP_ACCESS {
		if ue.AmPolicyAssociation != nil && ue.AmPolicyAssociation.HasServAreaRes() {
			servAreaRes, _ := ue.AmPolicyAssociation.GetServAreaResOk()
			if servAreaRes.GetRestrictionType() == models.RESTRICTIONTYPE_ALLOWED_AREAS {
				numOfallowedTAs := 0
				for _, area := range servAreaRes.GetAreas() {
					numOfallowedTAs += len(area.GetTacs())
				}
				// if numOfallowedTAs < int(servAreaRes.MaxNumOfTAs) {
				// 	TODO: based on AMF Policy, assign additional allowed area for UE,
				// 	and the upper limit is servAreaRes.MaxNumOfTAs (TS 29.507 4.2.2.3)
				// }
			}
		}
	}

	// TODO (step 18 optional):
	// If the AMF has changed and the old AMF has indicated an existing NGAP UE association towards a N3IWF, the new AMF
	// creates an NGAP UE association towards the N3IWF to which the UE is connectedsend N2 AMF mobility request to N3IWF
	// if anType == models.ACCESSTYPE_NON_3_GPP_ACCESS && ue.ServingAmfChanged {
	// 	TODO: send N2 AMF Mobility Request
	// }

	amfSelf.AllocateRegistrationArea(ue, anType)
	ue.GmmLog.Debugf("Use original GUTI[%s]", ue.GetGuti())

	assignLadnInfoForRegistration(ue, registrationRequest, anType)

	if replaced := amfSelf.AddAmfUeToUePool(ue, ue.GetSupi()); replaced != nil {
		abortReplacedDeregistration(ctx, replaced, anType)
	}
	ue.T3502Value = amfSelf.T3502Value
	if anType == models.ACCESSTYPE__3_GPP_ACCESS {
		ue.T3512Value = amfSelf.T3512Value
	} else {
		ue.Non3gppDeregistrationTimerValue = amfSelf.Non3gppDeregistrationTimerValue
	}

	if anType == models.ACCESSTYPE__3_GPP_ACCESS {
		sendRegistrationAcceptForRegistration(ue, anType, nil, nil, nil, nil, nil, nil)
	} else {
		// TS 23.502 4.12.2.2 10a ~ 13: if non-3gpp, AMF should send initial context setup request to N3IWF first,
		// and send registration accept after receiving initial context setup response
		ngap_message.SendInitialContextSetupRequest(ue, anType, nil, nil, nil, nil, nil)

		registrationAccept, err := gmm_message.BuildRegistrationAccept(ue, anType, nil, nil, nil, nil)
		if err != nil {
			ue.GmmLog.Errorf("Build Registration Accept: %+v", err)
			return nil
		}
		ue.RegistrationAcceptForNon3GPPAccess = registrationAccept
	}
	return nil
}

// replacedDeregistrationWait bounds how long an initial registration waits for the context it
// replaced. It is below T3510 (15 s, TS 24.501 clause 10.2), on which the UE gives the
// registration up, so that an SMF that does not answer for the old PDU sessions does not fail it.
const replacedDeregistrationWait = 10 * time.Second

// abortReplacedDeregistration aborts the network-initiated deregistration over anType that
// replaced, the context an initial registration has just replaced in the pool, may have under way,
// and removes that context. TS 24.501 clause 5.5.2.3.5 case d): the network aborts the
// de-registration procedure, and progresses the registration once the PDU sessions of the access
// have been deleted. A deregistration of the other access only is left to progress, as its NOTE 1
// has it.
//
// Left alone, the deregistration would end on T3522, and publish the removal of a subscriber that
// is registered. No removal is published here: it names the UE by SUPI, which the new context has.
//
// It runs on the replaced context's event channel, where NetworkInitiatedDeregistrationProcedure
// also runs, so one that is still releasing PDU sessions there finishes first. If that takes longer
// than the wait, the registration goes on and the abort follows when its turn comes.
func abortReplacedDeregistration(ctx ctxt.Context, replaced *context.AmfUe, anType models.AccessType) {
	waitCtx, cancel := ctxt.WithTimeout(ctx, replacedDeregistrationWait)
	defer cancel()

	replaced.RunOnEventChannel(waitCtx, func() {
		// Only SendDeregistrationRequest sets the target access type: a deregistration the UE
		// asked for has none.
		target := replaced.DeregistrationTargetAccessType
		if !replaced.State[anType].Is(context.DeregistrationInitiated) ||
			(target != util.AnTypeToNas(anType) && target != nasMessage.AccessTypeBoth) {
			return
		}
		replaced.GmmLog.Infof("aborting the deregistration for accessType[%v]: the UE has registered again", anType)

		if replaced.T3522 != nil {
			replaced.T3522.Stop()
			replaced.T3522 = nil // clear the timer
		}

		// Those the deregistration could not release: a release that succeeds takes the SM
		// context off the list.
		replaced.SmContextList.Range(func(_, value any) bool {
			smContext := value.(*context.SmContext)
			if smContext.AccessType() != anType {
				return true
			}
			problemDetails, err := consumer.SendReleaseSmContextRequest(replaced, smContext, nil, "", nil)
			if problemDetails != nil {
				replaced.GmmLog.Errorf("Release SmContext Failed Problem[%+v]", problemDetails)
			} else if err != nil {
				replaced.GmmLog.Errorf("Release SmContext Error[%v]", err)
			}
			return true
		})

		// Lawful Interception IRI-POI: the old registration ends here, as it would have on
		// T3522, and is reported as it is there (SendDeregistrationRequest).
		reportDeregistration(replaced, true, lawfulintercept.DeregistrationScope(target), nil)
		replaced.DeregistrationTargetAccessType = 0
		SetDeregisteredState(replaced, target)
		reportIdentifierDeassociation(replaced, nil)
		replaced.Remove()
	})

	if waitCtx.Err() != nil {
		replaced.GmmLog.Warnln("not waiting any longer for the replaced context's deregistration to be aborted")
	}
}

func HandleMobilityAndPeriodicRegistrationUpdating(ctx ctxt.Context, ue *context.AmfUe, anType models.AccessType) error {
	ue.GmmLog.Infoln("Handle MobilityAndPeriodicRegistrationUpdating")

	ranUe := ue.GetRanUe(anType)
	if ranUe == nil {
		return fmt.Errorf("RanUe[%v] is nil", anType)
	}

	registrationRequest := ue.RegistrationRequest
	if registrationRequest == nil {
		gmm_message.SendRegistrationReject(ranUe, nasMessage.Cause5GMMProtocolErrorUnspecified, "")
		return fmt.Errorf("registration request is nil")
	}

	amfSelf := context.AMF_Self()

	if registrationRequest.UpdateType5GS != nil {
		if registrationRequest.GetNGRanRcu() == nasMessage.NGRanRadioCapabilityUpdateNeeded {
			ue.UeRadioCapability = ""
			ue.UeRadioCapabilityForPaging = nil
		}
	}

	// Registration with AMF re-allocation (TS 23.502 4.2.2.2.3)
	if len(ue.SubscribedNssai) == 0 {
		// getSubscribedNssai has logged any failure. Unlike initial registration, this path
		// carries on without the slice subscription, and with a Requested NSSAI it asks the
		// NSSF with no Subscribed S-NSSAIs. Only a UE holding none gets here: this path does
		// not clear them first.
		if err := getSubscribedNssai(ctx, ue); err != nil {
			ue.GmmLog.Debugln("continuing the registration update without the slice subscription")
		}
	}

	if err := handleRequestedNssai(ctx, ue, registrationRequest, anType); err != nil {
		return err
	}

	if registrationRequest.Capability5GMM != nil {
		ue.Capability5GMM = *registrationRequest.Capability5GMM
	} else {
		if ue.GetRegistrationType5GS() != nasMessage.RegistrationType5GSPeriodicRegistrationUpdating {
			gmm_message.SendRegistrationReject(ranUe, nasMessage.Cause5GMMProtocolErrorUnspecified, "")
			return fmt.Errorf("Capability5GMM is nil")
		}
	}

	storeLastVisitedRegisteredTAI(ue, registrationRequest.LastVisitedRegisteredTAI)

	if registrationRequest.MICOIndication != nil {
		ue.GmmLog.Warnf("Receive MICO Indication[RAAI: %d], Not Supported",
			registrationRequest.GetRAAI())
	}

	// TODO: Negotiate DRX value if need (TS 23.501 5.4.5)
	negotiateDRXParameters(ue, registrationRequest.RequestedDRXParameters)

	// TODO (step 10 optional): send Namf_Communication_RegistrationCompleteNotify to old AMF if need
	// if ue.ServingAmfChanged {
	// 	If the AMF has changed the new AMF notifies the old AMF that the registration of the UE in the new AMF is completed
	// }

	if len(ue.GetPei()) == 0 {
		gmm_message.SendIdentityRequest(ranUe, nasMessage.MobileIdentity5GSTypeImei)
		return nil
	}

	// TODO (step 12 optional): the new AMF initiates ME identity check by invoking the
	// N5g-eir_EquipmentIdentityCheck_Get service operation

	if ue.ServingAmfChanged || ue.State[models.ACCESSTYPE_NON_3_GPP_ACCESS].Is(context.Registered) ||
		!ue.SubscriptionDataValid {
		if err := communicateWithUDM(ctx, ue, anType); err != nil {
			return err
		}
	}

	var reactivationResult *[16]bool
	var errPduSessionId, errCause []uint8
	ctxList := ngapType.PDUSessionResourceSetupListCxtReq{}
	suList := ngapType.PDUSessionResourceSetupListSUReq{}

	// The session whose pending setup request is delivered below is left out of the uplink data
	// reactivation, so it gets one setup item. It is delivered only if the UE sent the Allowed PDU
	// session status: without that IE the session is reactivated as usual, or it would get none.
	var targetPduSessionId int32
	n1n2Message := pendingMessage(ue)
	if registrationRequest.AllowedPDUSessionStatus != nil {
		n1n2Message = checkPending(ue, n1n2Message)
	}
	if n1n2Message != nil && registrationRequest.AllowedPDUSessionStatus != nil {
		requestData, _ := n1n2Message.Request.GetJsonDataOk()
		n2InfoContainer, _ := requestData.GetN2InfoContainerOk()
		smInfo, _ := n2InfoContainer.GetSmInfoOk()
		n2InfoContent, _ := smInfo.GetN2InfoContentOk()
		if n2InfoContent.GetNgapIeType() == models.NGAPIETYPE_PDU_RES_SETUP_REQ {
			targetPduSessionId = smInfo.GetPduSessionId()
		}
	}

	// reactivated has the N2 information of the sessions whose reactivation gave the accept a setup item.
	reactivated := make(map[int32][]byte)
	if registrationRequest.UplinkDataStatus != nil {
		uplinkDataPsi := nasConvert.PSIToBooleanArray(registrationRequest.UplinkDataStatus.Buffer)
		reactivationResult = new([16]bool)
		allowReEstablishPduSession := true

		// determines that the UE is in non-allowed area or is not in allowed area
		if ue.AmPolicyAssociation != nil && ue.AmPolicyAssociation.HasServAreaRes() {
			servAreaRes, _ := ue.AmPolicyAssociation.GetServAreaResOk()
			switch servAreaRes.GetRestrictionType() {
			case models.RESTRICTIONTYPE_ALLOWED_AREAS:
				allowReEstablishPduSession = context.TacInAreas(ue.Tai.GetTac(), servAreaRes.GetAreas())
			case models.RESTRICTIONTYPE_NOT_ALLOWED_AREAS:
				allowReEstablishPduSession = !context.TacInAreas(ue.Tai.GetTac(), servAreaRes.GetAreas())
			}
		}

		if !allowReEstablishPduSession {
			for pduSessionId, hasUplinkData := range uplinkDataPsi {
				if hasUplinkData {
					errPduSessionId = append(errPduSessionId, uint8(pduSessionId))
					errCause = append(errCause, nasMessage.Cause5GMMRestrictedServiceArea)
				}
			}
		} else {
			for idx, hasUplinkData := range uplinkDataPsi {
				pduSessionId := int32(idx)
				if pduSessionId == targetPduSessionId {
					continue
				}
				if smContext, ok := ue.SmContextFindByPDUSessionID(pduSessionId); ok {
					// uplink data are pending for the corresponding PDU session identity
					if hasUplinkData && smContext.AccessType() == models.ACCESSTYPE__3_GPP_ACCESS {
						response, errResponse, problemDetail, err := sendUpdateSmContextActivateUpCnxState(
							ctx, ue, smContext, anType)
						if response == nil {
							reactivationResult[pduSessionId] = true
							errPduSessionId = append(errPduSessionId, uint8(pduSessionId))
							cause := nasMessage.Cause5GMMProtocolErrorUnspecified
							if errResponse != nil && errResponse.HasJsonData() {
								errJSON, _ := errResponse.GetJsonDataOk()
								errDetail := errJSON.GetError()
								switch errDetail.GetCause() {
								case OUT_OF_LADN_SERVICE_AREA:
									cause = nasMessage.Cause5GMMLADNNotAvailable
								case PRIORITIZED_SERVICES_ONLY:
									cause = nasMessage.Cause5GMMRestrictedServiceArea
								case DNN_CONGESTION, S_NSSAI_CONGESTION:
									cause = nasMessage.Cause5GMMInsufficientUserPlaneResourcesForThePDUSession
								}
							}
							errCause = append(errCause, cause)

							if problemDetail != nil {
								ue.GmmLog.Errorf("update SmContext Failed Problem[%+v]", problemDetail)
							} else if err != nil {
								ue.GmmLog.Errorf("update SmContext Error[%v]", err)
							}
						} else {
							binaryDataN1SmMessage, err := util.ReadAndCleanupBinaryTempFile(response.GetBinaryDataN1SmMessage())
							if err != nil {
								ue.GmmLog.Errorf("could not read N1 SM message: %v", err)
							}
							binaryDataN2SmInformation, err := util.ReadAndCleanupBinaryTempFile(response.GetBinaryDataN2SmInformation())
							if err != nil {
								ue.GmmLog.Errorf("could not read N2 SM information: %v", err)
							}
							if len(binaryDataN2SmInformation) != 0 {
								reactivated[pduSessionId] = binaryDataN2SmInformation
							}
							if ranUe.UeContextRequest {
								ngap_message.AppendPDUSessionResourceSetupListCxtReq(&ctxList, pduSessionId,
									smContext.Snssai(), binaryDataN1SmMessage, binaryDataN2SmInformation)
							} else {
								ngap_message.AppendPDUSessionResourceSetupListSUReq(&suList, pduSessionId,
									smContext.Snssai(), binaryDataN1SmMessage, binaryDataN2SmInformation)
							}
						}
					}
				}
			}
		}
	}

	var pduSessionStatus *[16]bool
	if registrationRequest.PDUSessionStatus != nil {
		pduSessionStatus = new([16]bool)
		psiArray := nasConvert.PSIToBooleanArray(registrationRequest.PDUSessionStatus.Buffer)
		for psi := 1; psi <= 15; psi++ {
			pduSessionId := int32(psi)
			if smContext, ok := ue.SmContextFindByPDUSessionID(pduSessionId); ok {
				if !psiArray[psi] && smContext.AccessType() == anType {
					cause := models.CAUSE_PDU_SESSION_STATUS_MISMATCH
					causeAll := &context.CauseAll{
						Cause: &cause,
					}
					problemDetail, err := sendReleaseSmContextRequest(ue, smContext, causeAll, "", nil)
					if problemDetail != nil {
						pduSessionStatus[psi] = true
						ue.GmmLog.Errorf("Release SmContext Failed Problem[%+v]", problemDetail)
					} else if err != nil {
						pduSessionStatus[psi] = true
						ue.GmmLog.Errorf("Release SmContext Error[%v]", err.Error())
					} else {
						pduSessionStatus[psi] = false
					}
				} else {
					pduSessionStatus[psi] = false
				}
			}
		}
	}

	// pendingSetup is the pending message whose setup item goes out with the Registration Accept. It
	// stays pending until that is sent.
	var pendingSetup *context.N1N2Message
	if registrationRequest.AllowedPDUSessionStatus != nil {
		allowedPsis := nasConvert.PSIToBooleanArray(registrationRequest.AllowedPDUSessionStatus.Buffer)
		if n1n2Message != nil {
			// Again, since the session may have been released above.
			n1n2Message = checkPending(ue, n1n2Message)
		}
		if n1n2Message != nil {
			requestData, _ := n1n2Message.Request.GetJsonDataOk()
			n1Msg, n2Info := n1n2Message.N1Msg, n1n2Message.N2Info

			// downlink signalling
			if n2Info == nil {
				if len(suList.List) != 0 {
					nasPdu, buildErr := gmm_message.BuildRegistrationAccept(ue, anType, pduSessionStatus,
						reactivationResult, errPduSessionId, errCause)
					if buildErr != nil {
						return buildErr
					}
					if ngap_message.SendPDUSessionResourceSetupRequest(ranUe, nasPdu, suList) {
						deliverPendingN1(ue, anType, n1n2Message)
					}
				} else {
					gmm_message.SendRegistrationAccept(ue, anType, pduSessionStatus,
						reactivationResult, errPduSessionId, errCause, &ctxList,
						func() bool { return deliverPendingN1(ue, anType, n1n2Message) })
				}
				return nil
			}

			n2InfoContainer, _ := requestData.GetN2InfoContainerOk()
			smInfo, _ := n2InfoContainer.GetSmInfoOk()
			smContext, _ := ue.SmContextFindByPDUSessionID(smInfo.GetPduSessionId())

			// settled is false while there is something left to do for the message other than sending
			// a setup: telling its sender that the UE does not allow the session on 3GPP access, or
			// asking the SMF again to move the session there.
			settled := true
			if smContext.AccessType() == models.ACCESSTYPE_NON_3_GPP_ACCESS {
				if reactivationResult == nil {
					reactivationResult = new([16]bool)
				}
				if allowedPsis[smInfo.GetPduSessionId()] {
					// TODO: error handling
					response, errRes, _, updateErr := sendUpdateSmContextChangeAccessType(ctx, ue, smContext, true)
					if updateErr != nil {
						ue.GmmLog.Errorf("change access type of PDU Session[%d]: %+v", smInfo.GetPduSessionId(), updateErr)
					}
					if response == nil {
						// Kept: the session stays on its old access.
						settled = false
						reactivationResult[smInfo.GetPduSessionId()] = true
						errPduSessionId = append(errPduSessionId, uint8(smInfo.GetPduSessionId()))
						cause := nasMessage.Cause5GMMProtocolErrorUnspecified
						if errRes != nil && errRes.HasJsonData() {
							errJSON, _ := errRes.GetJsonDataOk()
							errDetail := errJSON.GetError()
							switch errDetail.GetCause() {
							case OUT_OF_LADN_SERVICE_AREA:
								cause = nasMessage.Cause5GMMLADNNotAvailable
							case PRIORITIZED_SERVICES_ONLY:
								cause = nasMessage.Cause5GMMRestrictedServiceArea
							case DNN_CONGESTION, S_NSSAI_CONGESTION:
								cause = nasMessage.Cause5GMMInsufficientUserPlaneResourcesForThePDUSession
							}
						}
						errCause = append(errCause, cause)
					} else {
						smContext.SetUserLocation(ue.GetLocation())
						smContext.SetAccessType(models.ACCESSTYPE__3_GPP_ACCESS)
						setup, setupErr := takeAccessChangeSetup(ue, n1n2Message, response)
						switch {
						case setupErr != nil:
							settled = false
							ue.GmmLog.Errorf("PDU Session[%d] moved to 3GPP access but not set up: %+v", smInfo.GetPduSessionId(), setupErr)
							reactivationResult[smInfo.GetPduSessionId()] = true
							errPduSessionId = append(errPduSessionId, uint8(smInfo.GetPduSessionId()))
							errCause = append(errCause, nasMessage.Cause5GMMProtocolErrorUnspecified)
						case setup == nil:
						case ranUe.UeContextRequest:
							ngap_message.AppendPDUSessionResourceSetupListCxtReq(&ctxList, smInfo.GetPduSessionId(),
								smContext.Snssai(), nil, setup)
						default:
							ngap_message.AppendPDUSessionResourceSetupListSUReq(&suList, smInfo.GetPduSessionId(),
								smContext.Snssai(), nil, setup)
						}
						if setup != nil {
							pendingSetup = n1n2Message
						}
					}
				} else {
					ue.GmmLog.Warnf("UE was reachable but did not accept to re-activate the PDU Session[%d]",
						smInfo.GetPduSessionId())
					settled = callback.SendN1N2TransferFailureNotification(ue, models.N1N2MESSAGETRANSFERCAUSE_UE_NOT_REACHABLE_FOR_SESSION)
				}
			} else if smInfo.N2InfoContent.GetNgapIeType() == models.NGAPIETYPE_PDU_RES_SETUP_REQ {
				var nasPdu []byte
				if n1Msg != nil {
					pduSessionId := uint8(smInfo.GetPduSessionId())
					var err error
					nasPdu, err = gmm_message.BuildDLNASTransport(ue, anType, nasMessage.PayloadContainerTypeN1SMInfo,
						n1Msg, pduSessionId, nil, nil, 0)
					if err != nil {
						return err
					}
				}
				if ranUe.UeContextRequest {
					ngap_message.AppendPDUSessionResourceSetupListCxtReq(&ctxList, smInfo.GetPduSessionId(),
						smInfo.GetSNssai(), nasPdu, n2Info)
				} else {
					ngap_message.AppendPDUSessionResourceSetupListSUReq(&suList, smInfo.GetPduSessionId(),
						smInfo.GetSNssai(), nasPdu, n2Info)
				}
				pendingSetup = n1n2Message
			}
			if pendingSetup == nil && settled {
				// Nothing left to deliver: a later request must not process it again.
				clearDelivered(ue, n1n2Message)
			}
		}
	}

	if ue.LocationChanged && ue.RequestTriggerLocationChange {
		updateReq := models.NewPolicyAssociationUpdateRequest()
		updateReq.SetTriggers(append(updateReq.GetTriggers(), models.REQUESTTRIGGER_LOC_CH))
		// A copy, not &ue.Location: that field is guarded by identityMu and read from other goroutines.
		updateReq.SetUserLoc(ue.GetLocation())
		problemDetails, err := consumer.AMPolicyControlUpdate(ctx, ue, *updateReq)
		if problemDetails != nil {
			ue.GmmLog.Errorf("AM Policy Control Update Failed Problem[%+v]", problemDetails)
		} else if err != nil {
			ue.GmmLog.Errorf("AM Policy Control Update Error[%v]", err)
		}
		ue.LocationChanged = false
	}

	// TODO (step 18 optional):
	// If the AMF has changed and the old AMF has indicated an existing NGAP UE association towards a N3IWF, the new AMF
	// creates an NGAP UE association towards the N3IWF to which the UE is connectedsend N2 AMF mobility request to N3IWF
	// if anType == models.ACCESSTYPE_NON_3_GPP_ACCESS && ue.ServingAmfChanged {
	// 	TODO: send N2 AMF Mobility Request
	// }

	amfSelf.AllocateRegistrationArea(ue, anType)
	assignLadnInfo(ue, registrationRequest, anType)

	// TODO: GUTI reassignment if need (based on operator poilcy)
	// TODO: T3512/Non3GPP de-registration timer reassignment if need (based on operator policy)

	replacePendingSetup(ue, n1n2Message, reactivated)
	setupsSent := func() {
		setupSent(ue, anType, pendingSetup)
		supersedePendingSetup(ue, anType, n1n2Message, reactivated)
	}
	if ranUe.UeContextRequest {
		if anType == models.ACCESSTYPE__3_GPP_ACCESS {
			gmm_message.SendRegistrationAccept(ue, anType, pduSessionStatus, reactivationResult,
				errPduSessionId, errCause, &ctxList, func() bool {
					setupsSent()
					return true
				})
		} else {
			if ngap_message.SendInitialContextSetupRequest(ue, anType, nil, &ctxList, nil, nil, nil) {
				setupsSent()
			}
			registrationAccept, err := gmm_message.BuildRegistrationAccept(ue, anType,
				pduSessionStatus, reactivationResult, errPduSessionId, errCause)
			if err != nil {
				ue.GmmLog.Errorf("Build Registration Accept: %+v", err)
				return nil
			}
			ue.RegistrationAcceptForNon3GPPAccess = registrationAccept
		}
		return nil
	} else {
		nasPdu, err := gmm_message.BuildRegistrationAccept(ue, anType, pduSessionStatus, reactivationResult,
			errPduSessionId, errCause)
		if err != nil {
			return fmt.Errorf("build registration accept: %w", err)
		}
		if len(suList.List) != 0 {
			if ngap_message.SendPDUSessionResourceSetupRequest(ranUe, nasPdu, suList) {
				setupsSent()
			}
		} else {
			ngap_message.SendDownlinkNasTransport(ranUe, nasPdu, nil)
		}
		// TODO: when state machaine, remove it
		// ue.ClearRegistrationRequestData(anType)
		return nil
	}
}

// TS 23.502 4.2.2.2.2 step 1
// If available, the last visited TAI shall be included in order to help the AMF produce Registration Area for the UE
func storeLastVisitedRegisteredTAI(ue *context.AmfUe, lastVisitedRegisteredTAI *nasType.LastVisitedRegisteredTAI) {
	if lastVisitedRegisteredTAI != nil {
		plmnID := nasConvert.PlmnIDToString(lastVisitedRegisteredTAI.Octet[1:4])
		nasTac := lastVisitedRegisteredTAI.GetTAC()
		tac := hex.EncodeToString(nasTac[:])

		tai := models.NewTai(*models.NewPlmnId(plmnID[:3], plmnID[3:]), tac)

		ue.LastVisitedRegisteredTai = *tai
		ue.GmmLog.Debugf("Ue Last Visited Registered Tai; %v", ue.LastVisitedRegisteredTai)
	}
}

func negotiateDRXParameters(ue *context.AmfUe, requestedDRXParameters *nasType.RequestedDRXParameters) {
	if requestedDRXParameters != nil {
		switch requestedDRXParameters.GetDRXValue() {
		case nasMessage.DRXcycleParameterT32:
			ue.GmmLog.Debugln("requested DRX: T = 32")
			ue.UESpecificDRX = nasMessage.DRXcycleParameterT32
		case nasMessage.DRXcycleParameterT64:
			ue.GmmLog.Debugln("requested DRX: T = 64")
			ue.UESpecificDRX = nasMessage.DRXcycleParameterT64
		case nasMessage.DRXcycleParameterT128:
			ue.GmmLog.Debugln("requested DRX: T = 128")
			ue.UESpecificDRX = nasMessage.DRXcycleParameterT128
		case nasMessage.DRXcycleParameterT256:
			ue.GmmLog.Debugln("requested DRX: T = 256")
			ue.UESpecificDRX = nasMessage.DRXcycleParameterT256
		case nasMessage.DRXValueNotSpecified:
			fallthrough
		default:
			ue.UESpecificDRX = nasMessage.DRXValueNotSpecified
			ue.GmmLog.Debugln("requested DRX: Value not specified")
		}
	}
}

func communicateWithUDM(ctx ctxt.Context, ue *context.AmfUe, accessType models.AccessType) error {
	ue.GmmLog.Debugln("communicateWithUDM")
	amfSelf := context.AMF_Self()

	// UDM selection described in TS 23.501 6.3.8
	// TODO: consider udm group id, Routing ID part of SUCI, GPSI or External Group ID (e.g., by the NEF)
	configureSearchUDMRequest := func(request Nnrf_NFDiscovery.ApiSearchNFInstancesRequest) Nnrf_NFDiscovery.ApiSearchNFInstancesRequest {
		return request.Supi(ue.GetSupi())
	}
	resp, err := consumer.SendSearchNFInstances(ctx, amfSelf.NrfUri, models.NFTYPE_UDM, models.NFTYPE_AMF, configureSearchUDMRequest)
	if err != nil {
		return fmt.Errorf("AMF can not select an UDM by NRF")
	}

	var uecmUri, sdmUri string
	for _, nfProfile := range resp.GetNfInstances() {
		ue.UdmId = nfProfile.GetNfInstanceId()
		uecmUri = util.SearchNFServiceUri(nfProfile, models.SERVICENAME_NUDM_UECM, models.NFSERVICESTATUS_REGISTERED)
		sdmUri = util.SearchNFServiceUri(nfProfile, models.SERVICENAME_NUDM_SDM, models.NFSERVICESTATUS_REGISTERED)
		if uecmUri != "" && sdmUri != "" {
			break
		}
	}
	ue.NudmUECMUri = uecmUri
	ue.NudmSDMUri = sdmUri
	if ue.NudmUECMUri == "" || ue.NudmSDMUri == "" {
		return fmt.Errorf("AMF can not select an UDM by NRF")
	}

	problemDetails, err := consumer.UeCmRegistration(ctx, ue, accessType, true)
	if problemDetails != nil {
		ue.GmmLog.Errorf("UECM_Registration Failed Problem[%+v]", problemDetails)
	} else if err != nil {
		ue.GmmLog.Errorf("UECM_Registration Error[%+v]", err)
	}

	problemDetails, err = consumer.SDMGetAmData(ctx, ue)
	if problemDetails != nil {
		ue.GmmLog.Errorf("SDM_Get AmData Failed Problem[%+v]", problemDetails)
	} else if err != nil {
		return fmt.Errorf("SDM_Get AmData Error[%+v]", err)
	}

	problemDetails, err = consumer.SDMGetSmfSelectData(ctx, ue)
	if problemDetails != nil {
		ue.GmmLog.Errorf("SDM_Get SmfSelectData Failed Problem[%+v]", problemDetails)
	} else if err != nil {
		return fmt.Errorf("SDM_Get SmfSelectData Error[%+v]", err)
	}

	problemDetails, err = consumer.SDMGetUeContextInSmfData(ctx, ue)
	if problemDetails != nil {
		ue.GmmLog.Errorf("SDM_Get UeContextInSmfData Failed Problem[%+v]", problemDetails)
	} else if err != nil {
		return fmt.Errorf("SDM_Get UeContextInSmfData Error[%+v]", err)
	}

	problemDetails, err = consumer.SDMSubscribe(ctx, ue)
	if problemDetails != nil {
		ue.GmmLog.Errorf("SDM Subscribe Failed Problem[%+v]", problemDetails)
	} else if err != nil {
		ue.GmmLog.Errorf("SDM Subscribe Error[%+v]", err)
		return fmt.Errorf("SDM Subscribe Error[%+v]", err)
	}
	ue.SubscriptionDataValid = true
	return nil
}

// getSubscribedNssai fetches the UE's slice subscription, and returns an error only if
// the UDM did not answer. The caller needs that distinction: an empty NSSAI because the
// UDM said so and an empty NSSAI because it could not be reached demand different
// answers to the UE.
func getSubscribedNssai(ctx ctxt.Context, ue *context.AmfUe) error {
	amfSelf := context.AMF_Self()
	configureSearchUDMRequest := func(request Nnrf_NFDiscovery.ApiSearchNFInstancesRequest) Nnrf_NFDiscovery.ApiSearchNFInstancesRequest {
		return request.Supi(ue.GetSupi())
	}
	for {
		err := consumer.SearchUdmSdmInstance(ctx, ue, amfSelf.NrfUri, models.NFTYPE_UDM, models.NFTYPE_AMF, configureSearchUDMRequest)
		if err != nil {
			ue.GmmLog.Errorf("AMF can not select an Nudm_SDM Instance by NRF[Error: %+v]", err)
			time.Sleep(2 * time.Second)
		} else {
			break
		}
	}
	problemDetails, err := consumer.SDMGetSliceSelectionSubscriptionData(ctx, ue)
	unavailable := sliceSubscriptionUnavailable(problemDetails, err)
	switch {
	case unavailable != nil:
		ue.GmmLog.Errorf("SDM_Get Slice Selection Subscription Data unavailable: %+v", unavailable)
	case problemDetails != nil:
		// A 404: the UDM holds no slice data for this subscriber. A normal answer that
		// leaves SubscribedNssai empty, not a failure to log as an error.
		ue.GmmLog.Debugf("the UDM has no slice subscription for the subscriber: %+v", problemDetails)
	}

	return unavailable
}

// rejectAndTearDownForRegistration rejects an initial registration with cause and tears down
// what the attempt left: it releases N2 and removes the UE. After a congestion reject the UE
// retries, and a context left in ContextSetup would take that retry for a state mismatch and
// drop it.
func rejectAndTearDownForRegistration(ue *context.AmfUe, ranUe *context.RanUe, anType models.AccessType, cause uint8) {
	sendRegistrationRejectForRegistration(ranUe, cause, "")
	ngap_message.SendUEContextReleaseCommand(ranUe, context.UeContextN2NormalRelease,
		ngapType.CausePresentNas, ngapType.CauseNasPresentNormalRelease)
	// Lawful Interception IRI-POI: the UE context goes, and every access with it.
	reportAbortedRegistration(ue, anType, true)
	ue.PublishUeCtxtInfoOnRemoval(anType)
	ue.Remove()
}

// sliceSubscriptionUnavailable tells a slice-selection fetch that settled the subscription
// from one that did not. Only a 404 settles it: the UDM holds no slice data for this
// subscriber, which is treated like any other empty NSSAI. Any other problem -- a 400, 401
// or 403 about the AMF's own request, a 408 or 429 asking it to try again, a server error,
// or a problem with no status -- and no response at all leave the subscription unknown.
func sliceSubscriptionUnavailable(problemDetails *models.ProblemDetails, err error) error {
	if problemDetails != nil {
		if problemDetails.GetStatus() == http.StatusNotFound {
			return nil
		}

		return fmt.Errorf("slice selection subscription data unavailable: %v", problemDetails)
	}

	return err
}

// TS 23.502 4.2.2.2.3 Registration with AMF Re-allocation
func handleRequestedNssai(ctx ctxt.Context, ue *context.AmfUe, registrationRequest *nasMessage.RegistrationRequest, anType models.AccessType) error {
	amfSelf := context.AMF_Self()
	ranUe := ue.GetRanUe(anType)
	if ranUe == nil {
		return fmt.Errorf("RanUe[%v] is nil", anType)
	}

	if registrationRequest != nil && registrationRequest.RequestedNSSAI != nil {
		requestedNssai, err := nasconv.RequestedNssaiToModels(registrationRequest.RequestedNSSAI)
		if err != nil {
			return fmt.Errorf("decode failed at RequestedNSSAI[%s]", err)
		}

		ue.GmmLog.Infof("RequestedNssai: %+v", requestedNssai)

		needSliceSelection := rebuildAllowedNssaiFromRequested(ue, anType, requestedNssai)

		if needSliceSelection {
			if ue.NssfUri == "" {
				for {
					err := consumer.SearchNssfNSSelectionInstance(ctx, ue, amfSelf.NrfUri, models.NFTYPE_NSSF, models.NFTYPE_AMF, nil)
					if err != nil {
						ue.GmmLog.Errorf("AMF can not select an NSSF Instance by NRF[Error: %+v]", err)
						time.Sleep(2 * time.Second)
					} else {
						break
					}
				}
			}

			// Step 4
			problemDetails, err := consumer.NSSelectionGetForRegistration(ctx, ue, requestedNssai)
			if problemDetails != nil {
				ue.GmmLog.Errorf("NSSelection Get Failed Problem[%+v]", problemDetails)
				gmm_message.SendRegistrationReject(ranUe, nasMessage.Cause5GMMProtocolErrorUnspecified, "")
				return fmt.Errorf("handle Requested Nssai of UE failed")
			} else if err != nil {
				ue.GmmLog.Errorf("NSSelection Get Error[%+v]", err)
				gmm_message.SendRegistrationReject(ranUe, nasMessage.Cause5GMMProtocolErrorUnspecified, "")
				return fmt.Errorf("handle Requested Nssai of UE failed")
			}

			// Step 5: Initial AMF send Namf_Communication_RegistrationCompleteNotify to old AMF
			req := models.NewUeRegStatusUpdateReqData(models.UECONTEXTTRANSFERSTATUS_NOT_TRANSFERRED)
			_, problemDetails, err = consumer.RegistrationStatusUpdate(ctx, ue, *req)
			if problemDetails != nil {
				ue.GmmLog.Errorf("Registration Status Update Failed Problem[%+v]", problemDetails)
			} else if err != nil {
				ue.GmmLog.Errorf("Registration Status Update Error[%+v]", err)
			}

			// Step 6
			searchTargetAmfQueryParam := func(request Nnrf_NFDiscovery.ApiSearchNFInstancesRequest) Nnrf_NFDiscovery.ApiSearchNFInstancesRequest {
				if ue.NetworkSliceInfo == nil {
					return request
				}

				netwotkSliceInfo := ue.NetworkSliceInfo
				if netwotkSliceInfo.GetTargetAmfSet() != "" {
					// TS 29.531
					// TargetAmfSet format: ^[0-9]{3}-[0-9]{2-3}-[A-Fa-f0-9]{2}-[0-3][A-Fa-f0-9]{2}$
					// mcc-mnc-amfRegionId(8 bit)-AmfSetId(10 bit)
					targetAmfSetToken := strings.Split(netwotkSliceInfo.GetTargetAmfSet(), "-")
					if len(targetAmfSetToken) != 4 {
						ue.GmmLog.Errorf("invalid TargetAmfSet %q: want mcc-mnc-amfRegionId-amfSetId",
							netwotkSliceInfo.GetTargetAmfSet())
						return request
					}
					guami := amfSelf.ServedGuamiList[0]
					targetAmfPlmnId := models.NewPlmnId(targetAmfSetToken[0], targetAmfSetToken[1])

					if guamiPlmnId := guami.GetPlmnId(); !reflect.DeepEqual(guamiPlmnId, *targetAmfPlmnId) {
						request = request.TargetPlmnList([]models.PlmnId{*targetAmfPlmnId})
						plmnId := models.NewPlmnId(guamiPlmnId.GetMcc(), guamiPlmnId.GetMnc())
						request = request.RequesterPlmnList([]models.PlmnId{*plmnId})
					}

					request = request.AmfRegionId(targetAmfSetToken[2])
					request = request.AmfSetId(targetAmfSetToken[3])
				} else if candidateAmfList := netwotkSliceInfo.GetCandidateAmfList(); len(candidateAmfList) > 0 {
					// TODO: select candidate Amf based on local poilcy
					request = request.TargetNfInstanceId(candidateAmfList[0])
				}

				return request
			}

			err = consumer.SearchAmfCommunicationInstance(ctx, ue, amfSelf.NrfUri,
				models.NFTYPE_AMF, models.NFTYPE_AMF, searchTargetAmfQueryParam)
			if err == nil {
				// Condition (A) Step 7: initial AMF find Target AMF via NRF ->
				// Send Namf_Communication_N1MessageNotify to Target AMF
				if ranUe.Ran == nil {
					return fmt.Errorf("RanUe.Ran is nil")
				}
				ueContext := consumer.BuildUeContextModel(ue)
				ranId := ranUe.Ran.RanId
				ranNodeId := models.NewNullableGlobalRanNodeId(ranId)
				allowedNssai := models.NewAllowedNssai(ue.GetAllowedNssai(anType), anType)
				registerContext := models.NewRegistrationContextContainer(ueContext, anType, int32(ranUe.RanUeNgapId), *ranNodeId, amfSelf.Name, ue.GetLocation())
				registerContext.SetRrcEstCause(ranUe.RRCEstablishmentCause)
				registerContext.SetUeContextRequest(ranUe.UeContextRequest)
				registerContext.SetAnN2IPv4Addr(ranUe.Ran.GnbIp)
				registerContext.SetAllowedNssai(*allowedNssai)

				if rejectedNssaiInPlmn := ue.NetworkSliceInfo.GetRejectedNssaiInPlmn(); len(rejectedNssaiInPlmn) > 0 {
					registerContext.SetRejectedNssaiInPlmn(rejectedNssaiInPlmn)
				}
				if rejectedNssaiInTa := ue.NetworkSliceInfo.GetRejectedNssaiInTa(); len(rejectedNssaiInTa) > 0 {
					registerContext.SetRejectedNssaiInTa(rejectedNssaiInTa)
				}

				var n1Message bytes.Buffer
				registrationRequest.EncodeRegistrationRequest(&n1Message)
				callback.SendN1MessageNotifyAtAMFReAllocation(ue, n1Message.Bytes(), registerContext)
			} else {
				// Condition (B) Step 7: initial AMF can not find Target AMF via NRF -> Send Reroute NAS Request to RAN
				allowedNssaiNgap := ngapconv.AllowedNssaiToNgap(ue.GetAllowedNssai(anType))
				ngap_message.SendRerouteNasRequest(ue, anType, nil, ranUe.InitialUEMessage, &allowedNssaiNgap)
			}
			return nil
		}
	}

	// if registration request has no requested nssai, or non of snssai in requested nssai is permitted by nssf
	// then use ue subscribed snssai which is marked as default as allowed nssai
	if ue.AllowedNssaiLen(anType) == 0 {
		for _, snssai := range ue.SubscribedNssai {
			if snssai.GetDefaultIndication() {
				if amfSelf.InPlmnSupportList(snssai.GetSubscribedSnssai()) {
					allowedSnssai := models.NewAllowedSnssai(snssai.GetSubscribedSnssai())
					ue.AppendAllowedNssai(anType, *allowedSnssai)
				}
			}
		}
	}
	return nil
}

func rebuildAllowedNssaiFromRequested(
	ue *context.AmfUe,
	anType models.AccessType,
	requestedNssai []models.MappingOfSnssai,
) bool {
	ue.SetAllowedNssai(anType, nil)

	for _, requestedSnssai := range requestedNssai {
		servingSnssai, _ := requestedSnssai.GetServingSnssaiOk()
		if !ue.InSubscribedNssai(servingSnssai) {
			return true
		}

		// A literal, not models.NewSnssai: Sd is copied as a pointer that may be nil.
		sd, _ := servingSnssai.GetSdOk()
		allowedSnssai := models.NewAllowedSnssai(models.Snssai{
			Sst: servingSnssai.GetSst(),
			Sd:  sd,
		})
		allowedSnssai.SetMappedHomeSnssai(requestedSnssai.GetHomeSnssai())
		if !ue.InAllowedNssai(allowedSnssai.GetAllowedSnssai(), anType) {
			ue.AppendAllowedNssai(anType, *allowedSnssai)
		}
	}

	return false
}

func assignLadnInfo(ue *context.AmfUe, registrationRequest *nasMessage.RegistrationRequest, accessType models.AccessType) {
	amfSelf := context.AMF_Self()

	ue.LadnInfo = nil
	if registrationRequest != nil && registrationRequest.LADNIndication != nil {
		ue.LadnInfo = make([]context.LADN, 0)
		// request for LADN information
		if registrationRequest.LADNIndication.GetLen() == 0 {
			if ue.HasWildCardSubscribedDNN() {
				for _, ladn := range amfSelf.LadnPool {
					if ue.TaiListInRegistrationArea(ladn.TaiLists, accessType) {
						ue.LadnInfo = append(ue.LadnInfo, *ladn)
					}
				}
			} else {
				for _, snssaiInfos := range ue.SmfSelectionData.GetSubscribedSnssaiInfos() {
					for _, dnnInfo := range snssaiInfos.GetDnnInfos() {
						if ladn, ok := amfSelf.LadnPool[*dnnInfo.GetDnn().String]; ok { // check if this dnn is a ladn
							if ue.TaiListInRegistrationArea(ladn.TaiLists, accessType) {
								ue.LadnInfo = append(ue.LadnInfo, *ladn)
							}
						}
					}
				}
			}
		} else {
			requestedLadnList := nasConvert.LadnToModels(registrationRequest.GetLADNDNNValue())
			for _, requestedLadn := range requestedLadnList {
				if ladn, ok := amfSelf.LadnPool[requestedLadn]; ok {
					if ue.TaiListInRegistrationArea(ladn.TaiLists, accessType) {
						ue.LadnInfo = append(ue.LadnInfo, *ladn)
					}
				}
			}
		}
	} else if ue.SmfSelectionData != nil {
		for _, snssaiInfos := range ue.SmfSelectionData.GetSubscribedSnssaiInfos() {
			for _, dnnInfo := range snssaiInfos.GetDnnInfos() {
				if *dnnInfo.GetDnn().String != "*" {
					if ladn, ok := amfSelf.LadnPool[*dnnInfo.GetDnn().String]; ok {
						if ue.TaiListInRegistrationArea(ladn.TaiLists, accessType) {
							ue.LadnInfo = append(ue.LadnInfo, *ladn)
						}
					}
				}
			}
		}
	}
}

func HandleIdentityResponse(ue *context.AmfUe, identityResponse *nasMessage.IdentityResponse) error {
	if ue == nil {
		return fmt.Errorf("AmfUe is nil")
	}

	ue.GmmLog.Info("Handle Identity Response")

	mobileIdentityContents := identityResponse.GetMobileIdentityContents()
	if len(mobileIdentityContents) == 0 {
		return fmt.Errorf("empty MobileIdentity contents in Identity Response")
	}
	switch nasConvert.GetTypeOfIdentity(mobileIdentityContents[0]) { // get type of identity
	case nasMessage.MobileIdentity5GSTypeSuci:
		var plmnId string
		var err error
		ue.Suci, plmnId, err = nasConvert.SuciToString(mobileIdentityContents)
		if err != nil {
			return fmt.Errorf("decode SUCI failed: %w", err)
		}
		// The LI point of interception needs the SUCI members, and the string above
		// cannot be parsed back into them without loss — see amf/lawfulintercept.
		ue.SetSuciRaw(mobileIdentityContents)
		plmnID, err := util.PlmnIdStringToModels(plmnId)
		if err != nil {
			err = fmt.Errorf("invalid SUCI: %w", err)
			ue.GmmLog.Errorln(err)
			return err
		}
		ue.PlmnId = plmnID
		ue.GmmLog.Debugf("get SUCI: %s", ue.Suci)
	case nasMessage.MobileIdentity5GSType5gGuti:
		if ue.MacFailed {
			return fmt.Errorf("NAS message integrity check failed")
		}
		_, guti := nasconv.GutiToString(mobileIdentityContents)
		ue.SetGuti(guti)
		ue.GmmLog.Debugf("get GUTI: %s", guti)
	case nasMessage.MobileIdentity5GSType5gSTmsi:
		if ue.MacFailed {
			return fmt.Errorf("NAS message integrity check failed")
		}
		sTmsi := hex.EncodeToString(mobileIdentityContents[1:])
		if len(sTmsi) != 12 {
			return fmt.Errorf("5G-S-TMSI has unexpected length in Identity Response (%d hex chars, want 12): %q", len(sTmsi), sTmsi)
		}
		if tmp, err := strconv.ParseUint(sTmsi[4:], 16, 32); err != nil {
			return err
		} else {
			ue.SetTmsi(int32(tmp))
		}
		ue.GmmLog.Debugf("get 5G-S-TMSI: %s", sTmsi)
	case nasMessage.MobileIdentity5GSTypeImei:
		if ue.MacFailed {
			return fmt.Errorf("NAS message integrity check failed")
		}
		imei := nasConvert.PeiToString(mobileIdentityContents)
		ue.SetPei(imei)
		ue.GmmLog.Debugf("get PEI: %s", imei)
	case nasMessage.MobileIdentity5GSTypeImeisv:
		if ue.MacFailed {
			return fmt.Errorf("NAS message integrity check failed")
		}
		imeisv := nasConvert.PeiToString(mobileIdentityContents)
		ue.SetPei(imeisv)
		ue.GmmLog.Debugf("get PEI: %s", imeisv)
	}
	return nil
}

// TS 24501 5.6.3.2
func HandleNotificationResponse(ue *context.AmfUe, notificationResponse *nasMessage.NotificationResponse) error {
	ue.GmmLog.Info("Handle Notification Response")

	if ue.MacFailed {
		return fmt.Errorf("NAS message integrity check failed")
	}

	if ue.T3565 != nil {
		ue.T3565.Stop()
		ue.T3565 = nil // clear the timer
	}

	if notificationResponse != nil && notificationResponse.PDUSessionStatus != nil {
		psiArray := nasConvert.PSIToBooleanArray(notificationResponse.Buffer)
		for psi := 1; psi <= 15; psi++ {
			pduSessionId := int32(psi)
			if smContext, ok := ue.SmContextFindByPDUSessionID(pduSessionId); ok {
				if !psiArray[psi] {
					cause := models.CAUSE_PDU_SESSION_STATUS_MISMATCH
					causeAll := &context.CauseAll{
						Cause: &cause,
					}
					problemDetail, err := consumer.SendReleaseSmContextRequest(ue, smContext, causeAll, "", nil)
					if problemDetail != nil {
						ue.GmmLog.Errorf("Release SmContext Failed Problem[%+v]", problemDetail)
					} else if err != nil {
						ue.GmmLog.Errorf("Release SmContext Error[%v]", err.Error())
					}
				}
			}
		}
	}
	return nil
}

func HandleConfigurationUpdateComplete(ue *context.AmfUe,
	configurationUpdateComplete *nasMessage.ConfigurationUpdateComplete,
) error {
	ue.GmmLog.Info("Handle Configuration Update Complete")

	if ue.MacFailed {
		return fmt.Errorf("NAS message integrity check failed")
	}

	// TODO: Stop timer T3555 in TS 24.501 Figure 5.4.4.1.1 in handler
	// TODO: Send acknowledgment by Nudm_SMD_Info_Service to UDM in handler

	return nil
}

func AuthenticationProcedure(ctx ctxt.Context, ue *context.AmfUe, accessType models.AccessType) (bool, error) {
	ue.GmmLog.Info("Authentication procedure")

	// Check whether UE has SUCI and SUPI
	if IdentityVerification(ue) {
		ue.GmmLog.Debugln("UE has SUCI / SUPI")
		if ue.SecurityContextIsValid() {
			ue.GmmLog.Debugln("UE has a valid security context - skip the authentication procedure")
			return true, nil
		}
	} else {
		// Request UE's SUCI by sending identity request
		gmm_message.SendIdentityRequest(ue.GetRanUe(accessType), nasMessage.MobileIdentity5GSTypeSuci)
		return false, nil
	}

	amfSelf := context.AMF_Self()

	// TODO: consider ausf group id, Routing ID part of SUCI
	resp, err := consumer.SendSearchNFInstances(ctx, amfSelf.NrfUri, models.NFTYPE_AUSF, models.NFTYPE_AMF, nil)
	if err != nil {
		ue.GmmLog.Error("AMF can not select an AUSF by NRF")
		return false, err
	}

	// select the first AUSF, TODO: select base on other info
	var ausfUri string
	for _, nfProfile := range resp.GetNfInstances() {
		ue.AusfId = nfProfile.GetNfInstanceId()
		ausfUri = util.SearchNFServiceUri(nfProfile, models.SERVICENAME_NAUSF_AUTH, models.NFSERVICESTATUS_REGISTERED)
		if ausfUri != "" {
			break
		}
	}
	if ausfUri == "" {
		err = fmt.Errorf("AMF can not select an AUSF by NRF")
		ue.GmmLog.Errorln(err.Error())
		return false, err
	}
	ue.AusfUri = ausfUri

	response, problemDetails, err := consumer.SendUEAuthenticationAuthenticateRequest(ctx, ue, nil)
	if err != nil {
		ue.GmmLog.Errorf("Nausf_UEAU Authenticate Request Error: %+v", err)
		return false, errors.New("Authentication procedure failed")
	} else if problemDetails != nil {
		ue.GmmLog.Errorf("Nausf_UEAU Authenticate Request Failed: %+v", problemDetails)
		return false, errors.New("error response from AUSF")
	}
	ue.AuthenticationCtx = response
	ue.ABBA = []uint8{0x00, 0x00} // set ABBA value as described at TS 33.501 Annex A.7.1

	// As per the Specification 33.501 - 6.2.3.2 Key identification
	if ue.NgKsi.GetTsc() == models.SCTYPE_NATIVE {
		ue.NgKsi.SetKsi((ue.NgKsi.GetKsi() + 1) % 7)
	}
	ue.GmmLog.Infoln("ngKSI after 5G-AKA:", ue.NgKsi.GetKsi())

	gmm_message.SendAuthenticationRequest(ue.GetRanUe(accessType))
	return false, nil
}

func NetworkInitiatedDeregistrationProcedure(ctx ctxt.Context, ue *context.AmfUe, accessType models.AccessType) (err error) {
	anType := util.AnTypeToNas(accessType)
	if ue.CmConnect(accessType) && ue.State[accessType].Is(context.Registered) {
		// setting reregistration required flag to true
		//
		// **Nothing is reported here, because the procedure is not over.** It is still a
		// deregistration: the UE answers with a DEREGISTRATION ACCEPT,
		// HandleDeregistrationAccept runs, and the state becomes Deregistered — and every SM
		// context is released below, on this branch as much as the other. So the record is
		// emitted where the procedure completes: HandleDeregistrationAccept.
		gmm_message.SendDeregistrationRequest(ue.GetRanUe(accessType), anType, true, 0)
	} else {
		// Lawful Interception IRI-POI: this branch actually deregisters the UE, so
		// emit an AMFDeregistration xIRI (network-initiated) for a tasked target.
		// Silent no-op unless LI is configured.
		//
		// One access here, and it is the one this procedure was called for — a
		// network-initiated deregistration names its access rather than reading one
		// out of a request.
		reportDeregistration(ue, true, lawfulintercept.AccessScope(accessType), nil)

		// The binding goes only if the UE is left registered nowhere. Reported before
		// SetDeregisteredState, so the state this reads is the one the record
		// describes; a dual-registered UE losing one access keeps the binding, and the
		// element keeps producing records under it.
		// false, not a converted NAS value: a network-initiated deregistration is for
		// the one access this procedure was called for.
		releasesBinding := deregisteringEveryAccess(ue, false, accessType)
		SetDeregisteredState(ue, anType)
		if releasesBinding {
			reportIdentifierDeassociation(ue, nil)
		}
	}
	// TODO: Need to implement Nudm_SDM_Unsubscribe

	var problemDetails *models.ProblemDetails
	ue.SmContextList.Range(func(key, value any) bool {
		smContext := value.(*context.SmContext)

		if smContext.AccessType() == accessType {
			ue.GmmLog.Infof("Sending SmContext [slice: %v, dnn: %v] Release Request to SMF", smContext.Snssai(), smContext.Dnn())
			problemDetails, err = consumer.SendReleaseSmContextRequest(ue, smContext, nil, "", nil)
			if problemDetails != nil {
				ue.GmmLog.Errorf("Release SmContext Failed Problem[%+v]", problemDetails)
			} else if err != nil {
				ue.GmmLog.Errorf("Release SmContext Error[%v]", err.Error())
			}
		}
		return true
	})

	if ue.AmPolicyAssociation != nil {
		terminateAmPolicyAssocaition := true
		switch accessType {
		case models.ACCESSTYPE__3_GPP_ACCESS:
			terminateAmPolicyAssocaition = ue.State[models.ACCESSTYPE_NON_3_GPP_ACCESS].Is(context.Deregistered)
		case models.ACCESSTYPE_NON_3_GPP_ACCESS:
			terminateAmPolicyAssocaition = ue.State[models.ACCESSTYPE__3_GPP_ACCESS].Is(context.Deregistered)
		}

		if terminateAmPolicyAssocaition {
			ue.GmmLog.Infof("Sending AmPolicyControlDelete to AMF")
			problemDetails, err = consumer.AMPolicyControlDelete(ctx, ue)
			if problemDetails != nil {
				err = fmt.Errorf("AM Policy Control Delete Failed Problem[%+v]", problemDetails)
				// Should error be logged here ?
				ue.GmmLog.Errorln(err)
			} else if err != nil {
				err = fmt.Errorf("AM Policy Control Delete Error[%v]", err.Error())
				ue.GmmLog.Errorln(err)
			}
		}
	}
	// if ue is not connected mode, removing UE Context
	if !ue.State[accessType].Is(context.Registered) {
		if ue.CmConnect(accessType) {
			ngap_message.SendUEContextReleaseCommand(ue.GetRanUe(models.ACCESSTYPE__3_GPP_ACCESS),
				context.UeContextReleaseDueToNwInitiatedDeregistraion, ngapType.CausePresentNas, ngapType.CauseNasPresentDeregister)
		} else {
			ue.GmmLog.Infof("Removing UE Context")
			// Lawful Interception IRI-POI: the UE context goes, and a registration on the
			// other access with it.
			reportAbortedRegistration(ue, accessType, true)
			ue.PublishUeCtxtInfoOnRemoval(accessType)
			ue.Remove()
		}
	}
	return err
}

// TS 24501 5.6.1
func HandleServiceRequest(ctx ctxt.Context, ue *context.AmfUe, anType models.AccessType,
	serviceRequest *nasMessage.ServiceRequest,
) error {
	if ue == nil {
		return fmt.Errorf("AmfUe is nil")
	}

	ranUe := ue.GetRanUe(anType)
	if ranUe == nil {
		return fmt.Errorf("RanUe[%v] is nil", anType)
	}

	ue.GmmLog.Infoln("handle Service Request")

	if ue.T3513 != nil {
		ue.T3513.Stop()
		ue.T3513 = nil // clear the timer
	}
	if ue.T3565 != nil {
		ue.T3565.Stop()
		ue.T3565 = nil // clear the timer
	}

	// Set No ongoing
	if procedure := ue.GetOnGoing(anType).Procedure; procedure == context.OnGoingProcedurePaging {
		ue.SetOnGoing(anType, &context.OnGoingProcedureWithPrio{
			Procedure: context.OnGoingProcedureNothing,
		})
	} else if procedure != context.OnGoingProcedureNothing {
		ue.GmmLog.Warnf("UE should not be in OnGoing[%s]", procedure)
	}

	// Send Authtication / Security Procedure not support
	// Rejecting ServiceRequest if it is received in Deregistered State
	if !ue.SecurityContextIsValid() || ue.State[anType].Current() == context.Deregistered {
		ue.GmmLog.Warnf("no security context: SUPI[%s]", ue.GetSupi())
		gmm_message.SendServiceReject(ranUe, nil, nasMessage.Cause5GMMUEIdentityCannotBeDerivedByTheNetwork)
		ngap_message.SendUEContextReleaseCommand(ranUe,
			context.UeContextN2NormalRelease, ngapType.CausePresentNas, ngapType.CauseNasPresentNormalRelease)
		return nil
	}

	// TS 24.501 8.2.6.21: if the UE is sending a REGISTRATION REQUEST message as an initial NAS message,
	// the UE has a valid 5G NAS security context and the UE needs to send non-cleartext IEs
	// TS 24.501 4.4.6: When the UE sends a REGISTRATION REQUEST or SERVICE REQUEST message that includes a NAS message
	// container IE, the UE shall set the security header type of the initial NAS message to "integrity protected"
	if serviceRequest.NASMessageContainer != nil {
		contents := serviceRequest.GetNASMessageContainerContents()

		// TS 24.501 4.4.6: When the UE sends a REGISTRATION REQUEST or SERVICE REQUEST message that includes a NAS
		// message container IE, the UE shall set the security header type of the initial NAS message to
		// "integrity protected"; then the AMF shall decipher the value part of the NAS message container IE
		err := security.NASEncrypt(ue.CipheringAlg, ue.KnasEnc, ue.ULCount.Get(), nas_security.GetBearerType(anType),
			security.DirectionUplink, contents)

		if err != nil {
			ue.SecurityContextAvailable = false
		} else {
			m := nas.NewMessage()
			if err := m.GmmMessageDecode(&contents); err != nil {
				return err
			}

			messageType := m.GmmHeader.GetMessageType()
			if messageType != nas.MsgTypeServiceRequest {
				return errors.New("the payload of NAS message Container is not service request")
			}
			// TS 24.501 4.4.6: The AMF shall consider the NAS message that is obtained from the NAS message container
			// IE as the initial NAS message that triggered the procedure
			serviceRequest = m.ServiceRequest
		}
		// TS 33.501 6.4.6 step 3: if the initial NAS message was protected but did not pass the integrity check
		ue.RetransmissionOfInitialNASMsg = ue.MacFailed
	}

	serviceType := serviceRequest.GetServiceTypeValue()
	var reactivationResult, acceptPduSessionPsi *[16]bool
	var errPduSessionId, errCause []uint8
	var targetPduSessionId int32
	suList := ngapType.PDUSessionResourceSetupListSUReq{}
	ctxList := ngapType.PDUSessionResourceSetupListCxtReq{}

	if serviceType == nasMessage.ServiceTypeEmergencyServices ||
		serviceType == nasMessage.ServiceTypeEmergencyServicesFallback {
		ue.GmmLog.Warnln("emergency service is not supported")
	}

	if ue.MacFailed {
		ue.SecurityContextAvailable = false
		ue.GmmLog.Warnf("security context exists but integrity check failed with existing context: SUPI[%s]", ue.GetSupi())
		gmm_message.SendServiceReject(ranUe, nil, nasMessage.Cause5GMMUEIdentityCannotBeDerivedByTheNetwork)
		ngap_message.SendUEContextReleaseCommand(ranUe,
			context.UeContextN2NormalRelease, ngapType.CausePresentNas, ngapType.CauseNasPresentNormalRelease)
		return nil
	}

	// TODO: workaround to send service accept in ICSR
	ranUe.UeContextRequest = true
	if serviceType == nasMessage.ServiceTypeSignalling {
		err := sendServiceAcceptForServiceRequest(ue, anType, serviceType, ctxList, suList, nil, nil, nil, nil)
		return err
	}
	n1n2Message := pendingMessage(ue)
	// The session whose pending N2 information is delivered below is left out of the uplink data
	// reactivation, so it gets one setup item. Only a Mobile Terminated Services request delivers
	// it: for another service type the session is reactivated as usual, or it would get none.
	if serviceType == nasMessage.ServiceTypeMobileTerminatedServices {
		n1n2Message = checkPending(ue, n1n2Message)
		if n1n2Message != nil && n1n2Message.N2Info != nil {
			requestData, _ := n1n2Message.Request.GetJsonDataOk()
			n2InfoContainer, _ := requestData.GetN2InfoContainerOk()
			smInfo, _ := n2InfoContainer.GetSmInfoOk()
			targetPduSessionId = smInfo.GetPduSessionId()
		}
	}

	// reactivated has the N2 information of the sessions whose reactivation gave the accept a setup item.
	reactivated := make(map[int32][]byte)
	if serviceRequest.UplinkDataStatus != nil {
		uplinkDataPsi := nasConvert.PSIToBooleanArray(serviceRequest.UplinkDataStatus.Buffer)
		reactivationResult = new([16]bool)
		ue.SmContextList.Range(func(key, value any) bool {
			pduSessionID := key.(int32)
			smContext := value.(*context.SmContext)

			if pduSessionID != targetPduSessionId {
				if uplinkDataPsi[pduSessionID] && smContext.AccessType() == models.ACCESSTYPE__3_GPP_ACCESS {
					response, errRes, _, err := sendUpdateSmContextActivateUpCnxState(
						ctx, ue, smContext, models.ACCESSTYPE__3_GPP_ACCESS)
					if err != nil {
						ue.GmmLog.Errorf("SendUpdateSmContextActivateUpCnxState[pduSessionID:%d] Error: %+v",
							pduSessionID, err)
					} else if response == nil {
						reactivationResult[pduSessionID] = true
						errPduSessionId = append(errPduSessionId, uint8(pduSessionID))
						cause := nasMessage.Cause5GMMProtocolErrorUnspecified
						if errRes != nil && errRes.HasJsonData() {
							errJSON, _ := errRes.GetJsonDataOk()
							errDetail := errJSON.GetError()
							switch errDetail.GetCause() {
							case OUT_OF_LADN_SERVICE_AREA:
								cause = nasMessage.Cause5GMMLADNNotAvailable
							case PRIORITIZED_SERVICES_ONLY:
								cause = nasMessage.Cause5GMMRestrictedServiceArea
							case DNN_CONGESTION, S_NSSAI_CONGESTION:
								cause = nasMessage.Cause5GMMInsufficientUserPlaneResourcesForThePDUSession
							}
						}
						errCause = append(errCause, cause)
					} else if ranUe.UeContextRequest {
						binaryDataN2SmInformation, err := util.ReadAndCleanupBinaryTempFile(response.GetBinaryDataN2SmInformation())
						if err != nil {
							ue.GmmLog.Errorf("error reading BinaryDataN2SmInformation: %+v", err)
						}
						if len(binaryDataN2SmInformation) != 0 {
							reactivated[pduSessionID] = binaryDataN2SmInformation
						}
						ngap_message.AppendPDUSessionResourceSetupListCxtReq(&ctxList,
							pduSessionID, smContext.Snssai(), nil, binaryDataN2SmInformation)
					} else {
						binaryDataN2SmInformation, err := util.ReadAndCleanupBinaryTempFile(response.GetBinaryDataN2SmInformation())
						if err != nil {
							ue.GmmLog.Errorf("error reading BinaryDataN2SmInformation: %+v", err)
						}
						if len(binaryDataN2SmInformation) != 0 {
							reactivated[pduSessionID] = binaryDataN2SmInformation
						}
						ngap_message.AppendPDUSessionResourceSetupListSUReq(&suList,
							pduSessionID, smContext.Snssai(), nil, binaryDataN2SmInformation)
					}
				}
			}
			return true
		})
	}
	if serviceRequest.PDUSessionStatus != nil {
		acceptPduSessionPsi = new([16]bool)
		psiArray := nasConvert.PSIToBooleanArray(serviceRequest.PDUSessionStatus.Buffer)
		ue.SmContextList.Range(func(key, value any) bool {
			pduSessionID := key.(int32)
			smContext := value.(*context.SmContext)
			if smContext.AccessType() == anType {
				if !psiArray[pduSessionID] {
					cause := models.CAUSE_PDU_SESSION_STATUS_MISMATCH
					causeAll := &context.CauseAll{
						Cause: &cause,
					}
					problemDetail, err := sendReleaseSmContextRequest(ue, smContext, causeAll, "", nil)
					if problemDetail != nil {
						ue.GmmLog.Errorf("Release SmContext Failed Problem[%+v]", problemDetail)
					} else if err != nil {
						ue.GmmLog.Errorf("Release SmContext Error[%v]", err.Error())
					}
				} else {
					acceptPduSessionPsi[pduSessionID] = true
				}
			}
			return true
		})
	}
	// settled is false while there is something left to do for the pending message: delivering it, for
	// which the UE sends a Mobile Terminated Services request (TS 24.501 clause 5.6.1.2.1), telling its
	// sender that this failed or that the UE does not allow the session on 3GPP access, or having the
	// UE allow it or the SMF move it there.
	settled := serviceType == nasMessage.ServiceTypeMobileTerminatedServices
	// pendingSetup is the pending message whose setup item goes out with the Service Accept.
	var pendingSetup *context.N1N2Message
	replacePendingSetup(ue, n1n2Message, reactivated)
	switch serviceType {
	case nasMessage.ServiceTypeMobileTerminatedServices: // Trigger by Network
		if n1n2Message != nil {
			// Again, since the session may have been released above.
			n1n2Message = checkPending(ue, n1n2Message)
		}
		if n1n2Message == nil {
			err := sendServiceAcceptForServiceRequest(ue, anType, serviceType, ctxList, suList,
				acceptPduSessionPsi, reactivationResult, errPduSessionId, errCause)
			if err != nil {
				return err
			}
		} else {
			requestData, _ := n1n2Message.Request.GetJsonDataOk()
			n1Msg, n2Info := n1n2Message.N1Msg, n1n2Message.N2Info

			// downlink signalling
			if n2Info == nil {
				err := sendServiceAcceptForServiceRequest(ue, anType, serviceType, ctxList, suList, acceptPduSessionPsi,
					reactivationResult, errPduSessionId, errCause)
				if err != nil {
					return err
				}
				deliverPendingN1(ue, anType, n1n2Message)
				return nil
			}
			// TODO: Area of validity for the N2 SM information
			n2InfoContainer, _ := requestData.GetN2InfoContainerOk()
			smInfo, _ := n2InfoContainer.GetSmInfoOk()
			smContext, _ := ue.SmContextFindByPDUSessionID(smInfo.GetPduSessionId())

			if smContext.AccessType() == models.ACCESSTYPE_NON_3_GPP_ACCESS {
				if serviceRequest.AllowedPDUSessionStatus != nil {
					allowPduSessionPsi := nasConvert.PSIToBooleanArray(serviceRequest.AllowedPDUSessionStatus.Buffer)
					if reactivationResult == nil {
						reactivationResult = new([16]bool)
					}
					if allowPduSessionPsi[smInfo.GetPduSessionId()] {
						response, errRes, _, err1 := sendUpdateSmContextChangeAccessType(
							ctx, ue, smContext, true)
						if err1 != nil {
							ue.GmmLog.Errorf("change access type of PDU Session[%d]: %+v", smInfo.GetPduSessionId(), err1)
						}
						if response == nil {
							// Kept: the session stays on its old access.
							settled = false
							reactivationResult[smInfo.GetPduSessionId()] = true
							errPduSessionId = append(errPduSessionId, uint8(smInfo.GetPduSessionId()))
							cause := nasMessage.Cause5GMMProtocolErrorUnspecified
							if errRes != nil && errRes.HasJsonData() {
								errJSON, _ := errRes.GetJsonDataOk()
								errDetail := errJSON.GetError()
								switch errDetail.GetCause() {
								case OUT_OF_LADN_SERVICE_AREA:
									cause = nasMessage.Cause5GMMLADNNotAvailable
								case PRIORITIZED_SERVICES_ONLY:
									cause = nasMessage.Cause5GMMRestrictedServiceArea
								case DNN_CONGESTION, S_NSSAI_CONGESTION:
									cause = nasMessage.Cause5GMMInsufficientUserPlaneResourcesForThePDUSession
								}
							}
							errCause = append(errCause, cause)
						} else {
							smContext.SetUserLocation(ue.GetLocation())
							smContext.SetAccessType(models.ACCESSTYPE__3_GPP_ACCESS)
							setup, setupErr := takeAccessChangeSetup(ue, n1n2Message, response)
							switch {
							case setupErr != nil:
								settled = false
								ue.GmmLog.Errorf("PDU Session[%d] moved to 3GPP access but not set up: %+v", smInfo.GetPduSessionId(), setupErr)
								reactivationResult[smInfo.GetPduSessionId()] = true
								errPduSessionId = append(errPduSessionId, uint8(smInfo.GetPduSessionId()))
								errCause = append(errCause, nasMessage.Cause5GMMProtocolErrorUnspecified)
							case setup == nil:
							case ranUe.UeContextRequest:
								ngap_message.AppendPDUSessionResourceSetupListCxtReq(&ctxList, smInfo.GetPduSessionId(),
									smContext.Snssai(), nil, setup)
							default:
								ngap_message.AppendPDUSessionResourceSetupListSUReq(&suList, smInfo.GetPduSessionId(),
									smContext.Snssai(), nil, setup)
							}
							if setup != nil {
								pendingSetup = n1n2Message
							}
						}
					} else {
						ue.GmmLog.Warnf("UE was reachable but did not accept to re-activate the PDU Session[%d]",
							smInfo.GetPduSessionId())
						settled = callback.SendN1N2TransferFailureNotification(ue, models.N1N2MESSAGETRANSFERCAUSE_UE_NOT_REACHABLE_FOR_SESSION)
					}
				} else {
					settled = false
				}
			} else if smInfo.N2InfoContent.GetNgapIeType() == models.NGAPIETYPE_PDU_RES_SETUP_REQ {
				var nasPdu []byte
				if n1Msg != nil {
					pduSessionId := uint8(smInfo.GetPduSessionId())
					var err error
					nasPdu, err = gmm_message.BuildDLNASTransport(ue, anType, nasMessage.PayloadContainerTypeN1SMInfo,
						n1Msg, pduSessionId, nil, nil, 0)
					if err != nil {
						return err
					}
				}
				if ranUe.UeContextRequest {
					ngap_message.AppendPDUSessionResourceSetupListCxtReq(&ctxList, smInfo.GetPduSessionId(), *smInfo.SNssai, nasPdu, n2Info)
				} else {
					ngap_message.AppendPDUSessionResourceSetupListSUReq(&suList, smInfo.GetPduSessionId(), *smInfo.SNssai,
						nasPdu, n2Info)
				}
				pendingSetup = n1n2Message
			}
			err := sendServiceAcceptForServiceRequest(ue, anType, serviceType, ctxList, suList, acceptPduSessionPsi,
				reactivationResult, errPduSessionId, errCause)
			if err != nil {
				return err
			}
		}
		// downlink signaling
		if ue.ConfigurationUpdateMessage != nil {
			mobilityRestrictionList := ngap_message.BuildIEMobilityRestrictionList(ue)
			ngap_message.SendDownlinkNasTransport(ue.GetRanUe(models.ACCESSTYPE__3_GPP_ACCESS),
				ue.ConfigurationUpdateMessage, &mobilityRestrictionList)
			ue.ConfigurationUpdateMessage = nil
		}
	case nasMessage.ServiceTypeHighPriorityAccess:
		// High priority access is a valid service type (TS 24.501 9.11.3.50).
		// The AMF implements no MPS/priority semantics, so handle it as data
		// rather than rejecting an otherwise-valid Service Request. Some
		// modems also send service type 5 for ordinary data sessions.
		ue.GmmLog.Infoln("handling Service Request with high priority access as data service")
		fallthrough
	case nasMessage.ServiceTypeData:
		plmnAccept := context.IsTaiEqual(ue.Tai, ranUe.Tai)
		if !plmnAccept {
			gmm_message.SendServiceReject(ranUe, nil, nasMessage.Cause5GMMTrackingAreaNotAllowed)
			return nil
		}
		if anType == models.ACCESSTYPE__3_GPP_ACCESS {
			if ue.AmPolicyAssociation != nil && ue.AmPolicyAssociation.HasServAreaRes() {
				servAreaRes, _ := ue.AmPolicyAssociation.GetServAreaResOk()
				var accept bool
				switch servAreaRes.GetRestrictionType() {
				case models.RESTRICTIONTYPE_ALLOWED_AREAS:
					accept = context.TacInAreas(ue.Tai.GetTac(), servAreaRes.GetAreas())
				case models.RESTRICTIONTYPE_NOT_ALLOWED_AREAS:
					accept = !context.TacInAreas(ue.Tai.GetTac(), servAreaRes.GetAreas())
				}

				if !accept {
					gmm_message.SendServiceReject(ranUe, nil, nasMessage.Cause5GMMRestrictedServiceArea)
					return nil
				}
			}
			err := sendServiceAcceptForServiceRequest(ue, anType, serviceType, ctxList, suList, acceptPduSessionPsi,
				reactivationResult, errPduSessionId, errCause)
			if err != nil {
				return err
			}
		} else {
			err := sendServiceAcceptForServiceRequest(ue, anType, serviceType, ctxList, suList, acceptPduSessionPsi,
				reactivationResult, errPduSessionId, errCause)
			if err != nil {
				return err
			}
		}
	default:
		return fmt.Errorf("service type[%d] is not supported", serviceType)
	}
	if len(errPduSessionId) != 0 {
		ue.GmmLog.Info(errPduSessionId, errCause)
	}
	if pendingSetup != nil {
		setupSent(ue, anType, pendingSetup)
	} else if settled {
		clearDelivered(ue, n1n2Message)
	}
	supersedePendingSetup(ue, anType, n1n2Message, reactivated)
	return nil
}

// errServiceAcceptNotSent keeps HandleServiceRequest from dropping the pending message whose setup
// went with the accept.
var errServiceAcceptNotSent = errors.New("service accept not sent to the RAN")

func sendServiceAccept(ue *context.AmfUe, anType models.AccessType, serviceType uint8,
	ctxList ngapType.PDUSessionResourceSetupListCxtReq,
	suList ngapType.PDUSessionResourceSetupListSUReq, pDUSessionStatus *[16]bool,
	reactivationResult *[16]bool, errPduSessionId, errCause []uint8,
) error {
	ranUe := ue.GetRanUe(anType)
	if ranUe == nil {
		return fmt.Errorf("RanUe[%v] is nil", anType)
	}
	if ranUe.UeContextRequest {
		// update Kgnb/Kn3iwf
		ue.UpdateSecurityContext(anType)

		nasPdu, err := gmm_message.BuildServiceAccept(ue, anType, pDUSessionStatus, reactivationResult,
			errPduSessionId, errCause)
		if err != nil {
			return err
		}
		var setupList *ngapType.PDUSessionResourceSetupListCxtReq
		if len(ctxList.List) != 0 {
			setupList = &ctxList
		}
		sent := ngap_message.SendInitialContextSetupRequest(ue, anType, nasPdu, setupList, nil, nil, nil)
		reportServiceAccept(ue, serviceType)
		if !sent {
			return errServiceAcceptNotSent
		}
	} else if len(suList.List) != 0 {
		nasPdu, err := gmm_message.BuildServiceAccept(ue, anType, pDUSessionStatus, reactivationResult,
			errPduSessionId, errCause)
		if err != nil {
			return err
		}
		sent := ngap_message.SendPDUSessionResourceSetupRequest(ranUe, nasPdu, suList)
		reportServiceAccept(ue, serviceType)
		if !sent {
			return errServiceAcceptNotSent
		}
	} else {
		// The third branch reports from inside gmm_message.SendServiceAccept, which
		// is where a build failure is visible — see the note there.
		gmm_message.SendServiceAccept(ranUe, anType, serviceType, pDUSessionStatus, reactivationResult,
			errPduSessionId, errCause)
	}
	return nil
}

// TS 24.501 5.4.1
func HandleAuthenticationResponse(ctx ctxt.Context, ue *context.AmfUe, accessType models.AccessType,
	authenticationResponse *nasMessage.AuthenticationResponse,
) error {
	ue.GmmLog.Info("Handle Authentication Response")

	ranUe := ue.GetRanUe(accessType)

	if ue.T3560 != nil {
		ue.T3560.Stop()
		ue.T3560 = nil // clear the timer
	}

	if ue.AuthenticationCtx == nil {
		return fmt.Errorf("ue authentication context is nil")
	}

	switch ue.AuthenticationCtx.GetAuthType() {
	case models.AUTHTYPE__5_G_AKA:
		av5gAka, err := gmm_message.ExtractAv5gAka(ue.AuthenticationCtx)
		if err != nil {
			return err
		}
		if authenticationResponse.AuthenticationResponseParameter == nil {
			ue.GmmLog.Errorln("Authentication Response without Authentication Response Parameter IE")
			gmm_message.SendAuthenticationReject(ranUe, "")
			return GmmFSM.SendEvent(ctx, ue.State[accessType], AuthFailEvent, fsm.ArgsType{
				ArgAmfUe:      ue,
				ArgAccessType: accessType,
			})
		}
		resStar := authenticationResponse.GetRES()

		// Calculate HRES* (TS 33.501 Annex A.5)
		p0, err := hex.DecodeString(av5gAka.GetRand())
		if err != nil {
			return err
		}
		p1 := resStar[:]
		concat := append(p0, p1...)
		hResStarBytes := sha256.Sum256(concat)
		hResStar := hex.EncodeToString(hResStarBytes[16:])

		if hResStar != av5gAka.GetHxresStar() {
			ue.GmmLog.Errorf("HRES* Validation Failure (received: %s, expected: %s)", hResStar, av5gAka.GetHxresStar())

			if ue.IdentityTypeUsedForRegistration == nasMessage.MobileIdentity5GSType5gGuti {
				gmm_message.SendIdentityRequest(ranUe, nasMessage.MobileIdentity5GSTypeSuci)
				return nil
			} else {
				gmm_message.SendAuthenticationReject(ranUe, "")
				return GmmFSM.SendEvent(ctx, ue.State[accessType], AuthFailEvent, fsm.ArgsType{
					ArgAmfUe:      ue,
					ArgAccessType: accessType,
				},
				)
			}
		}

		response, problemDetails, err := consumer.SendAuth5gAkaConfirmRequest(ctx, ue, hex.EncodeToString(resStar[:]))
		if errors.Is(err, consumer.ErrNoConfirmationLink) {
			ue.GmmLog.Errorf("Auth5gAkaConfirm: %v", err)
			gmm_message.SendAuthenticationReject(ranUe, "")
			return GmmFSM.SendEvent(ctx, ue.State[accessType], AuthFailEvent, fsm.ArgsType{
				ArgAmfUe:      ue,
				ArgAccessType: accessType,
			})
		}
		if err != nil {
			return err
		} else if problemDetails != nil {
			ue.GmmLog.Debugf("Auth5gAkaConfirm Error[Problem Detail: %+v]", problemDetails)
			return nil
		}
		switch response.GetAuthResult() {
		case models.AUTHRESULT_AUTHENTICATION_SUCCESS:
			supiWasEmpty := ue.GetSupi() == ""
			ue.UnauthenticatedSupi = false
			ue.Kseaf = response.GetKseaf()
			ue.SetSupi(response.GetSupi())
			ue.DerivateKamf()
			ue.GmmLog.Debugln("ue.DerivateKamf()", ue.Kamf)
			// Publish the Add here, while state is still Authentication, so Kafka never sees a Mod
			// before the Add for this subscriber; only the first resolution publishes here --
			// Authentication's entry callback already published the Add for a re-authentication that
			// started with a known SUPI.
			if supiWasEmpty {
				ue.PublishUeCtxtInfo(accessType)
			}
			return GmmFSM.SendEvent(ctx, ue.State[accessType], AuthSuccessEvent, fsm.ArgsType{
				ArgAmfUe:      ue,
				ArgAccessType: accessType,
				ArgEAPSuccess: false,
				ArgEAPMessage: "",
			})
		case models.AUTHRESULT_AUTHENTICATION_FAILURE:
			if ue.IdentityTypeUsedForRegistration == nasMessage.MobileIdentity5GSType5gGuti {
				gmm_message.SendIdentityRequest(ranUe, nasMessage.MobileIdentity5GSTypeSuci)
				return nil
			} else {
				gmm_message.SendAuthenticationReject(ranUe, "")
				return GmmFSM.SendEvent(ctx, ue.State[accessType], AuthFailEvent, fsm.ArgsType{
					ArgAmfUe:      ue,
					ArgAccessType: accessType,
				})
			}
		}
	case models.AUTHTYPE_EAP_AKA_PRIME:
		if authenticationResponse.EAPMessage == nil {
			ue.GmmLog.Errorln("Authentication Response without EAP message IE")
			gmm_message.SendAuthenticationReject(ranUe, "")
			return GmmFSM.SendEvent(ctx, ue.State[accessType], AuthFailEvent, fsm.ArgsType{
				ArgAmfUe:      ue,
				ArgAccessType: accessType,
			})
		}
		response, problemDetails, err := consumer.SendEapAuthConfirmRequest(ctx, ue, *authenticationResponse.EAPMessage)
		if errors.Is(err, consumer.ErrNoConfirmationLink) {
			ue.GmmLog.Errorf("EapAuthConfirm: %v", err)
			gmm_message.SendAuthenticationReject(ranUe, "")
			return GmmFSM.SendEvent(ctx, ue.State[accessType], AuthFailEvent, fsm.ArgsType{
				ArgAmfUe:      ue,
				ArgAccessType: accessType,
			})
		}
		if err != nil {
			return err
		} else if problemDetails != nil {
			ue.GmmLog.Debugf("EapAuthConfirm Error[Problem Detail: %+v]", problemDetails)
			return nil
		}

		switch response.GetAuthResult() {
		case models.AUTHRESULT_AUTHENTICATION_SUCCESS:
			supiWasEmpty := ue.GetSupi() == ""
			ue.UnauthenticatedSupi = false
			ue.Kseaf = response.GetKSeaf()
			ue.SetSupi(response.GetSupi())
			ue.DerivateKamf()
			// Publish the Add here, while state is still Authentication, so Kafka never sees a Mod
			// before the Add for this subscriber; only the first resolution publishes here --
			// Authentication's entry callback already published the Add for a re-authentication that
			// started with a known SUPI.
			if supiWasEmpty {
				ue.PublishUeCtxtInfo(accessType)
			}
			// TODO: select enc/int algorithm based on ue security capability & amf's policy,
			// then generate KnasEnc, KnasInt
			// AuthSuccessEvent (not SecurityModeSuccessEvent, only valid from SecurityMode) drives
			// Authentication->SecurityMode; SecurityMode's entry uses ArgEAPSuccess/ArgEAPMessage to
			// embed the EAP result in the Security Mode Command.
			return GmmFSM.SendEvent(ctx, ue.State[accessType], AuthSuccessEvent, fsm.ArgsType{
				ArgAmfUe:      ue,
				ArgAccessType: accessType,
				ArgEAPSuccess: true,
				ArgEAPMessage: response.EapPayload,
			})
		case models.AUTHRESULT_AUTHENTICATION_FAILURE:
			if ue.IdentityTypeUsedForRegistration == nasMessage.MobileIdentity5GSType5gGuti {
				gmm_message.SendAuthenticationResult(ranUe, false, response.GetEapPayload())
				gmm_message.SendIdentityRequest(ranUe, nasMessage.MobileIdentity5GSTypeSuci)
				return nil
			} else {
				gmm_message.SendAuthenticationReject(ranUe, response.GetEapPayload())
				return GmmFSM.SendEvent(ctx, ue.State[accessType], AuthFailEvent, fsm.ArgsType{
					ArgAmfUe:      ue,
					ArgAccessType: accessType,
				})
			}
		case models.AUTHRESULT_AUTHENTICATION_ONGOING:
			eapPayload := response.GetEapPayload()
			ue.AuthenticationCtx.SetVar5gAuthData(models.StringAsUEAuthenticationCtx5gAuthData(&eapPayload))
			// the AUSF names the member "eap-session" (TS 29.509)
			if consumer.HasConfirmationHref(response.GetLinks(), consumer.LinkKeyEapSession) {
				ue.AuthenticationCtx.SetLinks(response.GetLinks())
			}
			gmm_message.SendAuthenticationRequest(ranUe)
		}
	}

	return nil
}

func HandleAuthenticationFailure(ctx ctxt.Context, ue *context.AmfUe, anType models.AccessType,
	authenticationFailure *nasMessage.AuthenticationFailure,
) error {
	ue.GmmLog.Info("Handle Authentication Failure")

	ranUe := ue.GetRanUe(anType)

	if ue.T3560 != nil {
		ue.T3560.Stop()
		ue.T3560 = nil // clear the timer
	}

	cause5GMM := authenticationFailure.GetCauseValue()

	if ue.AuthenticationCtx == nil {
		return fmt.Errorf("ue authentication context is nil")
	}

	switch ue.AuthenticationCtx.GetAuthType() {
	case models.AUTHTYPE__5_G_AKA:
		switch cause5GMM {
		case nasMessage.Cause5GMMMACFailure:
			ue.GmmLog.Warnln("Authentication Failure Cause: Mac Failure")
			gmm_message.SendAuthenticationReject(ranUe, "")
			return GmmFSM.SendEvent(ctx, ue.State[anType], AuthFailEvent, fsm.ArgsType{ArgAmfUe: ue, ArgAccessType: anType})
		case nasMessage.Cause5GMMNon5GAuthenticationUnacceptable:
			ue.GmmLog.Warnln("Authentication Failure Cause: Non-5G Authentication Unacceptable")
			gmm_message.SendAuthenticationReject(ranUe, "")
			return GmmFSM.SendEvent(ctx, ue.State[anType], AuthFailEvent, fsm.ArgsType{ArgAmfUe: ue, ArgAccessType: anType})
		case nasMessage.Cause5GMMngKSIAlreadyInUse:
			ue.GmmLog.Warnln("Authentication Failure Cause: NgKSI Already In Use")
			ue.AuthFailureCauseSynchFailureTimes = 0
			ue.GmmLog.Warnln("Select new NgKsi")
			// select new ngksi
			if ue.NgKsi.GetKsi() < 6 { // ksi is range from 0 to 6
				ue.NgKsi.SetKsi(ue.NgKsi.GetKsi() + 1)
			} else {
				ue.NgKsi.SetKsi(0)
			}
			gmm_message.SendAuthenticationRequest(ranUe)
		case nasMessage.Cause5GMMSynchFailure: // TS 24.501 5.4.1.3.7 case f
			ue.GmmLog.Warn("Authentication Failure 5GMM Cause: Synch Failure")

			ue.AuthFailureCauseSynchFailureTimes++
			if ue.AuthFailureCauseSynchFailureTimes >= 2 {
				ue.GmmLog.Warnf("2 consecutive Synch Failure, terminate authentication procedure")
				gmm_message.SendAuthenticationReject(ranUe, "")
				return GmmFSM.SendEvent(ctx, ue.State[anType], AuthFailEvent, fsm.ArgsType{ArgAmfUe: ue, ArgAccessType: anType})
			}

			if authenticationFailure.AuthenticationFailureParameter == nil {
				ue.GmmLog.Errorln("Synch Failure without Authentication Failure Parameter (AUTS)")
				gmm_message.SendAuthenticationReject(ranUe, "")
				return GmmFSM.SendEvent(ctx, ue.State[anType], AuthFailEvent, fsm.ArgsType{ArgAmfUe: ue, ArgAccessType: anType})
			}
			auts := authenticationFailure.GetAuthenticationFailureParameter()
			resynchronizationInfo := models.NewResynchronizationInfoWithDefaults()
			resynchronizationInfo.SetAuts(hex.EncodeToString(auts[:]))

			response, problemDetails, err := consumer.SendUEAuthenticationAuthenticateRequest(ctx, ue, resynchronizationInfo)
			if err != nil {
				return err
			} else if problemDetails != nil {
				ue.GmmLog.Errorf("Nausf_UEAU Authenticate Request Error[Problem Detail: %+v]", problemDetails)
				return nil
			}
			ue.AuthenticationCtx = response
			ue.ABBA = []uint8{0x00, 0x00}

			gmm_message.SendAuthenticationRequest(ranUe)
		}
	case models.AUTHTYPE_EAP_AKA_PRIME:
		switch cause5GMM {
		case nasMessage.Cause5GMMngKSIAlreadyInUse:
			ue.GmmLog.Warn("Authentication Failure 5GMM Cause: NgKSI Already In Use")
			if ue.NgKsi.GetKsi() < 6 { // ksi is range from 0 to 6
				ue.NgKsi.SetKsi(ue.NgKsi.GetKsi() + 1)
			} else {
				ue.NgKsi.SetKsi(0)
			}
			gmm_message.SendAuthenticationRequest(ranUe)
		}
	}

	return nil
}

func HandleRegistrationComplete(ctx ctxt.Context, ue *context.AmfUe, accessType models.AccessType,
	registrationComplete *nasMessage.RegistrationComplete,
) error {
	ue.GmmLog.Info("Handle Registration Complete")

	// T3550 is one per UE: a COMPLETE on one access leaves the T3550 of a registration on the
	// other access, which still waits for its own.
	if ue.T3550 != nil && ue.T3550AccessType == accessType {
		ue.T3550.Stop()
		ue.T3550 = nil // clear the timer
	}

	// Lawful Interception IRI-POI: emit an AMFRegistration xIRI if this UE is a
	// tasked target, for every registration type. REGISTRATION COMPLETE is where the
	// access becomes 5GMM-REGISTERED after the accept was sent, which is the trigger
	// of TS 33.128 clause 6.2.2.2.2; T3550 running out reports in its place, and this
	// access's T3550 is stopped above so the two cannot both report. No-op (and
	// silent) unless LI is configured.
	reportRegistration(ue, accessType)

	// if registrationComplete.SORTransparentContainer != nil {
	// 	TODO: if at regsitration procedure 14b, udm provide amf Steering of Roaming info & request an ack,
	// 	AMF provides the UE's ack with Nudm_SDM_Info (SOR not supportted in this stage)
	// }

	// No Nudm_UECM_Update of the "Homogeneous Support of IMS Voice over PS
	// Sessions" indication is needed here (TS 23.502 clause 4.2.2.2.2, step 24).
	// The AMF evaluates IMS voice over PS support (TS 23.501 clause 5.16.3.2) from
	// a single AMF-wide configuration value that cannot change at runtime, and
	// already sends the resulting homogeneous indication in Nudm_UECM_Registration
	// (TS 23.501 clause 5.16.3.3; see consumer.UeCmRegistration), so the UDM never
	// holds a different value.
	// TODO: if IMS voice over PS support becomes per TA or per UE (e.g. using UE
	// capabilities or the NG-RAN Voice Support Match Indicator, TS 23.501 clause
	// 5.16.3.2), track the value sent to the UDM and invoke Nudm_UECM_Update when
	// it changes. The same applies if the configured value changes across an AMF
	// restart while UE contexts restored from the database keep their UDM
	// registration.

	// Before the UE may be released below.
	deliverPendingN1OnComplete(ue, accessType)

	if ue.RegistrationRequest.UplinkDataStatus == nil &&
		ue.RegistrationRequest.GetFOR() == nasMessage.FollowOnRequestNoPending {
		ngap_message.SendUEContextReleaseCommand(ue.GetRanUe(accessType), context.UeContextN2NormalRelease,
			ngapType.CausePresentNas, ngapType.CauseNasPresentNormalRelease)
	}

	return GmmFSM.SendEvent(ctx, ue.State[accessType], ContextSetupSuccessEvent, fsm.ArgsType{
		ArgAmfUe:      ue,
		ArgAccessType: accessType,
	})
}

// TS 33.501 6.7.2
func HandleSecurityModeComplete(ctx ctxt.Context, ue *context.AmfUe, anType models.AccessType, procedureCode int64,
	securityModeComplete *nasMessage.SecurityModeComplete,
) error {
	ue.GmmLog.Info("Handle Security Mode Complete")

	if ue.MacFailed {
		return fmt.Errorf("NAS message integrity check failed")
	}

	if ue.T3560 != nil {
		ue.T3560.Stop()
		ue.T3560 = nil // clear the timer
	}

	if ue.SecurityContextIsValid() {
		// update Kgnb/Kn3iwf
		ue.UpdateSecurityContext(anType)
	}

	if securityModeComplete.IMEISV != nil {
		ue.GmmLog.Debugln("receieve IMEISV")
		ue.SetPei(nasConvert.PeiToString(securityModeComplete.IMEISV.Octet[:]))
	}

	// TODO: AMF shall set the NAS COUNTs to zero if horizontal derivation of KAMF is performed
	if securityModeComplete.NASMessageContainer != nil {
		contents := securityModeComplete.GetNASMessageContainerContents()
		m := nas.NewMessage()
		if err := m.GmmMessageDecode(&contents); err != nil {
			return err
		}

		messageType := m.GmmHeader.GetMessageType()
		if messageType != nas.MsgTypeRegistrationRequest && messageType != nas.MsgTypeServiceRequest {
			ue.GmmLog.Errorln("nas message container Iei type error")
			return errors.New("nas message container Iei type error")
		} else {
			return GmmFSM.SendEvent(ctx, ue.State[anType], SecurityModeSuccessEvent, fsm.ArgsType{
				ArgAmfUe:         ue,
				ArgAccessType:    anType,
				ArgProcedureCode: procedureCode,
				ArgNASMessage:    m.RegistrationRequest,
			})
		}
	}
	return GmmFSM.SendEvent(ctx, ue.State[anType], SecurityModeSuccessEvent, fsm.ArgsType{
		ArgAmfUe:         ue,
		ArgAccessType:    anType,
		ArgProcedureCode: procedureCode,
		ArgNASMessage:    ue.RegistrationRequest,
	})
}

func HandleSecurityModeReject(ue *context.AmfUe, anType models.AccessType,
	securityModeReject *nasMessage.SecurityModeReject,
) error {
	ue.GmmLog.Info("Handle Security Mode Reject")

	if ue.T3560 != nil {
		ue.T3560.Stop()
		ue.T3560 = nil // clear the timer
	}

	cause := securityModeReject.GetCauseValue()
	ue.GmmLog.Warnf("Reject Cause: %s", nasMessage.Cause5GMMToString(cause))
	ue.GmmLog.Error("UE reject the security mode command, abort the ongoing procedure")

	ue.SecurityContextAvailable = false

	ngap_message.SendUEContextReleaseCommand(ue.GetRanUe(anType), context.UeContextReleaseUeContext,
		ngapType.CausePresentNas, ngapType.CauseNasPresentNormalRelease)

	return nil
}

// TS 23.502 4.2.2.3
func HandleDeregistrationRequest(ctx ctxt.Context, ue *context.AmfUe, anType models.AccessType,
	deregistrationRequest *nasMessage.DeregistrationRequestUEOriginatingDeregistration,
) error {
	ue.GmmLog.Info("Handle Deregistration Request(UE Originating)")

	targetDeregistrationAccessType := deregistrationRequest.GetAccessType()

	// Lawful Interception IRI-POI: emit an AMFDeregistration xIRI (UE-initiated) for a
	// tasked target, before the UE context is torn down. Silent no-op unless LI is
	// configured.
	//
	// **The record names the access the element acts on, not the one the message
	// arrived over.** They differ: the requested type below may be AccessTypeBoth, and
	// this function then releases the SM contexts of *both* accesses. Reporting anType
	// there would give the mediation function a record contradicting what the same
	// function goes on to do — a populated field asserting something false, which nothing
	// downstream can distinguish from a true one. TS 33.128 table 6.2.2.2.3-1 makes
	// accessType mandatory with cardinality 1 and its type carries
	// threeGPPandNonThreeGPPAccess(3), so "both" is a value of the one field rather
	// than a reason to emit two records.
	//
	// Reported only when the request deregisters an access the UE is registered on (TS 33.128
	// clause 6.2.2.2.3): an access type this element does not recognise, or one naming only an
	// access the UE is not registered on, changes no 5GMM state, so it draws no record.
	identity := deregistrationRequest.GetMobileIdentity5GSContents()
	if deregistered := ueDeregistrationTargets(ue, targetDeregistrationAccessType, anType); len(deregistered) > 0 {
		reportDeregistration(ue, false, lawfulintercept.DeregistrationScope(targetDeregistrationAccessType), identity)

		// The identifier binding is released only when the UE is leaving altogether. A
		// dual-registered UE deregistering one access keeps its SUPI↔5G-GUTI binding for
		// the other, and announcing the release while the element goes on producing records
		// under that same association tells the mediation function something it will then
		// contradict.
		if ueLeftRegisteredNowhere(ue, deregistered, anType) {
			reportIdentifierDeassociation(ue, identity)
		}
	}
	ue.SmContextList.Range(func(key, value any) bool {
		smContext := value.(*context.SmContext)

		if smContext.AccessType() == anType ||
			targetDeregistrationAccessType == nasMessage.AccessTypeBoth {
			problemDetail, err := consumer.SendReleaseSmContextRequest(ue, smContext, nil, "", nil)
			if problemDetail != nil {
				ue.GmmLog.Errorf("Release SmContext Failed Problem[%+v]", problemDetail)
			} else if err != nil {
				ue.GmmLog.Errorf("Release SmContext Error[%v]", err.Error())
			}
		}
		return true
	})

	if ue.AmPolicyAssociation != nil {
		terminateAmPolicyAssocaition := true
		switch anType {
		case models.ACCESSTYPE__3_GPP_ACCESS:
			terminateAmPolicyAssocaition = ue.State[models.ACCESSTYPE_NON_3_GPP_ACCESS].Is(context.Deregistered)
		case models.ACCESSTYPE_NON_3_GPP_ACCESS:
			terminateAmPolicyAssocaition = ue.State[models.ACCESSTYPE__3_GPP_ACCESS].Is(context.Deregistered)
		}

		if terminateAmPolicyAssocaition {
			problemDetails, err := consumer.AMPolicyControlDelete(ctx, ue)
			if problemDetails != nil {
				ue.GmmLog.Errorf("AM Policy Control Delete Failed Problem[%+v]", problemDetails)
			} else if err != nil {
				ue.GmmLog.Errorf("AM Policy Control Delete Error[%v]", err.Error())
			}
		}
	}

	// if Deregistration type is not switch-off, send Deregistration Accept
	if deregistrationRequest.GetSwitchOff() == 0 {
		if ranUe := ue.GetRanUe(anType); ranUe != nil {
			gmm_message.SendDeregistrationAccept(ranUe)
		}
	}

	// TS 23.502 4.2.6, 4.12.3
	switch targetDeregistrationAccessType {
	case nasMessage.AccessType3GPP:
		if ranUe := ue.GetRanUe(models.ACCESSTYPE__3_GPP_ACCESS); ranUe != nil {
			ngap_message.SendUEContextReleaseCommand(ranUe,
				context.UeContextReleaseDueToUeInitiatedDeregistration,
				ngapType.CausePresentNas, ngapType.CauseNasPresentDeregister)
		}
		return GmmFSM.SendEvent(ctx, ue.State[models.ACCESSTYPE__3_GPP_ACCESS], DeregistrationAcceptEvent, fsm.ArgsType{
			ArgAmfUe:      ue,
			ArgAccessType: anType,
		})
	case nasMessage.AccessTypeNon3GPP:
		if ranUe := ue.GetRanUe(models.ACCESSTYPE_NON_3_GPP_ACCESS); ranUe != nil {
			ngap_message.SendUEContextReleaseCommand(ranUe,
				context.UeContextReleaseDueToUeInitiatedDeregistration,
				ngapType.CausePresentNas, ngapType.CauseNasPresentDeregister)
		}
		return GmmFSM.SendEvent(ctx, ue.State[models.ACCESSTYPE_NON_3_GPP_ACCESS], DeregistrationAcceptEvent, fsm.ArgsType{
			ArgAmfUe:      ue,
			ArgAccessType: anType,
		})
	case nasMessage.AccessTypeBoth:
		if ranUe := ue.GetRanUe(models.ACCESSTYPE__3_GPP_ACCESS); ranUe != nil {
			ngap_message.SendUEContextReleaseCommand(ranUe,
				context.UeContextReleaseDueToUeInitiatedDeregistration,
				ngapType.CausePresentNas, ngapType.CauseNasPresentDeregister)
		}
		if ranUe := ue.GetRanUe(models.ACCESSTYPE_NON_3_GPP_ACCESS); ranUe != nil {
			ngap_message.SendUEContextReleaseCommand(ranUe,
				context.UeContextReleaseDueToUeInitiatedDeregistration,
				ngapType.CausePresentNas, ngapType.CauseNasPresentDeregister)
		}

		err := GmmFSM.SendEvent(ctx, ue.State[models.ACCESSTYPE__3_GPP_ACCESS], DeregistrationAcceptEvent, fsm.ArgsType{
			ArgAmfUe:      ue,
			ArgAccessType: anType,
		})
		if err != nil {
			ue.GmmLog.Errorln(err)
		}
		return GmmFSM.SendEvent(ctx, ue.State[models.ACCESSTYPE_NON_3_GPP_ACCESS], DeregistrationAcceptEvent, fsm.ArgsType{
			ArgAmfUe:      ue,
			ArgAccessType: anType,
		})
	}

	return nil
}

// TS 23.502 4.2.2.3
func HandleDeregistrationAccept(ctx ctxt.Context, ue *context.AmfUe, anType models.AccessType,
	deregistrationAccept *nasMessage.DeregistrationAcceptUETerminatedDeregistration,
) error {
	ue.GmmLog.Info("Handle Deregistration Accept(UE Terminated)")

	if ue.T3522 != nil {
		ue.T3522.Stop()
		ue.T3522 = nil // clear the timer
	}

	switch ue.DeregistrationTargetAccessType {
	case nasMessage.AccessType3GPP:
		if ranUe := ue.GetRanUe(models.ACCESSTYPE__3_GPP_ACCESS); ranUe != nil {
			ngap_message.SendUEContextReleaseCommand(ranUe,
				context.UeContextReleaseDueToNwInitiatedDeregistraion, ngapType.CausePresentNas, ngapType.CauseNasPresentDeregister)
		}
	case nasMessage.AccessTypeNon3GPP:
		if ranUe := ue.GetRanUe(models.ACCESSTYPE_NON_3_GPP_ACCESS); ranUe != nil {
			ngap_message.SendUEContextReleaseCommand(ranUe,
				context.UeContextReleaseDueToNwInitiatedDeregistraion, ngapType.CausePresentNas, ngapType.CauseNasPresentDeregister)
		}
	case nasMessage.AccessTypeBoth:
		if ranUe := ue.GetRanUe(models.ACCESSTYPE__3_GPP_ACCESS); ranUe != nil {
			ngap_message.SendUEContextReleaseCommand(ranUe,
				context.UeContextReleaseDueToNwInitiatedDeregistraion, ngapType.CausePresentNas, ngapType.CauseNasPresentDeregister)
		}
		if ranUe := ue.GetRanUe(models.ACCESSTYPE_NON_3_GPP_ACCESS); ranUe != nil {
			ngap_message.SendUEContextReleaseCommand(ranUe,
				context.UeContextReleaseDueToNwInitiatedDeregistraion, ngapType.CausePresentNas, ngapType.CauseNasPresentDeregister)
		}
	}

	// Lawful Interception IRI-POI: a network-initiated deregistration completes here when the
	// UE accepts. The event below sets the state to Deregistered, and
	// NetworkInitiatedDeregistrationProcedure has already released every SM context. Its other
	// two endings report where they happen: T3522 running out (SendDeregistrationRequest's
	// abort) and another message from the UE in its place (DeregisteredInitiated in sm.go).
	//
	// Reported before the event, so deregisteringEveryAccess reads the state the record
	// describes rather than the state the event is about to write — the same ordering the
	// initiating function's other branch uses.
	//
	// **Not in the DeregistrationAcceptEvent handler**, which would look like the single seam
	// and is not: the UE-originated path fires that same event, and reports its own record
	// already, so a record raised there would be emitted twice for every deregistration a
	// subject asks for.
	// The access this element acted on, which SendDeregistrationRequest recorded when it sent
	// the request. A value this element does not recognise falls back to the access the accept
	// arrived over, rather than inventing a scope — as the UE-originated path does.
	//
	// Only a deregistration this element initiated is reported here, which is what a set target
	// access type marks: only SendDeregistrationRequest sets it. A UE whose own DEREGISTRATION
	// REQUEST named an access type HandleDeregistrationRequest does not act on is left in this
	// state too, and that handler reports nothing for it, since it deregisters no access; a
	// DEREGISTRATION ACCEPT from that UE would otherwise be reported as a network-initiated
	// deregistration the network never started. The state-mismatch branch
	// in DeregisteredInitiated applies the same guard.
	releasesBinding := false
	if ue.DeregistrationTargetAccessType != 0 {
		deregScope := lawfulintercept.DeregistrationScope(ue.DeregistrationTargetAccessType)
		if deregScope == 0 {
			deregScope = lawfulintercept.AccessScope(anType)
		}

		reportDeregistration(ue, true, deregScope, nil)

		releasesBinding = deregisteringEveryAccess(ue,
			ue.DeregistrationTargetAccessType == nasMessage.AccessTypeBoth, anType)
	}

	ue.DeregistrationTargetAccessType = 0

	err := GmmFSM.SendEvent(ctx, ue.State[models.ACCESSTYPE__3_GPP_ACCESS], DeregistrationAcceptEvent, fsm.ArgsType{
		ArgAmfUe:      ue,
		ArgAccessType: anType,
	})

	// The binding goes only once the UE is left registered nowhere, and after the state says
	// so: announcing the release while this element is still producing records under the
	// association tells the mediation function something it will then contradict.
	if releasesBinding {
		reportIdentifierDeassociation(ue, nil)
	}

	return err
}

func HandleStatus5GMM(ue *context.AmfUe, anType models.AccessType, status5GMM *nasMessage.Status5GMM) error {
	ue.GmmLog.Info("Handle Staus 5GMM")
	if ue.MacFailed {
		return fmt.Errorf("NAS message integrity check failed")
	}

	cause := status5GMM.GetCauseValue()
	ue.GmmLog.Errorf("Error condition [Cause Value: %s]", nasMessage.Cause5GMMToString(cause))
	return nil
}

func HandleAuthenticationError(ue *context.AmfUe, anType models.AccessType) error {
	ue.GmmLog.Error("Handle Authentication Error")
	if ue.RegistrationRequest != nil {
		gmm_message.SendRegistrationReject(ue.GetRanUe(anType), nasMessage.Cause5GMMUEIdentityCannotBeDerivedByTheNetwork, "")
	}
	return nil
}

// ueDeregistrationTargets returns the accesses a UE-originating DEREGISTRATION REQUEST deregisters:
// those requested names on which the UE is registered. The request is taken only while arrivedOn
// is Registered, and the state machine has moved that access to DeregistrationInitiated by the
// time the handler runs, so arrivedOn counts as registered. An access type this element does not
// recognise names no access.
func ueDeregistrationTargets(ue *context.AmfUe, requested uint8, arrivedOn models.AccessType) []models.AccessType {
	var named []models.AccessType
	switch requested {
	case nasMessage.AccessType3GPP:
		named = []models.AccessType{models.ACCESSTYPE__3_GPP_ACCESS}
	case nasMessage.AccessTypeNon3GPP:
		named = []models.AccessType{models.ACCESSTYPE_NON_3_GPP_ACCESS}
	case nasMessage.AccessTypeBoth:
		named = []models.AccessType{models.ACCESSTYPE__3_GPP_ACCESS, models.ACCESSTYPE_NON_3_GPP_ACCESS}
	}

	var deregistered []models.AccessType
	for _, access := range named {
		if access == arrivedOn || lawfulintercept.RegisteredOn(ue, access) {
			deregistered = append(deregistered, access)
		}
	}

	return deregistered
}

// ueLeftRegisteredNowhere reports whether a UE-originating deregistration of the accesses in
// deregistered leaves the UE registered on no access, which is when its identifier binding is
// released. arrivedOn counts as registered unless it is deregistered, as in
// ueDeregistrationTargets: a request that names only the other access leaves it registered.
func ueLeftRegisteredNowhere(ue *context.AmfUe, deregistered []models.AccessType, arrivedOn models.AccessType) bool {
	for access := range ue.State {
		if slices.Contains(deregistered, access) {
			continue
		}
		if access == arrivedOn || lawfulintercept.RegisteredOn(ue, access) {
			return false
		}
	}

	return true
}

// deregisteringEveryAccess reports whether this deregistration leaves the UE registered
// on no access at all, which is when its identifier binding is genuinely released.
//
// It exists for the Lawful Interception deassociation record. That record says the
// SUPI↔5G-GUTI binding is gone, and the AMF holds one binding across every access a UE
// is registered on — so a dual-registered UE deregistering one access keeps it. Emitted
// per deregistration, the record would tell the mediation function the binding was
// released while the element goes on producing records under it.
//
// bothAccesses says the deregistration covers every access outright; otherwise it covers
// arrivedOn and the binding survives if the UE is registered anywhere else.
//
// It is a bool rather than a NAS access type on purpose. util.AnTypeToNas answers
// AccessTypeBoth for any value it does not recognise, which is a sound default for
// addressing a NAS message and the wrong one here: an unknown access would silently
// claim the identifier binding had been released.
func deregisteringEveryAccess(ue *context.AmfUe, bothAccesses bool, arrivedOn models.AccessType) bool {
	if ue == nil {
		return true
	}
	if bothAccesses {
		return true
	}

	// Otherwise this deregistration covers the access it arrived on, and the binding
	// survives if the UE is still registered anywhere else, a registration update under way
	// there included.
	for access := range ue.State {
		if access != arrivedOn && lawfulintercept.RegisteredOn(ue, access) {
			return false
		}
	}

	return true
}
