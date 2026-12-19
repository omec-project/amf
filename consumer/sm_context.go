// SPDX-FileCopyrightText: 2021 Open Networking Foundation <info@opennetworking.org>
// Copyright 2019 free5GC.org
//
// SPDX-License-Identifier: Apache-2.0
//

package consumer

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"time"

	amf_context "github.com/omec-project/amf/context"
	"github.com/omec-project/amf/logger"
	"github.com/omec-project/amf/util"
	"github.com/omec-project/nas/v2/nasMessage"
	"github.com/omec-project/openapi/v2"
	"github.com/omec-project/openapi/v2/Nnrf_NFDiscovery"
	"github.com/omec-project/openapi/v2/Nsmf_PDUSession"
	"github.com/omec-project/openapi/v2/models"
	"go.opentelemetry.io/otel/attribute"
)

const (
	n2SmInfoId       = "N2SmInfo"
	n1SmMsgContentId = "n1SmMsg"
)

func getServingSmfIndex(smfNum int) (servingSmfIndex int) {
	servingSmfIndexStr := os.Getenv("SERVING_SMF_INDEX")
	i := -1
	if servingSmfIndexStr != "" {
		parsedIndex, err := strconv.Atoi(servingSmfIndexStr)
		if err != nil {
			logger.ConsumerLog.Errorf("Could not convert %s to int: %v", servingSmfIndexStr, err)
		} else {
			i = parsedIndex
		}
	}
	if i == -1 {
		i = smfNum - 1
	}
	servingSmfIndexInt := i + 1
	servingSmfIndex = servingSmfIndexInt % smfNum
	if err := os.Setenv("SERVING_SMF_INDEX", strconv.Itoa(servingSmfIndex)); err != nil {
		logger.ConsumerLog.Errorf("Could not set env SERVING_SMF_INDEX: %v", err)
	}
	return
}

func setAltSmfProfile(smCtxt *amf_context.SmContext) error {
	ignoreSmfId := smCtxt.SmfID()
	var altSmfInst []models.NFProfileDiscovery
	// iterate over nf instances to ignore failed NF
	for _, inst := range smCtxt.SmfProfiles {
		if inst.GetNfInstanceId() != ignoreSmfId {
			altSmfInst = append(altSmfInst, inst)
		}
	}

	if len(altSmfInst) > 0 {
		smCtxt.SmfProfiles = altSmfInst
		nfProfile := altSmfInst[0]
		smfUri := util.SearchNFServiceUri(nfProfile, models.SERVICENAME_NSMF_PDUSESSION, models.NFSERVICESTATUS_REGISTERED)
		smCtxt.SetSmfID(nfProfile.GetNfInstanceId())
		smCtxt.SetSmfUri(smfUri)
		return nil
	}
	return fmt.Errorf("no alternate profiles available")
}

