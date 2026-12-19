// Copyright (c) 2026 Intel Corporation
// SPDX-License-Identifier: Apache-2.0

package consumer

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	amfContext "github.com/omec-project/amf/context"
	"github.com/omec-project/openapi/v2"
	"github.com/omec-project/openapi/v2/models"
)

const (
	createSmContextPath       = "/nsmf-pdusession/v1/sm-contexts"
	updateSmContextPath       = "/nsmf-pdusession/v1/sm-contexts/ctx-ref/modify"
	testSupi                  = "imsi-001010000000001"
	testGuti                  = "00101cafe00000001"
	testAmfID                 = "cafe00"
	testNfInstanceID          = "amf-instance-id"
	binaryDataN1SmMessagePart = "binaryDataN1SmMessage"
	jsonDataPart              = "jsonData"
	utcTimeZone               = "+00:00"
)

func TestSendCreateSmContextRequestIncludesRequestTypeAndN1Payload(t *testing.T) {
	expectedNasPdu := []byte{0x7e, 0x00, 0x68, 0x01}

	self := amfContext.AMF_Self()
	originalNfID := self.NfId
	originalServedGuamiList := append([]models.Guami(nil), self.ServedGuamiList...)
	originalUriScheme := self.UriScheme
	originalRegisterIPv4 := self.RegisterIPv4
	originalSBIPort := self.SBIPort
	defer func() {
		self.NfId = originalNfID
		self.ServedGuamiList = originalServedGuamiList
		self.UriScheme = originalUriScheme
		self.RegisterIPv4 = originalRegisterIPv4
		self.SBIPort = originalSBIPort
	}()

	self.NfId = testNfInstanceID
	self.ServedGuamiList = []models.Guami{{
		PlmnId: models.PlmnIdNid{Mcc: "001", Mnc: "01"},
		AmfId:  testAmfID,
	}}
	self.UriScheme = models.URISCHEME_HTTP
	self.RegisterIPv4 = "127.0.0.1"
	self.SBIPort = 29518

	var receivedMethod string
	var receivedPath string
	var receivedMediaType string
	var receivedCreateData models.SmContextCreateData
	var receivedNas []byte

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		receivedMethod = r.Method
		receivedPath = r.URL.Path

		parts, mediaType := readMultipartRequestPartsByName(t, r, []string{jsonDataPart, binaryDataN1SmMessagePart})
		receivedMediaType = mediaType

		if err := json.Unmarshal(parts[jsonDataPart], &receivedCreateData); err != nil {
			t.Fatalf("failed to decode jsonData part: %v", err)
		}
		receivedNas = parts[binaryDataN1SmMessagePart]

		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Location", "/nsmf-pdusession/v1/sm-contexts/test-ref")
		w.WriteHeader(http.StatusCreated)
		if _, err := w.Write([]byte(`{}`)); err != nil {
			t.Fatalf("failed to write response body: %v", err)
		}
	}))
	defer server.Close()

	ue := &amfContext.AmfUe{
		ServingAMF: self,
		Supi:       testSupi,
		Tai: models.Tai{
			PlmnId: models.PlmnId{Mcc: "001", Mnc: "01"},
			Tac:    "000001",
		},
		Guti:     testGuti,
		TimeZone: utcTimeZone,
	}

	smContext := amfContext.NewSmContext(10)
	smContext.SetSmfUri(server.URL)
	smContext.SetSmfID("smf-test")
	smContext.SetSnssai(models.Snssai{Sst: 1, Sd: new("010203")})
	smContext.SetDnn("internet")
	smContext.SetAccessType(models.ACCESSTYPE__3_GPP_ACCESS)

	response, smContextRef, errorResponse, problemDetail, err := SendCreateSmContextRequest(
		context.Background(),
		ue,
		smContext,
		models.REQUESTTYPE_INITIAL_REQUEST.Ptr(),
		expectedNasPdu,
	)
	if err != nil {
		t.Fatalf("SendCreateSmContextRequest returned error: %v", err)
	}
	if response == nil {
		t.Fatal("expected success response")
		return
	}
	if errorResponse != nil {
		t.Fatalf("expected no error response, got %+v", errorResponse)
	}
	if problemDetail != nil {
		t.Fatalf("expected no problem detail, got %+v", problemDetail)
	}
	if smContextRef != "/nsmf-pdusession/v1/sm-contexts/test-ref" {
		t.Fatalf("expected smContextRef to be set from Location header, got %q", smContextRef)
	}

	// Close waits for the handler, which orders its writes before these reads.
	server.Close()
	if receivedMethod != http.MethodPost {
		t.Fatalf("expected POST request, got %s", receivedMethod)
	}
	if receivedPath != createSmContextPath {
		t.Fatalf("unexpected request path %s", receivedPath)
	}
	if !strings.HasPrefix(receivedMediaType, "multipart/") {
		t.Fatalf("expected multipart request, got %q", receivedMediaType)
	}
	if receivedCreateData.GetRequestType() != models.REQUESTTYPE_INITIAL_REQUEST {
		t.Fatalf("expected request type %s, got %s", models.REQUESTTYPE_INITIAL_REQUEST, receivedCreateData.GetRequestType())
	}
	if receivedCreateData.GetPduSessionId() != 10 {
		t.Fatalf("expected pdu session id 10, got %d", receivedCreateData.GetPduSessionId())
	}
	n1SmMsg := receivedCreateData.GetN1SmMsg()
	if n1SmMsg.GetContentId() != n1SmMsgContentId {
		t.Fatalf("expected N1 content id n1SmMsg, got %s", n1SmMsg.GetContentId())
	}
	if !bytes.Equal(receivedNas, expectedNasPdu) {
		t.Fatalf("expected N1 payload %v, got %v", expectedNasPdu, receivedNas)
	}
	if !response.HasJsonData() {
		t.Fatal("expected response JsonData to be set")
	}
}

