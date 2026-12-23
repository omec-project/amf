// SPDX-FileCopyrightText: 2026 Forsway Scandinavia AB
// SPDX-License-Identifier: Apache-2.0

package message

import (
	"go/ast"
	"go/parser"
	"go/token"
	"go/types"
	"testing"

	"github.com/omec-project/amf/context"
	"github.com/omec-project/nas/v2/nasMessage"
)

// callsIn reports the calls inside one function of send.go, closures included, in source
// order: selector calls as "x.Fn" and bare calls as "Fn".
func callsIn(t *testing.T, fn string) []string {
	t.Helper()

	const file = "send.go"

	parsed, err := parser.ParseFile(token.NewFileSet(), file, nil, 0)
	if err != nil {
		t.Fatalf("parsing %s: %v", file, err)
	}

	var target *ast.FuncDecl
	for _, decl := range parsed.Decls {
		if fd, isFunc := decl.(*ast.FuncDecl); isFunc && fd.Name.Name == fn {
			target = fd
			break
		}
	}
	if target == nil {
		t.Fatalf("no %s in %s; if it was renamed, move this guard with it", fn, file)
	}

	var names []string
	ast.Inspect(target, func(n ast.Node) bool {
		call, isCall := n.(*ast.CallExpr)
		if !isCall {
			return true
		}
		switch fun := call.Fun.(type) {
		case *ast.SelectorExpr:
			if x, isIdent := fun.X.(*ast.Ident); isIdent {
				names = append(names, x.Name+"."+fun.Sel.Name)
			}
		case *ast.Ident:
			names = append(names, fun.Name)
		}
		return true
	})

	return names
}

func count(names []string, want string) int {
	n := 0
	for _, name := range names {
		if name == want {
			n++
		}
	}
	return n
}

func firstIndex(names []string, want string) int {
	for i, name := range names {
		if name == want {
			return i
		}
	}
	return -1
}

// T3522 running out ends a network-initiated deregistration without an accept: each branch of
// the abort sets the access Deregistered and removes the UE. TS 33.128 clause 6.2.2.2.3 reports
// a UE that "has deregistered from the 5GS over at least one access type", so every branch that
// removes the UE reports the deregistration, as the network's, and the end of its identifier
// binding.
//
// Structural, including the direction: it covers every branch of the abort without running a timer
// out for each. That the expiry clears amfUe.T3522 on the UE's event channel is
// TestALastExpiryClearsTheTimerOnTheEventChannel's.
func TestEveryT3522AbortReportsTheDeregistration(t *testing.T) {
	calls := callsIn(t, "SendDeregistrationRequest")

	removals := count(calls, "amfUe.Remove")
	if removals == 0 {
		t.Fatal("SendDeregistrationRequest removes no UE; this guard no longer describes the code")
	}
	if got := count(calls, "liReportDeregistration"); got != removals {
		t.Errorf("%d T3522 abort branches remove the UE and %d report the deregistration", removals, got)
	}
	// The access the abort ends: the one the DEREGISTRATION REQUEST named in the single-access
	// branches, and both in the branch for both.
	wantScopes := []string{
		"lawfulintercept.DeregistrationScope(accessType)",
		"lawfulintercept.DeregistrationScope(accessType)",
		"lawfulintercept.DeregistrationScope(nasMessage.AccessTypeBoth)",
	}
	reports := deregistrationArguments(t)
	if len(reports) != len(wantScopes) {
		t.Fatalf("found %d liReportDeregistration calls in SendDeregistrationRequest, want %d", len(reports), len(wantScopes))
	}
	for i, call := range reports {
		if call.direction != "true" {
			t.Errorf("T3522 abort branch %d reports the deregistration with networkInitiated %s, want true: "+
				"the network started it, and the record would tell the agency the target chose to leave",
				i+1, call.direction)
		}
		if call.scope != wantScopes[i] {
			t.Errorf("T3522 abort branch %d reports the deregistration for %s, want %s", i+1, call.scope, wantScopes[i])
		}
	}
	if got := count(calls, "lawfulintercept.ReportIdentifierDeassociation"); got != removals {
		t.Errorf("%d T3522 abort branches remove the UE and %d report the deassociation", removals, got)
	}
}

