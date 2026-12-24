// Copyright (C) 2022-2026 Intel Corporation
// SPDX-FileCopyrightText: 2021 Open Networking Foundation <info@opennetworking.org>
// Copyright 2019 free5GC.org
//
// SPDX-License-Identifier: Apache-2.0
//

package context

import (
	"encoding/hex"
	"errors"
	"fmt"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/omec-project/amf/logger"
	"github.com/omec-project/amf/ngapconv"
	"github.com/omec-project/ngap/v2/ngapConvert"
	"github.com/omec-project/ngap/v2/ngapType"
	"github.com/omec-project/openapi/v2/models"
	"go.uber.org/zap"
)

type RelAction int

const (
	RanUeNgapIdUnspecified int64 = 0xffffffff
)

const (
	UeContextN2NormalRelease RelAction = iota
	UeContextReleaseHandover
	UeContextReleaseUeContext
	UeContextReleaseDueToNwInitiatedDeregistraion
	// UeContextReleaseDueToUeInitiatedDeregistration is distinct from
	// UeContextReleaseUeContext because that action must keep a stored context when a valid
	// security context exists, and both of its senders rely on that guard.
	// HandleSecurityModeReject clears SecurityContextAvailable immediately before releasing,
	// so it takes the delete branch. HandleUEContextReleaseRequest sends this action only for
	// an access that is not GMM-Registered -- a UE still mid-registration, which has held a
	// security context since the Security Mode Command was built, or one still registered over
	// the other access; a Registered access gets UeContextN2NormalRelease instead. Neither of
	// those UEs has left the network, so their stored context has to survive.
	// A UE with no access left in use has left the network, and keeping its context leaves a
	// stored document that its next registration will meet; while the other access is still
	// in use, only the named access is released.
	UeContextReleaseDueToUeInitiatedDeregistration
)

type RanUe struct {
	/* UE identity*/
	RanUeNgapId int64 `json:"ranUeNgapId,omitempty"`
	AmfUeNgapId int64 `json:"amfUeNgapId,omitempty"`

	/* HandOver Info*/
	HandOverType        ngapType.HandoverType
	SuccessPduSessionId []int32 `json:"successPduSessionId,omitempty"`
	SourceUe            *RanUe  `json:"-"`
	TargetUe            *RanUe  `json:"-"`
	// HandOverCause and HandOverSourceToTarget are the two values that originate in
	// HANDOVER REQUIRED but are needed when the HANDOVER REQUEST ACKNOWLEDGE comes
	// back, which is where TS 33.128 places the AMFRANHandoverRequest xIRI. They
	// make the same trip HandOverType above already makes.
	//
	// HandOverSourceToTarget is a RAN-supplied opaque blob rather than a small
	// value, so unlike its siblings it is cleared explicitly the moment the
	// handover ends — see RanUe.ClearHandoverState. Nothing reads it outside the
	// LI hook, and nothing parses it.
	HandOverCause          *ngapType.Cause `json:"-"`
	HandOverSourceToTarget []byte          `json:"-"`

	/* UserLocation*/
	Tai      models.Tai
	Location models.UserLocation
	/* context about udm */
	SupportVoPSn3gpp  bool       `json:"-"`
	SupportVoPS       bool       `json:"-"`
	SupportedFeatures string     `json:"-"`
	LastActTime       *time.Time `json:"-"`

	/* Related Context*/
	// AmfUe is cleared from other goroutines (Remove, DetachAmfUe) while the NGAP
	// read loop is still dispatching messages for this RanUe, so it is guarded by
	// amfUeMu and must be reached through GetAmfUe/SetAmfUe rather than directly.
	AmfUe   *AmfUe `json:"-"`
	amfUeMu sync.RWMutex
	Ran     *AmfRan
	// listing orders a RAN listing this RanUe against a replacement taking it out of
	// RanUePool and against its removal; see listOn. A listing by listOn changes Ran and
	// RanUeNgapId under it, and Remove reads them under it; handlers that set them directly
	// do not take it.
	listing sync.Mutex
	// restoredUnlisted: a restore published this RanUe in RanUePool, and no RAN has listed it
	// since. unpooled: a replacement took it out of RanUePool while it was unlisted. removed:
	// Remove has started on it.
	restoredUnlisted bool
	unpooled         bool
	removed          bool
	// removalDone is closed once the Remove that marked this RanUe removed has finished: it has
	// detached the RanUe from its UE and its RAN, and released its id (AwaitRemoval).
	removalDone chan struct{}
	// onRemoval, if not nil, is started on a goroutine of its own once that Remove has finished
	// (SetOnRemoval); onRemovalStarted records that it has been.
	onRemoval        func()
	onRemovalStarted bool

	/* Routing ID */
	RoutingID string
	/* Trace Recording Session Reference */
	Trsr string
	/* Ue Context Release Action */
	ReleaseAction RelAction
	/* context used for AMF Re-allocation procedure */
	OldAmfName            string
	InitialUEMessage      []byte
	RRCEstablishmentCause string // Received from initial ue message; pattern: ^[0-9a-fA-F]+$
	UeContextRequest      bool

	/* send initial context setup request or not*/
	SentInitialContextSetupRequest bool

	/*Received Initial context setup response or not */
	RecvdInitialContextSetupResponse bool

	// SentPendingSetup is the UE's pending message whose PDU session setup was sent on this
	// connection, until the gNB answers a setup. It is pending again if the gNB answers that it does
	// not know the UE. Like the pending message, it is only used on the UE's event channel.
	SentPendingSetup *N1N2Message `json:"-"`

	/* logger */
	Log *zap.SugaredLogger `json:"-"`

	/* Sctplb Redirect Msg */
	SctplbMsg []byte

	// replacements counts the times an AttachRanUe has replaced this RanUe, so that only the
	// latest replacement's grace period ends in a detach, and so that a path switch started
	// before a replacement does not complete after it (SwitchToRanUnlessReplaced,
	// WhileServedByUnlessReplaced). Each UE counts under its own lock, and a RanUe can move
	// between UEs, so the count is atomic; it is also counted under listing, which those two
	// check it under (countReplacement).
	replacements atomic.Uint64
}

