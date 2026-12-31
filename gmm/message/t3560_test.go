// Copyright (C) 2026 Intel Corporation
// SPDX-License-Identifier: Apache-2.0

package message

import (
	"testing"
	"time"

	"github.com/omec-project/amf/context"
	"github.com/omec-project/amf/factory"
	"github.com/omec-project/amf/logger"
	"github.com/omec-project/openapi/v2/models"
	"github.com/omec-project/util/fsm"
)

// authenticatingUe returns the connection of a UE in Authentication, with a challenge to send it.
func authenticatingUe(t *testing.T) *context.RanUe {
	t.Helper()
	ranUe := relayingUe(t)
	ue := ranUe.AmfUe
	ue.TxLog = logger.GmmLog
	ue.State = map[models.AccessType]*fsm.State{
		models.ACCESSTYPE__3_GPP_ACCESS: fsm.NewState(context.Authentication),
	}
	av5gAka := models.NewAv5gAkaWithDefaults()
	av5gAka.SetRand("00112233445566778899aabbccddeeff")
	av5gAka.SetAutn("00112233445566778899aabbccddeeff")
	ue.AuthenticationCtx = models.NewUEAuthenticationCtxWithDefaults()
	ue.AuthenticationCtx.SetAuthType(models.AUTHTYPE__5_G_AKA)
	ue.AuthenticationCtx.SetVar5gAuthData(models.UEAuthenticationCtx5gAuthData{Av5gAka: av5gAka})
	return ranUe
}

// A second AUTHENTICATION REQUEST replaces the first, which must not be retransmitted any more.
func TestANewAuthenticationRequestStopsTheT3560ItReplaces(t *testing.T) {
	self := context.AMF_Self()
	original := self.T3560Cfg
	t.Cleanup(func() { self.T3560Cfg = original })
	const interval = 20 * time.Millisecond
	self.T3560Cfg = factory.TimerValue{Enable: true, ExpireTime: interval, MaxRetryTimes: 1000}

	ranUe := authenticatingUe(t)
	ue := ranUe.AmfUe
	SendAuthenticationRequest(ranUe)
	first := ue.T3560
	if first == nil {
		t.Fatal("T3560 was not started")
	}
	self.T3560Cfg = factory.TimerValue{Enable: true, ExpireTime: time.Hour}
	SendAuthenticationRequest(ranUe)
	if ue.T3560 == first {
		t.Fatal("T3560 was not replaced")
	}
	t.Cleanup(ue.T3560.Stop)

	time.Sleep(interval) // an expiry under way when the timer was stopped
	before := first.ExpireTimes()
	time.Sleep(10 * interval)
	if after := first.ExpireTimes(); after != before {
		t.Errorf("the replaced T3560 went on to expire %d more times", after-before)
	}
}

// The last expiry of a T3560 can be queued behind the messages that end its authentication and start
// another. It must not remove the UE, which is in Authentication again.
func TestAStaleT3560ExpiryLeavesALaterAuthenticationAlone(t *testing.T) {
	self := context.AMF_Self()
	original, config := self.T3560Cfg, factory.AmfConfig.Configuration
	t.Cleanup(func() { self.T3560Cfg, factory.AmfConfig.Configuration = original, config })
	noKafka := false
	factory.AmfConfig.Configuration = &factory.Configuration{KafkaInfo: factory.KafkaInfo{EnableKafka: &noKafka}}

	ranUe := authenticatingUe(t)
	ue := ranUe.AmfUe
	ue.SetEventChannel(t.Context())
	t.Cleanup(func() {
		if !ue.IsRemoved() {
			ue.Remove()
		}
	})

	var second *context.Timer
	ue.RunOnEventChannel(t.Context(), func() {
		// Queued now, so ahead of the expiry.
		ue.RunSerialized(func() {
			self.T3560Cfg = factory.TimerValue{Enable: true, ExpireTime: time.Hour}
			SendAuthenticationRequest(ranUe)
			second = ue.T3560
		})
		self.T3560Cfg = factory.TimerValue{Enable: true, ExpireTime: time.Millisecond}
		SendAuthenticationRequest(ranUe)
		time.Sleep(50 * time.Millisecond) // the first timer runs out behind the closure above
	})

	// Behind the expiry, and run only if it did not remove the UE.
	if !ue.RunOnEventChannel(t.Context(), func() {
		if ue.T3560 != second {
			t.Error("the first timer's expiry cleared the second timer")
		}
		second.Stop()
	}) {
		t.Error("the first timer's expiry removed the UE during its second authentication")
	}
}
