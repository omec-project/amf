// Copyright (C) 2026 Intel Corporation
// SPDX-License-Identifier: Apache-2.0

package callback

import (
	"encoding/json"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	amf_context "github.com/omec-project/amf/context"
	"github.com/omec-project/openapi/v2/models"
)

// The JSON's reference to the N1 message part carries the Content-ID the part is sent with
// (TS 29.571 clause 5.4.4.14), so a receiver that resolves the part through the reference finds
// it. Before, the JSON said "n1Msg" and the part was sent as "binaryDataN1Message".
func TestSendN1MessageNotifyAtAMFReAllocationReferencesPartContentID(t *testing.T) {
	var jsonContentID, partContentID string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer r.Body.Close()
		_, params, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
		if err != nil {
			t.Errorf("parse content type: %v", err)
			return
		}
		reader := multipart.NewReader(r.Body, params["boundary"])
		for {
			part, err := reader.NextPart()
			if err == io.EOF {
				break
			}
			if err != nil {
				t.Errorf("read part: %v", err)
				return
			}
			body, err := io.ReadAll(part)
			if err != nil {
				t.Errorf("read part body: %v", err)
				return
			}
			if strings.HasPrefix(part.Header.Get("Content-Type"), "application/json") {
				var notification models.N1MessageNotification
				if err = json.Unmarshal(body, &notification); err != nil {
					t.Errorf("decode notification: %v", err)
					return
				}
				container := notification.GetN1MessageContainer()
				content := container.GetN1MessageContent()
				jsonContentID = content.GetContentId()
				continue
			}
			partContentID = strings.Trim(part.Header.Get("Content-ID"), "<>")
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer server.Close()

	subscription := models.NewDefaultNotificationSubscription(models.NOTIFICATIONTYPE_N1_MESSAGES, server.URL+"/n1-message-notify")
	subscription.SetN1MessageClass(models.N1MESSAGECLASS__5_GMM)
	profile := models.NewNFProfileDiscoveryWithDefaults()
	profile.SetDefaultNotificationSubscriptions([]models.DefaultNotificationSubscription{*subscription})
	ue := &amf_context.AmfUe{TargetAmfProfile: profile}
	ueContext := models.NewUeContext()
	ueContext.SetSupi("imsi-208930100009701")
	container := models.NewRegistrationContextContainer(*ueContext, models.ACCESSTYPE__3_GPP_ACCESS, 1,
		*models.NewNullableGlobalRanNodeId(nil), "amf1", *models.NewUserLocation())

	SendN1MessageNotifyAtAMFReAllocation(ue, []byte{0x7e, 0x00, 0x41}, container)
	// Close waits for the handler to return, which orders its writes before the reads below.
	server.Close()

	if partContentID == "" {
		t.Fatal("no N1 message part with a Content-ID was sent")
	}
	if jsonContentID != partContentID {
		t.Errorf("JSON contentId %q does not name the part's Content-ID %q", jsonContentID, partContentID)
	}
}
