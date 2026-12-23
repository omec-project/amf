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
