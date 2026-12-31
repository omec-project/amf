// Copyright (C) 2026 Intel Corporation
// SPDX-License-Identifier: Apache-2.0

package message

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/omec-project/amf/context"
	"github.com/omec-project/amf/factory"
	"github.com/omec-project/amf/logger"
	ngap_message "github.com/omec-project/amf/ngap/message"
	"github.com/omec-project/nas/v2/nasMessage"
	"github.com/omec-project/openapi/v2/models"
	"github.com/omec-project/util/fsm"
)

// The UE's messages stop and clear its timers on its event channel, so a timer's last expiry must
// clear the pointer there too: cleared from the timer's own goroutine, it changes under a handler
// that is running.
func TestALastExpiryClearsTheTimerOnTheEventChannel(t *testing.T) {
	self := context.AMF_Self()
	for _, c := range []struct {
		name  string
		cfg   *factory.TimerValue
		start func(*context.RanUe)
		timer func(*context.AmfUe) *context.Timer
	}{
		{
			"T3522", &self.T3522Cfg,
			func(ue *context.RanUe) {
				SendDeregistrationRequest(ue, nasMessage.AccessType3GPP, true, 0)
			},
			func(ue *context.AmfUe) *context.Timer { return ue.T3522 },
		},
		{
			"T3565", &self.T3565Cfg,
			func(ue *context.RanUe) { SendNotification(ue, nil) },
			func(ue *context.AmfUe) *context.Timer { return ue.T3565 },
		},
		{
			"T3513", &self.T3513Cfg,
			func(ue *context.RanUe) { ngap_message.SendPaging(ue.AmfUe, nil) },
			func(ue *context.AmfUe) *context.Timer { return ue.T3513 },
		},
	} {
		t.Run(c.name, func(t *testing.T) {
			original := *c.cfg
			t.Cleanup(func() { *c.cfg = original })
			// No retries: the first expiry is the last.
			*c.cfg = factory.TimerValue{Enable: true, ExpireTime: time.Millisecond}

			// Not DeregistrationInitiated, so the T3522 abort leaves the UE in place.
			ranUe := relayingUe(t)
			ue := ranUe.AmfUe
			ue.TxLog = logger.GmmLog
			ue.State = map[models.AccessType]*fsm.State{
				models.ACCESSTYPE__3_GPP_ACCESS: fsm.NewState(context.Registered),
			}
			ue.OnGoing = map[models.AccessType]*context.OnGoingProcedureWithPrio{
				models.ACCESSTYPE__3_GPP_ACCESS: {Procedure: context.OnGoingProcedureNothing},
			}
			ue.SetEventChannel(t.Context())
			t.Cleanup(ue.Remove)

			if !ue.RunOnEventChannel(t.Context(), func() {
				c.start(ranUe)
				started := c.timer(ue)
				if started == nil {
					t.Error("the timer was not started")
					return
				}
				time.Sleep(50 * time.Millisecond) // the timer runs out while this handler runs
				if c.timer(ue) != started {
					t.Error("the expiry cleared the timer while a handler was running")
				}
			}) {
				t.Fatal("the handler did not run")
			}

			deadline := time.Now().Add(5 * time.Second)
			for cleared := false; !cleared; {
				if time.Now().After(deadline) {
					t.Fatal("the expiry never cleared the timer")
				}
				if !ue.RunOnEventChannel(t.Context(), func() { cleared = c.timer(ue) == nil }) {
					t.Fatal("the UE was removed")
				}
			}
		})
	}
}

// The last expiry of T3513 ends the paging, whichever access it was for, and no other procedure. Left
// recorded as ongoing, it would have later transfers refused until the UE connects by itself.
func TestTheLastT3513ExpiryEndsThePaging(t *testing.T) {
	const (
		access = models.ACCESSTYPE__3_GPP_ACCESS
		other  = models.ACCESSTYPE_NON_3_GPP_ACCESS
	)
	self := context.AMF_Self()
	original := self.T3513Cfg
	t.Cleanup(func() { self.T3513Cfg = original })
	self.T3513Cfg = factory.TimerValue{Enable: true, ExpireTime: time.Millisecond}

	for _, c := range []struct {
		paged, untouched models.AccessType
		procedure        context.OnGoingProcedure // on the untouched access
	}{
		{access, other, context.OnGoingProcedureRegistration},
		{other, access, context.OnGoingProcedureN2Handover},
	} {
		t.Run(string(c.paged), func(t *testing.T) {
			ue := relayingUe(t).GetAmfUe()
			ue.TxLog = logger.GmmLog
			ue.OnGoing = map[models.AccessType]*context.OnGoingProcedureWithPrio{
				c.paged:     {Procedure: context.OnGoingProcedurePaging, Ppi: 5},
				c.untouched: {Procedure: c.procedure},
			}
			ue.SetEventChannel(t.Context())
			t.Cleanup(ue.Remove)
			ue.RunOnEventChannel(t.Context(), func() { ngap_message.SendPaging(ue, nil) })

			deadline := time.Now().Add(5 * time.Second)
			for cleared := false; !cleared; {
				if time.Now().After(deadline) {
					t.Fatal("T3513 never ran out")
				}
				ue.RunOnEventChannel(t.Context(), func() { cleared = ue.T3513 == nil })
			}

			if got := ue.GetOnGoing(c.paged); got.Procedure != context.OnGoingProcedureNothing || got.Ppi != 0 {
				t.Errorf("ongoing procedure = %+v after the paging failed, want none", got)
			}
			if got := ue.GetOnGoing(c.untouched).Procedure; got != c.procedure {
				t.Errorf("the other access's procedure = %q, want %q", got, c.procedure)
			}
		})
	}
}

