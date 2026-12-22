// Copyright (C) 2026 Intel Corporation
// SPDX-License-Identifier: Apache-2.0

package gmm

import (
	ctxt "context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/omec-project/amf/context"
	"github.com/omec-project/amf/factory"
	ngaputil "github.com/omec-project/amf/ngap/util"
	"github.com/omec-project/ngap/v2/ngapType"
	"github.com/omec-project/openapi/v2/models"
)

// serveOneGuami gives the AMF the GUAMI a new context's 5G-GUTI is made from.
func serveOneGuami(t *testing.T) {
	t.Helper()

	self := context.AMF_Self()
	original := self.ServedGuamiList
	t.Cleanup(func() { self.ServedGuamiList = original })
	self.ServedGuamiList = []models.Guami{*models.NewGuami(*models.NewPlmnIdNid("001", "01"), "cafe00")}
}

// An initial registration that replaces a context the network is deregistering aborts that
// deregistration and deletes the PDU sessions of the access before it is accepted (TS 24.501
// clause 5.5.2.3.5 case d)). A deregistration of the other access, and a context that is not
// being deregistered, are left alone.
func TestAnInitialRegistrationAbortsTheDeregistrationItReplaces(t *testing.T) {
	const (
		access = models.ACCESSTYPE__3_GPP_ACCESS
		other  = models.ACCESSTYPE_NON_3_GPP_ACCESS
	)
	for _, c := range []struct {
		name          string
		deregistering models.AccessType // empty: none
		wantAborted   bool
	}{
		{"deregistering this access", access, true},
		{"deregistering the other access", other, false},
		{"not deregistering", "", false},
	} {
		t.Run(c.name, func(t *testing.T) {
			disableKafkaForRelayTest(t)
			serveOneGuami(t)
			stubRegistrationUpToPolicy(t)
			dereg, deasso := observeDeregistrations(t)

			self := context.AMF_Self()
			t3522, taiLists := self.T3522Cfg, self.SupportTaiLists
			policy, accept := amPolicyControlCreateForRegistration, sendRegistrationAcceptForRegistration
			t.Cleanup(func() {
				self.T3522Cfg, self.SupportTaiLists = t3522, taiLists
				amPolicyControlCreateForRegistration, sendRegistrationAcceptForRegistration = policy, accept
			})
			// Long enough never to expire here: only the abort can remove the old context.
			self.T3522Cfg = factory.TimerValue{Enable: true, ExpireTime: time.Hour, MaxRetryTimes: 1}
			self.SupportTaiLists = []models.Tai{*models.NewTai(*models.NewPlmnId("001", "01"), "1")}
			amPolicyControlCreateForRegistration = func(
				ctxt.Context, *context.AmfUe, models.AccessType,
			) (*models.ProblemDetails, error) {
				return nil, nil
			}

			// The SMF refuses the first release, so the deregistration leaves the session.
			var releases atomic.Int32
			smf := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				if releases.Add(1) == 1 {
					w.WriteHeader(http.StatusServiceUnavailable)
					return
				}
				w.WriteHeader(http.StatusNoContent)
			}))
			t.Cleanup(smf.Close)

			current := rejectTestUe()
			supi := current.GetSupi()
			old := self.NewAmfUe(supi)
			t.Cleanup(func() {
				self.UePool.Delete(supi)
				if !old.IsRemoved() {
					old.Remove()
				}
			})
			ran := context.NewAmfRanDefault()
			ran.AnType = access
			if c.deregistering != "" {
				ran.AnType = c.deregistering
			}
			ran.Conn = &ngaputil.TestConn{}
			ranUe, err := ran.NewRanUe(1)
			if err != nil {
				t.Fatalf("NewRanUe: %v", err)
			}
			old.State[ran.AnType].Set(context.Registered)
			old.AttachRanUe(ranUe)
			session := context.NewSmContext(1)
			session.SetAccessType(ran.AnType)
			session.SetSmfUri(smf.URL)
			session.SetSmContextRef("old")
			old.StoreSmContext(1, session)
			old.SetEventChannel(t.Context())

			if c.deregistering != "" {
				if !old.RunOnEventChannel(t.Context(), func() {
					if err := NetworkInitiatedDeregistrationProcedure(t.Context(), old, c.deregistering); err == nil {
						t.Error("the first release succeeded, want it refused")
					}
					old.State[c.deregistering].Set(context.DeregistrationInitiated)
				}) {
					t.Fatal("the deregistration did not run")
				}
				if old.T3522 == nil {
					t.Fatal("the deregistration did not start T3522")
				}
				timer := old.T3522
				t.Cleanup(func() {
					if old.T3522 != nil {
						timer.Stop()
					}
				})
			}
			releasesBefore := releases.Load()

			accepted := false
			sendRegistrationAcceptForRegistration = func(
				*context.AmfUe, models.AccessType, *[16]bool, *[16]bool, []uint8, []uint8,
				*ngapType.PDUSessionResourceSetupListCxtReq,
			) {
				accepted = true
				if got := old.IsRemoved(); got != c.wantAborted {
					t.Errorf("at the accept, old context removed = %t, want %t", got, c.wantAborted)
				}
				if got := releases.Load() > releasesBefore; got != c.wantAborted {
					t.Errorf("at the accept, old PDU session released = %t, want %t", got, c.wantAborted)
				}
			}
			if err := HandleInitialRegistration(t.Context(), current, access); err != nil {
				t.Fatalf("HandleInitialRegistration: %v", err)
			}
			if !accepted {
				t.Fatal("the registration was not accepted")
			}

			if found, _ := self.AmfUeFindBySupiLocal(supi); found != current {
				t.Errorf("the pool holds %p, want the new context %p", found, current)
			}
			if !c.wantAborted {
				if len(*dereg) != 0 || len(*deasso) != 0 {
					t.Errorf("reported %v and %v for a context left alone", *dereg, *deasso)
				}
				return
			}
			if old.T3522 != nil {
				t.Error("T3522 is still running")
			}
			if !old.State[access].Is(context.Deregistered) {
				t.Errorf("the old context is %v, want Deregistered", old.State[access].Current())
			}
			if len(*dereg) != 1 || !(*dereg)[0].networkInitiated || len(*deasso) != 1 {
				t.Errorf("reported deregistrations %v and deassociations %v, want one of each", *dereg, *deasso)
			}
		})
	}
}

// A replaced context that is busy holds the registration up for no longer than the wait allows.
func TestAReplacedContextDoesNotHoldARegistrationPastItsContext(t *testing.T) {
	serveOneGuami(t)
	old := context.AMF_Self().NewAmfUe("")
	old.SetEventChannel(t.Context())
	busy := make(chan struct{})
	old.RunSerialized(func() { <-busy })
	t.Cleanup(func() {
		close(busy)
		old.Remove()
	})

	ctx, cancel := ctxt.WithTimeout(t.Context(), 20*time.Millisecond)
	defer cancel()
	done := make(chan struct{})
	go func() {
		abortReplacedDeregistration(ctx, old, models.ACCESSTYPE__3_GPP_ACCESS)
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the registration is still waiting for the replaced context")
	}
}
