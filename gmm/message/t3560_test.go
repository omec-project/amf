// Copyright (C) 2026 Intel Corporation
// SPDX-License-Identifier: Apache-2.0

package message

import (
	"fmt"
	"testing"
	"time"

	"github.com/omec-project/amf/context"
	"github.com/omec-project/amf/factory"
	"github.com/omec-project/amf/logger"
	ngap_message "github.com/omec-project/amf/ngap/message"
	"github.com/omec-project/amf/protos/sdcoreAmfServer"
	"github.com/omec-project/nas/v2/nasMessage"
	"github.com/omec-project/nas/v2/nasType"
	"github.com/omec-project/openapi/v2/models"
	"github.com/omec-project/util/fsm"
)

// authenticatingUe returns the connection of a UE in Authentication, with a challenge to send it.
func authenticatingUe(t *testing.T) *context.RanUe {
	t.Helper()
	ranUe := relayingUe(t)
	ue := ranUe.AmfUe
	ue.TxLog = logger.GmmLog
	ue.NASLog = logger.NasLog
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
	first := ue.GetT3560(models.ACCESSTYPE__3_GPP_ACCESS)
	if first == nil {
		t.Fatal("T3560 was not started")
	}
	self.T3560Cfg = factory.TimerValue{Enable: true, ExpireTime: time.Hour}
	SendAuthenticationRequest(ranUe)
	if ue.GetT3560(models.ACCESSTYPE__3_GPP_ACCESS) == first {
		t.Fatal("T3560 was not replaced")
	}
	t.Cleanup(func() { ue.StopT3560(models.ACCESSTYPE__3_GPP_ACCESS) })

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
			second = ue.GetT3560(models.ACCESSTYPE__3_GPP_ACCESS)
		})
		self.T3560Cfg = factory.TimerValue{Enable: true, ExpireTime: time.Millisecond}
		SendAuthenticationRequest(ranUe)
		time.Sleep(50 * time.Millisecond) // the first timer runs out behind the closure above
	})

	// Behind the expiry, and run only if it did not remove the UE.
	if !ue.RunOnEventChannel(t.Context(), func() {
		if ue.GetT3560(models.ACCESSTYPE__3_GPP_ACCESS) != second {
			t.Error("the first timer's expiry cleared the second timer")
		}
		ue.StopT3560(models.ACCESSTYPE__3_GPP_ACCESS)
	}) {
		t.Error("the first timer's expiry removed the UE during its second authentication")
	}
}

// otherConnection returns a non-3GPP connection of ranUe's UE, in Authentication there too.
func otherConnection(ranUe *context.RanUe) *context.RanUe {
	ran := context.NewAmfRanDefault()
	ran.AnType = models.ACCESSTYPE_NON_3_GPP_ACCESS
	ran.Log = logger.NgapLog
	ranUe.AmfUe.State[models.ACCESSTYPE_NON_3_GPP_ACCESS] = fsm.NewState(context.Authentication)
	return &context.RanUe{AmfUe: ranUe.AmfUe, Ran: ran, AmfUeNgapId: 3, RanUeNgapId: 4, Log: logger.NgapLog}
}

