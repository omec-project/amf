// Copyright (C) 2026 Intel Corporation
// SPDX-FileCopyrightText: 2026 Forsway Scandinavia AB
// SPDX-License-Identifier: Apache-2.0

package ngap

import (
	"bytes"
	ctxt "context"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/omec-project/amf/context"
	ngaputil "github.com/omec-project/amf/ngap/util"
	libngap "github.com/omec-project/ngap/v2"
	"github.com/omec-project/ngap/v2/aper"
	"github.com/omec-project/ngap/v2/ngapType"
	"github.com/omec-project/openapi/v2/models"
)

// pathSwitchRequestFor builds the Path Switch Request a target RAN sends for ranUe, listing it
// under ranUeNgapID and asking for one PDU session to be switched.
func pathSwitchRequestFor(ranUe *context.RanUe, ranUeNgapID int64, pduSessionID int64) *ngapType.NGAPPDU {
	return &ngapType.NGAPPDU{
		Present: ngapType.NGAPPDUPresentInitiatingMessage,
		InitiatingMessage: &ngapType.InitiatingMessage{
			ProcedureCode: ngapType.ProcedureCode{Value: ngapType.ProcedureCodePathSwitchRequest},
			Value: ngapType.InitiatingMessageValue{
				Present: ngapType.InitiatingMessagePresentPathSwitchRequest,
				PathSwitchRequest: &ngapType.PathSwitchRequest{
					ProtocolIEs: ngapType.ProtocolIEContainerPathSwitchRequestIEs{
						List: []ngapType.PathSwitchRequestIEs{
							{
								Id: ngapType.ProtocolIEID{Value: ngapType.ProtocolIEIDRANUENGAPID},
								Value: ngapType.PathSwitchRequestIEsValue{
									Present:     ngapType.PathSwitchRequestIEsPresentRANUENGAPID,
									RANUENGAPID: &ngapType.RANUENGAPID{Value: ranUeNgapID},
								},
							},
							{
								Id: ngapType.ProtocolIEID{Value: ngapType.ProtocolIEIDSourceAMFUENGAPID},
								Value: ngapType.PathSwitchRequestIEsValue{
									Present:           ngapType.PathSwitchRequestIEsPresentSourceAMFUENGAPID,
									SourceAMFUENGAPID: &ngapType.AMFUENGAPID{Value: ranUe.AmfUeNgapId},
								},
							},
							{
								Id: ngapType.ProtocolIEID{Value: ngapType.ProtocolIEIDPDUSessionResourceToBeSwitchedDLList},
								Value: ngapType.PathSwitchRequestIEsValue{
									Present: ngapType.PathSwitchRequestIEsPresentPDUSessionResourceToBeSwitchedDLList,
									PDUSessionResourceToBeSwitchedDLList: &ngapType.PDUSessionResourceToBeSwitchedDLList{
										List: []ngapType.PDUSessionResourceToBeSwitchedDLItem{{
											PDUSessionID:              ngapType.PDUSessionID{Value: pduSessionID},
											PathSwitchRequestTransfer: aper.OctetString{0x00},
										}},
									},
								},
							},
						},
					},
				},
			},
		},
	}
}

// smfRemovingDuringTheSwitch returns the URI of an SMF that, while the AMF waits for it to switch
// a session, removes ranUe, as a release on another goroutine would, and then switches the
// session, which is what lets the AMF go on to switch the RanUe to the target RAN.
func smfRemovingDuringTheSwitch(t *testing.T, ranUe *context.RanUe) string {
	t.Helper()

	return smfSwitchingTheSession(t, func() {
		if err := ranUe.Remove(); err != nil {
			t.Errorf("removing the RanUe during the switch: %v", err)
		}
	})
}

