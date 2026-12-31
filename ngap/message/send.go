// Copyright (C) 2026 Intel Corporation
// Copyright 2019 free5GC.org
//
// SPDX-License-Identifier: Apache-2.0
//

package message

import (
	"os"
	"time"

	"github.com/omec-project/amf/context"
	"github.com/omec-project/amf/logger"
	"github.com/omec-project/amf/producer/callback"
	"github.com/omec-project/amf/protos/sdcoreAmfServer"
	"github.com/omec-project/ngap/v2/aper"
	"github.com/omec-project/ngap/v2/ngapType"
	"github.com/omec-project/openapi/v2/models"
)

// SendToRan sends packet to ran, and reports whether it did: whether it wrote it to the RAN's
// SCTP association or, behind the SCTP load balancer, queued it for the load balancer. Callers that
// need not know ignore the result. Behind the load balancer it waits for room in the load
// balancer's queue for as long as that takes.
func SendToRan(ran *context.AmfRan, packet []byte) bool {
	return SendToRanWithin(ran, packet, 0)
}

// SendToRanWithin is SendToRan, except that behind the SCTP load balancer it waits at most
// queueTimeout, if positive, for room in the load balancer's queue, and reports false if none
// came: the message is then not queued, so it is never sent later. A caller that holds a lock
// while it sends uses it, so that a load balancer stream that has stopped draining its queue
// cannot keep the lock held.
//
// A write to an SCTP association the AMF terminates itself is bounded by the association's send
// timeout instead (SO_SNDTIMEO, set when it is accepted): a write that finds no room in the send
// buffer within it fails, with nothing of the message queued, so it too is never sent later.
//
// The result is named so that a send that panics, recovered below, reports false.
func SendToRanWithin(ran *context.AmfRan, packet []byte, queueTimeout time.Duration) (sent bool) {
	defer func() {
		if err := recover(); err != nil {
			// Do not attribute this to the gNB. A lost association is reported by the
			// guards below; reaching here means the AMF itself was in a state it did
			// not expect -- a RanUe restored from the database with no transport, for
			// one -- and the message was not sent.
			logger.NgapLog.Errorf("internal fault while sending to gNB, message not sent: %+v", err)
		}
	}()

	if ran == nil {
		logger.NgapLog.Errorln("Ran is nil")
		return false
	}

	// A restored AmfRan has no logger: its own guards must not be what panics.
	ranLog := ran.Log
	if ranLog == nil {
		ranLog = logger.NgapLog
	}

	if len(packet) == 0 {
		ranLog.Errorln("packet len is 0")
		return false
	}

	if context.AMF_Self().EnableSctpLb {
		// A send on a nil channel blocks for ever. A restored AmfRan has no channel --
		// it does not survive storage -- so without this the caller does not fail, it
		// stops, holding whatever it holds. The guard mirrors the nil-Conn one below.
		if ran.Amf2RanMsgChan == nil {
			ranLog.Errorln("Ran msg chan is nil")
			return false
		}

		msg := &sdcoreAmfServer.AmfMessage{VerboseMsg: "Message from AMF"}
		msg.Msg = packet
		msg.Msgtype = sdcoreAmfServer.MsgType_AMF_MSG
		msg.AmfId = os.Getenv("HOSTNAME")
		msg.GnbIpAddr = ran.GnbIp
		msg.GnbId = ran.GnbId
		if queueTimeout <= 0 {
			ran.Amf2RanMsgChan <- msg
			return true
		}
		timer := time.NewTimer(queueTimeout)
		defer timer.Stop()
		select {
		case ran.Amf2RanMsgChan <- msg:
			return true
		case <-timer.C:
			ranLog.Errorf("load balancer queue full for %v; message not sent", queueTimeout)
			return false
		}
	}

	if ran.Conn == nil {
		ranLog.Errorln("Ran conn is nil")
		return false
	}

	if ran.Conn.RemoteAddr() == nil {
		ranLog.Errorln("Ran addr is nil")
		return false
	}

	ranLog.Debugln("send NGAP message To Ran")

	n, err := ran.Conn.Write(packet)
	if err != nil {
		ranLog.Errorf("send error: %+v", err)
		return false
	}
	ranLog.Debugf("Write %d bytes", n)
	return true
}

// RetryQueueTimeout bounds how long a message that is sent again if this send fails waits for room in
// the SCTP load balancer's queue: a retransmission of the Registration Accept, and a pending N1 message.
// Both run on the UE's event channel, which handles the UE's next message only once they return. A
// variable, so that tests can shorten it.
var RetryQueueTimeout = time.Second

// SendToRanUe sends packet to the RAN of ue, and reports whether it did, as SendToRan does.
func SendToRanUe(ue *context.RanUe, packet []byte) bool {
	return sendToRanUeWithin(ue, packet, 0)
}

// sendToRanUeWithin is SendToRanUe with SendToRanWithin's queueTimeout.
func sendToRanUeWithin(ue *context.RanUe, packet []byte, queueTimeout time.Duration) bool {
	var ran *context.AmfRan

	if ue == nil {
		logger.NgapLog.Errorln("RanUe is nil")
		return false
	}

	if ran = ue.Ran; ran == nil {
		logger.NgapLog.Errorln("Ran is nil")
		return false
	}

	if ue.GetAmfUe() == nil {
		ue.Log.Warnln("AmfUe is nil")
	}

	return SendToRanWithin(ran, packet, queueTimeout)
}

func NasSendToRan(ue *context.AmfUe, accessType models.AccessType, packet []byte) {
	if ue == nil {
		logger.NgapLog.Errorln("AmfUe is nil")
		return
	}

	ranUe := ue.GetRanUe(accessType)
	if ranUe == nil {
		logger.NgapLog.Errorln("RanUe is nil")
		return
	}

	SendToRanUe(ranUe, packet)
}

