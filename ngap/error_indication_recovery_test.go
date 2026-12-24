// SPDX-FileCopyrightText: 2026 Forsway Scandinavia AB
// SPDX-License-Identifier: Apache-2.0

package ngap

import (
	ctxt "context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/omec-project/amf/context"
	"github.com/omec-project/amf/logger"
	ngaputil "github.com/omec-project/amf/ngap/util"
	"github.com/omec-project/ngap/v2/ngapType"
	"github.com/omec-project/openapi/v2/models"
)

// pendingMessage is the shape a DDN-triggered transfer leaves behind: N2 information the
// AMF is holding on the SMF's behalf.
func pendingMessage() *context.N1N2Message {
	return &context.N1N2Message{
		Status: models.N1N2MESSAGETRANSFERCAUSE_ATTEMPTING_TO_REACH_UE,
		N2Info: []byte{0x01, 0x02, 0x03},
	}
}

// staleUeErrorIndication is what a gNB sends when the AMF addresses it about a UE the gNB
// has already let go.
func staleUeErrorIndication() *ngapType.Cause {
	cause := &ngapType.Cause{Present: ngapType.CausePresentRadioNetwork}
	cause.RadioNetwork = new(ngapType.CauseRadioNetwork)
	cause.RadioNetwork.Value = ngapType.CauseRadioNetworkPresentUnknownLocalUENGAPID

	return cause
}

func ranWithPagedUe(t *testing.T, ranUeNgapID int64) (*context.AmfRan, *context.RanUe, *context.AmfUe) {
	t.Helper()

	ran := context.NewAmfRanDefault()
	ran.AnType = models.ACCESSTYPE__3_GPP_ACCESS

	ranUe, err := ran.NewRanUe(ranUeNgapID)
	if err != nil {
		t.Fatalf("create RanUe: %v", err)
	}

	ranUe.Log = logger.NgapLog

	amfUe := context.AMF_Self().NewAmfUe("")
	amfUe.AttachRanUe(ranUe)
	amfUe.N1N2Message = pendingMessage()

	// Paging is addressed by 5G-S-TMSI and bounded by the registration area, so a UE
	// without both is not pageable and would exercise the build-failure branch instead.
	amfUe.Guti = "20893cafe0000000001"
	amfUe.RegistrationArea[models.ACCESSTYPE__3_GPP_ACCESS] = []models.Tai{
		{PlmnId: models.PlmnId{Mcc: "208", Mnc: "93"}, Tac: "000001"},
	}

	return ran, ranUe, amfUe
}

// stopPagingTimer halts a real T3513 retry timer SendPaging may have started. Without
// this, the timer's goroutine keeps running after the test returns and, on every 6s
// retry, broadcasts a stale Paging PDU to every RAN in the process-wide AmfRanPool that
// serves this UE's TAI (208/93/000001) - including RANs later tests create for that same
// TAI, clobbering whatever those tests expected to read back from their connection.
func stopPagingTimer(amfUe *context.AmfUe) {
	if amfUe.T3513 != nil {
		amfUe.T3513.Stop()
	}
}

// awaitRecovery waits for the recovery an error indication queued on the UE's event channel.
func awaitRecovery(t *testing.T, amfUe *context.AmfUe) {
	t.Helper()

	if !amfUe.RunOnEventChannel(t.Context(), func() {}) {
		t.Fatal("the error indication queued nothing on the UE's event channel")
	}
}

// awaitNotification waits for the sender's answer to a failure notification for ue, if one is on its way.
func awaitNotification(t *testing.T, ue *context.AmfUe) {
	t.Helper()
	ue.SetEventChannel(t.Context())
	for waiting := true; waiting; {
		if !ue.RunOnEventChannel(t.Context(), func() { waiting = ue.N1N2Message != nil && ue.N1N2Message.Notifying }) {
			t.Fatal("the UE's event channel has stopped")
		}
		if waiting {
			time.Sleep(time.Millisecond)
		}
	}
}