// ClearHandoverState drops the values HANDOVER REQUIRED stashed for the
// acknowledge to use. Call it on every outcome of a handover, not only success:
// HandOverSourceToTarget is a variable-length RAN-supplied blob, so one that
// outlives its handover is retained for as long as the UE context is, which is a
// leak its small-value siblings cannot cause.
//
// Safe on a nil receiver and safe to call twice — the failure and cancel paths
// can both run for one handover.
func (ranUe *RanUe) ClearHandoverState() {
	if ranUe == nil {
		return
	}
	ranUe.HandOverCause = nil
	ranUe.HandOverSourceToTarget = nil
}

// Remove takes this RanUe off its RAN and its UE, and, if it still holds its AMF-UE-NGAP-ID (see
// releaseAmfUeNgapID), out of RanUePool, releasing the id. A RanUe whose id another RanUe has been given
// since leaves that RanUe's entry and id alone. A RanUe with no RAN -- one restored from the
// datastore without one -- is removed the same way, but from no RAN's list: it is marked removed,
// so that a path switch under way cannot list it on its target afterwards. Only the first call
// removes it: a second would release its AMF-UE-NGAP-ID again, possibly after another UE was
// given it.
func (ranUe *RanUe) Remove() error {
	if ranUe == nil {
		return fmt.Errorf("RanUe not found in RemoveRanUe")
	}
	ranUe.remove(nil)
	return nil
}

// RemoveFromRan removes this RanUe as Remove does, but only while ran is the RAN it is listed on,
// and reports whether it did. A teardown or reset that ran makes for its own UE-associated
// connections uses it: a RanUe that a path switch has moved to another RAN since ran listed it
// is no longer ran's to remove, and keeps its connection through the RAN it moved to. The check
// and the mark Remove sets are made under the lock a switch lists the RanUe on its target under,
// so the one that comes second sees what the first did.
func (ranUe *RanUe) RemoveFromRan(ran *AmfRan) bool {
	if ranUe == nil || ran == nil {
		return false
	}
	return ranUe.remove(ran)
}