// A paging for one message can replace one still under way for another, whose T3513 is then stopped.
func TestANewPagingStopsTheT3513ItReplaces(t *testing.T) {
	self := context.AMF_Self()
	original := self.T3513Cfg
	t.Cleanup(func() { self.T3513Cfg = original })
	self.T3513Cfg = factory.TimerValue{Enable: true, ExpireTime: time.Hour}

	ue := relayingUe(t).GetAmfUe()
	ue.TxLog = logger.GmmLog
	ue.SetEventChannel(t.Context())
	t.Cleanup(ue.Remove)

	var expiries atomic.Int32
	replaced := context.NewTimer(5*time.Millisecond, 100000, func(int32) { expiries.Add(1) }, func() {})
	ue.RunOnEventChannel(t.Context(), func() {
		ue.T3513 = replaced
		ngap_message.SendPaging(ue, nil)
		if ue.T3513 == replaced {
			t.Error("the new paging did not record its own T3513")
		}
	})
	time.Sleep(20 * time.Millisecond) // an expiry under way when the timer was stopped may still run
	before := expiries.Load()
	time.Sleep(50 * time.Millisecond)
	if after := expiries.Load(); after != before {
		t.Errorf("the replaced T3513 expired %d more times", after-before)
	}
	ue.RunOnEventChannel(t.Context(), ue.EndPaging)
}

// An expiry can be queued behind messages that stop its timer and start the next one. It must then
// leave the new procedure alone: here it would remove a UE whose second deregistration has only
// just started.
func TestAStaleT3522ExpiryLeavesALaterDeregistrationAlone(t *testing.T) {
	self := context.AMF_Self()
	original, config := self.T3522Cfg, factory.AmfConfig.Configuration
	t.Cleanup(func() { self.T3522Cfg, factory.AmfConfig.Configuration = original, config })
	noKafka := false
	factory.AmfConfig.Configuration = &factory.Configuration{KafkaInfo: factory.KafkaInfo{EnableKafka: &noKafka}}

	ranUe := relayingUe(t)
	ue := ranUe.AmfUe
	ue.TxLog = logger.GmmLog
	ue.State = map[models.AccessType]*fsm.State{
		models.ACCESSTYPE__3_GPP_ACCESS: fsm.NewState(context.DeregistrationInitiated),
	}
	ue.SetEventChannel(t.Context())
	t.Cleanup(func() {
		if !ue.IsRemoved() {
			ue.Remove()
		}
	})

	var second *context.Timer
	ue.RunOnEventChannel(t.Context(), func() {
		// Queued now, so ahead of the expiry: the first deregistration ends and another starts.
		ue.RunSerialized(func() {
			ue.T3522.Stop()
			self.T3522Cfg = factory.TimerValue{Enable: true, ExpireTime: time.Hour}
			SendDeregistrationRequest(ranUe, nasMessage.AccessType3GPP, true, 0)
			second = ue.T3522
		})
		self.T3522Cfg = factory.TimerValue{Enable: true, ExpireTime: time.Millisecond}
		SendDeregistrationRequest(ranUe, nasMessage.AccessType3GPP, true, 0)
		time.Sleep(50 * time.Millisecond) // the first timer runs out behind the closure above
	})

	// Behind the expiry, and run only if it did not remove the UE.
	if !ue.RunOnEventChannel(t.Context(), func() {
		if ue.T3522 != second {
			t.Error("the first timer's expiry cleared the second timer")
		}
		second.Stop()
	}) {
		t.Error("the first timer's expiry removed the UE during its second deregistration")
	}
}

