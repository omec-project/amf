// SPDX-FileCopyrightText: 2026 Forsway Scandinavia AB
// SPDX-License-Identifier: Apache-2.0

package ngap

import (
	ctxt "context"
	"testing"

	"github.com/omec-project/amf/context"
	ngaputil "github.com/omec-project/amf/ngap/util"
	"github.com/omec-project/ngap/v2/aper"
	"github.com/omec-project/ngap/v2/ngapType"
	"github.com/omec-project/openapi/v2/models"
)

// observeLocationUpdates replaces the location hook for the test and records its calls per UE:
// for each, the NR cell the UE's identity snapshot held when the hook ran, or "" when it held
// none. The snapshot is what lawfulintercept.ReportLocationUpdate reports, so a hook raised before
// the handler stores the new location reports the cell the UE left.
func observeLocationUpdates(t *testing.T) map[*context.AmfUe][]string {
	t.Helper()
	seen := map[*context.AmfUe][]string{}
	original := reportLocationUpdate
	reportLocationUpdate = func(ue *context.AmfUe) {
		cell := ""
		if location := ue.IdentitySnapshot().NrLocation; location != nil {
			cell = location.Ncgi.GetNrCellId()
		}
		seen[ue] = append(seen[ue], cell)
	}
	t.Cleanup(func() { reportLocationUpdate = original })
	return seen
}

// The UE's NR cell before the handover, and the target cell the NG-RAN reports.
const (
	sourceCell = "000000001"
	targetCell = "000000002"
)

// inSourceCell stores sourceCell as the UE's location, so a report taken before the handler stores
// the target cell names a cell rather than none.
func inSourceCell(amfUe *context.AmfUe) {
	plmn := models.PlmnId{Mcc: "208", Mnc: "93"}
	amfUe.SetLocation(models.UserLocation{NrLocation: &models.NrLocation{
		Tai:  *models.NewTai(plmn, "000001"),
		Ncgi: *models.NewNcgi(plmn, sourceCell),
	}})
}

// targetCellLocation is the User Location Information of an NR cell, targetCell, in PLMN 208/93.
func targetCellLocation() *ngapType.UserLocationInformation {
	plmn := aper.OctetString{0x02, 0xf8, 0x39}
	return &ngapType.UserLocationInformation{
		Present: ngapType.UserLocationInformationPresentUserLocationInformationNR,
		UserLocationInformationNR: &ngapType.UserLocationInformationNR{
			NRCGI: ngapType.NRCGI{
				PLMNIdentity:   ngapType.PLMNIdentity{Value: plmn},
				NRCellIdentity: ngapType.NRCellIdentity{Value: aper.BitString{Bytes: []byte{0, 0, 0, 0, 0x20}, BitLength: 36}},
			},
			TAI: ngapType.TAI{
				PLMNIdentity: ngapType.PLMNIdentity{Value: plmn},
				TAC:          ngapType.TAC{Value: aper.OctetString{0x00, 0x00, 0x02}},
			},
		},
	}
}

// assertReportedTheTargetCell checks that the handler reported the location once, and reported
// the target cell: the hook runs after the new location is stored.
func assertReportedTheTargetCell(t *testing.T, message string, reported []string) {
	t.Helper()
	if len(reported) != 1 {
		t.Fatalf("a %s reported the location %d times, want 1", message, len(reported))
	}
	if reported[0] != targetCell {
		t.Errorf("a %s reported NR cell %q, want the target cell %q it carried: the location was "+
			"reported before it was stored, and the record names the cell the UE left",
			message, reported[0], targetCell)
	}
}

// TS 33.128 clause 6.2.2.2.4 names three NG-RAN messages that generate an AMFLocationUpdate:
// the N2 Path Switch Request, the N2 Handover Notify, and the PDU Session Resource Modify
// Indication sent for dual connectivity. Each handler reports the UE's location once, and the
// first two report the location the message carried.
func TestPathSwitchRequestReportsTheLocation(t *testing.T) {
	seen := observeLocationUpdates(t)
	_, ranUe, amfUe := newReleasingUe(t, "imsi-208930100009980", context.UeContextN2NormalRelease, 980)
	inSourceCell(amfUe)

	target := context.NewAmfRanDefault()
	target.AnType = models.ACCESSTYPE__3_GPP_ACCESS
	target.Conn = &ngaputil.TestConn{}
	request := pathSwitchRequestFor(ranUe, 981, 1)
	ies := &request.InitiatingMessage.Value.PathSwitchRequest.ProtocolIEs
	ies.List = append(ies.List, ngapType.PathSwitchRequestIEs{
		Id: ngapType.ProtocolIEID{Value: ngapType.ProtocolIEIDUserLocationInformation},
		Value: ngapType.PathSwitchRequestIEsValue{
			Present:                 ngapType.PathSwitchRequestIEsPresentUserLocationInformation,
			UserLocationInformation: targetCellLocation(),
		},
	})
	HandlePathSwitchRequest(ctxt.Background(), target, request)

	assertReportedTheTargetCell(t, "Path Switch Request", seen[amfUe])
}