// T3560 is one per access: a request over one access leaves the other's timer in place, and that
// timer's last expiry still ends the authentication it guards. But the last expiry of a timer replaced
// on its own access removes no UE, whatever the other access has started since.
func TestT3560IsOnePerAccess(t *testing.T) {
	const access, other = models.ACCESSTYPE__3_GPP_ACCESS, models.ACCESSTYPE_NON_3_GPP_ACCESS
	for _, replaced := range []bool{false, true} {
		t.Run(fmt.Sprintf("replaced=%t", replaced), func(t *testing.T) {
			self := context.AMF_Self()
			original, config := self.T3560Cfg, factory.AmfConfig.Configuration
			t.Cleanup(func() { self.T3560Cfg, factory.AmfConfig.Configuration = original, config })
			noKafka := false
			factory.AmfConfig.Configuration = &factory.Configuration{KafkaInfo: factory.KafkaInfo{EnableKafka: &noKafka}}

			ranUe := authenticatingUe(t)
			ue := ranUe.AmfUe
			otherRanUe := otherConnection(ranUe)
			ue.SetEventChannel(t.Context())
			t.Cleanup(func() {
				ue.StopT3560(access)
				ue.StopT3560(other)
				if !ue.IsRemoved() {
					ue.Remove()
				}
			})

			ue.RunOnEventChannel(t.Context(), func() {
				self.T3560Cfg = factory.TimerValue{Enable: true, ExpireTime: time.Millisecond}
				SendAuthenticationRequest(ranUe)
				first := ue.GetT3560(access)
				time.Sleep(50 * time.Millisecond) // it runs out, and its last expiry waits for this handler
				self.T3560Cfg = factory.TimerValue{Enable: true, ExpireTime: time.Hour}
				if replaced {
					SendAuthenticationRequest(ranUe)
				}
				SendAuthenticationRequest(otherRanUe)
				if !replaced && ue.GetT3560(access) != first {
					t.Error("a request over the other access took this access's T3560")
				}
			})

			// Behind the expiry, and run only if it did not remove the UE.
			if kept := ue.RunOnEventChannel(t.Context(), func() {}); kept != replaced {
				t.Errorf("UE kept = %t, want %t", kept, replaced)
			}
		})
	}
}

// An expiry can be under way when its timer is stopped. The message must not then be sent again.
func TestAnExpiryUnderWayDoesNotRetransmitForAStoppedTimer(t *testing.T) {
	const access = models.ACCESSTYPE__3_GPP_ACCESS
	self := context.AMF_Self()
	for _, c := range []struct {
		name  string
		cfg   *factory.TimerValue
		start func(*context.RanUe)
		stop  func(*context.AmfUe)
	}{
		{"T3560", &self.T3560Cfg, SendAuthenticationRequest, func(ue *context.AmfUe) { ue.StopT3560(access) }},
		{
			"T3560 of a Security Mode Command", &self.T3560Cfg,
			func(ue *context.RanUe) { SendSecurityModeCommand(ue, access, false, "") },
			func(ue *context.AmfUe) { ue.StopT3560(access) },
		},
		{
			"T3522", &self.T3522Cfg,
			func(ue *context.RanUe) { SendDeregistrationRequest(ue, nasMessage.AccessType3GPP, true, 0) },
			func(ue *context.AmfUe) { ue.T3522.Stop(); ue.T3522 = nil },
		},
		{
			"T3565 of a Notification", &self.T3565Cfg,
			func(ue *context.RanUe) { SendNotification(ue, []byte{0x7e}) },
			func(ue *context.AmfUe) { ue.T3565.Stop(); ue.T3565 = nil },
		},
		{
			"T3513 of a Paging", &self.T3513Cfg,
			func(ue *context.RanUe) { ngap_message.SendPaging(ue.AmfUe, []byte{0x00}) },
			func(ue *context.AmfUe) { ue.T3513.Stop(); ue.T3513 = nil },
		},
	} {
		for _, stopped := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s stopped=%t", c.name, stopped), func(t *testing.T) {
				original, sctpLb := *c.cfg, self.EnableSctpLb
				t.Cleanup(func() { *c.cfg, self.EnableSctpLb = original, sctpLb })
				self.EnableSctpLb = true // so that what is sent can be counted
				*c.cfg = factory.TimerValue{Enable: true, ExpireTime: 100 * time.Millisecond, MaxRetryTimes: 1000}

				ranUe := authenticatingUe(t)
				ue := ranUe.AmfUe
				ue.UESecurityCapability = nasType.UESecurityCapability{Len: 2, Buffer: []uint8{0, 0}}
				tai := *models.NewTai(*models.NewPlmnId("208", "93"), "000001")
				ue.RegistrationArea = map[models.AccessType][]models.Tai{access: {tai}}
				sent := make(chan *sdcoreAmfServer.AmfMessage, 100)
				ranUe.Ran.Amf2RanMsgChan = sent
				ranUe.Ran.SupportedTAList = []context.SupportedTAI{{Tai: tai}}
				self.AmfRanPool.Store(t.Name(), ranUe.Ran)
				t.Cleanup(func() { self.AmfRanPool.Delete(t.Name()) })
				ue.SetEventChannel(t.Context())
				t.Cleanup(ue.Remove)

				var before int
				ue.RunOnEventChannel(t.Context(), func() {
					c.start(ranUe)
					time.Sleep(150 * time.Millisecond) // one expiry, which waits for this handler
					before = len(sent)
					if stopped {
						c.stop(ue)
					}
				})
				ue.RunOnEventChannel(t.Context(), func() { // behind the expiry
					if retransmitted := len(sent) > before; retransmitted == stopped {
						t.Errorf("retransmitted = %t with the timer stopped = %t", retransmitted, stopped)
					}
					if !stopped {
						c.stop(ue)
					}
				})
			})
		}
	}
}