func SelectSmf(
	ctx context.Context,
	ue *amf_context.AmfUe,
	anType models.AccessType,
	pduSessionID int32,
	snssai models.Snssai,
	dnn string,
) (*amf_context.SmContext, uint8, error) {
	var smfUri string

	ue.GmmLog.Infof("Select SMF [snssai: %+v, dnn: %s]", snssai, dnn)
	if snssai.GetSst() == 0 || dnn == "" {
		return nil, nasMessage.Cause5GMMPayloadWasNotForwarded, fmt.Errorf("invalid SNSSAI or DNN parameters")
	}

	nrfUri := ue.ServingAMF.NrfUri // default NRF URI is pre-configured by AMF

	nsiInformation := ue.GetNsiInformationFromSnssai(anType, snssai)
	if nsiInformation == nil {
		const maxRetries = 10
		for i := range maxRetries {
			if err := SearchNssfNSSelectionInstance(ctx, ue, nrfUri, models.NFTYPE_NSSF, models.NFTYPE_AMF, nil); err != nil {
				ue.GmmLog.Errorf("AMF cannot select an NSSF instance via NRF [error: %+v]", err)
				if i == maxRetries-1 {
					return nil, nasMessage.Cause5GMMPayloadWasNotForwarded,
						fmt.Errorf("NSSF selection instance timed out")
				}
				time.Sleep(2 * time.Second)
				continue
			}
			break
		}
		response, problemDetails, err := NSSelectionGetForPduSession(ctx, ue, snssai)
		if err != nil {
			err = fmt.Errorf("NSSelection Get Error[%+v]", err)
			return nil, nasMessage.Cause5GMMPayloadWasNotForwarded, err
		} else if problemDetails != nil {
			err = fmt.Errorf("NSSelection Get Failed Problem[%+v]", problemDetails)
			return nil, nasMessage.Cause5GMMPayloadWasNotForwarded, err
		}
		nsiInformation, _ = response.GetNsiInformationOk()
	}

	smContext := amf_context.NewSmContext(pduSessionID)
	smContext.SetSnssai(snssai)
	smContext.SetDnn(dnn)
	smContext.SetAccessType(anType)

	if nsiInformation == nil {
		ue.GmmLog.Warnf("nsiInformation is still nil, use default NRF[%s]", nrfUri)
	} else {
		smContext.SetNsInstance(nsiInformation.GetNsiId())
		nrfApiUri, err := url.Parse(nsiInformation.GetNrfId())
		if err != nil {
			ue.GmmLog.Errorf("Parse NRF URI error, use default NRF[%s]", nrfUri)
		} else {
			nrfUri = fmt.Sprintf("%s://%s", nrfApiUri.Scheme, nrfApiUri.Host)
		}
	}

	configureSearchSMFRequest := func(request Nnrf_NFDiscovery.ApiSearchNFInstancesRequest) Nnrf_NFDiscovery.ApiSearchNFInstancesRequest {
		request = request.ServiceNames([]models.ServiceName{models.SERVICENAME_NSMF_PDUSESSION})
		request = request.Dnn(dnn)
		request = request.Snssais([]models.Snssai{snssai})
		if ue.PlmnId.GetMcc() != "" {
			request = request.TargetPlmnList([]models.PlmnId{ue.PlmnId})
		}
		return request
	}

	ue.GmmLog.Debugf("Search SMF from NRF[%s]", nrfUri)

	result, err := SendSearchNFInstances(ctx, nrfUri, models.NFTYPE_SMF, models.NFTYPE_AMF, configureSearchSMFRequest)
	if err != nil {
		return nil, nasMessage.Cause5GMMPayloadWasNotForwarded, err
	}
	if len(result.GetNfInstances()) == 0 && amf_context.AMF_Self().EnableNrfCaching {
		ue.GmmLog.Warnf("SMF discovery via NRF cache returned no instances, retrying direct NRF query")
		directResult, directErr := SendNfDiscoveryToNrf(ctx, nrfUri, models.NFTYPE_SMF, models.NFTYPE_AMF, configureSearchSMFRequest)
		if directErr != nil {
			ue.GmmLog.Errorf("Direct SMF discovery retry failed: %+v", directErr)
		} else if directResult != nil {
			result = directResult
		}
	}

	if len(result.GetNfInstances()) == 0 {
		err = fmt.Errorf("DNN[%s] is not supported or not subscribed in the slice[Snssai: %+v]", dnn, snssai)
		return nil, nasMessage.Cause5GMMDNNNotSupportedOrNotSubscribedInTheSlice, err
	}

	// select the first SMF, TODO: select base on other info
	smContext.SmfProfiles = result.GetNfInstances()
	smfNum := len(result.GetNfInstances())
	servingSmfIndex := getServingSmfIndex(smfNum)
	nfProfile := result.GetNfInstances()[servingSmfIndex]
	smfUri = util.SearchNFServiceUri(nfProfile, models.SERVICENAME_NSMF_PDUSESSION, models.NFSERVICESTATUS_REGISTERED)
	smContext.SetSmfID(nfProfile.GetNfInstanceId())
	smContext.SetSmfUri(smfUri)
	return smContext, 0, nil
}

func SendCreateSmContextRequest(ctx context.Context, ue *amf_context.AmfUe, smContext *amf_context.SmContext,
	requestType *models.RequestType, nasPdu []byte) (
	response *models.PostSmContexts201Response, smContextRef string, errorResponse *models.PostSmContexts400Response,
	problemDetail *models.ProblemDetails, err1 error,
) {
	ctx, span := tracer.Start(ctx, "HTTP POST smf/sm-contexts")
	defer span.End()
	snssai := smContext.Snssai()

	span.SetAttributes(
		attribute.String("http.method", "POST"),
		attribute.String("nf.target", "smf"),
		attribute.String("net.peer.name", smContext.SmfUri()),
		attribute.String("amf.nf.id", amf_context.AMF_Self().NfId),
		attribute.String("smf.nf.id", smContext.SmfID()),
		attribute.String("smf.uri", smContext.SmfUri()),
		attribute.String("smf.pdu.session.id", strconv.Itoa(int(smContext.PduSessionID()))),
		attribute.String("smf.snssai.sst", strconv.Itoa(int(snssai.GetSst()))),
		attribute.String("smf.snssai.sd", snssai.GetSd()),
	)

	smContextCreateData := buildCreateSmContextRequest(ue, smContext, requestType)

	// Create a temporary file
	tmpFile, err := os.CreateTemp("", "prefix")
	if err != nil {
		return response, smContextRef, errorResponse, problemDetail, err
	}
	defer cleanupBinaryPayloadTempFile(tmpFile)
	if _, err = tmpFile.Write(nasPdu); err != nil {
		return response, smContextRef, errorResponse, problemDetail, err
	}
	if _, err = tmpFile.Seek(0, io.SeekStart); err != nil {
		return response, smContextRef, errorResponse, problemDetail, err
	}

	configuration := Nsmf_PDUSession.NewConfiguration()
	cfg := &configuration.Servers[0]
	if apiRootVar, exists := cfg.Variables["apiRoot"]; exists {
		apiRootVar.DefaultValue = smContext.SmfUri()
		cfg.Variables["apiRoot"] = apiRootVar
	}
	client := Nsmf_PDUSession.NewAPIClient(configuration)

	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()

	apiPostSmContextsRequest := client.SMContextsCollectionAPI.PostSmContexts(ctx)
	apiPostSmContextsRequest = apiPostSmContextsRequest.JsonData(smContextCreateData)
	apiPostSmContextsRequest = apiPostSmContextsRequest.BinaryDataN1SmMessage(tmpFile)
	postSmContextReponse, httpResponse, err := client.SMContextsCollectionAPI.PostSmContextsExecute(apiPostSmContextsRequest)
	if err != nil && httpResponse != nil && httpResponse.StatusCode < http.StatusMultipleChoices {
		response = models.NewPostSmContexts201Response()
		if decodeErr := decodeSuccessResponseBody(httpResponse, response); decodeErr == nil {
			if !response.HasJsonData() && postSmContextReponse != nil {
				response.SetJsonData(*postSmContextReponse)
			}
			smContextRef = httpResponse.Header.Get("Location")
			return response, smContextRef, errorResponse, problemDetail, nil
		}
	}

	if err == nil {
		response = models.NewPostSmContexts201Response()
		if postSmContextReponse != nil {
			response.SetJsonData(*postSmContextReponse)
		}
		if httpResponse != nil {
			smContextRef = httpResponse.Header.Get("Location")
		}
	} else if httpResponse != nil {
		// The status carried by the response decides how to read the body. The error's message
		// does not: the generated client replaces it with FormatErrorMessage(status, model) as soon
		// as the body decodes, and that appends whatever a top-level Title or Detail holds. Any
		// model with those fields -- ProblemDetails has both -- therefore produces a message that
		// differs from the bare status, so comparing the two discarded exactly the responses that
		// had been decoded successfully.
		switch httpResponse.StatusCode {
		case 400, 403, 404, 500, 503, 504:
			if errResponse, ok := decodeErrorResponseBody[models.PostSmContexts400Response](httpResponse); ok {
				errorResponse = errResponse
			} else if errModel, ok := openapi.ErrorModel[models.PostSmContexts400Response](err); ok {
				errorResponse = &errModel
			} else {
				err1 = err
			}
		case 411, 413, 415, 429:
			if problem, ok := problemDetailsFrom(err); ok {
				problemDetail = problem
			} else {
				err1 = err
			}
		default:
			// A status this switch does not name still failed. Returning neither a model nor an
			// error would report the call as successful.
			err1 = err
		}
	} else {
		err1 = err
	}
	return response, smContextRef, errorResponse, problemDetail, err1
}

