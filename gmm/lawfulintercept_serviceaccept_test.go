// SPDX-FileCopyrightText: 2026 Forsway Scandinavia AB
// SPDX-License-Identifier: Apache-2.0

package gmm

import (
	"testing"

	"github.com/omec-project/amf/context"
	ngap_message "github.com/omec-project/amf/ngap/message"
	"github.com/omec-project/nas/v2/nasMessage"
	"github.com/omec-project/ngap/v2/ngapType"
	"github.com/omec-project/openapi/v2/models"
	"go.uber.org/zap"
)

// TS 33.128 clause 6.2.2.2.5 generates AMFUEServiceAccept when the AMF sends a SERVICE ACCEPT.
// sendServiceAccept sends one on three branches: inside the INITIAL CONTEXT SETUP REQUEST,
// inside a PDU SESSION RESOURCE SETUP REQUEST, and as a DOWNLINK NAS TRANSPORT through
// gmm_message.SendServiceAccept, which reports it itself because only it sees a build failure.
// Each report follows its send. Structural, for that order and for the third branch, whose
// report is in another package; it fails on a branch that stopped reporting. What the two
// branches here report is TestAServiceAcceptIsReportedWithTheServiceTypeRequested.
func TestEveryServiceAcceptIsReported(t *testing.T) {
	reportsAfter := func(calls []string, hook string, sends ...string) map[string]bool {
		reported := map[string]bool{}
		for i, c := range calls {
			for _, s := range sends {
				if c != s {
					continue
				}
				for _, later := range calls[i+1:] {
					if later == hook {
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
	reported := reportsAfter(branches, "reportServiceAccept",
		"ngap_message.SendInitialContextSetupRequest", "ngap_message.SendPDUSessionResourceSetupRequest")
	n := 0
	for _, c := range branches {
		if c == "reportServiceAccept" {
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
	if !reportsAfter(downlink, "lawfulintercept.ReportServiceAccept",
		"ngap_message.SendDownlinkNasTransport")["ngap_message.SendDownlinkNasTransport"] {
		t.Error("gmm_message.SendServiceAccept does not report the accept after sending it")
	}
}

// TestAServiceAcceptIsReportedWithTheServiceTypeRequested: the record's serviceType is the value
// the SERVICE REQUEST carried (TS 24.501 clause 9.11.3.50), so each branch on which
// sendServiceAccept sends the accept itself hands the hook the service type it was given. A zero
// there is a valid value, signalling, and reads as a true statement about a request for data.
func TestAServiceAcceptIsReportedWithTheServiceTypeRequested(t *testing.T) {
	const access = models.ACCESSTYPE__3_GPP_ACCESS
	const serviceType = nasMessage.ServiceTypeMobileTerminatedServices

	// The INITIAL CONTEXT SETUP REQUEST carries the GUAMI, which comes from the served list, and the
	// UE's allowed NSSAI, security capability, serving PLMN and policy association, set on the UE
	// below.
	self := context.AMF_Self()
	servedGuamiList := self.ServedGuamiList
	self.ServedGuamiList = []models.Guami{{PlmnId: models.PlmnIdNid{Mcc: "001", Mnc: "01"}, AmfId: "cafe00"}}
	t.Cleanup(func() { self.ServedGuamiList = servedGuamiList })

	var reported []uint8
	original := reportServiceAccept
	reportServiceAccept = func(_ *context.AmfUe, serviceType uint8) { reported = append(reported, serviceType) }
	t.Cleanup(func() { reportServiceAccept = original })

	setup := ngapType.PDUSessionResourceSetupListSUReq{}
	ngap_message.AppendPDUSessionResourceSetupListSUReq(&setup, 1, *models.NewSnssai(1), nil, []byte{0x00})

	for _, c := range []struct {
		name             string
		ueContextRequest bool
		suList           ngapType.PDUSessionResourceSetupListSUReq
	}{
		{name: "in an INITIAL CONTEXT SETUP REQUEST", ueContextRequest: true},
		{name: "in a PDU SESSION RESOURCE SETUP REQUEST", suList: setup},
	} {
		t.Run(c.name, func(t *testing.T) {
			reported = nil
			ue := &context.AmfUe{
				GmmLog: zap.NewNop().Sugar(),
				NASLog: zap.NewNop().Sugar(),
				RanUe:  map[models.AccessType]*context.RanUe{},
				AllowedNssai: map[models.AccessType][]models.AllowedSnssai{
					access: {{AllowedSnssai: models.Snssai{Sst: 1}}},
				},
				AmPolicyAssociation: &models.PolicyAssociation{},
			}
			ue.UESecurityCapability.SetLen(2)
			ue.PlmnId = models.PlmnId{Mcc: "001", Mnc: "01"}
			ran := context.NewAmfRanDefault()
			ran.AnType = access
			ran.Conn = &recordingConn{}
			ue.RanUe[access] = &context.RanUe{
				AmfUe: ue, Ran: ran, Log: zap.NewNop().Sugar(), UeContextRequest: c.ueContextRequest,
			}

			if err := sendServiceAccept(ue, access, serviceType, ngapType.PDUSessionResourceSetupListCxtReq{},
				c.suList, nil, nil, nil, nil); err != nil {
				t.Fatalf("sendServiceAccept: %v", err)
			}

			if len(reported) != 1 {
				t.Fatalf("reported %d service accepts, want 1", len(reported))
			}
			if reported[0] != serviceType {
				t.Errorf("the accept was reported with service type %d, want the %d the request carried",
					reported[0], serviceType)
			}
		})
	}
}