func SendNGSetupResponse(ran *context.AmfRan) {
	ran.Log.Infoln("send NG-Setup response")

	pkt, err := BuildNGSetupResponse()
	if err != nil {
		ran.Log.Errorf("build NGSetupResponse failed: %s", err.Error())
		return
	}
	ran.SetRanStats(context.RanConnected)
	SendToRan(ran, pkt)
}

func SendNGSetupFailure(ran *context.AmfRan, cause ngapType.Cause) {
	ran.Log.Infoln("send NG-Setup failure")

	if cause.Present == ngapType.CausePresentNothing {
		ran.Log.Errorln("cause present is nil")
		return
	}

	pkt, err := BuildNGSetupFailure(cause)
	if err != nil {
		ran.Log.Errorf("build NGSetupFailure failed: %s", err.Error())
		return
	}
	SendToRan(ran, pkt)
}

func SendNGResetAcknowledge(ran *context.AmfRan, partOfNGInterface *ngapType.UEAssociatedLogicalNGConnectionList,
	criticalityDiagnostics *ngapType.CriticalityDiagnostics,
) {
	ran.Log.Infoln("send NG Reset Acknowledge")

	if partOfNGInterface != nil && len(partOfNGInterface.List) == 0 {
		ran.Log.Errorln("length of partOfNGInterface is 0")
		return
	}

	pkt, err := BuildNGResetAcknowledge(partOfNGInterface, criticalityDiagnostics)
	if err != nil {
		ran.Log.Errorf("build NGResetAcknowledge failed: %s", err.Error())
		return
	}
	SendToRan(ran, pkt)
}

// SendDownlinkNasTransport reports whether it sent the message, as SendToRan does.
func SendDownlinkNasTransport(ue *context.RanUe, nasPdu []byte,
	mobilityRestrictionList *ngapType.MobilityRestrictionList,
) bool {
	return SendDownlinkNasTransportWithin(ue, nasPdu, mobilityRestrictionList, 0)
}

// SendDownlinkNasTransportWithin is SendDownlinkNasTransport with SendToRanWithin's queueTimeout.
func SendDownlinkNasTransportWithin(ue *context.RanUe, nasPdu []byte,
	mobilityRestrictionList *ngapType.MobilityRestrictionList, queueTimeout time.Duration,
) bool {
	if ue == nil {
		logger.NgapLog.Errorln("RanUe is nil")
		return false
	}

	ue.Log.Infoln("send Downlink Nas Transport")

	if len(nasPdu) == 0 {
		ue.Log.Errorln("send DownlinkNasTransport Error: nasPdu is nil")
	}

	pkt, err := BuildDownlinkNasTransport(ue, nasPdu, mobilityRestrictionList)
	if err != nil {
		ue.Log.Errorf("build DownlinkNasTransport failed: %s", err.Error())
		return false
	}
	return sendToRanUeWithin(ue, pkt, queueTimeout)
}

func SendPDUSessionResourceReleaseCommand(ue *context.RanUe, nasPdu []byte,
	pduSessionResourceReleasedList ngapType.PDUSessionResourceToReleaseListRelCmd,
) {
	if ue == nil {
		logger.NgapLog.Errorln("RanUe is nil")
		return
	}

	ue.Log.Infoln("send PDU Session Resource Release Command")

	pkt, err := BuildPDUSessionResourceReleaseCommand(ue, nasPdu, pduSessionResourceReleasedList)
	if err != nil {
		ue.Log.Errorf("build PDUSessionResourceReleaseCommand failed: %s", err.Error())
		return
	}
	SendToRanUe(ue, pkt)
}

func SendUEContextReleaseCommand(ue *context.RanUe, action context.RelAction, causePresent int, cause aper.Enumerated) {
	if ue == nil {
		logger.NgapLog.Errorln("RanUe is nil")
		return
	}

	ue.Log.Infoln("send UE Context Release Command")

	pkt, err := BuildUEContextReleaseCommand(ue, causePresent, cause)
	if err != nil {
		ue.Log.Errorf("build UEContextReleaseCommand failed: %s", err.Error())
		return
	}
	ue.ReleaseAction = action
	// One read: checking the field and then calling through it are two separate reads of
	// a field another goroutine clears, so the call can land on the nil the check just
	// ruled out.
	if amfUe := ue.GetAmfUe(); amfUe != nil && ue.Ran != nil {
		amfUe.SetReleaseCause(ue.Ran.AccessType(), &context.CauseAll{
			NgapCause: models.NewNgApCause(int32(causePresent), int32(cause)),
		})
	}
	SendToRanUe(ue, pkt)
}