func buildCreateSmContextRequest(ue *amf_context.AmfUe, smContext *amf_context.SmContext,
	requestType *models.RequestType,
) (smContextCreateData models.SmContextCreateData) {
	context := amf_context.AMF_Self()
	smContextCreateData.SetSupi(ue.GetSupi())
	smContextCreateData.SetUnauthenticatedSupi(ue.UnauthenticatedSupi)
	smContextCreateData.SetPei(ue.GetPei())
	smContextCreateData.SetGpsi(ue.GetGpsi())
	smContextCreateData.SetPduSessionId(smContext.PduSessionID())
	smContextCreateData.SetSNssai(smContext.Snssai())
	smContextCreateData.SetDnn(smContext.Dnn())
	smContextCreateData.SetServingNfId(context.NfId)
	smContextCreateData.SetGuami(context.ServedGuamiList[0])
	// take serving network plmn from userlocation.Tai.
	//
	// Snapshots, not repeated accessor calls: this function is reached from
	// SmContextStatusNotifyProcedure's goroutine as well as from the UE's own, so the
	// UE's procedures can write Tai, RatType and Location while it runs. Reading each
	// twice could serve an Mcc and an Mnc from different locations.
	tai := ue.GetTai()
	ratType := ue.GetRatType()
	if taiPlmnId := tai.GetPlmnId(); taiPlmnId.GetMcc() != "" && taiPlmnId.GetMnc() != "" {
		servingNetwork := smContextCreateData.GetServingNetwork()
		servingNetwork.SetMcc(taiPlmnId.GetMcc())
		servingNetwork.SetMnc(taiPlmnId.GetMnc())
		smContextCreateData.SetServingNetwork(servingNetwork)
	} else {
		guamiPlmnId := context.ServedGuamiList[0].GetPlmnId()
		ue.GmmLog.Warnf("tai is not received from Serving Network, Serving Plmn [Mcc %s, Mnc: %s] is taken from Guami List", guamiPlmnId.GetMcc(), guamiPlmnId.GetMnc())
		smContextCreateData.SetServingNetwork(guamiPlmnId)
	}
	if requestType != nil {
		smContextCreateData.SetRequestType(*requestType)
	}
	smContextCreateData.SetN1SmMsg(*models.NewRefToBinaryData(n1SmMsgContentId))
	smContextCreateData.SetAnType(smContext.AccessType())
	if ratType != "" {
		smContextCreateData.SetRatType(ratType)
	}
	// TS 24.501 subclause 4.23.4: "If the use of extended NAS timer for access via a satellite
	// NG-RAN cell is indicated by the AMF ... the SMF shall calculate the value of the applicable
	// NAS timer indicated in table 10.3.2 for access via a satellite NG-RAN cell." This is that
	// indication, so the SMF's timers follow the access rather than configuration alone.
	//
	// Which accesses qualify is table 10.3.2 NOTE 5, not the subclause: NR(MEO) and NR(GEO) only.
	// See UsesExtendedNasSmTimers, which is deliberately narrower than "is this non-terrestrial".
	//
	// Sent only when true. The field is optional and an SMF that reads it treats absence and false
	// alike, so an explicit false would add a field to every request on every deployment to say
	// nothing.
	if amf_context.RatUsesExtendedNasSmTimers(ratType) {
		smContextCreateData.SetExtendedNasSmTimerInd(true)
		ue.GmmLog.Infof("signalling the extended NAS SM timer indication to the SMF for RAT type %s", ratType)
	}
	// Forward the UE location to the SMF at session creation, mirroring the
	// SmContextUpdateData paths that already do so. ue.Location is populated
	// during registration (gmm/handler.go) from NGAP UpdateLocation.
	smContextCreateData.SetUeLocation(ue.GetLocation())
	smContextCreateData.SetUeTimeZone(ue.TimeZone)
	smContextCreateData.SetSmContextStatusUri(context.GetIPv4Uri() + "/namf-callback/v1/smContextStatus/" +
		ue.GetGuti() + "/" + strconv.Itoa(int(smContext.PduSessionID())))

	return smContextCreateData
}

