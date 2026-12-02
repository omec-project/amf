// SPDX-FileCopyrightText: 2026 Forsway Scandinavia AB
// SPDX-License-Identifier: Apache-2.0

package ngap

import (
	ctxt "context"
	"testing"
	"time"

	"github.com/omec-project/amf/context"
	"github.com/omec-project/ngap/v2/ngapType"
	"github.com/omec-project/openapi/v2/models"
	"github.com/omec-project/util/fsm"
)

// An INITIAL CONTEXT SETUP FAILURE while T3550 runs ends the registration procedure with the
// access Deregistered, so the procedure is handed to lawfulintercept.ReportAbortedRegistration,
// which consumes the record of whether it began from Registered. It is handed over before the
// access is written Deregistered: once it is, the report finds no procedure under way and
// reports nothing.
func TestAnInitialContextSetupFailureAccountsForTheRegistrationItEnds(t *testing.T) {
	ran, ranUe, amfUe := newReleasingUe(t, "imsi-208930100009986", context.UeContextN2NormalRelease, 986)
	amfUe.State[models.ACCESSTYPE__3_GPP_ACCESS] = fsm.NewState(context.ContextSetup)
	amfUe.T3550 = context.NewTimer(time.Hour, 0, func(int32) {}, func() {})
	amfUe.T3550AccessType = models.ACCESSTYPE__3_GPP_ACCESS
	amfUe.SetRegisteredAtProcedureStart(models.ACCESSTYPE__3_GPP_ACCESS, true)

	type call struct {
		ue          *context.AmfUe
		access      models.AccessType
		removed     bool
		inProcedure bool
	}
	var calls []call
	original := reportAbortedRegistration
	reportAbortedRegistration = func(ue *context.AmfUe, access models.AccessType, removed bool) {
		calls = append(calls, call{ue, access, removed, ue.State[access].Is(context.ContextSetup)})
		original(ue, access, removed)
	}
	t.Cleanup(func() { reportAbortedRegistration = original })

	HandleInitialContextSetupFailure(ctxt.Background(), ran, initialContextSetupFailure(ranUe))

	if want := (call{amfUe, models.ACCESSTYPE__3_GPP_ACCESS, false, true}); len(calls) != 1 || calls[0] != want {
		t.Errorf("the failure reported %+v, want %+v: once, for its access, before the access is written Deregistered", calls, want)
	}
	if amfUe.RegisteredAtProcedureStart(models.ACCESSTYPE__3_GPP_ACCESS) {
		t.Error("the failure left the registration it ends unaccounted for")
	}
}

// TestAnInitialContextSetupFailureLeavesTheOtherAccessesT3550: T3550 is one per UE. An
// INITIAL CONTEXT SETUP FAILURE from the N3IWF while a 3GPP accept still waits for its
// REGISTRATION COMPLETE must leave the 3GPP T3550 running and the non-3GPP access as it is:
// the timer says nothing about a registration on the access the failure arrived on.
func TestAnInitialContextSetupFailureLeavesTheOtherAccessesT3550(t *testing.T) {
	ran, ranUe, amfUe := newReleasingUe(t, "imsi-208930100009987", context.UeContextN2NormalRelease, 987)
	ran.AnType = models.ACCESSTYPE_NON_3_GPP_ACCESS
	amfUe.State[models.ACCESSTYPE__3_GPP_ACCESS] = fsm.NewState(context.ContextSetup)
	amfUe.State[models.ACCESSTYPE_NON_3_GPP_ACCESS] = fsm.NewState(context.ContextSetup)
	t3550 := context.NewTimer(time.Hour, 0, func(int32) {}, func() {})
	amfUe.T3550 = t3550
	amfUe.T3550AccessType = models.ACCESSTYPE__3_GPP_ACCESS
	t.Cleanup(func() {
		if amfUe.T3550 == t3550 { // a stopped Timer cannot be stopped again
			t3550.Stop()
		}
	})

	HandleInitialContextSetupFailure(ctxt.Background(), ran, initialContextSetupFailure(ranUe))

	if amfUe.T3550 != t3550 {
		t.Error("a non-3GPP INITIAL CONTEXT SETUP FAILURE stopped the 3GPP registration's T3550")
	}
	if !amfUe.State[models.ACCESSTYPE_NON_3_GPP_ACCESS].Is(context.ContextSetup) {
		t.Error("the failure deregistered the non-3GPP access on the strength of the 3GPP T3550")
	}
}