// The defect: the AMF chose N2 over paging because the UE looked connected, the write
// succeeded, and it answered N1N2_TRANSFER_INITIATED -- so nothing upstream retries. This
// indication is the only notice it gets that the message went nowhere.
func TestErrorIndicationForAStaleUeIdReleasesTheContextAndPages(t *testing.T) {
	ran, ranUe, amfUe := ranWithPagedUe(t, 11)
	amfUeNgapID := ranUe.AmfUeNgapId

	// This test drives the real SendPaging, which starts a genuine T3513 retry timer
	// (6s x 4 retries): left running, it goes on broadcasting Paging PDUs to every RAN
	// serving this TAI - including other tests' - long after this test returns.
	t.Cleanup(func() { stopPagingTimer(amfUe) })

	recoverPendingMessageAfterStaleUeNgapID(ran, amfUeNgapIDIe(amfUeNgapID), nil,
		staleUeErrorIndication())
	awaitRecovery(t, amfUe)

	if context.AMF_Self().RanUeFindByAmfUeNgapIDLocal(amfUeNgapID) != nil {
		t.Error("the stale UE context is still held; the next transfer would repeat the failure")
	}

	if amfUe.RanUe[models.ACCESSTYPE__3_GPP_ACCESS] != nil {
		t.Error("the UE still points at the released RanUe, so it still looks connected")
	}

	if got := amfUe.GetOnGoing(models.ACCESSTYPE__3_GPP_ACCESS).Procedure; got != context.OnGoingProcedurePaging {
		t.Errorf("ongoing procedure = %q, want %q", got, context.OnGoingProcedurePaging)
	}

	// The pending message must survive: it is what the paging exists to deliver.
	if amfUe.N1N2Message == nil {
		t.Error("the pending message was discarded, so the page has nothing to deliver")
	}
}

// A message that cannot be paged for is dropped only once its sender has been told, and one that is
// pending only to tell its sender of a failure is not paged for.
func TestFailedPageForPendingMessageIsNotified(t *testing.T) {
	const anType = models.ACCESSTYPE__3_GPP_ACCESS
	for name, tc := range map[string]struct {
		answer            int
		failureCause      models.N1N2MessageTransferCause
		wantNotifications int32
		wantKept          bool
	}{
		"sender told":              {answer: http.StatusNoContent, wantNotifications: 1},
		"sender not told":          {answer: http.StatusInternalServerError, wantNotifications: 1, wantKept: true},
		"nothing left to page for": {failureCause: models.N1N2MESSAGETRANSFERCAUSE_FAILURE_CAUSE_UNSPECIFIED, wantKept: true},
	} {
		t.Run(name, func(t *testing.T) {
			var notifications atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				notifications.Add(1)
				w.WriteHeader(tc.answer)
			}))
			defer server.Close()

			amfUe := context.AMF_Self().NewAmfUe("")
			t.Cleanup(amfUe.Remove)
			amfUe.N1N2Message = pendingMessage()
			amfUe.N1N2Message.FailureCause = tc.failureCause
			data := models.NewN1N2MessageTransferReqData()
			data.SetN1n2FailureTxfNotifURI(server.URL)
			amfUe.N1N2Message.Request.SetJsonData(*data)

			// Without a 5G-GUTI, no Paging can be built.
			amfUe.Guti = ""
			pageForPendingMessage(amfUe, anType)
			awaitNotification(t, amfUe)

			if got := notifications.Load(); got != tc.wantNotifications {
				t.Errorf("%d notifications sent, want %d", got, tc.wantNotifications)
			}
			if kept := amfUe.N1N2Message != nil; kept != tc.wantKept {
				t.Errorf("message kept %t, want %t", kept, tc.wantKept)
			}
			if got := amfUe.GetOnGoing(anType).Procedure; got == context.OnGoingProcedurePaging {
				t.Error("the UE is left with a paging procedure that never started")
			}
		})
	}
}

