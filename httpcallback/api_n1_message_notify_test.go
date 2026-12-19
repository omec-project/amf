// Copyright (C) 2026 Intel Corporation
// SPDX-License-Identifier: Apache-2.0

package httpcallback

import (
	"bytes"
	"encoding/json"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/textproto"
	"os"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/omec-project/openapi/v2"
	"github.com/omec-project/openapi/v2/models"
	"github.com/omec-project/openapi/v2/utils"
)

const (
	jsonEncoding      = "json"
	multipartEncoding = "multipart"
)

// notificationWithNullRanNodeId is an N1 message notification whose mandatory ranNodeId
// (TS 29.518 clause 6.1.6.2.20) is null.
func notificationWithNullRanNodeId(t *testing.T) []byte {
	t.Helper()
	ueContext := models.NewUeContext()
	ueContext.SetSupi("imsi-208930100009501")
	container := models.NewRegistrationContextContainer(*ueContext, models.ACCESSTYPE__3_GPP_ACCESS, 1,
		*models.NewNullableGlobalRanNodeId(nil), "amf1", *models.NewUserLocation())
	notification := models.NewN1MessageNotification(*models.NewN1MessageContainer(models.N1MESSAGECLASS__5_GMM,
		*models.NewRefToBinaryData("n1Msg")))
	notification.SetRegistrationCtxtContainer(*container)
	body, err := json.Marshal(notification)
	if err != nil {
		t.Fatalf("marshal notification: %v", err)
	}
	return body
}

// multipartNotify builds the multipart/related body this AMF sends at AMF re-allocation: the
// JSON notification and the N1 message as a binary part.
func multipartNotify(t *testing.T, jsonBody []byte) (string, []byte) {
	t.Helper()
	var body bytes.Buffer
	writer := multipart.NewWriter(&body)
	for _, part := range []struct {
		id, contentType string
		data            []byte
	}{
		{"jsonData", openapi.MediaTypeJSON, jsonBody},
		{"binaryDataN1Message", "application/vnd.3gpp.5gnas", []byte{0x7e, 0x00, 0x41}},
	} {
		header := textproto.MIMEHeader{}
		header.Set("Content-Type", part.contentType)
		header.Set("Content-ID", part.id)
		partWriter, err := writer.CreatePart(header)
		if err != nil {
			t.Fatalf("create part: %v", err)
		}
		if _, err = partWriter.Write(part.data); err != nil {
			t.Fatalf("write part: %v", err)
		}
	}
	if err := writer.Close(); err != nil {
		t.Fatalf("close multipart writer: %v", err)
	}
	return "multipart/related; boundary=" + writer.Boundary(), body.Bytes()
}

func serveN1MessageNotify(t *testing.T, contentType string, body []byte) *httptest.ResponseRecorder {
	t.Helper()
	gin.SetMode(gin.TestMode)
	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	c.Request = httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/n1-message-notify", bytes.NewReader(body))
	c.Request.Header.Set("Content-Type", contentType)

	HTTPN1MessageNotify(c)
	return recorder
}

// The route takes the multipart notification the sender posts, and the producer's missing-IE
// answer reaches the client. Before, multipart failed to decode as JSON and a JSON body hit a
// type assertion panic in the producer.
func TestHTTPN1MessageNotifyRejectsNullRanNodeId(t *testing.T) {
	jsonBody := notificationWithNullRanNodeId(t)
	multipartType, multipartBody := multipartNotify(t, jsonBody)

	for name, tc := range map[string]struct {
		contentType string
		body        []byte
	}{
		multipartEncoding: {contentType: multipartType, body: multipartBody},
		jsonEncoding:      {contentType: openapi.MediaTypeJSON, body: jsonBody},
	} {
		t.Run(name, func(t *testing.T) {
			// The decoder writes binary parts under the temp dir; a rejected notification must
			// not leave its part there.
			tempDir := t.TempDir()
			t.Setenv("TMPDIR", tempDir)

			recorder := serveN1MessageNotify(t, tc.contentType, tc.body)

			if recorder.Code != http.StatusBadRequest {
				t.Fatalf("status %d (%s), want 400", recorder.Code, recorder.Body.String())
			}
			var problem models.ProblemDetails
			if err := json.Unmarshal(recorder.Body.Bytes(), &problem); err != nil {
				t.Fatalf("decode ProblemDetails: %v", err)
			}
			if problem.GetCause() != utils.CauseMandatoryIeMissing || !strings.Contains(problem.GetDetail(), "[RanNodeId]") {
				t.Fatalf("cause %q detail %q, want %s naming [RanNodeId]", problem.GetCause(), problem.GetDetail(),
					utils.CauseMandatoryIeMissing)
			}
			entries, err := os.ReadDir(tempDir)
			if err != nil {
				t.Fatalf("read temp dir: %v", err)
			}
			if len(entries) != 0 {
				t.Errorf("rejected notification left %d temp file(s) behind", len(entries))
			}
		})
	}
}