func TestSendUpdateSmContextRequestSendsN2InfoAsMultipart(t *testing.T) {
	expectedN2Info := []byte{0x01, 0x02, 0x03, 0x04}
	updateData := models.SmContextUpdateData{
		N2SmInfoType: models.N2SMINFOTYPE_PDU_RES_SETUP_RSP.Ptr(),
		N2SmInfo:     models.NewRefToBinaryData("N2SmInfo"),
	}

	var receivedMethod string
	var receivedPath string
	var receivedMediaType string
	var receivedUpdateData models.SmContextUpdateData
	var receivedN2Info []byte

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		receivedMethod = r.Method
		receivedPath = r.URL.Path

		parts, mediaType := readMultipartRequestParts(t, r)
		receivedMediaType = mediaType

		if err := json.Unmarshal(parts[jsonDataPart], &receivedUpdateData); err != nil {
			t.Fatalf("failed to decode jsonData part: %v", err)
		}
		receivedN2Info = parts["binaryDataN2SmInformation"]

		w.Header().Set("Content-Type", "application/json")
		if _, err := w.Write([]byte(`{}`)); err != nil {
			t.Fatalf("failed to write response body: %v", err)
		}
	}))
	defer server.Close()

	smContext := amfContext.NewSmContext(10)
	smContext.SetSmContextRef("ctx-ref")
	smContext.SetSmfUri(server.URL)
	smContext.SetSmfID("smf-test")

	response, errorResponse, problemDetail, err := SendUpdateSmContextRequest(
		context.Background(),
		smContext,
		updateData,
		nil,
		expectedN2Info,
	)
	if err != nil {
		t.Fatalf("SendUpdateSmContextRequest returned error: %v", err)
	}
	if response == nil {
		t.Fatal("expected success response")
		return
	}
	if errorResponse != nil {
		t.Fatalf("expected no error response, got %+v", errorResponse)
	}
	if problemDetail != nil {
		t.Fatalf("expected no problem detail, got %+v", problemDetail)
	}

	// Close waits for the handler, which orders its writes before these reads.
	server.Close()
	if receivedMethod != http.MethodPost {
		t.Fatalf("expected POST request, got %s", receivedMethod)
	}
	if receivedPath != updateSmContextPath {
		t.Fatalf("unexpected request path %s", receivedPath)
	}
	if !strings.HasPrefix(receivedMediaType, "multipart/") {
		t.Fatalf("expected multipart request, got %q", receivedMediaType)
	}
	if receivedUpdateData.GetN2SmInfoType() != models.N2SMINFOTYPE_PDU_RES_SETUP_RSP {
		t.Fatalf("expected N2 SM info type %s, got %s", models.N2SMINFOTYPE_PDU_RES_SETUP_RSP, receivedUpdateData.GetN2SmInfoType())
	}
	n2SmInfo := receivedUpdateData.GetN2SmInfo()
	if n2SmInfo.GetContentId() != "N2SmInfo" {
		t.Fatalf("expected N2 content id N2SmInfo, got %s", n2SmInfo.GetContentId())
	}
	if !bytes.Equal(receivedN2Info, expectedN2Info) {
		t.Fatalf("expected N2 payload %v, got %v", expectedN2Info, receivedN2Info)
	}
	if !response.HasJsonData() {
		t.Fatal("expected response JsonData to be set")
		return
	}
}

