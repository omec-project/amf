// SPDX-FileCopyrightText: 2026 Forsway Scandinavia AB
// SPDX-License-Identifier: Apache-2.0

package gmm

import (
	"bytes"
	ctxt "context"
	"go/ast"
	"go/parser"
	"go/token"
	"testing"

	"github.com/omec-project/amf/context"
	"github.com/omec-project/nas/v2/nasMessage"
	"github.com/omec-project/openapi/v2/models"
	"github.com/omec-project/util/fsm"
	"github.com/omec-project/util/li/iri"
	"go.uber.org/zap"
)

// calledIn reports the names called inside one function of a file, in source order, restricted to
// selector calls like pkg.Fn and to bare calls like Fn.
func calledIn(t *testing.T, file, fn string) []string {
	t.Helper()

	fset := token.NewFileSet()

	parsed, err := parser.ParseFile(fset, file, nil, parser.ParseComments)
	if err != nil {
		t.Fatalf("parsing %s: %v", file, err)
	}

	var target *ast.FuncDecl

	for _, decl := range parsed.Decls {
		if fd, isFunc := decl.(*ast.FuncDecl); isFunc && fd.Name != nil && fd.Name.Name == fn {
			target = fd
			break
		}
	}

	if target == nil {
		t.Fatalf("no %s in %s; if it was renamed, move this guard with it rather than deleting it",
			fn, file)
	}

	var names []string

	ast.Inspect(target, func(n ast.Node) bool {
		call, isCall := n.(*ast.CallExpr)
		if !isCall {
			return true
		}

		switch fun := call.Fun.(type) {
		case *ast.SelectorExpr:
			if pkg, isIdent := fun.X.(*ast.Ident); isIdent && fun.Sel != nil {
				names = append(names, pkg.Name+"."+fun.Sel.Name)
			}
		case *ast.Ident:
			names = append(names, fun.Name)
		}

		return true
	})

	return names
}

func indexOf(names []string, want string) int {
	for i, n := range names {
		if n == want {
			return i
		}
	}

	return -1
}

// TestANetworkInitiatedDeregistrationIsReportedWhereItCompletes guards the placement of an
// interception obligation.
//
// NetworkInitiatedDeregistrationProcedure branches on whether the UE is connected and registered.
// The arm taken in the ordinary case only sends a DEREGISTRATION REQUEST, but it is a
// deregistration all the same: the UE answers with a DEREGISTRATION ACCEPT,
// HandleDeregistrationAccept runs, the state becomes Deregistered, and every SM context is
// released below the branch on both arms. Reported from the `else` arm alone, a target the
// network forcibly deregistered produces no AMFDeregistration and no AMFIdentifierDeassociation,
// and is indistinguishable to the agency from one that simply went quiet.
//
// The rule this encodes: the obligation belongs where the procedure *completes*, not where it is
// started. A branch chosen at the beginning of a procedure may complete it by another route.
//
// Structural, for the ordering against the event; that the accept reports only a
// deregistration this element initiated is TestADeregistrationAcceptReportsOnlyTheNetworksDeregistration.
func TestANetworkInitiatedDeregistrationIsReportedWhereItCompletes(t *testing.T) {
	const file = "handler.go"

	accept := calledIn(t, file, "HandleDeregistrationAccept")

	report := indexOf(accept, "reportDeregistration")
	if report < 0 {
		t.Fatal("HandleDeregistrationAccept does not report the deregistration. It is the point " +
			"at which a network-initiated deregistration completes — the UE has accepted and the " +
			"event below sets the state to Deregistered — so a target the network deregistered " +
			"produces no record at all and looks to the agency exactly like one that went quiet")
	}

	// Before the event that writes the state, because deregisteringEveryAccess must read the
	// state the record describes rather than the state the event is about to write.
	if event := indexOf(accept, "GmmFSM.SendEvent"); event >= 0 && report > event {
		t.Error("the deregistration is reported after the event that sets the state to " +
			"Deregistered, so the binding decision reads a state the record does not describe")
	}

	if indexOf(accept, "reportIdentifierDeassociation") < 0 {
		t.Error("HandleDeregistrationAccept does not release the identifier binding. The " +
			"mediation function is left holding a SUPI↔5G-GUTI association this element has " +
			"abandoned")
	}

	// And the other arm still reports, because it completes the procedure itself rather than
	// waiting for an accept. Losing that would move the silence rather than remove it.
	initiating := calledIn(t, file, "NetworkInitiatedDeregistrationProcedure")
	if indexOf(initiating, "reportDeregistration") < 0 {
		t.Error("NetworkInitiatedDeregistrationProcedure no longer reports on the arm that " +
			"completes the deregistration itself — the UE that is not connected, which is " +
			"deregistered in place without an accept ever arriving")
	}
}