// remove is Remove, restricted to a RanUe listed on from unless from is nil. It reports whether it
// removed the RanUe.
func (ranUe *RanUe) remove(from *AmfRan) bool {
	ran, ranUeNgapID, hold, marked := ranUe.markRemoved(from)
	if !marked {
		return false
	}
	defer func() {
		close(ranUe.removalDone)
		ranUe.listing.Lock()
		onRemoval := ranUe.onRemoval
		ranUe.onRemoval = nil
		ranUe.onRemovalStarted = onRemoval != nil
		ranUe.listing.Unlock()
		if onRemoval != nil {
			go onRemoval()
		}
	}()
	logger.ContextLog.Infoln("RanUe has been deleted")
	if amfUe := ranUe.GetAmfUe(); amfUe != nil {
		amfUe.Mutex.Lock()
		for anType, attached := range amfUe.RanUe {
			if attached == ranUe {
				delete(amfUe.RanUe, anType)
			}
		}
		ranUe.DetachAmfUeIf(amfUe)
		amfUe.Mutex.Unlock()
	}

	// Only its own entry: a restored RanUe is listed on no RAN, and the RAN-UE-NGAP-ID it carries
	// may since have been given to another UE there.
	if ran != nil {
		ran.ranStateMu.Lock()
		if ran.RanUeList[ranUeNgapID] == ranUe {
			delete(ran.RanUeList, ranUeNgapID)
		}
		ran.ranStateMu.Unlock()
	}
	ranUe.releaseAmfUeNgapID(hold)
	return true
}

// GetAmfUe returns the AmfUe this RanUe belongs to, or nil once the association has
// been dropped. Callers must keep the returned pointer instead of re-reading the
// field. Every re-read is a fresh chance to observe the nil that Remove writes, and
// the NGAP read loop that reads it runs with no recover(), so one badly-timed re-read
// ends the whole AMF process rather than one procedure.
func (ranUe *RanUe) GetAmfUe() *AmfUe {
	if ranUe == nil {
		return nil
	}

	ranUe.amfUeMu.RLock()
	defer ranUe.amfUeMu.RUnlock()

	return ranUe.AmfUe
}

// SetAmfUe associates this RanUe with amfUe.
func (ranUe *RanUe) SetAmfUe(amfUe *AmfUe) {
	if ranUe == nil {
		return
	}

	ranUe.amfUeMu.Lock()
	defer ranUe.amfUeMu.Unlock()

	ranUe.AmfUe = amfUe
}

func (ranUe *RanUe) DetachAmfUe() {
	if ranUe == nil {
		return
	}

	ranUe.amfUeMu.Lock()
	defer ranUe.amfUeMu.Unlock()

	ranUe.AmfUe = nil
}

// DetachAmfUeIf drops the association only while it still points at amfUe, so a
// release that overlaps a re-attach to a different context cannot undo the newer one.
// It reports whether it dropped it.
func (ranUe *RanUe) DetachAmfUeIf(amfUe *AmfUe) bool {
	if ranUe == nil {
		return false
	}

	ranUe.amfUeMu.Lock()
	defer ranUe.amfUeMu.Unlock()

	if ranUe.AmfUe != amfUe {
		return false
	}
	ranUe.AmfUe = nil

	return true
}

// markRestored records that a restore has published this RanUe in RanUePool, on no RAN's list.
func (ranUe *RanUe) markRestored() {
	ranUe.listing.Lock()
	defer ranUe.listing.Unlock()

	ranUe.restoredUnlisted = true
}

// unpoolIfRestoredUnlisted takes this RanUe out of RanUePool, by identity, if a restore
// published it and neither a RAN has listed it nor Remove has started on it since.
func (ranUe *RanUe) unpoolIfRestoredUnlisted() {
	ranUe.listing.Lock()
	defer ranUe.listing.Unlock()

	if ranUe.restoredUnlisted && AMF_Self().RanUePool.CompareAndDelete(ranUe.AmfUeNgapId, ranUe) {
		ranUe.unpooled = true
	}
}

// idHold is how a RanUe can hold its AMF-UE-NGAP-ID, as markRemoved finds it.
type idHold int

const (
	// idHeldNever: its id is 0, which no allocator handed out and RanUePool never holds.
	idHeldNever idHold = iota
	// idHeldInPool: RanUePool published it; it holds its id while RanUePool holds it there.
	idHeldInPool
	// idHeldUnpooled: a replacement took it out of RanUePool while it was unlisted; it holds its
	// id while no other RanUe holds that id there -- the ownership listOn checks before listing it.
	idHeldUnpooled
)