func TestSendUpdateSmContextRequestHandlesEmptySuccessBody(t *testing.T) {
	updateData := models.SmContextUpdateData{}

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			t.Fatalf("expected POST request, got %s", r.Method)
		}
		if r.URL.Path != updateSmContextPath {
			t.Fatalf("unexpected request path %s", r.URL.Path)
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()

	smContext := amfContext.NewSmContext(10)
	smContext.SetSmContextRef("ctx-ref")
	smContext.SetSmfUri(server.URL)
	smContext.SetSmfID("smf-test")

	response, errorResponse, problemDetail, err := SendUpdateSmContextRequest(
		context.Background(),
		smContext,
		updateData,
		nil,
		nil,
	)
	if err != nil {
		t.Fatalf("SendUpdateSmContextRequest returned error: %v", err)
	}
	if response == nil {
		t.Fatal("expected success response")
		return
	}
	if jsonData, ok := response.GetJsonDataOk(); ok {
		t.Fatalf("expected empty JsonData for empty success body, got %+v", jsonData)
	}
	if errorResponse != nil {
		t.Fatalf("expected no error response, got %+v", errorResponse)
	}
	if problemDetail != nil {
		t.Fatalf("expected no problem detail, got %+v", problemDetail)
	}
}

func TestSendUpdateSmContextRequestParsesMultipartSuccessResponse(t *testing.T) {
	expectedN1 := []byte{0x11, 0x22, 0x33}
	expectedN2 := []byte{0xaa, 0xbb, 0xcc, 0xdd}

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			t.Fatalf("expected POST request, got %s", r.Method)
		}
		if r.URL.Path != updateSmContextPath {
			t.Fatalf("unexpected request path %s", r.URL.Path)
		}

		n1File := writeTempFile(t, expectedN1)
		defer os.Remove(n1File.Name())
		defer n1File.Close()

		n2File := writeTempFile(t, expectedN2)
		defer os.Remove(n2File.Name())
		defer n2File.Close()

		multipartBody := &bytes.Buffer{}
		writer := multipart.NewWriter(multipartBody)

		jsonData, err := json.Marshal(models.SmContextUpdatedData{
			N2SmInfoType: models.N2SMINFOTYPE_PDU_RES_REL_CMD.Ptr(),
			UpCnxState:   models.UPCNXSTATE_DEACTIVATED.Ptr(),
			N1SmMsg:      models.NewRefToBinaryData("PDUSessionReleaseCommand"),
			N2SmInfo:     models.NewRefToBinaryData("PDUResourceReleaseCommand"),
		})
		if err != nil {
			t.Fatalf("failed to marshal jsonData: %v", err)
		}

		jsonPart, err := writer.CreateFormField(jsonDataPart)
		if err != nil {
			t.Fatalf("failed to create jsonData part: %v", err)
		}
		if _, err = jsonPart.Write(jsonData); err != nil {
			t.Fatalf("failed to write jsonData part: %v", err)
		}

		n1Part, err := writer.CreateFormField(binaryDataN1SmMessagePart)
		if err != nil {
			t.Fatalf("failed to create N1 part: %v", err)
		}
		if _, err = n1Part.Write(expectedN1); err != nil {
			t.Fatalf("failed to write N1 part: %v", err)
		}

		n2Part, err := writer.CreateFormField("binaryDataN2SmInformation")
		if err != nil {
			t.Fatalf("failed to create N2 part: %v", err)
		}
		if _, err = n2Part.Write(expectedN2); err != nil {
			t.Fatalf("failed to write N2 part: %v", err)
		}

		if err = writer.Close(); err != nil {
			t.Fatalf("failed to close multipart writer: %v", err)
		}
		contentType := "multipart/related; boundary=" + writer.Boundary()
		w.Header().Set("Content-Type", contentType)
		if _, err = w.Write(multipartBody.Bytes()); err != nil {
			t.Fatalf("failed to write multipart response body: %v", err)
		}
	}))
	defer server.Close()

	smContext := amfContext.NewSmContext(10)
	smContext.SetSmContextRef("ctx-ref")
	smContext.SetSmfUri(server.URL)
	smContext.SetSmfID("smf-test")

	response, errorResponse, problemDetail, err := SendUpdateSmContextRequest(
		context.Background(),
		smContext,
		models.SmContextUpdateData{},
		nil,
		nil,
	)
	if err != nil {
		t.Fatalf("SendUpdateSmContextRequest returned error: %v", err)
	}
	if errorResponse != nil {
		t.Fatalf("expected no error response, got %+v", errorResponse)
	}
	if problemDetail != nil {
		t.Fatalf("expected no problem detail, got %+v", problemDetail)
	}
	if response == nil {
		t.Fatal("expected success response")
		return
	}
	jsonData, ok := response.GetJsonDataOk()
	if !ok {
		t.Fatal("expected JsonData to be set")
		return
	}
	if jsonData.GetN2SmInfoType() != models.N2SMINFOTYPE_PDU_RES_REL_CMD {
		t.Fatalf("expected N2 SM info type %s, got %s", models.N2SMINFOTYPE_PDU_RES_REL_CMD, jsonData.GetN2SmInfoType())
	}

	gotN1, err := io.ReadAll(response.GetBinaryDataN1SmMessage())
	if err != nil {
		t.Fatalf("failed to read returned N1 message: %v", err)
	}
	if !bytes.Equal(gotN1, expectedN1) {
		t.Fatalf("expected N1 payload %v, got %v", expectedN1, gotN1)
	}

	gotN2, err := io.ReadAll(response.GetBinaryDataN2SmInformation())
	if err != nil {
		t.Fatalf("failed to read returned N2 information: %v", err)
	}
	if !bytes.Equal(gotN2, expectedN2) {
		t.Fatalf("expected N2 payload %v, got %v", expectedN2, gotN2)
	}
}