// Upadate SmContext Request
// servingNfId, smContextStatusUri, guami, servingNetwork -> amf change
// anType -> anType change
// ratType -> ratType change
// presenceInLadn -> Service Request , Xn handover, N2 handover and dnn is a ladn
// ueLocation -> the user location has changed or the user plane of the PDU session is deactivated
// upCnxState -> request the activation or the deactivation of the user plane connection of the PDU session
// hoState -> the preparation, execution or cancellation of a handover of the PDU session
// toBeSwitch -> Xn Handover to request to switch the PDU session to a new downlink N3 tunnel endpoint
// failedToBeSwitch -> indicate that the PDU session failed to be setup in the target RAN
// targetId, targetServingNfId(preparation with AMF change) -> N2 handover
// release -> duplicated PDU Session Id in subclause 5.2.2.3.11, slice not available in subclause 5.2.2.3.12
// ngApCause -> e.g. the NGAP cause for requesting to deactivate the user plane connection of the PDU session.
// 5gMmCauseValue -> AMF received a 5GMM cause code from the UE e.g 5GMM Status message in response to
// a Downlink NAS Transport message carrying 5GSM payload
// anTypeCanBeChanged

func SendUpdateSmContextActivateUpCnxState(
	ctx context.Context,
	ue *amf_context.AmfUe, smContext *amf_context.SmContext, accessType models.AccessType) (
	*models.UpdateSmContext200Response, *models.UpdateSmContext400Response, *models.ProblemDetails, error,
) {
	updateData := models.SmContextUpdateData{}
	updateData.SetUpCnxState(models.UPCNXSTATE_ACTIVATING)
	// A copy, not &ue.Location: that field is guarded by identityMu and read from other goroutines.
	if location := ue.GetLocation(); !amf_context.CompareUserLocation(location, smContext.UserLocation()) {
		updateData.SetUeLocation(location)
	}
	if smContext.AccessType() != accessType {
		updateData.SetAnType(smContext.AccessType())
	}
	if ladn, ok := ue.ServingAMF.LadnPool[smContext.Dnn()]; ok {
		if amf_context.InTaiList(ue.Tai, ladn.TaiLists) {
			updateData.SetPresenceInLadn(models.PRESENCESTATE_IN_AREA)
		}
	}
	return SendUpdateSmContextRequest(ctx, smContext, updateData, nil, nil)
}

func SendUpdateSmContextDeactivateUpCnxState(ctx context.Context, ue *amf_context.AmfUe,
	smContext *amf_context.SmContext, cause amf_context.CauseAll) (
	*models.UpdateSmContext200Response, *models.UpdateSmContext400Response, *models.ProblemDetails, error,
) {
	if ue == nil {
		return nil, nil, nil, fmt.Errorf("ue is nil")
	}
	if smContext == nil {
		return nil, nil, nil, fmt.Errorf("smContext is nil")
	}
	updateData := models.SmContextUpdateData{}
	updateData.SetUpCnxState(models.UPCNXSTATE_DEACTIVATED)
	// A copy, not &ue.Location: that field is guarded by identityMu and read from other goroutines.
	updateData.SetUeLocation(ue.GetLocation())
	if cause.Cause != nil {
		updateData.SetCause(*cause.Cause)
	}
	if cause.NgapCause != nil {
		updateData.SetNgApCause(*cause.NgapCause)
	}
	if cause.Var5GmmCause != nil {
		updateData.SetVar5gMmCauseValue(*cause.Var5GmmCause)
	}
	return SendUpdateSmContextRequest(ctx, smContext, updateData, nil, nil)
}

func SendUpdateSmContextChangeAccessType(ctx context.Context, ue *amf_context.AmfUe,
	smContext *amf_context.SmContext, anTypeCanBeChanged bool) (
	*models.UpdateSmContext200Response, *models.UpdateSmContext400Response, *models.ProblemDetails, error,
) {
	updateData := models.SmContextUpdateData{}
	updateData.SetAnTypeCanBeChanged(anTypeCanBeChanged)
	return SendUpdateSmContextRequest(ctx, smContext, updateData, nil, nil)
}

func SendUpdateSmContextN2Info(
	ctx context.Context,
	ue *amf_context.AmfUe, smContext *amf_context.SmContext, n2SmType models.N2SmInfoType, N2SmInfo []byte) (
	*models.UpdateSmContext200Response, *models.UpdateSmContext400Response, *models.ProblemDetails, error,
) {
	updateData := models.SmContextUpdateData{}
	updateData.SetN2SmInfoType(n2SmType)
	updateData.SetN2SmInfo(*models.NewRefToBinaryData(n2SmInfoId))
	// A copy, not &ue.Location: that field is guarded by identityMu and read from other goroutines.
	updateData.SetUeLocation(ue.GetLocation())
	return SendUpdateSmContextRequest(ctx, smContext, updateData, nil, N2SmInfo)
}

