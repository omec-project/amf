// SPDX-FileCopyrightText: 2026 Forsway Scandinavia AB
// SPDX-License-Identifier: Apache-2.0

package gmm

import (
	ctxt "context"
	"testing"

	"github.com/omec-project/amf/context"
	"github.com/omec-project/nas/v2"
	"github.com/omec-project/nas/v2/nasMessage"
	"github.com/omec-project/openapi/v2/models"
	"github.com/omec-project/util/fsm"
	"github.com/omec-project/util/li/iri"
	"go.uber.org/zap"
)

// deregReport is one call of the reportDeregistration hook.
type deregReport struct {
	networkInitiated bool
	access           iri.AccessType
	identity         []byte
}

// observeDeregistrations replaces both deregistration hooks for the test and records their calls:
// each deregistration with its arguments, and the identity each deassociation was handed. What
// lawfulintercept makes of those arguments is asserted in that package; what is asserted here is
// that each handler hands over the direction, scope and identity of the procedure it ends.
func observeDeregistrations(t *testing.T) (*[]deregReport, *[][]byte) {
	t.Helper()
	dereg, deasso := &[]deregReport{}, &[][]byte{}
	restoreDereg, restoreDeasso := reportDeregistration, reportIdentifierDeassociation
	reportDeregistration = func(_ *context.AmfUe, networkInitiated bool, access iri.AccessType, identity []byte) {
		*dereg = append(*dereg, deregReport{networkInitiated, access, identity})
	}
	reportIdentifierDeassociation = func(_ *context.AmfUe, identity []byte) { *deasso = append(*deasso, identity) }
	t.Cleanup(func() {
		reportDeregistration, reportIdentifierDeassociation = restoreDereg, restoreDeasso
	})
	return dereg, deasso
}

// TestAnUnexpectedMessageEndsOnlyTheNetworksDeregistrationOnce: another message from the UE in
// DeregistrationInitiated ends a network-initiated deregistration, which is reported there. A
// UE-originating deregistration naming an access type HandleDeregistrationRequest does not act
// on also leaves the UE in that state without deregistering any access, so ending it here
// reports nothing.
func TestAnUnexpectedMessageEndsOnlyTheNetworksDeregistrationOnce(t *testing.T) {
	disableKafkaForRelayTest(t)
	const access = models.ACCESSTYPE__3_GPP_ACCESS
	for _, c := range []struct {
		name       string
		target     uint8
		wantDereg  int
		wantDeasso int
	}{
		{"network-initiated", nasMessage.AccessType3GPP, 1, 1},
		{"UE-originating, unrecognized access type", 0, 0, 0},
	} {
		t.Run(c.name, func(t *testing.T) {
			dereg, deasso := observeDeregistrations(t)

			ue := &context.AmfUe{
				GmmLog: zap.NewNop().Sugar(),
				RanUe:  map[models.AccessType]*context.RanUe{},
				State: map[models.AccessType]*fsm.State{
					access:                             fsm.NewState(context.DeregistrationInitiated),
					models.ACCESSTYPE_NON_3_GPP_ACCESS: fsm.NewState(context.Deregistered),
				},
				OnGoing: map[models.AccessType]*context.OnGoingProcedureWithPrio{
					access: {Procedure: context.OnGoingProcedureNothing},
				},
				DeregistrationTargetAccessType: c.target,
			}
			msg := nas.NewGmmMessage()
			msg.SetMessageType(nas.MsgTypeServiceRequest)

			DeregisteredInitiated(ctxt.Background(), ue.State[access], GmmMessageEvent, fsm.ArgsType{
				ArgAmfUe: ue, ArgAccessType: access, ArgNASMessage: msg,
			})

			if len(*dereg) != c.wantDereg || len(*deasso) != c.wantDeasso {
				t.Errorf("reported %d deregistrations and %d deassociations, want %d and %d",
					len(*dereg), len(*deasso), c.wantDereg, c.wantDeasso)
			}
			assertNetworkInitiatedOver3GPP(t, *dereg)
		})
	}
}

// TestADeregistrationAcceptReportsOnlyTheNetworksDeregistration: a DEREGISTRATION ACCEPT
// completes a network-initiated deregistration, which is reported there. A UE whose own request
// named an access type HandleDeregistrationRequest does not act on is left in
// DeregistrationInitiated too, without deregistering any access; an accept it sends must not
// be reported as a network-initiated deregistration.
func TestADeregistrationAcceptReportsOnlyTheNetworksDeregistration(t *testing.T) {
	disableKafkaForRelayTest(t)
	const access = models.ACCESSTYPE__3_GPP_ACCESS
	for _, c := range []struct {
		name       string
		target     uint8
		wantDereg  int
		wantDeasso int
	}{
		{"network-initiated", nasMessage.AccessType3GPP, 1, 1},
		{"UE-originating, unrecognized access type", 0, 0, 0},
	} {
		t.Run(c.name, func(t *testing.T) {
			dereg, deasso := observeDeregistrations(t)

			ue := &context.AmfUe{
				GmmLog: zap.NewNop().Sugar(),
				RanUe:  map[models.AccessType]*context.RanUe{},
				State: map[models.AccessType]*fsm.State{
					access:                             fsm.NewState(context.DeregistrationInitiated),
					models.ACCESSTYPE_NON_3_GPP_ACCESS: fsm.NewState(context.Deregistered),
				},
				OnGoing: map[models.AccessType]*context.OnGoingProcedureWithPrio{
					access: {Procedure: context.OnGoingProcedureNothing},
				},
				DeregistrationTargetAccessType: c.target,
			}

			if err := HandleDeregistrationAccept(ctxt.Background(), ue, access,
				nasMessage.NewDeregistrationAcceptUETerminatedDeregistration(0)); err != nil {
				t.Logf("HandleDeregistrationAccept: %v", err)
			}

			if len(*dereg) != c.wantDereg || len(*deasso) != c.wantDeasso {
				t.Errorf("reported %d deregistrations and %d deassociations, want %d and %d",
					len(*dereg), len(*deasso), c.wantDereg, c.wantDeasso)
			}
			assertNetworkInitiatedOver3GPP(t, *dereg)
		})
	}
}

// assertNetworkInitiatedOver3GPP checks that every reported deregistration is the one the network
// started over 3GPP access: a record of it as UE-initiated tells the agency the target chose to
// leave when the network removed it.
func assertNetworkInitiatedOver3GPP(t *testing.T, reports []deregReport) {
	t.Helper()
	for _, r := range reports {
		if !r.networkInitiated {
			t.Error("the network-initiated deregistration was reported as UE-initiated")
		}
		if r.access != iri.AccessThreeGPP {
			t.Errorf("the deregistration was reported for access %v, want 3GPP (%v)", r.access, iri.AccessThreeGPP)
		}
	}
}