func TestSendUpdateSmContextDeactivateUpCnxStateReturnsErrorOnNilUe(t *testing.T) {
	smContext := amfContext.NewSmContext(10)
	smContext.SetSmContextRef("ctx-ref")

	response, errorResponse, problemDetail, err := SendUpdateSmContextDeactivateUpCnxState(
		context.Background(),
		nil,
		smContext,
		amfContext.CauseAll{},
	)
	if err == nil {
		t.Fatal("expected error when ue is nil, got nil")
	}
	if response != nil {
		t.Fatalf("expected nil response, got %+v", response)
	}
	if errorResponse != nil {
		t.Fatalf("expected nil error response, got %+v", errorResponse)
	}
	if problemDetail != nil {
		t.Fatalf("expected nil problem detail, got %+v", problemDetail)
	}
}

func TestSendUpdateSmContextDeactivateUpCnxStateReturnsErrorOnNilSmContext(t *testing.T) {
	ue := &amfContext.AmfUe{}

	response, errorResponse, problemDetail, err := SendUpdateSmContextDeactivateUpCnxState(
		context.Background(),
		ue,
		nil,
		amfContext.CauseAll{},
	)
	if err == nil {
		t.Fatal("expected error when smContext is nil, got nil")
	}
	if response != nil {
		t.Fatalf("expected nil response, got %+v", response)
	}
	if errorResponse != nil {
		t.Fatalf("expected nil error response, got %+v", errorResponse)
	}
	if problemDetail != nil {
		t.Fatalf("expected nil problem detail, got %+v", problemDetail)
	}
}

func writeTempFile(t *testing.T, payload []byte) *os.File {
	t.Helper()

	tmpFile, err := os.CreateTemp("", "sm-context-test")
	if err != nil {
		t.Fatalf("failed to create temp file: %v", err)
	}
	if _, err = tmpFile.Write(payload); err != nil {
		tmpFile.Close()
		os.Remove(tmpFile.Name())
		t.Fatalf("failed to write temp file: %v", err)
	}
	if _, err = tmpFile.Seek(0, io.SeekStart); err != nil {
		tmpFile.Close()
		os.Remove(tmpFile.Name())
		t.Fatalf("failed to rewind temp file: %v", err)
	}
	return tmpFile
}

func readMultipartRequestParts(t *testing.T, r *http.Request) (map[string][]byte, string) {
	t.Helper()

	return readMultipartRequestPartsByName(t, r, []string{jsonDataPart, "binaryDataN2SmInformation"})
}

func readMultipartRequestPartsByName(t *testing.T, r *http.Request, expectedParts []string) (map[string][]byte, string) {
	t.Helper()

	mediaType, params, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil {
		t.Fatalf("failed to parse content type: %v", err)
	}
	if boundary := params["boundary"]; mediaType == "" || boundary == "" {
		t.Fatalf("expected multipart content type with boundary, got %q", r.Header.Get("Content-Type"))
	}

	reader := multipart.NewReader(r.Body, params["boundary"])
	parts := make(map[string][]byte)
	for {
		part, err := reader.NextPart()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatalf("failed to read multipart part: %v", err)
		}

		body, err := io.ReadAll(part)
		if err != nil {
			t.Fatalf("failed to read part %q: %v", part.FormName(), err)
		}
		parts[part.FormName()] = body
	}

	for _, partName := range expectedParts {
		if _, ok := parts[partName]; !ok {
			t.Fatalf("expected %s multipart part", partName)
		}
	}

	return parts, mediaType
}