// A reject that could not be built is not sent, so it is not reported either.
func TestARegistrationRejectIsReportedOnceBuilt(t *testing.T) {
	calls := callsIn(t, "SendRegistrationReject")

	build := firstIndex(calls, "BuildRegistrationReject")
	report := firstIndex(calls, "liReportRegistrationReject")
	if build < 0 || report < 0 {
		t.Fatalf("SendRegistrationReject builds at %d and reports at %d; both must be present", build, report)
	}
	if report < build {
		t.Error("the reject is reported before it is built, so one that fails to build is reported as sent")
	}
}

// T3560 running out removes the UE in the middle of a registration procedure, which ends a
// registration the procedure began from. Each removal hands the procedure to
// lawfulintercept.ReportAbortedRegistration first, which reports the deregistration when the
// UE was registered (TS 33.128 clause 6.2.2.2.3).
func TestEveryT3560AbortAccountsForTheRegistrationItEnds(t *testing.T) {
	for _, fn := range []string{"SendAuthenticationRequest", "SendSecurityModeCommand"} {
		calls := callsIn(t, fn)

		remove := firstIndex(calls, "amfUe.Remove")
		report := firstIndex(calls, "lawfulintercept.ReportAbortedRegistration")
		if remove < 0 {
			t.Fatalf("%s removes no UE; this guard no longer describes the code", fn)
		}
		if report < 0 || report > remove {
			t.Errorf("%s reports the aborted registration at %d and removes the UE at %d; "+
				"the report must come first", fn, report, remove)
		}
	}
}

// deregistrationCall is the networkInitiated and scope arguments of one liReportDeregistration
// call, as written.
type deregistrationCall struct{ direction, scope string }

// deregistrationArguments returns the arguments of each liReportDeregistration call in
// SendDeregistrationRequest, as written.
func deregistrationArguments(t *testing.T) []deregistrationCall {
	t.Helper()

	parsed, err := parser.ParseFile(token.NewFileSet(), "send.go", nil, 0)
	if err != nil {
		t.Fatalf("parsing send.go: %v", err)
	}
	var calls []deregistrationCall
	for _, decl := range parsed.Decls {
		fd, isFunc := decl.(*ast.FuncDecl)
		if !isFunc || fd.Name.Name != "SendDeregistrationRequest" {
			continue
		}
		ast.Inspect(fd, func(n ast.Node) bool {
			call, isCall := n.(*ast.CallExpr)
			if !isCall {
				return true
			}
			if id, isIdent := call.Fun.(*ast.Ident); !isIdent || id.Name != "liReportDeregistration" || len(call.Args) < 3 {
				return true
			}
			direction := "a non-literal"
			if arg, isIdent := call.Args[1].(*ast.Ident); isIdent {
				direction = arg.Name
			}
			calls = append(calls, deregistrationCall{direction, types.ExprString(call.Args[2])})
			return true
		})
	}
	return calls
}

// TestARegistrationRejectIsReportedWithItsCause: the AMFUnsuccessfulProcedure's failure cause is
// the 5GMM cause the REGISTRATION REJECT carried, so SendRegistrationReject hands the hook the
// cause it sends.
func TestARegistrationRejectIsReportedWithItsCause(t *testing.T) {
	var causes []uint8
	original := liReportRegistrationReject
	liReportRegistrationReject = func(_ *context.AmfUe, cause uint8) { causes = append(causes, cause) }
	t.Cleanup(func() { liReportRegistrationReject = original })

	SendRegistrationReject(relayingUe(t), nasMessage.Cause5GMMPLMNNotAllowed, "")

	if len(causes) != 1 {
		t.Fatalf("reported %d registration rejects, want 1", len(causes))
	}
	if causes[0] != nasMessage.Cause5GMMPLMNNotAllowed {
		t.Errorf("the reject was reported with cause %d, want the %d it carried",
			causes[0], nasMessage.Cause5GMMPLMNNotAllowed)
	}
}
