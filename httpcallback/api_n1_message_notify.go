// Copyright (C) 2026 Intel Corporation
// Copyright 2019 free5GC.org
// SPDX-License-Identifier: Apache-2.0

package httpcallback

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"

	"github.com/gin-gonic/gin"
	"github.com/omec-project/amf/logger"
	"github.com/omec-project/amf/producer"
	"github.com/omec-project/amf/util"
	"github.com/omec-project/openapi/v2"
	"github.com/omec-project/openapi/v2/models"
	"github.com/omec-project/openapi/v2/utils"
	"github.com/omec-project/util/httpwrapper"
)

const missingAnN2ApIdDetail = "Missing IE [AnN2ApId] in RegistrationCtxtContainer"

var errMissingAnN2ApId = errors.New("missing anN2ApId")

// anN2ApIdMissing reports whether a notification's registration context container lacks
// anN2ApId or has it null. The IE is mandatory (TS 29.518 clause 6.1.6.2.20), and the generated
// model decodes either case as 0, which is a valid RAN UE NGAP ID: the producer would attach the
// context to whichever UE holds 0. A notification without the container is left to the producer.
func anN2ApIdMissing(notificationJSON []byte) bool {
	var probe struct {
		RegistrationCtxtContainer *struct {
			AnN2ApId json.RawMessage `json:"anN2ApId"`
		} `json:"registrationCtxtContainer"`
	}
	if err := json.Unmarshal(notificationJSON, &probe); err != nil || probe.RegistrationCtxtContainer == nil {
		return false
	}
	anN2ApId := bytes.TrimSpace(probe.RegistrationCtxtContainer.AnN2ApId)
	return len(anN2ApId) == 0 || bytes.Equal(anN2ApId, []byte("null"))
}

// HTTPN1MessageNotify receives Namf_Communication_N1MessageNotify. The producer takes the
// multipart wrapper (N1MessageNotification plus the N1 message part), which is what this AMF
// itself sends at AMF re-allocation; a JSON-only body is wrapped without a binary part.
func HTTPN1MessageNotify(c *gin.Context) {
	var n1MessageNotifyRequest models.N1MessageNotifyRequest

	requestBody, err := c.GetRawData()
	if err != nil {
		logger.CallbackLog.Errorf("Get Request Body error: %+v", err)
		problemDetail := utils.ProblemDetailsSystemFailure(err.Error())
		c.JSON(http.StatusInternalServerError, problemDetail)
		return
	}

	var notificationJSON []byte
	// Media types are case-insensitive (RFC 9110 section 8.3.1): MediaType returns the media type
	// in lower case, and Decode accepts the header in any case.
	contentType := c.GetHeader("Content-Type")
	mediaType, err := openapi.MediaType(contentType)
	if err == nil {
		switch mediaType {
		case openapi.MediaTypeJSON:
			notificationJSON = requestBody
			n1MessageNotification := models.NewN1MessageNotificationWithDefaults()
			if err = openapi.Decode(n1MessageNotification, requestBody, contentType); err == nil {
				n1MessageNotifyRequest.SetJsonData(*n1MessageNotification)
			}
		case openapi.MediaTypeMultipartRelated:
			if err = openapi.Decode(&n1MessageNotifyRequest, requestBody, contentType); err == nil {
				// The jsonData part again, undecoded, through the same part matching.
				var rawParts struct {
					JsonData *json.RawMessage `json:"jsonData"`
				}
				if err = openapi.Decode(&rawParts, requestBody, contentType); err == nil && rawParts.JsonData != nil {
					notificationJSON = *rawParts.JsonData
				}
			}
		default:
			err = fmt.Errorf("wrong content type %q", contentType)
		}
	}
	if err == nil && anN2ApIdMissing(notificationJSON) {
		err = errMissingAnN2ApId
	}
	if err != nil {
		// A part decoded before the failure may have left a temp file behind.
		if cleanupErr := util.CleanupBinaryTempFile(n1MessageNotifyRequest.GetBinaryDataN1Message()); cleanupErr != nil {
			logger.CallbackLog.Warnf("could not remove an N1 message temp file: %+v", cleanupErr)
		}
		if errors.Is(err, errMissingAnN2ApId) {
			c.JSON(http.StatusBadRequest, utils.ProblemDetailsMandatoryIeMissing(missingAnN2ApIdDetail))
			return
		}
		problemDetail := "[Request Body] " + err.Error()
		rsp := utils.ProblemDetailsMalformedRequestSyntax(problemDetail)
		logger.CallbackLog.Errorln(problemDetail)
		c.JSON(http.StatusBadRequest, rsp)
		return
	}

	req := httpwrapper.NewRequest(c.Request, n1MessageNotifyRequest)

	rsp := producer.HandleN1MessageNotify(req)

	responseBody, err := openapi.SetBody(rsp.Body, "application/json")
	if err != nil {
		logger.CallbackLog.Errorln(err)
		problemDetails := utils.ProblemDetailsSystemFailure(err.Error())
		c.JSON(http.StatusInternalServerError, problemDetails)
	} else {
		c.Data(rsp.Status, "application/json", responseBody.Bytes())
	}
}