// The same for the timers whose expiry reports a message as failed: one that was answered while the
// expiry was queued must not be.
func TestAStaleExpiryReportsNoFailedTransfer(t *testing.T) {
	self := context.AMF_Self()
	for _, c := range []struct {
		name  string
		cfg   *factory.TimerValue
		start func(*context.RanUe)
		timer func(*context.AmfUe) **context.Timer
	}{
		{
			"T3565", &self.T3565Cfg,
			func(ue *context.RanUe) { SendNotification(ue, nil) },
			func(ue *context.AmfUe) **context.Timer { return &ue.T3565 },
		},
		{
			"T3513", &self.T3513Cfg,
			func(ue *context.RanUe) { ngap_message.SendPaging(ue.AmfUe, nil) },
			func(ue *context.AmfUe) **context.Timer { return &ue.T3513 },
		},
	} {
		for _, answered := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s answered=%t", c.name, answered), func(t *testing.T) {
				original := *c.cfg
				t.Cleanup(func() { *c.cfg = original })
				*c.cfg = factory.TimerValue{Enable: true, ExpireTime: time.Millisecond}

				var failures atomic.Int32
				smf := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
					failures.Add(1)
					w.WriteHeader(http.StatusNoContent)
				}))
				t.Cleanup(smf.Close)

				ranUe := relayingUe(t)
				ue := ranUe.AmfUe
				ue.TxLog = logger.GmmLog
				ue.OnGoing = map[models.AccessType]*context.OnGoingProcedureWithPrio{
					models.ACCESSTYPE__3_GPP_ACCESS: {Procedure: context.OnGoingProcedurePaging},
				}
				data := models.NewN1N2MessageTransferReqData()
				data.SetN1n2FailureTxfNotifURI(smf.URL)
				ue.N1N2Message = &context.N1N2Message{
					Request: models.N1N2MessageTransferRequest{JsonData: data},
					Status:  models.N1N2MESSAGETRANSFERCAUSE_ATTEMPTING_TO_REACH_UE,
				}
				ue.SetEventChannel(t.Context())
				t.Cleanup(ue.Remove)

				ue.RunOnEventChannel(t.Context(), func() {
					// Queued now, so ahead of the expiry, and run once this handler has returned, so
					// after the timer has started.
					ue.RunSerialized(func() {
						if timer := c.timer(ue); answered {
							(*timer).Stop()
							*timer = nil
						}
					})
					c.start(ranUe)
					time.Sleep(50 * time.Millisecond) // the timer runs out behind the closure above
				})
				// Behind the expiry, until the sender has answered the notification it may have started.
				for pending := true; pending; time.Sleep(time.Millisecond) {
					ue.RunOnEventChannel(t.Context(), func() { pending = ue.N1N2Message != nil && ue.N1N2Message.Notifying })
				}

				want := int32(1)
				if answered {
					want = 0
				}
				if got := failures.Load(); got != want {
					t.Errorf("reported %d failed transfers, want %d", got, want)
				}
			})
		}
	}
}

// A timer can run out before the call that starts it has recorded it. Its last expiry is handled on
// the event channel, so behind the handler that made the call, and finds the timer recorded: it must
// not be taken for a stale one, which would leave the timer set for good.
func TestAnImmediateExpiryIsNotTakenForAStaleOne(t *testing.T) {
	self := context.AMF_Self()
	t3513, t3522, t3565 := self.T3513Cfg, self.T3522Cfg, self.T3565Cfg
	t.Cleanup(func() { self.T3513Cfg, self.T3522Cfg, self.T3565Cfg = t3513, t3522, t3565 })
	immediate := factory.TimerValue{Enable: true, ExpireTime: time.Nanosecond}
	self.T3513Cfg, self.T3522Cfg, self.T3565Cfg = immediate, immediate, immediate

	// Not DeregistrationInitiated, so the T3522 abort leaves the UE in place.
	ranUe := relayingUe(t)
	ue := ranUe.AmfUe
	ue.TxLog = logger.GmmLog
	ue.State = map[models.AccessType]*fsm.State{
		models.ACCESSTYPE__3_GPP_ACCESS: fsm.NewState(context.Registered),
	}
	ue.OnGoing = map[models.AccessType]*context.OnGoingProcedureWithPrio{
		models.ACCESSTYPE__3_GPP_ACCESS: {Procedure: context.OnGoingProcedureNothing},
	}
	ue.SetEventChannel(t.Context())
	t.Cleanup(ue.Remove)

	for range 50 {
		ue.RunOnEventChannel(t.Context(), func() {
			ngap_message.SendPaging(ue, nil)
			SendDeregistrationRequest(ranUe, nasMessage.AccessType3GPP, true, 0)
			SendNotification(ranUe, nil)
		})
		deadline := time.Now().Add(5 * time.Second)
		for cleared := false; !cleared; {
			if time.Now().After(deadline) {
				t.Fatal("an expiry was taken for a stale one")
			}
			ue.RunOnEventChannel(t.Context(), func() {
				cleared = ue.T3513 == nil && ue.T3522 == nil && ue.T3565 == nil
			})
		}
	}
}
