// SPDX-FileCopyrightText: 2021 Open Networking Foundation <info@opennetworking.org>
// Copyright 2019 free5GC.org
//
// SPDX-License-Identifier: Apache-2.0
//

package consumer

import (
	"context"
	"time"

	amf_context "github.com/omec-project/amf/context"
	"github.com/omec-project/amf/logger"
	"github.com/omec-project/openapi/v2"
	"github.com/omec-project/openapi/v2/Nudm_SDM"
	"github.com/omec-project/openapi/v2/models"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
)

var tracer = otel.Tracer("amf/consumer")

func PutUpuAck(ctx context.Context, ue *amf_context.AmfUe, upuMacIue string) error {
	ctx, span := tracer.Start(ctx, "HTTP PUT udm/{supi}/am-data/upu-ack")
	defer span.End()

	span.SetAttributes(
		attribute.String("http.method", "PUT"),
		attribute.String("nf.target", "udm"),
		attribute.String("net.peer.name", ue.NudmSDMUri),
		attribute.String("udm.supi", ue.GetSupi()),
		attribute.String("plmn.id", ue.PlmnId.GetMcc()+ue.PlmnId.GetMnc()),
		attribute.String("upu.mac.iue", upuMacIue),
	)

	configuration := Nudm_SDM.NewConfiguration()
	serverConfig := &configuration.Servers[0]
	if apiRootVar, exists := serverConfig.Variables["apiRoot"]; exists {
		apiRootVar.DefaultValue = ue.NudmSDMUri
		serverConfig.Variables["apiRoot"] = apiRootVar
	}
	client := Nudm_SDM.NewAPIClient(configuration)

	ackInfo := models.NewAcknowledgeInfoWithDefaults()
	ackInfo.SetUpuMacIue(upuMacIue)

	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	apiUpuAckRequest := client.ProvidingAcknowledgementOfUEParametersUpdateAPI.UpuAck(ctx, ue.GetSupi())
	apiUpuAckRequest = apiUpuAckRequest.AcknowledgeInfo(*ackInfo)
	httpResp, err := client.ProvidingAcknowledgementOfUEParametersUpdateAPI.UpuAckExecute(apiUpuAckRequest)
	if httpResp != nil {
		defer func() {
			if closeErr := httpResp.Body.Close(); closeErr != nil {
				logger.ConsumerLog.Errorf("PutUpuAck response body cannot close: %+v", closeErr)
			}
		}()
	}
	return err
}

func SDMGetAmData(ctx context.Context, ue *amf_context.AmfUe) (problemDetails *models.ProblemDetails, err error) {
	ctx, span := tracer.Start(ctx, "HTTP GET udm/{supi}/am-data")
	defer span.End()

	span.SetAttributes(
		attribute.String("http.method", "GET"),
		attribute.String("nf.target", "udm"),
		attribute.String("net.peer.name", ue.NudmSDMUri),
		attribute.String("udm.supi", ue.GetSupi()),
		attribute.String("plmn.id", ue.PlmnId.GetMcc()+ue.PlmnId.GetMnc()),
	)

	configuration := Nudm_SDM.NewConfiguration()
	serverConfig := &configuration.Servers[0]
	if apiRootVar, exists := serverConfig.Variables["apiRoot"]; exists {
		apiRootVar.DefaultValue = ue.NudmSDMUri
		serverConfig.Variables["apiRoot"] = apiRootVar
	}
	client := Nudm_SDM.NewAPIClient(configuration)

	plmnId := models.NewPlmnIdNid(ue.PlmnId.GetMcc(), ue.PlmnId.GetMnc())

	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()

	apiGetAmDataRequest := client.AccessAndMobilitySubscriptionDataRetrievalAPI.GetAmData(ctx, ue.GetSupi())
	apiGetAmDataRequest = apiGetAmDataRequest.PlmnId(*plmnId)
	data, httpResp, localErr := client.AccessAndMobilitySubscriptionDataRetrievalAPI.GetAmDataExecute(apiGetAmDataRequest)
	if httpResp != nil {
		defer func() {
			if closeErr := httpResp.Body.Close(); closeErr != nil {
				logger.ConsumerLog.Errorf("SDMGetAmData response body cannot close: %+v", closeErr)
			}
		}()
	}
	if localErr == nil {
		ue.AccessAndMobilitySubscriptionData = data
		if gpsis := data.GetGpsis(); len(gpsis) > 0 {
			ue.SetGpsi(gpsis[0]) // TODO: select GPSI
		} else {
			ue.SetGpsi("") // No GPSI associated with the UE, so clearing GPSI to avoid stale values
		}
	} else if httpResp != nil {
		if httpResp.Status != localErr.Error() {
			err = localErr
			return problemDetails, err
		}
		if problem, ok := openapi.ErrorModel[models.ProblemDetails](localErr); ok {
			problemDetails = &problem
		} else {
			err = localErr
		}
	} else {
		err = openapi.ReportError("server no response")
	}
	return problemDetails, err
}

