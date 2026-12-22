// Copyright (C) 2026 Intel Corporation
// SPDX-License-Identifier: Apache-2.0

package message

import (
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
