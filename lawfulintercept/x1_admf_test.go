// SPDX-FileCopyrightText: 2026 Forsway Scandinavia AB
// SPDX-License-Identifier: Apache-2.0

package lawfulintercept

import (
	"strings"
	"testing"

	"github.com/omec-project/util/li/store"
)

// admfTestDID is the destination the activation fixture names.
const admfTestDID = "7d1c2f60-8a4e-4a1e-9f3b-2c5d6e7f8091"

// The configured admfId is the only authorisation of an X1 request: a certificate from the LI CA
// authenticates its holder, but only the responsible ADMF may task this element. A request from
// another holder of an LI CA certificate, naming itself as the ADMF it is, is refused with 1040
// (TS 103 221-1 table 6.7-3, "Unexpected ADMF Identifier") and tasks nothing. The same request
// from the configured ADMF is the control: it is the identifier that is refused, not the request.
func TestOnlyTheConfiguredADMFCanTaskTheAMF(t *testing.T) {
	const otherADMF = "admf-2"
	own := activateWithTargets(supiTarget)
	ownID := "<ns1:admfIdentifier>" + testADMFID + "</ns1:admfIdentifier>"
	if !strings.Contains(own, ownID) {
		t.Fatal("the fixture no longer names the configured ADMF where this test replaces it")
	}
	other := strings.Replace(own, ownID, "<ns1:admfIdentifier>"+otherADMF+"</ns1:admfIdentifier>", 1)

	for _, tc := range []struct {
		name      string
		admf      string
		request   string
		wantHeld  bool
		wantError int
	}{
		{"the configured ADMF", testADMFID, own, true, 0},
		{"another holder of an LI CA certificate", otherADMF, other, false, 1040},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st := store.New()
			srv := newX1Server(st, Config{
				NEID: testNEID, AdmfID: testADMFID,
				Destinations: []Destination{{
					DID: admfTestDID, DeliveryType: testX2Only, Address: testX2Addr,
				}},
			}, &subsystem{store: st})
			resp, err := srv.Process([]byte(tc.request), admfCert(t, tc.admf))
			if err != nil {
				t.Fatalf("Process: %v", err)
			}
			if len(resp.Messages) != 1 {
				t.Fatalf("got %d response messages, want 1", len(resp.Messages))
			}
			if _, held := st.Get(taskXID); held != tc.wantHeld {
				t.Errorf("the task is held = %v, want %v", held, tc.wantHeld)
			}
			code := 0
			if e := resp.Messages[0].ErrorInformation; e != nil {
				code = e.ErrorCode
			}
			if code != tc.wantError {
				t.Errorf("answered with error %d, want %d", code, tc.wantError)
			}
		})
	}
}