// withAnN2ApId returns the notification with anN2ApId set to value, or removed if value is nil.
func withAnN2ApId(t *testing.T, jsonBody []byte, value any) []byte {
	t.Helper()
	var notification map[string]any
	if err := json.Unmarshal(jsonBody, &notification); err != nil {
		t.Fatalf("unmarshal notification: %v", err)
	}
	container, ok := notification["registrationCtxtContainer"].(map[string]any)
	if !ok {
		t.Fatal("notification has no registrationCtxtContainer")
	}
	if value == nil {
		delete(container, "anN2ApId")
	} else {
		container["anN2ApId"] = value
	}
	body, err := json.Marshal(notification)
	if err != nil {
		t.Fatalf("marshal notification: %v", err)
	}
	return body
}

func assertProblem(t *testing.T, recorder *httptest.ResponseRecorder, wantCause, wantIe string) {
	t.Helper()
	if recorder.Code != http.StatusBadRequest {
		t.Fatalf("status %d (%s), want 400", recorder.Code, recorder.Body.String())
	}
	var problem models.ProblemDetails
	if err := json.Unmarshal(recorder.Body.Bytes(), &problem); err != nil {
		t.Fatalf("decode ProblemDetails: %v", err)
	}
	if problem.GetCause() != wantCause || !strings.Contains(problem.GetDetail(), wantIe) {
		t.Fatalf("cause %q detail %q, want %s naming %s", problem.GetCause(), problem.GetDetail(), wantCause, wantIe)
	}
}

// anN2ApId is mandatory (TS 29.518 clause 6.1.6.2.20), and the model decodes an absent or null
// one as 0, a valid RAN UE NGAP ID. Both are rejected before decoding loses the difference;
// an explicit 0 is accepted and reaches the producer, which then rejects the null ranNodeId.
func TestHTTPN1MessageNotifyChecksAnN2ApId(t *testing.T) {
	jsonBody := notificationWithNullRanNodeId(t)

	for name, tc := range map[string]struct {
		value  any
		wantIe string
	}{
		"absent": {value: nil, wantIe: "[AnN2ApId]"},
		"null":   {value: json.RawMessage("null"), wantIe: "[AnN2ApId]"},
		"zero":   {value: 0, wantIe: "[RanNodeId]"},
	} {
		body := withAnN2ApId(t, jsonBody, tc.value)
		multipartType, multipartBody := multipartNotify(t, body)
		for encoding, request := range map[string]struct {
			contentType string
			body        []byte
		}{
			jsonEncoding:      {contentType: openapi.MediaTypeJSON, body: body},
			multipartEncoding: {contentType: multipartType, body: multipartBody},
		} {
			t.Run(name+"/"+encoding, func(t *testing.T) {
				tempDir := t.TempDir()
				t.Setenv("TMPDIR", tempDir)

				assertProblem(t, serveN1MessageNotify(t, request.contentType, request.body),
					utils.CauseMandatoryIeMissing, tc.wantIe)

				entries, err := os.ReadDir(tempDir)
				if err != nil {
					t.Fatalf("read temp dir: %v", err)
				}
				if len(entries) != 0 {
					t.Errorf("rejected notification left %d temp file(s) behind", len(entries))
				}
			})
		}
	}
}

// Media types are case-insensitive (RFC 9110 section 8.3.1): mixed-case ones are decoded as
// their lower-case forms, and the boundary keeps its case.
func TestHTTPN1MessageNotifyAcceptsMixedCaseMediaType(t *testing.T) {
	jsonBody := notificationWithNullRanNodeId(t)
	multipartType, multipartBody := multipartNotify(t, jsonBody)

	for name, request := range map[string]struct {
		contentType string
		body        []byte
	}{
		jsonEncoding:      {contentType: "Application/JSON", body: jsonBody},
		multipartEncoding: {contentType: strings.Replace(multipartType, "multipart/related", "Multipart/Related", 1), body: multipartBody},
	} {
		t.Run(name, func(t *testing.T) {
			t.Setenv("TMPDIR", t.TempDir())
			// Reaching the producer's ranNodeId check shows the body was decoded.
			assertProblem(t, serveN1MessageNotify(t, request.contentType, request.body),
				utils.CauseMandatoryIeMissing, "[RanNodeId]")
		})
	}
}
