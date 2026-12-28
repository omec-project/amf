// Copyright (c) 2026 Intel Corporation
// SPDX-License-Identifier: Apache-2.0

package callback

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	amf_context "github.com/omec-project/amf/context"
	"github.com/omec-project/openapi/v2"
	"github.com/omec-project/openapi/v2/models"
	"go.uber.org/zap"
)

// awaitNotification waits for the sender's answer to a failure notification for ue, if one is on its way.
func awaitNotification(t *testing.T, ue *amf_context.AmfUe) {
	t.Helper()
	ue.SetEventChannel(t.Context())
	var pending *amf_context.N1N2Message
	ue.RunOnEventChannel(t.Context(), func() { pending = ue.N1N2Message })
	awaitAnswer(t, ue, pending)
}

// awaitAnswer waits until the answer to the notification for message, if there is one, has been handled.
func awaitAnswer(t *testing.T, ue *amf_context.AmfUe, message *amf_context.N1N2Message) {
	t.Helper()
	for waiting := true; waiting; {
		if !ue.RunOnEventChannel(t.Context(), func() { waiting = message != nil && message.Notifying }) {
			t.Fatal("the UE's event channel has stopped")
		}
		if waiting {
			time.Sleep(time.Millisecond)
		}
	}
}

func TestSendN1N2TransferFailureNotificationUsesExactCallbackURI(t *testing.T) {
	var receivedRequestURI string
	receivedBody := models.NewN1N2MsgTxfrFailureNotificationWithDefaults()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		receivedRequestURI = r.URL.RequestURI()
		defer r.Body.Close()
		if err := json.NewDecoder(r.Body).Decode(receivedBody); err != nil {
			t.Fatalf("failed to decode callback body: %v", err)
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer server.Close()

	callbackURI := server.URL + "/n1n2/failure?token=abc"
	jsonData := models.NewN1N2MessageTransferReqData()
	jsonData.SetN1n2FailureTxfNotifURI(callbackURI)
	ue := &amf_context.AmfUe{
		TxLog: zap.NewNop().Sugar(),
		N1N2Message: &amf_context.N1N2Message{
			Request: models.N1N2MessageTransferRequest{
				JsonData: jsonData,
			},
			Status:      models.N1N2MESSAGETRANSFERCAUSE_ATTEMPTING_TO_REACH_UE,
			ResourceUri: "/namf-comm/v1/n1-n2-messages/1",
		},
	}

	SendN1N2TransferFailureNotification(ue, models.N1N2MESSAGETRANSFERCAUSE_UE_NOT_RESPONDING)
	awaitNotification(t, ue)

	// Close waits for the handler, which orders its writes before these reads.
	server.Close()
	if receivedRequestURI != "/n1n2/failure?token=abc" {
		t.Fatalf("expected exact callback URI path, got %q", receivedRequestURI)
	}
	if receivedBody.GetN1n2MsgDataUri() != "/namf-comm/v1/n1-n2-messages/1" {
		t.Fatalf("expected resource URI to be preserved, got %q", receivedBody.GetN1n2MsgDataUri())
	}
	if ue.N1N2Message != nil {
		t.Fatal("expected N1N2 message state to be cleared after successful callback")
	}
}

func TestSendN1MessageNotifyUsesExactCallbackURI(t *testing.T) {
	var receivedRequestURI string
	receivedRequest := models.NewN1MessageNotifyRequestWithDefaults()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		receivedRequestURI = r.URL.RequestURI()
		defer r.Body.Close()
		requestBody, err := io.ReadAll(r.Body)
		if err != nil {
			t.Fatalf("failed to read request body: %v", err)
		}
		if !strings.HasPrefix(r.Header.Get("Content-Type"), "multipart/") {
			t.Fatalf("expected multipart content type, got %q", r.Header.Get("Content-Type"))
		}
		if err := openapi.Decode(receivedRequest, requestBody, r.Header.Get("Content-Type")); err != nil {
			t.Fatalf("failed to decode N1 message notify request: %v", err)
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer server.Close()

	callbackURI := server.URL + "/n1-message/notify?subscription=7"
	subscription := models.NewUeN1N2InfoSubscriptionCreateData()
	subscription.SetN1NotifyCallbackUri(callbackURI)
	subscription.SetN1MessageClass(models.N1MESSAGECLASS_UPDP)

	ue := &amf_context.AmfUe{}
	ue.N1N2MessageSubscription.Store(int64(7), *subscription)

	SendN1MessageNotify(ue, models.N1MESSAGECLASS_UPDP, []byte{0x01, 0x02, 0x03}, nil)

	// Close waits for the handler, which orders its writes before these reads.
	server.Close()
	if receivedRequestURI != "/n1-message/notify?subscription=7" {
		t.Fatalf("expected exact callback URI path, got %q", receivedRequestURI)
	}
	jsonData := receivedRequest.GetJsonData()
	if subscriptionId, ok := jsonData.GetN1NotifySubscriptionIdOk(); !ok || *subscriptionId != "7" {
		t.Fatalf("expected subscription id 7, got %+v", subscriptionId)
	}
	receivedN1Message := receivedRequest.GetBinaryDataN1Message()
	if receivedN1Message == nil {
		t.Fatal("expected binary N1 message to be decoded")
	}
	receivedN1Bytes, err := io.ReadAll(receivedN1Message)
	if err != nil {
		t.Fatalf("failed to read decoded binary N1 message: %v", err)
	}
	if !bytes.Equal(receivedN1Bytes, []byte{0x01, 0x02, 0x03}) {
		t.Fatalf("unexpected binary N1 payload %v", receivedN1Bytes)
	}
}

func TestSendAmfStatusChangeNotifyUsesExactCallbackURI(t *testing.T) {
	var receivedRequestURI string
	receivedBody := models.NewAmfStatusChangeNotificationWithDefaults()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		receivedRequestURI = r.URL.RequestURI()
		defer r.Body.Close()
		if err := json.NewDecoder(r.Body).Decode(receivedBody); err != nil {
			t.Fatalf("failed to decode callback body: %v", err)
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer server.Close()

	guami := models.Guami{PlmnId: models.PlmnIdNid{Mcc: "001", Mnc: "01"}, AmfId: "cafe01"}
	subscription := models.NewSubscriptionDataAmf(server.URL + "/status/change?tracking=1")
	subscription.SetGuamiList([]models.Guami{guami})

	amfSelf := amf_context.AMF_Self()
	amfSelf.AMFStatusSubscriptions.Store("test-subscription", *subscription)
	defer amfSelf.AMFStatusSubscriptions.Delete("test-subscription")

	SendAmfStatusChangeNotify(models.STATUSCHANGE_AMF_UNAVAILABLE, []models.Guami{guami})

	// Close waits for the handler, which orders its writes before these reads.
	server.Close()
	if receivedRequestURI != "/status/change?tracking=1" {
		t.Fatalf("expected exact callback URI path, got %q", receivedRequestURI)
	}
	if len(receivedBody.GetAmfStatusInfoList()) != 1 {
		t.Fatalf("expected one status info entry, got %d", len(receivedBody.GetAmfStatusInfoList()))
	}
	if receivedBody.GetAmfStatusInfoList()[0].GetStatusChange() != models.STATUSCHANGE_AMF_UNAVAILABLE {
		t.Fatalf("unexpected status change %q", receivedBody.GetAmfStatusInfoList()[0].GetStatusChange())
	}
}

// A sender that could not be told of the failure is still to be told of it, with the same cause,
// whichever cause a later attempt gives.
func TestFailedNotificationKeepsItsCause(t *testing.T) {
	var causes []models.N1N2MessageTransferCause
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		notification := models.NewN1N2MsgTxfrFailureNotificationWithDefaults()
		if err := json.NewDecoder(r.Body).Decode(notification); err != nil {
			t.Errorf("decode notification: %v", err)
		}
		causes = append(causes, notification.GetCause())
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer server.Close()

	jsonData := models.NewN1N2MessageTransferReqData()
	jsonData.SetN1n2FailureTxfNotifURI(server.URL)
	ue := &amf_context.AmfUe{TxLog: zap.NewNop().Sugar(), N1N2Message: &amf_context.N1N2Message{
		Request: models.N1N2MessageTransferRequest{JsonData: jsonData},
		Status:  models.N1N2MESSAGETRANSFERCAUSE_ATTEMPTING_TO_REACH_UE,
	}}
	want := models.N1N2MESSAGETRANSFERCAUSE_UE_NOT_REACHABLE_FOR_SESSION
	for _, cause := range []models.N1N2MessageTransferCause{want, models.N1N2MESSAGETRANSFERCAUSE_UE_NOT_RESPONDING} {
		if SendN1N2TransferFailureNotification(ue, cause) {
			t.Error("a sender that is still to be told was reported as told")
		}
		awaitNotification(t, ue)
	}

	server.Close() // waits for the handler, which orders its writes before these reads
	if !slices.Equal(causes, []models.N1N2MessageTransferCause{want, want}) {
		t.Errorf("notified causes %v, want %s twice", causes, want)
	}
	if ue.N1N2Message == nil || ue.N1N2Message.FailureCause != want {
		t.Errorf("pending message %+v, want it kept with failure cause %s", ue.N1N2Message, want)
	}
}

// The caller, on the UE's event channel, does not wait for the sender's answer. Until it comes the
// notification is not sent again, and it does not drop a message queued in the meantime.
func TestFailureNotificationDoesNotWaitForTheSender(t *testing.T) {
	received, answer := make(chan struct{}, 2), make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		received <- struct{}{}
		<-answer
		w.WriteHeader(http.StatusNoContent)
	}))
	defer server.Close()

	jsonData := models.NewN1N2MessageTransferReqData()
	jsonData.SetN1n2FailureTxfNotifURI(server.URL)
	failed := &amf_context.N1N2Message{
		Request: models.N1N2MessageTransferRequest{JsonData: jsonData},
		Status:  models.N1N2MESSAGETRANSFERCAUSE_ATTEMPTING_TO_REACH_UE,
	}
	ue := &amf_context.AmfUe{TxLog: zap.NewNop().Sugar(), N1N2Message: failed}
	ue.SetEventChannel(t.Context())

	returned := make(chan struct{})
	ue.RunSerialized(func() {
		defer close(returned)
		for range 2 {
			if SendN1N2TransferFailureNotification(ue, models.N1N2MESSAGETRANSFERCAUSE_UE_NOT_RESPONDING) {
				t.Error("a sender that is still to be told was reported as told")
			}
		}
	})
	select {
	case <-returned:
	case <-time.After(10 * time.Second):
		close(answer)
		t.Fatal("the UE's event channel waits for the sender's answer")
	}

	<-received
	next := &amf_context.N1N2Message{}
	ue.RunOnEventChannel(t.Context(), func() { ue.N1N2Message = next })
	close(answer)
	for notifying := true; notifying; time.Sleep(time.Millisecond) {
		ue.RunOnEventChannel(t.Context(), func() { notifying = failed.Notifying })
	}
	if ue.N1N2Message != next {
		t.Error("the message queued in the meantime was dropped")
	}
	if len(received) != 0 {
		t.Error("the notification was sent twice")
	}
}

