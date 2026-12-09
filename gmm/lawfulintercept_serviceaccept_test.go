// SPDX-FileCopyrightText: 2026 Forsway Scandinavia AB
// SPDX-License-Identifier: Apache-2.0

package gmm

import "testing"

// TS 33.128 clause 6.2.2.2.5 generates AMFUEServiceAccept when the AMF sends a SERVICE ACCEPT.
// sendServiceAccept sends one on three branches: inside the INITIAL CONTEXT SETUP REQUEST,
// inside a PDU SESSION RESOURCE SETUP REQUEST, and as a DOWNLINK NAS TRANSPORT through
// gmm_message.SendServiceAccept, which reports it itself because only it sees a build failure.
// Each report follows its send. Structural, because sending needs a RAN connection and a
// security context; it fails on a branch that stopped reporting.
func TestEveryServiceAcceptIsReported(t *testing.T) {
	reportsAfter := func(calls []string, sends ...string) map[string]bool {
		reported := map[string]bool{}
		for i, c := range calls {
			for _, s := range sends {
				if c != s {
					continue
				}
				for _, later := range calls[i+1:] {
					if later == "lawfulintercept.ReportServiceAccept" {
						reported[s] = true
						break
					}
					if later == s {
						break
					}
				}
			}
		}
		return reported
	}

	branches := calledIn(t, "handler.go", "sendServiceAccept")
	reported := reportsAfter(branches,
		"ngap_message.SendInitialContextSetupRequest", "ngap_message.SendPDUSessionResourceSetupRequest")
	n := 0
	for _, c := range branches {
		if c == "lawfulintercept.ReportServiceAccept" {
			n++
		}
	}
	if n != 2 {
		t.Errorf("sendServiceAccept reports %d service accepts, want one on each of its two "+
			"branches that send the accept themselves", n)
	}
	if !reported["ngap_message.SendPDUSessionResourceSetupRequest"] {
		t.Error("the accept sent in a PDU SESSION RESOURCE SETUP REQUEST is not reported after it")
	}
	if !reported["ngap_message.SendInitialContextSetupRequest"] {
		t.Error("the accept sent in an INITIAL CONTEXT SETUP REQUEST is not reported after it")
	}
	if indexOf(branches, "gmm_message.SendServiceAccept") < 0 {
		t.Error("sendServiceAccept no longer sends its third branch through gmm_message.SendServiceAccept, " +
			"which is where that branch is reported")
	}

	downlink := calledIn(t, "message/send.go", "SendServiceAccept")
	if !reportsAfter(downlink, "ngap_message.SendDownlinkNasTransport")["ngap_message.SendDownlinkNasTransport"] {
		t.Error("gmm_message.SendServiceAccept does not report the accept after sending it")
	}
}
