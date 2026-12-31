// SPDX-FileCopyrightText: 2022-present Intel Corporation
// SPDX-FileCopyrightText: 2021 Open Networking Foundation <info@opennetworking.org>
// Copyright 2019 free5GC.org
//
// SPDX-License-Identifier: Apache-2.0
//

package producer

import (
	ctxt "context"
	"fmt"
	"net/http"
	"strconv"

	"github.com/omec-project/amf/context"
	gmm_message "github.com/omec-project/amf/gmm/message"
	"github.com/omec-project/amf/logger"
	ngap_message "github.com/omec-project/amf/ngap/message"
	"github.com/omec-project/amf/producer/callback"
	"github.com/omec-project/amf/util"
	"github.com/omec-project/nas/v2/nasMessage"
	"github.com/omec-project/ngap/v2/aper"
	"github.com/omec-project/ngap/v2/ngapType"
	"github.com/omec-project/openapi/v2/models"
	"github.com/omec-project/openapi/v2/utils"
	"github.com/omec-project/util/httpwrapper"
)

func ProducerHandler(ctx ctxt.Context, s1, s2 string, msg any) (any, string, any, any) {
	if msg == nil {
		r1, r2 := N1N2MessageTransferStatusProcedure(s1, s2)
		// &r1, not r1: N1N2MessageTransferCause is a string type, so boxing the value
		// gives the caller an interface that is never nil and that its
		// .(*models.N1N2MessageTransferCause) assertion cannot satisfy -- a panic on
		// every call, recovered by gin as a 500. The caller wants the pointer.
		return &r1, "", anyOrNil(r2), nil
	}
	switch msg := msg.(type) {
	case models.N1N2MessageTransferRequest:
		rspData, locationHeader, problemDetails, transferErr := N1N2MessageTransferProcedure(s1, s2, msg)
		return anyOrNil(rspData), locationHeader, anyOrNil(problemDetails), anyOrNil(transferErr)
	case models.UeN1N2InfoSubscriptionCreateData:
		r1, r2 := N1N2MessageSubscribeProcedure(s1, msg)
		return anyOrNil(r1), "", anyOrNil(r2), nil
	}

	return nil, "", nil, nil
}

// TS23502 4.2.3.3, 4.2.4.3, 4.3.2.2, 4.3.2.3, 4.3.3.2, 4.3.7
func HandleN1N2MessageTransferRequest(request *httpwrapper.Request) *httpwrapper.Response {
	var ue *context.AmfUe
	var ok bool
	var problemDetails *models.ProblemDetails
	logger.ProducerLog.Infoln("handle N1N2 Message Transfer Request")

	n1n2MessageTransferRequest := request.Body.(models.N1N2MessageTransferRequest)
	ueContextID := request.Params["ueContextId"]
	reqUri := request.Params["reqUri"]

	amfSelf := context.AMF_Self()

	if ue, ok = amfSelf.AmfUeFindByUeContextID(ueContextID); !ok {
		problemDetails = utils.ProblemDetailsContextNotFound("UE context not found")
		return httpwrapper.NewResponse(int(problemDetails.GetStatus()), nil, problemDetails)
	}

	sbiMsg := context.SbiMsg{
		UeContextId: ueContextID,
		ReqUri:      reqUri,
		Msg:         n1n2MessageTransferRequest,
		Result:      make(chan context.SbiResponseMsg, 10),
	}
	var n1n2MessageTransferRspData *models.N1N2MessageTransferRspData
	var transferErr *models.N1N2MessageTransferError
	msg := ue.DispatchSbiMsg(ProducerHandler, sbiMsg)
	if msg.RespData != nil {
		n1n2MessageTransferRspData = msg.RespData.(*models.N1N2MessageTransferRspData)
	}
	locationHeader := msg.LocationHeader
	if msg.ProblemDetails != nil {
		problemDetails = msg.ProblemDetails.(*models.ProblemDetails)
	}
	if msg.TransferErr != nil {
		transferErr = msg.TransferErr.(*models.N1N2MessageTransferError)
	}
	//		n1n2MessageTransferRspData, locationHeader, problemDetails, transferErr := N1N2MessageTransferProcedure(
	//			ueContextID, reqUri, n1n2MessageTransferRequest)

	if problemDetails != nil {
		return httpwrapper.NewResponse(int(problemDetails.GetStatus()), nil, problemDetails)
	} else if transferErr != nil {
		transferProblem, _ := transferErr.GetErrorOk()
		return httpwrapper.NewResponse(int(transferProblem.GetStatus()), nil, transferErr)
	} else if n1n2MessageTransferRspData != nil {
		switch n1n2MessageTransferRspData.GetCause() {
		case models.N1N2MESSAGETRANSFERCAUSE_N1_MSG_NOT_TRANSFERRED:
			fallthrough
		case models.N1N2MESSAGETRANSFERCAUSE_N1_N2_TRANSFER_INITIATED:
			return httpwrapper.NewResponse(http.StatusOK, nil, n1n2MessageTransferRspData)
		case models.N1N2MESSAGETRANSFERCAUSE_ATTEMPTING_TO_REACH_UE:
			headers := http.Header{
				headerLocation: {locationHeader},
			}
			return httpwrapper.NewResponse(http.StatusAccepted, headers, n1n2MessageTransferRspData)
		}
	}

	problemDetails = utils.ProblemDetailsUnspecified()
	return httpwrapper.NewResponse(int(problemDetails.GetStatus()), nil, problemDetails)
}

