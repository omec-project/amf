// SPDX-FileCopyrightText: 2026 Forsway Scandinavia AB
// SPDX-License-Identifier: Apache-2.0

package lawfulintercept

import (
	"testing"
	"time"

	"github.com/omec-project/util/li/iri"
	"github.com/omec-project/util/li/types"
	"github.com/omec-project/util/li/x2x3"
)

// TestARecordReadBeforeATaskChangeIsNumberedAgainstTheTaskAfterIt pauses a record between the
// read of the tasks that receive it and its numbering, and changes the task in that window the
// way util does: the store first, then applyTaskChange.
//
// A withdrawal: the record must not be delivered, and must leave no numbering behind. Numbered
// from the copy read before the withdrawal, it recreated the released label's numbering at zero
// and was delivered under a warrant that had ended.
//
// A relabel: the record goes under the new label, and nothing is numbered under the old one,
// which forgetUnusedLabel has released.
func TestARecordReadBeforeATaskChangeIsNumberedAgainstTheTaskAfterIt(t *testing.T) {
	const newLabel = types.XID("cccccccc-3333-4333-8333-333333333333")

	for _, tc := range []struct {
		name   string
		change func(sub *subsystem, task types.InterceptTask)
		want   []types.XID
	}{
		{
			name: "withdrawn",
			change: func(sub *subsystem, task types.InterceptTask) {
				sub.store.Deactivate(task.XID)
				sub.applyTaskChange(&task, nil)
			},
		},
		{
			name: "relabelled",
			change: func(sub *subsystem, task types.InterceptTask) {
				moved := task
				moved.ProductID = newLabel
				sub.store.Activate(moved)
				sub.applyTaskChange(&task, &moved)
			},
			want: []types.XID{newLabel},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			snd := &captureSender{}
			activateIRIWithTargets(t, snd, []types.TargetIdentifier{{Type: types.TargetSUPI, Value: testTargetSUPI}})
			sub := active.Load()
			id := targetUE().IdentitySnapshot()
			tasks := sub.matchingTasks(id)
			if len(tasks) != 1 {
				t.Fatalf("matching tasks = %d, want 1", len(tasks))
			}

			beforeNumbering = func() { tc.change(sub, tasks[0]) }
			t.Cleanup(func() { beforeNumbering = nil })

			sub.deliverIRI(tasks, targetsOf(id), time.Now(), x2x3.DirectionFromTarget,
				amfRegistration(id, iri.RegResult3GPPAccess))

			if len(snd.pdus) != len(tc.want) {
				t.Fatalf("delivered %d records, want %d", len(snd.pdus), len(tc.want))
			}
			for i, p := range snd.pdus {
				if p.XID != parseXID(tc.want[i]) {
					t.Errorf("record %d delivered under %x, want %s", i, p.XID, tc.want[i])
				}
			}
			if n, want := sub.ids.Contexts(), len(tc.want); n != want {
				t.Errorf("numbering contexts = %d, want %d: a record numbered after its label was "+
					"released leaves numbering that no task will release", n, want)
			}
		})
	}
}