// markRemoved records that Remove has started on this RanUe, so that no RAN lists it and no
// listing publishes it again after this, and returns the RAN and RAN-UE-NGAP-ID it is listed
// under, read under the lock a listing changes them under, how it can hold its AMF-UE-NGAP-ID,
// and whether it marked it. The RAN is nil for a RanUe that has none, which is marked all the
// same. It does not mark a RanUe an earlier Remove marked, nor one listed on a RAN other than
// from when from is not nil.
//
// Whether the RanUe still holds its id is decided only when the id is released
// (releaseAmfUeNgapID): a restore can publish another RanUe under the id until then.
func (ranUe *RanUe) markRemoved(from *AmfRan) (*AmfRan, int64, idHold, bool) {
	ranUe.listing.Lock()
	defer ranUe.listing.Unlock()

	if ranUe.removed || (from != nil && ranUe.Ran != from) {
		return ranUe.Ran, ranUe.RanUeNgapId, idHeldNever, false
	}
	ranUe.removed = true
	ranUe.removalDone = make(chan struct{})
	// No replacement may take it out of RanUePool now (unpoolIfRestoredUnlisted): its removal
	// releases its id only while RanUePool holds it as hold says.
	ranUe.restoredUnlisted = false

	hold := idHeldNever
	switch {
	case ranUe.AmfUeNgapId == 0:
	case ranUe.unpooled:
		hold = idHeldUnpooled
	default:
		hold = idHeldInPool
	}
	return ranUe.Ran, ranUe.RanUeNgapId, hold, true
}

// releaseAmfUeNgapID takes this removed RanUe out of RanUePool and releases its AMF-UE-NGAP-ID, if
// it still holds the id as hold says it can, and reports whether it did. A RanUe whose id another
// RanUe holds must neither release that id nor take the other's entry.
//
// The check and the removal from RanUePool are made under restoreMu, the lock a restore publishes
// a RanUe in RanUePool under (dbFetchOnce), and so is the id's mark as being released. A restore
// can publish another RanUe under this id while the removal runs -- RanUePool.Store replaces this
// one -- and it then comes either before the check, which finds the other RanUe and releases
// nothing, or, waiting for the mark to clear, after the release. Out of RanUePool by identity, and
// before the release: once released, the id can be given to another RanUe, whose entry a deletion
// by key would then take.
//
// The release itself is made without restoreMu, which is held for map operations only: the DRSM
// can take as long as its allocator does, and only a restore of this id has to wait for it.
func (ranUe *RanUe) releaseAmfUeNgapID(hold idHold) bool {
	if hold == idHeldNever {
		return false
	}
	id := ranUe.AmfUeNgapId
	self := AMF_Self()

	restoreMu.Lock()
	switch hold {
	case idHeldInPool:
		if !self.RanUePool.CompareAndDelete(id, ranUe) {
			restoreMu.Unlock()
			return false
		}
	case idHeldUnpooled:
		if _, held := self.RanUePool.Load(id); held {
			restoreMu.Unlock()
			return false
		}
	}
	releasingAmfUeNgapIDs[id]++
	restoreMu.Unlock()

	if self.EnableDbStore {
		if err := self.Drsm.ReleaseInt32ID(int32(id)); err != nil {
			logger.ContextLog.Errorf("error releasing UE: %v", err)
		}
	} else {
		amfUeNGAPIDGenerator.FreeID(id)
	}

	restoreMu.Lock()
	if releasingAmfUeNgapIDs[id]--; releasingAmfUeNgapIDs[id] == 0 {
		delete(releasingAmfUeNgapIDs, id)
	}
	restoreMu.Unlock()
	releasedAmfUeNgapID.Broadcast()
	return true
}

// listedAt returns the RAN and RAN-UE-NGAP-ID this RanUe is listed under.
func (ranUe *RanUe) listedAt() (*AmfRan, int64) {
	ranUe.listing.Lock()
	defer ranUe.listing.Unlock()

	return ranUe.Ran, ranUe.RanUeNgapId
}

// IsRemoved reports whether Remove has started on this RanUe.
func (ranUe *RanUe) IsRemoved() bool {
	ranUe.listing.Lock()
	defer ranUe.listing.Unlock()

	return ranUe.removed
}

// SetOnRemoval has f started, on a goroutine of its own, once a Remove of this RanUe has finished,
// in place of any function an earlier call set; f nil clears it. It sets nothing, and reports
// false, for a RanUe a Remove has started on already. A procedure that has left work to a later
// message about the RanUe -- a UE Context Release Complete -- has it done this way if a reset or
// teardown of the RAN removes the RanUe instead, and the handler of that message takes it back
// (ClaimRemovalWork).
func (ranUe *RanUe) SetOnRemoval(f func()) bool {
	ranUe.listing.Lock()
	defer ranUe.listing.Unlock()

	if ranUe.removed {
		return false
	}
	ranUe.onRemoval = f
	return true
}

