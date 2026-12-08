// Copyright (C) 2026 Intel Corporation
// SPDX-License-Identifier: Apache-2.0

package context

import (
	"testing"

	"github.com/omec-project/openapi/v2/models"
)

func switchTargetRan(t *testing.T, ranID string) *AmfRan {
	t.Helper()

	self := AMF_Self()
	target := self.NewAmfRanId(ranID)
	target.AnType = models.ACCESSTYPE__3_GPP_ACCESS
	t.Cleanup(func() { self.AmfRanPool.Delete(ranID) })
	return target
}

// A switch takes the RanUe off its source RAN, the one it is listed on, and lists it on the
// target under its new RAN-UE-NGAP-ID.
func TestSwitchToRanMovesTheRanUeFromItsSource(t *testing.T) {
	withSctpLb(t, false)

	source, _, ranUe, _ := liveUeWithItsDocument(t, "imsi-208930100009970", 970)
	target := switchTargetRan(t, "208:93:switch-from-source")

	if err := ranUe.SwitchToRan(target, 971); err != nil {
		t.Fatalf("SwitchToRan: %v", err)
	}
	if source.RanUeFindByRanUeNgapIDLocal(970) != nil {
		t.Error("the source RAN still lists the switched RanUe")
	}
	if target.RanUeFindByRanUeNgapIDLocal(971) != ranUe {
		t.Error("the target RAN does not list the switched RanUe")
	}
	if ran, id := ranUe.listedAt(); ran != target || id != 971 {
		t.Errorf("the RanUe is at %v under %d, want the target under 971", ran, id)
	}
}

// A restored RanUe is listed on no RAN, and its source may since have given its RAN-UE-NGAP-ID
// to another UE. Switching the restored RanUe leaves that UE's entry alone.
func TestSwitchToRanLeavesAnotherUesEntryOnTheSource(t *testing.T) {
	withSctpLb(t, false)

	source, _, restoredRanUe := restoredAfterARestart(t, "imsi-208930100009972", 972)
	other := newRanUeOn(t, source, 972)
	target := switchTargetRan(t, "208:93:switch-reused-id")

	if err := restoredRanUe.SwitchToRan(target, 973); err != nil {
		t.Fatalf("SwitchToRan: %v", err)
	}
	if source.RanUeFindByRanUeNgapIDLocal(972) != other {
		t.Error("switching the restored RanUe took another UE's RanUe off the source RAN")
	}
	if target.RanUeFindByRanUeNgapIDLocal(973) != restoredRanUe {
		t.Error("the target RAN does not list the switched RanUe")
	}
}

// A RanUe restored while its source NG-RAN node has no NG connection to this AMF has no RAN.
// It can still be switched to the node it moved to.
func TestSwitchToRanWithoutASourceRan(t *testing.T) {
	withSctpLb(t, false)

	_, _, restoredRanUe := restoredAfterARestart(t, "imsi-208930100009974", 974)
	restoredRanUe.SetRan(nil)
	target := switchTargetRan(t, "208:93:switch-no-source")

	if err := restoredRanUe.SwitchToRan(target, 975); err != nil {
		t.Fatalf("SwitchToRan: %v", err)
	}
	if target.RanUeFindByRanUeNgapIDLocal(975) != restoredRanUe {
		t.Error("the target RAN does not list the switched RanUe")
	}
}