// The outcome of the notification is stored, or a restart of the AMF would restore the message as it was
// stored before; but not over the context that the UE has got in the meantime.
func TestNotificationOutcomeIsStored(t *testing.T) {
	const supi = "imsi-208930100009901"
	for name, tc := range map[string]struct {
		answer               int
		replaced             bool
		newer                *amf_context.N1N2Message
		wantStored, wantKept bool
	}{
		"accepted":                      {answer: http.StatusNoContent, wantStored: true},
		"not accepted":                  {answer: http.StatusInternalServerError, wantStored: true, wantKept: true},
		"accepted, UE context replaced": {answer: http.StatusNoContent, replaced: true},
		"accepted, another message queued": {
			answer: http.StatusNoContent, newer: &amf_context.N1N2Message{}, wantStored: true, wantKept: true,
		},
	} {
		t.Run(name, func(t *testing.T) {
			answer := make(chan struct{})
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				<-answer
				w.WriteHeader(tc.answer)
			}))
			defer server.Close()

			jsonData := models.NewN1N2MessageTransferReqData()
			jsonData.SetN1n2FailureTxfNotifURI(server.URL)
			ue := &amf_context.AmfUe{TxLog: zap.NewNop().Sugar(), N1N2Message: &amf_context.N1N2Message{
				Request: models.N1N2MessageTransferRequest{JsonData: jsonData},
				Status:  models.N1N2MESSAGETRANSFERCAUSE_ATTEMPTING_TO_REACH_UE,
			}}
			ue.SetSupi(supi)
			ue.SetEventChannel(t.Context())
			held := ue
			if tc.replaced {
				held = &amf_context.AmfUe{}
			}
			pool := &amf_context.AMF_Self().UePool
			pool.Store(supi, held)
			t.Cleanup(func() { pool.Delete(supi) })

			original := storeContextInDB
			t.Cleanup(func() { storeContextInDB = original })
			stored, kept := false, false
			storeContextInDB = func(ue *amf_context.AmfUe) { stored, kept = true, ue.N1N2Message != nil }

			notified := ue.N1N2Message
			ue.RunOnEventChannel(t.Context(), func() {
				SendN1N2TransferFailureNotification(ue, models.N1N2MESSAGETRANSFERCAUSE_UE_NOT_RESPONDING)
				if tc.newer != nil {
					ue.N1N2Message = tc.newer
				}
			})
			close(answer)
			awaitAnswer(t, ue, notified)
			if stored != tc.wantStored || kept != tc.wantKept {
				t.Errorf("stored %t with the message %t, want %t with it %t", stored, kept, tc.wantStored, tc.wantKept)
			}
		})
	}
}
