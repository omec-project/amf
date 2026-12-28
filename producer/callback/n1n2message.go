// SPDX-FileCopyrightText: 2024 Intel Corporation
// Copyright 2019 free5GC.org
//
// SPDX-License-Identifier: Apache-2.0
//

package callback

import (
	"context"
	"fmt"
	"io"
	"os"
	"strconv"

	amf_context "github.com/omec-project/amf/context"
	"github.com/omec-project/amf/logger"
	"github.com/omec-project/openapi/v2/models"
)

var storeContextInDB = amf_context.StoreContextInDB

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

func cleanupTempBinaryFile(tmpFile *os.File) {
	if tmpFile == nil {
		return
	}
	if err := tmpFile.Close(); err != nil {
		logger.ProducerLog.Errorln(err)
	}
	if err := os.Remove(tmpFile.Name()); err != nil {
		logger.ProducerLog.Errorln(err)
	}
}

// SendN1N2TransferFailureNotification tells the sender of the UE's pending message that it could not
// be delivered (TS 29.518 clause 5.2.2.3.2). It must be called on the UE's event channel, and does not
// wait there for the sender's answer. It reports true if there is no one to tell. Otherwise the message
// is kept only to tell its sender, with the cause to give as its FailureCause: it is dropped once the
// sender has accepted the notification. If the sender does not, it may have been told after all, so
// the message is not to be delivered any more, and a later call sends the notification again.
func SendN1N2TransferFailureNotification(ue *amf_context.AmfUe, cause models.N1N2MessageTransferCause) bool {
	if ue.N1N2Message == nil {
		logger.CallbackLog.Warnln("N1N2 Message Transfer Failure Notification not sent")
		return true
	}
	n1n2Message := ue.N1N2Message
	requestData, _ := n1n2Message.Request.GetJsonDataOk()
	uri := requestData.GetN1n2FailureTxfNotifURI()
	if n1n2Message.Status != models.N1N2MESSAGETRANSFERCAUSE_ATTEMPTING_TO_REACH_UE || uri == "" {
		logger.CallbackLog.Warnln("N1N2 Message Transfer Failure Notification not sent")
		return true
	}

	if n1n2Message.FailureCause == "" {
		n1n2Message.FailureCause = cause
	}
	if n1n2Message.Notifying {
		return false
	}
	n1n2Message.Notifying = true
	notification := *models.NewN1N2MsgTxfrFailureNotification(n1n2Message.FailureCause, n1n2Message.ResourceUri)
	go func() {
		httpResponse, err := postCallbackJSON(context.Background(), uri, notification)
		defer closeCallbackResponseBody(httpResponse)
		accepted := err == nil && httpResponse != nil && httpResponse.StatusCode < 300
		if !accepted {
			logCallbackResponseError(httpResponse, err)
		}
		ue.RunSerialized(func() {
			n1n2Message.Notifying = false
			// Another message may have been queued for the UE in the meantime.
			if accepted && ue.N1N2Message == n1n2Message {
				ue.N1N2Message = nil
			}
			// A context stored while the answer was awaited still has the message, even if another one has
			// replaced it since. If the UE has another context by now, that one is what is to be stored.
			if held, _ := amf_context.AMF_Self().UePool.Load(ue.GetSupi()); held == ue {
				storeContextInDB(ue)
			}
		})
	}()
	return false
}

func SendN1MessageNotify(ue *amf_context.AmfUe, n1class models.N1MessageClass, n1Msg []byte,
	registerContext *models.RegistrationContextContainer,
) {
	ue.N1N2MessageSubscription.Range(func(key, value any) bool {
		subscriptionID := key.(int64)
		subscription := value.(models.UeN1N2InfoSubscriptionCreateData)

		if subscription.GetN1NotifyCallbackUri() != "" && subscription.GetN1MessageClass() == n1class {
			tmpFile, err := createTempBinaryFile(n1Msg)
			if err != nil {
				logger.ProducerLog.Errorln(fmt.Errorf("create N1 message temp file: %w", err))
				return true
			}
			defer cleanupTempBinaryFile(tmpFile)

			jsonData := models.N1MessageNotification{
				N1MessageContainer: *models.NewN1MessageContainer(
					subscription.GetN1MessageClass(), *models.NewRefToBinaryData(n1MessageContentID)),
				RegistrationCtxtContainer: registerContext,
			}
			jsonData.SetN1NotifySubscriptionId(strconv.Itoa(int(subscriptionID)))

			n1MessageNotifyRequest := models.NewN1MessageNotifyRequest()
			n1MessageNotifyRequest.SetJsonData(jsonData)
			n1MessageNotifyRequest.SetBinaryDataN1Message(tmpFile)
			httpResponse, err := postCallbackMultipart(context.Background(), subscription.GetN1NotifyCallbackUri(), n1MessageNotifyRequest)
			defer closeCallbackResponseBody(httpResponse)
			logCallbackResponseError(httpResponse, err)
		}
		return true
	})
}

// n1MessageContentID is the Content-ID that openapi.MultipartEncode gives the N1 message part of
// an N1MessageNotifyRequest: the model fixes it to the field name. The JSON's contentId must
// carry that value (TS 29.571 clause 5.4.4.14), so a receiver that resolves the part through
// the JSON reference finds it.
const n1MessageContentID = "binaryDataN1Message"

// TS 29.518 5.2.2.3.5.2
func SendN1MessageNotifyAtAMFReAllocation(
	ue *amf_context.AmfUe, n1Msg []byte, registerContext *models.RegistrationContextContainer,
) {
	var callbackUri string
	for _, subscription := range ue.TargetAmfProfile.GetDefaultNotificationSubscriptions() {
		if subscription.GetNotificationType() == models.NOTIFICATIONTYPE_N1_MESSAGES &&
			subscription.GetN1MessageClass() == models.N1MESSAGECLASS__5_GMM {
			callbackUri = subscription.GetCallbackUri()
			break
		}
	}

	tmpFile, err := createTempBinaryFile(n1Msg)
	if err != nil {
		logger.ProducerLog.Errorln(fmt.Errorf("create AMF re-allocation N1 message temp file: %w", err))
		return
	}
	defer cleanupTempBinaryFile(tmpFile)

	jsonData := models.N1MessageNotification{
		N1MessageContainer: *models.NewN1MessageContainer(
			models.N1MESSAGECLASS__5_GMM, *models.NewRefToBinaryData(n1MessageContentID)),
		RegistrationCtxtContainer: registerContext,
	}

	n1MessageNotifyRequest := models.NewN1MessageNotifyRequest()
	n1MessageNotifyRequest.SetJsonData(jsonData)
	n1MessageNotifyRequest.SetBinaryDataN1Message(tmpFile)
	httpResponse, err := postCallbackMultipart(context.Background(), callbackUri, n1MessageNotifyRequest)
	defer closeCallbackResponseBody(httpResponse)
	logCallbackResponseError(httpResponse, err)
}
