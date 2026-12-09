// Copyright (C) 2026 Intel Corporation
// SPDX-License-Identifier: Apache-2.0

package context

import (
	"errors"
	"fmt"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/omec-project/openapi/v2/models"
	"github.com/omec-project/util/drsm"
	"github.com/omec-project/util/mongoapi"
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

// A switch that fails -- here because the RanUe's AMF-UE-NGAP-ID names another RanUe -- leaves
// the RanUe listed on its source under its RAN-UE-NGAP-ID, so the source can still reach it.
func TestAFailedSwitchToRanLeavesTheRanUeOnItsSource(t *testing.T) {
	withSctpLb(t, false)
	self := AMF_Self()

	source, _, ranUe, _ := liveUeWithItsDocument(t, "imsi-208930100009978", 978)
	other := &RanUe{AmfUeNgapId: ranUe.AmfUeNgapId}
	self.RanUePool.Store(other.AmfUeNgapId, other)
	t.Cleanup(func() { self.RanUePool.CompareAndSwap(other.AmfUeNgapId, other, ranUe) })
	target := switchTargetRan(t, "208:93:switch-fails")

	if err := ranUe.SwitchToRan(target, 979); err == nil {
		t.Fatal("a RanUe whose id names another RanUe switched to another RAN")
	}
	if source.RanUeFindByRanUeNgapIDLocal(978) != ranUe {
		t.Error("the failed switch took the RanUe off its source RAN")
	}
	if target.RanUeFindByRanUeNgapIDLocal(979) != nil {
		t.Error("the failed switch listed the RanUe on the target RAN")
	}
	if ran, id := ranUe.listedAt(); ran != source || id != 978 {
		t.Errorf("the RanUe is at %v under %d, want the source under 978", ran, id)
	}
}

// A switch to the RAN and RAN-UE-NGAP-ID the RanUe is already listed under keeps it listed.
func TestSwitchToRanToWhereItIsListedKeepsTheEntry(t *testing.T) {
	withSctpLb(t, false)

	source, _, ranUe, _ := liveUeWithItsDocument(t, "imsi-208930100009982", 982)

	if err := ranUe.SwitchToRan(source, 982); err != nil {
		t.Fatalf("SwitchToRan: %v", err)
	}
	if source.RanUeFindByRanUeNgapIDLocal(982) != ranUe {
		t.Error("switching the RanUe to where it was listed took it off that RAN")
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

// A RanUe restored without a RAN is removed like any other: marked, so that a switch under way
// cannot list it afterwards, and taken off its UE and RanUePool. A second Remove does nothing,
// so it cannot take the AMF-UE-NGAP-ID from a RanUe that was given it since.
func TestRemoveARanUeWithoutARan(t *testing.T) {
	withSctpLb(t, false)
	self := AMF_Self()

	_, restored, restoredRanUe := restoredAfterARestart(t, "imsi-208930100009976", 976)
	restoredRanUe.SetRan(nil)
	id := restoredRanUe.AmfUeNgapId

	if err := restoredRanUe.Remove(); err != nil {
		t.Fatalf("Remove: %v", err)
	}
	if restored.GetRanUe(models.ACCESSTYPE__3_GPP_ACCESS) != nil {
		t.Error("the UE still holds the removed RanUe")
	}
	if restoredRanUe.GetAmfUe() != nil {
		t.Error("the removed RanUe still points at its UE")
	}
	if self.RanUeFindByAmfUeNgapIDLocal(id) != nil {
		t.Errorf("RanUePool still holds a RanUe under %d", id)
	}
	target := switchTargetRan(t, "208:93:switch-removed-no-source")
	if err := restoredRanUe.SwitchToRan(target, 977); err == nil {
		t.Error("a removed RanUe switched to another RAN")
	}
	if target.RanUeFindByRanUeNgapIDLocal(977) != nil {
		t.Error("a removed RanUe is on the RAN it switched to")
	}

	successor := &RanUe{AmfUeNgapId: id}
	self.RanUePool.Store(id, successor)
	t.Cleanup(func() { self.RanUePool.CompareAndDelete(id, successor) })
	if err := restoredRanUe.Remove(); err != nil {
		t.Fatalf("second Remove: %v", err)
	}
	if self.RanUeFindByAmfUeNgapIDLocal(id) != successor {
		t.Errorf("a second Remove took the RanUe given %d since out of RanUePool", id)
	}
}

// globalRanNodeID returns a Global RAN Node ID in PLMN mcc/mnc with no node ID. It sets the PLMN
// itself: models.NewGlobalRanNodeId ignores the PLMN it is given.
func globalRanNodeID(mcc, mnc string) *models.GlobalRanNodeId {
	ranID := models.NewGlobalRanNodeIdWithDefaults()
	ranID.SetPlmnId(*models.NewPlmnId(mcc, mnc))
	return ranID
}

func gnbRan(mcc, mnc, gnbValue string, bitLength int32) *AmfRan {
	ranID := globalRanNodeID(mcc, mnc)
	ranID.SetGNbId(*models.NewGNbId(bitLength, gnbValue))
	return &AmfRan{RanPresent: RanPresentGNbId, RanId: ranID}
}

// Two RAN contexts are the same node when they are one context or carry the same Global RAN
// Node ID (TS 38.413 9.3.1.5, 9.3.1.6), such as a restored copy of a RAN and that node's live
// connection.
func TestSameNodeAs(t *testing.T) {
	live := gnbRan("208", "93", "000102", 24)
	ngeNb := func(id string) *AmfRan {
		ranID := globalRanNodeID("208", "93")
		ranID.SetNgeNbId(id)
		return &AmfRan{RanPresent: RanPresentNgeNbId, RanId: ranID}
	}
	restoredCopy := gnbRan("208", "93", "000102", 24)
	restoredCopy.GnbId = "208:93:000102"
	loadBalanced := func(gnbID string) *AmfRan { return &AmfRan{GnbId: gnbID} }
	initMsg := func(gnbID string) *AmfRan {
		ran := &AmfRan{GnbId: gnbID}
		ran.RanId = ran.ConvertGnbIdToRanId(gnbID)
		return ran
	}
	tests := []struct {
		name  string
		a, b  *AmfRan
		wants bool
	}{
		{"the same context", live, live, true},
		{"a restored copy of the node", gnbRan("208", "93", "000102", 24), live, true},
		{"another gNB", gnbRan("208", "93", "000103", 24), live, false},
		{"the same gNB ID in a PLMN with another MCC", gnbRan("209", "93", "000102", 24), live, false},
		{"the same gNB ID in a PLMN with another MNC", gnbRan("208", "94", "000102", 24), live, false},
		{"the same value at another bit length", gnbRan("208", "93", "000102", 22), live, false},
		{"an empty gNB ID", gnbRan("208", "93", "", 24), gnbRan("208", "93", "", 24), false},
		{"another node ID type", ngeNb("MacroNGeNB-00102"), live, false},
		{"the same ng-eNB", ngeNb("MacroNGeNB-00102"), ngeNb("MacroNGeNB-00102"), true},
		{"a context without a node ID", &AmfRan{}, live, false},
		{"no context", nil, live, false},
		// With the SCTP load balancer, a node that ran NG Setup with another AMF instance reaches
		// this one as a context with only the GnbId the load balancer names it by.
		{"a load-balanced context of the node", restoredCopy, loadBalanced("208:93:000102"), true},
		{"a load-balanced context of another node", restoredCopy, loadBalanced("208:93:000103"), false},
		{"two load-balanced contexts of the node", loadBalanced("208:93:000102"), loadBalanced("208:93:000102"), true},
		{"load-balanced contexts without a node ID", loadBalanced("208:93:"), loadBalanced("208:93:"), false},
		{"load-balanced contexts without a GnbId", loadBalanced(""), loadBalanced(""), false},
		// One the load balancer's INIT_MSG made carries the Global RAN Node ID ConvertGnbIdToRanId
		// parses from its GnbId, whose gNB ID has no bit length.
		{"an INIT_MSG context of the node", restoredCopy, initMsg("208:93:000102"), true},
		{"an INIT_MSG context of another node", restoredCopy, initMsg("208:93:000103"), false},
		{"an INIT_MSG context of the gNB ID in another PLMN", restoredCopy, initMsg("208:94:000102"), false},
		{"two INIT_MSG contexts of the node", initMsg("208:93:000102"), initMsg("208:93:000102"), true},
		{"an INIT_MSG context without a node ID", initMsg("208:93:"), initMsg("208:93:"), false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := tt.a.SameNodeAs(tt.b); got != tt.wants {
				t.Errorf("SameNodeAs = %v, want %v", got, tt.wants)
			}
			if got := tt.b.SameNodeAs(tt.a); got != tt.wants {
				t.Errorf("SameNodeAs, the other way round, = %v, want %v", got, tt.wants)
			}
		})
	}
}

// A RanUe whose AMF-UE-NGAP-ID another RanUe now holds in RanUePool does not own that id: its
// Remove neither releases the id nor takes the other's entry, whether it has a RAN or not.
func TestRemovingARanUeWhoseIdAnotherHoldsLeavesTheOthersId(t *testing.T) {
	withSctpLb(t, false)
	self := AMF_Self()

	for _, tt := range []struct {
		name    string
		supi    string
		ngapID  int64
		withRan bool
	}{
		{"with a RAN", "imsi-208930100009983", 983, true},
		{"without a RAN", "imsi-208930100009984", 984, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			_, _, restoredRanUe := restoredAfterARestart(t, tt.supi, tt.ngapID)
			if !tt.withRan {
				restoredRanUe.SetRan(nil)
			}
			id := restoredRanUe.AmfUeNgapId
			successor := &RanUe{AmfUeNgapId: id}
			self.RanUePool.Store(id, successor)
			t.Cleanup(func() { self.RanUePool.CompareAndDelete(id, successor) })
			recorder := &recordingDrsm{}
			self.Drsm = recorder

			if err := restoredRanUe.Remove(); err != nil {
				t.Fatalf("Remove: %v", err)
			}
			if self.RanUeFindByAmfUeNgapIDLocal(id) != successor {
				t.Errorf("Remove took the RanUe that holds %d out of RanUePool", id)
			}
			if slices.Contains(recorder.released, int32(id)) {
				t.Errorf("Remove released AMF-UE-NGAP-ID %d, which another RanUe holds", id)
			}
		})
	}
}

// A restored RanUe that a replacement took out of RanUePool still owns its AMF-UE-NGAP-ID while
// no other RanUe holds it, and its Remove releases it.
func TestRemovingAnUnpooledRanUeReleasesItsId(t *testing.T) {
	withSctpLb(t, false)
	self := AMF_Self()

	ran, restored, restoredRanUe := restoredAfterARestart(t, "imsi-208930100009985", 985)
	restored.AttachRanUe(newRanUeOn(t, ran, 986))
	id := restoredRanUe.AmfUeNgapId
	if self.RanUeFindByAmfUeNgapIDLocal(id) == restoredRanUe {
		t.Fatal("the replacement did not take the restored RanUe out of RanUePool")
	}
	recorder := &recordingDrsm{}
	self.Drsm = recorder

	if err := restoredRanUe.Remove(); err != nil {
		t.Fatalf("Remove: %v", err)
	}
	if !slices.Contains(recorder.released, int32(id)) {
		t.Errorf("Remove did not release AMF-UE-NGAP-ID %d, which no other RanUe holds", id)
	}
}

// A path switch lists the RanUe on its target before its source stops listing it. A teardown of
// the source that took its snapshot in between finds the RanUe there, and leaves it to the
// target: the UE keeps its connection, its id and its place in RanUePool.
func TestASourceTeardownLeavesARanUeSwitchedAway(t *testing.T) {
	withSctpLb(t, false)
	self := AMF_Self()

	source, ue, ranUe, _ := liveUeWithItsDocument(t, "imsi-208930100009987", 987)
	target := switchTargetRan(t, "208:93:switched-before-teardown")
	if err := ranUe.SwitchToRan(target, 988); err != nil {
		t.Fatalf("SwitchToRan: %v", err)
	}
	// The source's entry, as a snapshot taken before the switch took it off would see it.
	source.ranStateMu.Lock()
	source.RanUeList[987] = ranUe
	source.ranStateMu.Unlock()

	if ranUe.RemoveFromRan(source) {
		t.Error("RemoveFromRan removed a RanUe listed on another RAN")
	}
	source.RemoveAllUeInRan()

	if target.RanUeFindByRanUeNgapIDLocal(988) != ranUe {
		t.Error("the source's teardown took the RanUe off the RAN it switched to")
	}
	if ue.GetRanUe(models.ACCESSTYPE__3_GPP_ACCESS) != ranUe || ranUe.GetAmfUe() != ue {
		t.Error("the source's teardown took the RanUe off its UE")
	}
	if self.RanUeFindByAmfUeNgapIDLocal(ranUe.AmfUeNgapId) != ranUe {
		t.Error("the source's teardown took the RanUe out of RanUePool")
	}
}

// RemoveFromRan removes a RanUe listed on the RAN it names, as Remove does, and only once.
func TestRemoveFromRanRemovesARanUeListedThere(t *testing.T) {
	withSctpLb(t, false)
	self := AMF_Self()

	ran, ue, ranUe, _ := liveUeWithItsDocument(t, "imsi-208930100009989", 989)

	if !ranUe.RemoveFromRan(ran) {
		t.Fatal("RemoveFromRan did not remove a RanUe listed on the RAN it names")
	}
	if ran.RanUeFindByRanUeNgapIDLocal(989) != nil {
		t.Error("the RAN still lists the removed RanUe")
	}
	if ue.GetRanUe(models.ACCESSTYPE__3_GPP_ACCESS) != nil {
		t.Error("the UE still holds the removed RanUe")
	}
	if self.RanUeFindByAmfUeNgapIDLocal(ranUe.AmfUeNgapId) != nil {
		t.Error("RanUePool still holds the removed RanUe")
	}
	if ranUe.RemoveFromRan(ran) {
		t.Error("a second RemoveFromRan removed the RanUe again")
	}
}

// servedBy reports whether WhileServedBy runs for ranUe on ran.
func servedBy(ranUe *RanUe, ran *AmfRan) bool {
	return ranUe.WhileServedBy(ran, func() {})
}

// WhileServedBy runs only for the RAN a RanUe is listed on, and only until it is removed. A switch
// completes under it once the RanUe is listed on the target: a reset of the target may remove the
// RanUe there first, and the switch is then not completed.
func TestWhileServedByAfterASwitchAndATargetReset(t *testing.T) {
	withSctpLb(t, false)

	source, _, ranUe, _ := liveUeWithItsDocument(t, "imsi-208930100009991", 991)
	if !servedBy(ranUe, source) {
		t.Error("WhileServedBy did not run for the RAN the RanUe is listed on")
	}
	target := switchTargetRan(t, "208:93:reset-after-switch")
	if err := ranUe.SwitchToRan(target, 992); err != nil {
		t.Fatalf("SwitchToRan: %v", err)
	}
	if servedBy(ranUe, source) {
		t.Error("WhileServedBy ran for the RAN the RanUe switched away from")
	}
	if !servedBy(ranUe, target) {
		t.Error("WhileServedBy did not run for the RAN the RanUe switched to")
	}

	// The target's NG Reset, after the switch listed the RanUe there.
	if !ranUe.RemoveFromRan(target) {
		t.Fatal("the target's reset did not remove the RanUe it lists")
	}
	if ranUe.WhileServedBy(target, func() { t.Error("WhileServedBy ran f for a removed RanUe") }) {
		t.Error("WhileServedBy reported running for a RanUe the target's reset removed")
	}
	if ranUe.GetAmfUe() != nil {
		t.Error("the removed RanUe still has its UE")
	}
	if servedBy(nil, target) || servedBy(ranUe, nil) {
		t.Error("WhileServedBy ran without a RanUe or a RAN")
	}
}

// A reset of the target that comes while a switch completes under WhileServedBy waits for it: the
// RanUe keeps its UE, and stays listed on the target, until f returns, and is removed after.
func TestATargetResetDuringWhileServedByWaitsForIt(t *testing.T) {
	withSctpLb(t, false)

	_, ue, ranUe, _ := liveUeWithItsDocument(t, "imsi-208930100009993", 993)
	target := switchTargetRan(t, "208:93:reset-while-completing")
	if err := ranUe.SwitchToRan(target, 994); err != nil {
		t.Fatalf("SwitchToRan: %v", err)
	}

	entered, release := make(chan struct{}), make(chan struct{})
	removed := make(chan bool, 1)
	ran := make(chan bool, 1)
	go func() {
		ran <- ranUe.WhileServedBy(target, func() {
			close(entered)
			<-release
		})
	}()
	<-entered
	go func() { removed <- ranUe.RemoveFromRan(target) }()

	select {
	case <-removed:
		t.Fatal("the target's reset removed the RanUe while the switch was completing")
	case <-time.After(50 * time.Millisecond):
	}
	if ranUe.GetAmfUe() != ue || target.RanUeFindByRanUeNgapIDLocal(994) != ranUe {
		t.Error("the RanUe lost its UE or its place on the target while the switch was completing")
	}

	close(release)
	if !<-ran {
		t.Error("WhileServedBy reported not running")
	}
	if !<-removed {
		t.Error("the target's reset did not remove the RanUe once the switch completed")
	}
	if ranUe.GetAmfUe() != nil || target.RanUeFindByRanUeNgapIDLocal(994) != nil {
		t.Error("the RanUe was not removed after the switch completed")
	}
}

// A RAN's access type is learnt and read under one lock: UEs on one RAN have their own handlers,
// so several can learn it and read it at once, as concurrent path switches to an untyped RAN do.
// LearnAnType keeps the first type learnt, or the one NG Setup set. Run with -race.
func TestLearnAnTypeAndAccessTypeAreSynchronized(t *testing.T) {
	ran := &AmfRan{GnbId: "208:93:learn-an-type"}
	if got := ran.AccessType(); got != "" {
		t.Fatalf("AccessType of a RAN without one = %q", got)
	}

	var wg sync.WaitGroup
	for range 8 {
		wg.Add(2)
		go func() {
			defer wg.Done()
			ran.LearnAnType(models.ACCESSTYPE__3_GPP_ACCESS)
		}()
		go func() {
			defer wg.Done()
			if got := ran.AccessType(); got != "" && got != models.ACCESSTYPE__3_GPP_ACCESS {
				t.Errorf("AccessType = %q while it is learnt", got)
			}
		}()
	}
	wg.Wait()

	if got := ran.LearnAnType(models.ACCESSTYPE_NON_3_GPP_ACCESS); got != models.ACCESSTYPE__3_GPP_ACCESS {
		t.Errorf("LearnAnType replaced a known access type: %q", got)
	}
	if got := (*AmfRan)(nil).AccessType(); got != "" {
		t.Errorf("AccessType of no RAN = %q", got)
	}
}

// liveRanUe returns the RanUe of a live UE, as liveUeWithItsDocument makes it.
func liveRanUe(t *testing.T, supi string, ranUeNgapID int64) *RanUe {
	t.Helper()

	_, _, ranUe, _ := liveUeWithItsDocument(t, supi, ranUeNgapID) //nolint:dogsled // only the RanUe is needed
	return ranUe
}

// markedRemoved marks ranUe removed, as Remove does first, and returns how it can hold its
// AMF-UE-NGAP-ID.
func markedRemoved(t *testing.T, ranUe *RanUe) idHold {
	t.Helper()

	if _, _, hold, marked := ranUe.markRemoved(nil); marked {
		return hold
	}
	t.Fatal("markRemoved did not mark the RanUe")
	return idHeldNever
}

// A restore that publishes another RanUe under a removed RanUe's AMF-UE-NGAP-ID, after the removal
// marked it but before it released the id, keeps the id for that RanUe: the removal decides
// whether it still holds the id, and releases it, under the lock a restore publishes under, so
// it finds the other RanUe and releases nothing. Both the RanUe RanUePool published and one a
// replacement took out of it are covered.
func TestARemovalLeavesTheIdOfARanUeARestorePublishedMeanwhile(t *testing.T) {
	withSctpLb(t, false)
	self := AMF_Self()

	for i, unpooled := range []bool{false, true} {
		ranUe := liveRanUe(t, fmt.Sprintf("imsi-20893010000999%d", 4+i), int64(995+i))
		id := ranUe.AmfUeNgapId
		if unpooled {
			ranUe.listing.Lock()
			ranUe.unpooled = true
			ranUe.listing.Unlock()
			self.RanUePool.CompareAndDelete(id, ranUe)
		}

		hold := markedRemoved(t, ranUe)
		// What dbFetchOnce does: publish a restored RanUe under the id, under restoreMu.
		successor := &RanUe{AmfUeNgapId: id}
		restoreMu.Lock()
		self.RanUePool.Store(id, successor)
		restoreMu.Unlock()
		t.Cleanup(func() { self.RanUePool.CompareAndDelete(id, successor) })

		if ranUe.releaseAmfUeNgapID(hold) {
			t.Errorf("unpooled=%t: the removal released id %d, which a restored RanUe holds", unpooled, id)
		}
		if self.RanUeFindByAmfUeNgapIDLocal(id) != successor {
			t.Errorf("unpooled=%t: the removal took the restored RanUe's entry for id %d", unpooled, id)
		}
	}
}

// A removed RanUe that still holds its AMF-UE-NGAP-ID when it comes to release it leaves RanUePool
// and releases the id, however it holds it; one whose id is 0 releases nothing.
func TestARemovalReleasesAnIdTheRanUeStillHolds(t *testing.T) {
	withSctpLb(t, false)
	self := AMF_Self()

	ranUe := liveRanUe(t, "imsi-208930100009997", 997)
	hold := markedRemoved(t, ranUe)
	if hold != idHeldInPool {
		t.Fatalf("a pooled RanUe's hold = %d, want idHeldInPool", hold)
	}
	if !ranUe.releaseAmfUeNgapID(hold) {
		t.Error("the removal did not release an id the RanUe holds in RanUePool")
	}
	if self.RanUeFindByAmfUeNgapIDLocal(ranUe.AmfUeNgapId) != nil {
		t.Error("RanUePool still holds the removed RanUe")
	}

	if (&RanUe{}).releaseAmfUeNgapID(idHeldNever) {
		t.Error("a RanUe with id 0 released an id")
	}
}

// A replacement that comes for a restored, unlisted RanUe after its removal has started leaves it in
// RanUePool, where the removal finds it and releases its AMF-UE-NGAP-ID, once: taken out by the
// replacement, it would be released by no one.
func TestAReplacementAfterTheRemovalOfARestoredRanUeLeavesItsIdToTheRemoval(t *testing.T) {
	const supi = "imsi-208930100009998"

	recorder := &recordingDrsm{}
	ue := restoreBySupi(t, supi, storedUeDocument(t, supi), recorder)
	ranUe := ue.GetRanUe(models.ACCESSTYPE__3_GPP_ACCESS)
	id := ranUe.AmfUeNgapId

	hold := markedRemoved(t, ranUe)
	ranUe.unpoolIfRestoredUnlisted() // what a replacement of the UE's RanUe does
	if AMF_Self().RanUeFindByAmfUeNgapIDLocal(id) != ranUe {
		t.Fatal("a replacement took a RanUe whose removal had started out of RanUePool")
	}
	if !ranUe.releaseAmfUeNgapID(hold) {
		t.Fatal("the removal did not release the id")
	}
	if !slices.Equal(recorder.released, []int32{int32(id)}) {
		t.Errorf("released %v, want only AMF-UE-NGAP-ID %d", recorder.released, id)
	}
}

// A RanUe an AttachRanUe has replaced as its UE's connection since a path switch took its count
// is neither switched (SwitchToRanUnlessReplaced) nor held (WhileServedByUnlessReplaced) for it:
// the path switch named a connection the UE no longer has. With the count it has now, it is.
func TestARanUeReplacedSinceItsCountIsNeitherSwitchedNorHeld(t *testing.T) {
	withSctpLb(t, false)

	source, ue, ranUe, _ := liveUeWithItsDocument(t, "imsi-208930100009960", 960)
	replacements := ranUe.Replacements()
	ue.AttachRanUe(newRanUeOn(t, source, 961)) // an Initial UE Message from the UE
	target := switchTargetRan(t, "208:93:replaced-switch")

	if err := ranUe.SwitchToRanUnlessReplaced(target, 962, replacements); !errors.Is(err, ErrRanUeReplaced) {
		t.Fatalf("SwitchToRanUnlessReplaced = %v, want ErrRanUeReplaced", err)
	}
	if target.RanUeFindByRanUeNgapIDLocal(962) != nil || ranUe.ServingRan() != source {
		t.Error("a replaced RanUe was switched to the target")
	}

	if err := ranUe.SwitchToRan(target, 962); err != nil {
		t.Fatalf("SwitchToRan: %v", err)
	}
	if ranUe.WhileServedByUnlessReplaced(target, replacements, func() { t.Error("f ran for a replaced RanUe") }) {
		t.Error("WhileServedByUnlessReplaced reported running for a replaced RanUe")
	}
	if !ranUe.WhileServedByUnlessReplaced(target, ranUe.Replacements(), func() {}) {
		t.Error("WhileServedByUnlessReplaced did not run with the RanUe's current count")
	}
}

// A replacement of a RanUe that comes while WhileServedByUnlessReplaced runs for it waits until it
// returns: an acknowledgement sent under it, and the {NH, NCC} pair it commits, come before the
// replacement, never after.
func TestAReplacementDuringWhileServedByUnlessReplacedWaitsForIt(t *testing.T) {
	withSctpLb(t, false)

	source, ue, ranUe, _ := liveUeWithItsDocument(t, "imsi-208930100009963", 963)
	target := switchTargetRan(t, "208:93:replaced-while-completing")
	replacements := ranUe.Replacements()
	if err := ranUe.SwitchToRanUnlessReplaced(target, 964, replacements); err != nil {
		t.Fatalf("SwitchToRanUnlessReplaced: %v", err)
	}
	replacement := newRanUeOn(t, source, 965)

	entered, release := make(chan struct{}), make(chan struct{})
	ran := make(chan bool, 1)
	go func() {
		ran <- ranUe.WhileServedByUnlessReplaced(target, replacements, func() {
			close(entered)
			<-release
		})
	}()
	<-entered
	replaced := make(chan struct{})
	go func() {
		ue.AttachRanUe(replacement)
		close(replaced)
	}()

	select {
	case <-replaced:
		t.Fatal("the RanUe was replaced while WhileServedByUnlessReplaced ran for it")
	case <-time.After(50 * time.Millisecond):
	}
	// The count is what the hold checks: a replacement counted while it runs would let a check
	// made under it pass for a RanUe that is no longer the UE's connection.
	if ranUe.Replacements() != replacements {
		t.Fatal("the replacement was counted while WhileServedByUnlessReplaced ran for the RanUe")
	}
	close(release)
	if !<-ran {
		t.Error("WhileServedByUnlessReplaced reported not running")
	}
	<-replaced
	if ranUe.Replacements() == replacements {
		t.Error("the replacement was not counted")
	}
}

// AwaitRemoval returns only once the Remove that marked a RanUe removed has detached it from its
// UE: a caller that saw it marked and then stored the UE's context would otherwise store the
// RanUe with it. For a RanUe no Remove has started on, it returns at once.
func TestAwaitRemovalWaitsForTheRanUeToLeaveItsUe(t *testing.T) {
	withSctpLb(t, false)

	_, ue, ranUe, _ := liveUeWithItsDocument(t, "imsi-208930100009966", 966)
	ranUe.AwaitRemoval() // not removed: returns at once

	// The removal marks the RanUe, then waits for the UE's lock to detach it.
	ue.Mutex.Lock()
	removed := make(chan struct{})
	go func() {
		if err := ranUe.Remove(); err != nil {
			t.Errorf("Remove: %v", err)
		}
		close(removed)
	}()
	for !ranUe.IsRemoved() {
		time.Sleep(time.Millisecond)
	}
	awaited := make(chan struct{})
	go func() {
		ranUe.AwaitRemoval()
		close(awaited)
	}()
	select {
	case <-awaited:
		ue.Mutex.Unlock()
		t.Fatal("AwaitRemoval returned before the removal detached the RanUe from its UE")
	case <-time.After(50 * time.Millisecond):
	}
	ue.Mutex.Unlock()

	<-awaited
	<-removed
	if ue.GetRanUe(models.ACCESSTYPE__3_GPP_ACCESS) == ranUe {
		t.Error("AwaitRemoval returned with the RanUe still attached to its UE")
	}
}

// A release cause is recorded for a connection only while it is still the UE's: one that an
// AttachRanUe or a DetachRanUe has replaced since its count was taken is not, since the cause
// would reach the release of the connection that replaced it.
func TestAReleaseCauseIsRecordedOnlyForTheUesConnection(t *testing.T) {
	withSctpLb(t, false)
	cause := &CauseAll{NgapCause: models.NewNgApCause(0, 0)}

	for i, replace := range []func(ue *AmfUe, ran *AmfRan){
		func(ue *AmfUe, ran *AmfRan) { ue.AttachRanUe(newRanUeOn(t, ran, 969)) },
		func(ue *AmfUe, _ *AmfRan) { ue.DetachRanUe(models.ACCESSTYPE__3_GPP_ACCESS) },
	} {
		ran, ue, ranUe, _ := liveUeWithItsDocument(t, fmt.Sprintf("imsi-20893010000996%d", 7+i), int64(967+i))
		replacements := ranUe.Replacements()
		if !ue.SetReleaseCauseIfConnectedBy(models.ACCESSTYPE__3_GPP_ACCESS, ranUe, replacements, cause) {
			t.Fatalf("case %d: the cause of the UE's own connection was not recorded", i)
		}
		ue.SetReleaseCause(models.ACCESSTYPE__3_GPP_ACCESS, nil)

		replace(ue, ran)
		if ranUe.Replacements() == replacements {
			t.Errorf("case %d: the replacement was not counted", i)
		}
		if ue.SetReleaseCauseIfConnectedBy(models.ACCESSTYPE__3_GPP_ACCESS, ranUe, replacements, cause) {
			t.Errorf("case %d: a cause was recorded for a replaced connection", i)
		}
		if got, _ := ue.GetReleaseCause(models.ACCESSTYPE__3_GPP_ACCESS); got != nil {
			t.Errorf("case %d: the UE's release cause is %+v, want none", i, got)
		}
	}
}

// blockingDrsm is a DRSM whose first release of an id -- a removed UE's AMF-UE-NGAP-ID, which its
// RanUe releases before the UE releases its TMSI -- waits until release is closed, as one whose
// allocator is retrying a chunk write does.
type blockingDrsm struct {
	drsm.DrsmInterface
	first            sync.Once
	entered, release chan struct{}
}

func (d *blockingDrsm) ReleaseInt32ID(int32) error {
	d.first.Do(func() {
		close(d.entered)
		<-d.release
	})
	return nil
}

// A removal releases its AMF-UE-NGAP-ID without restoreMu, the lock every restore and every
// release's deletion mark takes: a DRSM that takes long to release one id holds up only a restore
// of that id, which the id's mark makes wait, and not the restores and releases of other UEs.
func TestARemovalReleasesItsIdWithoutHoldingUpOtherUesRestores(t *testing.T) {
	const supi = "imsi-208930100009934"

	d := &blockingDrsm{entered: make(chan struct{}), release: make(chan struct{})}
	ue := restoreBySupi(t, supi, storedUeDocument(t, supi), d)
	id := ue.GetRanUe(models.ACCESSTYPE__3_GPP_ACCESS).AmfUeNgapId

	removed := make(chan struct{})
	go func() {
		ue.Remove()
		close(removed)
	}()
	<-d.entered

	// Another UE's release marks it, and clears the mark, meanwhile.
	marked := make(chan struct{})
	go func() {
		markBeingDeleted("imsi-208930100009935")
		clearBeingDeleted("imsi-208930100009935")
		close(marked)
	}()
	select {
	case <-marked:
	case <-time.After(5 * time.Second):
		close(d.release)
		t.Fatal("another UE's release waited for the DRSM to release this UE's id")
	}
	restoreMu.Lock()
	releasing := releasingAmfUeNgapIDs[id]
	restoreMu.Unlock()
	if releasing != 1 {
		t.Errorf("AMF-UE-NGAP-ID %d is marked as being released %d times, want once", id, releasing)
	}

	close(d.release)
	<-removed
	restoreMu.Lock()
	_, stillMarked := releasingAmfUeNgapIDs[id]
	restoreMu.Unlock()
	if stillMarked {
		t.Errorf("AMF-UE-NGAP-ID %d is still marked as being released once its release has finished", id)
	}
}

// A function SetOnRemoval set runs once, after the Remove of the RanUe has finished -- the RanUe is
// off its UE by then -- and not at all once cleared. None can be set on a RanUe a Remove has
// started on.
func TestSetOnRemoval(t *testing.T) {
	withSctpLb(t, false)

	for _, cleared := range []bool{false, true} {
		id := int64(936)
		if cleared {
			id = 937
		}
		_, ue, ranUe, _ := liveUeWithItsDocument(t, fmt.Sprintf("imsi-20893010000%d", 9000+id), id)
		ran := make(chan bool, 2)
		if !ranUe.SetOnRemoval(func() { ran <- ue.GetRanUe(models.ACCESSTYPE__3_GPP_ACCESS) == nil }) {
			t.Fatal("SetOnRemoval refused a RanUe no Remove has started on")
		}
		if cleared {
			ranUe.SetOnRemoval(nil)
		}

		if err := ranUe.Remove(); err != nil {
			t.Fatalf("Remove: %v", err)
		}
		select {
		case detached := <-ran:
			if cleared {
				t.Error("a cleared function ran")
			} else if !detached {
				t.Error("the function ran before the removal detached the RanUe from its UE")
			}
		case <-time.After(time.Second):
			if !cleared {
				t.Error("the function did not run once the RanUe was removed")
			}
		}
		if err := ranUe.Remove(); err != nil {
			t.Fatalf("Remove: %v", err)
		}
		select {
		case <-ran:
			t.Error("the function ran again")
		case <-time.After(50 * time.Millisecond):
		}
		if ranUe.SetOnRemoval(func() {}) {
			t.Error("SetOnRemoval accepted a removed RanUe")
		}
	}
}

// A restore of a UE whose stored RanUe holds an AMF-UE-NGAP-ID a removal is releasing publishes
// nothing until the release is done, and waits for it holding no lock: the restores of other UEs,
// and the allocation of ids, which take dbMutex, go on meanwhile. Once the release is done, it
// reads again and publishes the UE.
func TestARestoreOfAnIdBeingReleasedWaitsHoldingNothing(t *testing.T) {
	const supi, restoredSupi = "imsi-208930100009938", "imsi-208930100009939"
	self := AMF_Self()

	// Both documents are made before the datastore is on: making one allocates an id.
	stored, doc := storedUeDocument(t, supi), storedUeDocument(t, restoredSupi)
	d := &blockingDrsm{entered: make(chan struct{}), release: make(chan struct{})}
	ue := restoreBySupi(t, supi, stored, d)
	id := ue.GetRanUe(models.ACCESSTYPE__3_GPP_ACCESS).AmfUeNgapId
	doc["customFieldsAmfUe"].(map[string]any)["amfUeNgapId"] = float64(id) // the id being released
	t.Cleanup(func() { self.UePool.Delete(restoredSupi) })

	removed := make(chan struct{})
	go func() {
		ue.Remove()
		close(removed)
	}()
	<-d.entered

	mongoapi.CommonDBClient = oneDocDB{doc: doc} // restoreBySupi's cleanup puts the original back
	restored := make(chan *AmfUe, 1)
	go func() {
		found, _ := self.AmfUeFindBySupi(restoredSupi)
		restored <- found
	}()
	select {
	case <-restored:
		close(d.release)
		t.Fatal("the UE was restored while the id its RanUe holds was being released")
	case <-time.After(50 * time.Millisecond):
	}
	if !dbMutex.TryLock() {
		close(d.release)
		t.Fatal("the restore waits for the id's release holding dbMutex")
	}
	dbMutex.Unlock()

	close(d.release)
	<-removed
	select {
	case found := <-restored:
		if found == nil || found.GetRanUe(models.ACCESSTYPE__3_GPP_ACCESS).AmfUeNgapId != id {
			t.Fatal("the UE was not restored once the id's release was done")
		}
		t.Cleanup(func() { self.RanUePool.Delete(id) })
	case <-time.After(5 * time.Second):
		t.Fatal("the restore did not finish once the id's release was done")
	}
}

// ClaimRemovalWork hands the work SetOnRemoval left to a removal over to its caller, with the UE:
// a Remove that comes later runs nothing, and the caller still has the UE it detached the RanUe
// from. Once a Remove with such work has started, the work is the removal's, and nothing is
// claimed.
func TestClaimRemovalWork(t *testing.T) {
	withSctpLb(t, false)

	_, ue, ranUe, _ := liveUeWithItsDocument(t, "imsi-208930100009920", 920)
	ran := make(chan struct{}, 1)
	if !ranUe.SetOnRemoval(func() { ran <- struct{}{} }) {
		t.Fatal("SetOnRemoval refused a RanUe no Remove has started on")
	}
	claimed, ok := ranUe.ClaimRemovalWork()
	if !ok || claimed != ue {
		t.Fatalf("ClaimRemovalWork = %p, %t, want the RanUe's UE %p, true", claimed, ok, ue)
	}
	if err := ranUe.Remove(); err != nil {
		t.Fatalf("Remove: %v", err)
	}
	select {
	case <-ran:
		t.Error("the removal ran the work its caller claimed")
	case <-time.After(50 * time.Millisecond):
	}
	if ranUe.GetAmfUe() != nil {
		t.Error("the removal did not detach the RanUe from its UE")
	}

	other := liveRanUe(t, "imsi-208930100009910", 910)
	if !other.SetOnRemoval(func() { ran <- struct{}{} }) {
		t.Fatal("SetOnRemoval refused a RanUe no Remove has started on")
	}
	if err := other.Remove(); err != nil {
		t.Fatalf("Remove: %v", err)
	}
	if _, ok := other.ClaimRemovalWork(); ok {
		t.Error("ClaimRemovalWork claimed the work of a removal that has taken it on")
	}
	select {
	case <-ran:
	case <-time.After(time.Second):
		t.Error("the removal did not run its work")
	}
}
