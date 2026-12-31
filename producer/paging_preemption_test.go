// Copyright (C) 2026 Intel Corporation
// SPDX-License-Identifier: Apache-2.0

package producer

import (
	"testing"
	"time"

	"github.com/omec-project/amf/context"
	"github.com/omec-project/openapi/v2/models"
	"github.com/omec-project/util/fsm"
)

// A request of a higher paging priority preempts an ongoing paging, which need not have a T3513: it can
// be disabled in the configuration, or its last expiry can have cleared it. One that runs is stopped and
// cleared, so that a retransmission already queued is not sent, and so that a second preemption does not
// stop it again. The preempting requests here have skipInd set, so they start no paging of their own.
func TestAPreemptedPagingLeavesNoT3513(t *testing.T) {
	const access = models.ACCESSTYPE__3_GPP_ACCESS
	for name, running := range map[string]bool{"T3513 running": true, "no T3513": false} {
		t.Run(name, func(t *testing.T) {
			ue := resultUe(t, "imsi-208930100009484")
			ue.State[access] = fsm.NewState(context.Registered)
			ue.SetOnGoing(access, &context.OnGoingProcedureWithPrio{
				Procedure: context.OnGoingProcedurePaging, Ppi: 5,
			})
			if running {
				ue.T3513 = context.NewTimer(time.Hour, 0, func(int32) {}, func() {})
			}

			for range 2 {
				data := models.NewN1N2MessageTransferReqData()
				data.SetN1MessageContainer(*models.NewN1MessageContainer(models.N1MESSAGECLASS_LPP,
					*models.NewRefToBinaryData("n1")))
				data.SetPpi(1) // a higher paging priority than the ongoing paging's
				data.SetSkipInd(true)
				request := models.NewN1N2MessageTransferRequest()
				request.SetJsonData(*data)
				request.SetBinaryDataN1Message(binaryPart(t, []byte{0x01}))

				rspData, _, problem, transferErr := N1N2MessageTransferProcedure(ue.GetSupi(), n1n2MessagesURI, *request)

				if problem != nil || transferErr != nil {
					t.Fatalf("ProblemDetails %+v, transfer error %+v; want neither", problem, transferErr)
				}
				if got := rspData.GetCause(); got != models.N1N2MESSAGETRANSFERCAUSE_N1_MSG_NOT_TRANSFERRED {
					t.Fatalf("cause %q, want %s", got, models.N1N2MESSAGETRANSFERCAUSE_N1_MSG_NOT_TRANSFERRED)
				}
				if ue.T3513 != nil {
					t.Fatal("T3513 is still recorded after the paging was preempted")
				}
			}
		})
	}
}
