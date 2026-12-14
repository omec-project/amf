// SPDX-FileCopyrightText: 2021 Open Networking Foundation <info@opennetworking.org>
// Copyright 2019 free5GC.org
//
// SPDX-License-Identifier: Apache-2.0
//

package consumer

import (
	"context"
	"fmt"
	"time"

	amf_context "github.com/omec-project/amf/context"
	"github.com/omec-project/amf/factory"
	"github.com/omec-project/amf/logger"
	"github.com/omec-project/openapi/v2"
	"github.com/omec-project/openapi/v2/Nudm_UECM"
	"github.com/omec-project/openapi/v2/models"
	"go.opentelemetry.io/otel/attribute"
)

func ensureRatType(ue *amf_context.AmfUe, accessType models.AccessType) models.RatType {
	if ratType := ue.GetRatType(); ratType != "" {
		return ratType
	}

	var ratType models.RatType
	switch accessType {
	case models.ACCESSTYPE__3_GPP_ACCESS:
		ratType = models.RATTYPE_NR
	case models.ACCESSTYPE_NON_3_GPP_ACCESS:
		ratType = models.RATTYPE_WLAN
	}
	ue.SetRatType(ratType)

	return ratType
}

// imsVoPsIndication returns the "Homogeneous Support of IMS Voice over PS
// Sessions" indication sent to the UDM in Nudm_UECM_Registration (TS 23.501
// clause 5.16.3.3, TS 29.503 clause 6.2.6.3.4).
//
// The AMF evaluates IMS voice over PS support (TS 23.501 clauses 5.16.3.2 and
// 5.16.3.2a) from a single AMF-wide setting, which it also signals to the UE in
// the 5GS network feature support IE of the Registration Accept for both
// access types (see gmm/message BuildRegistrationAccept). Support is therefore
// the same in every TA served by this AMF, i.e. always homogeneous. When the
// 5GS network feature support IE is disabled the AMF never indicates support
// to the UE, so no TA supports IMS voice over PS (TS 23.501 clause 5.16.3.3,
// NOTE).
func imsVoPsIndication() models.ImsVoPs {
	cfg := factory.AmfConfig.Configuration
	if cfg != nil && cfg.Get5gsNwFeatSuppEnable() && cfg.Get5gsNwFeatSuppImsVoPS()&1 == 1 {
		return models.IMSVOPS_HOMOGENEOUS_SUPPORT
	}
	return models.IMSVOPS_HOMOGENEOUS_NON_SUPPORT
}

// deregCallbackUri returns the URI on which this AMF receives the UDM's
// Nudm_UECM_DeregistrationNotification for the UE (TS 29.503 clause 5.3.2.2.2,
// TS 23.502 clause 4.2.2.2.2 step 14d). It is mandatory in both AMF registrations
// (TS 29.503 clauses 6.2.6.2.2 and 6.2.6.2.3) and served by
// httpcallback's DeregistrationNotify route.
func deregCallbackUri(supi string) string {
	return fmt.Sprintf("%s/namf-callback/v1/%s/deregistration-notify", amf_context.AMF_Self().GetSbiUri(), supi)
}