func TestHandoverNotifyReportsTheLocation(t *testing.T) {
	seen := observeLocationUpdates(t)
	ran, ranUe, amfUe := newReleasingUe(t, "imsi-208930100009982", context.UeContextN2NormalRelease, 982)
	ran.Conn = &ngaputil.TestConn{}
	inSourceCell(amfUe)

	HandleHandoverNotify(ctxt.Background(), ran, &ngapType.NGAPPDU{
		Present: ngapType.NGAPPDUPresentInitiatingMessage,
		InitiatingMessage: &ngapType.InitiatingMessage{
			ProcedureCode: ngapType.ProcedureCode{Value: ngapType.ProcedureCodeHandoverNotification},
			Value: ngapType.InitiatingMessageValue{
				Present: ngapType.InitiatingMessagePresentHandoverNotification,
				HandoverNotification: &ngapType.HandoverNotify{ProtocolIEs: ngapType.ProtocolIEContainerHandoverNotifyIEs{
					List: []ngapType.HandoverNotifyIEs{
						{
							Id: ngapType.ProtocolIEID{Value: ngapType.ProtocolIEIDAMFUENGAPID},
							Value: ngapType.HandoverNotifyIEsValue{
								Present:     ngapType.HandoverNotifyIEsPresentAMFUENGAPID,
								AMFUENGAPID: &ngapType.AMFUENGAPID{Value: ranUe.AmfUeNgapId},
							},
						},
						{
							Id: ngapType.ProtocolIEID{Value: ngapType.ProtocolIEIDRANUENGAPID},
							Value: ngapType.HandoverNotifyIEsValue{
								Present:     ngapType.HandoverNotifyIEsPresentRANUENGAPID,
								RANUENGAPID: &ngapType.RANUENGAPID{Value: ranUe.RanUeNgapId},
							},
						},
						{
							Id: ngapType.ProtocolIEID{Value: ngapType.ProtocolIEIDUserLocationInformation},
							Value: ngapType.HandoverNotifyIEsValue{
								Present:                 ngapType.HandoverNotifyIEsPresentUserLocationInformation,
								UserLocationInformation: targetCellLocation(),
							},
						},
					},
				}},
			},
		},
	})

	assertReportedTheTargetCell(t, "Handover Notify", seen[amfUe])
}

func TestPDUSessionResourceModifyIndicationReportsTheLocation(t *testing.T) {
	seen := observeLocationUpdates(t)
	ran, ranUe, amfUe := newReleasingUe(t, "imsi-208930100009984", context.UeContextN2NormalRelease, 984)
	ran.Conn = &ngaputil.TestConn{}

	HandlePDUSessionResourceModifyIndication(ctxt.Background(), ran, &ngapType.NGAPPDU{
		Present: ngapType.NGAPPDUPresentInitiatingMessage,
		InitiatingMessage: &ngapType.InitiatingMessage{
			ProcedureCode: ngapType.ProcedureCode{Value: ngapType.ProcedureCodePDUSessionResourceModifyIndication},
			Value: ngapType.InitiatingMessageValue{
				Present: ngapType.InitiatingMessagePresentPDUSessionResourceModifyIndication,
				PDUSessionResourceModifyIndication: &ngapType.PDUSessionResourceModifyIndication{
					ProtocolIEs: ngapType.ProtocolIEContainerPDUSessionResourceModifyIndicationIEs{
						List: []ngapType.PDUSessionResourceModifyIndicationIEs{
							{
								Id: ngapType.ProtocolIEID{Value: ngapType.ProtocolIEIDAMFUENGAPID},
								Value: ngapType.PDUSessionResourceModifyIndicationIEsValue{
									Present:     ngapType.PDUSessionResourceModifyIndicationIEsPresentAMFUENGAPID,
									AMFUENGAPID: &ngapType.AMFUENGAPID{Value: ranUe.AmfUeNgapId},
								},
							},
							{
								Id: ngapType.ProtocolIEID{Value: ngapType.ProtocolIEIDRANUENGAPID},
								Value: ngapType.PDUSessionResourceModifyIndicationIEsValue{
									Present:     ngapType.PDUSessionResourceModifyIndicationIEsPresentRANUENGAPID,
									RANUENGAPID: &ngapType.RANUENGAPID{Value: ranUe.RanUeNgapId},
								},
							},
							{
								Id: ngapType.ProtocolIEID{Value: ngapType.ProtocolIEIDPDUSessionResourceModifyListModInd},
								Value: ngapType.PDUSessionResourceModifyIndicationIEsValue{
									Present:                            ngapType.PDUSessionResourceModifyIndicationIEsPresentPDUSessionResourceModifyListModInd,
									PDUSessionResourceModifyListModInd: &ngapType.PDUSessionResourceModifyListModInd{},
								},
							},
						},
					},
				},
			},
		},
	})

	if len(seen[amfUe]) != 1 {
		t.Errorf("a PDU Session Resource Modify Indication reported the location %d times, want 1", len(seen[amfUe]))
	}
}