// smfSwitchingTheSession returns the URI of an SMF that runs meanwhile, if not nil, and then
// answers every update with a Path Switch Request Acknowledge Transfer, switching the session.
func smfSwitchingTheSession(t *testing.T, meanwhile func()) string {
	t.Helper()

	smf := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if meanwhile != nil {
			meanwhile()
		}

		jsonData, err := json.Marshal(models.SmContextUpdatedData{
			N2SmInfoType: models.N2SMINFOTYPE_PATH_SWITCH_REQ_ACK.Ptr(),
			N2SmInfo:     models.NewRefToBinaryData("PathSwitchRequestAcknowledgeTransfer"),
		})
		if err != nil {
			t.Errorf("encoding the SMF's answer: %v", err)
			return
		}
		body := &bytes.Buffer{}
		writer := multipart.NewWriter(body)
		for name, content := range map[string][]byte{
			"jsonData":                  jsonData,
			"binaryDataN2SmInformation": {0x00},
		} {
			part, err := writer.CreateFormField(name)
			if err != nil {
				t.Errorf("creating the %s part: %v", name, err)
				return
			}
			if _, err := part.Write(content); err != nil {
				t.Errorf("writing the %s part: %v", name, err)
				return
			}
		}
		if err := writer.Close(); err != nil {
			t.Errorf("closing the SMF's answer: %v", err)
			return
		}
		w.Header().Set("Content-Type", "multipart/related; boundary="+writer.Boundary())
		if _, err := w.Write(body.Bytes()); err != nil {
			t.Errorf("writing the SMF's answer: %v", err)
		}
	}))
	t.Cleanup(smf.Close)

	return smf.URL
}

// A RanUe removed while the SMF switches its session is not switched to the target RAN, which
// is answered with a Path Switch Request Failure rather than an acknowledgement for a UE the AMF
// no longer holds.
func TestAPathSwitchForARanUeRemovedMeanwhileFails(t *testing.T) {
	_, ranUe, amfUe := newReleasingUe(t, "imsi-208930100009970", context.UeContextN2NormalRelease, 970)
	// What its registration gave it, and an acknowledgement carries.
	amfUe.UESecurityCapability.SetLen(2)
	amfUe.SetAllowedNssai(models.ACCESSTYPE__3_GPP_ACCESS, []models.AllowedSnssai{*models.NewAllowedSnssai(*models.NewSnssai(1))})
	smContext := context.NewSmContext(1)
	smContext.SetSmContextRef("switching-session")
	smContext.SetSmfUri(smfRemovingDuringTheSwitch(t, ranUe))
	smContext.SetSmfID("smf-test")
	amfUe.StoreSmContext(1, smContext)

	target := context.NewAmfRanDefault()
	target.AnType = models.ACCESSTYPE__3_GPP_ACCESS
	conn := &ngaputil.TestConn{}
	target.Conn = conn

	HandlePathSwitchRequest(ctxt.Background(), target, pathSwitchRequestFor(ranUe, 971, 1))

	sent := conn.Snapshot()
	if len(sent) == 0 {
		t.Fatal("the target RAN received nothing")
	}
	pdu, err := libngap.Decoder(sent)
	if err != nil {
		t.Fatalf("decoding what the target RAN received: %v", err)
	}
	if pdu.Present != ngapType.NGAPPDUPresentUnsuccessfulOutcome ||
		pdu.UnsuccessfulOutcome.ProcedureCode.Value != ngapType.ProcedureCodePathSwitchRequest {
		t.Errorf("the target RAN received an NGAP PDU of type %d, want a Path Switch Request Failure (%d)",
			pdu.Present, ngapType.NGAPPDUPresentUnsuccessfulOutcome)
	}
	if target.RanUeFindByRanUeNgapIDLocal(971) != nil {
		t.Error("the removed RanUe is on the target RAN")
	}
}

// withoutPathSwitchIEs returns pdu without the IEs listed in ids.
func withoutPathSwitchIEs(pdu *ngapType.NGAPPDU, ids ...int64) *ngapType.NGAPPDU {
	request := pdu.InitiatingMessage.Value.PathSwitchRequest
	kept := request.ProtocolIEs.List[:0:0]
	for _, ie := range request.ProtocolIEs.List {
		drop := false
		for _, id := range ids {
			drop = drop || ie.Id.Value == id
		}
		if !drop {
			kept = append(kept, ie)
		}
	}
	request.ProtocolIEs.List = kept
	return pdu
}