// SendUEContextReleaseCommandWhileServedBy sends target a UE Context Release Command for ue, as
// SendUEContextReleaseCommand does, but only while ue is served by target and no AttachRanUe has
// replaced it since its count was replacements (RanUe.Replacements), and reports whether it sent
// it. The command is built before the hold and sent under it (RanUe.WhileServedByUnlessReplaced):
// a reset or teardown of target, which frees the UE NGAP IDs the command names, comes either
// before the send, which then does not happen, or after it; so does a replacement, whose UE the
// release action and cause recorded below would otherwise reach. The cause, recorded after the
// hold since recording it takes the UE's Mutex, is recorded only while ue is still the UE's
// connection (AmfUe.SetReleaseCauseIfConnectedBy). Behind the SCTP load balancer it waits at most
// queueTimeout for room in the load balancer's queue (SendToRanWithin). The release action and
// cause are recorded only once the command is sent; the cause after the hold, since recording it
// takes the UE's Mutex.
func SendUEContextReleaseCommandWhileServedBy(ue *context.RanUe, target *context.AmfRan, replacements uint64,
	action context.RelAction, causePresent int, cause aper.Enumerated, queueTimeout time.Duration,
) bool {
	if ue == nil {
		logger.NgapLog.Errorln("RanUe is nil")
		return false
	}

	ue.Log.Infoln("send UE Context Release Command")

	pkt, err := BuildUEContextReleaseCommand(ue, causePresent, cause)
	if err != nil {
		ue.Log.Errorf("build UEContextReleaseCommand failed: %s", err.Error())
		return false
	}
	sent := false
	ue.WhileServedByUnlessReplaced(target, replacements, func() {
		if sent = SendToRanWithin(target, pkt, queueTimeout); sent {
			ue.ReleaseAction = action
		}
	})
	if !sent {
		return false
	}
	// Only while ue is still the UE's connection: one that replaced it since would otherwise take
	// this release's cause for its own.
	if amfUe := ue.GetAmfUe(); amfUe != nil && !amfUe.SetReleaseCauseIfConnectedBy(target.AccessType(), ue,
		replacements, &context.CauseAll{NgapCause: models.NewNgApCause(int32(causePresent), int32(cause))}) {
		ue.Log.Infof("AmfUeNgapID[%d] was replaced as its UE's connection; its release cause is not recorded",
			ue.AmfUeNgapId)
	}
	return true
}

func SendErrorIndication(ran *context.AmfRan, amfUeNgapId, ranUeNgapId *int64, cause *ngapType.Cause,
	criticalityDiagnostics *ngapType.CriticalityDiagnostics,
) {
	if ran == nil {
		logger.NgapLog.Errorln("Ran is nil")
		return
	}

	ran.Log.Infoln("send Error Indication")

	pkt, err := BuildErrorIndication(amfUeNgapId, ranUeNgapId, cause, criticalityDiagnostics)
	if err != nil {
		ran.Log.Errorf("build ErrorIndication failed: %s", err.Error())
		return
	}
	SendToRan(ran, pkt)
}

func SendHandoverCancelAcknowledge(ue *context.RanUe, criticalityDiagnostics *ngapType.CriticalityDiagnostics) {
	if ue == nil {
		logger.NgapLog.Errorln("RanUe is nil")
		return
	}

	ue.Log.Infoln("send Handover Cancel Acknowledge")

	pkt, err := BuildHandoverCancelAcknowledge(ue, criticalityDiagnostics)
	if err != nil {
		ue.Log.Errorf("build HandoverCancelAcknowledge failed: %s", err.Error())
		return
	}
	SendToRanUe(ue, pkt)
}

// nasPDU: from nas layer
// pduSessionResourceSetupRequestList: provided by AMF, and transfer data is from SMF
// It reports whether it sent the message, as SendToRan does.
func SendPDUSessionResourceSetupRequest(ue *context.RanUe, nasPdu []byte,
	pduSessionResourceSetupRequestList ngapType.PDUSessionResourceSetupListSUReq,
) bool {
	if ue == nil {
		logger.NgapLog.Errorln("RanUe is nil")
		return false
	}

	ue.Log.Infoln("send PDU Session Resource Setup Request")

	if len(pduSessionResourceSetupRequestList.List) > context.MaxNumOfPDUSessions {
		ue.Log.Errorln("Pdu List out of range")
		return false
	}

	pkt, err := BuildPDUSessionResourceSetupRequest(ue, nasPdu, pduSessionResourceSetupRequestList)
	if err != nil {
		ue.Log.Errorf("build PDUSessionResourceSetupRequest failed: %s", err.Error())
		return false
	}
	return SendToRanUe(ue, pkt)
}

// pduSessionResourceModifyConfirmList: provided by AMF, and transfer data is return from SMF
// pduSessionResourceFailedToModifyList: provided by AMF, and transfer data is return from SMF
func SendPDUSessionResourceModifyConfirm(
	ue *context.RanUe,
	pduSessionResourceModifyConfirmList ngapType.PDUSessionResourceModifyListModCfm,
	pduSessionResourceFailedToModifyList ngapType.PDUSessionResourceFailedToModifyListModCfm,
	criticalityDiagnostics *ngapType.CriticalityDiagnostics,
) {
	if ue == nil {
		logger.NgapLog.Errorln("RanUe is nil")
		return
	}

	ue.Log.Infoln("send PDU Session Resource Modify Confirm")

	if len(pduSessionResourceModifyConfirmList.List) > context.MaxNumOfPDUSessions {
		ue.Log.Errorln("Pdu List out of range")
		return
	}

	if len(pduSessionResourceFailedToModifyList.List) > context.MaxNumOfPDUSessions {
		ue.Log.Errorln("Pdu List out of range")
		return
	}

	pkt, err := BuildPDUSessionResourceModifyConfirm(ue, pduSessionResourceModifyConfirmList,
		pduSessionResourceFailedToModifyList, criticalityDiagnostics)
	if err != nil {
		ue.Log.Errorf("build PDUSessionResourceModifyConfirm failed: %s", err.Error())
		return
	}
	SendToRanUe(ue, pkt)
}