func initialContextSetupFailure(ranUe *context.RanUe) *ngapType.NGAPPDU {
	return &ngapType.NGAPPDU{
		Present: ngapType.NGAPPDUPresentUnsuccessfulOutcome,
		UnsuccessfulOutcome: &ngapType.UnsuccessfulOutcome{
			ProcedureCode: ngapType.ProcedureCode{Value: ngapType.ProcedureCodeInitialContextSetup},
			Value: ngapType.UnsuccessfulOutcomeValue{
				Present: ngapType.UnsuccessfulOutcomePresentInitialContextSetup,
				InitialContextSetup: &ngapType.InitialContextSetupFailure{
					ProtocolIEs: ngapType.ProtocolIEContainerInitialContextSetupFailureIEs{
						List: []ngapType.InitialContextSetupFailureIEs{{
							Id: ngapType.ProtocolIEID{Value: ngapType.ProtocolIEIDRANUENGAPID},
							Value: ngapType.InitialContextSetupFailureIEsValue{
								Present:     ngapType.InitialContextSetupFailureIEsPresentRANUENGAPID,
								RANUENGAPID: &ngapType.RANUENGAPID{Value: ranUe.RanUeNgapId},
							},
						}},
					},
				},
			},
		},
	}
}

// A UE context release that finds no security context removes the UE, and every access with
// it, so the procedure under way is handed to lawfulintercept.ReportAbortedRegistration as a
// removal, which consumes the record of whether it began from Registered.
func TestAReleaseThatRemovesTheUEAccountsForItsRegistrations(t *testing.T) {
	const supi = "imsi-208930100009988"
	ran, ranUe, amfUe := newReleasingUe(t, supi, context.UeContextReleaseUeContext, 988)
	amfUe.SecurityContextAvailable = false
	amfUe.State[models.ACCESSTYPE__3_GPP_ACCESS] = fsm.NewState(context.ContextSetup)
	amfUe.SetRegisteredAtProcedureStart(models.ACCESSTYPE__3_GPP_ACCESS, true)
	recordDatastoreWrites(t)

	HandleUEContextReleaseComplete(ctxt.Background(), ran, releaseCompletePdu(ranUe))

	if _, ok := context.AMF_Self().UePool.Load(supi); ok {
		t.Fatal("the UE was kept; this test no longer drives the removal")
	}
	if amfUe.RegisteredAtProcedureStart(models.ACCESSTYPE__3_GPP_ACCESS) {
		t.Error("the removal left the registration it ends unaccounted for")
	}
}

// The release that completes a network-initiated deregistration removes the UE context, and a
// registration on the other access with it, so it is handed to
// lawfulintercept.ReportAbortedRegistration as a removal.
func TestTheReleaseAfterANetworkDeregistrationAccountsForTheOtherAccess(t *testing.T) {
	type call struct {
		ue      *context.AmfUe
		access  models.AccessType
		removed bool
	}
	var calls []call
	original := reportAbortedRegistration
	reportAbortedRegistration = func(ue *context.AmfUe, access models.AccessType, removed bool) {
		calls = append(calls, call{ue, access, removed})
	}
	t.Cleanup(func() { reportAbortedRegistration = original })

	ran, ranUe, amfUe := newReleasingUe(t, "imsi-208930100009990",
		context.UeContextReleaseDueToNwInitiatedDeregistraion, 990)
	recordDatastoreWrites(t)

	HandleUEContextReleaseComplete(ctxt.Background(), ran, releaseCompletePdu(ranUe))

	if want := (call{amfUe, models.ACCESSTYPE__3_GPP_ACCESS, true}); len(calls) != 1 || calls[0] != want {
		t.Errorf("the release reported %+v, want %+v", calls, want)
	}
}