// ClaimRemovalWork takes over, for the handler of the message SetOnRemoval's work was left to, that
// work from this RanUe's removal, and returns the UE the RanUe belongs to. It reports false, and
// takes nothing, when a Remove has started on a RanUe with such work: the removal does it.
// Otherwise any function SetOnRemoval set is cleared, and the UE is read under the same hold: a
// Remove that comes later -- a reset of the RAN -- detaches the RanUe from its UE, but the caller
// still has the UE to do the work for, and has to do it, since the removal no longer will.
func (ranUe *RanUe) ClaimRemovalWork() (*AmfUe, bool) {
	ranUe.listing.Lock()
	defer ranUe.listing.Unlock()

	if ranUe.removed && (ranUe.onRemoval != nil || ranUe.onRemovalStarted) {
		return nil, false
	}
	ranUe.onRemoval = nil
	return ranUe.GetAmfUe(), true
}

// AwaitRemoval waits until the Remove that has started on this RanUe has finished -- it marks the
// RanUe removed before it detaches it from its UE -- and returns at once for a RanUe no Remove has
// started on. A caller that acts on a removed RanUe's UE waits for it, so that it does not find
// the RanUe still attached to the UE, and store it with the UE's context.
func (ranUe *RanUe) AwaitRemoval() {
	ranUe.listing.Lock()
	done := ranUe.removalDone
	ranUe.listing.Unlock()

	if done != nil {
		<-done
	}
}

// ServingRan returns the RAN this RanUe is listed on, read under the same lock SetRan and
// SwitchToRan take.
func (ranUe *RanUe) ServingRan() *AmfRan {
	ran, _ := ranUe.listedAt()
	return ran
}

// WhileServedBy runs f if ran is the RAN this RanUe is listed on and Remove has not started on it,
// and keeps it so until f returns: f runs under the lock a removal marks the RanUe under, so a
// Remove, or a reset or teardown of ran, that comes while f runs waits for it, and one that came
// before keeps f from running. It reports whether it ran f. A switch that has listed the RanUe on
// its target completes under it, since the target can remove the RanUe as soon as it is listed
// there.
//
// f must take no lock: a restore takes this one under the UE's Mutex, and a listing under the
// RAN's ranStateMu. Nor may it call a method of this RanUe that takes this lock.
func (ranUe *RanUe) WhileServedBy(ran *AmfRan, f func()) bool {
	return ranUe.whileServedBy(ran, nil, f)
}

// WhileServedByUnlessReplaced runs f as WhileServedBy does, but only while, besides, no
// AttachRanUe has replaced this RanUe since its count was replacements (Replacements); a
// replacement that comes while f runs waits for it. An AttachRanUe that does waits holding the
// UE's Mutex, so f must be bounded.
func (ranUe *RanUe) WhileServedByUnlessReplaced(ran *AmfRan, replacements uint64, f func()) bool {
	return ranUe.whileServedBy(ran, &replacements, f)
}

func (ranUe *RanUe) whileServedBy(ran *AmfRan, replacements *uint64, f func()) bool {
	if ranUe == nil || ran == nil {
		return false
	}
	ranUe.listing.Lock()
	defer ranUe.listing.Unlock()

	if ranUe.removed || ranUe.Ran != ran || (replacements != nil && ranUe.replacements.Load() != *replacements) {
		return false
	}
	f()
	return true
}

// SetRan points this RanUe at ran without any RanUeList/RanUePool bookkeeping -- callers that
// already found this RanUe listed use it only to refresh the pointer. Synchronized with the
// same lock listOn, markRemoved and listedAt use, so it cannot race their reads of Ran.
func (ranUe *RanUe) SetRan(ran *AmfRan) {
	ranUe.listing.Lock()
	defer ranUe.listing.Unlock()

	ranUe.Ran = ran
}

// SetRanUeNgapId updates this RanUe's RAN-UE-NGAP-ID the same way SetRan updates its RAN.
func (ranUe *RanUe) SetRanUeNgapId(ranUeNgapId int64) {
	ranUe.listing.Lock()
	defer ranUe.listing.Unlock()

	ranUe.RanUeNgapId = ranUeNgapId
}