func SDMGetSmfSelectData(ctx context.Context, ue *amf_context.AmfUe) (problemDetails *models.ProblemDetails, err error) {
	ctx, span := tracer.Start(ctx, "HTTP GET udm/{supi}/smf-select-data")
	defer span.End()

	span.SetAttributes(
		attribute.String("http.method", "GET"),
		attribute.String("nf.target", "udm"),
		attribute.String("net.peer.name", ue.NudmSDMUri),
		attribute.String("udm.supi", ue.GetSupi()),
		attribute.String("plmn.id", ue.PlmnId.GetMcc()+ue.PlmnId.GetMnc()),
	)

	configuration := Nudm_SDM.NewConfiguration()
	serverConfig := &configuration.Servers[0]
	if apiRootVar, exists := serverConfig.Variables["apiRoot"]; exists {
		apiRootVar.DefaultValue = ue.NudmSDMUri
		serverConfig.Variables["apiRoot"] = apiRootVar
	}
	client := Nudm_SDM.NewAPIClient(configuration)

	plmnId := models.NewPlmnId(ue.PlmnId.GetMcc(), ue.PlmnId.GetMnc())
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	apiGetSmfSelDataRequest := client.SMFSelectionSubscriptionDataRetrievalAPI.GetSmfSelData(ctx, ue.GetSupi())
	apiGetSmfSelDataRequest = apiGetSmfSelDataRequest.PlmnId(*plmnId)
	data, httpResp, localErr := client.SMFSelectionSubscriptionDataRetrievalAPI.GetSmfSelDataExecute(apiGetSmfSelDataRequest)
	if httpResp != nil {
		defer func() {
			if closeErr := httpResp.Body.Close(); closeErr != nil {
				logger.ConsumerLog.Errorf("SDMGetSmfSelectData response body cannot close: %+v", closeErr)
			}
		}()
	}
	if localErr == nil {
		ue.SmfSelectionData = data
	} else if httpResp != nil {
		if httpResp.Status != localErr.Error() {
			err = localErr
			return problemDetails, err
		}
		if problem, ok := openapi.ErrorModel[models.ProblemDetails](localErr); ok {
			problemDetails = &problem
		} else {
			err = localErr
		}
	} else {
		err = openapi.ReportError("server no response")
	}

	return problemDetails, err
}