func SendUpdateSmContextXnHandover(
	ctx context.Context, ue *amf_context.AmfUe, smContext *amf_context.SmContext, n2SmType models.N2SmInfoType, N2SmInfo []byte) (
	*models.UpdateSmContext200Response, *models.UpdateSmContext400Response, *models.ProblemDetails, error,
) {
	// Check if the smContext is nil to prevent nil pointer dereference
	if smContext == nil {
		return nil, nil, nil, fmt.Errorf("smContext is nil")
	}
	updateData := models.SmContextUpdateData{}
	if n2SmType != "" {
		updateData.SetN2SmInfoType(n2SmType)
		updateData.SetN2SmInfo(*models.NewRefToBinaryData(n2SmInfoId))
	}
	updateData.SetToBeSwitched(true)
	// A copy, not &ue.Location: that field is guarded by identityMu and read from other goroutines.
	updateData.SetUeLocation(ue.GetLocation())
	if ladn, ok := ue.ServingAMF.LadnPool[smContext.Dnn()]; ok {
		if amf_context.InTaiList(ue.Tai, ladn.TaiLists) {
			updateData.SetPresenceInLadn(models.PRESENCESTATE_IN_AREA)
		} else {
			updateData.SetPresenceInLadn(models.PRESENCESTATE_OUT_OF_AREA)
		}
	}
	return SendUpdateSmContextRequest(ctx, smContext, updateData, nil, N2SmInfo)
}

func SendUpdateSmContextXnHandoverFailed(
	ctx context.Context,
	ue *amf_context.AmfUe, smContext *amf_context.SmContext, n2SmType models.N2SmInfoType, N2SmInfo []byte) (
	*models.UpdateSmContext200Response, *models.UpdateSmContext400Response, *models.ProblemDetails, error,
) {
	updateData := models.SmContextUpdateData{}
	if n2SmType != "" {
		updateData.SetN2SmInfoType(n2SmType)
		updateData.SetN2SmInfo(*models.NewRefToBinaryData(n2SmInfoId))
	}
	updateData.SetFailedToBeSwitched(true)
	return SendUpdateSmContextRequest(ctx, smContext, updateData, nil, N2SmInfo)
}

func SendUpdateSmContextN2HandoverPreparing(
	ctx context.Context,
	ue *amf_context.AmfUe,
	smContext *amf_context.SmContext,
	n2SmType models.N2SmInfoType,
	N2SmInfo []byte, amfid string, targetId *models.NgRanTargetId) (
	*models.UpdateSmContext200Response, *models.UpdateSmContext400Response, *models.ProblemDetails, error,
) {
	updateData := models.SmContextUpdateData{}
	if n2SmType != "" {
		updateData.SetN2SmInfoType(n2SmType)
		updateData.SetN2SmInfo(*models.NewRefToBinaryData(n2SmInfoId))
	}
	updateData.SetHoState(models.HOSTATE_PREPARING)
	if targetId != nil {
		updateData.SetTargetId(*targetId)
	}
	// amf changed in same plmn
	if amfid != "" {
		updateData.SetTargetServingNfId(amfid)
	}
	return SendUpdateSmContextRequest(ctx, smContext, updateData, nil, N2SmInfo)
}

func SendUpdateSmContextN2HandoverPrepared(
	ctx context.Context,
	ue *amf_context.AmfUe, smContext *amf_context.SmContext, n2SmType models.N2SmInfoType, N2SmInfo []byte) (
	*models.UpdateSmContext200Response, *models.UpdateSmContext400Response, *models.ProblemDetails, error,
) {
	updateData := models.SmContextUpdateData{}
	if n2SmType != "" {
		updateData.SetN2SmInfoType(n2SmType)
		updateData.SetN2SmInfo(*models.NewRefToBinaryData(n2SmInfoId))
	}
	updateData.SetHoState(models.HOSTATE_PREPARED)
	return SendUpdateSmContextRequest(ctx, smContext, updateData, nil, N2SmInfo)
}

func SendUpdateSmContextN2HandoverComplete(
	ctx context.Context,
	ue *amf_context.AmfUe, smContext *amf_context.SmContext, amfid string, guami *models.Guami) (
	*models.UpdateSmContext200Response, *models.UpdateSmContext400Response, *models.ProblemDetails, error,
) {
	updateData := models.SmContextUpdateData{}
	updateData.SetHoState(models.HOSTATE_COMPLETED)
	if amfid != "" {
		updateData.SetServingNfId(amfid)
		updateData.SetServingNetwork(guami.GetPlmnId())
		updateData.SetGuami(*guami)
	}
	if ladn, ok := ue.ServingAMF.LadnPool[smContext.Dnn()]; ok {
		if amf_context.InTaiList(ue.Tai, ladn.TaiLists) {
			updateData.SetPresenceInLadn(models.PRESENCESTATE_IN_AREA)
		} else {
			updateData.SetPresenceInLadn(models.PRESENCESTATE_OUT_OF_AREA)
		}
	}
	return SendUpdateSmContextRequest(ctx, smContext, updateData, nil, nil)
}

