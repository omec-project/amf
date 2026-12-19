// SPDX-FileCopyrightText: 2021 Open Networking Foundation <info@opennetworking.org>
// Copyright 2019 free5GC.org
//
// SPDX-License-Identifier: Apache-2.0
//

package producer

import (
	ctxt "context"
	"io"
	"net/http"
	"os"
	"strings"

	"github.com/omec-project/amf/consumer"
	"github.com/omec-project/amf/context"
	"github.com/omec-project/amf/logger"
	"github.com/omec-project/openapi/v2/models"
	"github.com/omec-project/openapi/v2/utils"
	"github.com/omec-project/util/httpwrapper"
)

// n2InformationContentID is the Content-ID that openapi.MultipartEncode gives the N2 part of a
// UE context transfer response: the model fixes it to the field name. The JSON's contentId must
// carry that value (TS 29.571 clause 5.4.4.14).
const n2InformationContentID = "binaryDataN2Information"

func createTempBinaryFile(data []byte) (*os.File, error) {
	tmpFile, err := os.CreateTemp("", "prefix")
	if err != nil {
		return nil, err
	}
	if _, err = tmpFile.Write(data); err != nil {
		tmpFile.Close()
		os.Remove(tmpFile.Name())
		return nil, err
	}
	if _, err = tmpFile.Seek(0, io.SeekStart); err != nil {
		tmpFile.Close()
		os.Remove(tmpFile.Name())
		return nil, err
	}
	return tmpFile, nil
}

func UeContextHandler(ctx ctxt.Context, s1, s2 string, msg any) (any, string, any, any) {
	switch msg := msg.(type) {
	case models.CreateUEContextRequest:
		r1, r2 := createUEContextProcedure(s1, msg)
		return anyOrNil(r1), "", nil, anyOrNil(r2)
	case models.UEContextRelease:
		r1 := releaseUEContextProcedure(s1, msg)
		return nil, "", anyOrNil(r1), nil
	case models.UEContextTransferRequest:
		r1, r2 := ueContextTransferProcedure(s1, msg)
		return anyOrNil(r1), "", anyOrNil(r2), nil
	case models.AssignEbiData:
		r1, r3 := assignEbiDataProcedure(s1, msg)
		return anyOrNil(r1), "", anyOrNil(r3), nil
	case models.UeRegStatusUpdateReqData:
		r1, r2 := registrationStatusUpdateProcedure(ctx, s1, msg)
		return anyOrNil(r1), "", anyOrNil(r2), nil
	}

	return nil, "", nil, nil
}

// TS 29.518 5.2.2.2.3
func HandleCreateUEContextRequest(request *httpwrapper.Request) *httpwrapper.Response {
	logger.CommLog.Infof("Handle Create UE Context Request")

	createUeContextRequest := request.Body.(models.CreateUEContextRequest)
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
		Msg:         createUeContextRequest,
		Result:      make(chan context.SbiResponseMsg, 10),
	}
	var createUeContextRspData *models.CreateUEContext201Response
	var ueContextCreateErr *models.UeContextCreateError
	msg := ue.DispatchSbiMsg(UeContextHandler, sbiMsg)
	// The procedure reports its failures as a UeContextCreateError; a problem comes only
	// from the dispatch itself, when the UE was removed before the request was handled.
	if msg.ProblemDetails != nil {
		problemDetails := msg.ProblemDetails.(*models.ProblemDetails)
		return httpwrapper.NewResponse(int(problemDetails.GetStatus()), nil, problemDetails)
	}
	if msg.RespData != nil {
		createUeContextRspData = msg.RespData.(*models.CreateUEContext201Response)
	}
	if msg.TransferErr != nil {
		ueContextCreateErr = msg.TransferErr.(*models.UeContextCreateError)
	}
	// createUeContextResponse, ueContextCreateError := createUEContextProcedure(ueContextID, createUeContextRequest)
	if ueContextCreateErr != nil {
		createErrProblem, _ := ueContextCreateErr.GetErrorOk()
		return httpwrapper.NewResponse(int(createErrProblem.GetStatus()), nil, ueContextCreateErr)
	} else {
		return httpwrapper.NewResponse(http.StatusCreated, nil, createUeContextRspData)
	}
}

