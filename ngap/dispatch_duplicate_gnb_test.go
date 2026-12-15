// Copyright (C) 2026 Intel Corporation
// SPDX-License-Identifier: Apache-2.0

package ngap

import (
	"fmt"
	"testing"
	"time"

	"github.com/omec-project/amf/context"
	ngaputil "github.com/omec-project/amf/ngap/util"
	libngap "github.com/omec-project/ngap/v2"
	"github.com/omec-project/ngap/v2/ngapType"
)

// ranAfterNgSetup returns a RAN of the AMF's, and its connection, after an NG Setup with the Global
// RAN Node ID of ngSetupRequestWithTACs, which is the same for every RAN it returns.
func ranAfterNgSetup(t *testing.T) (*context.AmfRan, *ngaputil.TestConn) {
	t.Helper()

	self := context.AMF_Self()
	conn := &ngaputil.TestConn{}
	ran := self.NewAmfRan(conn)
	t.Cleanup(func() { self.AmfRanPool.Delete(conn) })
	HandleNGSetupRequest(ran, ngSetupRequestWithTACs("000001"))
	if got := decodedReply(t, conn); got.Present != ngapType.NGAPPDUPresentSuccessfulOutcome {
		t.Fatalf("the RAN received PDU type %d, want an NG Setup Response", got.Present)
	}
	return ran, conn
}

// A message naming a UE, from a connection whose node claimed the GnbId of the RAN serving that UE,
// does not take over the connection of a live RAN, which carries the downlink of every UE on it. The
// RAN copy a restored UE context holds is not live, and does take the connection.
func TestDispatchKeepsTheConnectionOfALiveServingRan(t *testing.T) {
	tests := []struct {
		name string
		// servingRan returns the RAN serving the UE, given the live RAN that set up first.
		servingRan func(live *context.AmfRan) *context.AmfRan
		wantSender bool
	}{
		{"live RAN", func(live *context.AmfRan) *context.AmfRan { return live }, false},
		{"restored copy without a connection", func(live *context.AmfRan) *context.AmfRan {
			return &context.AmfRan{RanPresent: live.RanPresent, RanId: live.RanId, GnbId: live.GnbId, AnType: live.AnType}
		}, true},
		{"restored copy with a closed connection", func(live *context.AmfRan) *context.AmfRan {
			return &context.AmfRan{
				RanPresent: live.RanPresent, RanId: live.RanId, GnbId: live.GnbId, AnType: live.AnType,
				Conn: &ngaputil.TestConn{},
			}
		}, true},
	}
	for i, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			serveTACs(t, "1")
			self := context.AMF_Self()
			originalRcvd := self.Rcvd
			self.Rcvd = true
			t.Cleanup(func() { self.Rcvd = originalRcvd })

			live, liveConn := ranAfterNgSetup(t)
			_, senderConn := ranAfterNgSetup(t)
			ranUeNgapID := int64(880 + i)
			_, ranUe, amfUe := pathSwitchableUe(t, fmt.Sprintf("imsi-20893010000888%d", i), ranUeNgapID)
			serving := tt.servingRan(live)
			ranUe.SetRan(serving)
			t.Cleanup(func() {
				if amfUe.EventChannel != nil {
					amfUe.EventChannel.Event <- "quit"
				}
			})

			raw, err := libngap.Encoder(*pathSwitchRequestFor(ranUe, ranUeNgapID+10, 1))
			if err != nil {
				t.Fatalf("encoding the Path Switch Request: %v", err)
			}
			Dispatch(senderConn, raw)

			handled := make(chan struct{})
			amfUe.RunSerialized(func() { close(handled) })
			select {
			case <-handled:
			case <-time.After(5 * time.Second):
				t.Fatal("the queued Path Switch Request was never handled")
			}

			if got := serving.Conn == senderConn; got != tt.wantSender {
				t.Errorf("the serving RAN took the sender's connection = %v, want %v", got, tt.wantSender)
			}
			if live.Conn != liveConn {
				t.Error("the live RAN lost its connection")
			}
		})
	}
}