func SendUpdateSmContextN2HandoverCanceled(
	ctx context.Context, ue *amf_context.AmfUe, smContext *amf_context.SmContext, cause amf_context.CauseAll) (
	*models.UpdateSmContext200Response, *models.UpdateSmContext400Response, *models.ProblemDetails, error,
) {
	updateData := models.SmContextUpdateData{}
	updateData.SetHoState(models.HOSTATE_CANCELLED)
	if cause.Cause != nil {
		updateData.SetCause(*cause.Cause)
	}
	if cause.NgapCause != nil {
		updateData.SetNgApCause(*cause.NgapCause)
	}
	if cause.Var5GmmCause != nil {
		updateData.SetVar5gMmCauseValue(*cause.Var5GmmCause)
	}
	return SendUpdateSmContextRequest(ctx, smContext, updateData, nil, nil)
}

func SendUpdateSmContextRequest(ctx context.Context, smContext *amf_context.SmContext,
	updateData models.SmContextUpdateData, n1Msg []byte, n2Info []byte) (
	response *models.UpdateSmContext200Response, errorResponse *models.UpdateSmContext400Response,
	problemDetail *models.ProblemDetails, err1 error,
) {
	ctx, span := tracer.Start(ctx, "HTTP PUT smf/sm-contexts/{smContextRef}")
	defer span.End()

	span.SetAttributes(
		attribute.String("http.method", "PUT"),
		attribute.String("nf.target", "smf"),
		attribute.String("net.peer.name", smContext.SmfUri()),
		attribute.String("amf.nf.id", amf_context.AMF_Self().NfId),
		attribute.String("smf.nf.id", smContext.SmfID()),
		attribute.String("smf.uri", smContext.SmfUri()),
	)

	configuration := Nsmf_PDUSession.NewConfiguration()
	cfg := &configuration.Servers[0]
	if apiRootVar, exists := cfg.Variables["apiRoot"]; exists {
		apiRootVar.DefaultValue = smContext.SmfUri()
		cfg.Variables["apiRoot"] = apiRootVar
	}
	client := Nsmf_PDUSession.NewAPIClient(configuration)

	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()

	tmpN1File, err := createBinaryPayloadTempFile(n1Msg)
	if err != nil {
		return response, errorResponse, problemDetail, err
	}
	if tmpN1File != nil {
		defer cleanupBinaryPayloadTempFile(tmpN1File)
	}

	tmpN2File, err := createBinaryPayloadTempFile(n2Info)
	if err != nil {
		return response, errorResponse, problemDetail, err
	}
	if tmpN2File != nil {
		defer cleanupBinaryPayloadTempFile(tmpN2File)
	}

	apiUpdateSmContextRequest := client.IndividualSMContextAPI.UpdateSmContext(ctx, smContext.SmContextRef())
	apiUpdateSmContextRequest = apiUpdateSmContextRequest.SmContextUpdateData(updateData)
	if tmpN1File != nil {
		apiUpdateSmContextRequest = apiUpdateSmContextRequest.BinaryDataN1SmMessage(tmpN1File)
	}
	if tmpN2File != nil {
		apiUpdateSmContextRequest = apiUpdateSmContextRequest.BinaryDataN2SmInformation(tmpN2File)
	}
	updateSmContextReponse, httpResponse, err := client.IndividualSMContextAPI.UpdateSmContextExecute(apiUpdateSmContextRequest)
	if httpResponse != nil {
		defer httpResponse.Body.Close()
	}
	// retry on alternate SMF
	if err != nil {
		if errProfile := setAltSmfProfile(smContext); errProfile == nil {
			configuration := Nsmf_PDUSession.NewConfiguration()
			cfg := &configuration.Servers[0]
			if apiRootVar, exists := cfg.Variables["apiRoot"]; exists {
				apiRootVar.DefaultValue = smContext.SmfUri()
				cfg.Variables["apiRoot"] = apiRootVar
			}
			client := Nsmf_PDUSession.NewAPIClient(configuration)

			retryCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
			defer cancel()

			retryCtx, span := tracer.Start(retryCtx, "HTTP PUT smf/sm-contexts/{smContextRef}/modify")
			defer span.End()

			span.SetAttributes(
				attribute.String("http.method", "PUT"),
				attribute.String("nf.target", "smf"),
				attribute.String("net.peer.name", smContext.SmfUri()),
			)

			tmpN1File, err = createBinaryPayloadTempFile(n1Msg)
			if err != nil {
				return response, errorResponse, problemDetail, err
			}
			if tmpN1File != nil {
				defer cleanupBinaryPayloadTempFile(tmpN1File)
			}

			tmpN2File, err = createBinaryPayloadTempFile(n2Info)
			if err != nil {
				return response, errorResponse, problemDetail, err
			}
			if tmpN2File != nil {
				defer cleanupBinaryPayloadTempFile(tmpN2File)
			}

			apiUpdateSmContextRequest := client.IndividualSMContextAPI.UpdateSmContext(retryCtx, smContext.SmContextRef())
			apiUpdateSmContextRequest = apiUpdateSmContextRequest.SmContextUpdateData(updateData)
			if tmpN1File != nil {
				apiUpdateSmContextRequest = apiUpdateSmContextRequest.BinaryDataN1SmMessage(tmpN1File)
			}
			if tmpN2File != nil {
				apiUpdateSmContextRequest = apiUpdateSmContextRequest.BinaryDataN2SmInformation(tmpN2File)
			}
			updateSmContextReponse, httpResponse, err = client.IndividualSMContextAPI.UpdateSmContextExecute(apiUpdateSmContextRequest)
			if httpResponse != nil {
				defer httpResponse.Body.Close()
			}
		}
	}

	if err == nil {
		response = models.NewUpdateSmContext200Response()
		if updateSmContextReponse != nil {
			response.SetJsonData(*updateSmContextReponse)
		}
	} else if httpResponse != nil && httpResponse.StatusCode < http.StatusMultipleChoices {
		response = models.NewUpdateSmContext200Response()
		if decodeErr := decodeSuccessResponseBody(httpResponse, response); decodeErr == nil {
			if !response.HasJsonData() && updateSmContextReponse != nil {
				response.SetJsonData(*updateSmContextReponse)
			}
			return response, errorResponse, problemDetail, nil
		}
	} else if httpResponse != nil {
		switch httpResponse.StatusCode {
		case 400, 403, 404, 500, 503:
			if errResponse, ok := decodeErrorResponseBody[models.UpdateSmContext400Response](httpResponse); ok {
				errorResponse = errResponse
			} else if errModel, ok := openapi.ErrorModel[models.UpdateSmContext400Response](err); ok {
				errorResponse = &errModel
			} else {
				err1 = err
			}
		case 411, 413, 415, 429:
			if problem, ok := problemDetailsFrom(err); ok {
				problemDetail = problem
			} else {
				err1 = err
			}
		default:
			// A status this switch does not name still failed. Returning neither a model nor an
			// error would report the call as successful.
			err1 = err
		}
	} else {
		err1 = err
	}
	return response, errorResponse, problemDetail, err1
}