// pduSessionResourceModifyRequestList: from SMF
func SendPDUSessionResourceModifyRequest(ue *context.RanUe,
	pduSessionResourceModifyRequestList ngapType.PDUSessionResourceModifyListModReq,
) {
	if ue == nil {
		logger.NgapLog.Errorln("RanUe is nil")
		return
	}

	ue.Log.Infoln("send PDU Session Resource Modify Request")

	if len(pduSessionResourceModifyRequestList.List) > context.MaxNumOfPDUSessions {
		ue.Log.Errorln("Pdu List out of range")
		return
	}

	pkt, err := BuildPDUSessionResourceModifyRequest(ue, pduSessionResourceModifyRequestList)
	if err != nil {
		ue.Log.Errorf("build PDUSessionResourceModifyRequest failed: %s", err.Error())
		return
	}
	SendToRanUe(ue, pkt)
}

// SendInitialContextSetupRequest reports whether it sent the message, as SendToRan does.
func SendInitialContextSetupRequest(
	amfUe *context.AmfUe,
	anType models.AccessType,
	nasPdu []byte,
	pduSessionResourceSetupRequestList *ngapType.PDUSessionResourceSetupListCxtReq,
	rrcInactiveTransitionReportRequest *ngapType.RRCInactiveTransitionReportRequest,
	coreNetworkAssistanceInfo *ngapType.CoreNetworkAssistanceInformationForInactive,
	emergencyFallbackIndicator *ngapType.EmergencyFallbackIndicator,
) bool {
	return SendInitialContextSetupRequestWithin(amfUe, anType, nasPdu, pduSessionResourceSetupRequestList,
		rrcInactiveTransitionReportRequest, coreNetworkAssistanceInfo, emergencyFallbackIndicator, 0)
}

// SendInitialContextSetupRequestWithin is SendInitialContextSetupRequest with SendToRanWithin's
// queueTimeout.
func SendInitialContextSetupRequestWithin(
	amfUe *context.AmfUe,
	anType models.AccessType,
	nasPdu []byte,
	pduSessionResourceSetupRequestList *ngapType.PDUSessionResourceSetupListCxtReq,
	rrcInactiveTransitionReportRequest *ngapType.RRCInactiveTransitionReportRequest,
	coreNetworkAssistanceInfo *ngapType.CoreNetworkAssistanceInformationForInactive,
	emergencyFallbackIndicator *ngapType.EmergencyFallbackIndicator,
	queueTimeout time.Duration,
) bool {
	if amfUe == nil {
		logger.NgapLog.Errorln("AmfUe is nil")
		return false
	}

	ranUe := amfUe.GetRanUe(anType)
	if ranUe == nil {
		logger.NgapLog.Errorln("send Initial Context Setup Request: RanUe is nil")
		return false
	}

	ranUe.Log.Infoln("send Initial Context Setup Request")

	if pduSessionResourceSetupRequestList != nil {
		if len(pduSessionResourceSetupRequestList.List) > context.MaxNumOfPDUSessions {
			ranUe.Log.Errorln("Pdu List out of range")
			return false
		}
	}

	pkt, err := BuildInitialContextSetupRequest(amfUe, anType, nasPdu, pduSessionResourceSetupRequestList,
		rrcInactiveTransitionReportRequest, coreNetworkAssistanceInfo, emergencyFallbackIndicator)
	if err != nil {
		ranUe.Log.Errorf("build InitialContextSetupRequest failed: %s", err.Error())
		return false
	}
	ranUe.SentInitialContextSetupRequest = true
	// The RAN has yet to answer this request, whatever it answered to an earlier one on this
	// connection.
	ranUe.RecvdInitialContextSetupResponse = false
	return sendToRanUeWithin(ranUe, pkt, queueTimeout)
}

// pduSessionResourceHandoverList: provided by amf and transfer is return from smf
// pduSessionResourceToReleaseList: provided by amf and transfer is return from smf
// criticalityDiagnostics = criticalityDiagonstics IE in receiver node's error indication
// when received node can't comprehend the IE or missing IE
func SendHandoverCommand(
	sourceUe *context.RanUe,
	pduSessionResourceHandoverList ngapType.PDUSessionResourceHandoverList,
	pduSessionResourceToReleaseList ngapType.PDUSessionResourceToReleaseListHOCmd,
	container ngapType.TargetToSourceTransparentContainer,
	criticalityDiagnostics *ngapType.CriticalityDiagnostics,
) {
	if sourceUe == nil {
		logger.NgapLog.Errorln("SourceUe is nil")
		return
	}

	sourceUe.Log.Infoln("send Handover Command")

	if len(pduSessionResourceHandoverList.List) > context.MaxNumOfPDUSessions {
		sourceUe.Log.Errorln("Pdu List out of range")
		return
	}

	if len(pduSessionResourceToReleaseList.List) > context.MaxNumOfPDUSessions {
		sourceUe.Log.Errorln("Pdu List out of range")
		return
	}

	pkt, err := BuildHandoverCommand(sourceUe, pduSessionResourceHandoverList, pduSessionResourceToReleaseList,
		container, criticalityDiagnostics)
	if err != nil {
		sourceUe.Log.Errorf("build HandoverCommand failed: %s", err.Error())
		return
	}
	SendToRanUe(sourceUe, pkt)
}

// cause = initiate the Handover Cancel procedure with the appropriate value for the Cause IE.
// criticalityDiagnostics = criticalityDiagonstics IE in receiver node's error indication
// when received node can't comprehend the IE or missing IE
func SendHandoverPreparationFailure(sourceUe *context.RanUe, cause ngapType.Cause,
	criticalityDiagnostics *ngapType.CriticalityDiagnostics,
) {
	if sourceUe == nil {
		logger.NgapLog.Errorln("SourceUe is nil")
		return
	}

	sourceUe.Log.Infoln("send Handover Preparation Failure")

	amfUe := sourceUe.GetAmfUe()
	if amfUe == nil {
		sourceUe.Log.Errorln("amfUe is nil")
		return
	}
	amfUe.SetOnGoing(sourceUe.Ran.AccessType(), &context.OnGoingProcedureWithPrio{
		Procedure: context.OnGoingProcedureNothing,
	})
	pkt, err := BuildHandoverPreparationFailure(sourceUe, cause, criticalityDiagnostics)
	if err != nil {
		sourceUe.Log.Errorf("build HandoverPreparationFailure failed: %s", err.Error())
		return
	}
	SendToRanUe(sourceUe, pkt)
}

