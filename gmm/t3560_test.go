// Copyright (C) 2026 Intel Corporation
// SPDX-License-Identifier: Apache-2.0

package gmm

import (
	"testing"
	"time"

	"github.com/omec-project/amf/context"
	"github.com/omec-project/nas/v2"
	"github.com/omec-project/openapi/v2/models"
	"github.com/omec-project/util/fsm"
)

// failingUE is procedureUE for a UE the FSM takes back to Deregistered, whose entry resets OnGoing.
func failingUE(state fsm.StateType) *context.AmfUe {
	ue := procedureUE(state)
	ue.OnGoing = map[models.AccessType]*context.OnGoingProcedureWithPrio{
		models.ACCESSTYPE__3_GPP_ACCESS: {Procedure: context.OnGoingProcedureRegistration},
	}
	return ue
}

// startT3560 gives the UE a running T3560 for access, and stops it at the end of the test if
// nothing else has.
func startT3560(t *testing.T, ue *context.AmfUe, access models.AccessType) *context.Timer {
	t.Helper()
	t3560 := context.NewTimer(time.Hour, 0, func(int32) {}, func() {})
	ue.T3560 = t3560
	ue.T3560AccessType = access
	t.Cleanup(func() {
		if ue.T3560 == t3560 { // a stopped Timer cannot be stopped again
			t3560.Stop()
		}
	})
	return t3560
}

// TestAFailedProcedureStopsT3560: the message T3560 guards is not retransmitted once the procedure
// that sent it has ended (TS 24.501 table 10.2.2), but a T3560 of the other access keeps running.
func TestAFailedProcedureStopsT3560(t *testing.T) {
	disableKafkaForRelayTest(t)
	observeAbortedRegistrations(t)
	const access = models.ACCESSTYPE__3_GPP_ACCESS
	for _, c := range []struct {
		state fsm.StateType
		event fsm.EventType
	}{
		{context.Authentication, AuthFailEvent},
		{context.Authentication, AuthErrorEvent},
		{context.SecurityMode, SecurityModeFailEvent},
		{context.SecurityMode, SecurityModeAbortEvent},
	} {
		for _, owner := range []models.AccessType{access, models.ACCESSTYPE_NON_3_GPP_ACCESS} {
			t.Run(string(c.event)+" with the T3560 of "+string(owner), func(t *testing.T) {
				ue := failingUE(c.state)
				t3560 := startT3560(t, ue, owner)

				if err := GmmFSM.SendEvent(t.Context(), ue.State[access], c.event,
					fsm.ArgsType{ArgAmfUe: ue, ArgAccessType: access}); err != nil {
					t.Fatalf("SendEvent: %v", err)
				}

				if !ue.State[access].Is(context.Deregistered) {
					t.Fatalf("state = %v, want Deregistered", ue.State[access].Current())
				}
				if owner == access && ue.T3560 != nil {
					t.Error("T3560 still runs after the procedure ended")
				}
				if owner != access && ue.T3560 != t3560 {
					t.Error("the failure stopped the other access's T3560")
				}
			})
		}
	}
}

// TestAnUnexpectedMessageStopsT3560: a message that Authentication or SecurityMode does not expect
// resets the UE to Deregistered, and T3560 with it.
func TestAnUnexpectedMessageStopsT3560(t *testing.T) {
	disableKafkaForRelayTest(t)
	observeAbortedRegistrations(t)
	const access = models.ACCESSTYPE__3_GPP_ACCESS
	for _, state := range []fsm.StateType{context.Authentication, context.SecurityMode} {
		t.Run(string(state), func(t *testing.T) {
			ue := failingUE(state)
			startT3560(t, ue, access)
			message := nas.NewGmmMessage()
			message.SetMessageType(nas.MsgTypeDeregistrationRequestUEOriginatingDeregistration)

			if err := GmmFSM.SendEvent(t.Context(), ue.State[access], GmmMessageEvent, fsm.ArgsType{
				ArgAmfUe: ue, ArgAccessType: access, ArgNASMessage: message, ArgProcedureCode: int64(0),
			}); err != nil {
				t.Fatalf("SendEvent: %v", err)
			}

			if !ue.State[access].Is(context.Deregistered) {
				t.Fatalf("state = %v, want Deregistered", ue.State[access].Current())
			}
			if ue.T3560 != nil {
				t.Error("T3560 still runs after the UE returned to Deregistered")
			}
		})
	}
}

// TestASecurityModeAbortWithoutT3560: with T3560 disabled in the configuration there is none to stop.
func TestASecurityModeAbortWithoutT3560(t *testing.T) {
	disableKafkaForRelayTest(t)
	observeAbortedRegistrations(t)
	const access = models.ACCESSTYPE__3_GPP_ACCESS
	ue := failingUE(context.SecurityMode)

	if err := GmmFSM.SendEvent(t.Context(), ue.State[access], SecurityModeAbortEvent,
		fsm.ArgsType{ArgAmfUe: ue, ArgAccessType: access}); err != nil {
		t.Fatalf("SendEvent: %v", err)
	}
}
