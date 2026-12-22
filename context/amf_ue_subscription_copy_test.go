// Copyright (C) 2026 Intel Corporation
// SPDX-License-Identifier: Apache-2.0

package context

import (
	"testing"

	"github.com/omec-project/openapi/v2/models"
)

func snssaiWithSd(sst int32, sd string) models.Snssai {
	snssai := models.NewSnssai(sst)
	snssai.SetSd(sd)
	return *snssai
}

// An exact match later in the list wins over an SST-only match earlier in it, and the
// requested S-NSSAI is left as it was.
func TestInSubscribedNssaiPrefersExactMatch(t *testing.T) {
	ue := &AmfUe{SubscribedNssai: []models.SubscribedSnssai{
		*models.NewSubscribedSnssai(snssaiWithSd(1, "010203")),
		*models.NewSubscribedSnssai(snssaiWithSd(1, "112233")),
	}}
	target := snssaiWithSd(1, "112233")

	if !ue.InSubscribedNssai(&target) {
		t.Fatal("InSubscribedNssai = false, want true for a subscribed S-NSSAI")
	}
	if got := target.GetSd(); got != "112233" {
		t.Errorf("target SD = %q, want it unchanged as 112233", got)
	}
}

// With no exact match, the first subscribed S-NSSAI with the same SST is taken and its SD
// is copied into the target rather than shared with the subscription.
func TestInSubscribedNssaiFallsBackToSst(t *testing.T) {
	ue := &AmfUe{SubscribedNssai: []models.SubscribedSnssai{
		*models.NewSubscribedSnssai(snssaiWithSd(2, "aaaaaa")),
		*models.NewSubscribedSnssai(snssaiWithSd(1, "010203")),
	}}
	target := snssaiWithSd(1, "ffffff")

	if !ue.InSubscribedNssai(&target) {
		t.Fatal("InSubscribedNssai = false, want true on an SST match")
	}
	if got := target.GetSd(); got != "010203" {
		t.Fatalf("target SD = %q, want the subscribed 010203", got)
	}
	// Write through the target's pointer: it must not be the subscription's.
	if sd, ok := target.GetSdOk(); ok {
		*sd = "000000"
	}
	subscribed := ue.SubscribedNssai[1].GetSubscribedSnssai()
	if got := subscribed.GetSd(); got != "010203" {
		t.Errorf("subscribed SD = %q after changing the target: the two share a pointer", got)
	}
}

func TestInSubscribedNssaiNoMatch(t *testing.T) {
	ue := &AmfUe{SubscribedNssai: []models.SubscribedSnssai{
		*models.NewSubscribedSnssai(snssaiWithSd(1, "010203")),
	}}
	target := snssaiWithSd(2, "010203")

	if ue.InSubscribedNssai(&target) {
		t.Error("InSubscribedNssai = true, want false for a different SST")
	}
	if ue.InSubscribedNssai(nil) {
		t.Error("InSubscribedNssai(nil) = true, want false")
	}
}

// A transferred UE context's subscribed UE-AMBR (TS 29.518 clause 6.1.6.2.25) is stored on a
// UE that has none yet, instead of an empty AMBR.
func TestCopyDataFromUeContextModelCopiesSubUeAmbr(t *testing.T) {
	ueContext := models.NewUeContext()
	ueContext.SetSubUeAmbr(*models.NewAmbr("1 Gbps", "2 Gbps"))

	for name, ue := range map[string]*AmfUe{
		"no subscription data": {},
		"existing AMBR": {AccessAndMobilitySubscriptionData: func() *models.AccessAndMobilitySubscriptionData {
			data := models.NewAccessAndMobilitySubscriptionData()
			data.SetSubscribedUeAmbr(*models.NewAmbr("10 Mbps", "20 Mbps"))
			return data
		}()},
	} {
		t.Run(name, func(t *testing.T) {
			ue.CopyDataFromUeContextModel(*ueContext)

			ambr, ok := ue.AccessAndMobilitySubscriptionData.GetSubscribedUeAmbrOk()
			if !ok {
				t.Fatal("no subscribed UE-AMBR after the copy")
			}
			if ambr.GetUplink() != "1 Gbps" || ambr.GetDownlink() != "2 Gbps" {
				t.Errorf("UE-AMBR = %s/%s, want 1 Gbps/2 Gbps", ambr.GetUplink(), ambr.GetDownlink())
			}
		})
	}
}