// A Path Switch Request missing a mandatory identifier cannot be answered with a Path Switch Request
// Failure, so it is answered with an Error Indication (abstract syntax error, reject) that carries
// only the identifiers that were received, and the UE's RAN association is left alone.
func TestPathSwitchRequestMissingMandatoryIdsIsAnsweredWithErrorIndication(t *testing.T) {
	const newRanUeNgapID = 981
	tests := []struct {
		name          string
		omit          []int64
		wantAmfUeId   bool
		wantRanUeId   bool
		wantRanUeNgap int64
	}{
		{"without RAN UE NGAP ID", []int64{ngapType.ProtocolIEIDRANUENGAPID}, true, false, 0},
		{"without source AMF UE NGAP ID", []int64{ngapType.ProtocolIEIDSourceAMFUENGAPID}, false, true, newRanUeNgapID},
		{"without both", []int64{ngapType.ProtocolIEIDRANUENGAPID, ngapType.ProtocolIEIDSourceAMFUENGAPID}, false, false, 0},
	}
	for i, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			sourceRan, ranUe, _ := newReleasingUe(t, fmt.Sprintf("imsi-20893010000998%d", i),
				context.UeContextN2NormalRelease, int64(980+10*i))
			ranUeNgapIDBefore := ranUe.RanUeNgapId

			target := context.NewAmfRanDefault()
			target.AnType = models.ACCESSTYPE__3_GPP_ACCESS
			conn := &ngaputil.TestConn{}
			target.Conn = conn

			pdu := withoutPathSwitchIEs(pathSwitchRequestFor(ranUe, newRanUeNgapID, 1), tt.omit...)
			HandlePathSwitchRequest(ctxt.Background(), target, pdu)

			sent := conn.Snapshot()
			if len(sent) == 0 {
				t.Fatal("the target RAN received nothing")
			}
			got, err := libngap.Decoder(sent)
			if err != nil {
				t.Fatalf("decoding what the target RAN received: %v", err)
			}
			if got.Present != ngapType.NGAPPDUPresentInitiatingMessage ||
				got.InitiatingMessage.ProcedureCode.Value != ngapType.ProcedureCodeErrorIndication {
				t.Fatalf("the target RAN received PDU type %d, want an Error Indication", got.Present)
			}
			var amfUeID, ranUeID *int64
			var cause *ngapType.Cause
			for _, ie := range got.InitiatingMessage.Value.ErrorIndication.ProtocolIEs.List {
				switch ie.Id.Value {
				case ngapType.ProtocolIEIDAMFUENGAPID:
					amfUeID = &ie.Value.AMFUENGAPID.Value
				case ngapType.ProtocolIEIDRANUENGAPID:
					ranUeID = &ie.Value.RANUENGAPID.Value
				case ngapType.ProtocolIEIDCause:
					cause = ie.Value.Cause
				}
			}
			if cause == nil || cause.Present != ngapType.CausePresentProtocol ||
				cause.Protocol.Value != ngapType.CauseProtocolPresentAbstractSyntaxErrorReject {
				t.Errorf("cause = %+v, want protocol/abstract-syntax-error-reject", cause)
			}
			if (amfUeID != nil) != tt.wantAmfUeId || (amfUeID != nil && *amfUeID != ranUe.AmfUeNgapId) {
				t.Errorf("AMF UE NGAP ID in the Error Indication = %v, want present=%v (%d)",
					amfUeID, tt.wantAmfUeId, ranUe.AmfUeNgapId)
			}
			if (ranUeID != nil) != tt.wantRanUeId || (ranUeID != nil && *ranUeID != tt.wantRanUeNgap) {
				t.Errorf("RAN UE NGAP ID in the Error Indication = %v, want present=%v (%d)",
					ranUeID, tt.wantRanUeId, tt.wantRanUeNgap)
			}

			if ranUe.Ran != sourceRan {
				t.Error("the rejected request moved the RanUe to another RAN")
			}
			if ranUe.RanUeNgapId != ranUeNgapIDBefore {
				t.Errorf("RanUeNgapId = %d, want %d unchanged", ranUe.RanUeNgapId, ranUeNgapIDBefore)
			}
			if target.RanUeFindByRanUeNgapIDLocal(newRanUeNgapID) != nil {
				t.Error("the rejected request left a RanUe on the target RAN")
			}
		})
	}
}

// decodedReply decodes the one NGAP PDU conn received.
func decodedReply(t *testing.T, conn *ngaputil.TestConn) *ngapType.NGAPPDU {
	t.Helper()

	sent := conn.Snapshot()
	if len(sent) == 0 {
		t.Fatal("the RAN received nothing")
	}
	pdu, err := libngap.Decoder(sent)
	if err != nil {
		t.Fatalf("decoding what the RAN received: %v", err)
	}
	return pdu
}

