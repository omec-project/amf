// Copyright (C) 2026 Intel Corporation
// SPDX-License-Identifier: Apache-2.0

package producer

import (
	"testing"

	"github.com/omec-project/amf/context"
	"github.com/omec-project/openapi/v2/models"
)

// The modify used to store a *SubscriptionDataAmf while every reader asserts the value
// type, so the next lookup or status notification panicked.
func TestAMFStatusSubscribeModifyKeepsSubscriptionReadable(t *testing.T) {
	amfSelf := context.AMF_Self()
	original := models.NewSubscriptionDataAmf("http://nf.example/status")
	original.SetGuamiList([]models.Guami{*models.NewGuami(*models.NewPlmnIdNid("208", "93"), "cafe00")})
	subscriptionID := amfSelf.NewAMFStatusSubscription(*original)
	t.Cleanup(func() { amfSelf.AMFStatusSubscriptions.Delete(subscriptionID) })

	update := models.NewSubscriptionDataAmf("http://nf.example/status2")
	update.SetGuamiList([]models.Guami{*models.NewGuami(*models.NewPlmnIdNid("208", "93"), "cafe01")})

	if _, problem := AMFStatusChangeSubscribeModifyProcedure(subscriptionID, *update); problem != nil {
		t.Fatalf("modify failed: %s", problem.GetDetail())
	}

	stored, ok := amfSelf.FindAMFStatusSubscription(subscriptionID)
	if !ok {
		t.Fatal("subscription not found after the modify")
	}
	if got := stored.GetAmfStatusUri(); got != "http://nf.example/status2" {
		t.Errorf("AmfStatusUri = %q, want the updated URI", got)
	}
	guamis := stored.GetGuamiList()
	if len(guamis) != 1 || guamis[0].GetAmfId() != "cafe01" {
		t.Errorf("GuamiList = %+v, want only the updated GUAMI", guamis)
	}
	if originalGuamis := original.GetGuamiList(); originalGuamis[0].GetAmfId() != "cafe00" {
		t.Errorf("the original list was overwritten in place: %+v", originalGuamis)
	}
}