// listOn lists this RanUe on ran under ranUeNgapID and makes them its RAN and RAN-UE-NGAP-ID,
// unless Remove has started on it, its AMF-UE-NGAP-ID names another RanUe in RanUePool, or, when
// replacements is not nil, an AttachRanUe has replaced it since its count was *replacements, and
// reports whether it did. The caller holds ran's ranStateMu. It clears the restore's mark and,
// if a replacement took the RanUe out of RanUePool while it was unlisted, publishes it again,
// since its release through this RAN has to find it. A RanUe whose id has gone to another one
// is listed nowhere: a release naming that id would reach the other RanUe. The removal from
// RanUePool and Remove take the same lock, so whichever comes second sees what the first did.
func (ranUe *RanUe) listOn(ran *AmfRan, ranUeNgapID int64, replacements *uint64) bool {
	ranUe.listing.Lock()
	defer ranUe.listing.Unlock()

	if ranUe.removed || (replacements != nil && ranUe.replacements.Load() != *replacements) {
		return false
	}
	pool := &AMF_Self().RanUePool
	if ranUe.unpooled {
		if owner, loaded := pool.LoadOrStore(ranUe.AmfUeNgapId, ranUe); loaded && owner != ranUe {
			return false
		}
		ranUe.unpooled = false
	} else if owner, ok := pool.Load(ranUe.AmfUeNgapId); ok && owner != ranUe {
		return false
	}
	ranUe.restoredUnlisted = false
	ran.RanUeList[ranUeNgapID] = ranUe
	ranUe.Ran = ran
	ranUe.RanUeNgapId = ranUeNgapID

	return true
}

// ErrRanUeReplaced is the error SwitchToRanUnlessReplaced returns for a RanUe an AttachRanUe has
// replaced as its UE's connection since the count it was given.
var ErrRanUeReplaced = errors.New("the RanUe was replaced as its UE's connection")

// Replacements returns the number of times an AttachRanUe has replaced this RanUe as its UE's
// connection. A procedure that finds the RanUe to be its UE's connection, and takes the count
// first, can then have SwitchToRanUnlessReplaced and WhileServedByUnlessReplaced act only while
// it still is.
func (ranUe *RanUe) Replacements() uint64 {
	return ranUe.replacements.Load()
}

// countReplacement counts a replacement of this RanUe by AttachRanUe, under the lock
// SwitchToRanUnlessReplaced and WhileServedByUnlessReplaced check the count under: either comes
// before the replacement, or sees it. AttachRanUe calls it holding the UE's Mutex, the order a
// restore takes the two locks in.
func (ranUe *RanUe) countReplacement() uint64 {
	ranUe.listing.Lock()
	defer ranUe.listing.Unlock()

	return ranUe.replacements.Add(1)
}

// SwitchToRan lists this RanUe on newRan under ranUeNgapId, and takes it off the RAN it was listed
// on. It fails, leaving the RanUe where it was, for a RanUe Remove has started on, or whose
// AMF-UE-NGAP-ID names another RanUe.
func (ranUe *RanUe) SwitchToRan(newRan *AmfRan, ranUeNgapId int64) error {
	return ranUe.switchToRan(newRan, ranUeNgapId, nil)
}

// SwitchToRanUnlessReplaced switches this RanUe as SwitchToRan does, but only while no
// AttachRanUe has replaced it since its count was replacements (Replacements). It fails with
// ErrRanUeReplaced for one that has been.
func (ranUe *RanUe) SwitchToRanUnlessReplaced(newRan *AmfRan, ranUeNgapId int64, replacements uint64) error {
	return ranUe.switchToRan(newRan, ranUeNgapId, &replacements)
}

func (ranUe *RanUe) switchToRan(newRan *AmfRan, ranUeNgapId int64, replacements *uint64) error {
	if ranUe == nil {
		return fmt.Errorf("ranUe is nil")
	}

	if newRan == nil {
		return fmt.Errorf("newRan is nil")
	}

	oldRan, oldRanUeNgapID := ranUe.listedAt()

	// List ranUe on newRan first, and take it off oldRan only once that has succeeded: a switch
	// that fails leaves the RanUe listed where it was, so its source can still reach it.
	newRan.ranStateMu.Lock()
	listed := ranUe.listOn(newRan, ranUeNgapId, replacements)
	newRan.ranStateMu.Unlock()
	if !listed {
		// The count only grows, so one that differs now differed when listOn checked it.
		if replacements != nil && ranUe.Replacements() != *replacements {
			return fmt.Errorf("RanUe[AmfUeNgapID: %d] cannot switch to Ran[Name: %s]: %w",
				ranUe.AmfUeNgapId, newRan.Name, ErrRanUeReplaced)
		}
		return fmt.Errorf("RanUe[AmfUeNgapID: %d] cannot switch to Ran[Name: %s]: it was removed, "+
			"or its AmfUeNgapID names another RanUe", ranUe.AmfUeNgapId, newRan.Name)
	}

	// Remove ranUe from oldRan, but only its own entry: a RanUe restored from the datastore is
	// listed on no RAN, and the RAN-UE-NGAP-ID it carries may since have been given to another
	// UE there. Its oldRan is the copy of its RAN the stored context carried when that node had
	// no NG connection to this AMF at the restore, which lists nothing, or nil when the context
	// carried none. The entry the listing above just made is left alone when it is the same one.
	// A Remove that comes between the listing and this takes the RanUe off newRan, the RAN it
	// then reads, and this still takes it off oldRan. A teardown or reset of oldRan that finds
	// the RanUe on oldRan's list in between removes it with RemoveFromRan, which leaves a RanUe
	// newRan now serves alone.
	if oldRan != nil && (oldRan != newRan || oldRanUeNgapID != ranUeNgapId) {
		oldRan.ranStateMu.Lock()
		if oldRan.RanUeList[oldRanUeNgapID] == ranUe {
			delete(oldRan.RanUeList, oldRanUeNgapID)
		}
		oldRan.ranStateMu.Unlock()
	}

	logger.ContextLog.Infof("RanUe[RanUeNgapID: %d] Switch to new Ran[Name: %s]", ranUeNgapId, newRan.Name)
	return nil
}