func isPathSwitchFailure(pdu *ngapType.NGAPPDU) bool {
	return pdu.Present == ngapType.NGAPPDUPresentUnsuccessfulOutcome &&
		pdu.UnsuccessfulOutcome.ProcedureCode.Value == ngapType.ProcedureCodePathSwitchRequest
}

func newTargetRan(anType models.AccessType) (*context.AmfRan, *ngaputil.TestConn) {
	target := context.NewAmfRanDefault()
	target.AnType = anType
	conn := &ngaputil.TestConn{}
	target.Conn = conn
	return target, conn
}

// targetTac is the TAC of the cell a Path Switch Request in these tests reports the UE in.
var targetTac = []byte{0x00, 0x00, 0x99}

// withTargetLocation adds to request the User Location Information of the target cell, in PLMN
// 208/93 and the tracking area targetTac.
func withTargetLocation(request *ngapType.NGAPPDU) *ngapType.NGAPPDU {
	plmn := aper.OctetString{0x02, 0xf8, 0x39}
	ies := &request.InitiatingMessage.Value.PathSwitchRequest.ProtocolIEs
	ies.List = append(ies.List, ngapType.PathSwitchRequestIEs{
		Id: ngapType.ProtocolIEID{Value: ngapType.ProtocolIEIDUserLocationInformation},
		Value: ngapType.PathSwitchRequestIEsValue{
			Present: ngapType.PathSwitchRequestIEsPresentUserLocationInformation,
			UserLocationInformation: &ngapType.UserLocationInformation{
				Present: ngapType.UserLocationInformationPresentUserLocationInformationNR,
				UserLocationInformationNR: &ngapType.UserLocationInformationNR{
					NRCGI: ngapType.NRCGI{
						PLMNIdentity:   ngapType.PLMNIdentity{Value: plmn},
						NRCellIdentity: ngapType.NRCellIdentity{Value: aper.BitString{Bytes: []byte{0, 0, 0, 0, 0x10}, BitLength: 36}},
					},
					TAI: ngapType.TAI{
						PLMNIdentity: ngapType.PLMNIdentity{Value: plmn},
						TAC:          ngapType.TAC{Value: aper.OctetString(targetTac)},
					},
				},
			},
		},
	})
	return request
}