func createUEContextProcedure(ueContextID string, createUeContextRequest models.CreateUEContextRequest) (
	*models.CreateUEContext201Response, *models.UeContextCreateError,
) {
	amfSelf := context.AMF_Self()
	ueContextCreateData, ok := createUeContextRequest.GetJsonDataOk()

	if !ok {
		problemDetails := utils.ProblemDetailsWithCause("Handover failure", http.StatusForbidden, "Failed to get JSON data", utils.CauseHandoverFailure)
		ueContextCreateError := models.NewUeContextCreateError(*problemDetails)
		return nil, ueContextCreateError
	}
	// The target RAN is mandatory (TS 29.518 clause 6.1.6.2.44) but nullable in the model. It is
	// checked before NewAmfUe publishes the context, so a handover with no target fails instead
	// of answering 201. The RAN itself is not looked up until the forwarding below is implemented.
	targetId, _ := ueContextCreateData.GetTargetIdOk()
	if targetRanNodeId, _ := targetId.GetRanNodeIdOk(); targetRanNodeId == nil {
		problemDetails := utils.ProblemDetailsWithCause("Handover failure", http.StatusForbidden,
			"Missing IE [RanNodeId] in TargetId", utils.CauseHandoverFailure)
		return nil, models.NewUeContextCreateError(*problemDetails)
	}

	// create the UE context in target amf
	ue := amfSelf.NewAmfUe(ueContextID)
	// TODO: forward ueContextCreateData.SourceToTargetData to the target RAN named by
	// TargetId (inter-AMF N2 handover completion, TS 23.502 4.9.1.2.2); not implemented.
	ue.HandoverNotifyUri = ueContextCreateData.GetN2NotifyUri()

	targetTai, _ := targetId.GetTaiOk()
	supportedTAI := context.NewSupportedTAI()
	supportedTAI.Tai.SetTac(targetTai.GetTac())
	supportedTAI.Tai.SetPlmnId(targetTai.GetPlmnId())
	ueContextModel, _ := ueContextCreateData.GetUeContextOk()
	ue.UnauthenticatedSupi = ueContextModel.GetSupiUnauthInd()
	// should be smInfo list

	//for _, smInfo := range ueContextCreateData.PduSessionList {
	//if smInfo.N2InfoContent.NgapIeType == "NGAPIETYPE_HANDOVER_REQUIRED" {
	// ue.N1N2Message[amfSelf.Uri].Request.JsonData.N2InfoContainer.SmInfo = &smInfo
	//}
	//}

	ue.RoutingIndicator = ueContextModel.GetRoutingIndicator()

	// optional
	ue.UdmGroupId = ueContextModel.GetUdmGroupId()
	ue.AusfGroupId = ueContextModel.GetAusfGroupId()
	// ueContextCreateData.UeContext.HpcfId
	// RestrictedRatList contains RAT types the UE cannot use, so it must
	// not be copied into ue.RatType (semantically inverted, and indexing
	// [0] can panic on an empty list — minItem = -1 per spec). RatType is
	// set from the access type during HandleRegistrationRequest
	// (gmm/handler.go) and upgraded for NTN cells based on RATInformation
	// from NGSetup.
	// ueContextCreateData.UeContext.ForbiddenAreaList
	// ueContextCreateData.UeContext.ServiceAreaRestriction
	// ueContextCreateData.UeContext.RestrictedCoreNwTypeList

	// it's not in 5.2.2.1.1 step 2a, so don't support
	// ue.Gpsi = ueContextCreateData.UeContext.GpsiList
	// ue.Pei = ueContextCreateData.UeContext.Pei
	// ueContextCreateData.UeContext.GroupList
	// ueContextCreateData.UeContext.DrxParameter
	// ueContextCreateData.UeContext.SubRfsp
	// ueContextCreateData.UeContext.UsedRfsp
	// ue.UEAMBR = ueContextCreateData.UeContext.SubUeAmbr
	// ueContextCreateData.UeContext.SmsSupport
	// ueContextCreateData.UeContext.SmsfId
	// ueContextCreateData.UeContext.SeafData
	// ueContextCreateData.UeContext.Var5gMmCapability
	// ueContextCreateData.UeContext.PcfId
	// ueContextCreateData.UeContext.PcfAmPolicyUri
	// ueContextCreateData.UeContext.AmPolicyReqTriggerList
	// ueContextCreateData.UeContext.EventSubscriptionList
	// ueContextCreateData.UeContext.MmContextList
	// ue.CurPduSession.PduSessionId = ueContextCreateData.UeContext.SessionContextList.
	// ue.TraceData = ueContextCreateData.UeContext.TraceData
	createUeContextResponse := models.NewCreateUEContext201Response()
	// UeContext stays a literal: NewUeContext sets default indicators, and Supi is
	// copied as a pointer that may be nil.
	supi, _ := ueContextModel.GetSupiOk()
	ueContextCreatedData := models.NewUeContextCreatedData(models.UeContext{
		Supi: supi,
	}, models.N2InfoContent{}, ueContextCreateData.GetPduSessionList())
	ueContextCreatedData.SetPcfReselectedInd(false)
	createUeContextResponse.SetJsonData(*ueContextCreatedData)

	// TODO: When  Target AMF selects a nw PCF for AM policy, set the flag to true.

	//response.UeContext = ueContextCreateData.UeContext
	//response.TargetToSourceData = ue.N1N2Message[amfSelf.Uri].Request.JsonData.N2InfoContainer.SmInfo.N2InfoContent
	//response.PduSessionList = ueContextCreateData.PduSessionList
	//response.PcfReselectedInd = false // TODO:When  Target AMF selects a nw PCF for AM policy, set the flag to true.
	//

	// return httpwrapper.NewResponse(http.StatusCreated, nil, createUeContextResponse)
	return createUeContextResponse, nil
}

