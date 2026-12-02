// SPDX-FileCopyrightText: 2026 Forsway Scandinavia AB
// SPDX-License-Identifier: Apache-2.0

package lawfulintercept

import (
	"strings"
	"testing"
	"time"

	"github.com/omec-project/util/li/store"
	"github.com/omec-project/util/li/types"
	"github.com/omec-project/util/li/x1"
	"github.com/omec-project/util/li/x2x3"
)

// TestASharedProductIDKeepsTheSurvivingTasksNumbering: X1 does not refuse two tasks carrying
// one ProductID, and their records then number in the same contexts. Ending or relabelling one
// of them must leave those contexts to the other, whose next record would otherwise number from
// zero again, repeating numbers the mediation function has already seen. The label's contexts go
// only when no task delivers under it. The store is written before applyTaskChange runs, as util
// does it.
func TestASharedProductIDKeepsTheSurvivingTasksNumbering(t *testing.T) {
	const (
		label    = types.XID("aaaaaaaa-1111-4111-8111-111111111111")
		newLabel = types.XID("cccccccc-3333-4333-8333-333333333333")
	)
	task := func(xid types.XID, supi string) types.InterceptTask {
		return types.InterceptTask{
			XID:       xid,
			ProductID: label,
			Targets:   []types.TargetIdentifier{{Type: types.TargetSUPI, Value: supi}},
			Products:  []types.ProductType{types.ProductIRI},
			State:     types.TaskActive,
		}
	}
	a := task("11111111-1111-4111-8111-111111111111", "262019876543210")
	b := task("22222222-2222-4222-8222-222222222222", "262019876543211")
	c := task("33333333-3333-4333-8333-333333333333", "262019876543212")

	sub := &subsystem{
		store: store.New(),
		neID:  testNEID,
		ids:   x2x3.NewIdentity(testNEID, amfInterceptionPoint),
	}
	awaitScans(t, sub)
	for _, tk := range []types.InterceptTask{a, b, c} {
		if !sub.store.Activate(tk) {
			t.Fatal("activate")
		}
	}
	for _, corr := range [][x2x3.CorrelationIDLength]byte{{1}, {2}} {
		sub.ids.Attributes(parseXID(label), corr, time.Now(), nil, nil)
	}
	if n := sub.ids.Contexts(); n != 2 {
		t.Fatalf("numbering contexts = %d, want 2: the state this test tracks was never created", n)
	}

	// a relabelled away from the shared label: b still delivers under it.
	movedA := a
	movedA.ProductID = newLabel
	sub.store.Activate(movedA)
	sub.applyTaskChange(&a, &movedA)
	if n := sub.ids.Contexts(); n != 2 {
		t.Fatalf("numbering contexts = %d after one of two tasks sharing a label was relabelled, want 2: "+
			"the other task's next record would repeat a sequence number", n)
	}

	// c removed from the shared label: b still delivers under it.
	sub.store.Deactivate(c.XID)
	sub.applyTaskChange(&c, nil)
	if n := sub.ids.Contexts(); n != 2 {
		t.Fatalf("numbering contexts = %d after a task was removed while another still delivers under "+
			"its label, want 2", n)
	}

	// a removed from the label it was moved to, which owns no contexts.
	sub.store.Deactivate(a.XID)
	sub.applyTaskChange(&movedA, nil)

	// b removed: nothing delivers under the label any more.
	sub.store.Deactivate(b.XID)
	sub.applyTaskChange(&b, nil)
	if n := sub.ids.Contexts(); n != 0 {
		t.Errorf("numbering contexts = %d after the last task delivering under the label was removed, "+
			"want 0", n)
	}
}