// writeMultipartRejection responds the way the SMF does when it refuses a PDU session: a
// multipart body carrying the problem details in jsonData and the GSM reject in
// binaryDataN1SmMessage.
func writeMultipartRejection(t *testing.T, w http.ResponseWriter, status int, jsonData any, nas []byte) {
	t.Helper()

	body := &bytes.Buffer{}
	writer := multipart.NewWriter(body)

	encoded, err := json.Marshal(jsonData)
	if err != nil {
		t.Fatalf("failed to marshal jsonData: %v", err)
	}
	jsonPart, err := writer.CreateFormField(jsonDataPart)
	if err != nil {
		t.Fatalf("failed to create jsonData part: %v", err)
	}
	if _, err = jsonPart.Write(encoded); err != nil {
		t.Fatalf("failed to write jsonData part: %v", err)
	}
	nasPart, err := writer.CreateFormFile(binaryDataN1SmMessagePart, n1SmMsgContentId)
	if err != nil {
		t.Fatalf("failed to create binaryDataN1SmMessage part: %v", err)
	}
	if _, err = nasPart.Write(nas); err != nil {
		t.Fatalf("failed to write binaryDataN1SmMessage part: %v", err)
	}
	if err = writer.Close(); err != nil {
		t.Fatalf("failed to close multipart writer: %v", err)
	}

	w.Header().Set("Content-Type", writer.FormDataContentType())
	w.WriteHeader(status)
	if _, err = w.Write(body.Bytes()); err != nil {
		t.Fatalf("failed to write response body: %v", err)
	}
}

// TestSendCreateSmContextRequestRelaysSmfRejection covers the whole point of the error path:
// when the SMF refuses a session it attaches the NAS reject the UE has to receive, and the AMF
// has to hand that back so gmm can relay it.
//
// The assertions on err and errorResponse are what make the relay reachable. gmm/handler.go
// checks err before errResp and returns on a non-nil error, so returning an error here - which
// is what happens when the response body is not decoded - leaves the relay branch dead and the
// UE waiting for T3580.
func TestSendCreateSmContextRequestRelaysSmfRejection(t *testing.T) {
	// PDU SESSION ESTABLISHMENT REJECT with 5GSM cause #70, missing or unknown DNN in a slice.
	rejectNas := []byte{0x2e, 0x0a, 0xc1, 0x46}

	self := amfContext.AMF_Self()
	originalNfID := self.NfId
	originalServedGuamiList := append([]models.Guami(nil), self.ServedGuamiList...)
	originalUriScheme := self.UriScheme
	originalRegisterIPv4 := self.RegisterIPv4
	originalSBIPort := self.SBIPort
	defer func() {
		self.NfId = originalNfID
		self.ServedGuamiList = originalServedGuamiList
		self.UriScheme = originalUriScheme
		self.RegisterIPv4 = originalRegisterIPv4
		self.SBIPort = originalSBIPort
	}()

	self.NfId = testNfInstanceID
	self.ServedGuamiList = []models.Guami{{
		PlmnId: models.PlmnIdNid{Mcc: "001", Mnc: "01"},
		AmfId:  "cafe00",
	}}
	self.UriScheme = models.URISCHEME_HTTP
	self.RegisterIPv4 = "127.0.0.1"
	self.SBIPort = 29518

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		readMultipartRequestPartsByName(t, r, []string{jsonDataPart, binaryDataN1SmMessagePart})

		// Title and Detail are populated on purpose, and they sit nested under error rather than
		// at the top level. That used to matter for a second reason - it was why FormatErrorMessage
		// left the message equal to the bare status, so the old status-versus-message guard did not
		// trip on this path - and the guard is gone now. It still matters for what it asserts: the
		// rejection the UE has to receive travels in the nested error object.
		writeMultipartRejection(t, w, http.StatusForbidden, models.SmContextCreateError{
			Error: models.ExtProblemDetails{
				Title:  new("DNN_DENIED"),
				Detail: new("DNN not configured for the requested slice"),
			},
			N1SmMsg: models.NewRefToBinaryData(n1SmMsgContentId),
		}, rejectNas)
	}))
	defer server.Close()

	ue := &amfContext.AmfUe{
		ServingAMF: self,
		Supi:       "imsi-001010000000001",
		Tai: models.Tai{
			PlmnId: models.PlmnId{Mcc: "001", Mnc: "01"},
			Tac:    "000001",
		},
		Guti:     "00101cafe00000001",
		TimeZone: utcTimeZone,
	}

	smContext := amfContext.NewSmContext(10)
	smContext.SetSmfUri(server.URL)
	smContext.SetSmfID("smf-test")
	smContext.SetSnssai(models.Snssai{Sst: 1, Sd: new("010203")})
	smContext.SetDnn("internet")
	smContext.SetAccessType(models.ACCESSTYPE__3_GPP_ACCESS)

	_, _, errorResponse, problemDetail, err := SendCreateSmContextRequest(
		context.Background(),
		ue,
		smContext,
		models.REQUESTTYPE_INITIAL_REQUEST.Ptr(),
		[]byte{0x7e, 0x00, 0x68, 0x01},
	)
	if err != nil {
		t.Fatalf("expected no error so that gmm reaches its relay branch, got %v", err)
	}
	if problemDetail != nil {
		t.Fatalf("expected no problem detail, got %+v", problemDetail)
	}
	if errorResponse == nil {
		t.Fatal("expected the SMF rejection to be returned as errorResponse")
	}
	errorJsonData, hasJsonData := errorResponse.GetJsonDataOk()
	if !hasJsonData {
		t.Fatal("expected the rejection jsonData to be decoded")
	}
	errorDetails := errorJsonData.GetError()
	if title := errorDetails.GetTitle(); title != "DNN_DENIED" {
		t.Errorf("expected rejection title %q, got %q", "DNN_DENIED", title)
	}

	nasFile := errorResponse.GetBinaryDataN1SmMessage()
	if nasFile == nil {
		t.Fatal("expected the NAS reject to be carried in binaryDataN1SmMessage")
	}
	got, err := io.ReadAll(nasFile)
	if err != nil {
		t.Fatalf("failed to read the NAS reject: %v", err)
	}
	if !bytes.Equal(got, rejectNas) {
		t.Errorf("expected NAS reject %v, got %v", rejectNas, got)
	}
}