// queuedTransferRequest is the request kept with a transfer that waits for the UE: its JSON data
// only. The payloads travel as the bytes already read (N1N2Message.N1Msg and N2Info), and the
// request's multipart file handles are removed by the HTTP handler once the procedure answers,
// so keeping them would leave the pending message holding closed files.
func queuedTransferRequest(requestData *models.N1N2MessageTransferReqData) models.N1N2MessageTransferRequest {
	request := models.NewN1N2MessageTransferRequest()
	if requestData != nil {
		request.SetJsonData(*requestData)
	}
	return *request
}

// There are 4 possible return value for this function:
//   - n1n2MessageTransferRspData: if AMF handle N1N2MessageTransfer Request successfully.
//   - locationHeader: if response status code is 202, then it will return a non-empty string location header for
//     response
//   - problemDetails: if AMF reject the request due to application error, e.g. UE context not found.
//   - TransferErr: if AMF reject the request due to procedure error, e.g. UE has an ongoing procedure.
//
// see TS 29.518 6.1.3.5.3.1 for more details.
func N1N2MessageTransferProcedure(ueContextID string, reqUri string,
	n1n2MessageTransferRequest models.N1N2MessageTransferRequest) (
	n1n2MessageTransferRspData *models.N1N2MessageTransferRspData,
	locationHeader string, problemDetails *models.ProblemDetails,
	transferErr *models.N1N2MessageTransferError,
) {
	var (
		requestData, _ = n1n2MessageTransferRequest.GetJsonDataOk()

		ue        *context.AmfUe
		ok        bool
		smContext *context.SmContext
		n1MsgType uint8
		anType    = models.ACCESSTYPE__3_GPP_ACCESS
	)

	amfSelf := context.AMF_Self()

	if ue, ok = amfSelf.AmfUeFindByUeContextID(ueContextID); !ok {
		problemDetails = utils.ProblemDetailsContextNotFound("UE context not found")
		return nil, "", problemDetails, nil
	}

	n2InfoContainer, hasN2InfoContainer := requestData.GetN2InfoContainerOk()
	n1MessageContainer, hasN1MessageContainer := requestData.GetN1MessageContainerOk()
	// Both containers are conditional (TS 29.518 clause 6.1.6.2.18), but this AMF has nothing to
	// transfer without one: it does not implement mtData, and a request with neither would page
	// an idle UE for an empty transfer whose later delivery assumes a container.
	if !hasN1MessageContainer && !hasN2InfoContainer {
		if requestData.HasMtData() {
			return nil, "", utils.ProblemDetailsNotImplemented("mtData is not supported"), nil
		}
		return nil, "", utils.ProblemDetailsMandatoryIeMissing(
			"Missing IE [N1MessageContainer]/[N2InfoContainer] in N1N2MessageTransferReqData"), nil
	}

	// Each declared container refers to its binary part, which carries what is transferred
	// (TS 29.518 clause 6.1.6.2.17, clause 6.1.6.2.15). Without it the AMF would page the UE or
	// answer 202 for a transfer that fails once the UE responds, so it is rejected up front.
	var n2Info []byte
	if hasN2InfoContainer {
		binaryN2Info, err := util.ReadAndCleanupBinaryTempFile(n1n2MessageTransferRequest.GetBinaryDataN2Information())
		if err != nil {
			ue.ProducerLog.Errorf("read binaryDataN2Information failed: %+v", err)
			return nil, "", utils.ProblemDetailsSystemFailure("could not read binaryDataN2Information"), nil
		}
		if len(binaryN2Info) == 0 {
			return nil, "", utils.ProblemDetailsMandatoryIeMissing(
				"Missing binary part [binaryDataN2Information] for N2InfoContainer"), nil
		}
		n2Info = binaryN2Info
	}

	var n1Msg []byte
	if hasN1MessageContainer {
		binaryN1Msg, err := util.ReadAndCleanupBinaryTempFile(n1n2MessageTransferRequest.GetBinaryDataN1Message())
		if err != nil {
			ue.ProducerLog.Errorf("read binaryDataN1Message failed: %+v", err)
			return nil, "", utils.ProblemDetailsSystemFailure("could not read binaryDataN1Message"), nil
		}
		if len(binaryN1Msg) == 0 {
			return nil, "", utils.ProblemDetailsMandatoryIeMissing(
				"Missing binary part [binaryDataN1Message] for N1MessageContainer"), nil
		}
		n1Msg = binaryN1Msg
	}

	ue.ProducerLog.Debugf(
		"decoded N1N2 transfer request: hasN1Container=%t hasN2Container=%t n1Len=%d n2Len=%d pduSessionId=%d",
		hasN1MessageContainer,
		hasN2InfoContainer,
		len(n1Msg),
		len(n2Info),
		requestData.GetPduSessionId(),
	)

	if hasN1MessageContainer {
		switch n1MessageContainer.GetN1MessageClass() {
		case models.N1MESSAGECLASS_SM:
			ue.ProducerLog.Debugf("receive N1 SM Message (PDU Session ID: %d)", requestData.GetPduSessionId())
			n1MsgType = nasMessage.PayloadContainerTypeN1SMInfo
			// With SM N2 information, the session is the one it names, looked up below.
			if !hasN2InfoContainer {
				if smContext, ok = ue.SmContextFindByPDUSessionID(requestData.GetPduSessionId()); !ok {
					problemDetails = utils.ProblemDetailsContextNotFound("SM context not found")
					return nil, "", problemDetails, nil
				}
				anType = smContext.AccessType()
			}
		case models.N1MESSAGECLASS_SMS:
			n1MsgType = nasMessage.PayloadContainerTypeSMS
		case models.N1MESSAGECLASS_LPP:
			n1MsgType = nasMessage.PayloadContainerTypeLPP
		case models.N1MESSAGECLASS_UPDP:
			n1MsgType = nasMessage.PayloadContainerTypeUEPolicy
		default:
			// Refused here, before it is sent with no payload container type or stored for a
			// delivery that does not send it.
			ue.ProducerLog.Warnf("N1 message class [%s] is not supported", n1MessageContainer.GetN1MessageClass())
			return nil, "", utils.ProblemDetailsWithCause("Not implemented", http.StatusNotImplemented,
				"N1 message class not supported", utils.CauseNotImplemented), nil
		}
	}

	if hasN2InfoContainer {
		switch n2InfoContainer.GetN2InformationClass() {
		case models.N2INFORMATIONCLASS_SM:
			ue.ProducerLog.Debugf("receive N2 SM Message (PDU Session ID: %d)", requestData.GetPduSessionId())
			// Checked before the transfer is forwarded or queued, since both the forwarding below and
			// gmm's delivery to a paged UE dereference them. smInfo is required for SM-class N2
			// information (TS 29.518 clause 6.1.6.2.15); n2InfoContent when an SMF related IE is
			// transferred, which the N2 binary part is (TS 29.518 clause 6.1.6.2.26); and the S-NSSAI
			// for a PDU Session Resource Setup Request (same clause), whose NGAP item carries it as
			// mandatory (TS 38.413 clause 9.2.1.1).
			smInfo, hasSmInfo := n2InfoContainer.GetSmInfoOk()
			if !hasSmInfo {
				return nil, "", utils.ProblemDetailsMandatoryIeMissing("Missing IE [SmInfo] in N2InfoContainer"), nil
			}
			content, hasContent := smInfo.GetN2InfoContentOk()
			if !hasContent {
				return nil, "", utils.ProblemDetailsMandatoryIeMissing("Missing IE [N2InfoContent] in N2SmInformation"), nil
			}
			// ngapIeType shall be present for SM N2 information (TS 29.518 clause 6.1.6.2.27). Only
			// the types this AMF relays are accepted, before the UE is paged for one it couldn't
			// deliver.
			ngapIeType, hasNgapIeType := content.GetNgapIeTypeOk()
			switch {
			case !hasNgapIeType:
				return nil, "", utils.ProblemDetailsMandatoryIeMissing("Missing IE [NgapIeType] in N2InfoContent"), nil
			case *ngapIeType == models.NGAPIETYPE_PDU_RES_SETUP_REQ:
				if !smInfo.HasSNssai() {
					return nil, "", utils.ProblemDetailsMandatoryIeMissing("Missing IE [SNssai] in N2SmInformation"), nil
				}
			case *ngapIeType == models.NGAPIETYPE_PDU_RES_MOD_REQ, *ngapIeType == models.NGAPIETYPE_PDU_RES_REL_CMD:
			default:
				ue.ProducerLog.Warnf("NGAP IE type [%s] is not supported for SmInfo", *ngapIeType)
				return nil, "", utils.ProblemDetailsWithCause("Not implemented", http.StatusNotImplemented,
					"NGAP IE type not supported", utils.CauseNotImplemented), nil
			}
			// An N1 message sent with SM N2 information is the session's N1 SM container
			// (TS 23.502 clause 4.2.3.3), and goes in the same setup, modify or release item as
			// the session's NAS PDU, so one of another class is refused.
			if hasN1MessageContainer && n1MessageContainer.GetN1MessageClass() != models.N1MESSAGECLASS_SM {
				return nil, "", utils.ProblemDetailsMandatoryIeIncorrect(fmt.Sprintf(
					"N1 message of class %s cannot be sent with SM N2 information",
					n1MessageContainer.GetN1MessageClass())), nil
			}
			// The SM information's PDU session ID is mandatory there and is the one forwarded or
			// stored; the request's is optional (TS 29.518 clauses 6.1.6.2.18 and 6.1.6.2.26). The
			// session is looked up by it, and a request naming another session is refused.
			if requestData.HasPduSessionId() && requestData.GetPduSessionId() != smInfo.GetPduSessionId() {
				return nil, "", utils.ProblemDetailsMandatoryIeIncorrect(fmt.Sprintf(
					"PduSessionId %d in N2SmInformation does not match PduSessionId %d of the request",
					smInfo.GetPduSessionId(), requestData.GetPduSessionId())), nil
			}
			if smContext, ok = ue.SmContextFindByPDUSessionID(smInfo.GetPduSessionId()); !ok {
				problemDetails = utils.ProblemDetailsContextNotFound("SM context not found")
				return nil, "", problemDetails, nil
			}
			anType = smContext.AccessType()
		default:
			ue.ProducerLog.Warnf("N2 Information type [%s] is not supported", n2InfoContainer.GetN2InformationClass())
			problemDetails = utils.ProblemDetailsWithCause("Not implemented", http.StatusNotImplemented, "N2 Information type not supported", utils.CauseNotImplemented)
			return nil, "", problemDetails, nil
		}
	}

	// 409: a N2 PDU Session Resource Modify Request or Release Command for a UE in CM-IDLE is
	// refused with UE_IN_CM_IDLE_STATE (TS 29.518 clause 5.2.2.3.1.2), not stored for delivery:
	// the stored-message delivery forwards setup requests only. Checked before an ongoing paging
	// is preempted below, so a refused request leaves that paging and its T3513 alone.
	// The Ok getters are nil-safe, so an absent N2InfoContainer, SmInfo or N2InfoContent
	// gives an empty NGAP IE type here.
	//
	// connected is decided once, for this check and the branch below: deciding it again could
	// let a connection that dropped in between send a Modify Request or Release Command to the
	// paging queue, which cannot deliver it. If the connection is gone by the time the branch
	// below reads it, the transfer fails there instead.
	connected := ue.HasLiveRanConnection(anType)
	idleSmInfo, _ := n2InfoContainer.GetSmInfoOk()
	idleN2InfoContent, _ := idleSmInfo.GetN2InfoContentOk()
	if idleNgapIeType := idleN2InfoContent.GetNgapIeType(); n2Info != nil && !connected &&
		(idleNgapIeType == models.NGAPIETYPE_PDU_RES_MOD_REQ || idleNgapIeType == models.NGAPIETYPE_PDU_RES_REL_CMD) {
		probDetails := utils.ProblemDetailsWithCause("UE in CM-IDLE state", http.StatusConflict, "UE is in CM-IDLE state", utils.CauseUeInCmIdleState)
		transferErr = models.NewN1N2MessageTransferError(*probDetails)
		return nil, "", nil, transferErr
	}

	onGoing := ue.GetOnGoing(anType)
	// 4xx response cases
	// TODO: Error Status 307, 403 in TS29.518 Table 6.1.3.5.3.1-3
	switch onGoing.Procedure {
	case context.OnGoingProcedurePaging:
		if requestData.GetPpi() == 0 || (onGoing.Ppi != 0 && onGoing.Ppi <= requestData.GetPpi()) {
			probDetails := utils.ProblemDetailsWithCause("Higher priority request ongoing", http.StatusConflict, "Higher priority request is ongoing", utils.CauseHigherPriorityRequestOngoing)
			transferErr = models.NewN1N2MessageTransferError(*probDetails)
			return nil, "", nil, transferErr
		}
		// None runs if T3513 is disabled, or once its last expiry or an earlier preemption has ended the
		// paging. Cleared, so that a retransmission already queued finds it is no longer the UE's T3513.
		if ue.T3513 != nil {
			ue.T3513.Stop()
			ue.T3513 = nil // clear the timer
		}
		callback.SendN1N2TransferFailureNotification(ue, models.N1N2MESSAGETRANSFERCAUSE_UE_NOT_RESPONDING)
	case context.OnGoingProcedureRegistration:
		probDetails := utils.ProblemDetailsWithCause("Registration ongoing", http.StatusConflict, "Registration is ongoing", utils.CauseTemporaryRejectRegistrationOngoing)
		transferErr = models.NewN1N2MessageTransferError(*probDetails)
		return nil, "", nil, transferErr
	case context.OnGoingProcedureN2Handover:
		probDetails := utils.ProblemDetailsWithCause("Handover ongoing", http.StatusConflict, "Handover is ongoing", utils.CauseTemporaryRejectHandoverOngoing)
		transferErr = models.NewN1N2MessageTransferError(*probDetails)
		return nil, "", nil, transferErr
	}

	// UE is CM-Connected
	if connected {
		// One read of the association, used for the whole branch. The guard above tests and
		// discards, so without this the branch below reads ue.RanUe[anType] directly, on an SBI
		// goroutine, while the NGAP side may be releasing the UE.
		//
		// The nil check is not redundant with the guard: the guard's answer is already stale by
		// the time this acts on it, so the read has to be checked on its own terms.
		ranUe := ue.GetRanUe(anType)
		if ranUe == nil {
			ue.ProducerLog.Warnln("UE's RAN connection was released while transferring; cannot transfer")
			problemDetails = utils.ProblemDetailsSystemFailure("UE has no RAN connection")

			return nil, "", problemDetails, nil
		}

		var (
			nasPdu []byte
			err    error
		)
		if n1Msg != nil {
			// An N1 SM message names its session, the SM information's when there is one; a
			// message of another class names none (TS 24.501 clause 8.2.11.2).
			var n1PduSessionID uint8
			if smContext != nil && n1MsgType == nasMessage.PayloadContainerTypeN1SMInfo {
				n1PduSessionID = uint8(smContext.PduSessionID())
			}
			nasPdu, err = gmm_message.BuildDLNASTransport(ue, anType, n1MsgType, n1Msg, n1PduSessionID, nil, nil, 0)
			if err != nil {
				ue.ProducerLog.Errorf("build DL NAS Transport error: %+v", err)
				problemDetails = utils.ProblemDetailsSystemFailure(err.Error())
				return nil, "", problemDetails, nil
			}
			if n2Info == nil {
				ue.ProducerLog.Debugln("forward N1 Message to UE")
				ngap_message.SendDownlinkNasTransport(ranUe, nasPdu, nil)
				n1n2MessageTransferRspData = models.NewN1N2MessageTransferRspData(models.N1N2MESSAGETRANSFERCAUSE_N1_N2_TRANSFER_INITIATED)
				return n1n2MessageTransferRspData, "", nil, nil
			}
		}

		// TODO: only support transfer N2 SM information now
		if n2Info != nil {
			smInfo := n2InfoContainer.GetSmInfo()
			n2InfoContent, _ := smInfo.GetN2InfoContentOk()
			switch n2InfoContent.GetNgapIeType() {
			case models.NGAPIETYPE_PDU_RES_SETUP_REQ:
				ue.ProducerLog.Debugln("AMF Transfer NGAP PDU Session Resource Setup Request from SMF")
				if ranUe.SentInitialContextSetupRequest {
					list := ngapType.PDUSessionResourceSetupListSUReq{}
					sNssai, _ := smInfo.GetSNssaiOk()
					ngap_message.AppendPDUSessionResourceSetupListSUReq(&list, smInfo.GetPduSessionId(), *sNssai, nasPdu, n2Info)
					ngap_message.SendPDUSessionResourceSetupRequest(ranUe, nil, list)
				} else {
					list := ngapType.PDUSessionResourceSetupListCxtReq{}
					sNssai, _ := smInfo.GetSNssaiOk()
					ngap_message.AppendPDUSessionResourceSetupListCxtReq(&list, smInfo.GetPduSessionId(), *sNssai, nasPdu, n2Info)
					ngap_message.SendInitialContextSetupRequest(ue, anType, nil, &list, nil, nil, nil)
					ranUe.SentInitialContextSetupRequest = true
				}
				n1n2MessageTransferRspData = models.NewN1N2MessageTransferRspData(models.N1N2MESSAGETRANSFERCAUSE_N1_N2_TRANSFER_INITIATED)
				// context.StoreContextInDB(ue)
				return n1n2MessageTransferRspData, "", nil, nil
			case models.NGAPIETYPE_PDU_RES_MOD_REQ:
				ue.ProducerLog.Debugln("AMF Transfer NGAP PDU Session Resource Modify Request from SMF")
				list := ngapType.PDUSessionResourceModifyListModReq{}
				ngap_message.AppendPDUSessionResourceModifyListModReq(&list, smInfo.GetPduSessionId(), nasPdu, n2Info)
				ngap_message.SendPDUSessionResourceModifyRequest(ranUe, list)
				n1n2MessageTransferRspData = models.NewN1N2MessageTransferRspData(models.N1N2MESSAGETRANSFERCAUSE_N1_N2_TRANSFER_INITIATED)
				// context.StoreContextInDB(ue)
				return n1n2MessageTransferRspData, "", nil, nil
			case models.NGAPIETYPE_PDU_RES_REL_CMD:
				ue.ProducerLog.Debugln("AMF Transfer NGAP PDU Session Resource Release Command from SMF")
				list := ngapType.PDUSessionResourceToReleaseListRelCmd{}
				ngap_message.AppendPDUSessionResourceToReleaseListRelCmd(&list, smInfo.GetPduSessionId(), n2Info)
				ngap_message.SendPDUSessionResourceReleaseCommand(ranUe, nasPdu, list)
				n1n2MessageTransferRspData = models.NewN1N2MessageTransferRspData(models.N1N2MESSAGETRANSFERCAUSE_N1_N2_TRANSFER_INITIATED)
				// context.StoreContextInDB(ue)
				return n1n2MessageTransferRspData, "", nil, nil
			default:
				ue.ProducerLog.Errorf("NGAP IE Type[%s] is not supported for SmInfo", n2InfoContent.NgapIeType)
				problemDetails = utils.ProblemDetailsUnspecified()
				return nil, "", problemDetails, nil
			}
		}
	}

	// UE is CM-IDLE

	// 504: the UE in MICO mode or the UE is only registered over Non-3GPP access and its state is CM-IDLE
	if !ue.State[models.ACCESSTYPE__3_GPP_ACCESS].Is(context.Registered) {
		probDetails := utils.ProblemDetailsWithCause("UE not reachable", http.StatusGatewayTimeout, "UE is not reachable", utils.CauseUeNotReachable)
		transferErr = models.NewN1N2MessageTransferError(*probDetails)
		return nil, "", nil, transferErr
	}

	n1n2MessageTransferRspData = models.NewN1N2MessageTransferRspDataWithDefaults()

	var pagingPriority *ngapType.PagingPriority

	var n1n2MessageID int64
	if n1n2MessageIDTmp, err := ue.N1N2MessageIDGenerator.Allocate(); err != nil {
		ue.ProducerLog.Errorf("allocate n1n2MessageID error: %+v", err)
		problemDetails = utils.ProblemDetailsSystemFailure(err.Error())
		return n1n2MessageTransferRspData, locationHeader, problemDetails, transferErr
	} else {
		n1n2MessageID = n1n2MessageIDTmp
	}
	locationHeader = context.AMF_Self().GetIPv4Uri() + reqUri + "/" + strconv.Itoa(int(n1n2MessageID))

	// Case A (UE is CM-IDLE in 3GPP access and the associated access type is 3GPP access)
	// in subclause 5.2.2.3.1.2 of TS29518
	if anType == models.ACCESSTYPE__3_GPP_ACCESS {
		if requestData.GetSkipInd() && n2Info == nil {
			n1n2MessageTransferRspData.SetCause(models.N1N2MESSAGETRANSFERCAUSE_N1_MSG_NOT_TRANSFERRED)
		} else {
			n1n2MessageTransferRspData.SetCause(models.N1N2MESSAGETRANSFERCAUSE_ATTEMPTING_TO_REACH_UE)
			message := context.N1N2Message{
				Request:     queuedTransferRequest(requestData),
				Status:      n1n2MessageTransferRspData.GetCause(),
				ResourceUri: locationHeader,
				N1Msg:       n1Msg,
				N2Info:      n2Info,
			}
			ue.N1N2Message = &message
			ue.SetOnGoing(anType, &context.OnGoingProcedureWithPrio{
				Procedure: context.OnGoingProcedurePaging,
				Ppi:       requestData.GetPpi(),
			})

			if onGoing.Ppi != 0 {
				pagingPriority = new(ngapType.PagingPriority)
				pagingPriority.Value = aper.Enumerated(onGoing.Ppi)
			}
			pkg, err := ngap_message.BuildPaging(ue, pagingPriority, false)
			if err != nil {
				logger.NgapLog.Errorf("build paging failed: %s", err.Error())
				// paging was never sent, so no T3513 will fire to clear the
				// transient state set above; reset it so the UE is not left
				// stuck in an OnGoingProcedurePaging conflict.
				ue.N1N2Message = nil
				ue.SetOnGoing(anType, &context.OnGoingProcedureWithPrio{
					Procedure: context.OnGoingProcedureNothing,
				})
				problemDetails = utils.ProblemDetailsSystemFailure(err.Error())
				return nil, "", problemDetails, nil
			}
			ngap_message.SendPaging(ue, pkg)
		}
		// TODO: WAITING_FOR_ASYNCHRONOUS_TRANSFER
		return n1n2MessageTransferRspData, locationHeader, nil, nil
	} else {
		// Case B (UE is CM-IDLE in Non-3GPP access but CM-CONNECTED in 3GPP access and the associated
		// access type is Non-3GPP access)in subclause 5.2.2.3.1.2 of TS29518
		if ue.HasLiveRanConnection(models.ACCESSTYPE__3_GPP_ACCESS) {
			// One read of the association, used for the whole branch: the guard above is
			// already stale by the time this acts on it, since the NGAP reader can release
			// the 3GPP RanUe concurrently with this SBI goroutine.
			ranUe := ue.GetRanUe(models.ACCESSTYPE__3_GPP_ACCESS)
			if ranUe == nil {
				ue.ProducerLog.Warnln("UE's 3GPP RAN connection was released while transferring; cannot transfer")
				problemDetails = utils.ProblemDetailsSystemFailure("UE has no RAN connection")

				return nil, "", problemDetails, nil
			}

			if n2Info == nil {
				n1n2MessageTransferRspData.SetCause(models.N1N2MESSAGETRANSFERCAUSE_N1_N2_TRANSFER_INITIATED)
				gmm_message.SendDLNASTransport(ranUe, models.ACCESSTYPE__3_GPP_ACCESS,
					nasMessage.PayloadContainerTypeN1SMInfo, n1Msg, requestData.GetPduSessionId(), 0, nil, 0)
			} else {
				n1n2MessageTransferRspData.SetCause(models.N1N2MESSAGETRANSFERCAUSE_ATTEMPTING_TO_REACH_UE)
				message := context.N1N2Message{
					Request:     queuedTransferRequest(requestData),
					Status:      n1n2MessageTransferRspData.GetCause(),
					ResourceUri: locationHeader,
					N1Msg:       n1Msg,
					N2Info:      n2Info,
				}
				ue.N1N2Message = &message
				nasMsg, err := gmm_message.BuildNotification(ue, models.ACCESSTYPE_NON_3_GPP_ACCESS)
				if err != nil {
					logger.GmmLog.Errorf("build notification failed: %s", err.Error())
					// notification was never sent; clear the transient state and
					// surface the failure instead of replying 202 Accepted.
					ue.N1N2Message = nil
					problemDetails = utils.ProblemDetailsSystemFailure(err.Error())
					return nil, "", problemDetails, nil
				}
				gmm_message.SendNotification(ranUe, nasMsg)
			}
			return n1n2MessageTransferRspData, locationHeader, nil, nil
		} else {
			// Case C ( UE is CM-IDLE in both Non-3GPP access and 3GPP access and the associated access ype is Non-3GPP access)
			// in subclause 5.2.2.3.1.2 of TS29518
			n1n2MessageTransferRspData.SetCause(models.N1N2MESSAGETRANSFERCAUSE_ATTEMPTING_TO_REACH_UE)
			message := context.N1N2Message{
				Request:     queuedTransferRequest(requestData),
				Status:      n1n2MessageTransferRspData.GetCause(),
				ResourceUri: locationHeader,
				N1Msg:       n1Msg,
				N2Info:      n2Info,
			}
			ue.N1N2Message = &message

			ue.SetOnGoing(anType, &context.OnGoingProcedureWithPrio{
				Procedure: context.OnGoingProcedurePaging,
				Ppi:       requestData.GetPpi(),
			})
			if onGoing.Ppi != 0 {
				pagingPriority = new(ngapType.PagingPriority)
				pagingPriority.Value = aper.Enumerated(onGoing.Ppi)
			}
			pkg, err := ngap_message.BuildPaging(ue, pagingPriority, true)
			if err != nil {
				logger.NgapLog.Errorf("build paging failed: %s", err.Error())
				// paging was never sent, so no T3513 will fire to clear the
				// transient state set above; reset it so the UE is not left
				// stuck in an OnGoingProcedurePaging conflict.
				ue.N1N2Message = nil
				ue.SetOnGoing(anType, &context.OnGoingProcedureWithPrio{
					Procedure: context.OnGoingProcedureNothing,
				})
				problemDetails = utils.ProblemDetailsSystemFailure(err.Error())
				return nil, "", problemDetails, nil
			}
			ngap_message.SendPaging(ue, pkg)
			return n1n2MessageTransferRspData, locationHeader, nil, nil
		}
	}
}