// TS 29.518 5.2.2.2.4
func HandleReleaseUEContextRequest(request *httpwrapper.Request) *httpwrapper.Response {
	logger.CommLog.Info("Handle Release UE Context Request")

	ueContextRelease := request.Body.(models.UEContextRelease)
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
		Msg:         ueContextRelease,
		Result:      make(chan context.SbiResponseMsg, 10),
	}
	msg := ue.DispatchSbiMsg(UeContextHandler, sbiMsg)

	// problemDetails := releaseUEContextProcedure(ueContextID, ueContextRelease)
	if msg.ProblemDetails != nil {
		return httpwrapper.NewResponse(int(msg.ProblemDetails.(*models.ProblemDetails).GetStatus()), nil, msg.ProblemDetails.(*models.ProblemDetails))
	} else {
		return httpwrapper.NewResponse(http.StatusNoContent, nil, nil)
	}
}

func releaseUEContextProcedure(ueContextID string, ueContextRelease models.UEContextRelease) *models.ProblemDetails {
	amfSelf := context.AMF_Self()

	// TODO: UE is emergency registered and the SUPI is not authenticated
	if ueContextRelease.GetSupi() != "" {
		logger.GmmLog.Warnf("Emergency registered UE is not supported.")
		problemDetails := utils.ProblemDetailsUnspecified()
		return problemDetails
	}

	ngapCause, ok := ueContextRelease.GetNgapCauseOk()
	if !ok {
		problemDetails := utils.ProblemDetailsMandatoryIeMissing("NgapCause is missing")
		return problemDetails
	}

	logger.CommLog.Debugf("Release UE Context NGAP cause: %+v", ngapCause)

	if ue, ok := amfSelf.AmfUeFindByUeContextID(ueContextID); ok {
		// Remove() deletes the whole UE regardless of access; publish the Del first or a
		// resolved-SUPI subscriber is left stale in Kafka.
		ue.PublishUeCtxtInfoOnRemoval(ue.AccessTypeForRemoval())
		ue.Remove()
	} else {
		problemDetails := utils.ProblemDetailsContextNotFound("UE context not found")
		return problemDetails
	}

	return nil
}

// TS 29.518 5.2.2.2.1
func HandleUEContextTransferRequest(request *httpwrapper.Request) *httpwrapper.Response {
	logger.CommLog.Info("Handle UE Context Transfer Request")

	ueContextTransferRequest := request.Body.(models.UEContextTransferRequest)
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
		Msg:         ueContextTransferRequest,
		Result:      make(chan context.SbiResponseMsg, 10),
	}
	var ueContextTransferResponse *models.UEContextTransfer200Response
	msg := ue.DispatchSbiMsg(UeContextHandler, sbiMsg)
	if msg.RespData != nil {
		ueContextTransferResponse = msg.RespData.(*models.UEContextTransfer200Response)
	}

	// ueContextTransferResponse, problemDetails := ueContextTransferProcedure(ueContextID, ueContextTransferRequest)
	if msg.ProblemDetails != nil {
		return httpwrapper.NewResponse(int(msg.ProblemDetails.(*models.ProblemDetails).GetStatus()), nil, msg.ProblemDetails.(*models.ProblemDetails))
	} else {
		return httpwrapper.NewResponse(http.StatusOK, nil, ueContextTransferResponse)
	}
}