// Every other error indication must be inert. Releasing a UE context on, say, a protocol
// cause would turn a transient complaint into a dropped session.
func TestErrorIndicationWithAnotherCauseChangesNothing(t *testing.T) {
	ran, ranUe, amfUe := ranWithPagedUe(t, 12)
	amfUeNgapID := ranUe.AmfUeNgapId

	other := &ngapType.Cause{Present: ngapType.CausePresentRadioNetwork}
	other.RadioNetwork = new(ngapType.CauseRadioNetwork)
	other.RadioNetwork.Value = ngapType.CauseRadioNetworkPresentRadioConnectionWithUeLost

	recoverPendingMessageAfterStaleUeNgapID(ran, amfUeNgapIDIe(amfUeNgapID), nil, other)

	if context.AMF_Self().RanUeFindByAmfUeNgapIDLocal(amfUeNgapID) == nil {
		t.Error("a UE context was released on a cause that does not say the id is unknown")
	}

	if got := amfUe.GetOnGoing(models.ACCESSTYPE__3_GPP_ACCESS).Procedure; got == context.OnGoingProcedurePaging {
		t.Error("paging was started on a cause that does not say the id is unknown")
	}
}

// The AMF-assigned id is unique across the AMF, not within one gNB, so a peer naming
// another gNB's UE must not be able to have that subscriber's context destroyed.
func TestErrorIndicationFromAnotherGnbIsIgnored(t *testing.T) {
	_, ranUe, _ := ranWithPagedUe(t, 13)
	amfUeNgapID := ranUe.AmfUeNgapId

	unrelated := context.NewAmfRanDefault()
	unrelated.AnType = models.ACCESSTYPE__3_GPP_ACCESS

	recoverPendingMessageAfterStaleUeNgapID(unrelated, amfUeNgapIDIe(amfUeNgapID), nil,
		staleUeErrorIndication())

	if context.AMF_Self().RanUeFindByAmfUeNgapIDLocal(amfUeNgapID) == nil {
		t.Error("an unrelated gNB had another gNB's UE context released on its word")
	}
}

// Nothing pending means nothing to deliver: release the stale context, but do not page.
func TestErrorIndicationWithNothingPendingDoesNotPage(t *testing.T) {
	ran, ranUe, amfUe := ranWithPagedUe(t, 14)
	amfUe.N1N2Message = nil
	amfUeNgapID := ranUe.AmfUeNgapId

	recoverPendingMessageAfterStaleUeNgapID(ran, amfUeNgapIDIe(amfUeNgapID), nil,
		staleUeErrorIndication())
	awaitRecovery(t, amfUe)

	if context.AMF_Self().RanUeFindByAmfUeNgapIDLocal(amfUeNgapID) != nil {
		t.Error("the stale UE context should still be released even with nothing pending")
	}

	if got := amfUe.GetOnGoing(models.ACCESSTYPE__3_GPP_ACCESS).Procedure; got == context.OnGoingProcedurePaging {
		t.Error("paging was started with no pending message to deliver")
	}
}

func amfUeNgapIDIe(value int64) *ngapType.AMFUENGAPID {
	return &ngapType.AMFUENGAPID{Value: value}
}