func HandleN1N2MessageTransferStatusRequest(request *httpwrapper.Request) *httpwrapper.Response {
	logger.CommLog.Infoln("handle N1N2Message Transfer Status Request")

	ueContextID := request.Params["ueContextId"]
	reqUri := request.Params["reqUri"]

	amfSelf := context.AMF_Self()

	ue, ok := amfSelf.AmfUeFindByUeContextID(ueContextID)
	if !ok {
		problemDetails := utils.ProblemDetailsContextNotFound("UE context not found")
		return httpwrapper.NewResponse(int(problemDetails.GetStatus()), nil, problemDetails)
	}

	sbiMsg := context.SbiMsg{
		UeContextId: ueContextID,
		ReqUri:      reqUri,
		Msg:         nil,
		Result:      make(chan context.SbiResponseMsg, 10),
	}
	msg := ue.DispatchSbiMsg(ProducerHandler, sbiMsg)

	var n1n2MessageRspData *models.N1N2MessageTransferCause
	if msg.RespData != nil {
		n1n2MessageRspData = msg.RespData.(*models.N1N2MessageTransferCause)
	}

	// status, problemDetails := N1N2MessageTransferStatusProcedure(ueContextID, reqUri)
	if msg.ProblemDetails != nil {
		return httpwrapper.NewResponse(int(msg.ProblemDetails.(*models.ProblemDetails).GetStatus()), nil, msg.ProblemDetails.(*models.ProblemDetails))
	} else {
		return httpwrapper.NewResponse(http.StatusOK, nil, n1n2MessageRspData)
	}
}

