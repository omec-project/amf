// Copyright (C) 2026 Intel Corporation
// SPDX-License-Identifier: Apache-2.0

package message

import (
	"sync"
	"testing"

	"github.com/omec-project/amf/context"
	"github.com/omec-project/nas/v2/nasMessage"
)

// A UE context release drops the association of a RanUe with its UE from another goroutine, so a
// sender must read it once, through GetAmfUe. Read directly, it is a data race, and a second read can
// find the nil that the first one ruled out. Run under -race.
func TestSendersTolerateARelease(t *testing.T) {
	for name, send := range map[string]func(*context.RanUe){
		"Identity Request": func(ue *context.RanUe) {
			SendIdentityRequest(ue, nasMessage.MobileIdentity5GSTypeSuci)
		},
		"Authentication Reject": func(ue *context.RanUe) { SendAuthenticationReject(ue, "") },
		"Authentication Result": func(ue *context.RanUe) { SendAuthenticationResult(ue, true, "") },
		"Service Reject": func(ue *context.RanUe) {
			SendServiceReject(ue, nil, nasMessage.Cause5GMMCongestion)
		},
		"Registration Reject": func(ue *context.RanUe) {
			SendRegistrationReject(ue, nasMessage.Cause5GMMCongestion, "")
		},
		"Deregistration Accept": SendDeregistrationAccept,
	} {
		t.Run(name, func(t *testing.T) {
			ranUe := relayingUe(t)
			ue := ranUe.GetAmfUe()

			var wg sync.WaitGroup
			wg.Go(func() {
				for range 200 {
					ranUe.DetachAmfUe()
					ranUe.SetAmfUe(ue)
				}
			})
			wg.Go(func() {
				for range 20 {
					send(ranUe)
				}
			})
			wg.Wait()
		})
	}
}