func UeCmRegistration(ctx context.Context, ue *amf_context.AmfUe, accessType models.AccessType, initialRegistrationInd bool) (
	*models.ProblemDetails, error,
) {
	configuration := Nudm_UECM.NewConfiguration()
	serverConfig := &configuration.Servers[0]
	if apiRootVar, exists := serverConfig.Variables["apiRoot"]; exists {
		apiRootVar.DefaultValue = ue.NudmUECMUri
		serverConfig.Variables["apiRoot"] = apiRootVar
	}
	client := Nudm_UECM.NewAPIClient(configuration)

	amfSelf := amf_context.AMF_Self()

	switch accessType {
	case models.ACCESSTYPE__3_GPP_ACCESS:
		ratType := ensureRatType(ue, accessType)
		registrationData := models.Amf3GppAccessRegistration{
			AmfInstanceId: amfSelf.NfId,
			Guami:         amfSelf.ServedGuamiList[0],
			RatType:       ratType,
		}
		registrationData.SetInitialRegistrationInd(initialRegistrationInd)
		registrationData.SetDeregCallbackUri(deregCallbackUri(ue.GetSupi()))
		registrationData.SetImsVoPs(imsVoPsIndication())
		gppAccessCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
		defer cancel()

		gppAccessCtx, span := tracer.Start(gppAccessCtx, "HTTP PUT udm/{ueId}/registrations/amf-3gpp-access")
		defer span.End()

		span.SetAttributes(
			attribute.String("http.method", "PUT"),
			attribute.String("nf.target", "udm"),
			attribute.String("net.peer.name", ue.NudmUECMUri),
			attribute.String("udm.supi", ue.GetSupi()),
			attribute.String("plmn.id", ue.PlmnId.GetMcc()+ue.PlmnId.GetMnc()),
		)

		apiCall3GppRegistrationRequest := client.AMFRegistrationFor3GPPAccessAPI.Call3GppRegistration(gppAccessCtx, ue.GetSupi())
		apiCall3GppRegistrationRequest = apiCall3GppRegistrationRequest.Amf3GppAccessRegistration(registrationData)
		_, httpResp, localErr := client.AMFRegistrationFor3GPPAccessAPI.Call3GppRegistrationExecute(apiCall3GppRegistrationRequest)
		if httpResp != nil {
			defer func() {
				if closeErr := httpResp.Body.Close(); closeErr != nil {
					logger.ConsumerLog.Errorf("UeCmRegistration 3GPP response body cannot close: %+v", closeErr)
				}
			}()
		}
		if localErr == nil {
			return nil, nil
		} else if httpResp != nil {
			if httpResp.Status != localErr.Error() {
				return nil, localErr
			}
			if problem, ok := openapi.ErrorModel[models.ProblemDetails](localErr); ok {
				return &problem, nil
			}
			return nil, localErr
		} else {
			return nil, openapi.ReportError("server no response")
		}

	case models.ACCESSTYPE_NON_3_GPP_ACCESS:
		ratType := ensureRatType(ue, accessType)
		registrationData := models.AmfNon3GppAccessRegistration{
			AmfInstanceId: amfSelf.NfId,
			Guami:         amfSelf.ServedGuamiList[0],
			RatType:       ratType,
		}
		// imsVoPs is mandatory for non-3GPP access (TS 29.503 clause 6.2.6.2.3). The
		// AMF indicates IMS voice over PS over non-3GPP access to the UE from the same
		// setting (TS 23.501 clause 5.16.3.2a), so report the same homogeneous value.
		registrationData.SetImsVoPs(imsVoPsIndication())
		registrationData.SetDeregCallbackUri(deregCallbackUri(ue.GetSupi()))

		non3gppAccessCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
		defer cancel()

		non3gppAccessCtx, span := tracer.Start(non3gppAccessCtx, "HTTP PUT udm/{ueId}/registrations/amf-non-3gpp-access")
		defer span.End()

		span.SetAttributes(
			attribute.String("http.method", "PUT"),
			attribute.String("nf.target", "udm"),
			attribute.String("net.peer.name", ue.NudmUECMUri),
			attribute.String("udm.supi", ue.GetSupi()),
			attribute.String("plmn.id", ue.PlmnId.GetMcc()+ue.PlmnId.GetMnc()),
		)

		apiNon3GppRegistrationRequest := client.AMFRegistrationForNon3GPPAccessAPI.Non3GppRegistration(non3gppAccessCtx, ue.GetSupi())
		apiNon3GppRegistrationRequest = apiNon3GppRegistrationRequest.AmfNon3GppAccessRegistration(registrationData)
		_, httpResp, localErr := client.AMFRegistrationForNon3GPPAccessAPI.Non3GppRegistrationExecute(apiNon3GppRegistrationRequest)
		if httpResp != nil {
			defer func() {
				if closeErr := httpResp.Body.Close(); closeErr != nil {
					logger.ConsumerLog.Errorf("UeCmRegistration non-3GPP response body cannot close: %+v", closeErr)
				}
			}()
		}
		if localErr == nil {
			return nil, nil
		} else if httpResp != nil {
			if httpResp.Status != localErr.Error() {
				return nil, localErr
			}
			if problem, ok := openapi.ErrorModel[models.ProblemDetails](localErr); ok {
				return &problem, nil
			}
			return nil, localErr
		} else {
			return nil, openapi.ReportError("server no response")
		}
	}

	return nil, nil
}