/*The PGW-C+SMF (V-SMF in the case of home-routed roaming scenario only) sends
a Nsmf_PDUSession_CreateSMContext Response(N2 SM Information (PDU Session ID, cause code)) to the AMF.*/
// Cause is from SMF
// pduSessionResourceSetupList provided by AMF, and the transfer data is from SMF
// sourceToTargetTransparentContainer is received from S-RAN
// nsci: new security context indicator, if amfUe has updated security context, set nsci to true, otherwise set to false
// N2 handover in same AMF
func SendHandoverRequest(sourceUe *context.RanUe, targetRan *context.AmfRan, cause ngapType.Cause,
	handoverType ngapType.HandoverType,
	pduSessionResourceSetupListHOReq ngapType.PDUSessionResourceSetupListHOReq,
	sourceToTargetTransparentContainer ngapType.SourceToTargetTransparentContainer, nsci bool,
) {
	if sourceUe == nil {
		logger.NgapLog.Errorln("sourceUe is nil")
		return
	}

	sourceUe.Log.Infoln("send Handover Request")

	amfUe := sourceUe.GetAmfUe()
	if amfUe == nil {
		sourceUe.Log.Errorln("amfUe is nil")
		return
	}
	if targetRan == nil {
		sourceUe.Log.Errorln("targetRan is nil")
		return
	}

	if sourceUe.TargetUe != nil {
		sourceUe.Log.Errorln("Handover Required Duplicated")
		return
	}

	if len(pduSessionResourceSetupListHOReq.List) > context.MaxNumOfPDUSessions {
		sourceUe.Log.Errorln("Pdu List out of range")
		return
	}

	if len(sourceToTargetTransparentContainer.Value) == 0 {
		sourceUe.Log.Errorln("Source To Target TransparentContainer is nil")
		return
	}

	// Lawful Interception: the two values the HANDOVER REQUEST ACKNOWLEDGE's xIRI needs are
	// committed here, past every guard above.
	//
	// TS 33.128 puts the AMFRANHandoverRequest record on the acknowledgement, and these two
	// values exist only on the way in — so they have to be stashed. Five guards above return
	// without sending, and one of them is "Handover Required Duplicated". Stashed before them,
	// a duplicate would overwrite the *live* handover's stash and send nothing, and that
	// handover's acknowledgement would be reported with the rejected request's cause and
	// container — a record describing a handover that never happened, attributed to one that
	// did. Committed here, the stash and the request carry the same values by construction: a
	// request that is not sent replaces nothing.
	sourceUe.HandOverCause = &cause
	sourceUe.HandOverSourceToTarget = append([]byte(nil), sourceToTargetTransparentContainer.Value...)
	// **All three, together, past the guards.** The handover type is the third value the
	// handover records carry. A second HANDOVER REQUIRED for the same UE — a source-gNB
	// retransmission, or a second attempt — is refused by the duplicate guard and must leave the
	// type of the handover in flight alone, as it does the cause and the container. Overwritten,
	// both records for that handover would name a type the subject did not perform: a mandatory
	// field, populated, plausible and false, which nothing downstream distinguishes from a true
	// one. ClearHandoverState does not clear it, so a wrong value would outlive the procedure.
	sourceUe.HandOverType = handoverType

	var targetUe *context.RanUe
	if targetUeTmp, err := targetRan.NewRanUe(context.RanUeNgapIdUnspecified); err != nil {
		sourceUe.Log.Errorf("create target UE error: %+v", err)
	} else {
		targetUe = targetUeTmp
	}

	sourceUe.Log.Debugf("source: AMF_UE_NGAP_ID[%d], RAN_UE_NGAP_ID[%d]", sourceUe.AmfUeNgapId, sourceUe.RanUeNgapId)
	sourceUe.Log.Debugf("target: AMF_UE_NGAP_ID[%d], RAN_UE_NGAP_ID[Unknown]", targetUe.AmfUeNgapId)
	context.AttachSourceUeTargetUe(sourceUe, targetUe)

	pkt, err := BuildHandoverRequest(targetUe, cause, pduSessionResourceSetupListHOReq,
		sourceToTargetTransparentContainer, nsci)
	if err != nil {
		sourceUe.Log.Errorf("build HandoverRequest failed: %s", err.Error())
		// Not sent, so no acknowledge or failure will come back to drop what was stashed above.
		sourceUe.ClearHandoverState()
		return
	}
	SendToRanUe(targetUe, pkt)
}

// PathSwitchQueueTimeout bounds how long the answers to a Path Switch Request wait for room in the
// SCTP load balancer's queue: SendPathSwitchRequestAcknowledge, SendPathSwitchRequestFailure, and
// SendUEContextReleaseCommandWhileServedBy for a path switch that could not be acknowledged. All
// run on the UE's own handler, which handles the UE's next message only once they return; the
// acknowledgement and the release also wait holding the RanUe's lock, which a reset or teardown of
// the target takes to remove the RanUe. A variable, so that tests can shorten it.
var PathSwitchQueueTimeout = time.Second