func N1N2MessageTransferStatusProcedure(ueContextID string, reqUri string) (models.N1N2MessageTransferCause,
	*models.ProblemDetails,
) {
	amfSelf := context.AMF_Self()

	ue, ok := amfSelf.AmfUeFindByUeContextID(ueContextID)
	if !ok {
		problemDetails := utils.ProblemDetailsContextNotFound("UE context not found")
		return "", problemDetails
	}

	resourceUri := amfSelf.GetIPv4Uri() + reqUri
	n1n2Message := ue.N1N2Message
	if n1n2Message == nil || n1n2Message.ResourceUri != resourceUri {
		problemDetails := utils.ProblemDetailsContextNotFound("N1N2 message context not found")
		return "", problemDetails
	}

	// Kept only to tell its sender of its failure. Status still says how the transfer was answered,
	// which decides whether the sender is told at all.
	if n1n2Message.FailureCause != "" {
		return n1n2Message.FailureCause, nil
	}
	return n1n2Message.Status, nil
}

// TS 29.518 5.2.2.3.3
func HandleN1N2MessageSubscirbeRequest(request *httpwrapper.Request) *httpwrapper.Response {
	ueN1N2InfoSubscriptionCreateData := request.Body.(models.UeN1N2InfoSubscriptionCreateData)
	ueContextID := request.Params["ueContextId"]

	amfSelf := context.AMF_Self()

	ue, ok := amfSelf.AmfUeFindByUeContextID(ueContextID)
	if !ok {
		problemDetails := utils.ProblemDetailsContextNotFound("UE context not found")
		return httpwrapper.NewResponse(int(problemDetails.GetStatus()), nil, problemDetails)
	}

	sbiMsg := context.SbiMsg{
		UeContextId: ueContextID,
		ReqUri:      "",
		Msg:         ueN1N2InfoSubscriptionCreateData,
		Result:      make(chan context.SbiResponseMsg, 10),
	}
	msg := ue.DispatchSbiMsg(ProducerHandler, sbiMsg)

	var n1n2MessageRspData *models.UeN1N2InfoSubscriptionCreatedData
	if msg.RespData != nil {
		n1n2MessageRspData = msg.RespData.(*models.UeN1N2InfoSubscriptionCreatedData)
	}
	// ueN1N2InfoSubscriptionCreatedData, problemDetails := N1N2MessageSubscribeProcedure(ueContextID, ueN1N2InfoSubscriptionCreateData)
	if msg.ProblemDetails != nil {
		return httpwrapper.NewResponse(int(msg.ProblemDetails.(*models.ProblemDetails).GetStatus()), nil, msg.ProblemDetails.(*models.ProblemDetails))
	} else {
		return httpwrapper.NewResponse(http.StatusCreated, nil, n1n2MessageRspData)
	}
}

