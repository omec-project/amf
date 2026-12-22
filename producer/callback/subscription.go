// SPDX-FileCopyrightText: 2024 Intel Corporation
// Copyright 2019 free5GC.org
//
// SPDX-License-Identifier: Apache-2.0
//

package callback

import (
	"context"
	"reflect"

	amf_context "github.com/omec-project/amf/context"
	"github.com/omec-project/amf/logger"
	"github.com/omec-project/openapi/v2/models"
)

func SendAmfStatusChangeNotify(amfStatus models.StatusChange, guamiList []models.Guami) {
	amfSelf := amf_context.AMF_Self()

	amfSelf.AMFStatusSubscriptions.Range(func(key, value any) bool {
		subscriptionData := value.(models.SubscriptionDataAmf)
		var availableGuamis []models.Guami
		for _, guami := range guamiList {
			for _, subGumi := range subscriptionData.GetGuamiList() {
				if reflect.DeepEqual(guami, subGumi) {
					// AMF status is available
					availableGuamis = append(availableGuamis, guami)
				}
			}
		}

		amfStatusInfo := models.NewAmfStatusInfo(availableGuamis, amfStatus)
		amfStatusNotification := models.NewAmfStatusChangeNotification([]models.AmfStatusInfo{*amfStatusInfo})

		logger.ProducerLog.Infof("[AMF] Send Amf Status Change Notify to %s", subscriptionData.GetAmfStatusUri())
		httpResponse, err := postCallbackJSON(context.Background(), subscriptionData.GetAmfStatusUri(), *amfStatusNotification)
		defer closeCallbackResponseBody(httpResponse)
		logCallbackResponseError(httpResponse, err)
		return true
	})
}