func ueContextTransferProcedure(ueContextID string, ueContextTransferRequest models.UEContextTransferRequest) (
	*models.UEContextTransfer200Response, *models.ProblemDetails,
) {
	amfSelf := context.AMF_Self()

	if !ueContextTransferRequest.HasJsonData() {
		problemDetails := utils.ProblemDetailsMandatoryIeMissing("JsonData is missing")
		return nil, problemDetails
	}

	ueContextTransferReqData := ueContextTransferRequest.GetJsonData()

	if ueContextTransferReqData.GetAccessType() == "" || ueContextTransferReqData.GetReason() == "" {
		problemDetails := utils.ProblemDetailsMandatoryIeMissing("AccessType or Reason is missing")
		return nil, problemDetails
	}

	ue, ok := amfSelf.AmfUeFindByUeContextID(ueContextID)
	if !ok {
		problemDetails := utils.ProblemDetailsContextNotFound("UE context not found")
		return nil, problemDetails
	}

	ueContextTransferResponse := models.NewUEContextTransfer200Response()
	ueContextTransferResponse.SetJsonData(models.UeContextTransferRspData{})
	ueContextTransferRspData, _ := ueContextTransferResponse.GetJsonDataOk()

	//if ue.GetAnType() != UeContextTransferReqData.AccessType {
	//for _, tai := range ue.RegistrationArea[ue.GetAnType()] {
	//if UeContextTransferReqData.PlmnId == tai.PlmnId {
	// TODO : generate N2 signalling
	//}
	//}
	//}

	switch ueContextTransferReqData.GetReason() {
	case models.TRANSFERREASON_INIT_REG:
		// TODO: check integrity of the registration request included in ueContextTransferRequest
		// TODO: handle condition of TS 29.518 5.2.2.2.1.1 step 2a case b
		ueContextTransferRspData.SetUeContext(buildUEContextModel(ue))
	case models.TRANSFERREASON_MOBI_REG:
		// TODO: check integrity of the registration request included in ueContextTransferRequest
		ueContextTransferRspData.SetUeContext(buildUEContextModel(ue))

		rspUeContext, _ := ueContextTransferRspData.GetUeContextOk()
		ue.SmContextList.Range(func(key, value any) bool {
			smContext := value.(*context.SmContext)
			snssai := smContext.Snssai()
			pduSessionContext := models.PduSessionContext{
				PduSessionId: smContext.PduSessionID(),
				SmContextRef: smContext.SmContextRef(),
				SNssai:       snssai,
				Dnn:          smContext.Dnn(),
				AccessType:   smContext.AccessType(),
			}
			pduSessionContext.SetHsmfId(smContext.HSmfID())
			pduSessionContext.SetVsmfId(smContext.VSmfID())
			pduSessionContext.SetNsInstance(smContext.NsInstance())
			rspUeContext.SetSessionContextList(append(rspUeContext.GetSessionContextList(), pduSessionContext))
			return true
		})

		n2InfoContent := models.NewN2InfoContent(*models.NewRefToBinaryData(n2InformationContentID))
		n2InfoContent.SetNgapMessageType(0)
		n2InfoContent.SetNgapIeType(models.NGAPIETYPE_UE_RADIO_CAPABILITY)
		ueContextTransferRspData.SetUeRadioCapability(*n2InfoContent)
		tmpFile, err := createTempBinaryFile([]byte(ue.UeRadioCapability))
		if err != nil {
			logger.ProducerLog.Errorf("create binaryDataN2Information failed: %+v", err)
			problemDetails := utils.ProblemDetailsSystemFailure(err.Error())
			return nil, problemDetails
		}
		ueContextTransferResponse.SetBinaryDataN2Information(tmpFile)
	case models.TRANSFERREASON_MOBI_REG_UE_VALIDATED:
		ueContextTransferRspData.SetUeContext(buildUEContextModel(ue))

		rspUeContext, _ := ueContextTransferRspData.GetUeContextOk()
		ue.SmContextList.Range(func(key, value any) bool {
			smContext := value.(*context.SmContext)
			snssai := smContext.Snssai()
			pduSessionContext := models.PduSessionContext{
				PduSessionId: smContext.PduSessionID(),
				SmContextRef: smContext.SmContextRef(),
				SNssai:       snssai,
				Dnn:          smContext.Dnn(),
				AccessType:   smContext.AccessType(),
			}
			pduSessionContext.SetHsmfId(smContext.HSmfID())
			pduSessionContext.SetVsmfId(smContext.VSmfID())
			pduSessionContext.SetNsInstance(smContext.NsInstance())
			rspUeContext.SetSessionContextList(append(rspUeContext.GetSessionContextList(), pduSessionContext))
			return true
		})

		ueRadioCapability := models.NewN2InfoContent(*models.NewRefToBinaryData(n2InformationContentID))
		ueRadioCapability.SetNgapMessageType(0)
		ueRadioCapability.SetNgapIeType(models.NGAPIETYPE_UE_RADIO_CAPABILITY)
		ueContextTransferRspData.SetUeRadioCapability(*ueRadioCapability)
		tmpFile, err := createTempBinaryFile([]byte(ue.UeRadioCapability))
		if err != nil {
			logger.ProducerLog.Errorf("create binaryDataN2Information failed: %+v", err)
			problemDetails := utils.ProblemDetailsSystemFailure(err.Error())
			return nil, problemDetails
		}
		ueContextTransferResponse.SetBinaryDataN2Information(tmpFile)
	default:
		logger.ProducerLog.Warnf("Invalid Transfer Reason: %+v", ueContextTransferReqData.GetReason())
		problemDetails := utils.ProblemDetailsWithInvalidParams(
			"Mandatory IE incorrect",
			http.StatusForbidden,
			"Invalid transfer reason",
			[]models.InvalidParam{*models.NewInvalidParam("reason")},
		)
		problemDetails.SetCause(utils.CauseMandatoryIeIncorrect)
		return nil, problemDetails
	}
	return ueContextTransferResponse, nil
}