// A UE context release drops the association of a RanUe with its UE from another goroutine, so a
// retransmission must not read that association without its lock. Run under -race.
func TestARetransmissionToleratesARelease(t *testing.T) {
	const access = models.ACCESSTYPE__3_GPP_ACCESS
	self := context.AMF_Self()
	original := self.T3560Cfg
	t.Cleanup(func() { self.T3560Cfg = original })
	self.T3560Cfg = factory.TimerValue{Enable: true, ExpireTime: time.Millisecond, MaxRetryTimes: 100000}

	ranUe := authenticatingUe(t)
	ue := ranUe.AmfUe
	ue.SetEventChannel(t.Context())
	t.Cleanup(ue.Remove)
	ue.RunOnEventChannel(t.Context(), func() { SendAuthenticationRequest(ranUe) })

	for deadline := time.Now().Add(100 * time.Millisecond); time.Now().Before(deadline); {
		ranUe.DetachAmfUe()
		ranUe.SetAmfUe(ue)
	}
	ue.RunOnEventChannel(t.Context(), func() { ue.StopT3560(access) })
}

// Once the connection belongs to another UE context, or to none, a message to the UE it was started
// for is not sent over it again.
func TestNoRetransmissionOverAConnectionTheUEHasLost(t *testing.T) {
	const access = models.ACCESSTYPE__3_GPP_ACCESS
	self := context.AMF_Self()
	original, sctpLb := self.T3560Cfg, self.EnableSctpLb
	t.Cleanup(func() { self.T3560Cfg, self.EnableSctpLb = original, sctpLb })
	self.EnableSctpLb = true // so that what is sent can be counted
	self.T3560Cfg = factory.TimerValue{Enable: true, ExpireTime: 10 * time.Millisecond, MaxRetryTimes: 100000}

	for name, holder := range map[string]*context.AmfUe{"released": nil, "given to another UE": authenticatingUe(t).AmfUe} {
		t.Run(name, func(t *testing.T) {
			ranUe := authenticatingUe(t)
			ue := ranUe.AmfUe
			sent := make(chan *sdcoreAmfServer.AmfMessage, 100)
			ranUe.Ran.Amf2RanMsgChan = sent
			ue.SetEventChannel(t.Context())
			t.Cleanup(ue.Remove)

			var before int
			ue.RunOnEventChannel(t.Context(), func() {
				SendAuthenticationRequest(ranUe)
				before = len(sent)
				ranUe.SetAmfUe(holder)
			})
			time.Sleep(100 * time.Millisecond)
			ue.RunOnEventChannel(t.Context(), func() {
				if after := len(sent); after != before {
					t.Errorf("sent %d more times over a connection the UE no longer has", after-before)
				}
				ue.StopT3560(access)
			})
		})
	}
}