// TestSendUpdateSmContextRequestRelaysSmfRejection covers the same shape on the modification
// path, which asks for models.UpdateSmContext400Response while the generated client stores
// models.SmContextUpdateError.
func TestSendUpdateSmContextRequestRelaysSmfRejection(t *testing.T) {
	rejectNas := []byte{0x2e, 0x0a, 0xd1, 0x1f}

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		readMultipartRequestPartsByName(t, r, []string{jsonDataPart, binaryDataN1SmMessagePart})
		writeMultipartRejection(t, w, http.StatusForbidden, models.SmContextUpdateError{
			Error:   models.ExtProblemDetails{Title: new("MODIFICATION_REJECTED")},
			N1SmMsg: models.NewRefToBinaryData(n1SmMsgContentId),
		}, rejectNas)
	}))
	defer server.Close()

	smContext := amfContext.NewSmContext(10)
	smContext.SetSmfUri(server.URL)
	smContext.SetSmContextRef("ctx-ref")

	_, errorResponse, problemDetail, err := SendUpdateSmContextRequest(
		context.Background(),
		smContext,
		models.SmContextUpdateData{},
		[]byte{0x7e, 0x00, 0x69, 0x01},
		nil,
	)
	if err != nil {
		t.Fatalf("expected no error so that the caller can relay the rejection, got %v", err)
	}
	if problemDetail != nil {
		t.Fatalf("expected no problem detail, got %+v", problemDetail)
	}
	if errorResponse == nil {
		t.Fatal("expected the SMF rejection to be returned as errorResponse")
	}
	nasFile := errorResponse.GetBinaryDataN1SmMessage()
	if nasFile == nil {
		t.Fatal("expected the NAS reject to be carried in binaryDataN1SmMessage")
	}
	got, err := io.ReadAll(nasFile)
	if err != nil {
		t.Fatalf("failed to read the NAS reject: %v", err)
	}
	if !bytes.Equal(got, rejectNas) {
		t.Errorf("expected NAS reject %v, got %v", rejectNas, got)
	}
}

