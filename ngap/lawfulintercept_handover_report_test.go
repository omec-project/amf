// SPDX-FileCopyrightText: 2026 Forsway Scandinavia AB
// SPDX-License-Identifier: Apache-2.0

package ngap

import (
	"testing"

	"github.com/omec-project/amf/context"
	"github.com/omec-project/amf/lawfulintercept"
	"github.com/omec-project/ngap/v2/ngapType"
)

// An N2 handover yields both records TS 33.128 asks for, each once and from the same handover:
// AMFRANHandoverRequest on the HANDOVER REQUEST ACKNOWLEDGE (clause 6.2.2.2.9.3) and
// AMFRANHandoverCommand on the HANDOVER COMMAND (clause 6.2.2.2.9.2). The acknowledge handler
// raises them after it sends the command. Only the mappers behind the records were tested, so a
// handover that reported nothing passed.
func TestAHandoverReportsTheRequestAndTheCommand(t *testing.T) {
	var requests, commands []lawfulintercept.Handover
	restoreRequest, restoreCommand := reportHandoverRequest, reportHandoverCommand
	reportHandoverRequest = func(h lawfulintercept.Handover) { requests = append(requests, h) }
	reportHandoverCommand = func(h lawfulintercept.Handover) { commands = append(commands, h) }
	t.Cleanup(func() { reportHandoverRequest, reportHandoverCommand = restoreRequest, restoreCommand })

	_, sourceUe, amfUe := newReleasingUe(t, "imsi-208930100009990", context.UeContextN2NormalRelease, 990)
	_, targetUe, _ := newReleasingUe(t, "imsi-208930100009991", context.UeContextN2NormalRelease, 991)

	reportHandover(sourceUe, targetUe, []byte{0x01}, ngapType.PDUSessionResourceHandoverList{})

	if len(requests) != 1 || len(commands) != 1 {
		t.Fatalf("a handover reported %d request records and %d command records, want one of each",
			len(requests), len(commands))
	}
	if requests[0].UE != amfUe || commands[0].UE != amfUe {
		t.Error("the handover records are not about the UE that was handed over")
	}

	acknowledge := callsIn(t, "handler.go", "HandleHandoverRequestAcknowledge")
	sent := -1
	for i, c := range acknowledge {
		if c == "ngap_message.SendHandoverCommand" {
			sent = i
		}
		if c == "reportHandover" {
			if sent < 0 {
				t.Error("HandleHandoverRequestAcknowledge reports the handover before it sends the HANDOVER COMMAND")
			}
			return
		}
	}
	t.Error("HandleHandoverRequestAcknowledge does not report the handover")
}
