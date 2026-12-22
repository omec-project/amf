// Copyright 2019 free5GC.org
//
// SPDX-License-Identifier: Apache-2.0
//

package producer

import (
	"net/http"
	"reflect"
	"slices"

	"github.com/omec-project/amf/context"
	"github.com/omec-project/amf/logger"
	"github.com/omec-project/openapi/v2/models"
	"github.com/omec-project/openapi/v2/utils"
	"github.com/omec-project/util/httpwrapper"
)

const headerLocation = "Location"

// TS 29.518 5.2.2.5.1
func HandleAMFStatusChangeSubscribeRequest(request *httpwrapper.Request) *httpwrapper.Response {
	logger.CommLog.Info("Handle AMF Status Change Subscribe Request")

	subscriptionDataReq := request.Body.(models.SubscriptionDataAmf)

	subscriptionDataRsp, locationHeader, problemDetails := AMFStatusChangeSubscribeProcedure(subscriptionDataReq)
	if problemDetails != nil {
		return httpwrapper.NewResponse(int(problemDetails.GetStatus()), nil, problemDetails)
	}

	headers := http.Header{
		headerLocation: {locationHeader},
	}
	return httpwrapper.NewResponse(http.StatusCreated, headers, subscriptionDataRsp)
}

func AMFStatusChangeSubscribeProcedure(subscriptionDataReq models.SubscriptionDataAmf) (
	subscriptionDataRsp models.SubscriptionDataAmf, locationHeader string, problemDetails *models.ProblemDetails,
) {
	amfSelf := context.AMF_Self()

	for _, guami := range subscriptionDataReq.GetGuamiList() {
		for _, servedGumi := range amfSelf.ServedGuamiList {
			if reflect.DeepEqual(guami, servedGumi) {
				// AMF status is available
				subscriptionDataRsp.SetGuamiList(append(subscriptionDataRsp.GetGuamiList(), guami))
			}
		}
	}

	if subscriptionDataRsp.GetGuamiList() != nil {
		newSubscriptionID := amfSelf.NewAMFStatusSubscription(subscriptionDataReq)
		locationHeader = subscriptionDataReq.GetAmfStatusUri() + "/" + newSubscriptionID
		logger.CommLog.Infof("new AMF Status Subscription[%s]", newSubscriptionID)
		return
	} else {
		problemDetails = utils.ProblemDetailsUnspecified()
		return
	}
}

// TS 29.518 5.2.2.5.2
func HandleAMFStatusChangeUnSubscribeRequest(request *httpwrapper.Request) *httpwrapper.Response {
	logger.CommLog.Info("Handle AMF Status Change UnSubscribe Request")

	subscriptionID := request.Params["subscriptionId"]

	problemDetails := AMFStatusChangeUnSubscribeProcedure(subscriptionID)
	if problemDetails != nil {
		return httpwrapper.NewResponse(int(problemDetails.GetStatus()), nil, problemDetails)
	} else {
		return httpwrapper.NewResponse(http.StatusNoContent, nil, nil)
	}
}

func AMFStatusChangeUnSubscribeProcedure(subscriptionID string) (problemDetails *models.ProblemDetails) {
	amfSelf := context.AMF_Self()

	if _, ok := amfSelf.FindAMFStatusSubscription(subscriptionID); !ok {
		problemDetails = utils.ProblemDetailsWithCause("Subscription not found", http.StatusNotFound, "AMF status subscription not found", utils.CauseSubscriptionNotFound)
	} else {
		logger.CommLog.Debugf("Delete AMF status subscription[%s]", subscriptionID)
		amfSelf.DeleteAMFStatusSubscription(subscriptionID)
	}
	return
}

// TS 29.518 5.2.2.5.1.3
func HandleAMFStatusChangeSubscribeModify(request *httpwrapper.Request) *httpwrapper.Response {
	logger.CommLog.Info("Handle AMF Status Change Subscribe Modify Request")

	updateSubscriptionData := request.Body.(models.SubscriptionDataAmf)
	subscriptionID := request.Params["subscriptionId"]

	updatedSubscriptionData, problemDetails := AMFStatusChangeSubscribeModifyProcedure(subscriptionID,
		updateSubscriptionData)
	if problemDetails != nil {
		return httpwrapper.NewResponse(int(problemDetails.GetStatus()), nil, problemDetails)
	} else {
		return httpwrapper.NewResponse(http.StatusAccepted, nil, updatedSubscriptionData)
	}
}

func AMFStatusChangeSubscribeModifyProcedure(subscriptionID string, subscriptionData models.SubscriptionDataAmf) (
	*models.SubscriptionDataAmf, *models.ProblemDetails,
) {
	amfSelf := context.AMF_Self()

	if currentSubscriptionData, ok := amfSelf.FindAMFStatusSubscription(subscriptionID); !ok {
		return nil, utils.ProblemDetailsWithCause("Subscription not found", http.StatusNotFound, "AMF status subscription not found", utils.CauseSubscriptionNotFound)
	} else {
		logger.CommLog.Debugf("Modify AMF status subscription[%s]", subscriptionID)

		// A new list rather than the stored one resliced: the stored value shares its backing
		// array with what SendAmfStatusChangeNotify may be reading.
		currentSubscriptionData.SetGuamiList(slices.Clone(subscriptionData.GetGuamiList()))
		currentSubscriptionData.SetAmfStatusUri(subscriptionData.GetAmfStatusUri())

		// Stored by value, like NewAMFStatusSubscription does: FindAMFStatusSubscription and
		// SendAmfStatusChangeNotify assert models.SubscriptionDataAmf, not a pointer.
		amfSelf.AMFStatusSubscriptions.Store(subscriptionID, *currentSubscriptionData)
		return currentSubscriptionData, nil
	}
}