func SDMGetUeContextInSmfData(ctx context.Context, ue *amf_context.AmfUe) (problemDetails *models.ProblemDetails, err error) {
	ctx, span := tracer.Start(ctx, "HTTP GET udm/{supi}/ue-context-in-smf-data")
	defer span.End()

	span.SetAttributes(
		attribute.String("http.method", "GET"),
		attribute.String("nf.target", "udm"),
		attribute.String("net.peer.name", ue.NudmSDMUri),
		attribute.String("udm.supi", ue.GetSupi()),
		attribute.String("plmn.id", ue.PlmnId.GetMcc()+ue.PlmnId.GetMnc()),
	)

	configuration := Nudm_SDM.NewConfiguration()
	serverConfig := &configuration.Servers[0]
	if apiRootVar, exists := serverConfig.Variables["apiRoot"]; exists {
		apiRootVar.DefaultValue = ue.NudmSDMUri
		serverConfig.Variables["apiRoot"] = apiRootVar
	}
	client := Nudm_SDM.NewAPIClient(configuration)
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()

	apiGetUeCtxInSmfDataRequest := client.UEContextInSMFDataRetrievalAPI.GetUeCtxInSmfData(ctx, ue.GetSupi())
	data, httpResp, localErr := client.UEContextInSMFDataRetrievalAPI.GetUeCtxInSmfDataExecute(apiGetUeCtxInSmfDataRequest)
	if httpResp != nil {
		defer func() {
			if closeErr := httpResp.Body.Close(); closeErr != nil {
				logger.ConsumerLog.Errorf("SDMGetUeContextInSmfData response body cannot close: %+v", closeErr)
			}
		}()
	}
	if localErr == nil {
		ue.UeContextInSmfData = data
	} else if httpResp != nil {
		if httpResp.Status != localErr.Error() {
			err = localErr
			return problemDetails, err
		}
		if problem, ok := openapi.ErrorModel[models.ProblemDetails](localErr); ok {
			problemDetails = &problem
		} else {
			err = localErr
		}
	} else {
		err = openapi.ReportError("server no response")
	}

	return problemDetails, err
}