// problemDetailsFrom returns the problem the peer reported, whichever of the two shapes the
// generated client decoded it into.
//
// The client chooses the model per status: 411 is decoded as models.ProblemDetails, while 413, 415
// and 429 are decoded as models.ExtProblemDetails, which is the same object with one extra field.
// Asking only for ProblemDetails therefore matched one status in four. That never showed, because
// the comparison this function replaced meant the switch was not reached at all.
//
// RemoteError has no counterpart in ProblemDetails and is dropped. It reports which remote NF
// produced the error, which the callers here do not use; everything the UE-facing paths read -
// cause, title, detail, invalid parameters - is carried over.
func problemDetailsFrom(err error) (*models.ProblemDetails, bool) {
	if problem, ok := openapi.ErrorModel[models.ProblemDetails](err); ok {
		return &problem, true
	}
	if ext, ok := openapi.ErrorModel[models.ExtProblemDetails](err); ok {
		problemDetails := models.NewProblemDetails()
		if ext.HasType() {
			problemDetails.SetType(ext.GetType())
		}
		if ext.HasTitle() {
			problemDetails.SetTitle(ext.GetTitle())
		}
		if ext.HasStatus() {
			problemDetails.SetStatus(ext.GetStatus())
		}
		if ext.HasDetail() {
			problemDetails.SetDetail(ext.GetDetail())
		}
		if ext.HasInstance() {
			problemDetails.SetInstance(ext.GetInstance())
		}
		if ext.HasCause() {
			problemDetails.SetCause(ext.GetCause())
		}
		if ext.HasInvalidParams() {
			problemDetails.SetInvalidParams(ext.GetInvalidParams())
		}
		if ext.HasSupportedFeatures() {
			problemDetails.SetSupportedFeatures(ext.GetSupportedFeatures())
		}
		if ext.HasAccessTokenError() {
			problemDetails.SetAccessTokenError(ext.GetAccessTokenError())
		}
		if ext.HasAccessTokenRequest() {
			problemDetails.SetAccessTokenRequest(ext.GetAccessTokenRequest())
		}
		if ext.HasNrfId() {
			problemDetails.SetNrfId(ext.GetNrfId())
		}
		if ext.HasSupportedApiVersions() {
			problemDetails.SetSupportedApiVersions(ext.GetSupportedApiVersions())
		}
		if ext.HasNoProfileMatchInfo() {
			problemDetails.SetNoProfileMatchInfo(ext.GetNoProfileMatchInfo())
		}
		return problemDetails, true
	}
	return nil, false
}

