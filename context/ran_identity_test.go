// Copyright (C) 2026 Intel Corporation
// SPDX-License-Identifier: Apache-2.0

package context

import (
	"sync"
	"testing"

	"github.com/omec-project/amf/ngapconv"
	"github.com/omec-project/ngap/v2/aper"
	"github.com/omec-project/ngap/v2/ngapType"
	"github.com/omec-project/openapi/v2/models"
)

// ngSetupGnbID returns the Global RAN Node ID an NG Setup of gNB 000102, 24 bits, in PLMN 208/93
// carries.
func ngSetupGnbID() *ngapType.GlobalRANNodeID {
	return &ngapType.GlobalRANNodeID{
		Present: ngapType.GlobalRANNodeIDPresentGlobalGNBID,
		GlobalGNBID: &ngapType.GlobalGNBID{
			PLMNIdentity: ngapconv.PlmnIdToNgap(models.PlmnId{Mcc: "208", Mnc: "93"}),
			GNBID: ngapType.GNBID{
				Present: ngapType.GNBIDPresentGNBID,
				GNBID:   &aper.BitString{Bytes: []byte{0x00, 0x01, 0x02}, BitLength: 24},
			},
		},
	}
}

// A RAN's identity is read under the lock NG Setup writes it under: a path switch compares it
// (SameNodeAs), and a lookup by Global RAN Node ID (AmfRanFindByRanID) and Dispatch (GetGnbId)
// read it, on goroutines other than the NG Setup's, which no longer race with it. Run with -race.
func TestRanIdentityReadsAreSynchronizedWithNgSetup(t *testing.T) {
	self := AMF_Self()
	const gnbID = "208:93:000102"
	ran := self.NewAmfRanId(gnbID)
	t.Cleanup(func() { self.AmfRanPool.Delete(gnbID) })
	restoredCopy := gnbRan("208", "93", "000102", 24)
	restoredCopy.GnbId = gnbID
	lookedUp := *ngSetupGnbIDModel(t)

	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		for range 50 {
			// What HandleNGSetupRequest does: SetRanId under the RAN's lock.
			ran.LockRanState()
			err := ran.SetRanId(ngSetupGnbID())
			ran.UnlockRanState()
			if err != nil {
				t.Errorf("SetRanId: %v", err)
				return
			}
		}
	}()
	go func() {
		defer wg.Done()
		for range 50 {
			restoredCopy.SameNodeAs(ran)
			self.AmfRanFindByRanID(lookedUp)
			if got := ran.GetGnbId(); got != gnbID {
				t.Errorf("GetGnbId = %q during NG Setup, want %q", got, gnbID)
			}
		}
	}()
	wg.Wait()

	if !restoredCopy.SameNodeAs(ran) {
		t.Error("a restored copy of the node is not the node once it has run NG Setup")
	}
	if found, ok := self.AmfRanFindByRanID(lookedUp); !ok || found != ran {
		t.Error("AmfRanFindByRanID did not find the node by its Global RAN Node ID")
	}
}

// ngSetupGnbIDModel returns ngSetupGnbID as the models.GlobalRanNodeId the AMF stores.
func ngSetupGnbIDModel(t *testing.T) *models.GlobalRanNodeId {
	t.Helper()

	id, err := ngapconv.RanIdToModels(*ngSetupGnbID())
	if err != nil {
		t.Fatalf("RanIdToModels: %v", err)
	}
	return &id
}

// The SCTP load balancer's INIT_MSG names a RAN by its GnbId, and gives it the Global RAN Node ID
// parsed from it, under the RAN's lock (SetRanIdFromGnbId). The RAN is then the node a restored
// context's copy of it names.
func TestSetRanIdFromGnbId(t *testing.T) {
	ran := NewAmfRanDefault()
	ranID := ran.SetRanIdFromGnbId("208:93:000102")
	gnbID, _ := ranID.GetGNbIdOk()
	if ranID == nil || gnbID.GetGNBValue() != "000102" || ran.RanPresent != RanPresentGNbId {
		t.Fatalf("SetRanIdFromGnbId gave the Global RAN Node ID %+v, node ID type %d", ranID, ran.RanPresent)
	}
	if got := ran.GetGnbId(); got != "208:93:000102" {
		t.Errorf("GetGnbId = %q", got)
	}
	restoredCopy := gnbRan("208", "93", "000102", 24)
	if !restoredCopy.SameNodeAs(ran) {
		t.Error("a restored copy of the node is not the node its INIT_MSG named")
	}
	if got := (*AmfRan)(nil).GetGnbId(); got != "" {
		t.Errorf("GetGnbId of no RAN = %q", got)
	}
}