// A Path Switch Request that cannot be an Xn handover of the UE's live N2 connection, or that
// switches none of the UE's PDU sessions, is answered with a Path Switch Request Failure, and the
// UE stays on its source NG-RAN node with its RAN UE NGAP ID and {NH, NCC} as they were (TS 23.502
// 4.9.1.2, TS 38.413 8.4.4.3). A request that is not an Xn handover leaves the UE's location as
// it was too; one that is, but switches no PDU session, records the target cell the UE is in.
func TestPathSwitchRequestThatIsNotAnXnHandoverLeavesTheUeOnItsSource(t *testing.T) {
	const newRanUeNgapID = 1
	tests := []struct {
		name  string
		setup func(t *testing.T, source *context.AmfRan, ranUe *context.RanUe, amfUe *context.AmfUe) *context.AmfRan
		// Whether the request is an Xn handover, which records the UE's location before the
		// SMFs are asked to switch its PDU sessions.
		locationUpdated bool
	}{
		{"from the NG-RAN node serving the UE", func(t *testing.T, source *context.AmfRan, _ *context.RanUe,
			_ *context.AmfUe,
		) *context.AmfRan {
			return source
		}, false},
		{"from a non-3GPP access node", func(t *testing.T, _ *context.AmfRan, _ *context.RanUe,
			_ *context.AmfUe,
		) *context.AmfRan {
			target, _ := newTargetRan(models.ACCESSTYPE_NON_3_GPP_ACCESS)
			return target
		}, false},
		{"for an NG connection that is no longer the UE's", func(t *testing.T, _ *context.AmfRan,
			_ *context.RanUe, amfUe *context.AmfUe,
		) *context.AmfRan {
			amfUe.DetachRanUe(models.ACCESSTYPE__3_GPP_ACCESS)
			target, _ := newTargetRan(models.ACCESSTYPE__3_GPP_ACCESS)
			return target
		}, false},
		{"switching no PDU session the UE has", func(t *testing.T, _ *context.AmfRan, _ *context.RanUe,
			_ *context.AmfUe,
		) *context.AmfRan {
			target, _ := newTargetRan(models.ACCESSTYPE__3_GPP_ACCESS)
			return target
		}, true},
	}
	for i, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			source, ranUe, amfUe := newReleasingUe(t, fmt.Sprintf("imsi-20893010000996%d", i),
				context.UeContextN2NormalRelease, int64(960+i))
			sourceConn := &ngaputil.TestConn{}
			source.Conn = sourceConn
			ranUeNgapIDBefore, nccBefore, tacBefore := ranUe.RanUeNgapId, amfUe.NCC, amfUe.GetTai().Tac

			target := tt.setup(t, source, ranUe, amfUe)
			conn, ok := target.Conn.(*ngaputil.TestConn)
			if !ok {
				t.Fatal("the target RAN has no test connection")
			}
			// PDU session 5 is not one of the UE's: a request that passes the checks fails there.
			HandlePathSwitchRequest(ctxt.Background(), target,
				withTargetLocation(pathSwitchRequestFor(ranUe, newRanUeNgapID, 5)))

			if got := decodedReply(t, conn); !isPathSwitchFailure(got) {
				t.Errorf("the requesting RAN received PDU type %d, want a Path Switch Request Failure", got.Present)
			}
			if ranUe.ServingRan() != source {
				t.Error("the rejected request moved the RanUe to another RAN")
			}
			if ranUe.RanUeNgapId != ranUeNgapIDBefore {
				t.Errorf("RanUeNgapId = %d, want %d unchanged", ranUe.RanUeNgapId, ranUeNgapIDBefore)
			}
			if amfUe.NCC != nccBefore {
				t.Errorf("NCC = %d, want %d: a rejected request advanced the key chain", amfUe.NCC, nccBefore)
			}
			wantTac := tacBefore
			if tt.locationUpdated {
				wantTac = hex.EncodeToString(targetTac)
			}
			if got := amfUe.GetTai().Tac; got != wantTac {
				t.Errorf("the UE's TAC = %q, want %q", got, wantTac)
			}
			if target != source && target.RanUeFindByRanUeNgapIDLocal(newRanUeNgapID) != nil {
				t.Error("the rejected request left a RanUe on the requesting RAN")
			}
			if source.RanUeFindByRanUeNgapIDLocal(ranUeNgapIDBefore) != ranUe {
				t.Error("the source RAN lost the UE's NG connection")
			}
		})
	}
}

// pathSwitchableUe returns, on its source RAN, a UE with one PDU session, 1, that an SMF switches,
// and the UE 5G security capabilities its registration gave it: 128-NEA2, NEA4 and 128-NIA2 for
// NR, and 128-EEA2 and 128-EIA2 for E-UTRA.
func pathSwitchableUe(t *testing.T, supi string, ranUeNgapID int64) (*context.AmfRan, *context.RanUe, *context.AmfUe) {
	t.Helper()

	source, ranUe, amfUe := newReleasingUe(t, supi, context.UeContextN2NormalRelease, ranUeNgapID)
	amfUe.UESecurityCapability.SetLen(4)
	amfUe.UESecurityCapability.SetEA2_128_5G(1)
	amfUe.UESecurityCapability.SetEA4_5G(1)
	amfUe.UESecurityCapability.SetIA2_128_5G(1)
	amfUe.UESecurityCapability.SetEEA2_128(1)
	amfUe.UESecurityCapability.SetEIA2_128(1)
	amfUe.SetAllowedNssai(models.ACCESSTYPE__3_GPP_ACCESS,
		[]models.AllowedSnssai{*models.NewAllowedSnssai(*models.NewSnssai(1))})
	smContext := context.NewSmContext(1)
	smContext.SetSmContextRef("switched-session")
	smContext.SetSmfUri(smfSwitchingTheSession(t, nil))
	smContext.SetSmfID("smf-test")
	amfUe.StoreSmContext(1, smContext)
	return source, ranUe, amfUe
}