// SendPathSwitchRequestAcknowledge sends target a Path Switch Request Acknowledge for ue that
// carries nh and ncc as its {NH, NCC} pair, and reports whether it sent it. It sends it only while
// ue is served by target and no AttachRanUe has replaced it since its count was replacements
// (RanUe.Replacements), and runs commit, if not nil, once the acknowledgement has been written to
// target's association or queued for the SCTP load balancer, under the same hold
// (RanUe.WhileServedByUnlessReplaced): a reset or teardown of target, any other removal of ue, or
// a replacement of it -- an Initial UE Message from the UE, whose new connection the {NH, NCC}
// pair is not for -- comes either before both, which then do not happen, or after both. An acknowledgement that cannot be sent, or
// for which the load balancer's queue has no room within PathSwitchQueueTimeout, is not
// committed. commit must take no lock.
//
// pduSessionResourceSwitchedList: provided by AMF, and the transfer data is from SMF
// pduSessionResourceReleasedList: provided by AMF, and the transfer data is from SMF
// ueSecurityCapabilities: the UE Security Capabilities IE to include, or nil to leave it out
// (TS 33.501 6.7.3.1)
// newSecurityContextIndicator: if AMF has activated a new 5G NAS security context, set it to true,
// otherwise set to false
// coreNetworkAssistanceInformation: provided by AMF, based on collection of UE behaviour statistics
// and/or other available
// information about the expected UE behaviour. TS 23.501 5.4.6, 5.4.6.2
// rrcInactiveTransitionReportRequest: configured by amf
// criticalityDiagnostics: from received node when received not comprehended IE or missing IE
func SendPathSwitchRequestAcknowledge(
	ue *context.RanUe,
	target *context.AmfRan,
	replacements uint64,
	pduSessionResourceSwitchedList ngapType.PDUSessionResourceSwitchedList,
	pduSessionResourceReleasedList ngapType.PDUSessionResourceReleasedListPSAck,
	ueSecurityCapabilities *ngapType.UESecurityCapabilities,
	nh []byte, ncc uint8,
	newSecurityContextIndicator bool,
	coreNetworkAssistanceInformation *ngapType.CoreNetworkAssistanceInformationForInactive,
	rrcInactiveTransitionReportRequest *ngapType.RRCInactiveTransitionReportRequest,
	criticalityDiagnostics *ngapType.CriticalityDiagnostics,
	commit func(),
) bool {
	if ue == nil {
		logger.NgapLog.Errorln("RanUe is nil")
		return false
	}

	ue.Log.Infoln("send Path Switch Request Acknowledge")

	if len(pduSessionResourceSwitchedList.List) > context.MaxNumOfPDUSessions {
		ue.Log.Errorln("Pdu List out of range")
		return false
	}

	if len(pduSessionResourceReleasedList.List) > context.MaxNumOfPDUSessions {
		ue.Log.Errorln("Pdu List out of range")
		return false
	}

	// Built before the hold: building reads the UE under its Mutex, which nothing run under the
	// hold may take.
	pkt, err := BuildPathSwitchRequestAcknowledge(ue, pduSessionResourceSwitchedList, pduSessionResourceReleasedList,
		ueSecurityCapabilities, nh, ncc, newSecurityContextIndicator, coreNetworkAssistanceInformation,
		rrcInactiveTransitionReportRequest, criticalityDiagnostics)
	if err != nil {
		ue.Log.Errorf("build PathSwitchRequestAcknowledge failed: %s", err.Error())
		return false
	}
	sent := false
	served := ue.WhileServedByUnlessReplaced(target, replacements, func() {
		if sent = SendToRanWithin(target, pkt, PathSwitchQueueTimeout); sent && commit != nil {
			commit()
		}
	})
	return served && sent
}

// pduSessionResourceReleasedList: provided by AMF, and the transfer data is from SMF
// criticalityDiagnostics: from received node when received not comprehended IE or missing IE
func SendPathSwitchRequestFailure(
	ran *context.AmfRan,
	amfUeNgapId,
	ranUeNgapId int64,
	pduSessionResourceReleasedList *ngapType.PDUSessionResourceReleasedListPSFail,
	criticalityDiagnostics *ngapType.CriticalityDiagnostics,
) {
	ran.Log.Infoln("send Path Switch Request Failure")

	if pduSessionResourceReleasedList != nil && len(pduSessionResourceReleasedList.List) > context.MaxNumOfPDUSessions {
		ran.Log.Errorln("Pdu List out of range")
		return
	}

	pkt, err := BuildPathSwitchRequestFailure(amfUeNgapId, ranUeNgapId, pduSessionResourceReleasedList,
		criticalityDiagnostics)
	if err != nil {
		ran.Log.Errorf("build PathSwitchRequestFailure failed: %s", err.Error())
		return
	}
	// Bounded as the acknowledgement is: this runs on the UE's handler, which takes the UE's next
	// message only once it returns. The rejection changes nothing at the AMF, so one that cannot
	// be sent is only logged; the target, not answered, keeps the UE on its source.
	if !SendToRanWithin(ran, pkt, PathSwitchQueueTimeout) {
		ran.Log.Warnf("Path Switch Request Failure for AmfUeNgapID[%d] not sent", amfUeNgapId)
	}
}

// RanStatusTransferTransparentContainer from Uplink Ran Configuration Transfer
func SendDownlinkRanStatusTransfer(ue *context.RanUe, container ngapType.RANStatusTransferTransparentContainer) {
	if ue == nil {
		logger.NgapLog.Errorln("RanUe is nil")
		return
	}

	ue.Log.Infoln("send Downlink Ran Status Transfer")

	if len(container.DRBsSubjectToStatusTransferList.List) > context.MaxNumOfDRBs {
		ue.Log.Errorln("Pdu List out of range")
		return
	}

	pkt, err := BuildDownlinkRanStatusTransfer(ue, container)
	if err != nil {
		ue.Log.Errorf("build DownlinkRanStatusTransfer failed: %s", err.Error())
		return
	}
	SendToRanUe(ue, pkt)
}