// The defect was a handler that decoded, logged, and returned. Driving the real message
// through it is what proves the recovery is actually wired in -- asserting on the helper
// alone passes just as happily when nothing calls it.
func TestHandleErrorIndicationRecoversThroughTheRealMessage(t *testing.T) {
	ran, ranUe, amfUe := ranWithPagedUe(t, 15)
	amfUeNgapID := ranUe.AmfUeNgapId

	// This test drives the real SendPaging, which starts a genuine T3513 retry timer
	// (6s x 4 retries): left running, it goes on broadcasting Paging PDUs to every RAN
	// serving this TAI - including other tests' - long after this test returns.
	t.Cleanup(func() { stopPagingTimer(amfUe) })

	pdu := &ngapType.NGAPPDU{
		Present: ngapType.NGAPPDUPresentInitiatingMessage,
		InitiatingMessage: &ngapType.InitiatingMessage{
			ProcedureCode: ngapType.ProcedureCode{Value: ngapType.ProcedureCodeErrorIndication},
			Value: ngapType.InitiatingMessageValue{
				Present: ngapType.InitiatingMessagePresentErrorIndication,
				ErrorIndication: &ngapType.ErrorIndication{
					ProtocolIEs: ngapType.ProtocolIEContainerErrorIndicationIEs{
						List: []ngapType.ErrorIndicationIEs{
							{
								Id: ngapType.ProtocolIEID{Value: ngapType.ProtocolIEIDAMFUENGAPID},
								Value: ngapType.ErrorIndicationIEsValue{
									Present:     ngapType.ErrorIndicationIEsPresentAMFUENGAPID,
									AMFUENGAPID: &ngapType.AMFUENGAPID{Value: amfUeNgapID},
								},
							},
							{
								Id: ngapType.ProtocolIEID{Value: ngapType.ProtocolIEIDRANUENGAPID},
								Value: ngapType.ErrorIndicationIEsValue{
									Present:     ngapType.ErrorIndicationIEsPresentRANUENGAPID,
									RANUENGAPID: &ngapType.RANUENGAPID{Value: ranUe.RanUeNgapId},
								},
							},
							{
								Id: ngapType.ProtocolIEID{Value: ngapType.ProtocolIEIDCause},
								Value: ngapType.ErrorIndicationIEsValue{
									Present: ngapType.ErrorIndicationIEsPresentCause,
									Cause:   staleUeErrorIndication(),
								},
							},
						},
					},
				},
			},
		},
	}

	HandleErrorIndication(ran, pdu)
	awaitRecovery(t, amfUe)

	if context.AMF_Self().RanUeFindByAmfUeNgapIDLocal(amfUeNgapID) != nil {
		t.Error("HandleErrorIndication left the stale UE context in place")
	}

	if got := amfUe.GetOnGoing(models.ACCESSTYPE__3_GPP_ACCESS).Procedure; got != context.OnGoingProcedurePaging {
		t.Errorf("ongoing procedure after HandleErrorIndication = %q, want %q",
			got, context.OnGoingProcedurePaging)
	}
}

// The paging starts T3513, which the UE's messages stop on its event channel, so the recovery waits
// its turn there. A message ahead of it may have delivered what was pending, and then nothing is
// left to page for.
func TestErrorIndicationRecoveryWaitsForTheUesMessages(t *testing.T) {
	ran, ranUe, amfUe := ranWithPagedUe(t, 16)
	t.Cleanup(func() { stopPagingTimer(amfUe) })
	busy := make(chan struct{})
	amfUe.RunSerialized(func() {
		<-busy
		amfUe.N1N2Message = nil // delivered
	})

	recoverPendingMessageAfterStaleUeNgapID(ran, amfUeNgapIDIe(ranUe.AmfUeNgapId), nil,
		staleUeErrorIndication())
	if got := amfUe.GetOnGoing(models.ACCESSTYPE__3_GPP_ACCESS).Procedure; got == context.OnGoingProcedurePaging {
		t.Error("the paging started while one of the UE's messages was being handled")
	}
	close(busy)
	awaitRecovery(t, amfUe)

	if got := amfUe.GetOnGoing(models.ACCESSTYPE__3_GPP_ACCESS).Procedure; got == context.OnGoingProcedurePaging {
		t.Error("the UE was paged for a message already delivered")
	}
}