func buildUEContextModel(ue *context.AmfUe) models.UeContext {
	ueContext := models.NewUeContext()
	ueContext.SetSupi(ue.GetSupi())
	ueContext.SetSupiUnauthInd(ue.UnauthenticatedSupi)

	if gpsi := ue.GetGpsi(); gpsi != "" {
		ueContext.SetGpsiList(append(ueContext.GetGpsiList(), gpsi))
	}

	if pei := ue.GetPei(); pei != "" {
		ueContext.SetPei(pei)
	}

	if ue.UdmGroupId != "" {
		ueContext.SetUdmGroupId(ue.UdmGroupId)
	}

	if ue.AusfGroupId != "" {
		ueContext.SetAusfGroupId(ue.AusfGroupId)
	}

	if ue.RoutingIndicator != "" {
		ueContext.SetRoutingIndicator(ue.RoutingIndicator)
	}

	if ue.AccessAndMobilitySubscriptionData != nil {
		if subscribedUeAmbr, ok := ue.AccessAndMobilitySubscriptionData.GetSubscribedUeAmbrOk(); ok {
			ueContext.SetSubUeAmbr(*models.NewAmbr(subscribedUeAmbr.GetUplink(), subscribedUeAmbr.GetDownlink()))
		}
		if rfspIndex, ok := ue.AccessAndMobilitySubscriptionData.GetRfspIndexOk(); ok && rfspIndex != nil && *rfspIndex != 0 {
			ueContext.SetSubRfsp(*rfspIndex)
		}
	}

	if ue.PcfId != "" {
		ueContext.SetPcfId(ue.PcfId)
	}

	if ue.AmPolicyUri != "" {
		ueContext.SetPcfAmPolicyUri(ue.AmPolicyUri)
	}

	if ue.AmPolicyAssociation != nil {
		if triggers := ue.AmPolicyAssociation.GetTriggers(); len(triggers) > 0 {
			ueContext.SetAmPolicyReqTriggerList(buildAmPolicyReqTriggers(triggers))
		}
	}

	for _, eventSub := range ue.GetEventSubscriptions() {
		if eventSub.EventSubscription != nil {
			ueContext.SetEventSubscriptionList(append(ueContext.GetEventSubscriptionList(), *eventSub.EventSubscription))
		}
	}

	if ue.TraceData != nil {
		ueContext.SetTraceData(*ue.TraceData)
	}
	return *ueContext
}

