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

// A request of a higher paging priority preempts an ongoing paging, which has no T3513 if that is
// disabled in the configuration. One that runs is stopped and cleared, so that a retransmission already
// queued is not sent. The paging is then over, even though the preempting request, which has skipInd
// set, starts none of its own: a later request with no priority must not be refused because of it.
func TestAPreemptedPagingIsOver(t *testing.T) {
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

			for _, ppi := range []int32{1, 0} { // preempts the ongoing paging, then has no priority
				data := models.NewN1N2MessageTransferReqData()
				data.SetN1MessageContainer(*models.NewN1MessageContainer(models.N1MESSAGECLASS_LPP,
					*models.NewRefToBinaryData("n1")))
				data.SetPpi(ppi)
				data.SetSkipInd(true)
				request := models.NewN1N2MessageTransferRequest()
				request.SetJsonData(*data)
				request.SetBinaryDataN1Message(binaryPart(t, []byte{0x01}))

				rspData, _, problem, transferErr := N1N2MessageTransferProcedure(ue.GetSupi(), n1n2MessagesURI, *request)

				if problem != nil || transferErr != nil {
					t.Fatalf("PPI %d: ProblemDetails %+v, transfer error %+v; want neither", ppi, problem, transferErr)
				}
				if got := rspData.GetCause(); got != models.N1N2MESSAGETRANSFERCAUSE_N1_MSG_NOT_TRANSFERRED {
					t.Fatalf("PPI %d: cause %q, want %s", ppi, got, models.N1N2MESSAGETRANSFERCAUSE_N1_MSG_NOT_TRANSFERRED)
				}
				if ue.T3513 != nil {
					t.Fatal("T3513 is still recorded after the paging was preempted")
				}
				if got := ue.GetOnGoing(access).Procedure; got != context.OnGoingProcedureNothing {
					t.Fatalf("ongoing procedure = %q after the paging was preempted, want %q", got, context.OnGoingProcedureNothing)
				}
			}
		})
	}
}