// TestSendUpdateSmContextRequestRejectsHollowErrorBody covers the fallback the decode has to
// leave intact. Every field on models.UpdateSmContext400Response is omitempty and the model does
// not validate on unmarshal, so any JSON object decodes into it without error - including the
// application/problem+json body TS 29.502 specifies for an error carrying no N1 message. Taking
// that as a successful decode would return a wrapper with nothing in it alongside a nil error,
// which reads to the caller as a relayable rejection: gmm would log "could not read N1 SM
// message" instead of the SMF's cause, and producer/callback.go would send the UE a DL NAS
// Transport with an empty payload container.
func TestSendUpdateSmContextRequestRejectsHollowErrorBody(t *testing.T) {
	tests := []struct {
		name        string
		contentType string
		body        string
	}{
		{
			name:        "SmContextUpdateError as problem+json",
			contentType: "application/problem+json",
			body:        `{"error":{"title":"N1SmError","status":403,"cause":"N1_SM_ERROR"}}`,
		},
		{
			name:        "bare problem details",
			contentType: "application/problem+json",
			body:        `{"title":"Not Found","status":404,"cause":"CONTEXT_NOT_FOUND"}`,
		},
		{
			name:        "null body",
			contentType: "application/json",
			body:        `null`,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", tc.contentType)
				w.WriteHeader(http.StatusForbidden)
				if _, err := w.Write([]byte(tc.body)); err != nil {
					t.Errorf("failed to write response body: %v", err)
				}
			}))
			defer server.Close()

			smContext := amfContext.NewSmContext(10)
			smContext.SetSmfUri(server.URL)
			smContext.SetSmContextRef("ctx-ref")

			_, errorResponse, problemDetail, err := SendUpdateSmContextRequest(
				context.Background(),
				smContext,
				models.SmContextUpdateData{},
				[]byte{0x7e, 0x00, 0x69, 0x01},
				nil,
			)
			if errorResponse != nil {
				t.Errorf("expected no errorResponse for a body carrying no jsonData, got %+v", errorResponse)
			}
			if problemDetail != nil {
				t.Errorf("expected no problem detail, got %+v", problemDetail)
			}
			if err == nil {
				t.Error("expected the rejection to be reported as an error so the cause reaches the log")
			}
		})
	}
}

// TestSendUpdateSmContextRequestDecodesJsonRejection covers the other side of that guard: an
// error body that does carry jsonData still decodes, even when it is not multipart because the
// SMF had no N1 message to attach.
func TestSendUpdateSmContextRequestDecodesJsonRejection(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusForbidden)
		if _, err := w.Write([]byte(`{"jsonData":{"error":{"cause":"N1_SM_ERROR"}}}`)); err != nil {
			t.Errorf("failed to write response body: %v", err)
		}
	}))
	defer server.Close()

	smContext := amfContext.NewSmContext(10)
	smContext.SetSmfUri(server.URL)
	smContext.SetSmContextRef("ctx-ref")

	_, errorResponse, problemDetail, err := SendUpdateSmContextRequest(
		context.Background(),
		smContext,
		models.SmContextUpdateData{},
		[]byte{0x7e, 0x00, 0x69, 0x01},
		nil,
	)
	if err != nil {
		t.Fatalf("expected no error, got %v", err)
	}
	if problemDetail != nil {
		t.Fatalf("expected no problem detail, got %+v", problemDetail)
	}
	if errorResponse == nil {
		t.Fatal("expected the SMF rejection to be returned as errorResponse")
	}
	errorJsonData, hasJsonData := errorResponse.GetJsonDataOk()
	if !hasJsonData {
		t.Fatal("expected the rejection jsonData to be decoded")
	}
	errorDetails := errorJsonData.GetError()
	if cause := errorDetails.GetCause(); cause != "N1_SM_ERROR" {
		t.Errorf("expected rejection cause %q, got %q", "N1_SM_ERROR", cause)
	}
}