func N1N2MessageSubscribeProcedure(ueContextID string,
	ueN1N2InfoSubscriptionCreateData models.UeN1N2InfoSubscriptionCreateData) (
	*models.UeN1N2InfoSubscriptionCreatedData, *models.ProblemDetails,
) {
	amfSelf := context.AMF_Self()

	ue, ok := amfSelf.AmfUeFindByUeContextID(ueContextID)
	if !ok {
		problemDetails := utils.ProblemDetailsContextNotFound("UE context not found")
		return nil, problemDetails
	}

	ueN1N2InfoSubscriptionCreatedData := models.NewUeN1N2InfoSubscriptionCreatedDataWithDefaults()

	if newSubscriptionID, err := ue.N1N2MessageSubscribeIDGenerator.Allocate(); err != nil {
		logger.CommLog.Errorf("create subscriptionID Error: %+v", err)
		problemDetails := utils.ProblemDetailsSystemFailure(err.Error())
		return nil, problemDetails
	} else {
		ueN1N2InfoSubscriptionCreatedData.SetN1n2NotifySubscriptionId(strconv.Itoa(int(newSubscriptionID)))
		ue.N1N2MessageSubscription.Store(newSubscriptionID, ueN1N2InfoSubscriptionCreateData)
	}
	return ueN1N2InfoSubscriptionCreatedData, nil
}

func HandleN1N2MessageUnSubscribeRequest(request *httpwrapper.Request) *httpwrapper.Response {
	logger.CommLog.Infoln("handle N1N2Message Unsubscribe Request")

	ueContextID := request.Params["ueContextId"]
	subscriptionID := request.Params["subscriptionId"]

	problemDetails := N1N2MessageUnSubscribeProcedure(ueContextID, subscriptionID)
	if problemDetails != nil {
		return httpwrapper.NewResponse(int(problemDetails.GetStatus()), nil, problemDetails)
	} else {
		return httpwrapper.NewResponse(http.StatusNoContent, nil, nil)
	}
}

func N1N2MessageUnSubscribeProcedure(ueContextID string, subscriptionID string) *models.ProblemDetails {
	amfSelf := context.AMF_Self()

	ue, ok := amfSelf.AmfUeFindByUeContextID(ueContextID)
	if !ok {
		problemDetails := utils.ProblemDetailsContextNotFound("UE context not found")
		return problemDetails
	}

	ue.N1N2MessageSubscription.Delete(subscriptionID)
	return nil
}
