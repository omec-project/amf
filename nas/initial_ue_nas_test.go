// Copyright (C) 2026 Intel Corporation
// SPDX-License-Identifier: Apache-2.0

package nas

import (
	ctxt "context"
	"testing"
	"time"

	"github.com/omec-project/amf/context"
	"github.com/omec-project/amf/logger"
	"github.com/omec-project/ngap/v2/ngapType"
	"github.com/omec-project/openapi/v2/models"
)

// The NAS message of an Initial UE Message for a UE the AMF holds -- HandleInitialUEMessage found
// it by its 5G-S-TMSI and attached its new connection -- is queued on the UE's event channel, behind
// the UE's other work, and not handled on the Initial UE Message's own goroutine: a Service Request
// in it would otherwise race a path switch of the connection it replaced. A NAS message that
// reaches HandleNAS on the UE's event channel already -- of another procedure, or of an Initial UE
// Message Dispatch queued there -- is handled where it is.
func TestTheNasMessageOfAnInitialUeMessageForAKnownUeWaitsForTheUesOtherWork(t *testing.T) {
	// A new UE is given a GUTI from the first served GUAMI, which a unit test has to supply.
	self := context.AMF_Self()
	originalGuamis := self.ServedGuamiList
	self.ServedGuamiList = []models.Guami{{
		PlmnId: models.PlmnIdNid{Mcc: "208", Mnc: "93"},
		AmfId:  "cafe00",
	}}
	t.Cleanup(func() { self.ServedGuamiList = originalGuamis })

	ran := context.NewAmfRanDefault()
	ran.AnType = models.ACCESSTYPE__3_GPP_ACCESS
	ranUe, err := ran.NewRanUe(9702)
	if err != nil {
		t.Fatalf("NewRanUe: %v", err)
	}
	ranUe.Log = logger.NgapLog
	amfUe := self.NewAmfUe("")
	amfUe.AttachRanUe(ranUe)
	t.Cleanup(amfUe.Remove)

	// The UE's other work: a handler that runs until the test lets it end.
	busy, release := make(chan struct{}), make(chan struct{})
	amfUe.RunSerialized(func() {
		close(busy)
		<-release
	})
	<-busy

	// Not decodable NAS messages: handled, each is reported and dropped.
	nasPdu := []byte{0x7e, 0x00, 0x41}
	HandleNAS(ctxt.Background(), ranUe, ngapType.ProcedureCodeUplinkNASTransport, nasPdu)
	if queued := len(amfUe.EventChannel.Message); queued != 0 {
		t.Errorf("an Uplink NAS Transport's NAS message was queued (%d queued), want it handled at once", queued)
	}
	HandleNAS(ctxt.Background(), ranUe, ngapType.ProcedureCodeInitialUEMessage, nasPdu)
	if queued := len(amfUe.EventChannel.Message); queued != 1 {
		t.Fatalf("%d messages queued, want the Initial UE Message's NAS message behind the UE's work", queued)
	}

	// Its handler runs on the UE's event channel already when Dispatch queued the whole Initial UE
	// Message there: it is handled where it is.
	HandleNAS(context.OnEventChannelOf(ctxt.Background(), amfUe), ranUe, ngapType.ProcedureCodeInitialUEMessage, nasPdu)
	if queued := len(amfUe.EventChannel.Message); queued != 1 {
		t.Errorf("%d messages queued, want an Initial UE Message's NAS message on the UE's event channel handled at once",
			queued)
	}

	close(release)
	handled := make(chan struct{})
	amfUe.RunSerialized(func() { close(handled) })
	select {
	case <-handled:
	case <-time.After(5 * time.Second):
		t.Fatal("the queued NAS message was never handled")
	}
}
