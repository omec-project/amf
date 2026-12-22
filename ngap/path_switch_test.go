// Copyright (C) 2026 Intel Corporation
// SPDX-FileCopyrightText: 2026 Forsway Scandinavia AB
// SPDX-License-Identifier: Apache-2.0

package ngap

import (
	"bytes"
	ctxt "context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"mime/multipart"
	"net"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/omec-project/amf/context"
	ngap_message "github.com/omec-project/amf/ngap/message"
	ngaputil "github.com/omec-project/amf/ngap/util"
	"github.com/omec-project/amf/protos/sdcoreAmfServer"
	libngap "github.com/omec-project/ngap/v2"
	"github.com/omec-project/ngap/v2/aper"
	"github.com/omec-project/ngap/v2/ngapConvert"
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
	tests := []struct {
		name       string
		withoutRan bool
	}{
		{"listed on its source RAN", false},
		// A RanUe restored from the datastore with no RAN: Remove has to mark it too, or the
		// switch would list it on the target and acknowledge it.
		{"restored without a RAN", true},
	}
	for i, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, ranUe, amfUe := newReleasingUe(t, fmt.Sprintf("imsi-20893010000997%d", i),
				context.UeContextN2NormalRelease, int64(970+2*i))
			if tt.withoutRan {
				ranUe.SetRan(nil)
			}
			// What its registration gave it, and an acknowledgement carries.
			amfUe.UESecurityCapability.SetLen(2)
			amfUe.SetAllowedNssai(models.ACCESSTYPE__3_GPP_ACCESS,
				[]models.AllowedSnssai{*models.NewAllowedSnssai(*models.NewSnssai(1))})
			smContext := context.NewSmContext(1)
			smContext.SetAccessType(models.ACCESSTYPE__3_GPP_ACCESS)
			smContext.SetSmContextRef("switching-session")
			smContext.SetSmfUri(smfRemovingDuringTheSwitch(t, ranUe))
			smContext.SetSmfID("smf-test")
			amfUe.StoreSmContext(1, smContext)

			target, conn := newTargetRan(models.ACCESSTYPE__3_GPP_ACCESS)
			const newRanUeNgapID = 971
			HandlePathSwitchRequest(ctxt.Background(), target, pathSwitchRequestFor(ranUe, newRanUeNgapID, 1))

			if got := decodedReply(t, conn); !isPathSwitchFailure(got) {
				t.Errorf("the target RAN received PDU type %d, want a Path Switch Request Failure", got.Present)
			}
			if target.RanUeFindByRanUeNgapIDLocal(newRanUeNgapID) != nil {
				t.Error("the removed RanUe is on the target RAN")
			}
			if amfUe.GetRanUe(models.ACCESSTYPE__3_GPP_ACCESS) == ranUe {
				t.Error("the UE still holds the removed RanUe")
			}
		})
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
		{"from the NG-RAN node a restored context holds a copy of", func(t *testing.T, source *context.AmfRan,
			ranUe *context.RanUe, _ *context.AmfUe,
		) *context.AmfRan {
			// The node connected after the UE's context was restored, which kept the copy of
			// its RAN the stored context carried rather than this connection's.
			ranID := func() *models.GlobalRanNodeId {
				// models.NewGlobalRanNodeId ignores the PLMN it is given, so it is set here.
				id := models.NewGlobalRanNodeIdWithDefaults()
				id.SetPlmnId(*models.NewPlmnId("208", "93"))
				id.SetGNbId(*models.NewGNbId(24, "000102"))
				return id
			}
			source.RanPresent = context.RanPresentGNbId
			source.RanId = ranID()
			source.GnbId = "208:93:000102"
			ranUe.SetRan(&context.AmfRan{
				RanPresent: source.RanPresent,
				RanId:      ranID(),
				GnbId:      source.GnbId,
				AnType:     source.AnType,
			})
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
			ueTac := func() string {
				tai := amfUe.GetTai()
				return tai.GetTac()
			}
			ranUeNgapIDBefore, nccBefore, tacBefore := ranUe.RanUeNgapId, amfUe.NCC, ueTac()

			target := tt.setup(t, source, ranUe, amfUe)
			servingBefore := ranUe.ServingRan()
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
			if ranUe.ServingRan() != servingBefore {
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
			if got := ueTac(); got != wantTac {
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
	smContext.SetAccessType(models.ACCESSTYPE__3_GPP_ACCESS)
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

// ackedUeSecurityCapabilities returns the UE Security Capabilities IE of a Path Switch Request
// Acknowledge, or nil when it carries none.
func ackedUeSecurityCapabilities(t *testing.T, pdu *ngapType.NGAPPDU) *ngapType.UESecurityCapabilities {
	t.Helper()

	if pdu.Present != ngapType.NGAPPDUPresentSuccessfulOutcome {
		t.Fatalf("the target RAN received PDU type %d, want a Path Switch Request Acknowledge", pdu.Present)
	}
	for _, ie := range pdu.SuccessfulOutcome.Value.PathSwitchRequest.ProtocolIEs.List {
		if ie.Id.Value == ngapType.ProtocolIEIDUESecurityCapabilities {
			return ie.Value.UESecurityCapabilities
		}
	}
	return nil
}

// TS 33.501 6.7.3.1: the AMF sends its stored UE security capabilities only on a mismatch. When
// the target sent the stored ones, the acknowledgement leaves them out, so that the target does
// not select its algorithms again (TS 38.413 8.4.4.2).
func TestPathSwitchRequestWithTheStoredUeSecurityCapabilitiesAcksWithoutThem(t *testing.T) {
	_, ranUe, _ := pathSwitchableUe(t, "imsi-208930100009952", 952)

	target, conn := newTargetRan(models.ACCESSTYPE__3_GPP_ACCESS)
	request := withUeSecurityCapabilities(pathSwitchRequestFor(ranUe, 953, 1),
		storedNrEA, storedNrIA, storedEutraEA, storedEutraIA)

	HandlePathSwitchRequest(ctxt.Background(), target, request)

	if acked := ackedUeSecurityCapabilities(t, decodedReply(t, conn)); acked != nil {
		t.Error("the acknowledgement carries UE Security Capabilities that match the ones the target sent")
	}
}

// The UE Security Capabilities IE is mandatory in a Path Switch Request but has criticality
// ignore (TS 38.413 9.2.3.8). A request without it is processed, and since the target's
// capabilities cannot be checked, the acknowledgement carries the stored ones.
func TestPathSwitchRequestWithoutUeSecurityCapabilitiesAcksWithTheStoredOnes(t *testing.T) {
	_, ranUe, _ := pathSwitchableUe(t, "imsi-208930100009954", 954)

	target, conn := newTargetRan(models.ACCESSTYPE__3_GPP_ACCESS)
	HandlePathSwitchRequest(ctxt.Background(), target, pathSwitchRequestFor(ranUe, 955, 1))

	acked := ackedUeSecurityCapabilities(t, decodedReply(t, conn))
	if acked == nil {
		t.Fatal("the acknowledgement carries no UE Security Capabilities")
	}
	if b := acked.NRencryptionAlgorithms.Value.Bytes; len(b) == 0 || b[0] != storedNrEA {
		t.Errorf("acknowledged NR encryption algorithms = %x, want the stored %02x", b, storedNrEA)
	}
	if b := acked.EUTRAintegrityProtectionAlgorithms.Value.Bytes; len(b) == 0 || b[0] != storedEutraIA {
		t.Errorf("acknowledged E-UTRA integrity algorithms = %x, want the stored %02x", b, storedEutraIA)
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

// loadBalancedRan returns the RAN context a node reaching this AMF instance through the SCTP load
// balancer has when it ran NG Setup with another instance, or with this one before it restarted:
// the GnbId the load balancer names it by, and no access type or Global RAN Node ID. One the load
// balancer's INIT_MSG made has the Global RAN Node ID ConvertGnbIdToRanId parses (initMsgRan).
func loadBalancedRan(gnbID string) (*context.AmfRan, *ngaputil.TestConn) {
	ran := context.NewAmfRanDefault()
	ran.GnbId = gnbID
	conn := &ngaputil.TestConn{}
	ran.Conn = conn
	return ran, conn
}

// With the SCTP load balancer, the RAN contexts of the source and target nodes of an Xn handover
// may know neither node's access type nor its Global RAN Node ID. The path switch is still an
// Xn handover of the UE's 3GPP N2 connection and succeeds.
func TestPathSwitchRequestBetweenLoadBalancedRansSucceeds(t *testing.T) {
	_, ranUe, amfUe := pathSwitchableUe(t, "imsi-208930100009943", 943)
	source, _ := loadBalancedRan("208:93:000102")
	ranUe.SetRan(source)
	nccBefore := amfUe.NCC

	target, conn := loadBalancedRan("208:93:000103")
	HandlePathSwitchRequest(ctxt.Background(), target, pathSwitchRequestFor(ranUe, 944, 1))

	got := decodedReply(t, conn)
	if got.Present != ngapType.NGAPPDUPresentSuccessfulOutcome {
		t.Fatalf("the target RAN received PDU type %d, want a Path Switch Request Acknowledge", got.Present)
	}
	if ranUe.ServingRan() != target || target.RanUeFindByRanUeNgapIDLocal(944) != ranUe {
		t.Error("the acknowledged path switch did not move the RanUe to the target")
	}
	// TS 33.501 6.9.2.3.2: the target is given the next {NH, NCC} pair, which is now the UE's.
	if want := (nccBefore + 1) % 8; amfUe.NCC != want {
		t.Errorf("NCC = %d, want %d", amfUe.NCC, want)
	}
	if acked := ackedSecurityContext(t, got); acked.NextHopChainingCount.Value != int64(amfUe.NCC) ||
		!bytes.Equal(acked.NextHopNH.Value.Bytes, amfUe.NH) {
		t.Error("the acknowledgement carries an {NH, NCC} pair other than the UE's")
	}

	// The switch made the target the NG-RAN node serving the UE over 3GPP access, so the
	// procedures that follow find the UE's state by that access type. The UE's release by the
	// target, before any NAS message, completes rather than looking it up by none.
	if target.AnType != models.ACCESSTYPE__3_GPP_ACCESS {
		t.Errorf("the target's access type = %q, want %q", target.AnType, models.ACCESSTYPE__3_GPP_ACCESS)
	}
	recordDatastoreWrites(t)
	HandleUEContextReleaseComplete(ctxt.Background(), target, releaseCompletePdu(ranUe))
	if target.RanUeFindByRanUeNgapIDLocal(944) != nil || amfUe.GetRanUe(models.ACCESSTYPE__3_GPP_ACCESS) != nil {
		t.Error("the UE's release by the target did not release its NG connection")
	}
}

// A path switch whose acknowledgement cannot be built -- here for want of the Allowed NSSAI it
// must carry -- is not left as a connection the target holds pending: the AMF orders its release
// (TS 38.413 8.3.3), without advancing the UE's key chain, and the release completes.
func TestAPathSwitchThatCannotBeAcknowledgedReleasesTheConnection(t *testing.T) {
	_, ranUe, amfUe := pathSwitchableUe(t, "imsi-208930100009926", 926)
	amfUe.SetAllowedNssai(models.ACCESSTYPE__3_GPP_ACCESS, nil)
	nhBefore, nccBefore := bytes.Clone(amfUe.NH), amfUe.NCC

	target, conn := newTargetRan(models.ACCESSTYPE__3_GPP_ACCESS)
	HandlePathSwitchRequest(ctxt.Background(), target, pathSwitchRequestFor(ranUe, 927, 1))

	got := decodedReply(t, conn)
	if got.Present != ngapType.NGAPPDUPresentInitiatingMessage ||
		got.InitiatingMessage.ProcedureCode.Value != ngapType.ProcedureCodeUEContextRelease {
		t.Fatalf("the target received PDU type %d, want a UE Context Release Command", got.Present)
	}
	if ranUe.ReleaseAction != context.UeContextN2NormalRelease {
		t.Errorf("ReleaseAction = %v, want an N2 release", ranUe.ReleaseAction)
	}
	if amfUe.NCC != nccBefore || !bytes.Equal(amfUe.NH, nhBefore) {
		t.Error("the UE's {NH, NCC} pair advanced for a path switch that was not acknowledged")
	}

	recordDatastoreWrites(t)
	HandleUEContextReleaseComplete(ctxt.Background(), target, releaseCompletePdu(ranUe))
	if target.RanUeFindByRanUeNgapIDLocal(927) != nil || amfUe.GetRanUe(models.ACCESSTYPE__3_GPP_ACCESS) != nil {
		t.Error("the release of the unacknowledged connection did not complete")
	}
}

// A UE Context Release Command for a path switch that could not be acknowledged is sent only while
// the target serves the RanUe. One the target's NG Reset removed first is not sent: its UE NGAP IDs
// may already name another UE. Nor is its release recorded.
func TestAReleaseForARanUeTheTargetRemovedIsNotSent(t *testing.T) {
	_, ranUe, amfUe := pathSwitchableUe(t, "imsi-208930100009910", 910)
	target, conn := newTargetRan(models.ACCESSTYPE__3_GPP_ACCESS)
	if err := ranUe.SwitchToRan(target, 911); err != nil {
		t.Fatalf("SwitchToRan: %v", err)
	}
	if !ranUe.RemoveFromRan(target) {
		t.Fatal("the target's reset did not remove the RanUe")
	}

	if ngap_message.SendUEContextReleaseCommandWhileServedBy(ranUe, target, ranUe.Replacements(), context.UeContextReleaseUeContext,
		ngapType.CausePresentRadioNetwork, ngapType.CauseRadioNetworkPresentHoFailureInTarget5GCNgranNodeOrTargetSystem,
		0) {
		t.Error("a UE Context Release Command was sent for a RanUe the target removed")
	}
	if len(conn.Snapshot()) != 0 {
		t.Error("the target received a message for the RanUe it removed")
	}
	if ranUe.ReleaseAction == context.UeContextReleaseUeContext {
		t.Error("the release action of a command that was not sent was recorded")
	}
	if _, ok := amfUe.GetReleaseCause(models.ACCESSTYPE__3_GPP_ACCESS); ok {
		t.Error("the release cause of a command that was not sent was recorded")
	}
}

// Behind the SCTP load balancer, a path switch whose acknowledgement finds the load balancer's
// queue full, and whose release then finds it full too, waits for room only PathSwitchQueueTimeout
// each time: the UE's handler returns, free to take the UE's next message, without the
// acknowledgement or the release sent or recorded. A full queue does not mean the stream will be
// torn down, so the AMF releases the connection locally (TS 23.502 4.2.6): the RanUe leaves the
// target, and the SMF deactivates the user plane of the UE's PDU session.
func TestAPathSwitchToAFullLoadBalancerQueueReturns(t *testing.T) {
	self := context.AMF_Self()
	sctpLb, timeout := self.EnableSctpLb, ngap_message.PathSwitchQueueTimeout
	self.EnableSctpLb = true
	ngap_message.PathSwitchQueueTimeout = 50 * time.Millisecond
	t.Cleanup(func() {
		self.EnableSctpLb = sctpLb
		ngap_message.PathSwitchQueueTimeout = timeout
	})

	_, ranUe, amfUe := pathSwitchableUe(t, "imsi-208930100009912", 912)
	amfUe.State[models.ACCESSTYPE__3_GPP_ACCESS].Set(context.Registered)
	var smfRequests atomic.Int32
	smContext, _ := amfUe.SmContextFindByPDUSessionID(1)
	smContext.SetSmfUri(smfSwitchingTheSession(t, func() { smfRequests.Add(1) }))
	// The UE is registered over non-3GPP access too, with a PDU session there that this release
	// leaves alone.
	amfUe.State[models.ACCESSTYPE_NON_3_GPP_ACCESS].Set(context.Registered)
	var non3gppSmfRequests atomic.Int32
	non3gppSession := context.NewSmContext(2)
	non3gppSession.SetAccessType(models.ACCESSTYPE_NON_3_GPP_ACCESS)
	non3gppSession.SetSmContextRef("non-3gpp-session")
	non3gppSession.SetSmfUri(smfSwitchingTheSession(t, func() { non3gppSmfRequests.Add(1) }))
	non3gppSession.SetSmfID("smf-test")
	amfUe.StoreSmContext(2, non3gppSession)
	target, _ := loadBalancedRan("208:93:000106")
	target.Amf2RanMsgChan = make(chan *sdcoreAmfServer.AmfMessage) // a stream that has stopped
	nhBefore, nccBefore := bytes.Clone(amfUe.NH), amfUe.NCC

	returned := make(chan struct{})
	go func() {
		defer close(returned)
		HandlePathSwitchRequest(ctxt.Background(), target, pathSwitchRequestFor(ranUe, 913, 1))
	}()
	select {
	case <-returned:
	case <-time.After(5 * time.Second):
		// Drain the queue so that the blocked handler, and with it the cleanup that removes the
		// RanUe it holds, can finish: the test fails rather than hangs.
		go func() {
			for range target.Amf2RanMsgChan {
			}
		}()
		<-returned
		t.Fatal("the path switch was still waiting on the load balancer's full queue")
	}

	if amfUe.NCC != nccBefore || !bytes.Equal(amfUe.NH, nhBefore) {
		t.Error("the UE's {NH, NCC} pair advanced for a path switch that was not acknowledged")
	}
	if _, ok := amfUe.GetReleaseCause(models.ACCESSTYPE__3_GPP_ACCESS); ok {
		t.Error("the release cause of a command that was not sent was recorded")
	}
	if target.RanUeFindByRanUeNgapIDLocal(913) != nil || amfUe.GetRanUe(models.ACCESSTYPE__3_GPP_ACCESS) != nil {
		t.Error("the connection whose release could not be sent was not released locally")
	}
	// The path switch's, then the deactivation of the session's user plane.
	if got := smfRequests.Load(); got != 2 {
		t.Errorf("the SMF received %d requests, want 2: the path switch and the deactivation", got)
	}
	if got := non3gppSmfRequests.Load(); got != 0 {
		t.Errorf("the SMF of the PDU session over non-3GPP access received %d requests, want none", got)
	}
}

// Behind the SCTP load balancer, a Path Switch Request Failure waits for room in the load
// balancer's queue only for PathSwitchQueueTimeout, as the acknowledgement does: a rejected
// request -- here from the node already serving the UE -- returns the UE's handler, free to take
// the UE's next message, and leaves the UE where it was.
func TestARejectedPathSwitchToAFullLoadBalancerQueueReturns(t *testing.T) {
	self := context.AMF_Self()
	sctpLb, timeout := self.EnableSctpLb, ngap_message.PathSwitchQueueTimeout
	self.EnableSctpLb = true
	ngap_message.PathSwitchQueueTimeout = 50 * time.Millisecond
	t.Cleanup(func() {
		self.EnableSctpLb = sctpLb
		ngap_message.PathSwitchQueueTimeout = timeout
	})

	serving, ranUe, amfUe := pathSwitchableUe(t, "imsi-208930100009914", 914)
	serving.Amf2RanMsgChan = make(chan *sdcoreAmfServer.AmfMessage) // a stream that has stopped
	nccBefore := amfUe.NCC

	returned := make(chan struct{})
	go func() {
		defer close(returned)
		HandlePathSwitchRequest(ctxt.Background(), serving, pathSwitchRequestFor(ranUe, 915, 1))
	}()
	select {
	case <-returned:
	case <-time.After(5 * time.Second):
		go func() {
			for range serving.Amf2RanMsgChan {
			}
		}()
		<-returned
		t.Fatal("the rejected path switch was still waiting on the load balancer's full queue")
	}

	if ranUe.ServingRan() != serving || amfUe.NCC != nccBefore {
		t.Error("a rejected path switch moved the UE or advanced its key chain")
	}
}

// Behind the SCTP load balancer, a Path Switch Request Acknowledge waits for room in the load
// balancer's queue only for PathSwitchQueueTimeout, holding the RanUe: one that gets
// none is not sent, and the {NH, NCC} pair it carries is not made the UE's. A reset of the target
// that comes meanwhile waits no longer than that, and then removes the RanUe.
func TestAPathSwitchAcknowledgementForAFullLoadBalancerQueueIsNotCommitted(t *testing.T) {
	self := context.AMF_Self()
	sctpLb, timeout := self.EnableSctpLb, ngap_message.PathSwitchQueueTimeout
	self.EnableSctpLb = true
	ngap_message.PathSwitchQueueTimeout = 50 * time.Millisecond
	t.Cleanup(func() {
		self.EnableSctpLb = sctpLb
		ngap_message.PathSwitchQueueTimeout = timeout
	})

	_, ranUe, amfUe := pathSwitchableUe(t, "imsi-208930100009924", 924)
	target, _ := loadBalancedRan("208:93:000105")
	target.Amf2RanMsgChan = make(chan *sdcoreAmfServer.AmfMessage) // a stream that has stopped
	if err := ranUe.SwitchToRan(target, 925); err != nil {
		t.Fatalf("SwitchToRan: %v", err)
	}
	nhBefore, nccBefore := bytes.Clone(amfUe.NH), amfUe.NCC
	nh, ncc, err := amfUe.NextNH()
	if err != nil {
		t.Fatalf("NextNH: %v", err)
	}

	removed := make(chan bool, 1)
	committed := false
	go func() {
		time.Sleep(10 * time.Millisecond) // the reset comes while the acknowledgement waits
		removed <- ranUe.RemoveFromRan(target)
	}()
	if ngap_message.SendPathSwitchRequestAcknowledge(ranUe, target, ranUe.Replacements(), pathSwitchedSession(),
		ngapType.PDUSessionResourceReleasedListPSAck{}, nil, nh, ncc, false, nil, nil, nil,
		func() { committed = true; amfUe.SetNH(nh, ncc) }) {
		t.Error("an acknowledgement the load balancer's queue had no room for was reported sent")
	}
	if committed || amfUe.NCC != nccBefore || !bytes.Equal(amfUe.NH, nhBefore) {
		t.Error("the {NH, NCC} pair of an acknowledgement that was not sent was committed")
	}
	select {
	case ok := <-removed:
		if !ok {
			t.Error("the target's reset did not remove the RanUe")
		}
	case <-time.After(time.Second):
		t.Fatal("the target's reset was still held off after the acknowledgement gave up")
	}
}

// ackedSecurityContext returns the Security Context IE of the Path Switch Request Acknowledge pdu.
func ackedSecurityContext(t *testing.T, pdu *ngapType.NGAPPDU) *ngapType.SecurityContext {
	t.Helper()

	for _, ie := range pdu.SuccessfulOutcome.Value.PathSwitchRequest.ProtocolIEs.List {
		if ie.Id.Value == ngapType.ProtocolIEIDSecurityContext {
			return ie.Value.SecurityContext
		}
	}
	t.Fatal("the acknowledgement carries no Security Context")
	return nil
}

// A RanUe that a reset or teardown of the target removes once the switch has listed it there, and
// before it is acknowledged, is not acknowledged: the target is sent nothing, and the UE keeps its
// {NH, NCC} pair. A removal while the acknowledgement is sent waits for it
// (context.TestATargetResetDuringWhileServedByWaitsForIt).
func TestAPathSwitchForARanUeTheTargetRemovedIsNotAcknowledged(t *testing.T) {
	_, ranUe, amfUe := pathSwitchableUe(t, "imsi-208930100009947", 947)
	target, conn := newTargetRan(models.ACCESSTYPE__3_GPP_ACCESS)
	if err := ranUe.SwitchToRan(target, 948); err != nil {
		t.Fatalf("SwitchToRan: %v", err)
	}
	nhBefore, nccBefore := bytes.Clone(amfUe.NH), amfUe.NCC
	nh, ncc, err := amfUe.NextNH()
	if err != nil {
		t.Fatalf("NextNH: %v", err)
	}

	// The target's NG Reset, after the switch listed the RanUe there.
	if !ranUe.RemoveFromRan(target) {
		t.Fatal("the target's reset did not remove the RanUe")
	}
	committed := false
	if ngap_message.SendPathSwitchRequestAcknowledge(ranUe, target, ranUe.Replacements(), pathSwitchedSession(),
		ngapType.PDUSessionResourceReleasedListPSAck{}, nil, nh, ncc, false, nil, nil, nil,
		func() { committed = true; amfUe.SetNH(nh, ncc) }) {
		t.Error("a Path Switch Request Acknowledge was sent for a RanUe the target removed")
	}
	if committed {
		t.Error("the {NH, NCC} pair was committed for a RanUe the target removed")
	}
	if len(conn.Snapshot()) != 0 {
		t.Error("the target received a message for the RanUe it removed")
	}
	if amfUe.NCC != nccBefore || !bytes.Equal(amfUe.NH, nhBefore) {
		t.Error("the UE's {NH, NCC} pair advanced for a RanUe that was not acknowledged")
	}
}

// pathSwitchedSession returns a PDU Session Resource Switched List of one session, 1.
func pathSwitchedSession() ngapType.PDUSessionResourceSwitchedList {
	return ngapType.PDUSessionResourceSwitchedList{List: []ngapType.PDUSessionResourceSwitchedItem{{
		PDUSessionID:                         ngapType.PDUSessionID{Value: 1},
		PathSwitchRequestAcknowledgeTransfer: []byte{0x00},
	}}}
}

// initMsgRan returns the RAN context the SCTP load balancer's INIT_MSG makes for a node that ran NG
// Setup with another AMF instance, or with this one before it restarted: the GnbId the load
// balancer names it by, the Global RAN Node ID ConvertGnbIdToRanId parses from it, whose gNB ID has
// no bit length, and no access type.
func initMsgRan(gnbID string) (*context.AmfRan, *ngaputil.TestConn) {
	ran, conn := loadBalancedRan(gnbID)
	ran.RanId = ran.ConvertGnbIdToRanId(gnbID)
	return ran, conn
}

// A Path Switch Request from the node serving the UE is rejected when the AMF knows that node only
// through the SCTP load balancer: a restored context's copy of the node's RAN, with its gNB ID's
// bit length, and the node's load-balanced context, with only its GnbId or the Global RAN Node ID
// parsed from it, are the same node.
func TestPathSwitchRequestFromTheLoadBalancedServingNodeFails(t *testing.T) {
	tests := []struct {
		name   string
		target func(gnbID string) (*context.AmfRan, *ngaputil.TestConn)
	}{
		{"named by its GnbId", loadBalancedRan},
		{"made by the load balancer's INIT_MSG", initMsgRan},
	}
	for i, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ranUeNgapID := int64(930 + 2*i)
			_, ranUe, amfUe := pathSwitchableUe(t, fmt.Sprintf("imsi-20893010000993%d", i), ranUeNgapID)
			restoredCopy := context.NewAmfRanDefault()
			restoredCopy.RanPresent = context.RanPresentGNbId
			ranID := models.NewGlobalRanNodeIdWithDefaults()
			ranID.SetPlmnId(*models.NewPlmnId("208", "93"))
			ranID.SetGNbId(*models.NewGNbId(24, "000102"))
			restoredCopy.RanId = ranID
			restoredCopy.GnbId = "208:93:000102"
			restoredCopy.AnType = models.ACCESSTYPE__3_GPP_ACCESS
			ranUe.SetRan(restoredCopy)
			nccBefore := amfUe.NCC

			target, conn := tt.target("208:93:000102")
			HandlePathSwitchRequest(ctxt.Background(), target, pathSwitchRequestFor(ranUe, ranUeNgapID+1, 1))

			if got := decodedReply(t, conn); !isPathSwitchFailure(got) {
				t.Errorf("the requesting RAN received PDU type %d, want a Path Switch Request Failure", got.Present)
			}
			if ranUe.ServingRan() != restoredCopy {
				t.Error("the rejected request moved the RanUe to another RAN")
			}
			if amfUe.NCC != nccBefore {
				t.Errorf("NCC = %d, want %d: a rejected request advanced the key chain", amfUe.NCC, nccBefore)
			}
		})
	}
}

// failingConn is an SCTP association whose writes fail.
type failingConn struct{ ngaputil.TestConn }

func (*failingConn) Write([]byte) (int, error) { return 0, errors.New("association lost") }

// A Path Switch Request Acknowledge that cannot be sent to the target -- its write fails, or the
// target has no association -- is not reported sent, and the {NH, NCC} pair it carries is not made
// the UE's: the target was not given it.
func TestAPathSwitchAcknowledgementThatCannotBeSentIsNotCommitted(t *testing.T) {
	tests := []struct {
		name string
		conn net.Conn
	}{
		{"its write fails", &failingConn{}},
		{"the target has no association", nil},
	}
	for i, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ranUeNgapID := int64(920 + 2*i)
			_, ranUe, amfUe := pathSwitchableUe(t, fmt.Sprintf("imsi-20893010000992%d", i), ranUeNgapID)
			target, _ := newTargetRan(models.ACCESSTYPE__3_GPP_ACCESS)
			target.Conn = tt.conn
			if err := ranUe.SwitchToRan(target, ranUeNgapID+1); err != nil {
				t.Fatalf("SwitchToRan: %v", err)
			}
			nhBefore, nccBefore := bytes.Clone(amfUe.NH), amfUe.NCC
			nh, ncc, err := amfUe.NextNH()
			if err != nil {
				t.Fatalf("NextNH: %v", err)
			}

			committed := false
			if ngap_message.SendPathSwitchRequestAcknowledge(ranUe, target, ranUe.Replacements(), pathSwitchedSession(),
				ngapType.PDUSessionResourceReleasedListPSAck{}, nil, nh, ncc, false, nil, nil, nil,
				func() { committed = true; amfUe.SetNH(nh, ncc) }) {
				t.Error("an acknowledgement that could not be sent was reported sent")
			}
			if committed {
				t.Error("the {NH, NCC} pair of an acknowledgement that could not be sent was committed")
			}
			if amfUe.NCC != nccBefore || !bytes.Equal(amfUe.NH, nhBefore) {
				t.Error("the UE's {NH, NCC} pair advanced for an acknowledgement that was not sent")
			}
		})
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

// A Path Switch Request for a RanUe restored without a RAN, read from the target's own NG
// connection, is queued for the UE and acknowledged: the connection reader does not stop on the
// missing source RAN, and the switch moves the RanUe to the target.
func TestAPathSwitchRequestForAUeWithoutASourceRanThroughDispatch(t *testing.T) {
	// FetchRanUeContext refuses all traffic until the AMF has its configuration.
	self := context.AMF_Self()
	originalRcvd := self.Rcvd
	self.Rcvd = true
	t.Cleanup(func() { self.Rcvd = originalRcvd })

	_, ranUe, amfUe := pathSwitchableUe(t, "imsi-208930100009944", 944)
	ranUe.SetRan(nil)
	t.Cleanup(func() {
		if amfUe.EventChannel != nil {
			amfUe.EventChannel.Event <- "quit"
		}
	})

	conn := &ngaputil.TestConn{}
	target := self.NewAmfRan(conn)
	target.AnType = models.ACCESSTYPE__3_GPP_ACCESS
	t.Cleanup(func() { self.AmfRanPool.Delete(conn) })

	raw, err := libngap.Encoder(*pathSwitchRequestFor(ranUe, 945, 1))
	if err != nil {
		t.Fatalf("encoding the Path Switch Request: %v", err)
	}
	Dispatch(conn, raw)

	if amfUe.EventChannel == nil {
		t.Fatal("the Path Switch Request did not reach the UE's event channel")
		return
	}
	handled := make(chan struct{})
	amfUe.RunSerialized(func() { close(handled) })
	select {
	case <-handled:
	case <-time.After(5 * time.Second):
		t.Fatal("the queued Path Switch Request was never handled")
	}

	if got := decodedReply(t, conn); got.Present != ngapType.NGAPPDUPresentSuccessfulOutcome {
		t.Fatalf("the target RAN received PDU type %d, want a Path Switch Request Acknowledge", got.Present)
	}
	if ranUe.ServingRan() != target || target.RanUeFindByRanUeNgapIDLocal(945) != ranUe {
		t.Error("the acknowledged path switch did not move the RanUe to the target")
	}
}

// ngResetOf builds the NG Reset a RAN sends to reset the UE-associated logical NG-connection the
// AMF names by amfUeNgapID (TS 38.413 9.2.6.11, Reset Type "Part of NG Interface").
func ngResetOf(amfUeNgapID int64) *ngapType.NGAPPDU {
	return &ngapType.NGAPPDU{
		Present: ngapType.NGAPPDUPresentInitiatingMessage,
		InitiatingMessage: &ngapType.InitiatingMessage{
			ProcedureCode: ngapType.ProcedureCode{Value: ngapType.ProcedureCodeNGReset},
			Criticality:   ngapType.Criticality{Value: ngapType.CriticalityPresentReject},
			Value: ngapType.InitiatingMessageValue{
				Present: ngapType.InitiatingMessagePresentNGReset,
				NGReset: &ngapType.NGReset{ProtocolIEs: ngapType.ProtocolIEContainerNGResetIEs{
					List: []ngapType.NGResetIEs{
						{
							Id:          ngapType.ProtocolIEID{Value: ngapType.ProtocolIEIDCause},
							Criticality: ngapType.Criticality{Value: ngapType.CriticalityPresentIgnore},
							Value: ngapType.NGResetIEsValue{
								Present: ngapType.NGResetIEsPresentCause,
								Cause: &ngapType.Cause{
									Present: ngapType.CausePresentMisc,
									Misc:    &ngapType.CauseMisc{Value: ngapType.CauseMiscPresentUnspecified},
								},
							},
						},
						{
							Id:          ngapType.ProtocolIEID{Value: ngapType.ProtocolIEIDResetType},
							Criticality: ngapType.Criticality{Value: ngapType.CriticalityPresentReject},
							Value: ngapType.NGResetIEsValue{
								Present: ngapType.NGResetIEsPresentResetType,
								ResetType: &ngapType.ResetType{
									Present: ngapType.ResetTypePresentPartOfNGInterface,
									PartOfNGInterface: &ngapType.UEAssociatedLogicalNGConnectionList{
										List: []ngapType.UEAssociatedLogicalNGConnectionItem{
											{AMFUENGAPID: &ngapType.AMFUENGAPID{Value: amfUeNgapID}},
										},
									},
								},
							},
						},
					},
				}},
			},
		},
	}
}

// The AMF-UE-NGAP-ID is unique across the AMF, so an NG Reset from a UE's source NG-RAN node can
// name a UE that a path switch has since moved to its target. The source resets only its own
// UE-associated connections (TS 38.413 8.7.4.2.2): the UE keeps the one through its target.
func TestAnNgResetFromTheSourceLeavesAUeSwitchedAway(t *testing.T) {
	source, ranUe, amfUe := pathSwitchableUe(t, "imsi-208930100009956", 956)
	source.Conn = &ngaputil.TestConn{}

	target, conn := newTargetRan(models.ACCESSTYPE__3_GPP_ACCESS)
	HandlePathSwitchRequest(ctxt.Background(), target, pathSwitchRequestFor(ranUe, 957, 1))
	if isPathSwitchFailure(decodedReply(t, conn)) || ranUe.ServingRan() != target {
		t.Fatal("the path switch did not move the UE to the target")
	}

	HandleNGReset(source, ngResetOf(ranUe.AmfUeNgapId))

	if target.RanUeFindByRanUeNgapIDLocal(957) != ranUe {
		t.Error("the source's NG Reset took the UE's connection off its target")
	}
	if amfUe.GetRanUe(models.ACCESSTYPE__3_GPP_ACCESS) != ranUe {
		t.Error("the source's NG Reset took the UE's connection off the UE")
	}
	if context.AMF_Self().RanUeFindByAmfUeNgapIDLocal(ranUe.AmfUeNgapId) != ranUe {
		t.Error("the source's NG Reset took the UE's connection out of RanUePool")
	}
}

// countingSessionSmf points the UE's PDU session 1, over 3GPP access, at an SMF that counts its
// requests, registers the UE over 3GPP access, and returns the count.
func countingSessionSmf(t *testing.T, amfUe *context.AmfUe, meanwhile func()) *atomic.Int32 {
	t.Helper()

	amfUe.State[models.ACCESSTYPE__3_GPP_ACCESS].Set(context.Registered)
	var requests atomic.Int32
	smContext, ok := amfUe.SmContextFindByPDUSessionID(1)
	if !ok {
		t.Fatal("the UE has no PDU session 1")
	}
	smContext.SetSmfUri(smfSwitchingTheSession(t, func() {
		if requests.Add(1) == 1 && meanwhile != nil {
			meanwhile()
		}
	}))
	return &requests
}

// A Path Switch Request whose {NH, NCC} pair cannot be derived -- here from a malformed K_AMF -- is
// rejected before any SMF is asked to switch a PDU session: the UE and its user plane both stay on
// the source.
func TestAPathSwitchWhoseNhCannotBeDerivedSwitchesNoSession(t *testing.T) {
	source, ranUe, amfUe := pathSwitchableUe(t, "imsi-208930100009916", 916)
	smfRequests := countingSessionSmf(t, amfUe, nil)
	amfUe.Kamf = "not hex"
	target, conn := newTargetRan(models.ACCESSTYPE__3_GPP_ACCESS)

	HandlePathSwitchRequest(ctxt.Background(), target, pathSwitchRequestFor(ranUe, 917, 1))

	if got := decodedReply(t, conn); !isPathSwitchFailure(got) {
		t.Errorf("the target received PDU type %d, want a Path Switch Request Failure", got.Present)
	}
	if got := smfRequests.Load(); got != 0 {
		t.Errorf("the SMF received %d requests, want none: the session was switched to the target", got)
	}
	if ranUe.ServingRan() != source {
		t.Error("the rejected request moved the RanUe to the target")
	}
}

// A RanUe removed from its source -- by the source's NG Reset, here -- while the SMFs switch its
// sessions is not switched to the target, and the request is rejected; the sessions the SMFs
// switched all the same have their user plane deactivated, so that none is left pointing at a
// target that does not serve the UE.
func TestAPathSwitchForARanUeRemovedMeanwhileReleasesTheSwitchedSessions(t *testing.T) {
	source, ranUe, amfUe := pathSwitchableUe(t, "imsi-208930100009918", 918)
	smfRequests := countingSessionSmf(t, amfUe, func() {
		if !ranUe.RemoveFromRan(source) {
			t.Error("the source's reset did not remove the RanUe")
		}
	})
	target, conn := newTargetRan(models.ACCESSTYPE__3_GPP_ACCESS)

	HandlePathSwitchRequest(ctxt.Background(), target, pathSwitchRequestFor(ranUe, 919, 1))

	if got := decodedReply(t, conn); !isPathSwitchFailure(got) {
		t.Errorf("the target received PDU type %d, want a Path Switch Request Failure", got.Present)
	}
	if target.RanUeFindByRanUeNgapIDLocal(919) != nil {
		t.Error("a removed RanUe was listed on the target")
	}
	// The path switch's, then the deactivation of the session's user plane.
	if got := smfRequests.Load(); got != 2 {
		t.Errorf("the SMF received %d requests, want 2: the path switch and the deactivation", got)
	}
}

// When a reset or teardown of the target removes the RanUe after the switch listed it there and
// before its acknowledgement, the path switch, which the reset leaves without the RanUe's
// reference to its UE, still releases the sessions it switched: their user plane is deactivated.
// A UE that has another connection over 3GPP access by then keeps its sessions as they are.
func TestAPathSwitchTheTargetResetReleasesTheSwitchedSessions(t *testing.T) {
	for i, replaced := range []bool{false, true} {
		ranUeNgapID := int64(961 + 2*i)
		_, ranUe, amfUe := pathSwitchableUe(t, fmt.Sprintf("imsi-20893010000996%d", 1+2*i), ranUeNgapID)
		smfRequests := countingSessionSmf(t, amfUe, nil)
		target, conn := newTargetRan(models.ACCESSTYPE__3_GPP_ACCESS)
		if err := ranUe.SwitchToRan(target, ranUeNgapID+1); err != nil {
			t.Fatalf("SwitchToRan: %v", err)
		}

		// The target's NG Reset, after the switch listed the RanUe there.
		if !ranUe.RemoveFromRan(target) {
			t.Fatal("the target's reset did not remove the RanUe")
		}
		if ranUe.GetAmfUe() != nil {
			t.Fatal("the reset left the RanUe its reference to the UE")
		}
		if replaced {
			// The UE has connected again, over another NG-RAN node.
			other, _ := newTargetRan(models.ACCESSTYPE__3_GPP_ACCESS)
			replacement, err := other.NewRanUe(ranUeNgapID + 100)
			if err != nil {
				t.Fatalf("NewRanUe: %v", err)
			}
			t.Cleanup(func() {
				if err := replacement.Remove(); err != nil {
					t.Errorf("removing the replacement: %v", err)
				}
			})
			amfUe.AttachRanUe(replacement)
		}

		releaseUnacknowledgedPathSwitch(ctxt.Background(), target, ranUe, amfUe, ranUe.Replacements())

		if len(conn.Snapshot()) != 0 {
			t.Errorf("replaced=%t: the target was sent a release for the RanUe it removed", replaced)
		}
		want := int32(1)
		if replaced {
			want = 0
		}
		if got := smfRequests.Load(); got != want {
			t.Errorf("replaced=%t: the SMF received %d deactivation requests, want %d", replaced, got, want)
		}
	}
}

// replacingConnection attaches to amfUe a new RanUe over 3GPP access, on another NG-RAN node, as
// an Initial UE Message from the UE does, and returns it.
func replacingConnection(t *testing.T, amfUe *context.AmfUe, ranUeNgapID int64) *context.RanUe {
	t.Helper()

	other, _ := newTargetRan(models.ACCESSTYPE__3_GPP_ACCESS)
	replacement, err := other.NewRanUe(ranUeNgapID)
	if err != nil {
		t.Fatalf("NewRanUe: %v", err)
	}
	t.Cleanup(func() {
		if err := replacement.Remove(); err != nil {
			t.Errorf("removing the replacement: %v", err)
		}
	})
	amfUe.AttachRanUe(replacement)
	return replacement
}

// A RanUe that an Initial UE Message from the UE replaces as its connection while the SMFs switch
// its sessions is not switched to the target, and the request is rejected: the {NH, NCC} pair stays
// the UE's, and the sessions are left to the connection that replaced it, whose user plane is not
// deactivated.
func TestAPathSwitchForARanUeReplacedMeanwhileIsAbandoned(t *testing.T) {
	_, ranUe, amfUe := pathSwitchableUe(t, "imsi-208930100009946", 946)
	var replacement *context.RanUe
	smfRequests := countingSessionSmf(t, amfUe, func() { replacement = replacingConnection(t, amfUe, 958) })
	target, conn := newTargetRan(models.ACCESSTYPE__3_GPP_ACCESS)
	nhBefore, nccBefore := bytes.Clone(amfUe.NH), amfUe.NCC

	HandlePathSwitchRequest(ctxt.Background(), target, pathSwitchRequestFor(ranUe, 959, 1))

	if got := decodedReply(t, conn); !isPathSwitchFailure(got) {
		t.Errorf("the target received PDU type %d, want a Path Switch Request Failure", got.Present)
	}
	if target.RanUeFindByRanUeNgapIDLocal(959) != nil {
		t.Error("a replaced RanUe was switched to the target")
	}
	if amfUe.NCC != nccBefore || !bytes.Equal(amfUe.NH, nhBefore) {
		t.Error("the UE's {NH, NCC} pair advanced for a path switch of a replaced RanUe")
	}
	if amfUe.GetRanUe(models.ACCESSTYPE__3_GPP_ACCESS) != replacement {
		t.Error("the UE lost the connection that replaced the RanUe")
	}
	if got := smfRequests.Load(); got != 1 {
		t.Errorf("the SMF received %d requests, want only the path switch's", got)
	}
}

// A RanUe replaced as the UE's connection after the switch listed it on the target, and before its
// acknowledgement, is not acknowledged, and its {NH, NCC} pair is not committed. The path switch is
// then abandoned: the target is answered with a failure, and the stale RanUe is taken off it.
func TestAPathSwitchForARanUeReplacedBeforeItsAcknowledgementIsAbandoned(t *testing.T) {
	_, ranUe, amfUe := pathSwitchableUe(t, "imsi-208930100009966", 966)
	target, conn := newTargetRan(models.ACCESSTYPE__3_GPP_ACCESS)
	replacements := ranUe.Replacements()
	if err := ranUe.SwitchToRanUnlessReplaced(target, 967, replacements); err != nil {
		t.Fatalf("SwitchToRanUnlessReplaced: %v", err)
	}
	nh, ncc, err := amfUe.NextNH()
	if err != nil {
		t.Fatalf("NextNH: %v", err)
	}
	replacement := replacingConnection(t, amfUe, 968)

	committed := false
	if ngap_message.SendPathSwitchRequestAcknowledge(ranUe, target, replacements, pathSwitchedSession(),
		ngapType.PDUSessionResourceReleasedListPSAck{}, nil, nh, ncc, false, nil, nil, nil,
		func() { committed = true }) {
		t.Error("a Path Switch Request Acknowledge was sent for a replaced RanUe")
	}
	if committed {
		t.Error("the {NH, NCC} pair was committed for a replaced RanUe")
	}
	if len(conn.Snapshot()) != 0 {
		t.Fatal("the target received a message for a replaced RanUe")
	}

	abandonReplacedPathSwitch(target, ranUe, ranUe.AmfUeNgapId, 967)

	if got := decodedReply(t, conn); !isPathSwitchFailure(got) {
		t.Errorf("the target received PDU type %d, want a Path Switch Request Failure", got.Present)
	}
	if target.RanUeFindByRanUeNgapIDLocal(967) != nil {
		t.Error("the replaced RanUe was left on the target")
	}
	if amfUe.GetRanUe(models.ACCESSTYPE__3_GPP_ACCESS) != replacement {
		t.Error("abandoning the path switch took the UE's new connection")
	}
}

// A RanUe whose AMF-UE-NGAP-ID another RanUe has come to hold while the SMFs switch its sessions,
// and which is still the UE's connection, cannot be switched, and cannot be restored to the
// sessions either. It is released locally, without releasing the id the other RanUe holds, and
// the user plane of the sessions the SMFs switched is deactivated.
func TestAPathSwitchForARanUeWhoseIdAnotherHoldsReleasesItLocally(t *testing.T) {
	_, ranUe, amfUe := pathSwitchableUe(t, "imsi-208930100009975", 975)
	id := ranUe.AmfUeNgapId
	holder := &context.RanUe{AmfUeNgapId: id}
	pool := &context.AMF_Self().RanUePool
	t.Cleanup(func() { pool.CompareAndDelete(id, holder) })
	smfRequests := countingSessionSmf(t, amfUe, func() { pool.Store(id, holder) })
	target, conn := newTargetRan(models.ACCESSTYPE__3_GPP_ACCESS)

	HandlePathSwitchRequest(ctxt.Background(), target, pathSwitchRequestFor(ranUe, 976, 1))

	if got := decodedReply(t, conn); !isPathSwitchFailure(got) {
		t.Errorf("the target received PDU type %d, want a Path Switch Request Failure", got.Present)
	}
	if !ranUe.IsRemoved() || amfUe.GetRanUe(models.ACCESSTYPE__3_GPP_ACCESS) != nil {
		t.Error("the RanUe that could not be switched was not released locally")
	}
	if owner, _ := pool.Load(id); owner != holder {
		t.Error("the local release took the entry of the RanUe that holds the id")
	}
	// The path switch's, then the deactivation of the session's user plane.
	if got := smfRequests.Load(); got != 2 {
		t.Errorf("the SMF received %d requests, want 2: the path switch and the deactivation", got)
	}
}

// initialUeMessageFrom returns an Initial UE Message that names its UE by the 5G-S-TMSI of
// amfUe's GUTI, which it sets: <AMF Set ID><AMF Pointer><5G-TMSI> of the AMF's first served
// GUAMI. Its NAS PDU decodes to nothing, so the message ends once its UE is found and attached.
func initialUeMessageFrom(t *testing.T, amfUe *context.AmfUe, ranUeNgapID int64, tmsi []byte) *ngapType.NGAPPDU {
	t.Helper()

	servedGuami := context.AMF_Self().ServedGuamiList[0]
	servedPlmn := servedGuami.GetPlmnId()
	_, setID, pointer := ngapConvert.AmfIdToNgap(servedGuami.GetAmfId())
	amfUe.SetGuti(servedPlmn.GetMcc() + servedPlmn.GetMnc() + servedGuami.GetAmfId() +
		hex.EncodeToString(tmsi))

	ies := []ngapType.InitialUEMessageIEs{
		{
			Id: ngapType.ProtocolIEID{Value: ngapType.ProtocolIEIDRANUENGAPID},
			Value: ngapType.InitialUEMessageIEsValue{
				Present:     ngapType.InitialUEMessageIEsPresentRANUENGAPID,
				RANUENGAPID: &ngapType.RANUENGAPID{Value: ranUeNgapID},
			},
		},
		{
			Id: ngapType.ProtocolIEID{Value: ngapType.ProtocolIEIDNASPDU},
			Value: ngapType.InitialUEMessageIEsValue{
				Present: ngapType.InitialUEMessageIEsPresentNASPDU,
				NASPDU:  &ngapType.NASPDU{Value: aper.OctetString{0x00}},
			},
		},
		{
			Id: ngapType.ProtocolIEID{Value: ngapType.ProtocolIEIDFiveGSTMSI},
			Value: ngapType.InitialUEMessageIEsValue{
				Present: ngapType.InitialUEMessageIEsPresentFiveGSTMSI,
				FiveGSTMSI: &ngapType.FiveGSTMSI{
					AMFSetID:   ngapType.AMFSetID{Value: setID},
					AMFPointer: ngapType.AMFPointer{Value: pointer},
					FiveGTMSI:  ngapType.FiveGTMSI{Value: tmsi},
				},
			},
		},
	}
	return &ngapType.NGAPPDU{
		Present: ngapType.NGAPPDUPresentInitiatingMessage,
		InitiatingMessage: &ngapType.InitiatingMessage{
			ProcedureCode: ngapType.ProcedureCode{Value: ngapType.ProcedureCodeInitialUEMessage},
			Value: ngapType.InitiatingMessageValue{
				Present:          ngapType.InitiatingMessagePresentInitialUEMessage,
				InitialUEMessage: &ngapType.InitialUEMessage{ProtocolIEs: ngapType.ProtocolIEContainerInitialUEMessageIEs{List: ies}},
			},
		},
	}
}

// An Initial UE Message that names the UE by its 5G-S-TMSI, from another NG-RAN node, while the
// SMFs switch the UE's sessions for a path switch, replaces the path switch's RanUe as the UE's
// connection -- counted, through HandleInitialUEMessage, as a replacement -- and the path switch is
// abandoned: the target is answered with a failure, and the {NH, NCC} pair stays the UE's.
func TestAPathSwitchOvertakenByAnInitialUeMessageIsAbandoned(t *testing.T) {
	self := context.AMF_Self()
	ready := self.Rcvd
	self.Rcvd = true
	t.Cleanup(func() { self.Rcvd = ready })

	_, ranUe, amfUe := pathSwitchableUe(t, "imsi-208930100009977", 977)
	other, _ := newTargetRan(models.ACCESSTYPE__3_GPP_ACCESS)
	other.RanId = models.NewGlobalRanNodeIdWithDefaults() // it has run NG Setup
	initialUeMessage := initialUeMessageFrom(t, amfUe, 978, []byte{0x00, 0x00, 0x09, 0x77})
	smfRequests := countingSessionSmf(t, amfUe, func() {
		HandleInitialUEMessage(ctxt.Background(), other, initialUeMessage, nil)
	})
	t.Cleanup(func() {
		if replacement := other.RanUeFindByRanUeNgapID(978); replacement != nil {
			if err := replacement.Remove(); err != nil {
				t.Errorf("removing the new connection: %v", err)
			}
		}
	})
	target, conn := newTargetRan(models.ACCESSTYPE__3_GPP_ACCESS)
	nhBefore, nccBefore := bytes.Clone(amfUe.NH), amfUe.NCC

	HandlePathSwitchRequest(ctxt.Background(), target, pathSwitchRequestFor(ranUe, 979, 1))

	replacement := other.RanUeFindByRanUeNgapID(978)
	if replacement == nil || amfUe.GetRanUe(models.ACCESSTYPE__3_GPP_ACCESS) != replacement {
		t.Fatal("the Initial UE Message did not make the UE's new connection")
	}
	if got := decodedReply(t, conn); !isPathSwitchFailure(got) {
		t.Errorf("the target received PDU type %d, want a Path Switch Request Failure", got.Present)
	}
	if target.RanUeFindByRanUeNgapIDLocal(979) != nil {
		t.Error("the replaced RanUe was switched to the target")
	}
	if amfUe.NCC != nccBefore || !bytes.Equal(amfUe.NH, nhBefore) {
		t.Error("the UE's {NH, NCC} pair advanced for a path switch the UE's new connection overtook")
	}
	if got := smfRequests.Load(); got != 1 {
		t.Errorf("the SMF received %d requests, want only the path switch's", got)
	}
}

// A path switch whose UE is removed as a whole once the target's reset has removed its RanUe -- its
// context has moved to another AMF instance, say, which owns its sessions and its stored context
// now -- leaves them to that instance: no SMF is asked to deactivate a session, and nothing is
// stored.
func TestAPathSwitchOfARemovedUeReleasesNothing(t *testing.T) {
	_, ranUe, amfUe := pathSwitchableUe(t, "imsi-208930100009990", 990)
	smfRequests := countingSessionSmf(t, amfUe, nil)
	target, _ := newTargetRan(models.ACCESSTYPE__3_GPP_ACCESS)
	if err := ranUe.SwitchToRan(target, 991); err != nil {
		t.Fatalf("SwitchToRan: %v", err)
	}
	if !ranUe.RemoveFromRan(target) {
		t.Fatal("the target's reset did not remove the RanUe")
	}
	amfUe.Remove()

	releaseSwitchedSessionsLocally(ctxt.Background(), target, ranUe, amfUe)

	if got := smfRequests.Load(); got != 0 {
		t.Errorf("the SMF received %d requests for a removed UE, want none", got)
	}
}

// Dispatch queues an Initial UE Message that names a UE the AMF holds by its 5G-S-TMSI on the UE's
// event channel, and its NAS message is handled there, in order: queued again, it would run after
// work that came later, and a full queue would stop the channel's only consumer for good.
func TestTheNasMessageOfAnInitialUeMessageDispatchedForAKnownUeIsHandledInOrder(t *testing.T) {
	self := context.AMF_Self()
	ready := self.Rcvd
	self.Rcvd = true
	t.Cleanup(func() { self.Rcvd = ready })

	_, _, amfUe := pathSwitchableUe(t, "imsi-208930100009992", 992)
	conn := &mockConn{}
	ran := self.NewAmfRan(conn)
	ran.AnType = models.ACCESSTYPE__3_GPP_ACCESS
	ran.RanId = models.NewGlobalRanNodeIdWithDefaults() // it has run NG Setup
	t.Cleanup(func() {
		if ranUe := ran.RanUeFindByRanUeNgapID(993); ranUe != nil {
			if err := ranUe.Remove(); err != nil {
				t.Errorf("removing the new connection: %v", err)
			}
		}
		self.AmfRanPool.Delete(conn)
	})
	buf, err := libngap.Encoder(*initialUeMessageFrom(t, amfUe, 993, []byte{0x00, 0x00, 0x09, 0x92}))
	if err != nil {
		t.Fatalf("encoding the Initial UE Message: %v", err)
	}

	// The UE's other work holds its event channel while the message is dispatched, and more
	// work is queued behind the message.
	busy, release := make(chan struct{}), make(chan struct{})
	amfUe.RunSerialized(func() {
		close(busy)
		<-release
	})
	<-busy
	Dispatch(conn, buf)
	queuedBehind := make(chan int, 1)
	amfUe.RunSerialized(func() { queuedBehind <- len(amfUe.EventChannel.Message) })
	close(release)

	select {
	case queued := <-queuedBehind:
		if queued != 0 {
			t.Errorf("%d messages were queued behind later work: the NAS message was queued again", queued)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the work queued behind the Initial UE Message never ran")
	}
	if ranUe := ran.RanUeFindByRanUeNgapID(993); ranUe == nil || amfUe.GetRanUe(models.ACCESSTYPE__3_GPP_ACCESS) != ranUe {
		t.Error("the Initial UE Message did not make the UE's new connection")
	}
}

// A path switch that could not be acknowledged, and whose UE Context Release Command was sent,
// leaves the deactivation of the switched sessions' user plane to UE Context Release Complete. A
// reset of the target that removes the RanUe instead, which no Release Complete then finds, does
// it in its place.
func TestATargetResetAfterAPathSwitchReleaseReleasesTheSwitchedSessions(t *testing.T) {
	_, ranUe, amfUe := pathSwitchableUe(t, "imsi-208930100009994", 994)
	smfRequests := countingSessionSmf(t, amfUe, nil)
	target, conn := newTargetRan(models.ACCESSTYPE__3_GPP_ACCESS)
	if err := ranUe.SwitchToRan(target, 996); err != nil {
		t.Fatalf("SwitchToRan: %v", err)
	}

	releaseUnacknowledgedPathSwitch(ctxt.Background(), target, ranUe, amfUe, ranUe.Replacements())
	if len(conn.Snapshot()) == 0 {
		t.Fatal("the UE Context Release Command was not sent")
	}
	if got := smfRequests.Load(); got != 0 {
		t.Fatalf("the SMF received %d requests before the release completed, want none", got)
	}

	// The target's NG Reset, before it answers the command.
	if !ranUe.RemoveFromRan(target) {
		t.Fatal("the target's reset did not remove the RanUe")
	}
	deadline := time.Now().Add(5 * time.Second)
	for smfRequests.Load() == 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if got := smfRequests.Load(); got != 1 {
		t.Errorf("the SMF received %d deactivation requests after the target's reset, want 1", got)
	}
}

// When the target answers the UE Context Release Command of a path switch that could not be
// acknowledged, UE Context Release Complete deactivates the switched sessions' user plane, once:
// the RanUe's removal there does not do it again.
func TestAPathSwitchReleaseCompletedByTheTargetDeactivatesTheSessionsOnce(t *testing.T) {
	_, ranUe, amfUe := pathSwitchableUe(t, "imsi-208930100009997", 997)
	smfRequests := countingSessionSmf(t, amfUe, nil)
	target, _ := newTargetRan(models.ACCESSTYPE__3_GPP_ACCESS)
	if err := ranUe.SwitchToRan(target, 998); err != nil {
		t.Fatalf("SwitchToRan: %v", err)
	}
	releaseUnacknowledgedPathSwitch(ctxt.Background(), target, ranUe, amfUe, ranUe.Replacements())

	HandleUEContextReleaseComplete(ctxt.Background(), target, releaseCompletePdu(ranUe))

	if !ranUe.IsRemoved() {
		t.Fatal("UE Context Release Complete did not remove the RanUe")
	}
	// Anything the removal started has had time to reach the SMF.
	handled := make(chan struct{})
	amfUe.RunSerialized(func() { close(handled) })
	<-handled
	time.Sleep(50 * time.Millisecond)
	if got := smfRequests.Load(); got != 1 {
		t.Errorf("the SMF received %d deactivation requests, want 1", got)
	}
}

// A reset of the target that removes the RanUe of a path switch release before the target's UE
// Context Release Complete arrives deactivates the switched sessions' user plane in its place.
// The Release Complete that comes after does not do it again.
func TestAPathSwitchReleaseCompletedAfterTheTargetsResetDeactivatesTheSessionsOnce(t *testing.T) {
	_, ranUe, amfUe := pathSwitchableUe(t, "imsi-208930100009984", 984)
	smfRequests := countingSessionSmf(t, amfUe, nil)
	target, _ := newTargetRan(models.ACCESSTYPE__3_GPP_ACCESS)
	if err := ranUe.SwitchToRan(target, 985); err != nil {
		t.Fatalf("SwitchToRan: %v", err)
	}
	releaseUnacknowledgedPathSwitch(ctxt.Background(), target, ranUe, amfUe, ranUe.Replacements())
	complete, id := releaseCompletePdu(ranUe), ranUe.AmfUeNgapId // while the RanUe still has its ids

	if !ranUe.RemoveFromRan(target) {
		t.Fatal("the target's reset did not remove the RanUe")
	}
	deadline := time.Now().Add(5 * time.Second)
	for smfRequests.Load() == 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	// The Release Complete the target sent before its reset arrives after it, and finds the RanUe
	// by its ids, as one in flight could.
	context.AMF_Self().RanUePool.Store(id, ranUe)
	t.Cleanup(func() { context.AMF_Self().RanUePool.CompareAndDelete(id, ranUe) })
	HandleUEContextReleaseComplete(ctxt.Background(), target, complete)

	handled := make(chan struct{})
	amfUe.RunSerialized(func() { close(handled) })
	<-handled
	time.Sleep(50 * time.Millisecond)
	if got := smfRequests.Load(); got != 1 {
		t.Errorf("the SMF received %d deactivation requests, want 1", got)
	}
}