// TestSendCreateSmContextRequestSurfacesAProblemDetails covers the statuses whose body is a bare
// ProblemDetails rather than the multipart rejection above.
//
// The generated client replaces its error string with FormatErrorMessage(status, model) as soon as
// the body decodes, and FormatErrorMessage appends anything it finds in a top-level Title or Detail
// field. ProblemDetails has both, so the formatted message never equals the bare status and the
// `httpResponse.Status != err.Error()` comparison that used to gate the switch always failed --
// which meant the 411, 413, 415 and 429 branches never ran and the SMF's stated reason was thrown
// away in favour of a bare error. The condition held whenever a body decoded, which is exactly when
// there was something worth keeping.
func TestSendCreateSmContextRequestSurfacesAProblemDetails(t *testing.T) {
	self := amfContext.AMF_Self()
	originalNfID := self.NfId
	originalServedGuamiList := append([]models.Guami(nil), self.ServedGuamiList...)
	defer func() {
		self.NfId = originalNfID
		self.ServedGuamiList = originalServedGuamiList
	}()

	self.NfId = testNfInstanceID
	self.ServedGuamiList = []models.Guami{{
		PlmnId: models.PlmnIdNid{Mcc: "001", Mnc: "01"},
		AmfId:  testAmfID,
	}}

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		readMultipartRequestPartsByName(t, r, []string{jsonDataPart})

		w.Header().Set("Content-Type", "application/problem+json")
		w.WriteHeader(http.StatusTooManyRequests)
		if err := json.NewEncoder(w).Encode(models.ProblemDetails{
			Title:  new("TOO_MANY_REQUESTS"),
			Detail: new("the SMF is shedding load"),
			Cause:  new("INSUFFICIENT_RESOURCES"),
			Status: new(int32(http.StatusTooManyRequests)),
		}); err != nil {
			t.Errorf("failed to write the problem details: %v", err)
		}
	}))
	defer server.Close()

	ue := &amfContext.AmfUe{
		ServingAMF: self,
		Supi:       "imsi-001010000000001",
		Tai: models.Tai{
			PlmnId: models.PlmnId{Mcc: "001", Mnc: "01"},
			Tac:    "000001",
		},
		Guti:     "00101cafe00000001",
		TimeZone: utcTimeZone,
	}

	smContext := amfContext.NewSmContext(10)
	smContext.SetSmfUri(server.URL)
	smContext.SetSmfID("smf-test")
	smContext.SetSnssai(models.Snssai{Sst: 1, Sd: new("010203")})
	smContext.SetDnn("internet")
	smContext.SetAccessType(models.ACCESSTYPE__3_GPP_ACCESS)

	response, smContextRef, errorResponse, problemDetail, err := SendCreateSmContextRequest(
		context.Background(),
		ue,
		smContext,
		models.REQUESTTYPE_INITIAL_REQUEST.Ptr(),
		nil,
	)
	if problemDetail == nil {
		t.Fatalf("the SMF's ProblemDetails was discarded; the caller got only err = %v", err)
	}
	if response != nil || smContextRef != "" {
		t.Errorf("a rejected request must not produce a session: response %+v, ref %q", response, smContextRef)
	}
	if errorResponse != nil {
		t.Errorf("this status carries a bare problem, not the multipart rejection: %+v", errorResponse)
	}
	if got := problemDetail.GetCause(); got != "INSUFFICIENT_RESOURCES" {
		t.Errorf("cause = %q, want %q", got, "INSUFFICIENT_RESOURCES")
	}
	if got := problemDetail.GetTitle(); got != "TOO_MANY_REQUESTS" {
		t.Errorf("title = %q, want %q", got, "TOO_MANY_REQUESTS")
	}
}

// TestProblemDetailsFromPreservesAbsentOptionalFields covers a sparse ExtProblemDetails, such as
// an SMF 429 carrying only title and detail. Get*/Set* pairs turn an absent optional field into a
// present zero value, so copying every field unconditionally would add status 0 and an empty
// access-token object to a problem that reported neither; each field here must be copied only
// when the source has it set.
func TestProblemDetailsFromPreservesAbsentOptionalFields(t *testing.T) {
	var extProblemDetails models.ExtProblemDetails
	extProblemDetails.SetTitle("TOO_MANY_REQUESTS")
	extProblemDetails.SetDetail("the SMF is shedding load")
	err := openapi.GenericOpenAPIError{RawModel: extProblemDetails}

	problemDetail, ok := problemDetailsFrom(err)
	if !ok {
		t.Fatal("expected the sparse ExtProblemDetails to be recognized")
	}
	if got := problemDetail.GetTitle(); got != "TOO_MANY_REQUESTS" {
		t.Errorf("title = %q, want %q", got, "TOO_MANY_REQUESTS")
	}
	if got := problemDetail.GetDetail(); got != "the SMF is shedding load" {
		t.Errorf("detail = %q, want %q", got, "the SMF is shedding load")
	}
	if problemDetail.HasStatus() {
		t.Errorf("status = %d, want absent", problemDetail.GetStatus())
	}
	if problemDetail.HasCause() {
		t.Errorf("cause = %q, want absent", problemDetail.GetCause())
	}
	if problemDetail.HasAccessTokenError() {
		t.Errorf("accessTokenError = %+v, want absent", problemDetail.GetAccessTokenError())
	}
	if problemDetail.HasInvalidParams() {
		t.Errorf("invalidParams = %+v, want absent", problemDetail.GetInvalidParams())
	}
}