// activateLabelledIRIReporting is activateIRIReporting with a task whose records are delivered
// under a ProductID, and returns that task.
func activateLabelledIRIReporting(t *testing.T, snd sender, admf *admfStub) types.InterceptTask {
	t.Helper()
	task := types.InterceptTask{
		XID:       testSubstitutionXID,
		ProductID: "cccccccc-3333-4333-8333-333333333333",
		Targets:   []types.TargetIdentifier{{Type: types.TargetSUPI, Value: testTargetSUPI}},
		Products:  []types.ProductType{types.ProductIRI},
		State:     types.TaskActive,
	}
	st := store.New()
	if !st.Activate(task) {
		t.Fatal("activate")
	}
	active.Store(&subsystem{
		store: st, senderFor: func(string) sender { return snd },
		mdf2:     testAgencyAddr,
		ids:      x2x3.NewIdentity(testNEID, amfInterceptionPoint),
		reporter: x1.NewReporter(admf.srv.URL, testADMFID, testNEID, admf.clientTLS()),
	})
	t.Cleanup(func() { active.Store(nil) })
	return task
}

// TestATaskReportNamesTheProvisionedTask: a ReportTaskIssue names the task by the xId the ADMF
// provisioned. A ProductID labels the task's product in X2 headers and names no task, so a
// report carrying it would be one the ADMF cannot attribute.
func TestATaskReportNamesTheProvisionedTask(t *testing.T) {
	for _, tc := range []struct {
		issue string
		cause func()
	}{
		{x1.TaskIssueRecordNotEncoded, func() {
			// A COMMAND shorter than the record's definition allows (see
			// TestAShortUEPolicyCommandIsRefusedNotDelivered).
			ue := targetUE()
			NoteUEPolicyCommand(ue, uePolicyCommandOf(4, 13))
			ReportUEPolicyComplete(ue, uePolicyAnswer(4, uePolicyComplete))
		}},
		{x1.TaskIssueRecordNotProduced, func() {
			ReportUEPolicyComplete(targetUE(), uePolicyAnswer(5, uePolicyComplete))
		}},
	} {
		t.Run(tc.issue, func(t *testing.T) {
			admf := newADMFStub(t)
			task := activateLabelledIRIReporting(t, &captureSender{}, admf)

			tc.cause()

			got := awaitReport(t, admf, tc.issue)
			if !strings.Contains(got, tc.issue) {
				t.Fatalf("no %s report arrived:\n%s", tc.issue, got)
			}
			if want := "<ns1:xId>" + string(task.XID) + "</ns1:xId>"; !strings.Contains(got, want) {
				t.Errorf("the %s report does not name the task %s:\n%s", tc.issue, task.XID, got)
			}
			if strings.Contains(got, string(task.ProductID)) {
				t.Errorf("the %s report names the ProductID %s, which names no task:\n%s",
					tc.issue, task.ProductID, got)
			}
		})
	}
}

// TestARecordNoTaskTakesIsNotReportedLost: a COMMAND held while the task took general records,
// completed after a ModifyTask narrowed it to IdentifierAssociation, is a record no task takes.
// It is not product of this element, so the COMMAND being too short to encode is no loss, and
// neither the element nor the warrant is told of one.
func TestARecordNoTaskTakesIsNotReportedLost(t *testing.T) {
	admf := newADMFStub(t)
	snd := &captureSender{}
	activateIRIReporting(t, snd, admf)
	ue := targetUE()

	NoteUEPolicyCommand(ue, uePolicyCommandOf(4, 13))
	narrowed, _ := active.Load().store.Get(testSubstitutionXID)
	narrowed.RecordScope = types.RecordScopeIdentifierAssociation
	active.Load().store.Activate(narrowed)
	ReportUEPolicyComplete(ue, uePolicyAnswer(4, uePolicyComplete))

	if n := len(snd.pdus); n != 0 {
		t.Errorf("delivered %d records to a task scoped to IdentifierAssociation", n)
	}
	// Reported, if at all, on their own goroutines, so their absence is only shown after a wait.
	time.Sleep(time.Second)
	got := strings.Join(admf.received(), "\n")
	for _, issue := range []string{x1.NEIssueX2DeliveryLost, x1.TaskIssueRecordNotEncoded} {
		if strings.Contains(got, issue) {
			t.Errorf("a record no task takes was reported as %s:\n%s", issue, got)
		}
	}
}