func buildAmPolicyReqTriggers(triggers []models.RequestTrigger) (amPolicyReqTriggers []models.PolicyReqTrigger) {
	for _, trigger := range triggers {
		switch trigger {
		case models.REQUESTTRIGGER_LOC_CH:
			amPolicyReqTriggers = append(amPolicyReqTriggers, models.POLICYREQTRIGGER_LOCATION_CHANGE)
		case models.REQUESTTRIGGER_PRA_CH:
			amPolicyReqTriggers = append(amPolicyReqTriggers, models.POLICYREQTRIGGER_PRA_CHANGE)
			// SERV_AREA_CH and RFSP_CH have no PolicyReqTrigger counterpart in the openapi models
			// in use (no SARI_CHANGE / RFSP_INDEX_CHANGE value).
		}
	}
	return
}

// TS 29.518 5.2.2.6
func HandleAssignEbiDataRequest(request *httpwrapper.Request) *httpwrapper.Response {
	logger.CommLog.Info("Handle Assign Ebi Data Request")

	assignEbiData := request.Body.(models.AssignEbiData)
	ueContextID := request.Params["ueContextId"]

	amfSelf := context.AMF_Self()

	// assignedEbiData, assignEbiError, problemDetails := AssignEbiDataProcedure(ueContextID, assignEbiData)
	ue, ok := amfSelf.AmfUeFindByUeContextID(ueContextID)
	if !ok {
		problemDetails := utils.ProblemDetailsContextNotFound("UE context not found")
		return httpwrapper.NewResponse(int(problemDetails.GetStatus()), nil, problemDetails)
	}
	sbiMsg := context.SbiMsg{
		UeContextId: ueContextID,
		ReqUri:      "",
		Msg:         assignEbiData,
		Result:      make(chan context.SbiResponseMsg, 10),
	}
	var assignEbiRspData *models.AssignedEbiData
	var assignEbiErr *models.AssignEbiError
	msg := ue.DispatchSbiMsg(UeContextHandler, sbiMsg)
	if msg.RespData != nil {
		assignEbiRspData = msg.RespData.(*models.AssignedEbiData)
	}
	if msg.TransferErr != nil {
		assignEbiErr = msg.TransferErr.(*models.AssignEbiError)
	}

	if msg.ProblemDetails != nil {
		return httpwrapper.NewResponse(int(msg.ProblemDetails.(*models.ProblemDetails).GetStatus()), nil, msg.ProblemDetails.(*models.ProblemDetails))
	} else if assignEbiErr != nil {
		assignEbiProblem, _ := assignEbiErr.GetErrorOk()
		return httpwrapper.NewResponse(int(assignEbiProblem.GetStatus()), nil, assignEbiErr)
	} else {
		return httpwrapper.NewResponse(http.StatusOK, nil, assignEbiRspData)
	}
}

func assignEbiDataProcedure(ueContextID string, assignEbiData models.AssignEbiData) (
	*models.AssignedEbiData, *models.ProblemDetails,
) {
	amfSelf := context.AMF_Self()

	ue, ok := amfSelf.AmfUeFindByUeContextID(ueContextID)
	if !ok {
		problemDetails := utils.ProblemDetailsContextNotFound("UE context not found")
		return nil, problemDetails
	}

	if _, ok := ue.SmContextFindByPDUSessionID(assignEbiData.GetPduSessionId()); ok {
		assignedEbiData := models.NewAssignedEbiDataWithDefaults()
		assignedEbiData.SetPduSessionId(assignEbiData.GetPduSessionId())
		return assignedEbiData, nil
	} else {
		logger.ProducerLog.Errorf("no SM context found for PDU session ID %d", assignEbiData.GetPduSessionId())
		problemDetails := utils.ProblemDetailsContextNotFound("SM context not found")
		return nil, problemDetails
	}
}