// decodeErrorResponseBody decodes an error response body into T, reporting whether it
// succeeded.
//
// openapi.ErrorModel cannot return the multipart wrapper types. The generated client decodes a
// 4xx body into the JSON-only error model - models.SmContextCreateError for PostSmContexts,
// models.SmContextUpdateError for UpdateSmContext - and stores that in
// GenericOpenAPIError.RawModel, so asserting to models.PostSmContexts400Response or
// models.UpdateSmContext400Response never succeeds. Those wrappers are also the only models
// carrying binaryDataN1SmMessage, which is the NAS reject the UE has to be given: the JSON-only
// models hold n1SmMsg as a RefToBinaryData reference, not the bytes.
//
// The generated client leaves the body readable, so it is decoded here the same way the success
// path does. This mirrors decodeSuccessResponseBody rather than sharing its body deliberately,
// so that a fix for the error path cannot regress the success path.
//
// A decode that produced no jsonData counts as a failure. Every field on the wrappers is
// omitempty and neither validates on unmarshal, so any JSON object decodes into an empty
// wrapper - including the application/problem+json body TS 29.502 specifies for an error that
// carries no N1 message. Reporting success there would hand the caller a wrapper with nothing
// in it and a nil error, hiding the SMF's cause behind an unreadable N1 message; reporting
// failure leaves that body to openapi.ErrorModel, which is what handles it today.
func decodeErrorResponseBody[T any](httpResponse *http.Response) (*T, bool) {
	if httpResponse == nil || httpResponse.Body == nil {
		return nil, false
	}
	body, err := io.ReadAll(httpResponse.Body)
	if err != nil {
		return nil, false
	}
	if err = httpResponse.Body.Close(); err != nil {
		return nil, false
	}
	httpResponse.Body = io.NopCloser(bytes.NewBuffer(body))
	if len(body) == 0 {
		return nil, false
	}
	var target T
	if err = openapi.Decode(&target, body, httpResponse.Header.Get("Content-Type")); err != nil {
		return nil, false
	}
	wrapper, ok := any(&target).(interface{ HasJsonData() bool })
	if !ok || !wrapper.HasJsonData() {
		return nil, false
	}
	return &target, true
}

func decodeSuccessResponseBody(httpResponse *http.Response, target any) error {
	if httpResponse == nil || httpResponse.Body == nil {
		return fmt.Errorf("success response body is empty")
	}

	body, err := io.ReadAll(httpResponse.Body)
	if err != nil {
		return err
	}
	if err = httpResponse.Body.Close(); err != nil {
		return err
	}
	httpResponse.Body = io.NopCloser(bytes.NewBuffer(body))
	if len(body) == 0 {
		return nil
	}

	return openapi.Decode(target, body, httpResponse.Header.Get("Content-Type"))
}

func createBinaryPayloadTempFile(payload []byte) (*os.File, error) {
	if len(payload) == 0 {
		return nil, nil
	}

	tmpFile, err := os.CreateTemp("", "prefix")
	if err != nil {
		return nil, err
	}

	if _, err = tmpFile.Write(payload); err != nil {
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

func cleanupBinaryPayloadTempFile(tmpFile *os.File) {
	if tmpFile == nil {
		return
	}
	if err := os.Remove(tmpFile.Name()); err != nil {
		logger.ConsumerLog.Errorln(err)
	}
}

// Release SmContext Request

func SendReleaseSmContextRequest(ue *amf_context.AmfUe, smContext *amf_context.SmContext,
	cause *amf_context.CauseAll, n2SmInfoType models.N2SmInfoType,
	n2Info []byte,
) (detail *models.ProblemDetails, err error) {
	configuration := Nsmf_PDUSession.NewConfiguration()
	cfg := &configuration.Servers[0]
	if apiRootVar, exists := cfg.Variables["apiRoot"]; exists {
		apiRootVar.DefaultValue = smContext.SmfUri()
		cfg.Variables["apiRoot"] = apiRootVar
	}
	client := Nsmf_PDUSession.NewAPIClient(configuration)

	releaseData := buildReleaseSmContextRequest(ue, cause, n2SmInfoType, n2Info)

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	ctx, span := tracer.Start(ctx, "HTTP POST smf/sm-contexts/{smContextRef}/release")
	defer span.End()

	span.SetAttributes(
		attribute.String("http.method", "POST"),
		attribute.String("nf.target", "smf"),
		attribute.String("net.peer.name", smContext.SmfUri()),
	)

	apiReleaseSmContextRequest := client.IndividualSMContextAPI.ReleaseSmContext(ctx, smContext.SmContextRef())
	apiReleaseSmContextRequest = apiReleaseSmContextRequest.SmContextReleaseData(releaseData)
	_, response, err1 := client.IndividualSMContextAPI.ReleaseSmContextExecute(apiReleaseSmContextRequest)
	if response != nil {
		defer response.Body.Close()
	}

	if err1 == nil {
		ue.SmContextList.Delete(smContext.PduSessionID())
	} else if response != nil && response.Status == err1.Error() {
		if problem, ok := openapi.ErrorModel[models.ProblemDetails](err1); ok {
			detail = &problem
		} else {
			err = err1
		}
	} else {
		err = err1
	}
	return detail, err
}

func buildReleaseSmContextRequest(
	ue *amf_context.AmfUe, cause *amf_context.CauseAll, n2SmInfoType models.N2SmInfoType, n2Info []byte) (
	releaseData models.SmContextReleaseData,
) {
	if cause != nil {
		if cause.Cause != nil {
			releaseData.SetCause(*cause.Cause)
		}
		if cause.NgapCause != nil {
			releaseData.SetNgApCause(*cause.NgapCause)
		}
		if cause.Var5GmmCause != nil {
			releaseData.SetVar5gMmCauseValue(*cause.Var5GmmCause)
		}
	}
	if ue.TimeZone != "" {
		releaseData.SetUeTimeZone(ue.TimeZone)
	}
	if n2Info != nil {
		releaseData.SetN2SmInfoType(n2SmInfoType)
		releaseData.SetN2SmInfo(*models.NewRefToBinaryData(n2SmInfoId))
	}
	// TODO: other param(ueLocation...)
	return
}