// withUeSecurityCapabilities adds to request a UE Security Capabilities IE with the first octet
// of each bitmap given: NR encryption, NR integrity, E-UTRA encryption and E-UTRA integrity.
func withUeSecurityCapabilities(request *ngapType.NGAPPDU, nrEA, nrIA, eutraEA, eutraIA byte) *ngapType.NGAPPDU {
	bitmap := func(first byte) aper.BitString {
		return aper.BitString{Bytes: []byte{first, 0x00}, BitLength: 16}
	}
	ies := &request.InitiatingMessage.Value.PathSwitchRequest.ProtocolIEs
	ies.List = append(ies.List, ngapType.PathSwitchRequestIEs{
		Id: ngapType.ProtocolIEID{Value: ngapType.ProtocolIEIDUESecurityCapabilities},
		Value: ngapType.PathSwitchRequestIEsValue{
			Present: ngapType.PathSwitchRequestIEsPresentUESecurityCapabilities,
			UESecurityCapabilities: &ngapType.UESecurityCapabilities{
				NRencryptionAlgorithms:             ngapType.NRencryptionAlgorithms{Value: bitmap(nrEA)},
				NRintegrityProtectionAlgorithms:    ngapType.NRintegrityProtectionAlgorithms{Value: bitmap(nrIA)},
				EUTRAencryptionAlgorithms:          ngapType.EUTRAencryptionAlgorithms{Value: bitmap(eutraEA)},
				EUTRAintegrityProtectionAlgorithms: ngapType.EUTRAintegrityProtectionAlgorithms{Value: bitmap(eutraIA)},
			},
		},
	})
	return request
}

// The first octet of each bitmap pathSwitchableUe's stored capabilities map to (TS 38.413
// 9.3.1.86): 128-NEA2 is the second bit, NEA4 the fourth; 128-NIA2, 128-EEA2 and 128-EIA2 the
// second.
const (
	storedNrEA    = 0x50
	storedNrIA    = 0x40
	storedEutraEA = 0x40
	storedEutraIA = 0x40
)

// TS 33.501 6.7.3.1: UE security capabilities in a Path Switch Request that differ from the stored
// ones do not replace them, and the acknowledgement carries all the stored ones, NR and E-UTRA, back
// to the target, neither modified nor truncated (TS 38.413 9.3.1.86).
func TestPathSwitchRequestKeepsTheStoredUeSecurityCapabilities(t *testing.T) {
	source, ranUe, amfUe := pathSwitchableUe(t, "imsi-208930100009950", 950)
	sourceRanUeNgapID := ranUe.RanUeNgapId
	nccBefore := amfUe.NCC

	target, conn := newTargetRan(models.ACCESSTYPE__3_GPP_ACCESS)
	// The target claims the UE supports no algorithm but the null ones.
	request := withUeSecurityCapabilities(pathSwitchRequestFor(ranUe, 951, 1), 0, 0, 0, 0)

	HandlePathSwitchRequest(ctxt.Background(), target, request)

	got := decodedReply(t, conn)
	if got.Present != ngapType.NGAPPDUPresentSuccessfulOutcome {
		t.Fatalf("the target RAN received PDU type %d, want a Path Switch Request Acknowledge", got.Present)
	}
	if amfUe.UESecurityCapability.GetEA2_128_5G() != 1 || amfUe.UESecurityCapability.GetIA2_128_5G() != 1 ||
		amfUe.UESecurityCapability.GetEEA2_128() != 1 || amfUe.UESecurityCapability.GetEIA2_128() != 1 {
		t.Error("the stored UE security capabilities were replaced by the ones the target sent")
	}
	var acked *ngapType.UESecurityCapabilities
	for _, ie := range got.SuccessfulOutcome.Value.PathSwitchRequest.ProtocolIEs.List {
		if ie.Id.Value == ngapType.ProtocolIEIDUESecurityCapabilities {
			acked = ie.Value.UESecurityCapabilities
		}
	}
	if acked == nil {
		t.Fatal("the acknowledgement carries no UE Security Capabilities")
	}
	for _, b := range []struct {
		name string
		got  []byte
		want byte
	}{
		{"NR encryption", acked.NRencryptionAlgorithms.Value.Bytes, storedNrEA},
		{"NR integrity", acked.NRintegrityProtectionAlgorithms.Value.Bytes, storedNrIA},
		{"E-UTRA encryption", acked.EUTRAencryptionAlgorithms.Value.Bytes, storedEutraEA},
		{"E-UTRA integrity", acked.EUTRAintegrityProtectionAlgorithms.Value.Bytes, storedEutraIA},
	} {
		if len(b.got) == 0 || b.got[0] != b.want {
			t.Errorf("acknowledged %s algorithms = %x, want the stored %02x", b.name, b.got, b.want)
		}
	}
	if ranUe.ServingRan() != target || ranUe.RanUeNgapId != 951 {
		t.Error("the acknowledged path switch did not move the RanUe to the target")
	}
	if source.RanUeFindByRanUeNgapIDLocal(sourceRanUeNgapID) != nil {
		t.Error("the source RAN still lists the UE's NG connection after the path switch")
	}
	if amfUe.NCC != (nccBefore+1)%8 {
		t.Errorf("NCC = %d, want %d: the acknowledgement needs a fresh {NH, NCC}", amfUe.NCC, (nccBefore+1)%8)
	}
}