// sameTai reports whether two TAIs name the same tracking area. models.Tai carries Nid as a
// pointer, so == compares pointer identity for it: two TAIs with equal values but built from
// separate copies never match, and in an SNPN deployment every location update then looked
// like a change and asked the policy function for a fresh decision.
func sameTai(a, b models.Tai) bool {
	if a.GetPlmnId() != b.GetPlmnId() || a.GetTac() != b.GetTac() {
		return false
	}

	switch {
	case !a.HasNid() && !b.HasNid():
		return true
	case !a.HasNid() || !b.HasNid():
		return false
	default:
		return a.GetNid() == b.GetNid()
	}
}

func (ranUe *RanUe) UpdateLocation(userLocationInformation *ngapType.UserLocationInformation) {
	if userLocationInformation == nil {
		return
	}

	amfSelf := AMF_Self()
	curTime := time.Now().UTC()
	switch userLocationInformation.Present {
	case ngapType.UserLocationInformationPresentUserLocationInformationEUTRA:
		locationInfoEUTRA := userLocationInformation.UserLocationInformationEUTRA
		if !ranUe.Location.HasEutraLocation() {
			ranUe.Location.SetEutraLocation(*models.NewEutraLocationWithDefaults())
		}
		eutraLocation, _ := ranUe.Location.GetEutraLocationOk()

		tAI := locationInfoEUTRA.TAI
		plmnID, err := ngapconv.PlmnIdToModels(tAI.PLMNIdentity)
		if err != nil {
			ranUe.Log.Errorf("decode EUTRA TAI PLMN failed: %+v", err)
			return
		}
		tac := hex.EncodeToString(tAI.TAC.Value)

		eutraTai := eutraLocation.GetTai()
		eutraTai.SetPlmnId(plmnID)
		eutraTai.SetTac(tac)
		eutraLocation.SetTai(eutraTai)
		ranUe.Tai = eutraLocation.GetTai()

		eUTRACGI := locationInfoEUTRA.EUTRACGI
		ePlmnID, err := ngapconv.PlmnIdToModels(eUTRACGI.PLMNIdentity)
		if err != nil {
			ranUe.Log.Errorf("decode EUTRA CGI PLMN failed: %+v", err)
			return
		}
		eutraCellID := ngapConvert.BitStringToHex(&eUTRACGI.EUTRACellIdentity.Value)

		ecgi := eutraLocation.GetEcgi()
		ecgi.SetPlmnId(ePlmnID)
		ecgi.SetEutraCellId(eutraCellID)
		eutraLocation.SetEcgi(ecgi)
		eutraLocation.SetUeLocationTimestamp(curTime)
		if locationInfoEUTRA.TimeStamp != nil {
			eutraLocation.SetAgeOfLocationInformation(ngapConvert.TimeStampToInt32(
				locationInfoEUTRA.TimeStamp.Value))
		}
		if ranUe.AmfUe != nil {
			// LocationChanged stays a direct write: its only readers are in
			// HandleMobilityAndPeriodicRegistrationUpdating, on this UE's own
			// goroutine, so unlike Location and Tai it has no cross-goroutine reader
			// to guard against.
			if !sameTai(ranUe.AmfUe.GetTai(), ranUe.Tai) {
				ranUe.AmfUe.LocationChanged = true
			}
			ranUe.AmfUe.SetLocation(ranUe.Location)
			ranUe.AmfUe.SetTai(eutraLocation.GetTai())
		}
	case ngapType.UserLocationInformationPresentUserLocationInformationNR:
		locationInfoNR := userLocationInformation.UserLocationInformationNR
		if !ranUe.Location.HasNrLocation() {
			ranUe.Location.SetNrLocation(*models.NewNrLocationWithDefaults())
		}
		nrLocation, _ := ranUe.Location.GetNrLocationOk()

		tAI := locationInfoNR.TAI
		plmnID, err := ngapconv.PlmnIdToModels(tAI.PLMNIdentity)
		if err != nil {
			ranUe.Log.Errorf("decode NR TAI PLMN failed: %+v", err)
			return
		}
		tac := hex.EncodeToString(tAI.TAC.Value)

		nrTai := nrLocation.GetTai()
		nrTai.SetPlmnId(plmnID)
		nrTai.SetTac(tac)
		nrLocation.SetTai(nrTai)
		tai := nrLocation.GetTai()
		taiCopy := models.NewTai(tai.GetPlmnId(), tai.GetTac())
		if tai.HasNid() {
			taiCopy.SetNid(tai.GetNid())
		}
		ranUe.Tai = *taiCopy

		nRCGI := locationInfoNR.NRCGI
		nRPlmnID, err := ngapconv.PlmnIdToModels(nRCGI.PLMNIdentity)
		if err != nil {
			ranUe.Log.Errorf("decode NR CGI PLMN failed: %+v", err)
			return
		}
		nRCellID := ngapConvert.BitStringToHex(&nRCGI.NRCellIdentity.Value)

		ncgi := nrLocation.GetNcgi()
		ncgi.SetPlmnId(nRPlmnID)
		ncgi.SetNrCellId(nRCellID)
		nrLocation.SetNcgi(ncgi)
		nrLocation.SetUeLocationTimestamp(curTime)
		if locationInfoNR.TimeStamp != nil {
			nrLocation.SetAgeOfLocationInformation(ngapConvert.TimeStampToInt32(locationInfoNR.TimeStamp.Value))
		}
		if ranUe.AmfUe != nil {
			if !sameTai(ranUe.AmfUe.GetTai(), ranUe.Tai) {
				ranUe.AmfUe.LocationChanged = true
			}
			ranUe.AmfUe.SetLocation(ranUe.Location)
			ranUe.AmfUe.SetTai(nrLocation.GetTai())
		}
	case ngapType.UserLocationInformationPresentUserLocationInformationN3IWF:
		locationInfoN3IWF := userLocationInformation.UserLocationInformationN3IWF
		if !ranUe.Location.HasN3gaLocation() {
			ranUe.Location.SetN3gaLocation(*models.NewN3gaLocation())
		}
		n3gaLocation, _ := ranUe.Location.GetN3gaLocationOk()

		ipv4Addr, ipv6Addr := ngapConvert.IPAddressToString(locationInfoN3IWF.IPAddress)

		n3gaLocation.UeIpv4Addr = nil
		if ipv4Addr != "" {
			n3gaLocation.SetUeIpv4Addr(ipv4Addr)
		}
		n3gaLocation.UeIpv6Addr = nil
		if ipv6Addr != "" {
			n3gaLocation.SetUeIpv6Addr(ipv6Addr)
		}
		n3gaLocation.SetPortNumber(ngapConvert.PortNumberToInt(locationInfoN3IWF.PortNumber))
		// N3GPP TAI is operator-specific
		// TODO: define N3GPP TAI
		tmp, err := strconv.ParseUint(amfSelf.SupportTaiLists[0].GetTac(), 10, 32)
		if err != nil {
			logger.ContextLog.Errorf("error parsing TAC: %v", err)
		}
		tac := fmt.Sprintf("%06x", tmp)
		n3gaLocation.SetN3gppTai(*models.NewTai(amfSelf.SupportTaiLists[0].GetPlmnId(), tac))
		tai := n3gaLocation.GetN3gppTai()
		taiCopy := models.NewTai(tai.GetPlmnId(), tai.GetTac())
		if tai.HasNid() {
			taiCopy.SetNid(tai.GetNid())
		}
		ranUe.Tai = *taiCopy

		if ranUe.AmfUe != nil {
			ranUe.AmfUe.SetLocation(ranUe.Location)
			ranUe.AmfUe.SetTai(n3gaLocation.GetN3gppTai())
		}
	case ngapType.UserLocationInformationPresentNothing:
	}
}