// A setup is no longer pending once it is sent, but the gNB may answer that it does not know the UE.
// The setup is pending again then, and the UE is paged for it; a message queued since goes first. If
// the UE has connected again it is not paged, and the sender is told.
func TestErrorIndicationRestoresTheSentSetup(t *testing.T) {
	const anType = models.ACCESSTYPE__3_GPP_ACCESS
	newer := pendingMessage()
	for name, tc := range map[string]struct {
		queued     *context.N1N2Message
		reconnects bool
		wantTold   int32
	}{
		"nothing queued since": {},
		"another queued since": {queued: newer},
		"UE connected again":   {reconnects: true, wantTold: 1},
	} {
		t.Run(name, func(t *testing.T) {
			var told atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				told.Add(1)
				w.WriteHeader(http.StatusNoContent)
			}))
			defer server.Close()

			ran, ranUe, amfUe := ranWithPagedUe(t, 41)
			t.Cleanup(amfUe.Remove)
			t.Cleanup(func() { stopPagingTimer(amfUe) })
			sent := amfUe.N1N2Message
			data := models.NewN1N2MessageTransferReqData()
			data.SetN1n2FailureTxfNotifURI(server.URL)
			sent.Request.SetJsonData(*data)
			amfUe.N1N2Message, ranUe.SentPendingSetup = tc.queued, sent

			ran.Conn = &ngaputil.TestConn{}
			gate := make(chan struct{})
			if tc.reconnects {
				again, err := ran.NewRanUe(42)
				if err != nil {
					t.Fatalf("create RanUe: %v", err)
				}
				again.Log = logger.NgapLog
				// Queued ahead of the recovery, as the UE's message on the new connection would be.
				amfUe.RunSerialized(func() {
					<-gate
					amfUe.AttachRanUe(again)
				})
			}
			recoverPendingMessageAfterStaleUeNgapID(ran, amfUeNgapIDIe(ranUe.AmfUeNgapId), nil, staleUeErrorIndication())
			close(gate)
			awaitRecovery(t, amfUe)
			awaitNotification(t, amfUe)

			want := sent
			if tc.queued != nil {
				want = tc.queued
			}
			if tc.reconnects {
				want = nil
			}
			if amfUe.N1N2Message != want {
				t.Errorf("pending message %p, want %p", amfUe.N1N2Message, want)
			}
			paging := amfUe.GetOnGoing(anType).Procedure == context.OnGoingProcedurePaging
			if paging == tc.reconnects {
				t.Errorf("paged %t, want %t", paging, !tc.reconnects)
			}
			if got := told.Load(); got != tc.wantTold {
				t.Errorf("%d notifications sent, want %d", got, tc.wantTold)
			}
			if ranUe.SentPendingSetup != nil {
				t.Error("the sent setup is still held by the released connection")
			}
		})
	}
}

// The gNB's answer to a setup shows that it knows the UE, so the setup sent is not needed any more.
func TestSetupAnswerForgetsTheSentSetup(t *testing.T) {
	initialResponse := func(ranUe *context.RanUe) *ngapType.NGAPPDU {
		return &ngapType.NGAPPDU{
			Present: ngapType.NGAPPDUPresentSuccessfulOutcome,
			SuccessfulOutcome: &ngapType.SuccessfulOutcome{
				Value: ngapType.SuccessfulOutcomeValue{
					Present: ngapType.SuccessfulOutcomePresentInitialContextSetup,
					InitialContextSetup: &ngapType.InitialContextSetupResponse{
						ProtocolIEs: ngapType.ProtocolIEContainerInitialContextSetupResponseIEs{
							List: []ngapType.InitialContextSetupResponseIEs{{
								Id: ngapType.ProtocolIEID{Value: ngapType.ProtocolIEIDRANUENGAPID},
								Value: ngapType.InitialContextSetupResponseIEsValue{
									RANUENGAPID: &ngapType.RANUENGAPID{Value: ranUe.RanUeNgapId},
								},
							}},
						},
					},
				},
			},
		}
	}
	for name, answer := range map[string]func(*context.AmfRan, *context.RanUe){
		"Initial Context Setup Response": func(ran *context.AmfRan, ranUe *context.RanUe) {
			HandleInitialContextSetupResponse(ctxt.Background(), ran, initialResponse(ranUe))
		},
		"Initial Context Setup Failure": func(ran *context.AmfRan, ranUe *context.RanUe) {
			HandleInitialContextSetupFailure(ctxt.Background(), ran, initialContextSetupFailure(ranUe))
		},
		"PDU Session Resource Setup Response": func(ran *context.AmfRan, ranUe *context.RanUe) {
			HandlePDUSessionResourceSetupResponse(ctxt.Background(), ran, setupResponseNaming(ranUe))
		},
	} {
		t.Run(name, func(t *testing.T) {
			ran, ranUe, amfUe := ranWithPagedUe(t, 43)
			t.Cleanup(amfUe.Remove)
			ranUe.SentPendingSetup, amfUe.N1N2Message = amfUe.N1N2Message, nil
			answer(ran, ranUe)
			if ranUe.SentPendingSetup != nil {
				t.Error("the sent setup is still held after the gNB's answer")
			}
		})
	}
}