// HandleRegistrationStatusUpdateRequest TS 29.518 5.2.2.2.2
func HandleRegistrationStatusUpdateRequest(request *httpwrapper.Request) *httpwrapper.Response {
	logger.CommLog.Info("Handle Registration Status Update Request")

	ueRegStatusUpdateReqData, ok := request.Body.(models.UeRegStatusUpdateReqData)
	if !ok {
		problemDetails := utils.ProblemDetailsWithCause("Invalid body format", http.StatusBadRequest, "Request body format is invalid", utils.CauseInvalidBodyFormat)
		return httpwrapper.NewResponse(int(problemDetails.GetStatus()), nil, problemDetails)
	}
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
		Msg:         ueRegStatusUpdateReqData,
		Result:      make(chan context.SbiResponseMsg, 10),
	}
	var ueRegStatusUpdateRspData *models.UeRegStatusUpdateRspData
	msg := ue.DispatchSbiMsg(UeContextHandler, sbiMsg)
	ueRegStatusUpdateRspData, ok = msg.RespData.(*models.UeRegStatusUpdateRspData)
	if !ok {
		if msg.ProblemDetails != nil {
			if problemDetails, ok := msg.ProblemDetails.(*models.ProblemDetails); ok {
				return httpwrapper.NewResponse(int(problemDetails.GetStatus()), nil, problemDetails)
			}
		}
		// Handle unexpected response data type
		problemDetails := utils.ProblemDetailsWithCause("Unexpected response type", http.StatusInternalServerError, "Unexpected response data type", utils.CauseUnexpectedResponseType)
		return httpwrapper.NewResponse(int(problemDetails.GetStatus()), nil, problemDetails)
	}
	return httpwrapper.NewResponse(http.StatusOK, nil, ueRegStatusUpdateRspData)
}

func registrationStatusUpdateProcedure(ctx ctxt.Context, ueContextID string, ueRegStatusUpdateReqData models.UeRegStatusUpdateReqData) (
	*models.UeRegStatusUpdateRspData, *models.ProblemDetails,
) {
	amfSelf := context.AMF_Self()

	// ueContextID must be a 5g GUTI (TS 29.518 6.1.3.2.4.5.1)
	if !strings.HasPrefix(ueContextID, "5g-guti") {
		problemDetails := utils.ProblemDetailsUnspecified()
		return nil, problemDetails
	}

	ue, ok := amfSelf.AmfUeFindByUeContextID(ueContextID)
	if !ok {
		problemDetails := utils.ProblemDetailsContextNotFound("UE context not found")
		return nil, problemDetails
	}

	ueRegStatusUpdateRspData := new(models.UeRegStatusUpdateRspData)

	if ueRegStatusUpdateReqData.GetTransferStatus() == models.UECONTEXTTRANSFERSTATUS_TRANSFERRED {
		// remove the individual ueContext resource and release any PDU session(s)
		for _, pduSessionId := range ueRegStatusUpdateReqData.GetToReleaseSessionList() {
			cause := models.CAUSE_REL_DUE_TO_SLICE_NOT_AVAILABLE
			causeAll := &context.CauseAll{
				Cause: &cause,
			}
			smContext, ok := ue.SmContextFindByPDUSessionID(pduSessionId)
			if !ok {
				// There is nothing to release, and nothing to release it with: the SMF's URI
				// lives in the SM context that is missing, and SendReleaseSmContextRequest
				// reads it before it builds anything. This procedure runs on the UE's
				// event-channel goroutine, which has no recover, so handing the nil pointer
				// on would end the process rather than the request.
				ue.ProducerLog.Errorf("SmContext[PDU Session ID:%d] not found, nothing to release", pduSessionId)
				continue
			}
			problem, err := consumer.SendReleaseSmContextRequest(ue, smContext, causeAll, "", nil)
			if problem != nil {
				logger.GmmLog.Errorf("Release SmContext[pduSessionId: %d] Failed Problem[%+v]", pduSessionId, problem)
			} else if err != nil {
				logger.GmmLog.Errorf("Release SmContext[pduSessionId: %d] Error[%v]", pduSessionId, err.Error())
			}
		}

		if ueRegStatusUpdateReqData.GetPcfReselectedInd() {
			problem, err := consumer.AMPolicyControlDelete(ctx, ue)
			if problem != nil {
				logger.GmmLog.Errorf("AM Policy Control Delete Failed Problem[%+v]", problem)
			} else if err != nil {
				logger.GmmLog.Errorf("AM Policy Control Delete Error[%v]", err.Error())
			}
		}

		// Remove() deletes the whole UE regardless of access; publish the Del first or a
		// resolved-SUPI subscriber is left stale in Kafka.
		ue.PublishUeCtxtInfoOnRemoval(ue.AccessTypeForRemoval())
		ue.Remove()
	} else {
		// NOT_TRANSFERRED
		logger.CommLog.Debug("[AMF] RegistrationStatusUpdate: NOT_TRANSFERRED")
	}

	ueRegStatusUpdateRspData.SetRegStatusTransferComplete(true)
	return ueRegStatusUpdateRspData, nil
}
