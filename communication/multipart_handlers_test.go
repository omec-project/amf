// Copyright (C) 2026 Intel Corporation
// SPDX-License-Identifier: Apache-2.0

package communication

import (
	"bytes"
	ctxt "context"
	"encoding/json"
	"fmt"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/textproto"
	"os"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/omec-project/amf/context"
	"github.com/omec-project/openapi/v2/models"
)

type testPart struct {
	id, contentType string
	data            []byte
}

// multipartBody builds a multipart/related body from parts named by Content-ID.
func multipartBody(t *testing.T, parts ...testPart) (string, []byte) {
	t.Helper()
	var body bytes.Buffer
	writer := multipart.NewWriter(&body)
	for _, part := range parts {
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

func serve(t *testing.T, handler gin.HandlerFunc, method, path, ueContextID, contentType string,
	body []byte,
) *httptest.ResponseRecorder {
	t.Helper()
	gin.SetMode(gin.TestMode)
	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	c.Request = httptest.NewRequestWithContext(t.Context(), method, path, bytes.NewReader(body))
	c.Request.Header.Set("Content-Type", contentType)
	c.Params = gin.Params{{Key: "ueContextId", Value: ueContextID}}

	handler(c)
	return recorder
}

// pooledUe puts a UE with an event channel in the pool, as the NGAP dispatcher leaves one,
// so a handler gets past its UE lookup.
func pooledUe(t *testing.T, supi string) {
	t.Helper()
	amfSelf := context.AMF_Self()
	// NewAmfUe allocates the UE's GUTI from the first served GUAMI.
	servedGuamiList := amfSelf.ServedGuamiList
	amfSelf.ServedGuamiList = []models.Guami{*models.NewGuami(*models.NewPlmnIdNid("208", "93"), "cafe00")}
	t.Cleanup(func() { amfSelf.ServedGuamiList = servedGuamiList })

	ue := amfSelf.NewAmfUe(supi)
	ue.SetEventChannel(ctxt.Background())
	t.Cleanup(func() {
		if _, ok := context.AMF_Self().AmfUeFindBySupiLocal(supi); ok {
			ue.Remove()
		}
	})
}

// The binary parts the decoder writes to temp files are removed when the transfer is rejected
// before the procedure reads them; here the UE is unknown, so the procedure never runs.
func TestHTTPN1N2MessageTransferRemovesPartsOnRejection(t *testing.T) {
	tempDir := t.TempDir()
	t.Setenv("TMPDIR", tempDir)

	data := models.NewN1N2MessageTransferReqData()
	data.SetN1MessageContainer(*models.NewN1MessageContainer(models.N1MESSAGECLASS_SM,
		*models.NewRefToBinaryData("binaryDataN1Message")))
	jsonBody, err := json.Marshal(data)
	if err != nil {
		t.Fatalf("marshal transfer: %v", err)
	}
	contentType, body := multipartBody(t,
		testPart{"jsonData", "application/json", jsonBody},
		testPart{"binaryDataN1Message", "application/vnd.3gpp.5gnas", []byte{0x2e, 0x01}},
		testPart{"binaryDataN2Information", "application/vnd.3gpp.ngap", []byte{0x00, 0x01}},
	)

	recorder := serve(t, HTTPN1N2MessageTransfer, http.MethodPost, "/ue-contexts/x/n1-n2-messages",
		"imsi-208930100009601", contentType, body)

	if recorder.Code != http.StatusNotFound {
		t.Fatalf("status %d (%s), want 404 for an unknown UE", recorder.Code, recorder.Body.String())
	}
	entries, err := os.ReadDir(tempDir)
	if err != nil {
		t.Fatalf("read temp dir: %v", err)
	}
	if len(entries) != 0 {
		t.Errorf("rejected transfer left %d temp file(s) behind", len(entries))
	}
}

// A multipart body without its JSON part reaches the producer as missing JSON data, instead of
// as the empty model the handler used to fill in before decoding, and its binary part is removed.
func TestHTTPHandlersReportMissingJsonPart(t *testing.T) {
	for name, tc := range map[string]struct {
		supi       string
		handler    gin.HandlerFunc
		method     string
		path       string
		wantStatus int
		wantDetail string
	}{
		"CreateUEContext": {
			supi: "imsi-208930100009602", handler: HTTPCreateUEContext, method: http.MethodPut,
			path: "/ue-contexts/x", wantStatus: http.StatusForbidden, wantDetail: "JSON data",
		},
		"UEContextTransfer": {
			supi: "imsi-208930100009603", handler: HTTPUEContextTransfer, method: http.MethodPost,
			path: "/ue-contexts/x/transfer", wantStatus: http.StatusBadRequest, wantDetail: "JsonData is missing",
		},
	} {
		// Media types are case-insensitive (RFC 9110 section 8.3.1), so a mixed-case header is
		// decoded the same way.
		for _, mixedCase := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/mixedCase=%t", name, mixedCase), func(t *testing.T) {
				tempDir := t.TempDir()
				t.Setenv("TMPDIR", tempDir)
				pooledUe(t, tc.supi)
				contentType, body := multipartBody(t,
					testPart{"binaryDataN2Information", "application/vnd.3gpp.ngap", []byte{0x00, 0x01}})
				if mixedCase {
					contentType = strings.Replace(contentType, "multipart/related", "Multipart/Related", 1)
				}

				recorder := serve(t, tc.handler, tc.method, tc.path, tc.supi, contentType, body)

				if recorder.Code != tc.wantStatus {
					t.Fatalf("status %d (%s), want %d", recorder.Code, recorder.Body.String(), tc.wantStatus)
				}
				// CreateUEContext wraps its ProblemDetails in a UeContextCreateError, so the body
				// is searched rather than decoded as one type.
				if !strings.Contains(recorder.Body.String(), tc.wantDetail) {
					t.Errorf("body %s, want a detail about %q", recorder.Body.String(), tc.wantDetail)
				}
				// The procedure never reads the binary part, so the handler removes it.
				entries, err := os.ReadDir(tempDir)
				if err != nil {
					t.Fatalf("read temp dir: %v", err)
				}
				if len(entries) != 0 {
					t.Errorf("request left %d temp file(s) behind", len(entries))
				}
			})
		}
	}
}
