// Copyright (C) 2026 Intel Corporation
// SPDX-License-Identifier: Apache-2.0

package producer

import (
	"testing"
	"time"

	"github.com/omec-project/amf/context"
	"github.com/omec-project/openapi/v2/models"
)

// A policy update for an idle UE pages it, which starts T3513. The UE's messages stop that timer on
// its event channel, so the paging must wait its turn there.
func TestAPolicyUpdatePagesTheUeOnItsEventChannel(t *testing.T) {
	const access = models.ACCESSTYPE__3_GPP_ACCESS
	self := context.AMF_Self()
	originalCfg := self.T3513Cfg
	t.Cleanup(func() { self.T3513Cfg = originalCfg })
	self.T3513Cfg.Enable = true
	self.T3513Cfg.ExpireTime = time.Hour

	ue := resultUe(t, "imsi-208930100009961")
	ue.Guti = "20893cafe0000000001"
	ue.RegistrationArea[access] = []models.Tai{*models.NewTai(*models.NewPlmnId("208", "93"), "000001")}
	ue.AmPolicyAssociation = &models.PolicyAssociation{}
	ue.PolicyAssociationId = "policy-9961"

	paging := func() bool { return ue.GetOnGoing(access).Procedure == context.OnGoingProcedurePaging }
	if !ue.RunOnEventChannel(t.Context(), func() {
		if problem := AmPolicyControlUpdateNotifyUpdateProcedure(ue.PolicyAssociationId, models.PolicyUpdate{}); problem != nil {
			t.Errorf("the policy update was refused: %+v", problem)
		}
		time.Sleep(50 * time.Millisecond) // long enough for a goroutine of its own to have paged
		if paging() {
			t.Error("the UE was paged while its event channel was busy")
		}
	}) {
		t.Fatal("the policy update did not run")
	}

	deadline := time.Now().Add(5 * time.Second)
	for paged := false; !paged; {
		if time.Now().After(deadline) {
			t.Fatal("the UE was never paged")
		}
		ue.RunOnEventChannel(t.Context(), func() {
			if paged = paging() && ue.T3513 != nil; paged {
				ue.T3513.Stop()
				ue.T3513 = nil
			}
		})
	}
}

// A policy update can find the UE already being paged for another message. If its own paging cannot be
// built, that paging goes on, with its priority and with the T3513 that reports the message as failed in
// the end. If there was none, none is recorded.
func TestAPolicyUpdateThatCannotPageLeavesAnEarlierPagingAlone(t *testing.T) {
	const access = models.ACCESSTYPE__3_GPP_ACCESS
	for name, earlier := range map[string]context.OnGoingProcedureWithPrio{
		"paging":    {Procedure: context.OnGoingProcedurePaging, Ppi: 5},
		"no paging": {Procedure: context.OnGoingProcedureNothing},
	} {
		t.Run(name, func(t *testing.T) {
			ue := resultUe(t, "imsi-208930100009962")
			ue.Guti = "20893cafe0000000001"
			ue.RegistrationArea[access] = nil // so that BuildPaging fails
			ue.AmPolicyAssociation = &models.PolicyAssociation{}
			ue.PolicyAssociationId = "policy-9962"
			ue.SetOnGoing(access, &earlier)
			var t3513 *context.Timer
			if earlier.Procedure == context.OnGoingProcedurePaging {
				t3513 = context.NewTimer(time.Hour, 0, func(int32) {}, func() {})
				t.Cleanup(t3513.Stop)
				ue.T3513 = t3513
			}

			if problem := AmPolicyControlUpdateNotifyUpdateProcedure(ue.PolicyAssociationId, models.PolicyUpdate{}); problem != nil {
				t.Fatalf("the policy update was refused: %+v", problem)
			}

			deadline := time.Now().Add(5 * time.Second)
			for handled := false; !handled; {
				if time.Now().After(deadline) {
					t.Fatal("the policy update never tried to reach the UE")
				}
				ue.RunOnEventChannel(t.Context(), func() {
					if handled = ue.ConfigurationUpdateMessage != nil; !handled {
						return
					}
					if got := ue.GetOnGoing(access); got != earlier {
						t.Errorf("ongoing procedure = %+v, want %+v", got, earlier)
					}
					if ue.T3513 != t3513 {
						t.Error("the earlier paging's T3513 was replaced or cleared")
					}
				})
			}
		})
	}
}