// A message other than DEREGISTRATION ACCEPT while the network-initiated deregistration waits
// for one moves the access to Deregistered through the same event, which records nothing
// itself. So the branch that sends it reports the deregistration, and the binding when it goes.
func TestAnotherMessageInPlaceOfTheAcceptIsReported(t *testing.T) {
	calls := calledIn(t, "sm.go", "DeregisteredInitiated")

	for _, want := range []string{"reportDeregistration", "reportIdentifierDeassociation"} {
		if indexOf(calls, want) < 0 {
			t.Errorf("DeregisteredInitiated does not call %s on the state-mismatch branch", want)
		}
	}
}

// TestAUEInitiatedDeregistrationIsReportedAsTheUEAskedForIt: HandleDeregistrationRequest reports
// a deregistration the UE asked for as UE-initiated, for the access the request names rather than
// the one it arrived over. A request for both accesses arriving over 3GPP releases the SM contexts
// of both, and a record naming 3GPP alone would contradict what the element goes on to do.
//
// The AMFIdentifierDeassociation's sUCI is the "SUCI used in the procedure" (TS 33.128 table
// 6.2.2.2.7-2), as the AMFDeregistration's is, so both reports are handed the identity the
// DEREGISTRATION REQUEST carried. Handed none, the deassociation of a UE that deregistered by its
// SUCI leaves that SUCI out.
func TestAUEInitiatedDeregistrationIsReportedAsTheUEAskedForIt(t *testing.T) {
	disableKafkaForRelayTest(t)
	dereg, deasso := observeDeregistrations(t)

	const arrivedOn = models.ACCESSTYPE__3_GPP_ACCESS
	ue := &context.AmfUe{
		GmmLog:       zap.NewNop().Sugar(),
		TxLog:        zap.NewNop().Sugar(),
		NASLog:       zap.NewNop().Sugar(),
		RanUe:        map[models.AccessType]*context.RanUe{},
		ReleaseCause: map[models.AccessType]*context.CauseAll{},
		State: map[models.AccessType]*fsm.State{
			arrivedOn:                          fsm.NewState(context.Registered),
			models.ACCESSTYPE_NON_3_GPP_ACCESS: fsm.NewState(context.Deregistered),
		},
	}
	ran := context.NewAmfRanDefault()
	ran.AnType = arrivedOn
	ue.RanUe[arrivedOn] = &context.RanUe{AmfUe: ue, Ran: ran, Log: zap.NewNop().Sugar()}

	identity := []byte{0x01, 0x02, 0xf8, 0x39, 0xf0, 0xff}
	request := &nasMessage.DeregistrationRequestUEOriginatingDeregistration{}
	request.SetAccessType(nasMessage.AccessTypeBoth)
	request.MobileIdentity5GS.SetLen(uint16(len(identity)))
	request.SetMobileIdentity5GSContents(identity)

	// The events after the reports are not what this asserts.
	if err := HandleDeregistrationRequest(ctxt.Background(), ue, arrivedOn, request); err != nil {
		t.Logf("HandleDeregistrationRequest: %v", err)
	}

	if len(*dereg) != 1 {
		t.Fatalf("reported %d deregistrations, want 1", len(*dereg))
	}
	got := (*dereg)[0]
	if got.networkInitiated {
		t.Error("a deregistration the UE asked for was reported as network-initiated")
	}
	if got.access != iri.AccessBoth {
		t.Errorf("a request for both accesses arriving over 3GPP was reported for access %v, want both (%v): "+
			"the record names the access the message arrived on, not the ones the element releases",
			got.access, iri.AccessBoth)
	}
	if !bytes.Equal(got.identity, identity) {
		t.Errorf("the deregistration was handed identity %x, want the one the request carried %x",
			got.identity, identity)
	}
	if len(*deasso) != 1 {
		t.Fatalf("reported %d deassociations, want 1: the UE left every access", len(*deasso))
	}
	if !bytes.Equal((*deasso)[0], identity) {
		t.Errorf("the deassociation was handed identity %x, the deregistration %x: the two records of one "+
			"procedure disagree about the SUCI it used", (*deasso)[0], identity)
	}
}

