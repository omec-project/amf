// SPDX-FileCopyrightText: 2026 Forsway Scandinavia AB
// SPDX-License-Identifier: Apache-2.0

package gmm

import (
	"bytes"
	ctxt "context"
	"testing"

	"github.com/omec-project/amf/context"
	"github.com/omec-project/nas/v2/nasMessage"
	"github.com/omec-project/openapi/v2/models"
	"go.uber.org/zap"
)

// A null-scheme SUCI of PLMN 262-01, as the UE sends it in the 5GS mobile identity.
var testSuciContents = []byte{0x01, 0x62, 0xf2, 0x10, 0x10, 0x32, 0x01, 0x1B, 0xDE, 0xAD, 0xBE, 0xEF}

// The interception records carry the SUCI the procedure used (TS 33.128 table 6.2.2.2.2-1: "SUCI
// used in the registration, if available"), which only the handlers that read the mobile
// identity can keep: a
// registration and an identity response that carried a SUCI keep its octets, and a
// registration by another identity clears them, so its records name no SUCI it did not use.
// The records' own tests set the octets themselves, so only these see a handler that stopped.
func TestTheHandlersKeepTheSUCIAProcedureUsed(t *testing.T) {
	registerWith := func(ue *context.AmfUe, identity []byte) {
		t.Helper()
		request := nasMessage.NewRegistrationRequest(0)
		request.SetRegistrationType5GS(nasMessage.RegistrationType5GSInitialRegistration)
		request.MobileIdentity5GS.SetLen(uint16(len(identity)))
		request.MobileIdentity5GS.Buffer = identity
		// What follows the identity needs a configured AMF; only what the identity left is
		// asserted.
		if err := HandleRegistrationRequest(ctxt.Background(), ue, models.ACCESSTYPE__3_GPP_ACCESS, 0, request); err != nil {
			t.Logf("HandleRegistrationRequest: %v", err)
		}
	}
	newUE := func() *context.AmfUe {
		return &context.AmfUe{
			GmmLog: zap.NewNop().Sugar(),
			RanUe:  map[models.AccessType]*context.RanUe{models.ACCESSTYPE__3_GPP_ACCESS: {}},
			OnGoing: map[models.AccessType]*context.OnGoingProcedureWithPrio{
				models.ACCESSTYPE__3_GPP_ACCESS: {},
			},
		}
	}

	t.Run("a registration by SUCI", func(t *testing.T) {
		ue := newUE()
		registerWith(ue, testSuciContents)
		if got := ue.IdentitySnapshot().SuciRaw; !bytes.Equal(got, testSuciContents) {
			t.Errorf("the UE holds the SUCI octets %x, want %x", got, testSuciContents)
		}
	})

	t.Run("a registration by 5G-GUTI after one by SUCI", func(t *testing.T) {
		ue := newUE()
		ue.SetSuciRaw(testSuciContents)
		guti := []byte{0xf2, 0x62, 0xf2, 0x10, 0x01, 0x02, 0x03, 0x00, 0x00, 0x00, 0x2a}
		registerWith(ue, guti)
		if got := ue.IdentitySnapshot().SuciRaw; len(got) != 0 {
			t.Errorf("the UE still holds the SUCI octets %x of a registration this one did not use", got)
		}
	})

	t.Run("an identity response carrying a SUCI", func(t *testing.T) {
		ue := newUE()
		response := nasMessage.NewIdentityResponse(0)
		response.SetLen(uint16(len(testSuciContents)))
		response.Buffer = testSuciContents
		if err := HandleIdentityResponse(ue, response); err != nil {
			t.Logf("HandleIdentityResponse: %v", err)
		}
		if got := ue.IdentitySnapshot().SuciRaw; !bytes.Equal(got, testSuciContents) {
			t.Errorf("the UE holds the SUCI octets %x, want %x", got, testSuciContents)
		}
	})
}