// A RanUe restored from the datastore while its source NG-RAN node had no NG connection to this
// AMF instance has no source RAN. Its Xn handover to a node connected to this instance succeeds.
func TestPathSwitchRequestForAUeWithoutASourceRanSucceeds(t *testing.T) {
	_, ranUe, _ := pathSwitchableUe(t, "imsi-208930100009940", 940)
	ranUe.SetRan(nil)

	target, conn := newTargetRan(models.ACCESSTYPE__3_GPP_ACCESS)
	HandlePathSwitchRequest(ctxt.Background(), target, pathSwitchRequestFor(ranUe, 941, 1))

	if got := decodedReply(t, conn); got.Present != ngapType.NGAPPDUPresentSuccessfulOutcome {
		t.Fatalf("the target RAN received PDU type %d, want a Path Switch Request Acknowledge", got.Present)
	}
	if ranUe.ServingRan() != target || target.RanUeFindByRanUeNgapIDLocal(941) != ranUe {
		t.Error("the acknowledged path switch did not move the RanUe to the target")
	}
}

// The AMF compares every bitmap of the UE Security Capabilities a target sends with the stored
// ones, on the seven algorithms TS 38.413 9.3.1.86 defines.
func TestUeSecurityCapabilitiesMismatch(t *testing.T) {
	_, _, amfUe := pathSwitchableUe(t, "imsi-208930100009942", 942)
	capabilities := func(nrEA, nrIA, eutraEA, eutraIA byte) *ngapType.UESecurityCapabilities {
		ranUe := amfUe.GetRanUe(models.ACCESSTYPE__3_GPP_ACCESS)
		request := withUeSecurityCapabilities(pathSwitchRequestFor(ranUe, 1, 1), nrEA, nrIA, eutraEA, eutraIA)
		ies := request.InitiatingMessage.Value.PathSwitchRequest.ProtocolIEs.List
		return ies[len(ies)-1].Value.UESecurityCapabilities
	}
	tests := []struct {
		name     string
		received *ngapType.UESecurityCapabilities
		mismatch bool
	}{
		{"the stored ones", capabilities(storedNrEA, storedNrIA, storedEutraEA, storedEutraIA), false},
		{"a reserved bit set", capabilities(storedNrEA|0x01, storedNrIA, storedEutraEA, storedEutraIA), false},
		{"no NEA4", capabilities(storedNrEA&^0x10, storedNrIA, storedEutraEA, storedEutraIA), true},
		{"other E-UTRA encryption", capabilities(storedNrEA, storedNrIA, 0x80, storedEutraIA), true},
		{"no E-UTRA integrity", capabilities(storedNrEA, storedNrIA, storedEutraEA, 0x00), true},
		{"a short bitmap", func() *ngapType.UESecurityCapabilities {
			c := capabilities(storedNrEA, storedNrIA, storedEutraEA, storedEutraIA)
			c.NRintegrityProtectionAlgorithms.Value = aper.BitString{Bytes: []byte{storedNrIA}, BitLength: 8}
			return c
		}(), true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := ueSecurityCapabilitiesMismatch(amfUe, tt.received)
			if (got != "") != tt.mismatch {
				t.Errorf("ueSecurityCapabilitiesMismatch = %q, want a mismatch: %v", got, tt.mismatch)
			}
		})
	}
}