// TestAUEInitiatedDeregistrationIsReportedOnlyForWhatItDeregisters: a DEREGISTRATION REQUEST is
// reported only when it deregisters an access the UE is registered on (TS 33.128 clause
// 6.2.2.2.3), and the binding is released only when no access is left registered (clause
// 6.2.2.2.7). The access the request arrived over is in DeregistrationInitiated when the handler
// runs, as the state machine leaves it, and still counts as registered. A request naming only the
// other access leaves it registered, and an access type this element does not recognise
// deregisters nothing.
func TestAUEInitiatedDeregistrationIsReportedOnlyForWhatItDeregisters(t *testing.T) {
	disableKafkaForRelayTest(t)

	const arrivedOn = models.ACCESSTYPE__3_GPP_ACCESS
	for _, c := range []struct {
		name       string
		requested  uint8
		other      fsm.StateType
		wantDereg  int
		wantAccess iri.AccessType
		wantDeasso int
	}{
		{"the other access, not registered there", nasMessage.AccessTypeNon3GPP, context.Deregistered, 0, 0, 0},
		{"the other access, registered there", nasMessage.AccessTypeNon3GPP, context.Registered, 1, iri.AccessNonThreeGPP, 0},
		{"its own access, registered on the other", nasMessage.AccessType3GPP, context.Registered, 1, iri.AccessThreeGPP, 0},
		{"its own access, registered nowhere else", nasMessage.AccessType3GPP, context.Deregistered, 1, iri.AccessThreeGPP, 1},
		{"both accesses, registered on one", nasMessage.AccessTypeBoth, context.Deregistered, 1, iri.AccessBoth, 1},
		{"an unrecognised access type", 0, context.Deregistered, 0, 0, 0},
	} {
		t.Run(c.name, func(t *testing.T) {
			dereg, deasso := observeDeregistrations(t)
			ue := &context.AmfUe{
				GmmLog:       zap.NewNop().Sugar(),
				TxLog:        zap.NewNop().Sugar(),
				NASLog:       zap.NewNop().Sugar(),
				RanUe:        map[models.AccessType]*context.RanUe{},
				ReleaseCause: map[models.AccessType]*context.CauseAll{},
				OnGoing: map[models.AccessType]*context.OnGoingProcedureWithPrio{
					arrivedOn:                          {},
					models.ACCESSTYPE_NON_3_GPP_ACCESS: {},
				},
				State: map[models.AccessType]*fsm.State{
					arrivedOn:                          fsm.NewState(context.DeregistrationInitiated),
					models.ACCESSTYPE_NON_3_GPP_ACCESS: fsm.NewState(c.other),
				},
			}
			ran := context.NewAmfRanDefault()
			ran.AnType = arrivedOn
			ue.RanUe[arrivedOn] = &context.RanUe{AmfUe: ue, Ran: ran, Log: zap.NewNop().Sugar()}

			request := &nasMessage.DeregistrationRequestUEOriginatingDeregistration{}
			request.SetAccessType(c.requested)

			// The events after the reports are not what this asserts.
			if err := HandleDeregistrationRequest(ctxt.Background(), ue, arrivedOn, request); err != nil {
				t.Logf("HandleDeregistrationRequest: %v", err)
			}

			if len(*dereg) != c.wantDereg {
				t.Fatalf("reported %d deregistrations, want %d", len(*dereg), c.wantDereg)
			}
			if c.wantDereg > 0 && (*dereg)[0].access != c.wantAccess {
				t.Errorf("reported the deregistration for access %v, want %v", (*dereg)[0].access, c.wantAccess)
			}
			if len(*deasso) != c.wantDeasso {
				t.Errorf("reported %d deassociations, want %d", len(*deasso), c.wantDeasso)
			}
		})
	}
}