func SDMSubscribe(ctx context.Context, ue *amf_context.AmfUe) (problemDetails *models.ProblemDetails, err error) {
	ctx, span := tracer.Start(ctx, "HTTP POST udm/{supi}/sdm-subscriptions")
	defer span.End()

	span.SetAttributes(
		attribute.String("http.method", "POST"),
		attribute.String("nf.target", "udm"),
		attribute.String("net.peer.name", ue.NudmSDMUri),
		attribute.String("udm.supi", ue.GetSupi()),
		attribute.String("plmn.id", ue.PlmnId.GetMcc()+ue.PlmnId.GetMnc()),
	)

	configuration := Nudm_SDM.NewConfiguration()
	serverConfig := &configuration.Servers[0]
	if apiRootVar, exists := serverConfig.Variables["apiRoot"]; exists {
		apiRootVar.DefaultValue = ue.NudmSDMUri
		serverConfig.Variables["apiRoot"] = apiRootVar
	}
	client := Nudm_SDM.NewAPIClient(configuration)

	amfSelf := amf_context.AMF_Self()
	sdmSubscription := models.SdmSubscription{
		NfInstanceId: amfSelf.NfId,
		PlmnId:       &ue.PlmnId,
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()

	apiSubscribeRequest := client.SubscriptionCreationAPI.Subscribe(ctx, ue.GetSupi())
	apiSubscribeRequest = apiSubscribeRequest.SdmSubscription(sdmSubscription)
	_, httpResp, localErr := client.SubscriptionCreationAPI.SubscribeExecute(apiSubscribeRequest)
	if httpResp != nil {
		defer func() {
			if closeErr := httpResp.Body.Close(); closeErr != nil {
				logger.ConsumerLog.Errorf("SDMSubscribe response body cannot close: %+v", closeErr)
			}
		}()
	}
	if localErr == nil {
		return nil, nil
	} else if httpResp != nil {
		if httpResp.Status != localErr.Error() {
			err = localErr
			return problemDetails, err
		}
		if problem, ok := openapi.ErrorModel[models.ProblemDetails](localErr); ok {
			problemDetails = &problem
		} else {
			err = localErr
		}
	} else {
		err = openapi.ReportError("server no response")
	}
	return problemDetails, err
}

func SDMGetSliceSelectionSubscriptionData(ctx context.Context, ue *amf_context.AmfUe) (problemDetails *models.ProblemDetails, err error) {
	ctx, span := tracer.Start(ctx, "HTTP GET udm/{supi}/nssai")
	defer span.End()

	span.SetAttributes(
		attribute.String("http.method", "GET"),
		attribute.String("nf.target", "udm"),
		attribute.String("net.peer.name", ue.NudmSDMUri),
		attribute.String("udm.supi", ue.GetSupi()),
		attribute.String("plmn.id", ue.PlmnId.GetMcc()+ue.PlmnId.GetMnc()),
	)

	configuration := Nudm_SDM.NewConfiguration()
	serverConfig := &configuration.Servers[0]
	if apiRootVar, exists := serverConfig.Variables["apiRoot"]; exists {
		apiRootVar.DefaultValue = ue.NudmSDMUri
		serverConfig.Variables["apiRoot"] = apiRootVar
	}
	client := Nudm_SDM.NewAPIClient(configuration)

	plmnId := models.NewPlmnId(ue.PlmnId.GetMcc(), ue.PlmnId.GetMnc())
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	apiGetNSSAIRequest := client.SliceSelectionSubscriptionDataRetrievalAPI.GetNSSAI(ctx, ue.GetSupi())
	apiGetNSSAIRequest = apiGetNSSAIRequest.PlmnId(*plmnId)
	nssai, httpResp, localErr := client.SliceSelectionSubscriptionDataRetrievalAPI.GetNSSAIExecute(apiGetNSSAIRequest)
	if httpResp != nil {
		defer func() {
			if closeErr := httpResp.Body.Close(); closeErr != nil {
				logger.ConsumerLog.Errorf("SDMGetSliceSelectionSubscriptionData response body cannot close: %+v", closeErr)
			}
		}()
	}

	// Four outcomes have to be told apart, and only two of them were handled. A nil
	// body is not an error to the generated client -- an empty or contentless response
	// yields (nil, resp, nil) -- so ranging over the result killed the process rather
	// than failing this one registration. Guarding only that range then sent the same
	// case into the error branch below, where localErr.Error() dereferences a nil
	// error and kills it just the same, one line further down.
	if localErr == nil && nssai == nil {
		// The subscriber has no slice-selection data. Nothing to add, and nothing
		// wrong: leave SubscribedNssai as it is and report no error.
		return problemDetails, err
	}

	if localErr == nil {
		for _, defaultSnssai := range nssai.GetDefaultSingleNssais() {
			// A literal keeps Sd absent when the UDM sent none.
			sd, _ := defaultSnssai.GetSdOk()
			subscribedSnssai := models.NewSubscribedSnssai(models.Snssai{
				Sst: defaultSnssai.GetSst(),
				Sd:  sd,
			})
			subscribedSnssai.SetDefaultIndication(true)
			ue.SubscribedNssai = append(ue.SubscribedNssai, *subscribedSnssai)
		}
		for _, snssai := range nssai.GetSingleNssais() {
			// A literal keeps Sd absent when the UDM sent none.
			sd, _ := snssai.GetSdOk()
			subscribedSnssai := models.NewSubscribedSnssai(models.Snssai{
				Sst: snssai.GetSst(),
				Sd:  sd,
			})
			subscribedSnssai.SetDefaultIndication(false)
			ue.SubscribedNssai = append(ue.SubscribedNssai, *subscribedSnssai)
		}
	} else if httpResp != nil {
		problem, ok := openapi.ErrorModel[models.ProblemDetails](localErr)
		if !ok {
			// No body, or one that would not decode
			// The status still answers; keep the raw error as detail so it is not lost
			problem.SetDetail(localErr.Error())
		}
		problem.SetStatus(int32(httpResp.StatusCode))
		problemDetails = &problem
	} else {
		err = openapi.ReportError("Could not contact UDM at %v, %+v", ue.NudmSDMUri, localErr)
	}
	return problemDetails, err
}