// anType indicate amfUe send this msg for which accessType
// Paging Priority: is included only if the AMF receives an Namf_Communication_N1N2MessageTransfer message
// with an ARP value associated with
// priority services (e.g., MPS, MCS), as configured by the operator. (TS 23.502 4.2.3.3, TS 23.501 5.22.3)
// pagingOriginNon3GPP: TS 23.502 4.2.3.3 step 4b: If the UE is simultaneously registered over 3GPP and non-3GPP
// accesses in the same PLMN,
// the UE is in CM-IDLE state in both 3GPP access and non-3GPP access, and the PDU Session ID in step 3a
// is associated with non-3GPP access, the AMF sends a Paging message with associated access "non-3GPP" to
// NG-RAN node(s) via 3GPP access.
// more paging policy with 3gpp/non-3gpp access is described in TS 23.501 5.6.8
//
// It must be called on the UE's event channel. T3513, which it starts, is stopped and cleared there,
// and its last expiry is handled there, so not before this has recorded the timer, however short it
// is.
func SendPaging(ue *context.AmfUe, ngapBuf []byte) {
	// var pagingPriority *ngapType.PagingPriority
	if ue == nil {
		logger.NgapLog.Errorln("AmfUe is nil")
		return
	}

	// if ppi != nil {
	// pagingPriority = new(ngapType.PagingPriority)
	// pagingPriority.Value = aper.Enumerated(*ppi)
	// }
	// pkt, err := BuildPaging(ue, pagingPriority, pagingOriginNon3GPP)
	// if err != nil {
	// 	ngaplog.Errorf("build Paging failed: %s", err.Error())
	// }
	taiList := ue.GetRegistrationArea(models.ACCESSTYPE__3_GPP_ACCESS)
	context.AMF_Self().AmfRanPool.Range(func(key, value any) bool {
		ran := value.(*context.AmfRan)
		for _, item := range ran.SupportedTAListSnapshot() {
			if context.InTaiList(item.Tai, taiList) {
				ue.GmmLog.Infof("send Paging to TAI(%+v, Tac:%+v)",
					item.Tai.GetPlmnId(), item.Tai.GetTac())
				SendToRan(ran, ngapBuf)
				break
			}
		}
		return true
	})

	if context.AMF_Self().T3513Cfg.Enable {
		cfg := context.AMF_Self().T3513Cfg
		var t3513 *context.Timer
		t3513 = context.NewTimer(cfg.ExpireTime, cfg.MaxRetryTimes, func(expireTimes int32) {
			// Serialized with the UE's messages, and only while T3513 is still this timer: an expiry
			// can be under way when the UE answers the paging. The sends wait only a bounded time for
			// the load balancer, so that they do not hold up those messages.
			ue.RunSerialized(func() {
				if ue.T3513 != t3513 {
					return
				}
				ue.GmmLog.Warnf("T3513 expires, retransmit Paging (retry: %d)", expireTimes)
				context.AMF_Self().AmfRanPool.Range(func(key, value any) bool {
					ran := value.(*context.AmfRan)
					for _, item := range ran.SupportedTAListSnapshot() {
						if context.InTaiList(item.Tai, taiList) {
							SendToRanWithin(ran, ngapBuf, RetryQueueTimeout)
							break
						}
					}
					return true
				})
			})
		}, func() {
			ue.GmmLog.Warnf("T3513 expires %d times, abort paging procedure", cfg.MaxRetryTimes)
			// Serialized with the UE's messages, which stop and clear T3513, and only while T3513 is
			// still this timer: one queued ahead of this may have answered the paging, or started
			// another, whose message must not be reported as failed.
			ue.RunSerialized(func() {
				if ue.T3513 != t3513 {
					ue.GmmLog.Infoln("T3513 abort is stale (the timer was stopped or replaced); nothing to do")
					return
				}
				ue.EndPaging()
				if ue.GetOnGoing(models.ACCESSTYPE__3_GPP_ACCESS).Procedure != context.OnGoingProcedureN2Handover {
					callback.SendN1N2TransferFailureNotification(ue, models.N1N2MESSAGETRANSFERCAUSE_UE_NOT_RESPONDING)
				}
			})
		})
		// Another paging may be under way, for another message: this one replaces it.
		if ue.T3513 != nil {
			ue.T3513.Stop()
		}
		ue.T3513 = t3513
	}
}

// TS 23.502 4.2.2.2.3
// anType: indicate amfUe send this msg for which accessType
// amfUeNgapID: initial AMF get it from target AMF
// ngapMessage: initial UE Message to reroute
// allowedNSSAI: provided by AMF, and AMF get it from NSSF (4.2.2.2.3 step 4b)
func SendRerouteNasRequest(ue *context.AmfUe, anType models.AccessType, amfUeNgapID *int64, ngapMessage []byte,
	allowedNSSAI *ngapType.AllowedNSSAI,
) {
	if ue == nil {
		logger.NgapLog.Errorln("AmfUe is nil")
		return
	}

	ranUe := ue.GetRanUe(anType)
	if ranUe == nil {
		logger.NgapLog.Errorln("send Reroute Nas Request: RanUe is nil")
		return
	}

	ranUe.Log.Infoln("send Reroute Nas Request")

	if len(ngapMessage) == 0 {
		ranUe.Log.Errorln("Ngap Message is nil")
		return
	}

	pkt, err := BuildRerouteNasRequest(ue, anType, amfUeNgapID, ngapMessage, allowedNSSAI)
	if err != nil {
		ranUe.Log.Errorf("build RerouteNasRequest failed: %s", err.Error())
		return
	}
	NasSendToRan(ue, anType, pkt)
}

// criticality ->from received node when received node can't comprehend the IE or missing IE
func SendRanConfigurationUpdateAcknowledge(
	ran *context.AmfRan, criticalityDiagnostics *ngapType.CriticalityDiagnostics,
) {
	if ran == nil {
		logger.NgapLog.Errorln("Ran is nil")
		return
	}

	ran.Log.Infoln("send Ran Configuration Update Acknowledge")

	pkt, err := BuildRanConfigurationUpdateAcknowledge(criticalityDiagnostics)
	if err != nil {
		ran.Log.Errorf("build RanConfigurationUpdateAcknowledge failed: %s", err.Error())
		return
	}
	SendToRan(ran, pkt)
}

// criticality ->from received node when received node can't comprehend the IE or missing IE
// If the AMF cannot accept the update,
// it shall respond with a RAN CONFIGURATION UPDATE FAILURE message and appropriate cause value.
func SendRanConfigurationUpdateFailure(ran *context.AmfRan, cause ngapType.Cause,
	criticalityDiagnostics *ngapType.CriticalityDiagnostics,
) {
	if ran == nil {
		logger.NgapLog.Errorln("Ran is nil")
		return
	}

	ran.Log.Infoln("send Ran Configuration Update Failure")

	pkt, err := BuildRanConfigurationUpdateFailure(cause, criticalityDiagnostics)
	if err != nil {
		ran.Log.Errorf("build RanConfigurationUpdateFailure failed: %s", err.Error())
		return
	}
	SendToRan(ran, pkt)
}

// An AMF shall be able to instruct other peer CP NFs, subscribed to receive such a notification,
// that it will be unavailable on this AMF and its corresponding target AMF(s).
// If CP NF does not subscribe to receive AMF unavailable notification, the CP NF may attempt
// forwarding the transaction towards the old AMF and detect that the AMF is unavailable. When
// it detects unavailable, it marks the AMF and its associated GUAMI(s) as unavailable.
// Defined in 23.501 5.21.2.2.2
func SendAMFStatusIndication(ran *context.AmfRan, unavailableGUAMIList ngapType.UnavailableGUAMIList) {
	if ran == nil {
		logger.NgapLog.Errorln("Ran is nil")
		return
	}

	ran.Log.Infoln("send AMF Status Indication")

	if len(unavailableGUAMIList.List) > context.MaxNumOfServedGuamiList {
		ran.Log.Errorln("GUAMI List out of range")
		return
	}

	pkt, err := BuildAMFStatusIndication(unavailableGUAMIList)
	if err != nil {
		ran.Log.Errorf("build AMFStatusIndication failed: %s", err.Error())
		return
	}
	SendToRan(ran, pkt)
}

// SONConfigurationTransfer = sONConfigurationTransfer from uplink Ran Configuration Transfer
func SendDownlinkRanConfigurationTransfer(ran *context.AmfRan, transfer *ngapType.SONConfigurationTransfer) {
	if ran == nil {
		logger.NgapLog.Errorln("Ran is nil")
		return
	}

	ran.Log.Infoln("send Downlink Ran Configuration Transfer")

	pkt, err := BuildDownlinkRanConfigurationTransfer(transfer)
	if err != nil {
		ran.Log.Errorf("build DownlinkRanConfigurationTransfer failed: %s", err.Error())
		return
	}
	SendToRan(ran, pkt)
}

// AOI List is from SMF
// The SMF may subscribe to the UE mobility event notification from the AMF
// (e.g. location reporting, UE moving into or out of Area Of Interest) TS 23.502 4.3.2.2.1 Step.17
// The Location Reporting Control message shall identify the UE for which reports are requested and may include
// Reporting Type, Location Reporting Level, Area Of Interest and Request Reference ID
// TS 23.502 4.10 LocationReportingProcedure
// The AMF may request the NG-RAN location reporting with event reporting type (e.g. UE location or UE presence
// in Area of Interest), reporting mode and its related parameters (e.g. number of reporting) TS 23.501 5.4.7
// Location Reference ID To Be Cancelled IE shall be present if the Event Type IE is set to "Stop UE presence
// in the area of interest". otherwise set it to 0
func SendLocationReportingControl(
	ue *context.RanUe,
	AOIList *ngapType.AreaOfInterestList,
	LocationReportingReferenceIDToBeCancelled int64,
	eventType ngapType.EventType,
) {
	if ue == nil {
		logger.NgapLog.Errorln("RanUe is nil")
		return
	}

	ue.Log.Infoln("send Location Reporting Control")

	if AOIList != nil && len(AOIList.List) > context.MaxNumOfAOI {
		ue.Log.Errorln("AOI List out of range")
		return
	}

	if eventType.Value == ngapType.EventTypePresentStopUePresenceInAreaOfInterest {
		if LocationReportingReferenceIDToBeCancelled < 1 || LocationReportingReferenceIDToBeCancelled > 64 {
			ue.Log.Errorln("LocationReportingReferenceIDToBeCancelled out of range (should be 1 ~ 64)")
			return
		}
	}

	pkt, err := BuildLocationReportingControl(ue, AOIList, LocationReportingReferenceIDToBeCancelled, eventType)
	if err != nil {
		ue.Log.Errorf("build LocationReportingControl failed: %s", err.Error())
		return
	}
	SendToRanUe(ue, pkt)
}
