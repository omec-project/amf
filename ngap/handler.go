// Copyright (C) 2022-2026 Intel Corporation
// SPDX-FileCopyrightText: 2021 Open Networking Foundation <info@opennetworking.org>
// Copyright 2019 free5GC.org
//
// SPDX-License-Identifier: Apache-2.0
//

package ngap

import (
	ctxt "context"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"

	"github.com/omec-project/amf/consumer"
	"github.com/omec-project/amf/context"
	"github.com/omec-project/amf/factory"
	gmm_message "github.com/omec-project/amf/gmm/message"
	"github.com/omec-project/amf/lawfulintercept"
	"github.com/omec-project/amf/logger"
	"github.com/omec-project/amf/metrics"
	"github.com/omec-project/amf/nas"
	ngap_message "github.com/omec-project/amf/ngap/message"
	"github.com/omec-project/amf/ngapconv"
	"github.com/omec-project/amf/producer/callback"
	"github.com/omec-project/amf/protos/sdcoreAmfServer"
	"github.com/omec-project/amf/util"
	"github.com/omec-project/nas/v2/nasMessage"
	libngap "github.com/omec-project/ngap/v2"
	"github.com/omec-project/ngap/v2/aper"
	"github.com/omec-project/ngap/v2/ngapConvert"
	"github.com/omec-project/ngap/v2/ngapType"
	"github.com/omec-project/openapi/v2/models"
	mi "github.com/omec-project/util/metricinfo"
)

// The datastore writes of a UE-initiated deregistration's release, as variables so a test can
// see which one ran. The UE pool alone cannot tell a stored context from a deleted one; the
// second also removes the UE, since the two must happen together.
var (
	storeContextInDB            = context.StoreContextInDB
	removeUeAndDeleteItsContext = context.RemoveUeAndDeleteItsContext
)

func findRanUeByRanNgapID(ran *context.AmfRan, ranUENGAPID *ngapType.RANUENGAPID) *context.RanUe {
	if ranUENGAPID == nil {
		ran.Log.Errorln("RANUENGAPID is nil")
		return nil
	}
	return ran.RanUeFindByRanUeNgapID(ranUENGAPID.Value)
}

func findRanUeByAmfNgapID(ran *context.AmfRan, aMFUENGAPID *ngapType.AMFUENGAPID) *context.RanUe {
	if aMFUENGAPID == nil {
		ran.Log.Errorln("AMFUENGAPID is nil")
		return nil
	}
	return context.AMF_Self().RanUeFindByAmfUeNgapID(aMFUENGAPID.Value)
}

// smContextUpdateErrorCause returns the cause in the SMF's SmContextUpdateError, and whether the
// response carries one.
func smContextUpdateErrorCause(resp *models.UpdateSmContext400Response) (string, bool) {
	errJSON, ok := resp.GetJsonDataOk()
	if !ok {
		return "", false
	}
	problem := errJSON.GetError()
	cause, ok := problem.GetCauseOk()
	if !ok {
		return "", false
	}
	return *cause, true
}

// recordUnknownSmContext records a RAN message that named a PDU session this AMF holds no SM
// context for. Every place in this file that reaches that condition comes through here, so that
// what the AMF does about it is decided once.
//
// It deliberately does not try to resolve the condition, because neither route is open. The
// session management function cannot be told: its URI lives in the SM context that is missing.
// And the session cannot be released RAN-side by this element alone: TS 38.413 clause 9.2.1.3
// carries the PDU Session Resource Release Command Transfer as mandatory in that message, and
// clause 9.3.4.12 declares that IE transparent to the AMF - so the AMF relays one the SMF
// authored rather than writing its own.
//
// So the obligation is to leave the condition discoverable instead of dropping it: the counter
// says how often and for which message, and the log line names the UE and the session. A RAN
// holding a tunnel and an SMF holding a pending session are then both findable, which is what
// this element can honestly offer.
//
// A caller must not carry on to the session management function with the context it just failed
// to find: SendUpdateSmContextRequest reads the SMF's URI out of it while opening its trace
// span, before it builds anything, so a nil one ends the process rather than the message. No
// caller does.
func recordUnknownSmContext(ranUe *context.RanUe, message string, pduSessionID int32) {
	metrics.IncrementUnknownSmContext(message)

	// Nil-safe on purpose: this function exists because a missing pointer was dropped silently,
	// and it must not become a second one.
	log := logger.NgapLog
	if ranUe != nil && ranUe.Log != nil {
		log = ranUe.Log
	}

	log.Errorf("SmContext[PDU Session ID:%d] not found, named by %s", pduSessionID, message)
}

func FetchRanUeContext(ran *context.AmfRan, message *ngapType.NGAPPDU) (*context.RanUe, *ngapType.AMFUENGAPID) {
	amfSelf := context.AMF_Self()

	var rANUENGAPID *ngapType.RANUENGAPID
	var aMFUENGAPID *ngapType.AMFUENGAPID
	var fiveGSTMSI *ngapType.FiveGSTMSI
	var ranUe *context.RanUe

	if !amfSelf.Rcvd {
		logger.NgapLog.Errorln("AMF not ready to handle signalling traffic")
		return nil, nil
	}
	if message == nil {
		ran.Log.Errorln("NGAP Message is nil")
		return nil, nil
	}
	switch message.Present {
	case ngapType.NGAPPDUPresentInitiatingMessage:
		initiatingMessage := message.InitiatingMessage
		if initiatingMessage == nil {
			ran.Log.Errorln("initiatingMessage is nil")
			return nil, nil
		}
		switch initiatingMessage.ProcedureCode.Value {
		case ngapType.ProcedureCodeNGSetup:
		case ngapType.ProcedureCodeInitialUEMessage:
			ngapMsg := initiatingMessage.Value.InitialUEMessage
			if ngapMsg == nil {
				ran.Log.Errorln("initialUEMessage is nil")
				return nil, nil
			}
			for i := 0; i < len(ngapMsg.ProtocolIEs.List); i++ {
				ie := ngapMsg.ProtocolIEs.List[i]
				switch ie.Id.Value {
				case ngapType.ProtocolIEIDRANUENGAPID:
					rANUENGAPID = ie.Value.RANUENGAPID
					ran.Log.Debugln("decode IE RanUeNgapID")
					if rANUENGAPID == nil {
						ran.Log.Errorln("ranUeNgapID is nil")
						return nil, nil
					}
				case ngapType.ProtocolIEIDFiveGSTMSI: // optional, reject
					fiveGSTMSI = ie.Value.FiveGSTMSI
					ran.Log.Debugln("decode IE 5G-S-TMSI")
				}
			}
			ranUe = findRanUeByRanNgapID(ran, rANUENGAPID)
			if ranUe == nil {
				var err error

				if fiveGSTMSI != nil && rANUENGAPID != nil {
					servedGuami := amfSelf.ServedGuamiList[0]

					// <5G-S-TMSI> := <AMF Set ID><AMF Pointer><5G-TMSI>
					// GUAMI := <MCC><MNC><AMF Region ID><AMF Set ID><AMF Pointer>
					// 5G-GUTI := <GUAMI><5G-TMSI>
					tmpReginID, _, _ := ngapConvert.AmfIdToNgap(servedGuami.GetAmfId())
					amfID := ngapConvert.AmfIdToModels(tmpReginID, fiveGSTMSI.AMFSetID.Value, fiveGSTMSI.AMFPointer.Value)

					tmsi := hex.EncodeToString(fiveGSTMSI.FiveGTMSI.Value)

					servedPlmn := servedGuami.GetPlmnId()
					guti := servedPlmn.GetMcc() + servedPlmn.GetMnc() + amfID + tmsi

					// TODO: invoke Namf_Communication_UEContextTransfer if serving AMF has changed since
					// last Registration Request procedure
					// Described in TS 23.502 4.2.2.2.2 step 4 (without UDSF deployment)

					if amfUe, ok := amfSelf.AmfUeFindByGuti(guti); ok {
						ranUe, err = ran.NewRanUe(rANUENGAPID.Value)
						if err != nil {
							ran.Log.Errorf("NewRanUe Error: %+v", err)
						}
						ranUe.Log.Warnf("known UE [GUTI: %s]", guti)
						amfUe.AttachRanUe(ranUe)
					}
				}
			}

		case ngapType.ProcedureCodeUplinkNASTransport:
			ngapMsg := initiatingMessage.Value.UplinkNASTransport
			if ngapMsg == nil {
				ran.Log.Errorln("UplinkNasTransport is nil")
				return nil, nil
			}
			for i := 0; i < len(ngapMsg.ProtocolIEs.List); i++ {
				ie := ngapMsg.ProtocolIEs.List[i]
				switch ie.Id.Value {
				case ngapType.ProtocolIEIDRANUENGAPID:
					rANUENGAPID = ie.Value.RANUENGAPID
					ran.Log.Debugln("decode IE RanUeNgapID")
					if rANUENGAPID == nil {
						ran.Log.Errorln("RanUeNgapID is nil")
						return nil, nil
					}
				case ngapType.ProtocolIEIDAMFUENGAPID:
					aMFUENGAPID = ie.Value.AMFUENGAPID
				}
			}
			ranUe = findRanUeByRanNgapID(ran, rANUENGAPID)
		case ngapType.ProcedureCodeHandoverCancel:
			ngapMsg := initiatingMessage.Value.HandoverCancel
			for i := 0; i < len(ngapMsg.ProtocolIEs.List); i++ {
				ie := ngapMsg.ProtocolIEs.List[i]
				switch ie.Id.Value {
				case ngapType.ProtocolIEIDRANUENGAPID:
					rANUENGAPID = ie.Value.RANUENGAPID
					ran.Log.Debugln("decode IE RanUeNgapID")
					if rANUENGAPID == nil {
						ran.Log.Errorln("RANUENGAPID is nil")
						return nil, nil
					}
				case ngapType.ProtocolIEIDAMFUENGAPID:
					aMFUENGAPID = ie.Value.AMFUENGAPID
				}
			}
			ranUe = findRanUeByRanNgapID(ran, rANUENGAPID)
		case ngapType.ProcedureCodeUEContextReleaseRequest:
			ngapMsg := initiatingMessage.Value.UEContextReleaseRequest
			for i := 0; i < len(ngapMsg.ProtocolIEs.List); i++ {
				ie := ngapMsg.ProtocolIEs.List[i]
				switch ie.Id.Value {
				case ngapType.ProtocolIEIDAMFUENGAPID:
					aMFUENGAPID = ie.Value.AMFUENGAPID
					ran.Log.Debugln("decode IE AmfUeNgapID")
					if aMFUENGAPID == nil {
						ran.Log.Errorln("AMFUENGAPID is nil")
						return nil, nil
					}
				case ngapType.ProtocolIEIDRANUENGAPID:
					rANUENGAPID = ie.Value.RANUENGAPID
					ran.Log.Debugln("decode IE RanUeNgapID")
					if rANUENGAPID == nil {
						ran.Log.Errorln("RANUENGAPID is nil")
						return nil, nil
					}
				}
			}
			ranUe = findRanUeByAmfNgapID(ran, aMFUENGAPID)
			if ranUe == nil {
				ranUe = findRanUeByRanNgapID(ran, rANUENGAPID)
			}
		case ngapType.ProcedureCodeNASNonDeliveryIndication:
			ngapMsg := initiatingMessage.Value.NASNonDeliveryIndication
			for i := 0; i < len(ngapMsg.ProtocolIEs.List); i++ {
				ie := ngapMsg.ProtocolIEs.List[i]
				switch ie.Id.Value {
				case ngapType.ProtocolIEIDRANUENGAPID:
					rANUENGAPID = ie.Value.RANUENGAPID
					ran.Log.Debugln("decode IE RanUeNgapID")
					if rANUENGAPID == nil {
						ran.Log.Errorln("RANUENGAPID is nil")
						return nil, nil
					}
				case ngapType.ProtocolIEIDAMFUENGAPID:
					aMFUENGAPID = ie.Value.AMFUENGAPID
				}
			}
			ranUe = findRanUeByRanNgapID(ran, rANUENGAPID)
		case ngapType.ProcedureCodeLocationReportingFailureIndication:
		case ngapType.ProcedureCodeErrorIndication:
		case ngapType.ProcedureCodeUERadioCapabilityInfoIndication:
			ngapMsg := initiatingMessage.Value.UERadioCapabilityInfoIndication
			for i := 0; i < len(ngapMsg.ProtocolIEs.List); i++ {
				ie := ngapMsg.ProtocolIEs.List[i]
				switch ie.Id.Value {
				case ngapType.ProtocolIEIDRANUENGAPID:
					rANUENGAPID = ie.Value.RANUENGAPID
					ran.Log.Debugln("decode IE RanUeNgapID")
					if rANUENGAPID == nil {
						ran.Log.Errorln("RANUENGAPID is nil")
						return nil, nil
					}
				case ngapType.ProtocolIEIDAMFUENGAPID:
					aMFUENGAPID = ie.Value.AMFUENGAPID
				}
			}
			ranUe = findRanUeByRanNgapID(ran, rANUENGAPID)

		case ngapType.ProcedureCodeHandoverNotification:
			ngapMsg := initiatingMessage.Value.HandoverNotification
			for i := 0; i < len(ngapMsg.ProtocolIEs.List); i++ {
				ie := ngapMsg.ProtocolIEs.List[i]
				switch ie.Id.Value {
				case ngapType.ProtocolIEIDRANUENGAPID:
					rANUENGAPID = ie.Value.RANUENGAPID
					ran.Log.Debugln("decode IE RanUeNgapID")
					if rANUENGAPID == nil {
						ran.Log.Errorln("RANUENGAPID is nil")
						return nil, nil
					}
				case ngapType.ProtocolIEIDAMFUENGAPID:
					aMFUENGAPID = ie.Value.AMFUENGAPID
				}
			}
			ranUe = findRanUeByRanNgapID(ran, rANUENGAPID)
		case ngapType.ProcedureCodeHandoverPreparation:
			ngapMsg := initiatingMessage.Value.HandoverPreparation
			for i := 0; i < len(ngapMsg.ProtocolIEs.List); i++ {
				ie := ngapMsg.ProtocolIEs.List[i]
				switch ie.Id.Value {
				case ngapType.ProtocolIEIDRANUENGAPID:
					rANUENGAPID = ie.Value.RANUENGAPID
					ran.Log.Debugln("decode IE RanUeNgapID")
					if rANUENGAPID == nil {
						ran.Log.Errorln("RANUENGAPID is nil")
						return nil, nil
					}
				case ngapType.ProtocolIEIDAMFUENGAPID:
					aMFUENGAPID = ie.Value.AMFUENGAPID
				}
			}
			ranUe = findRanUeByRanNgapID(ran, rANUENGAPID)
		case ngapType.ProcedureCodeRANConfigurationUpdate:
		case ngapType.ProcedureCodeRRCInactiveTransitionReport:
		case ngapType.ProcedureCodePDUSessionResourceNotify:
			ngapMsg := initiatingMessage.Value.PDUSessionResourceNotify
			for i := 0; i < len(ngapMsg.ProtocolIEs.List); i++ {
				ie := ngapMsg.ProtocolIEs.List[i]
				switch ie.Id.Value {
				case ngapType.ProtocolIEIDRANUENGAPID:
					rANUENGAPID = ie.Value.RANUENGAPID
					ran.Log.Debugln("decode IE RanUeNgapID")
					if rANUENGAPID == nil {
						ran.Log.Errorln("RANUENGAPID is nil")
						return nil, nil
					}
				case ngapType.ProtocolIEIDAMFUENGAPID:
					aMFUENGAPID = ie.Value.AMFUENGAPID
				}
			}
			ranUe = findRanUeByRanNgapID(ran, rANUENGAPID)

		case ngapType.ProcedureCodePathSwitchRequest:
			ngapMsg := initiatingMessage.Value.PathSwitchRequest
			for i := 0; i < len(ngapMsg.ProtocolIEs.List); i++ {
				ie := ngapMsg.ProtocolIEs.List[i]
				switch ie.Id.Value {
				case ngapType.ProtocolIEIDSourceAMFUENGAPID:
					aMFUENGAPID = ie.Value.SourceAMFUENGAPID
					ran.Log.Debugln("decode IE AmfUeNgapID")
					if aMFUENGAPID == nil {
						ran.Log.Errorln("AMFUENGAPID is nil")
						return nil, nil
					}
				}
			}
			ranUe = findRanUeByAmfNgapID(ran, aMFUENGAPID)
		case ngapType.ProcedureCodeLocationReport:
		case ngapType.ProcedureCodeUplinkUEAssociatedNRPPaTransport:
		case ngapType.ProcedureCodeUplinkRANConfigurationTransfer:
		case ngapType.ProcedureCodePDUSessionResourceModifyIndication:
			ngapMsg := initiatingMessage.Value.PDUSessionResourceModifyIndication
			for i := 0; i < len(ngapMsg.ProtocolIEs.List); i++ {
				ie := ngapMsg.ProtocolIEs.List[i]
				switch ie.Id.Value {
				case ngapType.ProtocolIEIDAMFUENGAPID:
					aMFUENGAPID = ie.Value.AMFUENGAPID
					ran.Log.Debugln("decode IE AmfUeNgapID")
					if aMFUENGAPID == nil {
						ran.Log.Errorln("AMFUENGAPID is nil")
						return nil, nil
					}
				}
			}
			ranUe = findRanUeByAmfNgapID(ran, aMFUENGAPID)
		case ngapType.ProcedureCodeCellTrafficTrace:
		case ngapType.ProcedureCodeUplinkRANStatusTransfer:
		case ngapType.ProcedureCodeUplinkNonUEAssociatedNRPPaTransport:
		}

	case ngapType.NGAPPDUPresentSuccessfulOutcome:
		successfulOutcome := message.SuccessfulOutcome
		if successfulOutcome == nil {
			ran.Log.Errorln("successfulOutcome is nil")
			return nil, nil
		}

		switch successfulOutcome.ProcedureCode.Value {
		case ngapType.ProcedureCodeNGReset:
		case ngapType.ProcedureCodeUEContextRelease:
			ngapMsg := successfulOutcome.Value.UEContextRelease
			for i := 0; i < len(ngapMsg.ProtocolIEs.List); i++ {
				ie := ngapMsg.ProtocolIEs.List[i]
				switch ie.Id.Value {
				case ngapType.ProtocolIEIDAMFUENGAPID:
					aMFUENGAPID = ie.Value.AMFUENGAPID
					ran.Log.Debugln("decode IE AmfUeNgapID")
					if aMFUENGAPID == nil {
						ran.Log.Errorln("AMFUENGAPID is nil")
						return nil, nil
					}
				}
			}
			ranUe = findRanUeByAmfNgapID(ran, aMFUENGAPID)

		case ngapType.ProcedureCodePDUSessionResourceRelease:
			ngapMsg := successfulOutcome.Value.PDUSessionResourceRelease
			for i := 0; i < len(ngapMsg.ProtocolIEs.List); i++ {
				ie := ngapMsg.ProtocolIEs.List[i]
				switch ie.Id.Value {
				case ngapType.ProtocolIEIDRANUENGAPID:
					rANUENGAPID = ie.Value.RANUENGAPID
					ran.Log.Debugln("decode IE RanUeNgapID")
					if rANUENGAPID == nil {
						ran.Log.Errorln("RANUENGAPID is nil")
						return nil, nil
					}
				case ngapType.ProtocolIEIDAMFUENGAPID:
					aMFUENGAPID = ie.Value.AMFUENGAPID
				}
			}
			ranUe = findRanUeByRanNgapID(ran, rANUENGAPID)

		case ngapType.ProcedureCodeUERadioCapabilityCheck:
		case ngapType.ProcedureCodeAMFConfigurationUpdate:
		case ngapType.ProcedureCodeInitialContextSetup:
			ngapMsg := successfulOutcome.Value.InitialContextSetup
			for i := 0; i < len(ngapMsg.ProtocolIEs.List); i++ {
				ie := ngapMsg.ProtocolIEs.List[i]
				switch ie.Id.Value {
				case ngapType.ProtocolIEIDRANUENGAPID:
					rANUENGAPID = ie.Value.RANUENGAPID
					ran.Log.Debugln("decode IE RanUeNgapID")
					if rANUENGAPID == nil {
						ran.Log.Errorln("RANUENGAPID is nil")
						return nil, nil
					}
				case ngapType.ProtocolIEIDAMFUENGAPID:
					aMFUENGAPID = ie.Value.AMFUENGAPID
				}
			}
			ranUe = findRanUeByRanNgapID(ran, rANUENGAPID)

		case ngapType.ProcedureCodeUEContextModification:
			ngapMsg := successfulOutcome.Value.UEContextModification
			for i := 0; i < len(ngapMsg.ProtocolIEs.List); i++ {
				ie := ngapMsg.ProtocolIEs.List[i]
				switch ie.Id.Value {
				case ngapType.ProtocolIEIDRANUENGAPID:
					rANUENGAPID = ie.Value.RANUENGAPID
					ran.Log.Debugln("decode IE RanUeNgapID")
					if rANUENGAPID == nil {
						ran.Log.Errorln("RANUENGAPID is nil")
						return nil, nil
					}
				case ngapType.ProtocolIEIDAMFUENGAPID:
					aMFUENGAPID = ie.Value.AMFUENGAPID
				}
			}
			ranUe = findRanUeByRanNgapID(ran, rANUENGAPID)

		case ngapType.ProcedureCodePDUSessionResourceSetup:
			ngapMsg := successfulOutcome.Value.PDUSessionResourceSetup
			for i := 0; i < len(ngapMsg.ProtocolIEs.List); i++ {
				ie := ngapMsg.ProtocolIEs.List[i]
				switch ie.Id.Value {
				case ngapType.ProtocolIEIDRANUENGAPID:
					rANUENGAPID = ie.Value.RANUENGAPID
					ran.Log.Debugln("decode IE RanUeNgapID")
					if rANUENGAPID == nil {
						ran.Log.Errorln("RANUENGAPID is nil")
						return nil, nil
					}
				case ngapType.ProtocolIEIDAMFUENGAPID:
					aMFUENGAPID = ie.Value.AMFUENGAPID
				}
			}
			ranUe = findRanUeByRanNgapID(ran, rANUENGAPID)

		case ngapType.ProcedureCodePDUSessionResourceModify:
			ngapMsg := successfulOutcome.Value.PDUSessionResourceModify
			for i := 0; i < len(ngapMsg.ProtocolIEs.List); i++ {
				ie := ngapMsg.ProtocolIEs.List[i]
				switch ie.Id.Value {
				case ngapType.ProtocolIEIDRANUENGAPID:
					rANUENGAPID = ie.Value.RANUENGAPID
					ran.Log.Debugln("decode IE RanUeNgapID")
					if rANUENGAPID == nil {
						ran.Log.Errorln("RANUENGAPID is nil")
						return nil, nil
					}
				case ngapType.ProtocolIEIDAMFUENGAPID:
					aMFUENGAPID = ie.Value.AMFUENGAPID
				}
			}
			ranUe = findRanUeByRanNgapID(ran, rANUENGAPID)

		case ngapType.ProcedureCodeHandoverResourceAllocation:
			ngapMsg := successfulOutcome.Value.HandoverResourceAllocation
			for i := 0; i < len(ngapMsg.ProtocolIEs.List); i++ {
				ie := ngapMsg.ProtocolIEs.List[i]
				switch ie.Id.Value {
				case ngapType.ProtocolIEIDAMFUENGAPID:
					aMFUENGAPID = ie.Value.AMFUENGAPID
					ran.Log.Debugln("decode IE AmfUeNgapID")
					if aMFUENGAPID == nil {
						ran.Log.Errorln("AMFUENGAPID is nil")
						return nil, nil
					}
				}
			}
			ranUe = findRanUeByAmfNgapID(ran, aMFUENGAPID)
		}
	case ngapType.NGAPPDUPresentUnsuccessfulOutcome:
		unsuccessfulOutcome := message.UnsuccessfulOutcome
		if unsuccessfulOutcome == nil {
			ran.Log.Errorln("unsuccessfulOutcome is nil")
			return nil, nil
		}
		switch unsuccessfulOutcome.ProcedureCode.Value {
		case ngapType.ProcedureCodeAMFConfigurationUpdate:
		case ngapType.ProcedureCodeInitialContextSetup:
			ngapMsg := unsuccessfulOutcome.Value.InitialContextSetup
			for i := 0; i < len(ngapMsg.ProtocolIEs.List); i++ {
				ie := ngapMsg.ProtocolIEs.List[i]
				switch ie.Id.Value {
				case ngapType.ProtocolIEIDRANUENGAPID:
					rANUENGAPID = ie.Value.RANUENGAPID
					ran.Log.Debugln("decode IE RanUeNgapID")
					if rANUENGAPID == nil {
						ran.Log.Errorln("RANUENGAPID is nil")
						return nil, nil
					}
				case ngapType.ProtocolIEIDAMFUENGAPID:
					aMFUENGAPID = ie.Value.AMFUENGAPID
				}
			}
			ranUe = findRanUeByRanNgapID(ran, rANUENGAPID)

		case ngapType.ProcedureCodeUEContextModification:
			ngapMsg := unsuccessfulOutcome.Value.UEContextModification
			for i := 0; i < len(ngapMsg.ProtocolIEs.List); i++ {
				ie := ngapMsg.ProtocolIEs.List[i]
				switch ie.Id.Value {
				case ngapType.ProtocolIEIDRANUENGAPID:
					rANUENGAPID = ie.Value.RANUENGAPID
					ran.Log.Debugln("decode IE RanUeNgapID")
					if rANUENGAPID == nil {
						ran.Log.Errorln("RANUENGAPID is nil")
						return nil, nil
					}
				case ngapType.ProtocolIEIDAMFUENGAPID:
					aMFUENGAPID = ie.Value.AMFUENGAPID
				}
			}
			ranUe = findRanUeByRanNgapID(ran, rANUENGAPID)

		case ngapType.ProcedureCodeHandoverResourceAllocation:
			ngapMsg := unsuccessfulOutcome.Value.HandoverResourceAllocation
			for i := 0; i < len(ngapMsg.ProtocolIEs.List); i++ {
				ie := ngapMsg.ProtocolIEs.List[i]
				switch ie.Id.Value {
				case ngapType.ProtocolIEIDAMFUENGAPID:
					aMFUENGAPID = ie.Value.AMFUENGAPID
					ran.Log.Debugln("decode IE AmfUeNgapID")
					if aMFUENGAPID == nil {
						ran.Log.Errorln("AMFUENGAPID is nil")
						return nil, nil
					}
				}
			}
			ranUe = findRanUeByAmfNgapID(ran, aMFUENGAPID)
		}
	}
	return ranUe, aMFUENGAPID
}

func HandleNGSetupRequest(ran *context.AmfRan, message *ngapType.NGAPPDU) {
	var globalRANNodeID *ngapType.GlobalRANNodeID
	var rANNodeName *ngapType.RANNodeName
	var supportedTAList *ngapType.SupportedTAList
	var pagingDRX *ngapType.PagingDRX

	var cause ngapType.Cause

	if message == nil {
		ran.Log.Errorln("NGAP Message is nil")
		return
	}
	sendResponse := false
	// The tracking areas this setup replaces, and the identity they were published under, kept
	// so their exported state can be retired once the RAN's lock is released - RetireDepartedTacs
	// takes the read lock through statsSnapshot, which cannot be acquired from inside the write
	// lock held below.
	var departedTAList []context.SupportedTAI
	var previousName, previousGnbIP string
	shouldSend := func() bool {
		ran.LockRanState()
		defer ran.UnlockRanState()

		// Captured before the RAN Node Name IE below can rename the RAN: the gauge's id label
		// is this name, and a rename means nothing ever writes the old one again.
		previousName = ran.Name
		previousGnbIP = ran.GnbIp

		initiatingMessage := message.InitiatingMessage
		if initiatingMessage == nil {
			ran.Log.Errorln("InitiatingMessage is nil")
			return false
		}
		nGSetupRequest := initiatingMessage.Value.NGSetup
		if nGSetupRequest == nil {
			ran.Log.Errorln("NGSetupRequest is nil")
			return false
		}
		ran.Log.Infoln("handle NG Setup request")
		for i := 0; i < len(nGSetupRequest.ProtocolIEs.List); i++ {
			ie := nGSetupRequest.ProtocolIEs.List[i]
			switch ie.Id.Value {
			case ngapType.ProtocolIEIDGlobalRANNodeID:
				globalRANNodeID = ie.Value.GlobalRANNodeID
				ran.Log.Debugln("decode IE GlobalRANNodeID")
				if globalRANNodeID == nil {
					ran.Log.Errorln("GlobalRANNodeID is nil")
					return false
				}
			case ngapType.ProtocolIEIDSupportedTAList:
				supportedTAList = ie.Value.SupportedTAList
				ran.Log.Debugln("decode IE SupportedTAList")
				if supportedTAList == nil {
					ran.Log.Errorln("SupportedTAList is nil")
					return false
				}
			case ngapType.ProtocolIEIDRANNodeName:
				rANNodeName = ie.Value.RANNodeName
				ran.Log.Debugln("decode IE RANNodeName")
				if rANNodeName == nil {
					ran.Log.Errorln("RANNodeName is nil")
					return false
				}
			case ngapType.ProtocolIEIDDefaultPagingDRX:
				pagingDRX = ie.Value.DefaultPagingDRX
				ran.Log.Debugln("decode IE DefaultPagingDRX")
				if pagingDRX == nil {
					ran.Log.Errorln("DefaultPagingDRX is nil")
					return false
				}
			}
		}
		if globalRANNodeID != nil {
			if err := ran.SetRanId(globalRANNodeID); err != nil {
				ran.Log.Errorf("%v", err)
				cause.Present = ngapType.CausePresentMisc
				cause.Misc = &ngapType.CauseMisc{
					Value: ngapType.CauseMiscPresentUnspecified,
				}
				return true
			}
		}

		if rANNodeName != nil {
			ran.Name = rANNodeName.Value
		}
		if pagingDRX != nil {
			ran.Log.Debugf("PagingDRX[%d]", pagingDRX.Value)
		}
		if supportedTAList == nil {
			ran.Log.Warnln("NG-Setup failure: SupportedTAList is missing")
			cause.Present = ngapType.CausePresentMisc
			cause.Misc = &ngapType.CauseMisc{Value: ngapType.CauseMiscPresentUnspecified}
			// The RAN Node Name IE above may already have renamed ran, but this failure
			// leaves ran.SupportedTAList untouched: publish it as "departed" so
			// RetireDepartedTacs still retires the old name's series on a rename, and
			// is a no-op otherwise since the TAC list did not actually change.
			if len(ran.SupportedTAList) != 0 {
				departedTAList = make([]context.SupportedTAI, len(ran.SupportedTAList))
				copy(departedTAList, ran.SupportedTAList)
			}
			return true
		}

		// Clearing any existing contents of ran.SupportedTAList
		if len(ran.SupportedTAList) != 0 {
			departedTAList = make([]context.SupportedTAI, len(ran.SupportedTAList))
			copy(departedTAList, ran.SupportedTAList)
			ran.SupportedTAList = context.NewSupportedTAIList()
		}

		for i := 0; i < len(supportedTAList.List); i++ {
			supportedTAItem := supportedTAList.List[i]
			tac := hex.EncodeToString(supportedTAItem.TAC.Value)
			// RATInformation is an optional Rel-18 extension on SupportedTAItem
			// (3GPP TS 38.413). When present it classifies this TAC's RAT
			// (e.g. NRLEO/NRMEO/NRGEO/NROTHERSAT) and lets later registration
			// flows assign an orbit-specific ue.RatType. Copy the value out
			// so the long-lived RAN context does not retain the decoded PDU.
			var ratInformation *ngapType.RATInformation
			if supportedTAItem.IEExtensions != nil {
				if found := supportedTAItem.IEExtensions.FindRATInformation(); found != nil {
					ratInformation = &ngapType.RATInformation{Value: found.Value}
				}
			}
			capOfSupportTai := cap(ran.SupportedTAList)
			for j := 0; j < len(supportedTAItem.BroadcastPLMNList.List); j++ {
				supportedTAI := context.NewSupportedTAI()
				supportedTAI.Tai.SetTac(tac)
				supportedTAI.RatInformation = ratInformation
				broadcastPLMNItem := supportedTAItem.BroadcastPLMNList.List[j]
				plmnId, err := ngapconv.PlmnIdToModels(broadcastPLMNItem.PLMNIdentity)
				if err != nil {
					ran.Log.Errorf("decode supported TA PLMN failed: %+v", err)
					continue
				}
				plmnIdCopy := plmnId
				supportedTAI.Tai.SetPlmnId(plmnIdCopy)
				capOfSNssaiList := cap(supportedTAI.SNssaiList)
				for k := 0; k < len(broadcastPLMNItem.TAISliceSupportList.List); k++ {
					tAISliceSupportItem := broadcastPLMNItem.TAISliceSupportList.List[k]
					if len(supportedTAI.SNssaiList) < capOfSNssaiList {
						snssai, err := ngapconv.SNssaiToModels(tAISliceSupportItem.SNSSAI)
						if err != nil {
							ran.Log.Errorf("decode supported TA S-NSSAI failed: %+v", err)
							continue
						}
						supportedTAI.SNssaiList = append(supportedTAI.SNssaiList, snssai)
					} else {
						break
					}
				}
				ran.Log.Debugf("PLMN_ID %+v TAC %s", plmnId, tac)
				if len(ran.SupportedTAList) < capOfSupportTai {
					ran.SupportedTAList = append(ran.SupportedTAList, supportedTAI)
				} else {
					break
				}
			}
		}

		if len(ran.SupportedTAList) == 0 {
			ran.Log.Warnln("NG-Setup failure: No supported TA exist in NG-Setup request")
			cause.Present = ngapType.CausePresentMisc
			cause.Misc = &ngapType.CauseMisc{
				Value: ngapType.CauseMiscPresentUnspecified,
			}
		} else {
			var found bool
			taiList := make([]models.Tai, len(context.AMF_Self().SupportTaiLists))
			copy(taiList, context.AMF_Self().SupportTaiLists)
			for i := range taiList {
				taiList[i].SetTac(util.TACConfigToModels(taiList[i].GetTac()))
				ran.Log.Infof("Supported Tai List in AMF Plmn: %v, Tac: 0x%v Tac: %v", taiList[i].GetPlmnId(), taiList[i].GetTac(), context.AMF_Self().SupportTaiLists[i].GetTac())
			}

			for i, tai := range ran.SupportedTAList {
				if context.InTaiList(tai.Tai, taiList) {
					ran.Log.Debugf("SERVED_TAI_INDEX[%d]", i)
					found = true
					break
				}
			}
			if !found {
				ran.Log.Warnln("NG-Setup failure: Cannot find Served TAI in AMF")
				cause.Present = ngapType.CausePresentMisc
				cause.Misc = &ngapType.CauseMisc{
					Value: ngapType.CauseMiscPresentUnknownPLMNOrSNPN,
				}
			}
		}

		sendResponse = cause.Present == ngapType.CausePresentNothing
		return true
	}()
	if !shouldSend {
		return
	}

	// Replacing the list is only half of it: the gauge is written from the list, so a tracking
	// area that has just left it would never be written again and would keep its last sample for
	// ever. This is outside the "did the setup succeed" question below, because the list is
	// replaced before the AMF decides that - and a refused setup is the case where nothing writes
	// the gauge at all.
	ran.RetireDepartedTacs(previousName, previousGnbIP, departedTAList)

	ran.RLockRanState()
	gnbID := ran.GnbId
	ran.RUnlockRanState()

	if sendResponse {
		ngap_message.SendNGSetupResponse(ran)
		// send nf(gnb) status notification
		gnbStatus := mi.MetricEvent{
			EventType: mi.CNfStatusEvt,
			NfStatusData: mi.CNfStatus{
				NfType:   mi.NfTypeGnb,
				NfStatus: mi.NfStatusConnected,
				NfName:   gnbID,
			},
		}
		if *factory.AmfConfig.Configuration.KafkaInfo.EnableKafka {
			if err := metrics.StatWriter.PublishNfStatusEvent(gnbStatus); err != nil {
				ran.Log.Errorf("Could not publish NfStatusEvent: %v", err)
			}
		}
	} else {
		ngap_message.SendNGSetupFailure(ran, cause)
	}
}

func HandleUplinkNasTransport(ctx ctxt.Context, ran *context.AmfRan, message *ngapType.NGAPPDU) {
	var aMFUENGAPID *ngapType.AMFUENGAPID
	var rANUENGAPID *ngapType.RANUENGAPID
	var nASPDU *ngapType.NASPDU
	var userLocationInformation *ngapType.UserLocationInformation

	if message == nil {
		ran.Log.Errorln("NGAP Message is nil")
		return
	}

	initiatingMessage := message.InitiatingMessage
	if initiatingMessage == nil {
		ran.Log.Errorln("Initiating Message is nil")
		return
	}

	uplinkNasTransport := initiatingMessage.Value.UplinkNASTransport
	if uplinkNasTransport == nil {
		ran.Log.Errorln("UplinkNasTransport is nil")
		return
	}
	ran.Log.Infoln("handle Uplink Nas Transport")

	for i := 0; i < len(uplinkNasTransport.ProtocolIEs.List); i++ {
		ie := uplinkNasTransport.ProtocolIEs.List[i]
		switch ie.Id.Value {
		case ngapType.ProtocolIEIDAMFUENGAPID:
			aMFUENGAPID = ie.Value.AMFUENGAPID
			ran.Log.Debugln("decode IE AmfUeNgapID")
			if aMFUENGAPID == nil {
				ran.Log.Errorln("AmfUeNgapID is nil")
				return
			}
		case ngapType.ProtocolIEIDRANUENGAPID:
			rANUENGAPID = ie.Value.RANUENGAPID
			ran.Log.Debugln("decode IE RanUeNgapID")
			if rANUENGAPID == nil {
				ran.Log.Errorln("RanUeNgapID is nil")
				return
			}
		case ngapType.ProtocolIEIDNASPDU:
			nASPDU = ie.Value.NASPDU
			ran.Log.Debugln("decode IE NasPdu")
			if nASPDU == nil {
				ran.Log.Errorln("nASPDU is nil")
				return
			}
		case ngapType.ProtocolIEIDUserLocationInformation:
			userLocationInformation = ie.Value.UserLocationInformation
			ran.Log.Debugln("decode IE UserLocationInformation")
			if userLocationInformation == nil {
				ran.Log.Errorln("UserLocationInformation is nil")
				return
			}
		}
	}

	if rANUENGAPID == nil {
		ran.Log.Errorln("RANUENGAPID IE missing from UplinkNasTransport")
		return
	}
	if aMFUENGAPID == nil {
		ran.Log.Errorln("AMFUENGAPID IE missing from UplinkNasTransport")
		return
	}
	if nASPDU == nil {
		ran.Log.Errorln("NASPDU IE missing from UplinkNasTransport")
		return
	}

	ranUe := findRanUeByRanNgapID(ran, rANUENGAPID)
	if ranUe == nil {
		ran.Log.Errorf("No UE Context[RanUeNgapID: %d]", rANUENGAPID.Value)
		return
	}

	ranUe.SetRan(ran)
	amfUe := ranUe.AmfUe
	if amfUe == nil {
		err := ranUe.Remove()
		if err != nil {
			ran.Log.Errorln(err.Error())
		}
		ran.Log.Errorf("No UE Context of RanUe with RANUENGAPID[%d] AMFUENGAPID[%d] ",
			rANUENGAPID.Value, aMFUENGAPID.Value)
		return
	}

	ranUe.Log.Infof("Uplink NAS Transport (RAN UE NGAP ID: %d)", ranUe.RanUeNgapId)

	if userLocationInformation != nil {
		ranUe.UpdateLocation(userLocationInformation)
	}

	nas.HandleNAS(ctx, ranUe, ngapType.ProcedureCodeUplinkNASTransport, nASPDU.Value)
}

func HandleNGReset(ran *context.AmfRan, message *ngapType.NGAPPDU) {
	var cause *ngapType.Cause
	var resetType *ngapType.ResetType

	if message == nil {
		ran.Log.Errorln("NGAP Message is nil")
		return
	}
	initiatingMessage := message.InitiatingMessage
	if initiatingMessage == nil {
		ran.Log.Errorln("Initiating Message is nil")
		return
	}
	nGReset := initiatingMessage.Value.NGReset
	if nGReset == nil {
		ran.Log.Errorln("NGReset is nil")
		return
	}

	ran.Log.Infoln("handle NG Reset")

	for _, ie := range nGReset.ProtocolIEs.List {
		switch ie.Id.Value {
		case ngapType.ProtocolIEIDCause:
			cause = ie.Value.Cause
			ran.Log.Debugln("decode IE Cause")
			if cause == nil {
				ran.Log.Errorln("Cause is nil")
				return
			}
		case ngapType.ProtocolIEIDResetType:
			resetType = ie.Value.ResetType
			ran.Log.Debugln("decode IE ResetType")
			if resetType == nil {
				ran.Log.Errorln("ResetType is nil")
				return
			}
		}
	}
	if resetType == nil {
		ran.Log.Errorln("ResetType is missing")
		return
	}

	printAndGetCause(ran, cause)

	switch resetType.Present {
	case ngapType.ResetTypePresentNGInterface:
		ran.Log.Debugln("resetType Present: NG Interface")
		ran.RemoveAllUeInRan()
		ngap_message.SendNGResetAcknowledge(ran, nil, nil)
	case ngapType.ResetTypePresentPartOfNGInterface:
		ran.Log.Debugln("resetType Present: Part of NG Interface")

		partOfNGInterface := resetType.PartOfNGInterface
		if partOfNGInterface == nil {
			ran.Log.Errorln("PartOfNGInterface is nil")
			return
		}

		var ranUe *context.RanUe

		for _, ueAssociatedLogicalNGConnectionItem := range partOfNGInterface.List {
			ranUe = nil
			if ueAssociatedLogicalNGConnectionItem.AMFUENGAPID != nil {
				ran.Log.Debugf("AmfUeNgapID[%d]", ueAssociatedLogicalNGConnectionItem.AMFUENGAPID.Value)
				// The AMF-UE-NGAP-ID is unique across the AMF, so this may find a UE on another
				// RAN, after a handover say; RemoveFromRan below leaves such a UE alone.
				ranUe = findRanUeByAmfNgapID(ran, ueAssociatedLogicalNGConnectionItem.AMFUENGAPID)
			} else if ueAssociatedLogicalNGConnectionItem.RANUENGAPID != nil {
				ran.Log.Debugf("RanUeNgapID[%d]", ueAssociatedLogicalNGConnectionItem.RANUENGAPID.Value)
				ranUe = ran.RanUeFindByRanUeNgapID(ueAssociatedLogicalNGConnectionItem.RANUENGAPID.Value)
			}

			if ranUe == nil {
				ran.Log.Warnln("Cannot not find UE Context")
				if ueAssociatedLogicalNGConnectionItem.AMFUENGAPID != nil {
					ran.Log.Warnf("AmfUeNgapID[%d]", ueAssociatedLogicalNGConnectionItem.AMFUENGAPID.Value)
				}
				if ueAssociatedLogicalNGConnectionItem.RANUENGAPID != nil {
					ran.Log.Warnf("RanUeNgapID[%d]", ueAssociatedLogicalNGConnectionItem.RANUENGAPID.Value)
				}
				continue
			}

			// Only while this RAN still serves the UE: an NG Reset concerns the UE associations of
			// its own NG interface (TS 38.413 8.7.4.2.2), and a UE a path switch has moved to another
			// RAN, before or while this reset is handled, keeps its connection there. The item is
			// still acknowledged, as an unknown association would be.
			if !ranUe.RemoveFromRan(ran) {
				ran.Log.Warnf("AmfUeNgapID[%d] is not served by this RAN; not resetting it", ranUe.AmfUeNgapId)
			}
		}
		ngap_message.SendNGResetAcknowledge(ran, partOfNGInterface, nil)
	default:
		ran.Log.Warnf("Invalid ResetType[%d]", resetType.Present)
	}
}

func HandleNGResetAcknowledge(ran *context.AmfRan, message *ngapType.NGAPPDU) {
	var uEAssociatedLogicalNGConnectionList *ngapType.UEAssociatedLogicalNGConnectionList
	var criticalityDiagnostics *ngapType.CriticalityDiagnostics

	if message == nil {
		ran.Log.Errorln("NGAP Message is nil")
		return
	}
	successfulOutcome := message.SuccessfulOutcome
	if successfulOutcome == nil {
		ran.Log.Errorln("SuccessfulOutcome is nil")
		return
	}
	nGResetAcknowledge := successfulOutcome.Value.NGReset
	if nGResetAcknowledge == nil {
		ran.Log.Errorln("NGResetAcknowledge is nil")
		return
	}

	ran.Log.Infoln("handle NG Reset Acknowledge")

	for _, ie := range nGResetAcknowledge.ProtocolIEs.List {
		switch ie.Id.Value {
		case ngapType.ProtocolIEIDUEAssociatedLogicalNGConnectionList:
			uEAssociatedLogicalNGConnectionList = ie.Value.UEAssociatedLogicalNGConnectionList
		case ngapType.ProtocolIEIDCriticalityDiagnostics:
			criticalityDiagnostics = ie.Value.CriticalityDiagnostics
		}
	}

	if uEAssociatedLogicalNGConnectionList != nil {
		ran.Log.Debugf("%d UE association(s) has been reset", len(uEAssociatedLogicalNGConnectionList.List))
		for i, item := range uEAssociatedLogicalNGConnectionList.List {
			if item.AMFUENGAPID != nil && item.RANUENGAPID != nil {
				ran.Log.Debugf("%d: AmfUeNgapID[%d] RanUeNgapID[%d]", i+1, item.AMFUENGAPID.Value, item.RANUENGAPID.Value)
			} else if item.AMFUENGAPID != nil {
				ran.Log.Debugf("%d: AmfUeNgapID[%d] RanUeNgapID[-1]", i+1, item.AMFUENGAPID.Value)
			} else if item.RANUENGAPID != nil {
				ran.Log.Debugf("%d: AmfUeNgapID[-1] RanUeNgapID[%d]", i+1, item.RANUENGAPID.Value)
			}
		}
	}

	if criticalityDiagnostics != nil {
		printCriticalityDiagnostics(ran, criticalityDiagnostics)
	}
}

func HandleUEContextReleaseComplete(ctx ctxt.Context, ran *context.AmfRan, message *ngapType.NGAPPDU) {
	var aMFUENGAPID *ngapType.AMFUENGAPID
	var rANUENGAPID *ngapType.RANUENGAPID
	var userLocationInformation *ngapType.UserLocationInformation
	var infoOnRecommendedCellsAndRANNodesForPaging *ngapType.InfoOnRecommendedCellsAndRANNodesForPaging
	var pDUSessionResourceList *ngapType.PDUSessionResourceListCxtRelCpl
	var criticalityDiagnostics *ngapType.CriticalityDiagnostics

	if message == nil {
		ran.Log.Errorln("NGAP Message is nil")
		return
	}
	successfulOutcome := message.SuccessfulOutcome
	if successfulOutcome == nil {
		ran.Log.Errorln("SuccessfulOutcome is nil")
		return
	}
	uEContextReleaseComplete := successfulOutcome.Value.UEContextRelease
	if uEContextReleaseComplete == nil {
		ran.Log.Errorln("NGResetAcknowledge is nil")
		return
	}

	ran.Log.Infoln("handle UE Context Release Complete")

	for _, ie := range uEContextReleaseComplete.ProtocolIEs.List {
		switch ie.Id.Value {
		case ngapType.ProtocolIEIDAMFUENGAPID:
			aMFUENGAPID = ie.Value.AMFUENGAPID
			ran.Log.Debugln("decode IE AmfUeNgapID")
			if aMFUENGAPID == nil {
				ran.Log.Errorln("AmfUeNgapID is nil")
				return
			}
		case ngapType.ProtocolIEIDRANUENGAPID:
			rANUENGAPID = ie.Value.RANUENGAPID
			ran.Log.Debugln("decode IE RanUeNgapID")
			if rANUENGAPID == nil {
				ran.Log.Errorln("RanUeNgapID is nil")
				return
			}
		case ngapType.ProtocolIEIDUserLocationInformation:
			userLocationInformation = ie.Value.UserLocationInformation
			ran.Log.Debugln("decode IE UserLocationInformation")
		case ngapType.ProtocolIEIDInfoOnRecommendedCellsAndRANNodesForPaging:
			infoOnRecommendedCellsAndRANNodesForPaging = ie.Value.InfoOnRecommendedCellsAndRANNodesForPaging
			ran.Log.Debugln("decode IE InfoOnRecommendedCellsAndRANNodesForPaging")
			if infoOnRecommendedCellsAndRANNodesForPaging != nil {
				ran.Log.Warnln("IE infoOnRecommendedCellsAndRANNodesForPaging is not support")
			}
		case ngapType.ProtocolIEIDPDUSessionResourceListCxtRelCpl:
			pDUSessionResourceList = ie.Value.PDUSessionResourceListCxtRelCpl
			ran.Log.Debugln("decode IE PDUSessionResourceList")
		case ngapType.ProtocolIEIDCriticalityDiagnostics:
			criticalityDiagnostics = ie.Value.CriticalityDiagnostics
			ran.Log.Debugln("decode IE CriticalityDiagnostics")
		}
	}

	if aMFUENGAPID == nil {
		ran.Log.Errorln("AMFUENGAPID IE missing from UEContextReleaseComplete")
		return
	}

	ranUe := findRanUeByAmfNgapID(ran, aMFUENGAPID)
	if ranUe == nil {
		ran.Log.Errorf("No RanUe Context[AmfUeNgapID: %d]", aMFUENGAPID.Value)
		cause := ngapType.Cause{
			Present: ngapType.CausePresentRadioNetwork,
			RadioNetwork: &ngapType.CauseRadioNetwork{
				Value: ngapType.CauseRadioNetworkPresentUnknownLocalUENGAPID,
			},
		}
		ngap_message.SendErrorIndication(ran, nil, nil, &cause, nil)
		return
	}

	// This release is completed here, unless a reset or teardown of the RAN has removed the RanUe
	// already, and with it taken on what the release was left to do (releaseUnacknowledgedPathSwitch).
	// The UE is taken in the same step: a reset that removes the RanUe after it detaches the RanUe
	// from its UE, and no longer does the release's work, which this handler then does for the UE.
	amfUe, claimed := ranUe.ClaimRemovalWork()
	if !claimed {
		ran.Log.Infof("release UE Context: RanUe[AmfUeNgapId: %d] was removed by a reset of its RAN, which "+
			"completes its release", ranUe.AmfUeNgapId)
		return
	}
	if userLocationInformation != nil {
		ranUe.UpdateLocation(userLocationInformation)
	}
	if criticalityDiagnostics != nil {
		printCriticalityDiagnostics(ran, criticalityDiagnostics)
	}

	ranUe.SetRan(ran)
	if amfUe == nil {
		ran.Log.Infof("release UE Context: RanUe[AmfUeNgapId: %d]", ranUe.AmfUeNgapId)
		context.DetachSourceUeTargetUe(ranUe)
		err := ranUe.Remove()
		if err != nil {
			ran.Log.Errorln(err.Error())
		}
		return
	}
	if currentRanUe := amfUe.GetRanUe(ran.AccessType()); currentRanUe != nil && currentRanUe != ranUe {
		ran.Log.Infof("release UE Context for stale RanUe[AmfUeNgapId: %d]; keeping current RanUe[AmfUeNgapId: %d]",
			ranUe.AmfUeNgapId, currentRanUe.AmfUeNgapId)
		context.DetachSourceUeTargetUe(ranUe)
		err := ranUe.Remove()
		if err != nil {
			ran.Log.Errorln(err.Error())
		}
		return
	}
	// TODO: AMF shall, if supported, store it and may use it for subsequent paging
	if infoOnRecommendedCellsAndRANNodesForPaging != nil {
		amfUe.InfoOnRecommendedCellsAndRanNodesForPaging = new(context.InfoOnRecommendedCellsAndRanNodesForPaging)

		recommendedCells := &amfUe.InfoOnRecommendedCellsAndRanNodesForPaging.RecommendedCells
		for _, item := range infoOnRecommendedCellsAndRANNodesForPaging.RecommendedCellsForPaging.RecommendedCellList.List {
			recommendedCell := context.RecommendedCell{}
			skipRecommendedCell := false

			switch item.NGRANCGI.Present {
			case ngapType.NGRANCGIPresentNRCGI:
				recommendedCell.NgRanCGI.Present = context.NgRanCgiPresentNRCGI
				recommendedCell.NgRanCGI.NRCGI = new(models.Ncgi)
				plmnID, err := ngapconv.PlmnIdToModels(item.NGRANCGI.NRCGI.PLMNIdentity)
				if err != nil {
					ran.Log.Errorf("decode recommended NR CGI PLMN failed: %+v", err)
					skipRecommendedCell = true
					break
				}
				plmnIDCopy := plmnID
				recommendedCell.NgRanCGI.NRCGI.SetPlmnId(plmnIDCopy)
				recommendedCell.NgRanCGI.NRCGI.SetNrCellId(ngapConvert.BitStringToHex(&item.NGRANCGI.NRCGI.NRCellIdentity.Value))
			case ngapType.NGRANCGIPresentEUTRACGI:
				recommendedCell.NgRanCGI.Present = context.NgRanCgiPresentEUTRACGI
				recommendedCell.NgRanCGI.EUTRACGI = new(models.Ecgi)
				plmnID, err := ngapconv.PlmnIdToModels(item.NGRANCGI.EUTRACGI.PLMNIdentity)
				if err != nil {
					ran.Log.Errorf("decode recommended EUTRA CGI PLMN failed: %+v", err)
					skipRecommendedCell = true
					break
				}
				plmnIDCopy := plmnID
				recommendedCell.NgRanCGI.EUTRACGI.SetPlmnId(plmnIDCopy)
				recommendedCell.NgRanCGI.EUTRACGI.SetEutraCellId(ngapConvert.BitStringToHex(
					&item.NGRANCGI.EUTRACGI.EUTRACellIdentity.Value))
			}

			if skipRecommendedCell {
				continue
			}

			if item.TimeStayedInCell != nil {
				recommendedCell.TimeStayedInCell = new(int64)
				*recommendedCell.TimeStayedInCell = *item.TimeStayedInCell
			}

			*recommendedCells = append(*recommendedCells, recommendedCell)
		}

		recommendedRanNodes := &amfUe.InfoOnRecommendedCellsAndRanNodesForPaging.RecommendedRanNodes
		ranNodeList := infoOnRecommendedCellsAndRANNodesForPaging.RecommendRANNodesForPaging.RecommendedRANNodeList.List
		for _, item := range ranNodeList {
			recommendedRanNode := context.RecommendRanNode{}

			switch item.AMFPagingTarget.Present {
			case ngapType.AMFPagingTargetPresentGlobalRANNodeID:
				recommendedRanNode.Present = context.RecommendRanNodePresentRanNode
				recommendedRanNode.GlobalRanNodeId = new(models.GlobalRanNodeId)
				// TODO: Convert item.AMFPagingTarget.GlobalRANNodeID with
				// globalRanNodeID, err := ngapconv.RanIdToModels(item.AMFPagingTarget.GlobalRANNodeID),
				// handle err, then assign recommendedRanNode.GlobalRanNodeId = &globalRanNodeID.
			case ngapType.AMFPagingTargetPresentTAI:
				recommendedRanNode.Present = context.RecommendRanNodePresentTAI
				tai, err := ngapconv.TaiToModels(*item.AMFPagingTarget.TAI)
				if err != nil {
					ran.Log.Errorf("decode recommended paging TAI failed: %+v", err)
					continue
				}
				recommendedRanNode.Tai = &tai
			}
			*recommendedRanNodes = append(*recommendedRanNodes, recommendedRanNode)
		}
	}

	// for each pduSessionID invoke Nsmf_PDUSession_UpdateSMContext Request
	var cause context.CauseAll
	if tmp, exist := amfUe.GetReleaseCause(ran.AccessType()); exist {
		if tmp != nil {
			cause = *tmp
		}
	}
	if amfUe.GetOnGoing(ran.AccessType()).Procedure == context.OnGoingProcedureN2Handover {
		ranUe.Log.Infof("Setting target UE on going procedure to nothing after N2 Handover")
		amfUe.SetOnGoing(ran.AccessType(), &context.OnGoingProcedureWithPrio{
			Procedure: context.OnGoingProcedureNothing,
		})
	} else {
		if amfUe.State[ran.AccessType()].Is(context.Registered) {
			ranUe.Log.Infoln("Rel Ue Context in GMM-Registered")
			if pDUSessionResourceList != nil {
				for _, pduSessionReourceItem := range pDUSessionResourceList.List {
					pduSessionID := int32(pduSessionReourceItem.PDUSessionID.Value)
					smContext, ok := amfUe.SmContextFindByPDUSessionID(pduSessionID)
					if !ok {
						recordUnknownSmContext(ranUe, "UEContextReleaseComplete", pduSessionID)
						continue
					}
					response, _, _, err := consumer.SendUpdateSmContextDeactivateUpCnxState(ctx, amfUe, smContext, cause)
					if err != nil {
						ran.Log.Errorf("Send Update SmContextDeactivate UpCnxState Error[%s]", err.Error())
					} else if response == nil {
						ran.Log.Errorln("Send Update SmContextDeactivate UpCnxState Error")
					}
				}
			} else {
				ranUe.Log.Infoln("Pdu Session IDs not received from gNB, Releasing the UE Context with SMF using local context")
				deactivateUpOfPduSessionsOn(ctx, ran, amfUe, ran.AccessType(), cause)
			}
		}
	}

	// Remove UE N2 Connection
	amfUe.SetReleaseCause(ran.AccessType(), nil)
	switch ranUe.ReleaseAction {
	case context.UeContextN2NormalRelease:
		ran.Log.Infof("Release UE[%s] Context : N2 Connection Release", amfUe.GetSupi())
		// amfUe.DetachRanUe(ran.AccessType())
		err := ranUe.Remove()
		if err != nil {
			ran.Log.Errorln(err.Error())
		}
		amfUe.PublishUeCtxtInfo(ran.AccessType())
		context.StoreContextInDB(amfUe)
	case context.UeContextReleaseUeContext:
		ran.Log.Infof("Release UE[%s] Context : Release Ue Context", amfUe.GetSupi())
		err := ranUe.Remove()
		if err != nil {
			ran.Log.Errorln(err.Error())
		}

		// Valid Security is not exist for this UE then only delete AMfUe Context
		if !amfUe.SecurityContextAvailable {
			ran.Log.Infof("Valid Security is not exist for the UE[%s], so deleting AmfUe Context", amfUe.GetSupi())
			// Lawful Interception IRI-POI: the UE context goes, and every access with it.
			reportAbortedRegistration(amfUe, ran.AccessType(), true)
			// Remove() tears down every access, so force Del regardless of the other access's state.
			amfUe.PublishUeCtxtInfoOnRemoval(ran.AccessType())
			context.RemoveUeAndDeleteItsContext(amfUe)
		} else {
			amfUe.PublishUeCtxtInfo(ran.AccessType())
			context.StoreContextInDB(amfUe)
		}
	case context.UeContextReleaseDueToUeInitiatedDeregistration:
		ran.Log.Infof("Release UE[%s] Context Due to Ue Initiated Deregistration", amfUe.GetSupi())
		if err := ranUe.Remove(); err != nil {
			ran.Log.Errorln(err.Error())
		}
		// A deregistration can name a single access. While the other access is still in
		// use the UE has not left: release only this access and keep the context, which
		// PublishUeCtxtInfo reports as a Mod of the access still in use.
		//
		// The other access is in use while it is registered, and also while it still has
		// a RanUe. A deregistration of both accesses sends a release command on each, and
		// their Release Completes can arrive in either order; the first must not tear
		// down the other access's RanUe before its own release completes, or that Release
		// Complete finds no context and the RAN node is sent an Error Indication.
		otherAnType := models.ACCESSTYPE_NON_3_GPP_ACCESS
		if ran.AccessType() == models.ACCESSTYPE_NON_3_GPP_ACCESS {
			otherAnType = models.ACCESSTYPE__3_GPP_ACCESS
		}
		other := amfUe.State[otherAnType]
		otherRegistered := other != nil &&
			!other.Is(context.Deregistered) && !other.Is(context.DeregistrationInitiated)
		if otherRegistered || amfUe.GetRanUe(otherAnType) != nil {
			amfUe.PublishUeCtxtInfo(ran.AccessType())
			storeContextInDB(amfUe)
		} else {
			// No access remains, so the stored context is not a head start for a later
			// registration -- it is state that registration will find and have to
			// reconcile. Delete it regardless of whether a security context exists, which
			// is what UeContextReleaseUeContext cannot do without breaking its other
			// senders.
			//
			// Remove() tears down every access, so force Del regardless of the other
			// access's state -- the same reason the two sibling cases publish on removal.
			amfUe.PublishUeCtxtInfoOnRemoval(ran.AccessType())
			removeUeAndDeleteItsContext(amfUe)
		}
	case context.UeContextReleaseDueToNwInitiatedDeregistraion:
		ran.Log.Infof("Release UE[%s] Context Due to Nw Initiated: Release Ue Context", amfUe.GetSupi())
		err := ranUe.Remove()
		if err != nil {
			ran.Log.Errorln(err.Error())
		}
		// Lawful Interception IRI-POI: the UE context goes, and a registration on the other
		// access with it.
		reportAbortedRegistration(amfUe, ran.AccessType(), true)
		// Remove() tears down every access, so force Del regardless of the other access's state.
		amfUe.PublishUeCtxtInfoOnRemoval(ran.AccessType())
		context.RemoveUeAndDeleteItsContext(amfUe)
	case context.UeContextReleaseHandover:
		ran.Log.Infof("Release UE[%s] Context : Release for Handover", amfUe.GetSupi())
		// TODO: it's a workaround, need to fix it.
		targetRanUe := context.AMF_Self().RanUeFindByAmfUeNgapID(ranUe.TargetUe.AmfUeNgapId)

		if targetRanUe == nil {
			ran.Log.Errorf("targetRanUe is nil for AmfUeNgapId: %v", ranUe.TargetUe.AmfUeNgapId)
			return
		}
		// If target UE RAN is nil, set it to current RAN
		if targetRanUe.Ran == nil {
			ran.Log.Warnf("targetRanUe RAN is nil - Setting current RAN for target UE with AmfUeNgapId: %v", ranUe.TargetUe.AmfUeNgapId)
			targetRanUe.SetRan(ran)
		}
		context.DetachSourceUeTargetUe(ranUe)
		err := ranUe.Remove()
		if err != nil {
			ran.Log.Errorln(err.Error())
		}
		amfUe.AttachRanUe(targetRanUe)
		amfUe.PublishUeCtxtInfo(ran.AccessType())
		// Todo: remove indirect tunnel
	default:
		ran.Log.Errorf("Invalid Release Action[%d]", ranUe.ReleaseAction)
	}
}

func HandlePDUSessionResourceReleaseResponse(ctx ctxt.Context, ran *context.AmfRan, message *ngapType.NGAPPDU) {
	var aMFUENGAPID *ngapType.AMFUENGAPID
	var rANUENGAPID *ngapType.RANUENGAPID
	var pDUSessionResourceReleasedList *ngapType.PDUSessionResourceReleasedListRelRes
	var userLocationInformation *ngapType.UserLocationInformation
	var criticalityDiagnostics *ngapType.CriticalityDiagnostics

	if message == nil {
		ran.Log.Errorln("NGAP Message is nil")
		return
	}
	successfulOutcome := message.SuccessfulOutcome
	if successfulOutcome == nil {
		ran.Log.Errorln("SuccessfulOutcome is nil")
		return
	}
	pDUSessionResourceReleaseResponse := successfulOutcome.Value.PDUSessionResourceRelease
	if pDUSessionResourceReleaseResponse == nil {
		ran.Log.Errorln("PDUSessionResourceReleaseResponse is nil")
		return
	}

	ran.Log.Infoln("handle PDU Session Resource Release Response")

	for _, ie := range pDUSessionResourceReleaseResponse.ProtocolIEs.List {
		switch ie.Id.Value {
		case ngapType.ProtocolIEIDAMFUENGAPID:
			aMFUENGAPID = ie.Value.AMFUENGAPID
			ran.Log.Debugln("decode IE AmfUeNgapID")
			if aMFUENGAPID == nil {
				ran.Log.Errorln("AmfUeNgapID is nil")
				return
			}
		case ngapType.ProtocolIEIDRANUENGAPID:
			rANUENGAPID = ie.Value.RANUENGAPID
			ran.Log.Debugln("decode IE RanUENgapID")
			if rANUENGAPID == nil {
				ran.Log.Errorln("RanUeNgapID is nil")
				return
			}
		case ngapType.ProtocolIEIDPDUSessionResourceReleasedListRelRes:
			pDUSessionResourceReleasedList = ie.Value.PDUSessionResourceReleasedListRelRes
			ran.Log.Debugln("decode IE PDUSessionResourceReleasedList")
			if pDUSessionResourceReleasedList == nil {
				ran.Log.Errorln("PDUSessionResourceReleasedList is nil")
				return
			}
		case ngapType.ProtocolIEIDUserLocationInformation:
			userLocationInformation = ie.Value.UserLocationInformation
			ran.Log.Debugln("decode IE UserLocationInformation")
		case ngapType.ProtocolIEIDCriticalityDiagnostics:
			criticalityDiagnostics = ie.Value.CriticalityDiagnostics
			ran.Log.Debugln("decode IE CriticalityDiagnostics")
		}
	}

	if rANUENGAPID == nil {
		ran.Log.Errorln("RANUENGAPID IE missing from PDUSessionResourceReleaseResponse")
		return
	}

	ranUe := findRanUeByRanNgapID(ran, rANUENGAPID)
	if ranUe == nil {
		ran.Log.Errorf("No UE Context[RanUeNgapID: %d]", rANUENGAPID.Value)
		return
	}

	if userLocationInformation != nil {
		ranUe.UpdateLocation(userLocationInformation)
	}

	if criticalityDiagnostics != nil {
		printCriticalityDiagnostics(ran, criticalityDiagnostics)
	}

	amfUe := ranUe.AmfUe
	if amfUe == nil {
		ranUe.Log.Errorln("amfUe is nil")
		return
	}
	if pDUSessionResourceReleasedList != nil {
		ranUe.Log.Debugln("Send PDUSessionResourceReleaseResponseTransfer to SMF")

		for _, item := range pDUSessionResourceReleasedList.List {
			pduSessionID := int32(item.PDUSessionID.Value)
			transfer := item.PDUSessionResourceReleaseResponseTransfer
			smContext, ok := amfUe.SmContextFindByPDUSessionID(pduSessionID)
			if !ok {
				recordUnknownSmContext(ranUe, "PDUSessionResourceReleaseResponse", pduSessionID)
				continue
			}
			_, responseErr, problemDetail, err := consumer.SendUpdateSmContextN2Info(ctx, amfUe, smContext,
				models.N2SMINFOTYPE_PDU_RES_REL_RSP, transfer)
			if err == nil && smContext != nil {
				smContext.SetPduSessionInActive(true)
			}
			// TODO: error handling
			if err != nil {
				ranUe.Log.Errorf("SendUpdateSmContextN2Info[PDUSessionResourceReleaseResponse] Error: %+v", err)
			} else if cause, ok := smContextUpdateErrorCause(responseErr); ok {
				ranUe.Log.Errorf("SendUpdateSmContextN2Info[PDUSessionResourceReleaseResponse] Error: %+v", cause)
			} else if problemDetail != nil {
				ranUe.Log.Errorf("SendUpdateSmContextN2Info[PDUSessionResourceReleaseResponse] Failed: %+v", problemDetail)
			}
		}
	}
}

func HandleUERadioCapabilityCheckResponse(ran *context.AmfRan, message *ngapType.NGAPPDU) {
	var aMFUENGAPID *ngapType.AMFUENGAPID
	var rANUENGAPID *ngapType.RANUENGAPID
	var iMSVoiceSupportIndicator *ngapType.IMSVoiceSupportIndicator
	var criticalityDiagnostics *ngapType.CriticalityDiagnostics
	var ranUe *context.RanUe

	if message == nil {
		ran.Log.Errorln("NGAP Message is nil")
		return
	}
	successfulOutcome := message.SuccessfulOutcome
	if successfulOutcome == nil {
		ran.Log.Errorln("SuccessfulOutcome is nil")
		return
	}

	uERadioCapabilityCheckResponse := successfulOutcome.Value.UERadioCapabilityCheck
	if uERadioCapabilityCheckResponse == nil {
		ran.Log.Errorln("UERadioCapabilityCheckResponse is nil")
		return
	}
	ran.Log.Infoln("handle UE Radio Capability Check Response")

	for i := 0; i < len(uERadioCapabilityCheckResponse.ProtocolIEs.List); i++ {
		ie := uERadioCapabilityCheckResponse.ProtocolIEs.List[i]
		switch ie.Id.Value {
		case ngapType.ProtocolIEIDAMFUENGAPID:
			aMFUENGAPID = ie.Value.AMFUENGAPID
			ran.Log.Debugln("decode IE AmfUeNgapID")
			if aMFUENGAPID == nil {
				ran.Log.Errorln("AmfUeNgapID is nil")
				return
			}
		case ngapType.ProtocolIEIDRANUENGAPID:
			rANUENGAPID = ie.Value.RANUENGAPID
			ran.Log.Debugln("decode IE RanUeNgapID")
			if rANUENGAPID == nil {
				ran.Log.Errorln("RanUeNgapID is nil")
				return
			}
		case ngapType.ProtocolIEIDIMSVoiceSupportIndicator:
			iMSVoiceSupportIndicator = ie.Value.IMSVoiceSupportIndicator
			ran.Log.Debugln("decode IE IMSVoiceSupportIndicator")
			if iMSVoiceSupportIndicator == nil {
				ran.Log.Errorln("iMSVoiceSupportIndicator is nil")
				return
			}
		case ngapType.ProtocolIEIDCriticalityDiagnostics:
			criticalityDiagnostics = ie.Value.CriticalityDiagnostics
			ran.Log.Debugln("decode IE CriticalityDiagnostics")
		}
	}
	if rANUENGAPID == nil {
		ran.Log.Errorln("RanUeNgapID is missing")
		return
	}

	ranUe = ran.RanUeFindByRanUeNgapID(rANUENGAPID.Value)
	if ranUe == nil {
		ran.Log.Errorf("No UE Context[RanUeNgapID: %d]", rANUENGAPID.Value)
		return
	}

	// TODO: handle iMSVoiceSupportIndicator

	if criticalityDiagnostics != nil {
		printCriticalityDiagnostics(ran, criticalityDiagnostics)
	}
}

func HandleLocationReportingFailureIndication(ran *context.AmfRan, message *ngapType.NGAPPDU) {
	var aMFUENGAPID *ngapType.AMFUENGAPID
	var rANUENGAPID *ngapType.RANUENGAPID
	var ranUe *context.RanUe

	var cause *ngapType.Cause

	if message == nil {
		ran.Log.Errorln("NGAP Message is nil")
		return
	}
	initiatingMessage := message.InitiatingMessage
	if initiatingMessage == nil {
		ran.Log.Errorln("Initiating Message is nil")
		return
	}
	locationReportingFailureIndication := initiatingMessage.Value.LocationReportingFailureIndication
	if locationReportingFailureIndication == nil {
		ran.Log.Errorln("LocationReportingFailureIndication is nil")
		return
	}

	ran.Log.Infoln("handle Location Reporting Failure Indication")

	for i := 0; i < len(locationReportingFailureIndication.ProtocolIEs.List); i++ {
		ie := locationReportingFailureIndication.ProtocolIEs.List[i]
		switch ie.Id.Value {
		case ngapType.ProtocolIEIDAMFUENGAPID:
			aMFUENGAPID = ie.Value.AMFUENGAPID
			ran.Log.Debugln("decode IE AmfUeNgapID")
			if aMFUENGAPID == nil {
				ran.Log.Errorln("AmfUeNgapID is nil")
				return
			}
		case ngapType.ProtocolIEIDRANUENGAPID:
			rANUENGAPID = ie.Value.RANUENGAPID
			ran.Log.Debugln("decode IE RanUeNgapID")
			if rANUENGAPID == nil {
				ran.Log.Errorln("RanUeNgapID is nil")
				return
			}
		case ngapType.ProtocolIEIDCause:
			cause = ie.Value.Cause
			ran.Log.Debugln("decode IE Cause")
			if cause == nil {
				ran.Log.Errorln("Cause is nil")
				return
			}
		}
	}

	if cause == nil {
		ran.Log.Errorln("Cause is nil")
		return
	}

	if rANUENGAPID == nil {
		ran.Log.Errorln("RanUeNgapID is nil")
		return
	}

	printAndGetCause(ran, cause)

	ranUe = ran.RanUeFindByRanUeNgapID(rANUENGAPID.Value)
	if ranUe == nil {
		ran.Log.Errorf("No UE Context[RanUeNgapID: %d]", rANUENGAPID.Value)
		return
	}
}

func HandleInitialUEMessage(ctx ctxt.Context, ran *context.AmfRan, message *ngapType.NGAPPDU, sctplbMsg *sdcoreAmfServer.SctplbMessage) {
	amfSelf := context.AMF_Self()

	var rANUENGAPID *ngapType.RANUENGAPID
	var nASPDU *ngapType.NASPDU
	var userLocationInformation *ngapType.UserLocationInformation
	var rRCEstablishmentCause *ngapType.RRCEstablishmentCause
	var fiveGSTMSI *ngapType.FiveGSTMSI
	// var aMFSetID *ngapType.AMFSetID
	var uEContextRequest *ngapType.UEContextRequest
	// var allowedNSSAI *ngapType.AllowedNSSAI

	var iesCriticalityDiagnostics ngapType.CriticalityDiagnosticsIEList

	if !amfSelf.Rcvd {
		logger.NgapLog.Errorln("AMF not ready to handle signalling traffic")
		return
	}

	if message == nil {
		ran.Log.Errorln("NGAP Message is nil")
		return
	}

	initiatingMessage := message.InitiatingMessage
	if initiatingMessage == nil {
		ran.Log.Errorln("Initiating Message is nil")
		return
	}
	initialUEMessage := initiatingMessage.Value.InitialUEMessage
	if initialUEMessage == nil {
		ran.Log.Errorln("InitialUEMessage is nil")
		return
	}

	// When enableDBStore is enabled, if AMF restarts, the AmfRan
	// will not have RANID information because NG setup is not
	// done. It will be populated from the RAN structure stored in DB

	// 38413 10.4, logical error case2, checking InitialUE is recevived before NgSetup Message
	if !amfSelf.EnableSctpLb {
		if ran.RanId == nil {
			procedureCode := ngapType.ProcedureCodeInitialUEMessage
			triggeringMessage := ngapType.TriggeringMessagePresentInitiatingMessage
			procedureCriticality := ngapType.CriticalityPresentIgnore
			criticalityDiagnostics := buildCriticalityDiagnostics(&procedureCode, &triggeringMessage, &procedureCriticality,
				nil)
			cause := ngapType.Cause{
				Present: ngapType.CausePresentProtocol,
				Protocol: &ngapType.CauseProtocol{
					Value: ngapType.CauseProtocolPresentMessageNotCompatibleWithReceiverState,
				},
			}
			ngap_message.SendErrorIndication(ran, nil, nil, &cause, &criticalityDiagnostics)
			return
		}
	}

	ran.Log.Infoln("handle Initial UE Message")

	for _, ie := range initialUEMessage.ProtocolIEs.List {
		switch ie.Id.Value {
		case ngapType.ProtocolIEIDRANUENGAPID: // reject
			rANUENGAPID = ie.Value.RANUENGAPID
			ran.Log.Debugln("decode IE RanUeNgapID")
			if rANUENGAPID == nil {
				ran.Log.Errorln("RanUeNgapID is nil")
				item := buildCriticalityDiagnosticsIEItem(
					ngapType.ProtocolIEIDRANUENGAPID)
				iesCriticalityDiagnostics.List = append(iesCriticalityDiagnostics.List, item)
			}
		case ngapType.ProtocolIEIDNASPDU: // reject
			nASPDU = ie.Value.NASPDU
			ran.Log.Debugln("decode IE NasPdu")
			if nASPDU == nil {
				ran.Log.Errorln("NasPdu is nil")
				item := buildCriticalityDiagnosticsIEItem(ngapType.ProtocolIEIDNASPDU)
				iesCriticalityDiagnostics.List = append(iesCriticalityDiagnostics.List, item)
			}
		case ngapType.ProtocolIEIDUserLocationInformation: // reject
			userLocationInformation = ie.Value.UserLocationInformation
			ran.Log.Debugln("decode IE UserLocationInformation")
			if userLocationInformation == nil {
				ran.Log.Errorln("UserLocationInformation is nil")
				item := buildCriticalityDiagnosticsIEItem(
					ngapType.ProtocolIEIDUserLocationInformation)
				iesCriticalityDiagnostics.List = append(iesCriticalityDiagnostics.List, item)
			}
		case ngapType.ProtocolIEIDRRCEstablishmentCause: // ignore
			rRCEstablishmentCause = ie.Value.RRCEstablishmentCause
			ran.Log.Debugln("decode IE RRCEstablishmentCause")
		case ngapType.ProtocolIEIDFiveGSTMSI: // optional, reject
			fiveGSTMSI = ie.Value.FiveGSTMSI
			ran.Log.Debugln("decode IE 5G-S-TMSI")
		case ngapType.ProtocolIEIDAMFSetID: // optional, ignore
			// aMFSetID = ie.Value.AMFSetID
			ran.Log.Debugln("decode IE AmfSetID")
		case ngapType.ProtocolIEIDUEContextRequest: // optional, ignore
			uEContextRequest = ie.Value.UEContextRequest
			ran.Log.Debugln("decode IE UEContextRequest")
		case ngapType.ProtocolIEIDAllowedNSSAI: // optional, reject
			// allowedNSSAI = ie.Value.AllowedNSSAI
			ran.Log.Debugln("decode IE Allowed NSSAI")
		}
	}

	if len(iesCriticalityDiagnostics.List) > 0 {
		ran.Log.Debugln("has missing reject IE(s)")

		procedureCode := ngapType.ProcedureCodeInitialUEMessage
		triggeringMessage := ngapType.TriggeringMessagePresentInitiatingMessage
		procedureCriticality := ngapType.CriticalityPresentIgnore
		criticalityDiagnostics := buildCriticalityDiagnostics(&procedureCode, &triggeringMessage, &procedureCriticality,
			&iesCriticalityDiagnostics)
		ngap_message.SendErrorIndication(ran, nil, nil, nil, &criticalityDiagnostics)
		return
	}

	if rANUENGAPID == nil {
		ran.Log.Errorln("RANUENGAPID IE missing from InitialUEMessage")
		return
	}
	if nASPDU == nil {
		ran.Log.Errorln("NASPDU IE missing from InitialUEMessage")
		return
	}

	ranUe := ran.RanUeFindByRanUeNgapID(rANUENGAPID.Value)
	if ranUe != nil && ranUe.AmfUe == nil {
		err := ranUe.Remove()
		if err != nil {
			ran.Log.Errorln(err.Error())
		}
		ranUe = nil
	}
	if ranUe == nil {
		var err error
		ranUe, err = ran.NewRanUe(rANUENGAPID.Value)
		if err != nil {
			ran.Log.Errorf("NewRanUe Error: %+v", err)
		}
		ran.Log.Debugf("New RanUe [RanUeNgapID: %d]", ranUe.RanUeNgapId)

		if fiveGSTMSI != nil {
			ranUe.Log.Debug("Receive 5G-S-TMSI")

			servedGuami := amfSelf.ServedGuamiList[0]

			// <5G-S-TMSI> := <AMF Set ID><AMF Pointer><5G-TMSI>
			// GUAMI := <MCC><MNC><AMF Region ID><AMF Set ID><AMF Pointer>
			// 5G-GUTI := <GUAMI><5G-TMSI>
			tmpReginID, _, _ := ngapConvert.AmfIdToNgap(servedGuami.GetAmfId())
			amfID := ngapConvert.AmfIdToModels(tmpReginID, fiveGSTMSI.AMFSetID.Value, fiveGSTMSI.AMFPointer.Value)

			tmsi := hex.EncodeToString(fiveGSTMSI.FiveGTMSI.Value)

			servedPlmn := servedGuami.GetPlmnId()
			guti := servedPlmn.GetMcc() + servedPlmn.GetMnc() + amfID + tmsi

			// TODO: invoke Namf_Communication_UEContextTransfer if serving AMF has changed since
			// last Registration Request procedure
			// Described in TS 23.502 4.2.2.2.2 step 4 (without UDSF deployment)

			if amfUe, ok := amfSelf.AmfUeFindByGuti(guti); !ok {
				ranUe.Log.Warnf("Unknown UE [GUTI: %s]", guti)
			} else {
				ranUe.Log.Debugf("find AmfUe [GUTI: %s]", guti)
				/* checking the guti-ue belongs to this amf instance */
				if amfSelf.EnableDbStore {
					id, err := amfSelf.Drsm.FindOwnerInt32ID(amfUe.GetTmsi())
					if err != nil {
						ranUe.Log.Errorf("error checking the guti-ue in this instance: %v", err)
					}
					if id != nil && id.PodName != os.Getenv("HOSTNAME") && amfSelf.EnableSctpLb {
						rsp := &sdcoreAmfServer.AmfMessage{}
						rsp.VerboseMsg = "Redirect Msg From AMF Pod !"
						rsp.Msgtype = sdcoreAmfServer.MsgType_REDIRECT_MSG
						rsp.AmfId = os.Getenv("HOSTNAME")
						/* TODO for this release setting pod ip to simplify logic in sctplb */
						rsp.RedirectId = id.PodIp
						rsp.GnbId = ran.GnbId
						rsp.Msg = sctplbMsg.Msg
						if ranUe != nil && ranUe.AmfUe != nil {
							ranUe.AmfUe.Remove()
						} else if ranUe != nil {
							if err := ranUe.Remove(); err != nil {
								ranUe.Log.Errorf("could not remove ranUe: %v", err)
							}
						}
						ran.Amf2RanMsgChan <- rsp
						return
					}
				}

				// The UE's current connection over this access, if any, is left for AttachRanUe
				// to replace: it counts the replacement, under the lock a path switch of that
				// connection checks the count under, and detaches it once its grace period ends.
				if amfUe.CmConnect(ran.AccessType()) {
					ranUe.Log.Debug("Implicit Deregistration")
					if currentRanUe := amfUe.GetRanUe(ran.AccessType()); currentRanUe != nil {
						ranUe.Log.Debugf("RanUeNgapID[%d]", currentRanUe.RanUeNgapId)
					}
				}
				// TODO: stop Implicit Deregistration timer
				ranUe.Log.Debugf("AmfUe Attach RanUe [RanUeNgapID: %d]", ranUe.RanUeNgapId)
				amfUe.AttachRanUe(ranUe)
			}
		}
	} else {
		ranUe.SetRan(ran)
		ranUe.AmfUe.AttachRanUe(ranUe)
	}

	if userLocationInformation != nil {
		ranUe.UpdateLocation(userLocationInformation)
	}

	if rRCEstablishmentCause != nil {
		ranUe.Log.Debugf("[Initial UE Message] RRC Establishment Cause[%d]", rRCEstablishmentCause.Value)
		ranUe.RRCEstablishmentCause = strconv.Itoa(int(rRCEstablishmentCause.Value))
	}

	if uEContextRequest != nil {
		ran.Log.Debug("Trigger initial Context Setup procedure")
		ranUe.UeContextRequest = true
		// TODO: Trigger Initial Context Setup procedure
	} else {
		ranUe.UeContextRequest = false
	}

	// TS 23.502 4.2.2.2.3 step 6a Nnrf_NFDiscovery_Request (NF type, AMF Set)
	// if aMFSetID != nil {
	// TODO: This is a rerouted message
	// TS 38.413: AMF shall, if supported, use the IE as described in TS 23.502
	// }

	// ng-ran propagate allowedNssai in the rerouted initial ue message (TS 38.413 8.6.5)
	// TS 23.502 4.2.2.2.3 step 4a Nnssf_NSSelection_Get
	// if allowedNSSAI != nil {
	// TODO: AMF should use it as defined in TS 23.502
	// }

	pdu, err := libngap.Encoder(*message)
	if err != nil {
		ran.Log.Errorf("libngap Encoder Error: %+v", err)
	}
	ranUe.InitialUEMessage = pdu
	if amfSelf.EnableSctpLb {
		ranUe.SctplbMsg = sctplbMsg.Msg
	}
	nas.HandleNAS(ctx, ranUe, ngapType.ProcedureCodeInitialUEMessage, nASPDU.Value)
}

func HandlePDUSessionResourceSetupResponse(ctx ctxt.Context, ran *context.AmfRan, message *ngapType.NGAPPDU) {
	var aMFUENGAPID *ngapType.AMFUENGAPID
	var rANUENGAPID *ngapType.RANUENGAPID
	var pDUSessionResourceSetupResponseList *ngapType.PDUSessionResourceSetupListSURes
	var pDUSessionResourceFailedToSetupList *ngapType.PDUSessionResourceFailedToSetupListSURes
	var criticalityDiagnostics *ngapType.CriticalityDiagnostics

	var ranUe *context.RanUe

	if message == nil {
		ran.Log.Errorln("NGAP Message is nil")
		return
	}
	successfulOutcome := message.SuccessfulOutcome
	if successfulOutcome == nil {
		ran.Log.Errorln("SuccessfulOutcome is nil")
		return
	}
	pDUSessionResourceSetupResponse := successfulOutcome.Value.PDUSessionResourceSetup
	if pDUSessionResourceSetupResponse == nil {
		ran.Log.Errorln("PDUSessionResourceSetupResponse is nil")
		return
	}

	ran.Log.Infoln("handle PDU Session Resource Setup Response")

	for _, ie := range pDUSessionResourceSetupResponse.ProtocolIEs.List {
		switch ie.Id.Value {
		case ngapType.ProtocolIEIDAMFUENGAPID: // ignore
			aMFUENGAPID = ie.Value.AMFUENGAPID
			ran.Log.Debugln("decode IE AmfUeNgapID")
		case ngapType.ProtocolIEIDRANUENGAPID: // ignore
			rANUENGAPID = ie.Value.RANUENGAPID
			ran.Log.Debugln("decode IE RanUeNgapID")
		case ngapType.ProtocolIEIDPDUSessionResourceSetupListSURes: // ignore
			pDUSessionResourceSetupResponseList = ie.Value.PDUSessionResourceSetupListSURes
			ran.Log.Debugln("decode IE PDUSessionResourceSetupListSURes")
		case ngapType.ProtocolIEIDPDUSessionResourceFailedToSetupListSURes: // ignore
			pDUSessionResourceFailedToSetupList = ie.Value.PDUSessionResourceFailedToSetupListSURes
			ran.Log.Debugln("decode IE PDUSessionResourceFailedToSetupListSURes")
		case ngapType.ProtocolIEIDCriticalityDiagnostics: // optional, ignore
			criticalityDiagnostics = ie.Value.CriticalityDiagnostics
			ran.Log.Debugln("decode IE CriticalityDiagnostics")
		}
	}

	if rANUENGAPID != nil {
		ranUe = ran.RanUeFindByRanUeNgapID(rANUENGAPID.Value)
		if ranUe == nil {
			ran.Log.Warnf("No UE Context[RanUeNgapID: %d]", rANUENGAPID.Value)
		}
	}

	if aMFUENGAPID != nil {
		ranUe = context.AMF_Self().RanUeFindByAmfUeNgapID(aMFUENGAPID.Value)
		if ranUe == nil {
			ran.Log.Warnf("No UE Context[AmfUeNgapID: %d]", aMFUENGAPID.Value)
			return
		}
	}

	if ranUe != nil {
		ranUe.SetRan(ran)
		ranUe.Log.Debugf("AmfUeNgapID[%d] RanUeNgapID[%d]", ranUe.AmfUeNgapId, ranUe.RanUeNgapId)
		amfUe := ranUe.AmfUe
		if amfUe == nil {
			ranUe.Log.Errorln("amfUe is nil")
			return
		}
		ranUe.SentPendingSetup = nil // the gNB knows the UE

		if pDUSessionResourceSetupResponseList != nil {
			ranUe.Log.Debugln("Send PDUSessionResourceSetupResponseTransfer to SMF")

			for _, item := range pDUSessionResourceSetupResponseList.List {
				pduSessionID := int32(item.PDUSessionID.Value)
				transfer := item.PDUSessionResourceSetupResponseTransfer
				smContext, ok := amfUe.SmContextFindByPDUSessionID(pduSessionID)
				if !ok {
					recordUnknownSmContext(ranUe, "PDUSessionResourceSetupResponse", pduSessionID)
					continue
				}
				response, errResponse, _, err := consumer.SendUpdateSmContextN2Info(ctx, amfUe, smContext,
					models.N2SMINFOTYPE_PDU_RES_SETUP_RSP, transfer)
				if err != nil {
					ranUe.Log.Errorf("SendUpdateSmContextN2Info[PDUSessionResourceSetupResponseTransfer] Error: %+v", err)
				}
				// RAN initiated QoS Flow Mobility in subclause 5.2.2.3.7
				if response != nil && response.HasBinaryDataN2SmInformation() {
					// TODO: n2SmInfo send to RAN
				} else if response == nil {
					// TODO: error handling
					ranUe.Log.Errorf("SendUpdateSmContextN2Info[PDUSessionResourceSetupResponseTransfer] Error: received error response from SMF")
					if errResponse != nil {
						responseData := errResponse.GetJsonData()
						n1Msg, err := util.ReadAndCleanupBinaryTempFile(errResponse.GetBinaryDataN1SmMessage())
						if err != nil {
							ranUe.Log.Errorf("readAll BinaryDataN1SmMessage failed: %v", err)
						}
						n2Info, err := util.ReadAndCleanupBinaryTempFile(errResponse.GetBinaryDataN2SmInformation())
						if err != nil {
							ranUe.Log.Errorf("readAll BinaryDataN2SmInformation failed: %v", err)
						}
						BuildAndSendN1N2Msg(ranUe, ran.AccessType(), n1Msg, n2Info, responseData.GetN2SmInfoType(), pduSessionID)
					}
				}
			}
		}

		if pDUSessionResourceFailedToSetupList != nil {
			ranUe.Log.Debugln("Send PDUSessionResourceSetupUnsuccessfulTransfer to SMF")

			for _, item := range pDUSessionResourceFailedToSetupList.List {
				pduSessionID := int32(item.PDUSessionID.Value)
				transfer := item.PDUSessionResourceSetupUnsuccessfulTransfer
				smContext, ok := amfUe.SmContextFindByPDUSessionID(pduSessionID)
				if !ok {
					recordUnknownSmContext(ranUe, "PDUSessionResourceSetupResponse", pduSessionID)
					continue
				}
				_, _, _, err := consumer.SendUpdateSmContextN2Info(ctx, amfUe, smContext,
					models.N2SMINFOTYPE_PDU_RES_SETUP_FAIL, transfer)
				if err != nil {
					ranUe.Log.Errorf("SendUpdateSmContextN2Info[PDUSessionResourceSetupUnsuccessfulTransfer] Error: %+v", err)
				}

				// if response != nil && response.BinaryDataN2SmInformation != nil {
				// TODO: n2SmInfo send to RAN
				// } else if response == nil {
				// TODO: error handling
				// }
			}
		}

		// store context in DB. PDU Establishment is complete.
		amfUe.PublishUeCtxtInfo(ran.AccessType())
		context.StoreContextInDB(amfUe)
	}

	if criticalityDiagnostics != nil {
		printCriticalityDiagnostics(ran, criticalityDiagnostics)
	}
}

func BuildAndSendN1N2Msg(ranUe *context.RanUe, anType models.AccessType, n1Msg, n2Info []byte, N2SmInfoType models.N2SmInfoType, pduSessId int32) {
	amfUe := ranUe.AmfUe
	if n2Info != nil {
		switch N2SmInfoType {
		case models.N2SMINFOTYPE_PDU_RES_REL_CMD:
			ranUe.Log.Debugln("AMF Transfer NGAP PDU Session Resource Rel Co from SMF")
			var nasPdu []byte
			if n1Msg != nil {
				pduSessionId := uint8(pduSessId)
				var err error
				nasPdu, err = gmm_message.BuildDLNASTransport(
					amfUe, anType, nasMessage.PayloadContainerTypeN1SMInfo, n1Msg, pduSessionId, nil, nil, 0)
				if err != nil {
					ranUe.Log.Warnf("GMM Message build DL NAS Transport filaed: %v", err)
				}
			}
			list := ngapType.PDUSessionResourceToReleaseListRelCmd{}
			ngap_message.AppendPDUSessionResourceToReleaseListRelCmd(&list, pduSessId, n2Info)
			ngap_message.SendPDUSessionResourceReleaseCommand(ranUe, nasPdu, list)
		}
	}
}

func HandlePDUSessionResourceModifyResponse(ctx ctxt.Context, ran *context.AmfRan, message *ngapType.NGAPPDU) {
	var aMFUENGAPID *ngapType.AMFUENGAPID
	var rANUENGAPID *ngapType.RANUENGAPID
	var pduSessionResourceModifyResponseList *ngapType.PDUSessionResourceModifyListModRes
	var pduSessionResourceFailedToModifyList *ngapType.PDUSessionResourceFailedToModifyListModRes
	var userLocationInformation *ngapType.UserLocationInformation
	var criticalityDiagnostics *ngapType.CriticalityDiagnostics

	var ranUe *context.RanUe

	if message == nil {
		ran.Log.Errorln("NGAP Message is nil")
		return
	}
	successfulOutcome := message.SuccessfulOutcome
	if successfulOutcome == nil {
		ran.Log.Errorln("SuccessfulOutcome is nil")
		return
	}
	pDUSessionResourceModifyResponse := successfulOutcome.Value.PDUSessionResourceModify
	if pDUSessionResourceModifyResponse == nil {
		ran.Log.Errorln("PDUSessionResourceModifyResponse is nil")
		return
	}

	ran.Log.Infoln("handle PDU Session Resource Modify Response")

	for _, ie := range pDUSessionResourceModifyResponse.ProtocolIEs.List {
		switch ie.Id.Value {
		case ngapType.ProtocolIEIDAMFUENGAPID: // ignore
			aMFUENGAPID = ie.Value.AMFUENGAPID
			ran.Log.Debugln("decode IE AmfUeNgapID")
		case ngapType.ProtocolIEIDRANUENGAPID: // ignore
			rANUENGAPID = ie.Value.RANUENGAPID
			ran.Log.Debugln("decode IE RanUeNgapID")
		case ngapType.ProtocolIEIDPDUSessionResourceModifyListModRes: // ignore
			pduSessionResourceModifyResponseList = ie.Value.PDUSessionResourceModifyListModRes
			ran.Log.Debugln("decode IE PDUSessionResourceModifyListModRes")
		case ngapType.ProtocolIEIDPDUSessionResourceFailedToModifyListModRes: // ignore
			pduSessionResourceFailedToModifyList = ie.Value.PDUSessionResourceFailedToModifyListModRes
			ran.Log.Debugln("decode IE PDUSessionResourceFailedToModifyListModRes")
		case ngapType.ProtocolIEIDUserLocationInformation: // optional, ignore
			userLocationInformation = ie.Value.UserLocationInformation
			ran.Log.Debugln("decode IE UserLocationInformation")
		case ngapType.ProtocolIEIDCriticalityDiagnostics: // optional, ignore
			criticalityDiagnostics = ie.Value.CriticalityDiagnostics
			ran.Log.Debugln("decode IE CriticalityDiagnostics")
		}
	}

	if rANUENGAPID != nil {
		ranUe = ran.RanUeFindByRanUeNgapID(rANUENGAPID.Value)
		if ranUe == nil {
			ran.Log.Warnf("No UE Context[RanUeNgapID: %d]", rANUENGAPID.Value)
		}
	}

	if aMFUENGAPID != nil {
		ranUe = context.AMF_Self().RanUeFindByAmfUeNgapID(aMFUENGAPID.Value)
		if ranUe == nil {
			ran.Log.Warnf("No UE Context[AmfUeNgapID: %d]", aMFUENGAPID.Value)
			return
		}
	}

	if ranUe != nil {
		ranUe.SetRan(ran)
		ranUe.Log.Debugf("AmfUeNgapID[%d] RanUeNgapID[%d]", ranUe.AmfUeNgapId, ranUe.RanUeNgapId)
		amfUe := ranUe.AmfUe
		if amfUe == nil {
			ranUe.Log.Errorln("amfUe is nil")
			return
		}

		if pduSessionResourceModifyResponseList != nil {
			ranUe.Log.Debugln("Send PDUSessionResourceModifyResponseTransfer to SMF")

			for _, item := range pduSessionResourceModifyResponseList.List {
				pduSessionID := int32(item.PDUSessionID.Value)
				transfer := item.PDUSessionResourceModifyResponseTransfer
				smContext, ok := amfUe.SmContextFindByPDUSessionID(pduSessionID)
				if !ok {
					recordUnknownSmContext(ranUe, "PDUSessionResourceModifyResponse", pduSessionID)
					continue
				}
				_, _, _, err := consumer.SendUpdateSmContextN2Info(ctx, amfUe, smContext,
					models.N2SMINFOTYPE_PDU_RES_MOD_RSP, transfer)
				if err != nil {
					ranUe.Log.Errorf("SendUpdateSmContextN2Info[PDUSessionResourceModifyResponseTransfer] Error: %+v", err)
				}
				// if response != nil && response.BinaryDataN2SmInformation != nil {
				// TODO: n2SmInfo send to RAN
				// } else if response == nil {
				// TODO: error handling
				// }
			}
		}

		if pduSessionResourceFailedToModifyList != nil {
			ranUe.Log.Debugln("send PDUSessionResourceModifyUnsuccessfulTransfer to SMF")

			for _, item := range pduSessionResourceFailedToModifyList.List {
				pduSessionID := int32(item.PDUSessionID.Value)
				transfer := item.PDUSessionResourceModifyUnsuccessfulTransfer
				smContext, ok := amfUe.SmContextFindByPDUSessionID(pduSessionID)
				if !ok {
					recordUnknownSmContext(ranUe, "PDUSessionResourceModifyResponse", pduSessionID)
					continue
				}
				// response, _, _, err := consumer.SendUpdateSmContextN2Info(amfUe, pduSessionID,
				_, _, _, err := consumer.SendUpdateSmContextN2Info(ctx, amfUe, smContext,
					models.N2SMINFOTYPE_PDU_RES_MOD_FAIL, transfer)
				if err != nil {
					ranUe.Log.Errorf("SendUpdateSmContextN2Info[PDUSessionResourceModifyUnsuccessfulTransfer] Error: %+v", err)
				}
				// if response != nil && response.BinaryDataN2SmInformation != nil {
				// TODO: n2SmInfo send to RAN
				// } else if response == nil {
				// TODO: error handling
				// }
			}
		}

		if userLocationInformation != nil {
			ranUe.UpdateLocation(userLocationInformation)
		}
	}

	if criticalityDiagnostics != nil {
		printCriticalityDiagnostics(ran, criticalityDiagnostics)
	}
}

func HandlePDUSessionResourceNotify(ctx ctxt.Context, ran *context.AmfRan, message *ngapType.NGAPPDU) {
	var aMFUENGAPID *ngapType.AMFUENGAPID
	var rANUENGAPID *ngapType.RANUENGAPID
	var pDUSessionResourceNotifyList *ngapType.PDUSessionResourceNotifyList
	var pDUSessionResourceReleasedListNot *ngapType.PDUSessionResourceReleasedListNot
	var userLocationInformation *ngapType.UserLocationInformation

	var ranUe *context.RanUe

	if message == nil {
		ran.Log.Errorln("NGAP Message is nil")
		return
	}
	initiatingMessage := message.InitiatingMessage
	if initiatingMessage == nil {
		ran.Log.Errorln("InitiatingMessage is nil")
		return
	}
	PDUSessionResourceNotify := initiatingMessage.Value.PDUSessionResourceNotify
	if PDUSessionResourceNotify == nil {
		ran.Log.Errorln("PDUSessionResourceNotify is nil")
		return
	}

	for _, ie := range PDUSessionResourceNotify.ProtocolIEs.List {
		switch ie.Id.Value {
		case ngapType.ProtocolIEIDAMFUENGAPID:
			aMFUENGAPID = ie.Value.AMFUENGAPID // reject
			ran.Log.Debugln("decode IE AmfUeNgapID")
		case ngapType.ProtocolIEIDRANUENGAPID:
			rANUENGAPID = ie.Value.RANUENGAPID // reject
			ran.Log.Debugln("decode IE RanUeNgapID")
		case ngapType.ProtocolIEIDPDUSessionResourceNotifyList: // reject
			pDUSessionResourceNotifyList = ie.Value.PDUSessionResourceNotifyList
			ran.Log.Debugln("decode IE pDUSessionResourceNotifyList")
			if pDUSessionResourceNotifyList == nil {
				ran.Log.Errorln("pDUSessionResourceNotifyList is nil")
			}
		case ngapType.ProtocolIEIDPDUSessionResourceReleasedListNot: // ignore
			pDUSessionResourceReleasedListNot = ie.Value.PDUSessionResourceReleasedListNot
			ran.Log.Debugln("decode IE PDUSessionResourceReleasedListNot")
			if pDUSessionResourceReleasedListNot == nil {
				ran.Log.Errorln("PDUSessionResourceReleasedListNot is nil")
			}
		case ngapType.ProtocolIEIDUserLocationInformation: // optional, ignore
			userLocationInformation = ie.Value.UserLocationInformation
			ran.Log.Debugln("decode IE userLocationInformation")
			if userLocationInformation == nil {
				ran.Log.Warnln("userLocationInformation is nil [optional]")
			}
		}
	}

	if rANUENGAPID == nil {
		ran.Log.Errorln("RANUENGAPID IE missing from PDUSessionResourceNotify")
		return
	}
	if aMFUENGAPID == nil {
		ran.Log.Errorln("AMFUENGAPID IE missing from PDUSessionResourceNotify")
		return
	}
	if pDUSessionResourceNotifyList == nil {
		ran.Log.Errorln("PDUSessionResourceNotifyList IE missing from PDUSessionResourceNotify")
		return
	}

	ranUe = ran.RanUeFindByRanUeNgapID(rANUENGAPID.Value)
	if ranUe == nil {
		ran.Log.Warnf("No UE Context[RanUeNgapID: %d]", rANUENGAPID.Value)
	}

	ranUe = context.AMF_Self().RanUeFindByAmfUeNgapID(aMFUENGAPID.Value)
	if ranUe == nil {
		ran.Log.Warnf("No UE Context[AmfUeNgapID: %d]", aMFUENGAPID.Value)
		return
	}

	ranUe.SetRan(ran)
	ranUe.Log.Debugf("AmfUeNgapID[%d] RanUeNgapID[%d]", ranUe.AmfUeNgapId, ranUe.RanUeNgapId)
	amfUe := ranUe.AmfUe
	if amfUe == nil {
		ranUe.Log.Errorln("amfUe is nil")
		return
	}

	if userLocationInformation != nil {
		ranUe.UpdateLocation(userLocationInformation)
	}

	ranUe.Log.Debugln("send PDUSessionResourceNotifyTransfer to SMF")

	for _, item := range pDUSessionResourceNotifyList.List {
		pduSessionID := int32(item.PDUSessionID.Value)
		transfer := item.PDUSessionResourceNotifyTransfer
		smContext, ok := amfUe.SmContextFindByPDUSessionID(pduSessionID)
		if !ok {
			recordUnknownSmContext(ranUe, "PDUSessionResourceNotify", pduSessionID)
			continue
		}
		response, errResponse, problemDetail, err := consumer.SendUpdateSmContextN2Info(ctx, amfUe, smContext,
			models.N2SMINFOTYPE_PDU_RES_NTY, transfer)
		if err != nil {
			ranUe.Log.Errorf("SendUpdateSmContextN2Info[PDUSessionResourceNotifyTransfer] Error: %+v", err)
		}

		if response != nil {
			responseData := response.GetJsonData()
			n1Msg, err1 := util.ReadAndCleanupBinaryTempFile(response.GetBinaryDataN1SmMessage())
			if err1 != nil {
				ranUe.Log.Errorf("readAll BinaryDataN1SmMessage failed: %v", err1)
			}
			n2Info, err2 := util.ReadAndCleanupBinaryTempFile(response.GetBinaryDataN2SmInformation())
			if err2 != nil {
				ranUe.Log.Errorf("readAll BinaryDataN2SmInformation failed: %v", err2)
			}
			if n2Info != nil {
				switch responseData.GetN2SmInfoType() {
				case models.N2SMINFOTYPE_PDU_RES_MOD_REQ:
					ranUe.Log.Debugln("AMF Transfer NGAP PDU Resource Modify Req from SMF")
					var nasPdu []byte
					if n1Msg != nil {
						pduSessionId := uint8(pduSessionID)
						nasPdu, err = gmm_message.BuildDLNASTransport(amfUe, ran.AccessType(), nasMessage.PayloadContainerTypeN1SMInfo, n1Msg, pduSessionId, nil, nil, 0)
						if err != nil {
							ranUe.Log.Warnf("GMM Message build DL NAS Transport filaed: %v", err)
						}
					}
					list := ngapType.PDUSessionResourceModifyListModReq{}
					ngap_message.AppendPDUSessionResourceModifyListModReq(&list, pduSessionID, nasPdu, n2Info)
					ngap_message.SendPDUSessionResourceModifyRequest(ranUe, list)
				}
			}
		} else if errResponse != nil {
			errCause, _ := smContextUpdateErrorCause(errResponse)
			binaryDataN1SmMessage, err1 := util.ReadAndCleanupBinaryTempFile(errResponse.GetBinaryDataN1SmMessage())
			if err1 != nil {
				ranUe.Log.Errorf("readAll BinaryDataN1SmMessage failed: %v", err1)
			}
			ranUe.Log.Warnf("PDU Session Modification is rejected by SMF[pduSessionId:%d], Error[%s]",
				pduSessionID, errCause)
			if binaryDataN1SmMessage != nil {
				gmm_message.SendDLNASTransport(
					ranUe, ran.AccessType(), nasMessage.PayloadContainerTypeN1SMInfo, binaryDataN1SmMessage, pduSessionID, 0, nil, 0)
			}
			// TODO: handle n2 info transfer
		} else if err != nil {
			return
		} else {
			// TODO: error handling
			ranUe.Log.Errorf("Failed to Update smContext[pduSessionID: %d], Error[%v]", pduSessionID, problemDetail)
			return
		}
	}

	if pDUSessionResourceReleasedListNot != nil {
		ranUe.Log.Debugln("send PDUSessionResourceNotifyReleasedTransfer to SMF")
		for _, item := range pDUSessionResourceReleasedListNot.List {
			pduSessionID := int32(item.PDUSessionID.Value)
			transfer := item.PDUSessionResourceNotifyReleasedTransfer
			smContext, ok := amfUe.SmContextFindByPDUSessionID(pduSessionID)
			if !ok {
				recordUnknownSmContext(ranUe, "PDUSessionResourceNotify", pduSessionID)
				continue
			}
			response, errResponse, problemDetail, err := consumer.SendUpdateSmContextN2Info(ctx, amfUe, smContext,
				models.N2SMINFOTYPE_PDU_RES_NTY_REL, transfer)
			if err != nil {
				ranUe.Log.Errorf("SendUpdateSmContextN2Info[PDUSessionResourceNotifyReleasedTransfer] Error: %+v", err)
			}
			if response != nil {
				responseData := response.GetJsonData()
				n1Msg, err1 := util.ReadAndCleanupBinaryTempFile(response.GetBinaryDataN1SmMessage())
				if err1 != nil {
					ranUe.Log.Errorf("readAll BinaryDataN1SmMessage failed: %v", err1)
				}
				n2Info, err2 := util.ReadAndCleanupBinaryTempFile(response.GetBinaryDataN2SmInformation())
				if err2 != nil {
					ranUe.Log.Errorf("readAll BinaryDataN2SmInformation failed: %v", err2)
				}
				BuildAndSendN1N2Msg(ranUe, ran.AccessType(), n1Msg, n2Info, responseData.GetN2SmInfoType(), pduSessionID)
			} else if errResponse != nil {
				errJSON, _ := errResponse.GetJsonDataOk()
				binaryDataN1SmMessage, err1 := util.ReadAndCleanupBinaryTempFile(errResponse.GetBinaryDataN1SmMessage())
				if err1 != nil {
					ranUe.Log.Errorf("readAll BinaryDataN1SmMessage failed: %v", err1)
				}
				ranUe.Log.Warnf("PDU Session Release is rejected by SMF[pduSessionId:%d], Error[%s]",
					pduSessionID, errJSON.Error.Cause)
				if binaryDataN1SmMessage != nil {
					gmm_message.SendDLNASTransport(ranUe, ran.AccessType(), nasMessage.PayloadContainerTypeN1SMInfo, binaryDataN1SmMessage, pduSessionID, 0, nil, 0)
				}
			} else if err != nil {
				return
			} else {
				// TODO: error handling
				ranUe.Log.Errorf("Failed to Update smContext[pduSessionID: %d], Error[%v]", pduSessionID, problemDetail)
				return
			}
		}
	}
}

func HandlePDUSessionResourceModifyIndication(ctx ctxt.Context, ran *context.AmfRan, message *ngapType.NGAPPDU) {
	var aMFUENGAPID *ngapType.AMFUENGAPID
	var rANUENGAPID *ngapType.RANUENGAPID
	var pduSessionResourceModifyIndicationList *ngapType.PDUSessionResourceModifyListModInd

	var iesCriticalityDiagnostics ngapType.CriticalityDiagnosticsIEList

	var ranUe *context.RanUe

	if message == nil {
		ran.Log.Errorln("NGAP Message is nil")
		return
	}
	initiatingMessage := message.InitiatingMessage // reject
	if initiatingMessage == nil {
		ran.Log.Errorln("InitiatingMessage is nil")
		cause := ngapType.Cause{
			Present: ngapType.CausePresentProtocol,
			Protocol: &ngapType.CauseProtocol{
				Value: ngapType.CauseProtocolPresentAbstractSyntaxErrorReject,
			},
		}
		ngap_message.SendErrorIndication(ran, nil, nil, &cause, nil)
		return
	}
	pDUSessionResourceModifyIndication := initiatingMessage.Value.PDUSessionResourceModifyIndication
	if pDUSessionResourceModifyIndication == nil {
		ran.Log.Errorln("PDUSessionResourceModifyIndication is nil")
		cause := ngapType.Cause{
			Present: ngapType.CausePresentProtocol,
			Protocol: &ngapType.CauseProtocol{
				Value: ngapType.CauseProtocolPresentAbstractSyntaxErrorReject,
			},
		}
		ngap_message.SendErrorIndication(ran, nil, nil, &cause, nil)
		return
	}

	ran.Log.Infoln("handle PDU Session Resource Modify Indication")

	for _, ie := range pDUSessionResourceModifyIndication.ProtocolIEs.List {
		switch ie.Id.Value {
		case ngapType.ProtocolIEIDAMFUENGAPID: // reject
			aMFUENGAPID = ie.Value.AMFUENGAPID
			ran.Log.Debugln("decode IE AmfUeNgapID")
			if aMFUENGAPID == nil {
				ran.Log.Errorln("AmfUeNgapID is nil")
				item := buildCriticalityDiagnosticsIEItem(
					ngapType.ProtocolIEIDAMFUENGAPID)
				iesCriticalityDiagnostics.List = append(iesCriticalityDiagnostics.List, item)
			}
		case ngapType.ProtocolIEIDRANUENGAPID: // reject
			rANUENGAPID = ie.Value.RANUENGAPID
			ran.Log.Debugln("decode IE RanUeNgapID")
			if rANUENGAPID == nil {
				ran.Log.Errorln("RanUeNgapID is nil")
				item := buildCriticalityDiagnosticsIEItem(
					ngapType.ProtocolIEIDRANUENGAPID)
				iesCriticalityDiagnostics.List = append(iesCriticalityDiagnostics.List, item)
			}
		case ngapType.ProtocolIEIDPDUSessionResourceModifyListModInd: // reject
			pduSessionResourceModifyIndicationList = ie.Value.PDUSessionResourceModifyListModInd
			ran.Log.Debugln("decode IE PDUSessionResourceModifyListModInd")
			if pduSessionResourceModifyIndicationList == nil {
				ran.Log.Errorln("PDUSessionResourceModifyListModInd is nil")
				item := buildCriticalityDiagnosticsIEItem(
					ngapType.ProtocolIEIDPDUSessionResourceModifyListModInd)
				iesCriticalityDiagnostics.List = append(iesCriticalityDiagnostics.List, item)
			}
		}
	}

	if len(iesCriticalityDiagnostics.List) > 0 {
		ran.Log.Errorln("Has missing reject IE(s)")

		procedureCode := ngapType.ProcedureCodePDUSessionResourceModifyIndication
		triggeringMessage := ngapType.TriggeringMessagePresentInitiatingMessage
		procedureCriticality := ngapType.CriticalityPresentReject
		criticalityDiagnostics := buildCriticalityDiagnostics(&procedureCode, &triggeringMessage, &procedureCriticality,
			&iesCriticalityDiagnostics)
		ngap_message.SendErrorIndication(ran, nil, nil, nil, &criticalityDiagnostics)
		return
	}
	if rANUENGAPID == nil {
		ran.Log.Errorln("RanUeNgapID is missing")
		return
	}
	if pduSessionResourceModifyIndicationList == nil {
		ran.Log.Errorln("PDUSessionResourceModifyListModInd is missing")
		return
	}

	ranUe = ran.RanUeFindByRanUeNgapID(rANUENGAPID.Value)
	if ranUe == nil {
		ran.Log.Errorf("No UE Context[RanUeNgapID: %d]", rANUENGAPID.Value)
		cause := ngapType.Cause{
			Present: ngapType.CausePresentRadioNetwork,
			RadioNetwork: &ngapType.CauseRadioNetwork{
				Value: ngapType.CauseRadioNetworkPresentUnknownLocalUENGAPID,
			},
		}
		ngap_message.SendErrorIndication(ran, nil, nil, &cause, nil)
		return
	}

	ran.Log.Debugf("UE Context AmfUeNgapID[%d] RanUeNgapID[%d]", ranUe.AmfUeNgapId, ranUe.RanUeNgapId)

	amfUe := ranUe.AmfUe
	if amfUe == nil {
		ran.Log.Errorln("AmfUe is nil")
		return
	}
	// Lawful Interception IRI-POI: reported for every indication. NG-RAN sends one when dual
	// connectivity is activated or released (TS 37.340 clause 10), and what changed is in the
	// transfers, which the AMF passes to the SMF unread.
	reportLocationUpdate(amfUe)

	pduSessionResourceModifyListModCfm := ngapType.PDUSessionResourceModifyListModCfm{}
	pduSessionResourceFailedToModifyListModCfm := ngapType.PDUSessionResourceFailedToModifyListModCfm{}

	ran.Log.Debugln("send PDUSessionResourceModifyIndicationTransfer to SMF")
	for _, item := range pduSessionResourceModifyIndicationList.List {
		pduSessionID := int32(item.PDUSessionID.Value)
		transfer := item.PDUSessionResourceModifyIndicationTransfer
		smContext, ok := amfUe.SmContextFindByPDUSessionID(pduSessionID)
		if !ok {
			recordUnknownSmContext(ranUe, "PDUSessionResourceModifyIndication", pduSessionID)
			continue
		}
		response, errResponse, _, err := consumer.SendUpdateSmContextN2Info(ctx, amfUe, smContext,
			models.N2SMINFOTYPE_PDU_RES_MOD_IND, transfer)
		if err != nil {
			ran.Log.Errorf("SendUpdateSmContextN2Info Error: %s", err.Error())
		}

		if response != nil && response.HasBinaryDataN2SmInformation() {
			binaryDataN2SmInformation, err := util.ReadAndCleanupBinaryTempFile(response.GetBinaryDataN2SmInformation())
			if err != nil {
				ranUe.Log.Errorf("readAll BinaryDataN2SmInformation failed: %v", err)
			}
			ngap_message.AppendPDUSessionResourceModifyListModCfm(&pduSessionResourceModifyListModCfm, int64(pduSessionID),
				binaryDataN2SmInformation)
		}
		if errResponse != nil && errResponse.HasBinaryDataN2SmInformation() {
			binaryDataN2SmInformation, err := util.ReadAndCleanupBinaryTempFile(errResponse.GetBinaryDataN2SmInformation())
			if err != nil {
				ranUe.Log.Errorf("readAll BinaryDataN2SmInformation failed: %v", err)
			}
			ngap_message.AppendPDUSessionResourceFailedToModifyListModCfm(&pduSessionResourceFailedToModifyListModCfm,
				int64(pduSessionID), binaryDataN2SmInformation)
		}
	}

	ngap_message.SendPDUSessionResourceModifyConfirm(ranUe, pduSessionResourceModifyListModCfm,
		pduSessionResourceFailedToModifyListModCfm, nil)
}

func HandleInitialContextSetupResponse(ctx ctxt.Context, ran *context.AmfRan, message *ngapType.NGAPPDU) {
	var aMFUENGAPID *ngapType.AMFUENGAPID
	var rANUENGAPID *ngapType.RANUENGAPID
	var pDUSessionResourceSetupResponseList *ngapType.PDUSessionResourceSetupListCxtRes
	var pDUSessionResourceFailedToSetupList *ngapType.PDUSessionResourceFailedToSetupListCxtRes
	var criticalityDiagnostics *ngapType.CriticalityDiagnostics

	if message == nil {
		ran.Log.Errorln("NGAP Message is nil")
		return
	}
	successfulOutcome := message.SuccessfulOutcome
	if successfulOutcome == nil {
		ran.Log.Errorln("SuccessfulOutcome is nil")
		return
	}
	initialContextSetupResponse := successfulOutcome.Value.InitialContextSetup
	if initialContextSetupResponse == nil {
		ran.Log.Errorln("InitialContextSetupResponse is nil")
		return
	}

	ran.Log.Infoln("handle Initial Context Setup Response")

	for _, ie := range initialContextSetupResponse.ProtocolIEs.List {
		switch ie.Id.Value {
		case ngapType.ProtocolIEIDAMFUENGAPID:
			aMFUENGAPID = ie.Value.AMFUENGAPID
			ran.Log.Debugln("decode IE AmfUeNgapID")
			if aMFUENGAPID == nil {
				ran.Log.Warnln("AmfUeNgapID is nil")
			}
		case ngapType.ProtocolIEIDRANUENGAPID:
			rANUENGAPID = ie.Value.RANUENGAPID
			ran.Log.Debugln("decode IE RanUeNgapID")
			if rANUENGAPID == nil {
				ran.Log.Warnln("RanUeNgapID is nil")
			}
		case ngapType.ProtocolIEIDPDUSessionResourceSetupListCxtRes:
			pDUSessionResourceSetupResponseList = ie.Value.PDUSessionResourceSetupListCxtRes
			ran.Log.Debugln("decode IE PDUSessionResourceSetupResponseList")
			if pDUSessionResourceSetupResponseList == nil {
				ran.Log.Warnln("PDUSessionResourceSetupResponseList is nil")
			}
		case ngapType.ProtocolIEIDPDUSessionResourceFailedToSetupListCxtRes:
			pDUSessionResourceFailedToSetupList = ie.Value.PDUSessionResourceFailedToSetupListCxtRes
			ran.Log.Debugln("decode IE PDUSessionResourceFailedToSetupList")
			if pDUSessionResourceFailedToSetupList == nil {
				ran.Log.Warnln("PDUSessionResourceFailedToSetupList is nil")
			}
		case ngapType.ProtocolIEIDCriticalityDiagnostics:
			criticalityDiagnostics = ie.Value.CriticalityDiagnostics
			ran.Log.Debugln("decode IE Criticality Diagnostics")
			if criticalityDiagnostics == nil {
				ran.Log.Warnln("Criticality Diagnostics is nil")
			}
		}
	}

	if rANUENGAPID == nil {
		ran.Log.Errorln("RANUENGAPID IE missing from InitialContextSetupResponse")
		return
	}

	ranUe := findRanUeByRanNgapID(ran, rANUENGAPID)
	if ranUe == nil {
		ran.Log.Errorf("No UE Context[RanUeNgapID: %d]", rANUENGAPID.Value)
		return
	}
	amfUe := ranUe.AmfUe
	if amfUe == nil {
		ran.Log.Errorln("amfUe is nil")
		return
	}
	ranUe.SentPendingSetup = nil // the gNB knows the UE

	ran.Log.Debugf("RanUeNgapID[%d] AmfUeNgapID[%d]", ranUe.RanUeNgapId, ranUe.AmfUeNgapId)

	if pDUSessionResourceSetupResponseList != nil {
		ranUe.Log.Debugln("send PDUSessionResourceSetupResponseTransfer to SMF")

		for _, item := range pDUSessionResourceSetupResponseList.List {
			pduSessionID := int32(item.PDUSessionID.Value)
			transfer := item.PDUSessionResourceSetupResponseTransfer
			smContext, ok := amfUe.SmContextFindByPDUSessionID(pduSessionID)
			if !ok {
				recordUnknownSmContext(ranUe, "InitialContextSetupResponse", pduSessionID)
				continue
			}
			// response, _, _, err := consumer.SendUpdateSmContextN2Info(amfUe, pduSessionID,
			response, errResponse, _, err := consumer.SendUpdateSmContextN2Info(ctx, amfUe, smContext,
				models.N2SMINFOTYPE_PDU_RES_SETUP_RSP, transfer)
			if err != nil {
				ranUe.Log.Errorf("SendUpdateSmContextN2Info[PDUSessionResourceSetupResponseTransfer] Error: %+v", err)
			}
			// RAN initiated QoS Flow Mobility in subclause 5.2.2.3.7
			if response != nil && response.HasBinaryDataN2SmInformation() {
				// TODO: n2SmInfo send to RAN
			} else if response == nil {
				// error handling
				ranUe.Log.Errorf("SendUpdateSmContextN2Info[PDUSessionResourceSetupResponseTransfer] Error: received error response from SMF")
				if errResponse != nil {
					responseData := errResponse.GetJsonData()
					n1Msg, err := util.ReadAndCleanupBinaryTempFile(errResponse.GetBinaryDataN1SmMessage())
					if err != nil {
						ranUe.Log.Errorf("readAll BinaryDataN1SmMessage failed: %v", err)
					}
					n2Info, err := util.ReadAndCleanupBinaryTempFile(errResponse.GetBinaryDataN2SmInformation())
					if err != nil {
						ranUe.Log.Errorf("readAll BinaryDataN2SmInformation failed: %v", err)
					}
					BuildAndSendN1N2Msg(ranUe, ran.AccessType(), n1Msg, n2Info, responseData.GetN2SmInfoType(), pduSessionID)
				}
			}
		}
	}

	if pDUSessionResourceFailedToSetupList != nil {
		ranUe.Log.Debugln("send PDUSessionResourceSetupUnsuccessfulTransfer to SMF")

		for _, item := range pDUSessionResourceFailedToSetupList.List {
			pduSessionID := int32(item.PDUSessionID.Value)
			transfer := item.PDUSessionResourceSetupUnsuccessfulTransfer
			smContext, ok := amfUe.SmContextFindByPDUSessionID(pduSessionID)
			if !ok {
				recordUnknownSmContext(ranUe, "InitialContextSetupResponse", pduSessionID)
				continue
			}
			// response, _, _, err := consumer.SendUpdateSmContextN2Info(amfUe, pduSessionID,
			_, _, _, err := consumer.SendUpdateSmContextN2Info(ctx, amfUe, smContext,
				models.N2SMINFOTYPE_PDU_RES_SETUP_FAIL, transfer)
			if err != nil {
				ranUe.Log.Errorf("SendUpdateSmContextN2Info[PDUSessionResourceSetupUnsuccessfulTransfer] Error: %+v", err)
			}

			// if response != nil && response.BinaryDataN2SmInformation != nil {
			// TODO: n2SmInfo send to RAN
			// } else if response == nil {
			// TODO: error handling
			// }
		}
	}

	if ranUe.Ran.AccessType() == models.ACCESSTYPE_NON_3_GPP_ACCESS {
		ngap_message.SendDownlinkNasTransport(ranUe, amfUe.RegistrationAcceptForNon3GPPAccess, nil)
	}

	if criticalityDiagnostics != nil {
		printCriticalityDiagnostics(ran, criticalityDiagnostics)
	}
	ranUe.RecvdInitialContextSetupResponse = true
	amfUe.PublishUeCtxtInfo(ran.AccessType())
	context.StoreContextInDB(amfUe)
}

func HandleInitialContextSetupFailure(ctx ctxt.Context, ran *context.AmfRan, message *ngapType.NGAPPDU) {
	var aMFUENGAPID *ngapType.AMFUENGAPID
	var rANUENGAPID *ngapType.RANUENGAPID
	var pDUSessionResourceFailedToSetupList *ngapType.PDUSessionResourceFailedToSetupListCxtFail
	var cause *ngapType.Cause
	var criticalityDiagnostics *ngapType.CriticalityDiagnostics

	if message == nil {
		ran.Log.Errorln("NGAP Message is nil")
		return
	}
	unsuccessfulOutcome := message.UnsuccessfulOutcome
	if unsuccessfulOutcome == nil {
		ran.Log.Errorln("UnsuccessfulOutcome is nil")
		return
	}
	initialContextSetupFailure := unsuccessfulOutcome.Value.InitialContextSetup
	if initialContextSetupFailure == nil {
		ran.Log.Errorln("InitialContextSetupFailure is nil")
		return
	}

	ran.Log.Infoln("handle Initial Context Setup Failure")

	for _, ie := range initialContextSetupFailure.ProtocolIEs.List {
		switch ie.Id.Value {
		case ngapType.ProtocolIEIDAMFUENGAPID:
			aMFUENGAPID = ie.Value.AMFUENGAPID
			ran.Log.Debugln("decode IE AmfUeNgapID")
			if aMFUENGAPID == nil {
				ran.Log.Warnln("AmfUeNgapID is nil")
			}
		case ngapType.ProtocolIEIDRANUENGAPID:
			rANUENGAPID = ie.Value.RANUENGAPID
			ran.Log.Debugln("decode IE RanUeNgapID")
			if rANUENGAPID == nil {
				ran.Log.Warnln("RanUeNgapID is nil")
			}
		case ngapType.ProtocolIEIDPDUSessionResourceFailedToSetupListCxtFail:
			pDUSessionResourceFailedToSetupList = ie.Value.PDUSessionResourceFailedToSetupListCxtFail
			ran.Log.Debugln("decode IE PDUSessionResourceFailedToSetupList")
			if pDUSessionResourceFailedToSetupList == nil {
				ran.Log.Warnln("PDUSessionResourceFailedToSetupList is nil")
			}
		case ngapType.ProtocolIEIDCause:
			cause = ie.Value.Cause
			ran.Log.Debugln("decode IE Cause")
			if cause == nil {
				ran.Log.Warnln("Cause is nil")
			}
		case ngapType.ProtocolIEIDCriticalityDiagnostics:
			criticalityDiagnostics = ie.Value.CriticalityDiagnostics
			ran.Log.Debugln("decode IE Criticality Diagnostics")
			if criticalityDiagnostics == nil {
				ran.Log.Warnln("CriticalityDiagnostics is nil")
			}
		}
	}

	printAndGetCause(ran, cause)

	if criticalityDiagnostics != nil {
		printCriticalityDiagnostics(ran, criticalityDiagnostics)
	}

	if rANUENGAPID == nil {
		ran.Log.Errorln("RANUENGAPID IE missing from InitialContextSetupFailure")
		return
	}

	ranUe := findRanUeByRanNgapID(ran, rANUENGAPID)
	if ranUe == nil {
		ran.Log.Errorf("No UE Context[RanUeNgapID: %d]", rANUENGAPID.Value)
		return
	}
	amfUe := ranUe.AmfUe
	if amfUe == nil {
		ran.Log.Errorln("amfUe is nil")
		return
	}
	ranUe.SentPendingSetup = nil // the gNB knows the UE

	// T3550 is one per UE; only this access's means a registration on this access waits.
	if amfUe.T3550 != nil && amfUe.T3550AccessType == ran.AccessType() {
		amfUe.T3550.Stop()
		amfUe.T3550 = nil
		// Lawful Interception IRI-POI: the registration procedure ends with the access
		// Deregistered.
		reportAbortedRegistration(amfUe, ran.AccessType(), false)
		amfUe.State[ran.AccessType()].Set(context.Deregistered)
		amfUe.ClearRegistrationRequestData(ran.AccessType())
	}
	if pDUSessionResourceFailedToSetupList != nil {
		ranUe.Log.Debugln("Send PDUSessionResourceSetupUnsuccessfulTransfer to SMF")

		for _, item := range pDUSessionResourceFailedToSetupList.List {
			pduSessionID := int32(item.PDUSessionID.Value)
			transfer := item.PDUSessionResourceSetupUnsuccessfulTransfer
			smContext, ok := amfUe.SmContextFindByPDUSessionID(pduSessionID)
			if !ok {
				// Expected here rather than a fault: the context setup failed, so there
				// is no established session to reconcile and nothing to tell the SMF.
				// Counted under this message so it can be excluded from an alert.
				recordUnknownSmContext(ranUe, "InitialContextSetupFailure", pduSessionID)
				continue
			}
			_, _, _, err := consumer.SendUpdateSmContextN2Info(ctx, amfUe, smContext,
				models.N2SMINFOTYPE_PDU_RES_SETUP_FAIL, transfer)
			if err != nil {
				ranUe.Log.Errorf("SendUpdateSmContextN2Info[PDUSessionResourceSetupUnsuccessfulTransfer] Error: %+v", err)
			}

			// if response != nil && response.BinaryDataN2SmInformation != nil {
			// TODO: n2SmInfo send to RAN
			// } else if response == nil {
			// TODO: error handling
			// }
		}
	}
}

func HandleUEContextReleaseRequest(ctx ctxt.Context, ran *context.AmfRan, message *ngapType.NGAPPDU) {
	var aMFUENGAPID *ngapType.AMFUENGAPID
	var rANUENGAPID *ngapType.RANUENGAPID
	var pDUSessionResourceList *ngapType.PDUSessionResourceListCxtRelReq
	var cause *ngapType.Cause

	if message == nil {
		ran.Log.Errorln("NGAP Message is nil")
		return
	}
	initiatingMessage := message.InitiatingMessage
	if initiatingMessage == nil {
		ran.Log.Errorln("InitiatingMessage is nil")
		return
	}
	uEContextReleaseRequest := initiatingMessage.Value.UEContextReleaseRequest
	if uEContextReleaseRequest == nil {
		ran.Log.Errorln("UEContextReleaseRequest is nil")
		return
	}

	ran.Log.Infoln("UE Context Release Request")

	for _, ie := range uEContextReleaseRequest.ProtocolIEs.List {
		switch ie.Id.Value {
		case ngapType.ProtocolIEIDAMFUENGAPID:
			aMFUENGAPID = ie.Value.AMFUENGAPID
			ran.Log.Debugln("decode IE AmfUeNgapID")
			if aMFUENGAPID == nil {
				ran.Log.Errorln("AmfUeNgapID is nil")
				return
			}
		case ngapType.ProtocolIEIDRANUENGAPID:
			rANUENGAPID = ie.Value.RANUENGAPID
			ran.Log.Debugln("decode IE RanUeNgapID")
			if rANUENGAPID == nil {
				ran.Log.Errorln("RanUeNgapID is nil")
				return
			}
		case ngapType.ProtocolIEIDPDUSessionResourceListCxtRelReq:
			pDUSessionResourceList = ie.Value.PDUSessionResourceListCxtRelReq
			ran.Log.Debugln("decode IE Pdu Session Resource List")
		case ngapType.ProtocolIEIDCause:
			cause = ie.Value.Cause
			ran.Log.Debugln("decode IE Cause")
			if cause == nil {
				ran.Log.Warnln("Cause is nil")
			}
		}
	}

	ranUe := findRanUeByAmfNgapID(ran, aMFUENGAPID)
	if ranUe == nil {
		ranUe = findRanUeByRanNgapID(ran, rANUENGAPID)
	}
	if ranUe == nil {
		switch {
		case aMFUENGAPID != nil && rANUENGAPID != nil:
			ran.Log.Errorf("No RanUe Context[AmfUeNgapID: %d, RanUeNgapID: %d]", aMFUENGAPID.Value, rANUENGAPID.Value)
		case aMFUENGAPID != nil:
			ran.Log.Errorf("No RanUe Context[AmfUeNgapID: %d]", aMFUENGAPID.Value)
		case rANUENGAPID != nil:
			ran.Log.Errorf("No RanUe Context[RanUeNgapID: %d]", rANUENGAPID.Value)
		default:
			ran.Log.Errorln("No RanUe Context for UEContextReleaseRequest")
		}
		cause = &ngapType.Cause{
			Present: ngapType.CausePresentRadioNetwork,
			RadioNetwork: &ngapType.CauseRadioNetwork{
				Value: ngapType.CauseRadioNetworkPresentUnknownLocalUENGAPID,
			},
		}
		ngap_message.SendErrorIndication(ran, nil, nil, cause, nil)
		return
	}

	ranUe.SetRan(ran)
	ran.Log.Debugf("RanUeNgapID[%d] AmfUeNgapID[%d]", ranUe.RanUeNgapId, ranUe.AmfUeNgapId)

	causeGroup := ngapType.CausePresentRadioNetwork
	causeValue := ngapType.CauseRadioNetworkPresentUnspecified
	if cause != nil {
		causeGroup, causeValue = printAndGetCause(ran, cause)
	}

	amfUe := ranUe.AmfUe
	if amfUe != nil {
		causeAll := context.CauseAll{
			NgapCause: models.NewNgApCause(int32(causeGroup), int32(causeValue)),
		}
		if amfUe.State[ran.AccessType()].Is(context.Registered) {
			ranUe.Log.Infoln("Ue Context in GMM-Registered")
			if pDUSessionResourceList != nil {
				for _, pduSessionReourceItem := range pDUSessionResourceList.List {
					pduSessionID := int32(pduSessionReourceItem.PDUSessionID.Value)
					smContext, ok := amfUe.SmContextFindByPDUSessionID(pduSessionID)
					if !ok {
						recordUnknownSmContext(ranUe, "UEContextReleaseRequest", pduSessionID)
						continue
					}
					response, _, _, err := consumer.SendUpdateSmContextDeactivateUpCnxState(ctx, amfUe, smContext, causeAll)
					if err != nil {
						ranUe.Log.Errorf("Send Update SmContextDeactivate UpCnxState Error[%s]", err.Error())
					} else if response == nil {
						ranUe.Log.Errorln("Send Update SmContextDeactivate UpCnxState Error")
					}
				}
			} else {
				ranUe.Log.Infoln("Pdu Session IDs not received from gNB, Releasing the UE Context with SMF using local context")
				amfUe.SmContextList.Range(func(key, value any) bool {
					smContext := value.(*context.SmContext)
					if !smContext.IsPduSessionActive() {
						ranUe.Log.Infoln("Pdu Session is inactive so not sending deactivate to SMF")
						return false
					}
					response, _, _, err := consumer.SendUpdateSmContextDeactivateUpCnxState(ctx, amfUe, smContext, causeAll)
					if err != nil {
						ranUe.Log.Errorf("Send Update SmContextDeactivate UpCnxState Error[%s]", err.Error())
					} else if response == nil {
						ranUe.Log.Errorln("Send Update SmContextDeactivate UpCnxState Error")
					}
					return true
				})
			}
		} else {
			ranUe.Log.Infoln("Ue Context in Non GMM-Registered")
			amfUe.SmContextList.Range(func(key, value any) bool {
				smContext := value.(*context.SmContext)
				detail, err := consumer.SendReleaseSmContextRequest(amfUe, smContext, &causeAll, "", nil)
				if err != nil {
					ranUe.Log.Errorf("Send ReleaseSmContextRequest Error[%s]", err.Error())
				} else if detail != nil {
					ranUe.Log.Errorf("Send ReleaseSmContextRequeste Error[%s]", detail.GetCause())
				}
				return true
			})
			ngap_message.SendUEContextReleaseCommand(ranUe, context.UeContextReleaseUeContext, causeGroup, causeValue)
			return
		}
	}
	ngap_message.SendUEContextReleaseCommand(ranUe, context.UeContextN2NormalRelease, causeGroup, causeValue)
}

func HandleUEContextModificationResponse(ran *context.AmfRan, message *ngapType.NGAPPDU) {
	var aMFUENGAPID *ngapType.AMFUENGAPID
	var rANUENGAPID *ngapType.RANUENGAPID
	var rRCState *ngapType.RRCState
	var userLocationInformation *ngapType.UserLocationInformation
	var criticalityDiagnostics *ngapType.CriticalityDiagnostics

	var ranUe *context.RanUe

	if message == nil {
		ran.Log.Errorln("NGAP Message is nil")
		return
	}
	successfulOutcome := message.SuccessfulOutcome
	if successfulOutcome == nil {
		ran.Log.Errorln("SuccessfulOutcome is nil")
		return
	}
	uEContextModificationResponse := successfulOutcome.Value.UEContextModification
	if uEContextModificationResponse == nil {
		ran.Log.Errorln("UEContextModificationResponse is nil")
		return
	}

	ran.Log.Infoln("handle UE Context Modification Response")

	for _, ie := range uEContextModificationResponse.ProtocolIEs.List {
		switch ie.Id.Value {
		case ngapType.ProtocolIEIDAMFUENGAPID: // ignore
			aMFUENGAPID = ie.Value.AMFUENGAPID
			ran.Log.Debugln("decode IE AmfUeNgapID")
			if aMFUENGAPID == nil {
				ran.Log.Warnln("AmfUeNgapID is nil")
			}
		case ngapType.ProtocolIEIDRANUENGAPID: // ignore
			rANUENGAPID = ie.Value.RANUENGAPID
			ran.Log.Debugln("decode IE RanUeNgapID")
			if rANUENGAPID == nil {
				ran.Log.Warnln("RanUeNgapID is nil")
			}
		case ngapType.ProtocolIEIDRRCState: // optional, ignore
			rRCState = ie.Value.RRCState
			ran.Log.Debugln("decode IE RRCState")
		case ngapType.ProtocolIEIDUserLocationInformation: // optional, ignore
			userLocationInformation = ie.Value.UserLocationInformation
			ran.Log.Debugln("decode IE UserLocationInformation")
		case ngapType.ProtocolIEIDCriticalityDiagnostics: // optional, ignore
			criticalityDiagnostics = ie.Value.CriticalityDiagnostics
			ran.Log.Debugln("decode IE CriticalityDiagnostics")
		}
	}

	if rANUENGAPID != nil {
		ranUe = ran.RanUeFindByRanUeNgapID(rANUENGAPID.Value)
		if ranUe == nil {
			ran.Log.Warnf("No UE Context[RanUeNgapID: %d]", rANUENGAPID.Value)
		}
	}

	if aMFUENGAPID != nil {
		ranUe = context.AMF_Self().RanUeFindByAmfUeNgapID(aMFUENGAPID.Value)
		if ranUe == nil {
			ran.Log.Warnf("No UE Context[AmfUeNgapID: %d]", aMFUENGAPID.Value)
			return
		}
	}

	if ranUe != nil {
		ranUe.SetRan(ran)
		ranUe.Log.Debugf("AmfUeNgapID[%d] RanUeNgapID[%d]", ranUe.AmfUeNgapId, ranUe.RanUeNgapId)

		if rRCState != nil {
			switch rRCState.Value {
			case ngapType.RRCStatePresentInactive:
				ranUe.Log.Debugln("UE RRC State: Inactive")
			case ngapType.RRCStatePresentConnected:
				ranUe.Log.Debugln("UE RRC State: Connected")
			}
		}

		if userLocationInformation != nil {
			ranUe.UpdateLocation(userLocationInformation)
		}
	}

	if criticalityDiagnostics != nil {
		printCriticalityDiagnostics(ran, criticalityDiagnostics)
	}
}

func HandleUEContextModificationFailure(ran *context.AmfRan, message *ngapType.NGAPPDU) {
	var aMFUENGAPID *ngapType.AMFUENGAPID
	var rANUENGAPID *ngapType.RANUENGAPID
	var cause *ngapType.Cause
	var criticalityDiagnostics *ngapType.CriticalityDiagnostics

	var ranUe *context.RanUe

	if message == nil {
		ran.Log.Errorln("NGAP Message is nil")
		return
	}
	unsuccessfulOutcome := message.UnsuccessfulOutcome
	if unsuccessfulOutcome == nil {
		ran.Log.Errorln("UnsuccessfulOutcome is nil")
		return
	}
	uEContextModificationFailure := unsuccessfulOutcome.Value.UEContextModification
	if uEContextModificationFailure == nil {
		ran.Log.Errorln("UEContextModificationFailure is nil")
		return
	}

	ran.Log.Infoln("handle UE Context Modification Failure")

	for _, ie := range uEContextModificationFailure.ProtocolIEs.List {
		switch ie.Id.Value {
		case ngapType.ProtocolIEIDAMFUENGAPID: // ignore
			aMFUENGAPID = ie.Value.AMFUENGAPID
			ran.Log.Debugln("decode IE AmfUeNgapID")
			if aMFUENGAPID == nil {
				ran.Log.Warnln("AmfUeNgapID is nil")
			}
		case ngapType.ProtocolIEIDRANUENGAPID: // ignore
			rANUENGAPID = ie.Value.RANUENGAPID
			ran.Log.Debugln("decode IE RanUeNgapID")
			if rANUENGAPID == nil {
				ran.Log.Warnln("RanUeNgapID is nil")
			}
		case ngapType.ProtocolIEIDCause: // ignore
			cause = ie.Value.Cause
			ran.Log.Debugln("decode IE Cause")
			if cause == nil {
				ran.Log.Warnln("Cause is nil")
			}
		case ngapType.ProtocolIEIDCriticalityDiagnostics: // optional, ignore
			criticalityDiagnostics = ie.Value.CriticalityDiagnostics
			ran.Log.Debugln("decode IE CriticalityDiagnostics")
		}
	}

	if rANUENGAPID != nil {
		ranUe = ran.RanUeFindByRanUeNgapID(rANUENGAPID.Value)
		if ranUe == nil {
			ran.Log.Warnf("No UE Context[RanUeNgapID: %d]", rANUENGAPID.Value)
		}
	}

	if aMFUENGAPID != nil {
		ranUe = context.AMF_Self().RanUeFindByAmfUeNgapID(aMFUENGAPID.Value)
		if ranUe == nil {
			ran.Log.Warnf("No UE Context[AmfUeNgapID: %d]", aMFUENGAPID.Value)
		}
	}

	if ranUe != nil {
		ranUe.SetRan(ran)
		ran.Log.Debugf("AmfUeNgapID[%d] RanUeNgapID[%d]", ranUe.AmfUeNgapId, ranUe.RanUeNgapId)
	}

	if cause != nil {
		printAndGetCause(ran, cause)
	}

	if criticalityDiagnostics != nil {
		printCriticalityDiagnostics(ran, criticalityDiagnostics)
	}
}

func HandleRRCInactiveTransitionReport(ran *context.AmfRan, message *ngapType.NGAPPDU) {
	var aMFUENGAPID *ngapType.AMFUENGAPID
	var rANUENGAPID *ngapType.RANUENGAPID
	var rRCState *ngapType.RRCState
	var userLocationInformation *ngapType.UserLocationInformation

	if message == nil {
		ran.Log.Errorln("NGAP Message is nil")
		return
	}

	initiatingMessage := message.InitiatingMessage
	if initiatingMessage == nil {
		ran.Log.Errorln("Initiating Message is nil")
		return
	}

	rRCInactiveTransitionReport := initiatingMessage.Value.RRCInactiveTransitionReport
	if rRCInactiveTransitionReport == nil {
		ran.Log.Errorln("RRCInactiveTransitionReport is nil")
		return
	}
	ran.Log.Infoln("handle RRC Inactive Transition Report")

	for i := 0; i < len(rRCInactiveTransitionReport.ProtocolIEs.List); i++ {
		ie := rRCInactiveTransitionReport.ProtocolIEs.List[i]
		switch ie.Id.Value {
		case ngapType.ProtocolIEIDAMFUENGAPID: // reject
			aMFUENGAPID = ie.Value.AMFUENGAPID
			ran.Log.Debugln("decode IE AmfUeNgapID")
			if aMFUENGAPID == nil {
				ran.Log.Errorln("AmfUeNgapID is nil")
				return
			}
		case ngapType.ProtocolIEIDRANUENGAPID: // reject
			rANUENGAPID = ie.Value.RANUENGAPID
			ran.Log.Debugln("decode IE RanUeNgapID")
			if rANUENGAPID == nil {
				ran.Log.Errorln("RanUeNgapID is nil")
				return
			}
		case ngapType.ProtocolIEIDRRCState: // ignore
			rRCState = ie.Value.RRCState
			ran.Log.Debugln("decode IE RRCState")
			if rRCState == nil {
				ran.Log.Errorln("RRCState is nil")
				return
			}
		case ngapType.ProtocolIEIDUserLocationInformation: // ignore
			userLocationInformation = ie.Value.UserLocationInformation
			ran.Log.Debugln("decode IE UserLocationInformation")
			if userLocationInformation == nil {
				ran.Log.Errorln("UserLocationInformation is nil")
				return
			}
		}
	}

	if rANUENGAPID == nil {
		ran.Log.Errorln("RanUeNgapID is nil")
		return
	}

	ranUe := ran.RanUeFindByRanUeNgapID(rANUENGAPID.Value)
	if ranUe == nil {
		ran.Log.Warnf("No UE Context[RanUeNgapID: %d]", rANUENGAPID.Value)
	} else {
		ran.Log.Debugf("RANUENGAPID[%d] AMFUENGAPID[%d]", ranUe.RanUeNgapId, ranUe.AmfUeNgapId)

		if rRCState != nil {
			switch rRCState.Value {
			case ngapType.RRCStatePresentInactive:
				ran.Log.Debugln("UE RRC State: Inactive")
			case ngapType.RRCStatePresentConnected:
				ran.Log.Debugln("UE RRC State: Connected")
			}
		}
		ranUe.UpdateLocation(userLocationInformation)
	}
}

func HandleHandoverNotify(ctx ctxt.Context, ran *context.AmfRan, message *ngapType.NGAPPDU) {
	var aMFUENGAPID *ngapType.AMFUENGAPID
	var rANUENGAPID *ngapType.RANUENGAPID
	var userLocationInformation *ngapType.UserLocationInformation

	if message == nil {
		ran.Log.Errorln("NGAP Message is nil")
		return
	}

	initiatingMessage := message.InitiatingMessage
	if initiatingMessage == nil {
		ran.Log.Errorln("Initiating Message is nil")
		return
	}
	HandoverNotify := initiatingMessage.Value.HandoverNotification
	if HandoverNotify == nil {
		ran.Log.Errorln("HandoverNotify is nil")
		return
	}

	ran.Log.Infoln("handle Handover notification")

	for i := 0; i < len(HandoverNotify.ProtocolIEs.List); i++ {
		ie := HandoverNotify.ProtocolIEs.List[i]
		switch ie.Id.Value {
		case ngapType.ProtocolIEIDAMFUENGAPID:
			aMFUENGAPID = ie.Value.AMFUENGAPID
			ran.Log.Debugln("decode IE AmfUeNgapID")
			if aMFUENGAPID == nil {
				ran.Log.Errorln("AMFUENGAPID is nil")
				return
			}
		case ngapType.ProtocolIEIDRANUENGAPID:
			rANUENGAPID = ie.Value.RANUENGAPID
			ran.Log.Debugln("decode IE RanUeNgapID")
			if rANUENGAPID == nil {
				ran.Log.Errorln("RANUENGAPID is nil")
				return
			}
		case ngapType.ProtocolIEIDUserLocationInformation:
			userLocationInformation = ie.Value.UserLocationInformation
			ran.Log.Debugln("decode IE userLocationInformation")
			if userLocationInformation == nil {
				ran.Log.Errorln("userLocationInformation is nil")
				return
			}
		}
	}
	if aMFUENGAPID == nil {
		ran.Log.Errorln("AMFUENGAPID is missing")
		return
	}
	if rANUENGAPID == nil {
		ran.Log.Errorln("RANUENGAPID is missing")
		return
	}

	targetUe := ran.RanUeFindByRanUeNgapID(rANUENGAPID.Value)

	if targetUe == nil {
		ran.Log.Errorf("No RanUe Context[AmfUeNgapID: %d]", aMFUENGAPID.Value)
		cause := ngapType.Cause{
			Present: ngapType.CausePresentRadioNetwork,
			RadioNetwork: &ngapType.CauseRadioNetwork{
				Value: ngapType.CauseRadioNetworkPresentUnknownLocalUENGAPID,
			},
		}
		ngap_message.SendErrorIndication(ran, nil, nil, &cause, nil)
		return
	}

	if userLocationInformation != nil {
		targetUe.UpdateLocation(userLocationInformation)
	}
	amfUe := targetUe.AmfUe
	if amfUe == nil {
		ran.Log.Errorln("AmfUe is nil")
		return
	}
	// Lawful Interception IRI-POI: the UE is now on the target NG-RAN node.
	reportLocationUpdate(amfUe)
	sourceUe := targetUe.SourceUe
	if sourceUe == nil {
		// TODO: Send to S-AMF
		// Desciibed in (23.502 4.9.1.3.3) [conditional] 6a.Namf_Communication_N2InfoNotify.
		ran.Log.Errorln("N2 Handover between AMF has not been implemented yet")
	} else {
		ran.Log.Infoln("handle Handover notification Finshed")
		for _, pduSessionid := range targetUe.SuccessPduSessionId {
			smContext, ok := amfUe.SmContextFindByPDUSessionID(pduSessionid)
			if !ok {
				recordUnknownSmContext(sourceUe, "HandoverNotify", pduSessionid)
				continue
			}
			_, _, _, err := consumer.SendUpdateSmContextN2HandoverComplete(ctx, amfUe, smContext, "", nil)
			if err != nil {
				ran.Log.Errorf("Send UpdateSmContextN2HandoverComplete Error[%s]", err.Error())
			}
		}
		amfUe.AttachRanUe(targetUe)
		context.StoreContextInDB(amfUe)
		ngap_message.SendUEContextReleaseCommand(sourceUe, context.UeContextReleaseHandover, ngapType.CausePresentRadioNetwork,
			ngapType.CauseRadioNetworkPresentSuccessfulHandover)
	}
	targetUe.SentInitialContextSetupRequest = true
	// TODO: The UE initiates Mobility Registration Update procedure as described in clause 4.2.2.2.2.
}

// TS 23.502 4.9.1
func HandlePathSwitchRequest(ctx ctxt.Context, ran *context.AmfRan, message *ngapType.NGAPPDU) {
	var rANUENGAPID *ngapType.RANUENGAPID
	var sourceAMFUENGAPID *ngapType.AMFUENGAPID
	var userLocationInformation *ngapType.UserLocationInformation
	var uESecurityCapabilities *ngapType.UESecurityCapabilities
	var pduSessionResourceToBeSwitchedInDLList *ngapType.PDUSessionResourceToBeSwitchedDLList
	var pduSessionResourceFailedToSetupList *ngapType.PDUSessionResourceFailedToSetupListPSReq

	var ranUe *context.RanUe

	if message == nil {
		ran.Log.Errorln("NGAP Message is nil")
		return
	}
	initiatingMessage := message.InitiatingMessage
	if initiatingMessage == nil {
		ran.Log.Errorln("InitiatingMessage is nil")
		return
	}
	pathSwitchRequest := initiatingMessage.Value.PathSwitchRequest
	if pathSwitchRequest == nil {
		ran.Log.Errorln("PathSwitchRequest is nil")
		return
	}

	ran.Log.Infoln("handle Path Switch Request")

	for _, ie := range pathSwitchRequest.ProtocolIEs.List {
		switch ie.Id.Value {
		case ngapType.ProtocolIEIDRANUENGAPID: // reject
			rANUENGAPID = ie.Value.RANUENGAPID
			ran.Log.Debugln("decode IE RanUeNgapID")
			if rANUENGAPID == nil {
				ran.Log.Errorln("RanUeNgapID is nil")
				return
			}
		case ngapType.ProtocolIEIDSourceAMFUENGAPID: // reject
			sourceAMFUENGAPID = ie.Value.SourceAMFUENGAPID
			ran.Log.Debugln("decode IE SourceAmfUeNgapID")
			if sourceAMFUENGAPID == nil {
				ran.Log.Errorln("SourceAmfUeNgapID is nil")
				return
			}
		case ngapType.ProtocolIEIDUserLocationInformation: // ignore
			userLocationInformation = ie.Value.UserLocationInformation
			ran.Log.Debugln("decode IE UserLocationInformation")
		case ngapType.ProtocolIEIDUESecurityCapabilities: // ignore
			uESecurityCapabilities = ie.Value.UESecurityCapabilities
		case ngapType.ProtocolIEIDPDUSessionResourceToBeSwitchedDLList: // reject
			pduSessionResourceToBeSwitchedInDLList = ie.Value.PDUSessionResourceToBeSwitchedDLList
			ran.Log.Debugln("decode IE PDUSessionResourceToBeSwitchedDLList")
			if pduSessionResourceToBeSwitchedInDLList == nil {
				ran.Log.Errorln("PDUSessionResourceToBeSwitchedDLList is nil")
				return
			}
		case ngapType.ProtocolIEIDPDUSessionResourceFailedToSetupListPSReq: // ignore
			pduSessionResourceFailedToSetupList = ie.Value.PDUSessionResourceFailedToSetupListPSReq
			ran.Log.Debugln("decode IE PDUSessionResourceFailedToSetupListPSReq")
		}
	}

	if sourceAMFUENGAPID == nil || rANUENGAPID == nil {
		// Both are mandatory with criticality reject (TS 38.413 10.3.5); the failure message
		// cannot be built without them, so answer with an Error Indication.
		ran.Log.Errorln("mandatory IE missing in PathSwitchRequest (SourceAmfUeNgapID or RanUeNgapID)")
		cause := ngapType.Cause{
			Present: ngapType.CausePresentProtocol,
			Protocol: &ngapType.CauseProtocol{
				Value: ngapType.CauseProtocolPresentAbstractSyntaxErrorReject,
			},
		}
		var amfID, ranID *int64
		if sourceAMFUENGAPID != nil {
			amfID = &sourceAMFUENGAPID.Value
		}
		if rANUENGAPID != nil {
			ranID = &rANUENGAPID.Value
		}
		ngap_message.SendErrorIndication(ran, amfID, ranID, &cause, nil)
		return
	}
	ranUe = context.AMF_Self().RanUeFindByAmfUeNgapID(sourceAMFUENGAPID.Value)
	if ranUe == nil {
		ran.Log.Errorf("Cannot find UE from sourceAMfUeNgapID[%d]", sourceAMFUENGAPID.Value)
		ngap_message.SendPathSwitchRequestFailure(ran, sourceAMFUENGAPID.Value, rANUENGAPID.Value, nil, nil)
		return
	}

	// The UE's RAN association, RAN UE NGAP ID and {NH, NCC} change only once the path switch has
	// succeeded: a request that is rejected leaves the UE on its source NG-RAN node. Its location
	// is the exception once the request is accepted for processing, see UpdateLocation below.
	amfUe := ranUe.GetAmfUe()
	if amfUe == nil {
		ranUe.Log.Errorln("AmfUe is nil")
		ngap_message.SendPathSwitchRequestFailure(ran, sourceAMFUENGAPID.Value, rANUENGAPID.Value, nil, nil)
		return
	}

	// Counted before the check that the RanUe is the UE's connection: the switch and the
	// acknowledgement below act only while no AttachRanUe -- an Initial UE Message from the UE,
	// which is handled on a goroutine of its own -- has replaced it since.
	replacements := ranUe.Replacements()
	if reason := pathSwitchNotApplicable(ran, ranUe, amfUe); reason != "" {
		ran.Log.Warnf("rejecting Path Switch Request for AmfUeNgapID[%d] SUPI[%s]: %s",
			sourceAMFUENGAPID.Value, amfUe.GetSupi(), reason)
		ngap_message.SendPathSwitchRequestFailure(ran, sourceAMFUENGAPID.Value, rANUENGAPID.Value, nil, nil)
		return
	}

	if !amfUe.SecurityContextIsValid() {
		ranUe.Log.Errorf("No Security Context : SUPI[%s]", amfUe.GetSupi())
		ngap_message.SendPathSwitchRequestFailure(ran, sourceAMFUENGAPID.Value, rANUENGAPID.Value, nil, nil)
		return
	}

	// TS 33.501 6.7.3.1: the AMF verifies the UE 5G security capabilities received from the target
	// node against the ones it stores, and never replaces its own with them. On a mismatch it logs
	// the event and sends its stored capabilities, NR and E-UTRA, in the acknowledgement; when they
	// match, the acknowledgement leaves them out, so that the target does not select its algorithms
	// again (TS 38.413 8.4.4.2). The IE is mandatory in the request but has criticality ignore, so
	// a request without it is processed, and the target, whose capabilities cannot be checked, is
	// sent the stored ones.
	var correctedUESecurityCapabilities *ngapType.UESecurityCapabilities
	if uESecurityCapabilities == nil {
		ran.Log.Warnf("no UE security capabilities in Path Switch Request for SUPI[%s]; the stored "+
			"capabilities are sent to the target", amfUe.GetSupi())
		stored := amfUe.NgapUESecurityCapabilities()
		correctedUESecurityCapabilities = &stored
	} else if mismatch := ueSecurityCapabilitiesMismatch(amfUe, uESecurityCapabilities); mismatch != "" {
		ran.Log.Warnf("UE security capabilities in Path Switch Request for SUPI[%s] differ from the "+
			"stored ones (%s); the stored capabilities are sent to the target (TS 33.501 6.7.3.1)",
			amfUe.GetSupi(), mismatch)
		stored := amfUe.NgapUESecurityCapabilities()
		correctedUESecurityCapabilities = &stored
	}

	// TS 33.501 6.9.2.3.2: a fresh {NH, NCC} pair for the target. It is derived before any SMF is
	// asked to switch a PDU session, so that a request whose pair cannot be derived is rejected
	// with the UE and its user plane both left on the source, and becomes the UE's only when the
	// acknowledgement carrying it is sent, so that a request that is not acknowledged does not
	// advance the key chain.
	nh, ncc, err := amfUe.NextNH()
	if err != nil {
		ranUe.Log.Errorf("deriving the next {NH, NCC} pair: %v", err)
		ngap_message.SendPathSwitchRequestFailure(ran, sourceAMFUENGAPID.Value, rANUENGAPID.Value, nil, nil)
		return
	}

	// The UE has already moved over the radio to the target cell, and the SMFs are told where it
	// is in the updates below (TS 23.502 4.9.1.2.2 step 2), so its location is recorded now and
	// is kept even if no PDU session can be switched.
	ranUe.UpdateLocation(userLocationInformation)
	// Lawful Interception IRI-POI: the UE is now in a cell of the target NG-RAN node, whether
	// or not the switch of its N2 connection below succeeds.
	reportLocationUpdate(amfUe)

	var pduSessionResourceSwitchedList ngapType.PDUSessionResourceSwitchedList
	var pduSessionResourceReleasedListPSAck ngapType.PDUSessionResourceReleasedListPSAck
	var pduSessionResourceReleasedListPSFail ngapType.PDUSessionResourceReleasedListPSFail

	if pduSessionResourceToBeSwitchedInDLList != nil {
		for _, item := range pduSessionResourceToBeSwitchedInDLList.List {
			pduSessionID := int32(item.PDUSessionID.Value)
			transfer := item.PathSwitchRequestTransfer
			smContext, ok := amfUe.SmContextFindByPDUSessionID(pduSessionID)
			if !ok {
				recordUnknownSmContext(ranUe, "PathSwitchRequest", pduSessionID)
				continue
			}
			response, errResponse, _, err := consumer.SendUpdateSmContextXnHandover(ctx, amfUe, smContext,
				models.N2SMINFOTYPE_PATH_SWITCH_REQ, transfer)
			if err != nil {
				ranUe.Log.Errorf("SendUpdateSmContextXnHandover[PathSwitchRequestTransfer] Error:%s", err.Error())
			}
			if response != nil && response.GetBinaryDataN2SmInformation() != nil {
				pduSessionResourceSwitchedItem := ngapType.PDUSessionResourceSwitchedItem{}
				pduSessionResourceSwitchedItem.PDUSessionID.Value = int64(pduSessionID)
				binaryDataN2SmInformation, err := util.ReadAndCleanupBinaryTempFile(response.GetBinaryDataN2SmInformation())
				if err != nil {
					ranUe.Log.Errorf("readAll from response.BinaryDataN2SmInformation error: %v", err)
				}
				pduSessionResourceSwitchedItem.PathSwitchRequestAcknowledgeTransfer = binaryDataN2SmInformation
				pduSessionResourceSwitchedList.List = append(pduSessionResourceSwitchedList.List, pduSessionResourceSwitchedItem)
			}
			if errResponse != nil && errResponse.GetBinaryDataN2SmInformation() != nil {
				pduSessionResourceReleasedItem := ngapType.PDUSessionResourceReleasedItemPSFail{}
				pduSessionResourceReleasedItem.PDUSessionID.Value = int64(pduSessionID)
				binaryDataN2SmInformation, err := util.ReadAndCleanupBinaryTempFile(errResponse.GetBinaryDataN2SmInformation())
				if err != nil {
					ranUe.Log.Errorf("readAll from errResponse.BinaryDataN2SmInformation error: %v", err)
				}
				pduSessionResourceReleasedItem.PathSwitchRequestUnsuccessfulTransfer = binaryDataN2SmInformation
				pduSessionResourceReleasedListPSFail.List = append(pduSessionResourceReleasedListPSFail.List,
					pduSessionResourceReleasedItem)
			}
		}
	}

	if pduSessionResourceFailedToSetupList != nil {
		for _, item := range pduSessionResourceFailedToSetupList.List {
			pduSessionID := int32(item.PDUSessionID.Value)
			transfer := item.PathSwitchRequestSetupFailedTransfer
			smContext, ok := amfUe.SmContextFindByPDUSessionID(pduSessionID)
			if !ok {
				recordUnknownSmContext(ranUe, "PathSwitchRequest", pduSessionID)
				continue
			}
			response, errResponse, _, err := consumer.SendUpdateSmContextXnHandoverFailed(ctx, amfUe, smContext,
				models.N2SMINFOTYPE_PATH_SWITCH_SETUP_FAIL, transfer)
			if err != nil {
				ranUe.Log.Errorf("SendUpdateSmContextXnHandoverFailed[PathSwitchRequestSetupFailedTransfer] Error: %+v", err)
			}
			if response != nil && response.GetBinaryDataN2SmInformation() != nil {
				pduSessionResourceReleasedItem := ngapType.PDUSessionResourceReleasedItemPSAck{}
				pduSessionResourceReleasedItem.PDUSessionID.Value = int64(pduSessionID)
				binaryDataN2SmInformation, err := util.ReadAndCleanupBinaryTempFile(response.GetBinaryDataN2SmInformation())
				if err != nil {
					ranUe.Log.Errorf("readAll from response.BinaryDataN2SmInformation error: %v", err)
				}
				pduSessionResourceReleasedItem.PathSwitchRequestUnsuccessfulTransfer = binaryDataN2SmInformation
				pduSessionResourceReleasedListPSAck.List = append(pduSessionResourceReleasedListPSAck.List,
					pduSessionResourceReleasedItem)
			}
			if errResponse != nil && errResponse.GetBinaryDataN2SmInformation() != nil {
				pduSessionResourceReleasedItem := ngapType.PDUSessionResourceReleasedItemPSFail{}
				pduSessionResourceReleasedItem.PDUSessionID.Value = int64(pduSessionID)
				binaryDataN2SmInformation, err := util.ReadAndCleanupBinaryTempFile(errResponse.GetBinaryDataN2SmInformation())
				if err != nil {
					ranUe.Log.Errorf("readAll from errResponse.BinaryDataN2SmInformation error: %v", err)
				}
				pduSessionResourceReleasedItem.PathSwitchRequestUnsuccessfulTransfer = binaryDataN2SmInformation
				pduSessionResourceReleasedListPSFail.List = append(pduSessionResourceReleasedListPSFail.List,
					pduSessionResourceReleasedItem)
			}
		}
	}

	// TS 23.502 4.9.1.2.2 step 7: send ack to Target NG-RAN. If none of the requested PDU Sessions have been switched
	// successfully, the AMF shall send an N2 Path Switch Request Failure message to the Target NG-RAN
	if len(pduSessionResourceSwitchedList.List) > 0 {
		// A target whose access type is not known (pathSwitchNotApplicable) is, from here on, the
		// NG-RAN node serving the UE over 3GPP access: an Xn handover moves a UE between NG-RAN
		// nodes over 3GPP access (TS 23.502 4.9.1.2). That is recorded before the switch publishes
		// the RanUe on it, since the procedures that follow -- a UE Context Release, for one --
		// find the UE's state by the access type of the RAN that serves it.
		ran.LearnAnType(models.ACCESSTYPE__3_GPP_ACCESS)
		// TODO: set newSecurityContextIndicator to true if there is a new security context
		if err := ranUe.SwitchToRanUnlessReplaced(ran, rANUENGAPID.Value, replacements); err != nil {
			// The RanUe was removed or replaced while the path switch was under way, or its
			// AMF-UE-NGAP-ID names another RanUe. The SMFs have switched the sessions above to
			// the target all the same.
			ranUe.Log.Errorln(err.Error())
			ngap_message.SendPathSwitchRequestFailure(ran, sourceAMFUENGAPID.Value, rANUENGAPID.Value, nil, nil)
			if errors.Is(err, context.ErrRanUeReplaced) {
				// The connection that replaced it owns the sessions now.
				return
			}
			releaseUnswitchedConnection(ctx, ran, ranUe, amfUe)
			return
		}
		// Once listed on the target, the RanUe can be removed by an NG Reset or teardown of the
		// target, or by a release. The acknowledgement is sent, and the {NH, NCC} pair it carries
		// made the UE's once it is, while the target still serves the RanUe, with such a removal
		// held off until both are done. A RanUe removed before is not acknowledged: the target,
		// whose association is gone, would not know the UE the acknowledgement names (TS 38.413
		// 8.7.4.2.2). Neither is one whose acknowledgement cannot be built or sent; its connection
		// with the target is released instead (releaseUnacknowledgedPathSwitch). In either case the
		// UE's key chain is not advanced, since the target was not given the pair.
		if !ngap_message.SendPathSwitchRequestAcknowledge(ranUe, ran, replacements, pduSessionResourceSwitchedList,
			pduSessionResourceReleasedListPSAck, correctedUESecurityCapabilities, nh, ncc, false, nil, nil, nil,
			func() { amfUe.SetNH(nh, ncc) }) {
			ranUe.Log.Warnf("Path Switch Request Acknowledge for AmfUeNgapID[%d] not sent: the UE was "+
				"released from the target RAN during the path switch, or the acknowledgement could not "+
				"be built or sent", ranUe.AmfUeNgapId)
			if ranUe.Replacements() != replacements {
				abandonReplacedPathSwitch(ran, ranUe, sourceAMFUENGAPID.Value, rANUENGAPID.Value)
				return
			}
			releaseUnacknowledgedPathSwitch(ctx, ran, ranUe, amfUe, replacements)
			return
		}
		// Stored once the pair is the UE's and the target has it. The store takes the UE's Mutex, so
		// it runs after the hold above, not under it.
		context.StoreContextInDB(amfUe)
	} else if len(pduSessionResourceReleasedListPSFail.List) > 0 {
		ngap_message.SendPathSwitchRequestFailure(ran, sourceAMFUENGAPID.Value, rANUENGAPID.Value,
			&pduSessionResourceReleasedListPSFail, nil)
	} else {
		ngap_message.SendPathSwitchRequestFailure(ran, sourceAMFUENGAPID.Value, rANUENGAPID.Value, nil, nil)
	}
}

// deactivateUpOfPduSessionsOn asks the SMF of each of amfUe's PDU sessions over anType to
// deactivate its user plane connection (Nsmf_PDUSession_UpdateSMContext), with cause, as an AN
// release does for the PDU sessions the released (R)AN serves (TS 23.502 4.2.6, step 5). A UE
// registered over both accesses keeps the user plane of its sessions over the other one, whose
// connection this release leaves in place.
func deactivateUpOfPduSessionsOn(ctx ctxt.Context, ran *context.AmfRan, amfUe *context.AmfUe,
	anType models.AccessType, cause context.CauseAll,
) {
	amfUe.SmContextList.Range(func(key, value any) bool {
		smContext := value.(*context.SmContext)
		if smContext.AccessType() != anType {
			return true
		}
		response, _, _, err := consumer.SendUpdateSmContextDeactivateUpCnxState(ctx, amfUe, smContext, cause)
		if err != nil {
			ran.Log.Errorf("Send Update SmContextDeactivate UpCnxState Error[%s]", err.Error())
		} else if response == nil {
			ran.Log.Errorln("Send Update SmContextDeactivate UpCnxState Error")
		}
		return true
	})
}

// releaseUnacknowledgedPathSwitch releases the UE-associated logical NG-connection a path switch
// moved to target and could not acknowledge, while target still serves it. By then the SMFs have
// switched the UE's user plane to target and the RanUe is listed there, but target, which was not
// sent the acknowledgement, holds the path switch as pending: left as it is, the connection is
// one neither side completed, and one a repeated request cannot complete either, since it comes
// from the node now serving the UE. The AMF orders its release instead (TS 38.413 8.3.3): target
// releases the UE's resources and answers with UE Context Release Complete, whose handling
// deactivates the UE's user plane at the SMFs, and the UE connects afresh.
//
// The command is sent only while target still serves the RanUe, under the hold a reset or
// teardown of target takes to remove it: a RanUe removed first is already released, and its UE
// NGAP IDs, which the command would name, may have been given to another UE. Behind the SCTP load
// balancer it waits for room in the queue only for PathSwitchQueueTimeout, as the
// acknowledgement did: this runs on the UE's handler, which takes the UE's next message only once
// it returns.
//
// A command that is sent leaves the deactivation of the sessions' user plane to UE Context Release
// Complete, or, if a reset or teardown of target removes the RanUe instead, to that removal
// (RanUe.SetOnRemoval).
//
// A command that cannot be sent either -- the target's association or load balancer stream has
// accepted neither message within its timeout, which does not mean either will be torn down --
// leaves the AMF no NG signalling it can rely on to release the connection. It then releases it
// locally, as an AN release whose NG-AP signalling connection is lost is released (TS 23.502
// 4.2.6): it removes the RanUe from target, unless a reset or teardown of target did first, and
// then, either way, releases the sessions the path switch switched (releaseSwitchedSessionsLocally).
// amfUe is the UE the path switch was for, taken before the switch: a removal of the RanUe drops
// its own reference to it.
func releaseUnacknowledgedPathSwitch(ctx ctxt.Context, target *context.AmfRan, ranUe *context.RanUe,
	amfUe *context.AmfUe, replacements uint64,
) {
	if ngap_message.SendUEContextReleaseCommandWhileServedBy(ranUe, target, replacements, context.UeContextN2NormalRelease,
		ngapType.CausePresentRadioNetwork, ngapType.CauseRadioNetworkPresentHoFailureInTarget5GCNgranNodeOrTargetSystem,
		ngap_message.PathSwitchQueueTimeout) {
		// UE Context Release Complete deactivates the sessions' user plane. A reset or teardown of
		// target that removes the RanUe first -- after the command, or even before this -- tells no
		// SMF, and no Release Complete can find the RanUe then: the removal does it instead, on the
		// UE's event channel.
		if !ranUe.SetOnRemoval(func() {
			amfUe.RunSerialized(func() { releaseSwitchedSessionsLocally(ctxt.Background(), target, ranUe, amfUe) })
		}) {
			releaseSwitchedSessionsLocally(ctx, target, ranUe, amfUe)
		}
		return
	}
	if ranUe.RemoveFromRan(target) {
		ranUe.Log.Warnf("UE Context Release Command for AmfUeNgapID[%d] could not be sent; released its "+
			"connection with the target RAN locally (TS 23.502 4.2.6)", ranUe.AmfUeNgapId)
	} else {
		ranUe.Log.Infof("AmfUeNgapID[%d] was released from the target RAN during the path switch",
			ranUe.AmfUeNgapId)
	}
	releaseSwitchedSessionsLocally(ctx, target, ranUe, amfUe)
}

// abandonReplacedPathSwitch ends a path switch whose RanUe an AttachRanUe replaced as the UE's
// connection while it was under way -- the UE sent an Initial UE Message, over target or another
// NG-RAN node -- once the switch has listed the RanUe on target, and the acknowledgement has been
// refused for it. target is answered with a Path Switch Request Failure, and the stale RanUe is
// taken off it, so that target cannot reach the UE through it. The UE's {NH, NCC} pair and its PDU
// sessions are left to the connection that replaced the RanUe: that connection's procedure owns
// them, and may have activated their user plane already.
func abandonReplacedPathSwitch(target *context.AmfRan, ranUe *context.RanUe, amfUeNgapID, ranUeNgapID int64) {
	ranUe.Log.Warnf("AmfUeNgapID[%d] was replaced as its UE's connection during the path switch; the "+
		"path switch is abandoned", ranUe.AmfUeNgapId)
	ngap_message.SendPathSwitchRequestFailure(target, amfUeNgapID, ranUeNgapID, nil, nil)
	ranUe.RemoveFromRan(target)
}

// releaseUnswitchedConnection ends a path switch whose RanUe could not be switched to target
// although no connection replaced it: it was removed meanwhile, or its AMF-UE-NGAP-ID names
// another RanUe. The SMFs have switched the sessions to target all the same, and the RanUe cannot
// be restored to them. One that is still the UE's connection is removed locally -- which never
// releases an AMF-UE-NGAP-ID another RanUe holds -- as an AN release whose NG-AP signalling
// connection is lost is released (TS 23.502 4.2.6): target, answered with a failure, releases the
// UE, which then connects afresh. Its sessions are then released (releaseSwitchedSessionsLocally).
func releaseUnswitchedConnection(ctx ctxt.Context, target *context.AmfRan, ranUe *context.RanUe,
	amfUe *context.AmfUe,
) {
	if amfUe != nil && amfUe.GetRanUe(models.ACCESSTYPE__3_GPP_ACCESS) == ranUe {
		if err := ranUe.Remove(); err != nil {
			ranUe.Log.Errorln(err.Error())
		}
	}
	releaseSwitchedSessionsLocally(ctx, target, ranUe, amfUe)
}

// releaseSwitchedSessionsLocally completes, at the AMF and the SMFs, the local release of the
// connection of a path switch that ended without an acknowledgement, after the SMFs switched the
// UE's sessions to target: whatever removed the RanUe -- the path switch itself, or a reset or
// teardown of a RAN, which tell no SMF -- the sessions' user plane still points at target. It
// deactivates the user plane of the UE's PDU sessions over 3GPP access, as UE Context Release
// Complete does for an N2 release (TS 23.502 4.2.6, step 5), and stores the UE's context, which is
// then CM-IDLE at the AMF; the UE connects afresh, and a later message from target for the released
// connection finds no UE.
//
// None of it is done for a UE that has been removed as a whole (AmfUe.IsRemoved) -- released, or
// its context moved to another AMF instance, which then owns its sessions and its stored context.
// Its NAS messages run on its event channel, as this does (nas.HandleNAS), so a connection that
// replaces ranUe while this runs cannot activate a session's user plane before this deactivates it.
//
// It does so only once ranUe has been removed, and its removal has finished, and while the UE has
// no 3GPP connection then: a connection that replaced it since owns the sessions now, and may have
// activated their user plane again, and a RanUe that was not removed -- its AMF-UE-NGAP-ID names
// another RanUe -- is still the UE's.
func releaseSwitchedSessionsLocally(ctx ctxt.Context, target *context.AmfRan, ranUe *context.RanUe,
	amfUe *context.AmfUe,
) {
	if amfUe == nil || amfUe.IsRemoved() {
		return
	}
	if !ranUe.IsRemoved() {
		ranUe.Log.Warnf("SUPI[%s] is still served by AmfUeNgapID[%d]; its PDU sessions are left as they are",
			amfUe.GetSupi(), ranUe.AmfUeNgapId)
		return
	}
	// A removal -- a reset of a RAN, on a goroutine of its own -- marks the RanUe removed before
	// it detaches it from the UE: until it has, the UE's context would be stored with it.
	ranUe.AwaitRemoval()
	if current := amfUe.GetRanUe(models.ACCESSTYPE__3_GPP_ACCESS); current != nil {
		ranUe.Log.Infof("SUPI[%s] has another connection over 3GPP access; its PDU sessions are left to it",
			amfUe.GetSupi())
		return
	}
	if amfUe.State[models.ACCESSTYPE__3_GPP_ACCESS].Is(context.Registered) {
		deactivateUpOfPduSessionsOn(ctx, target, amfUe, models.ACCESSTYPE__3_GPP_ACCESS, context.CauseAll{
			NgapCause: models.NewNgApCause(int32(ngapType.CausePresentRadioNetwork),
				int32(ngapType.CauseRadioNetworkPresentHoFailureInTarget5GCNgranNodeOrTargetSystem)),
		})
	}
	// Checked again: the SMF requests take time, and a removal of the UE meanwhile -- its context
	// moved to another AMF instance -- leaves the stored context to that instance.
	if amfUe.IsRemoved() {
		return
	}
	amfUe.PublishUeCtxtInfo(models.ACCESSTYPE__3_GPP_ACCESS)
	context.StoreContextInDB(amfUe)
}

// pathSwitchNotApplicable reports why a Path Switch Request from target for ranUe cannot be
// an Xn based handover, or "" when it can. TS 23.502 4.9.1.2 has the procedure move a UE in
// CM-CONNECTED state over 3GPP access from one NG-RAN node to another, so the UE must have an
// N2 connection, ranUe must be that connection, and target must be a different node than the
// one serving it. Without these checks any NG-RAN node could move an idle UE, a UE on another
// access or a stale RanUe onto itself; with them, a request has to name the UE's live N2
// connection, and the AMF still leaves the UE on its source node unless the switch succeeds.
//
// The serving node is compared by its Global RAN Node ID as well as by identity: a RanUe restored
// from the datastore while its node had no NG connection to this AMF holds a copy of that node's
// RAN, and a request from the node's later connection must still count as coming from it. A RanUe
// restored with no RAN at all cannot be checked against its source, but the UE's 3GPP N2
// connection is still the one named, so the switch is allowed: rejecting it would fail every Xn
// handover of such a UE.
//
// A RAN's access type is known only once its node has run NG Setup with this AMF instance. With
// the SCTP load balancer, a node that set up its NG interface with another instance, or with this
// one before it restarted, reaches this instance as a RAN context with no access type, named by
// the GnbId the load balancer gives, and at most a Global RAN Node ID parsed from it without the
// gNB ID's bit length (AmfRan.SameNodeAs). Such a RAN is not taken for one on
// another access: only a RAN known to be on another access is rejected, and the request must
// still name the UE's 3GPP N2 connection.
func pathSwitchNotApplicable(target *context.AmfRan, ranUe *context.RanUe, amfUe *context.AmfUe) string {
	if notOn3gppAccess(target) {
		return fmt.Sprintf("the target RAN is on %q, Xn handover is for 3GPP access", target.AccessType())
	}
	if amfUe.GetRanUe(models.ACCESSTYPE__3_GPP_ACCESS) != ranUe {
		return "the UE is not CM-CONNECTED over 3GPP access through the named NG connection"
	}
	source := ranUe.ServingRan()
	if source == nil {
		return ""
	}
	if source.SameNodeAs(target) {
		return "the request comes from the NG-RAN node already serving the UE"
	}
	if notOn3gppAccess(source) {
		return fmt.Sprintf("the source RAN is on %q, Xn handover is for 3GPP access", source.AccessType())
	}
	return ""
}

// notOn3gppAccess reports whether ran is known to be on an access other than 3GPP access. A RAN
// whose access type is not known, as one that has not run NG Setup with this AMF instance, is not.
func notOn3gppAccess(ran *context.AmfRan) bool {
	return ran.AccessType() != "" && ran.AccessType() != models.ACCESSTYPE__3_GPP_ACCESS
}

// ueSecurityCapabilitiesMismatch compares received with the UE Security Capabilities IE the AMF
// builds from the UE 5G security capabilities it stores for amfUe -- the IE a Path Switch Request
// Acknowledge carries back on a mismatch -- and describes the difference, or returns "" when they
// match. Each bitmap is compared on the algorithms TS 38.413 9.3.1.86 defines, its first seven
// bits. A bitmap shorter than the 16 bits the IE requires counts as a mismatch: the stored
// capabilities are sent.
func ueSecurityCapabilitiesMismatch(amfUe *context.AmfUe, received *ngapType.UESecurityCapabilities) string {
	stored := amfUe.NgapUESecurityCapabilities()
	got, want := received, &stored
	bitmaps := []struct {
		name      string
		got, want aper.BitString
	}{
		{"NR encryption", got.NRencryptionAlgorithms.Value, want.NRencryptionAlgorithms.Value},
		{"NR integrity", got.NRintegrityProtectionAlgorithms.Value, want.NRintegrityProtectionAlgorithms.Value},
		{"E-UTRA encryption", got.EUTRAencryptionAlgorithms.Value, want.EUTRAencryptionAlgorithms.Value},
		{"E-UTRA integrity", got.EUTRAintegrityProtectionAlgorithms.Value, want.EUTRAintegrityProtectionAlgorithms.Value},
	}
	const definedAlgorithms = 0xfe // first to seventh bit
	var mismatches []string
	for _, b := range bitmaps {
		if len(b.got.Bytes) < 2 || b.got.BitLength < 16 {
			mismatches = append(mismatches, b.name+" bitmap too short")
			continue
		}
		if gotAlgs, wantAlgs := b.got.Bytes[0]&definedAlgorithms, b.want.Bytes[0]&definedAlgorithms; gotAlgs != wantAlgs {
			mismatches = append(mismatches, fmt.Sprintf("%s %#02x, stored %#02x", b.name, gotAlgs, wantAlgs))
		}
	}
	return strings.Join(mismatches, "; ")
}

func HandleHandoverRequestAcknowledge(ctx ctxt.Context, ran *context.AmfRan, message *ngapType.NGAPPDU) {
	var aMFUENGAPID *ngapType.AMFUENGAPID
	var rANUENGAPID *ngapType.RANUENGAPID
	var pDUSessionResourceAdmittedList *ngapType.PDUSessionResourceAdmittedList
	var pDUSessionResourceFailedToSetupListHOAck *ngapType.PDUSessionResourceFailedToSetupListHOAck
	var targetToSourceTransparentContainer *ngapType.TargetToSourceTransparentContainer
	var criticalityDiagnostics *ngapType.CriticalityDiagnostics

	var iesCriticalityDiagnostics ngapType.CriticalityDiagnosticsIEList

	if message == nil {
		ran.Log.Errorln("NGAP Message is nil")
		return
	}
	successfulOutcome := message.SuccessfulOutcome
	if successfulOutcome == nil {
		ran.Log.Errorln("SuccessfulOutcome is nil")
		return
	}
	handoverRequestAcknowledge := successfulOutcome.Value.HandoverResourceAllocation // reject
	if handoverRequestAcknowledge == nil {
		ran.Log.Errorln("HandoverRequestAcknowledge is nil")
		return
	}

	ran.Log.Infoln("handle Handover Request Acknowledge")

	for _, ie := range handoverRequestAcknowledge.ProtocolIEs.List {
		switch ie.Id.Value {
		case ngapType.ProtocolIEIDAMFUENGAPID: // ignore
			aMFUENGAPID = ie.Value.AMFUENGAPID
			ran.Log.Debugln("decode IE AmfUeNgapID")
		case ngapType.ProtocolIEIDRANUENGAPID: // ignore
			rANUENGAPID = ie.Value.RANUENGAPID
			ran.Log.Debugln("decode IE RanUeNgapID")
		case ngapType.ProtocolIEIDPDUSessionResourceAdmittedList: // ignore
			pDUSessionResourceAdmittedList = ie.Value.PDUSessionResourceAdmittedList
			ran.Log.Debugln("decode IE PduSessionResourceAdmittedList")
		case ngapType.ProtocolIEIDPDUSessionResourceFailedToSetupListHOAck: // ignore
			pDUSessionResourceFailedToSetupListHOAck = ie.Value.PDUSessionResourceFailedToSetupListHOAck
			ran.Log.Debugln("decode IE PduSessionResourceFailedToSetupListHOAck")
		case ngapType.ProtocolIEIDTargetToSourceTransparentContainer: // reject
			targetToSourceTransparentContainer = ie.Value.TargetToSourceTransparentContainer
			ran.Log.Debugln("decode IE TargetToSourceTransparentContainer")
		case ngapType.ProtocolIEIDCriticalityDiagnostics: // ignore
			criticalityDiagnostics = ie.Value.CriticalityDiagnostics
			ran.Log.Debugln("decode IE CriticalityDiagnostics")
		}
	}
	if targetToSourceTransparentContainer == nil {
		ran.Log.Errorln("TargetToSourceTransparentContainer is nil")
		item := buildCriticalityDiagnosticsIEItem(
			ngapType.ProtocolIEIDTargetToSourceTransparentContainer)
		iesCriticalityDiagnostics.List = append(iesCriticalityDiagnostics.List, item)
	}
	if len(iesCriticalityDiagnostics.List) > 0 {
		ran.Log.Errorln("Has missing reject IE(s)")

		procedureCode := ngapType.ProcedureCodeHandoverResourceAllocation
		triggeringMessage := ngapType.TriggeringMessagePresentSuccessfulOutcome
		procedureCriticality := ngapType.CriticalityPresentReject
		criticalityDiagnostics := buildCriticalityDiagnostics(&procedureCode, &triggeringMessage,
			&procedureCriticality, &iesCriticalityDiagnostics)
		ngap_message.SendErrorIndication(ran, nil, nil, nil, &criticalityDiagnostics)
		return
	}

	if criticalityDiagnostics != nil {
		printCriticalityDiagnostics(ran, criticalityDiagnostics)
	}

	if aMFUENGAPID == nil {
		ran.Log.Errorln("AMFUENGAPID is missing")
		return
	}
	targetUe := context.AMF_Self().RanUeFindByAmfUeNgapID(aMFUENGAPID.Value)
	if targetUe == nil {
		ran.Log.Errorf("No UE Context[AMFUENGAPID: %d]", aMFUENGAPID.Value)
		return
	}

	if rANUENGAPID != nil {
		targetUe.SetRanUeNgapId(rANUENGAPID.Value)
	}

	targetUe.SetRan(ran)
	ran.Log.Debugf("Target Ue RanUeNgapID[%d] AmfUeNgapID[%d]", targetUe.RanUeNgapId, targetUe.AmfUeNgapId)

	amfUe := targetUe.AmfUe
	if amfUe == nil {
		targetUe.Log.Errorln("amfUe is nil")
		return
	}

	var pduSessionResourceHandoverList ngapType.PDUSessionResourceHandoverList
	var pduSessionResourceToReleaseList ngapType.PDUSessionResourceToReleaseListHOCmd

	// describe in 23.502 4.9.1.3.2 step11
	if pDUSessionResourceAdmittedList != nil {
		for _, item := range pDUSessionResourceAdmittedList.List {
			pduSessionID := item.PDUSessionID.Value
			transfer := item.HandoverRequestAcknowledgeTransfer
			pduSessionId := int32(pduSessionID)
			smContext, exist := amfUe.SmContextFindByPDUSessionID(pduSessionId)
			if !exist {
				recordUnknownSmContext(targetUe, "HandoverRequestAcknowledge", pduSessionId)
				continue
			}

			response, errResponse, problemDetails, err := consumer.SendUpdateSmContextN2HandoverPrepared(ctx, amfUe,
				smContext, models.N2SMINFOTYPE_HANDOVER_REQ_ACK, transfer)
			if err != nil {
				targetUe.Log.Errorf("send HandoverRequestAcknowledgeTransfer error: %v", err)
			}
			if problemDetails != nil {
				targetUe.Log.Warnf("ProblemDetails[status: %d, Cause: %s]", problemDetails.GetStatus(), problemDetails.GetCause())
			}
			if response != nil && response.GetBinaryDataN2SmInformation() != nil {
				handoverItem := ngapType.PDUSessionResourceHandoverItem{}
				handoverItem.PDUSessionID = item.PDUSessionID
				binaryDataN2SmInformation, err := util.ReadAndCleanupBinaryTempFile(response.GetBinaryDataN2SmInformation())
				if err != nil {
					targetUe.Log.Errorf("readAll from response.BinaryDataN2SmInformation error: %v", err)
				}
				handoverItem.HandoverCommandTransfer = binaryDataN2SmInformation
				pduSessionResourceHandoverList.List = append(pduSessionResourceHandoverList.List, handoverItem)
				targetUe.SuccessPduSessionId = append(targetUe.SuccessPduSessionId, pduSessionId)
			}
			if errResponse != nil && errResponse.GetBinaryDataN2SmInformation() != nil {
				releaseItem := ngapType.PDUSessionResourceToReleaseItemHOCmd{}
				releaseItem.PDUSessionID = item.PDUSessionID
				binaryDataN2SmInformation, err := util.ReadAndCleanupBinaryTempFile(errResponse.GetBinaryDataN2SmInformation())
				if err != nil {
					targetUe.Log.Errorf("readAll from errResponse.BinaryDataN2SmInformation error: %v", err)
				}
				releaseItem.HandoverPreparationUnsuccessfulTransfer = binaryDataN2SmInformation
				pduSessionResourceToReleaseList.List = append(pduSessionResourceToReleaseList.List, releaseItem)
			}
		}
	}

	if pDUSessionResourceFailedToSetupListHOAck != nil {
		for _, item := range pDUSessionResourceFailedToSetupListHOAck.List {
			pduSessionID := item.PDUSessionID.Value
			transfer := item.HandoverResourceAllocationUnsuccessfulTransfer
			pduSessionId := int32(pduSessionID)
			smContext, exist := amfUe.SmContextFindByPDUSessionID(pduSessionId)
			if !exist {
				recordUnknownSmContext(targetUe, "HandoverRequestAcknowledge", pduSessionId)
				continue
			}

			_, _, problemDetails, err := consumer.SendUpdateSmContextN2HandoverPrepared(ctx, amfUe, smContext,
				models.N2SMINFOTYPE_HANDOVER_RES_ALLOC_FAIL, transfer)
			if err != nil {
				targetUe.Log.Errorf("Send HandoverResourceAllocationUnsuccessfulTransfer error: %v", err)
			}
			if problemDetails != nil {
				targetUe.Log.Warnf("ProblemDetails[status: %d, Cause: %s]", problemDetails.GetStatus(), problemDetails.GetCause())
			}
		}
	}

	sourceUe := targetUe.SourceUe
	if sourceUe == nil {
		// TODO: Send Namf_Communication_CreateUEContext Response to S-AMF
		ran.Log.Errorln("handover between different Ue has not been implement yet")
	} else {
		ran.Log.Debugf("source: RanUeNgapID[%d] AmfUeNgapID[%d]", sourceUe.RanUeNgapId, sourceUe.AmfUeNgapId)
		ran.Log.Debugf("target: RanUeNgapID[%d] AmfUeNgapID[%d]", targetUe.RanUeNgapId, targetUe.AmfUeNgapId)
		if len(pduSessionResourceHandoverList.List) == 0 {
			targetUe.Log.Infoln("handle Handover Preparation Failure [HoFailure In Target5GC NgranNode Or TargetSystem]")
			cause := &ngapType.Cause{
				Present: ngapType.CausePresentRadioNetwork,
				RadioNetwork: &ngapType.CauseRadioNetwork{
					Value: ngapType.CauseRadioNetworkPresentHoFailureInTarget5GCNgranNodeOrTargetSystem,
				},
			}
			ngap_message.SendHandoverPreparationFailure(sourceUe, *cause, nil)
			// The acknowledge arrived but the handover failed here, so no record is
			// emitted and the state HANDOVER REQUIRED stashed has no further use.
			// This is the one failure exit that runs *after* the stash, so without
			// this the container would outlive its handover — and a later
			// acknowledge could build a record around a previous attempt's
			// source-to-target container, which is worse than the leak.
			sourceUe.ClearHandoverState()
			return
		}
		ngap_message.SendHandoverCommand(sourceUe, pduSessionResourceHandoverList, pduSessionResourceToReleaseList,
			*targetToSourceTransparentContainer, nil)
		reportHandover(sourceUe, targetUe, targetToSourceTransparentContainer.Value, pduSessionResourceHandoverList)
		sourceUe.ClearHandoverState()
	}
}

// reportLocationUpdate is the Lawful Interception hook for a location NG-RAN reports, reached
// through a package variable so a test can observe which handlers raise it. Production
// behaviour is the same function.
var reportLocationUpdate = lawfulintercept.ReportLocationUpdate

// reportAbortedRegistration is the Lawful Interception hook for a registration procedure that
// ends with the access deregistered or the UE removed, reached through a package variable so a
// test can observe which handlers raise it. Production behaviour is the same function.
var reportAbortedRegistration = lawfulintercept.ReportAbortedRegistration

// reportHandover emits the two handover xIRIs TS 33.128 mandates, both of which
// belong at this point: AMFRANHandoverRequest triggers on the AMF *receiving* the
// HANDOVER REQUEST ACKNOWLEDGE (clause 6.2.2.2.9.3, despite the name), and
// AMFRANHandoverCommand on the AMF sending the HANDOVER COMMAND (clause 6.2.2.2.9.2).
// SendHandoverCommand returns no error, so a command it failed to build is reported
// as sent.
//
// The command record carries the source UE's identifiers, the NG association the command
// travelled over, and the request record the target UE's, the association the acknowledge
// arrived over. It is a no-op for an untasked subscriber and cannot
// affect the handover: it neither returns nor blocks, and every value it reads is
// already in hand.
//
// The association is read once, through GetAmfUe. The acknowledge is handled on the UE's own
// event goroutine, where the dispatcher queues a message whose RanUe has a UE, but a replaced
// RanUe's delayed detach runs on a goroutine of its own and can drop it at the same time.
func reportHandover(sourceUe, targetUe *context.RanUe, targetToSource []byte,
	handoverList ngapType.PDUSessionResourceHandoverList,
) {
	ue := sourceUe.GetAmfUe()
	if ue == nil {
		return
	}
	h := handoverOf(sourceUe, targetUe, ue, targetToSource, handoverList)

	reportHandoverRequest(h)
	reportHandoverCommand(h)
}

// The two handover hooks, reached through package variables so a test can observe that
// reportHandover raises both. Production behaviour is the same functions.
var (
	reportHandoverRequest = lawfulintercept.ReportHandoverRequest
	reportHandoverCommand = lawfulintercept.ReportHandoverCommand
)

// handoverOf assembles what the two handover records are built from: the source and target
// UEs' associations, ue as reportHandover read it, the values HANDOVER REQUIRED stashed, and the
// acknowledge's own container.
func handoverOf(sourceUe, targetUe *context.RanUe, ue *context.AmfUe, targetToSource []byte,
	handoverList ngapType.PDUSessionResourceHandoverList,
) lawfulintercept.Handover {
	// The record's vocabulary, not NGAP's — the two number these four values differently, and
	// casting across would produce `handoverType: 0` for an intra-5GS handover, which the arm's
	// enumeration does not define. See liHandoverType.
	handoverType, typeSubstituted := liHandoverType(int64(sourceUe.HandOverType.Value))
	h := lawfulintercept.Handover{
		UE:                ue,
		AMFUENGAPID:       sourceUe.AmfUeNgapId,
		RANUENGAPID:       sourceUe.RanUeNgapId,
		TargetAMFUENGAPID: targetUe.AmfUeNgapId,
		TargetRANUENGAPID: targetUe.RanUeNgapId,
		HandoverType:      handoverType,
		TypeSubstituted:   typeSubstituted,
		TargetToSource:    targetToSource,
		SourceToTarget:    sourceUe.HandOverSourceToTarget,
		// The stash is nil only when no HANDOVER REQUIRED left one: SendHandoverRequest refuses
		// an empty container before stashing. The target-to-source container is the
		// acknowledge's own mandatory IE, which its handler checks present, and may be empty.
		HasSourceToTarget: sourceUe.HandOverSourceToTarget != nil,
	}
	if len(handoverList.List) > 0 {
		h.PDUSessionID = int32(handoverList.List[0].PDUSessionID.Value)
		h.HasPDUSessionID = true
	}
	if c := sourceUe.HandOverCause; c != nil {
		h.CauseGroup, h.CauseValue, h.CauseSubstituted, h.HasCause = ngapCauseToLI(c)
	}

	return h
}

// ngapCauseToLI splits an NGAP Cause into the group and value the TS 33.128
// HandoverCause CHOICE wants.
//
// Both are CHOICEs over the same five groups, but the value does not pass through: the two
// number the same causes differently, so a cast would emit every cause one below the value
// TS 33.128 defines for it, and NGAP's `unspecified(0)` as a zero the record's own enumeration
// does not include. liCauseValue does the mapping.
func ngapCauseToLI(c *ngapType.Cause) (group lawfulintercept.HandoverCauseGroup, value int64, substituted, ok bool) {
	var raw int64
	switch c.Present {
	case ngapType.CausePresentRadioNetwork:
		if c.RadioNetwork == nil {
			break
		}
		group, raw, ok = lawfulintercept.CauseGroupRadioNetwork, int64(c.RadioNetwork.Value), true
	case ngapType.CausePresentTransport:
		if c.Transport == nil {
			break
		}
		group, raw, ok = lawfulintercept.CauseGroupTransport, int64(c.Transport.Value), true
	case ngapType.CausePresentNas:
		if c.Nas == nil {
			break
		}
		group, raw, ok = lawfulintercept.CauseGroupNAS, int64(c.Nas.Value), true
	case ngapType.CausePresentProtocol:
		if c.Protocol == nil {
			break
		}
		group, raw, ok = lawfulintercept.CauseGroupProtocol, int64(c.Protocol.Value), true
	case ngapType.CausePresentMisc:
		if c.Misc == nil {
			break
		}
		group, raw, ok = lawfulintercept.CauseGroupMisc, int64(c.Misc.Value), true
	}
	if !ok {
		// An unset or unrecognised cause leaves the record uncompletable, which
		// ReportHandoverRequest treats as "emit nothing" rather than guessing.
		return lawfulintercept.CauseGroupRadioNetwork, 0, false, false
	}

	value, substituted = liCauseValue(group, raw)

	return group, value, substituted, true
}

func HandleHandoverFailure(ctx ctxt.Context, ran *context.AmfRan, message *ngapType.NGAPPDU) {
	var aMFUENGAPID *ngapType.AMFUENGAPID
	var cause *ngapType.Cause
	var targetUe *context.RanUe
	var criticalityDiagnostics *ngapType.CriticalityDiagnostics

	if message == nil {
		ran.Log.Errorln("NGAP Message is nil")
		return
	}

	unsuccessfulOutcome := message.UnsuccessfulOutcome // reject
	if unsuccessfulOutcome == nil {
		ran.Log.Errorln("Unsuccessful Message is nil")
		return
	}

	handoverFailure := unsuccessfulOutcome.Value.HandoverResourceAllocation
	if handoverFailure == nil {
		ran.Log.Errorln("HandoverFailure is nil")
		return
	}

	for _, ie := range handoverFailure.ProtocolIEs.List {
		switch ie.Id.Value {
		case ngapType.ProtocolIEIDAMFUENGAPID: // ignore
			aMFUENGAPID = ie.Value.AMFUENGAPID
			ran.Log.Debugln("decode IE AmfUeNgapID")
		case ngapType.ProtocolIEIDCause: // ignore
			cause = ie.Value.Cause
			ran.Log.Debugln("decode IE Cause")
		case ngapType.ProtocolIEIDCriticalityDiagnostics: // ignore
			criticalityDiagnostics = ie.Value.CriticalityDiagnostics
			ran.Log.Debugln("decode IE CriticalityDiagnostics")
		}
	}

	causePresent := ngapType.CausePresentRadioNetwork
	causeValue := ngapType.CauseRadioNetworkPresentHoFailureInTarget5GCNgranNodeOrTargetSystem
	if cause != nil {
		causePresent, causeValue = printAndGetCause(ran, cause)
	} else {
		ran.Log.Warnln("Cause IE missing from HandoverFailure; using default")
		cause = &ngapType.Cause{
			Present: causePresent,
			RadioNetwork: &ngapType.CauseRadioNetwork{
				Value: causeValue,
			},
		}
	}

	if criticalityDiagnostics != nil {
		printCriticalityDiagnostics(ran, criticalityDiagnostics)
	}

	if aMFUENGAPID == nil {
		ran.Log.Errorln("AMFUENGAPID IE missing from HandoverFailure")
		return
	}

	targetUe = context.AMF_Self().RanUeFindByAmfUeNgapID(aMFUENGAPID.Value)

	if targetUe == nil {
		ran.Log.Errorf("No UE Context[AmfUENGAPID: %d]", aMFUENGAPID.Value)
		cause := ngapType.Cause{
			Present: ngapType.CausePresentRadioNetwork,
			RadioNetwork: &ngapType.CauseRadioNetwork{
				Value: ngapType.CauseRadioNetworkPresentUnknownLocalUENGAPID,
			},
		}
		ngap_message.SendErrorIndication(ran, nil, nil, &cause, nil)
		return
	}

	targetUe.SetRan(ran)
	sourceUe := targetUe.SourceUe
	if sourceUe == nil {
		// TODO: handle N2 Handover between AMF
		ran.Log.Errorln("N2 Handover between AMF has not been implemented yet")
	} else {
		amfUe := targetUe.AmfUe
		if amfUe != nil {
			amfUe.SmContextList.Range(func(key, value any) bool {
				pduSessionID := key.(int32)
				smContext := value.(*context.SmContext)
				causeAll := context.CauseAll{
					NgapCause: models.NewNgApCause(int32(causePresent), int32(causeValue)),
				}
				_, _, _, err := consumer.SendUpdateSmContextN2HandoverCanceled(ctx, amfUe, smContext, causeAll)
				if err != nil {
					ran.Log.Errorf("Send UpdateSmContextN2HandoverCanceled Error for PduSessionId[%d]", pduSessionID)
				}
				return true
			})
		}
		ngap_message.SendHandoverPreparationFailure(sourceUe, *cause, criticalityDiagnostics)
		// The handover is over; drop what HANDOVER REQUIRED stashed for an
		// acknowledge that is not coming.
		sourceUe.ClearHandoverState()
	}

	ngap_message.SendUEContextReleaseCommand(targetUe, context.UeContextReleaseHandover, causePresent, causeValue)
}

func HandleHandoverRequired(ctx ctxt.Context, ran *context.AmfRan, message *ngapType.NGAPPDU) {
	var aMFUENGAPID *ngapType.AMFUENGAPID
	var rANUENGAPID *ngapType.RANUENGAPID
	var handoverType *ngapType.HandoverType
	var cause *ngapType.Cause
	var targetID *ngapType.TargetID
	var pDUSessionResourceListHORqd *ngapType.PDUSessionResourceListHORqd
	var sourceToTargetTransparentContainer *ngapType.SourceToTargetTransparentContainer
	var iesCriticalityDiagnostics ngapType.CriticalityDiagnosticsIEList

	if message == nil {
		ran.Log.Errorln("NGAP Message is nil")
		return
	}

	initiatingMessage := message.InitiatingMessage
	if initiatingMessage == nil {
		ran.Log.Errorln("Initiating Message is nil")
		return
	}
	HandoverRequired := initiatingMessage.Value.HandoverPreparation
	if HandoverRequired == nil {
		ran.Log.Errorln("HandoverRequired is nil")
		return
	}

	ran.Log.Infoln("handle HandoverRequired")
	for i := 0; i < len(HandoverRequired.ProtocolIEs.List); i++ {
		ie := HandoverRequired.ProtocolIEs.List[i]
		switch ie.Id.Value {
		case ngapType.ProtocolIEIDAMFUENGAPID:
			aMFUENGAPID = ie.Value.AMFUENGAPID // reject
			ran.Log.Debugln("decode IE AmfUeNgapID")
		case ngapType.ProtocolIEIDRANUENGAPID: // reject
			rANUENGAPID = ie.Value.RANUENGAPID
			ran.Log.Debugln("decode IE RanUeNgapID")
		case ngapType.ProtocolIEIDHandoverType: // reject
			handoverType = ie.Value.HandoverType
			ran.Log.Debugln("decode IE HandoverType")
		case ngapType.ProtocolIEIDCause: // ignore
			cause = ie.Value.Cause
			ran.Log.Debugln("decode IE Cause")
		case ngapType.ProtocolIEIDTargetID: // reject
			targetID = ie.Value.TargetID
			ran.Log.Debugln("decode IE TargetID")
		case ngapType.ProtocolIEIDPDUSessionResourceListHORqd: // reject
			pDUSessionResourceListHORqd = ie.Value.PDUSessionResourceListHORqd
			ran.Log.Debugln("decode IE PDUSessionResourceListHORqd")
		case ngapType.ProtocolIEIDSourceToTargetTransparentContainer: // reject
			sourceToTargetTransparentContainer = ie.Value.SourceToTargetTransparentContainer
			ran.Log.Debugln("decode IE SourceToTargetTransparentContainer")
		}
	}

	if aMFUENGAPID == nil {
		ran.Log.Errorln("AmfUeNgapID is nil")
		item := buildCriticalityDiagnosticsIEItem(ngapType.ProtocolIEIDAMFUENGAPID)
		iesCriticalityDiagnostics.List = append(iesCriticalityDiagnostics.List, item)
	}
	if rANUENGAPID == nil {
		ran.Log.Errorln("RanUeNgapID is nil")
		item := buildCriticalityDiagnosticsIEItem(ngapType.ProtocolIEIDRANUENGAPID)
		iesCriticalityDiagnostics.List = append(iesCriticalityDiagnostics.List, item)
	}

	if handoverType == nil {
		ran.Log.Errorln("handoverType is nil")
		item := buildCriticalityDiagnosticsIEItem(ngapType.ProtocolIEIDHandoverType)
		iesCriticalityDiagnostics.List = append(iesCriticalityDiagnostics.List, item)
	}
	if targetID == nil {
		ran.Log.Errorln("targetID is nil")
		item := buildCriticalityDiagnosticsIEItem(ngapType.ProtocolIEIDTargetID)
		iesCriticalityDiagnostics.List = append(iesCriticalityDiagnostics.List, item)
	}
	if pDUSessionResourceListHORqd == nil {
		ran.Log.Errorln("pDUSessionResourceListHORqd is nil")
		item := buildCriticalityDiagnosticsIEItem(
			ngapType.ProtocolIEIDPDUSessionResourceListHORqd)
		iesCriticalityDiagnostics.List = append(iesCriticalityDiagnostics.List, item)
	}
	if sourceToTargetTransparentContainer == nil {
		ran.Log.Errorln("sourceToTargetTransparentContainer is nil")
		item := buildCriticalityDiagnosticsIEItem(
			ngapType.ProtocolIEIDSourceToTargetTransparentContainer)
		iesCriticalityDiagnostics.List = append(iesCriticalityDiagnostics.List, item)
	}

	if len(iesCriticalityDiagnostics.List) > 0 {
		procedureCode := ngapType.ProcedureCodeHandoverPreparation
		triggeringMessage := ngapType.TriggeringMessagePresentInitiatingMessage
		procedureCriticality := ngapType.CriticalityPresentReject
		criticalityDiagnostics := buildCriticalityDiagnostics(&procedureCode, &triggeringMessage,
			&procedureCriticality, &iesCriticalityDiagnostics)
		ngap_message.SendErrorIndication(ran, nil, nil, nil, &criticalityDiagnostics)
		return
	}

	sourceUe := ran.RanUeFindByRanUeNgapID(rANUENGAPID.Value)
	if sourceUe == nil {
		ran.Log.Errorf("Cannot find UE for RAN_UE_NGAP_ID[%d] ", rANUENGAPID.Value)
		cause := ngapType.Cause{
			Present: ngapType.CausePresentRadioNetwork,
			RadioNetwork: &ngapType.CauseRadioNetwork{
				Value: ngapType.CauseRadioNetworkPresentUnknownLocalUENGAPID,
			},
		}
		ngap_message.SendErrorIndication(ran, nil, nil, &cause, nil)
		return
	}
	amfUe := sourceUe.AmfUe
	if amfUe == nil {
		ran.Log.Errorln("Cannot find amfUE from sourceUE")
		return
	}

	amfUe.SetOnGoing(sourceUe.Ran.AccessType(), &context.OnGoingProcedureWithPrio{
		Procedure: context.OnGoingProcedureN2Handover,
	})
	if targetID.Present != ngapType.TargetIDPresentTargetRANNodeID {
		// e.g. a target eNB (N26); only handover to a NG-RAN node is implemented
		sourceUe.Log.Errorf("targetID type[%d] is not supported", targetID.Present)
		cause = &ngapType.Cause{
			Present: ngapType.CausePresentRadioNetwork,
			RadioNetwork: &ngapType.CauseRadioNetwork{
				Value: ngapType.CauseRadioNetworkPresentUnknownTargetID,
			},
		}
		ngap_message.SendHandoverPreparationFailure(sourceUe, *cause, nil)
		return
	}
	if !amfUe.SecurityContextIsValid() {
		sourceUe.Log.Infoln("handle Handover Preparation Failure [Authentication Failure]")
		cause = &ngapType.Cause{
			Present: ngapType.CausePresentNas,
			Nas: &ngapType.CauseNas{
				Value: ngapType.CauseNasPresentAuthenticationFailure,
			},
		}
		ngap_message.SendHandoverPreparationFailure(sourceUe, *cause, nil)
		return
	}
	aMFSelf := context.AMF_Self()
	targetRanNodeId, err := ngapconv.RanIdToModels(targetID.TargetRANNodeID.GlobalRANNodeID)
	if err != nil {
		sourceUe.Log.Errorf("decode target RAN node ID failed: %+v", err)
		cause = &ngapType.Cause{
			Present: ngapType.CausePresentProtocol,
			Protocol: &ngapType.CauseProtocol{
				Value: ngapType.CauseProtocolPresentSemanticError,
			},
		}
		ngap_message.SendHandoverPreparationFailure(sourceUe, *cause, nil)
		return
	}
	targetRan, ok := aMFSelf.AmfRanFindByRanID(targetRanNodeId)
	if !ok {
		// handover between different AMF
		sourceUe.Log.Warnf("Handover required : cannot find target Ran Node Id[%+v] in this AMF", targetRanNodeId)
		sourceUe.Log.Errorln("Handover between different AMF has not been implemented yet")
		// Fail the preparation so the source RAN stops waiting for a Handover Command.
		// TODO: Send to T-AMF instead
		// Described in (23.502 4.9.1.3.2) step 3.Namf_Communication_CreateUEContext Request
		cause = &ngapType.Cause{
			Present: ngapType.CausePresentRadioNetwork,
			RadioNetwork: &ngapType.CauseRadioNetwork{
				Value: ngapType.CauseRadioNetworkPresentUnknownTargetID,
			},
		}
		ngap_message.SendHandoverPreparationFailure(sourceUe, *cause, nil)
		return
	} else {
		// Handover in same AMF
		// SendHandoverRequest writes the handover type, with the cause and the container, past
		// its own guards.
		tai, err := ngapconv.TaiToModels(targetID.TargetRANNodeID.SelectedTAI)
		if err != nil {
			sourceUe.Log.Errorf("decode selected TAI failed: %+v", err)
			cause = &ngapType.Cause{
				Present: ngapType.CausePresentMisc,
				Misc: &ngapType.CauseMisc{
					Value: ngapType.CauseMiscPresentUnspecified,
				},
			}
			ngap_message.SendHandoverPreparationFailure(sourceUe, *cause, nil)
			return
		}
		ranNodeId := models.NewNullableGlobalRanNodeId(&targetRanNodeId)
		targetId := models.NewNgRanTargetId(*ranNodeId, tai)
		var pduSessionReqList ngapType.PDUSessionResourceSetupListHOReq
		for _, pDUSessionResourceHoItem := range pDUSessionResourceListHORqd.List {
			pduSessionId := int32(pDUSessionResourceHoItem.PDUSessionID.Value)
			smContext, exist := amfUe.SmContextFindByPDUSessionID(pduSessionId)
			if !exist {
				recordUnknownSmContext(sourceUe, "HandoverRequired", pduSessionId)
				continue
			}

			response, _, _, err := consumer.SendUpdateSmContextN2HandoverPreparing(ctx, amfUe, smContext,
				models.N2SMINFOTYPE_HANDOVER_REQUIRED, pDUSessionResourceHoItem.HandoverRequiredTransfer, "", targetId)
			if err != nil {
				sourceUe.Log.Errorf("consumer.SendUpdateSmContextN2HandoverPreparing Error: %+v", err)
			}
			if response == nil {
				sourceUe.Log.Errorf("SendUpdateSmContextN2HandoverPreparing Error for PduSessionId[%d]", pduSessionId)
				continue
			} else if response.GetBinaryDataN2SmInformation() != nil {
				binaryData, err := util.ReadAndCleanupBinaryTempFile(response.GetBinaryDataN2SmInformation())
				if err != nil {
					sourceUe.Log.Errorf("readAll from response.BinaryDataN2SmInformation error: %v", err)
				}
				ngap_message.AppendPDUSessionResourceSetupListHOReq(&pduSessionReqList, pduSessionId,
					smContext.Snssai(), binaryData)
			}
		}
		if len(pduSessionReqList.List) == 0 {
			sourceUe.Log.Infoln("handle Handover Preparation Failure [HoFailure In Target5GC NgranNode Or TargetSystem]")
			cause = &ngapType.Cause{
				Present: ngapType.CausePresentRadioNetwork,
				RadioNetwork: &ngapType.CauseRadioNetwork{
					Value: ngapType.CauseRadioNetworkPresentHoFailureInTarget5GCNgranNodeOrTargetSystem,
				},
			}
			ngap_message.SendHandoverPreparationFailure(sourceUe, *cause, nil)
			return
		}
		// Update NH
		amfUe.UpdateNH()
		if cause == nil {
			// Cause has criticality ignore in HANDOVER REQUIRED (TS 38.413 9.2.3.1, 10.3.5), so a
			// missing IE must be tolerated.
			cause = &ngapType.Cause{
				Present: ngapType.CausePresentRadioNetwork,
				RadioNetwork: &ngapType.CauseRadioNetwork{
					Value: ngapType.CauseRadioNetworkPresentUnspecified,
				},
			}
		}
		// Lawful Interception: what the HANDOVER REQUEST ACKNOWLEDGE's xIRI needs is
		// stashed by SendHandoverRequest, past its own guards, so a duplicate HANDOVER
		// REQUIRED — refused there as "Handover Required Duplicated" — cannot overwrite
		// the live handover's stash.
		ngap_message.SendHandoverRequest(sourceUe, targetRan, *cause, *handoverType, pduSessionReqList,
			*sourceToTargetTransparentContainer, false)
	}
}

func HandleHandoverCancel(ctx ctxt.Context, ran *context.AmfRan, message *ngapType.NGAPPDU) {
	var aMFUENGAPID *ngapType.AMFUENGAPID
	var rANUENGAPID *ngapType.RANUENGAPID
	var cause *ngapType.Cause

	if message == nil {
		ran.Log.Errorln("NGAP Message is nil")
		return
	}

	initiatingMessage := message.InitiatingMessage
	if initiatingMessage == nil {
		ran.Log.Errorln("Initiating Message is nil")
		return
	}
	HandoverCancel := initiatingMessage.Value.HandoverCancel
	if HandoverCancel == nil {
		ran.Log.Errorln("Handover Cancel is nil")
		return
	}

	ran.Log.Infoln("handle Handover Cancel")
	for i := 0; i < len(HandoverCancel.ProtocolIEs.List); i++ {
		ie := HandoverCancel.ProtocolIEs.List[i]
		switch ie.Id.Value {
		case ngapType.ProtocolIEIDAMFUENGAPID:
			aMFUENGAPID = ie.Value.AMFUENGAPID
			ran.Log.Debugln("decode IE AmfUeNgapID")
			if aMFUENGAPID == nil {
				ran.Log.Errorln("AMFUENGAPID is nil")
				return
			}
		case ngapType.ProtocolIEIDRANUENGAPID:
			rANUENGAPID = ie.Value.RANUENGAPID
			ran.Log.Debugln("decode IE RanUeNgapID")
			if rANUENGAPID == nil {
				ran.Log.Errorln("RANUENGAPID is nil")
				return
			}
		case ngapType.ProtocolIEIDCause:
			cause = ie.Value.Cause
			ran.Log.Debugln("decode IE Cause")
			if cause == nil {
				ran.Log.Errorln(cause, "cause is nil")
				return
			}
		}
	}

	if rANUENGAPID == nil {
		ran.Log.Errorln("RANUENGAPID IE missing from HandoverCancel")
		return
	}
	if aMFUENGAPID == nil {
		ran.Log.Errorln("AMFUENGAPID IE missing from HandoverCancel")
		return
	}

	sourceUe := findRanUeByRanNgapID(ran, rANUENGAPID)
	if sourceUe == nil {
		ran.Log.Errorf("No UE Context[RanUeNgapID: %d]", rANUENGAPID.Value)
		cause := ngapType.Cause{
			Present: ngapType.CausePresentRadioNetwork,
			RadioNetwork: &ngapType.CauseRadioNetwork{
				Value: ngapType.CauseRadioNetworkPresentUnknownLocalUENGAPID,
			},
		}
		ngap_message.SendErrorIndication(ran, nil, nil, &cause, nil)
		return
	}

	if sourceUe.AmfUeNgapId != aMFUENGAPID.Value {
		ran.Log.Warnf("Conflict AMF_UE_NGAP_ID : %d != %d", sourceUe.AmfUeNgapId, aMFUENGAPID.Value)
	}
	ran.Log.Debugf("source: RAN_UE_NGAP_ID[%d] AMF_UE_NGAP_ID[%d]", sourceUe.RanUeNgapId, sourceUe.AmfUeNgapId)

	causePresent := ngapType.CausePresentRadioNetwork
	causeValue := ngapType.CauseRadioNetworkPresentHoFailureInTarget5GCNgranNodeOrTargetSystem
	if cause != nil {
		causePresent, causeValue = printAndGetCause(ran, cause)
	}
	targetUe := sourceUe.TargetUe
	if targetUe == nil {
		// Described in (23.502 4.11.1.2.3) step 2
		// Todo : send to T-AMF invoke Namf_UeContextReleaseRequest(targetUe)
		ran.Log.Errorln("N2 Handover between AMF has not been implemented yet")
	} else {
		ran.Log.Debugf("target: RAN_UE_NGAP_ID[%d] AMF_UE_NGAP_ID[%d]", targetUe.RanUeNgapId, targetUe.AmfUeNgapId)
		amfUe := sourceUe.AmfUe
		if amfUe != nil {
			amfUe.SmContextList.Range(func(key, value any) bool {
				pduSessionID := key.(int32)
				smContext := value.(*context.SmContext)
				causeAll := context.CauseAll{
					NgapCause: models.NewNgApCause(int32(causePresent), int32(causeValue)),
				}
				_, _, _, err := consumer.SendUpdateSmContextN2HandoverCanceled(ctx, amfUe, smContext, causeAll)
				if err != nil {
					sourceUe.Log.Errorf("Send UpdateSmContextN2HandoverCanceled Error for PduSessionId[%d]", pduSessionID)
				}
				return true
			})
		}
		ngap_message.SendUEContextReleaseCommand(targetUe, context.UeContextReleaseHandover, causePresent, causeValue)
		ngap_message.SendHandoverCancelAcknowledge(sourceUe, nil)
		// Cancelled: the acknowledge will not arrive, so drop the carried state.
		sourceUe.ClearHandoverState()
	}
}

func HandleUplinkRanStatusTransfer(ran *context.AmfRan, message *ngapType.NGAPPDU) {
	var aMFUENGAPID *ngapType.AMFUENGAPID
	var rANUENGAPID *ngapType.RANUENGAPID
	var rANStatusTransferTransparentContainer *ngapType.RANStatusTransferTransparentContainer
	var ranUe *context.RanUe

	if message == nil {
		ran.Log.Errorln("NGAP Message is nil")
		return
	}
	initiatingMessage := message.InitiatingMessage // ignore
	if initiatingMessage == nil {
		ran.Log.Errorln("InitiatingMessage is nil")
		return
	}
	uplinkRanStatusTransfer := initiatingMessage.Value.UplinkRANStatusTransfer
	if uplinkRanStatusTransfer == nil {
		ran.Log.Errorln("UplinkRanStatusTransfer is nil")
		return
	}

	ran.Log.Infoln("handle Uplink Ran Status Transfer")

	for _, ie := range uplinkRanStatusTransfer.ProtocolIEs.List {
		switch ie.Id.Value {
		case ngapType.ProtocolIEIDAMFUENGAPID: // reject
			aMFUENGAPID = ie.Value.AMFUENGAPID
			ran.Log.Debugln("decode IE AmfUeNgapID")
			if aMFUENGAPID == nil {
				ran.Log.Errorln("AmfUeNgapID is nil")
			}
		case ngapType.ProtocolIEIDRANUENGAPID: // reject
			rANUENGAPID = ie.Value.RANUENGAPID
			ran.Log.Debugln("decode IE RanUeNgapID")
			if rANUENGAPID == nil {
				ran.Log.Errorln("RanUeNgapID is nil")
			}
		case ngapType.ProtocolIEIDRANStatusTransferTransparentContainer: // reject
			rANStatusTransferTransparentContainer = ie.Value.RANStatusTransferTransparentContainer
			ran.Log.Debugln("decode IE RANStatusTransferTransparentContainer")
			if rANStatusTransferTransparentContainer == nil {
				ran.Log.Errorln("RANStatusTransferTransparentContainer is nil")
			}
		}
	}

	if rANUENGAPID == nil {
		ran.Log.Errorln("RANUENGAPID IE missing from UplinkRanStatusTransfer")
		return
	}

	ranUe = ran.RanUeFindByRanUeNgapID(rANUENGAPID.Value)
	if ranUe == nil {
		ran.Log.Errorf("No UE Context[RanUeNgapID: %d]", rANUENGAPID.Value)
		return
	}

	ranUe.Log.Debugf("UE Context AmfUeNgapID[%d] RanUeNgapID[%d]", ranUe.AmfUeNgapId, ranUe.RanUeNgapId)

	amfUe := ranUe.AmfUe
	if amfUe == nil {
		ranUe.Log.Errorln("AmfUe is nil")
		return
	}
	// send to T-AMF using N1N2MessageTransfer (R16)

	// Send Downlink RAN Status Transfer
	targetUe := ranUe.TargetUe
	if targetUe != nil {
		logger.NgapLog.Debug("Target AMF UE NGAP Id: ", targetUe.AmfUeNgapId)
		logger.NgapLog.Debug("Target RAN UE NGAP Id: ", targetUe.RanUeNgapId)
	}

	if rANStatusTransferTransparentContainer != nil {
		ngap_message.SendDownlinkRanStatusTransfer(targetUe, *rANStatusTransferTransparentContainer)
	} else {
		ran.Log.Errorln("Cannot send downlink RAN status transfer: rANStatusTransferTransparentContainer is nil")
	}
}

func HandleNasNonDeliveryIndication(ctx ctxt.Context, ran *context.AmfRan, message *ngapType.NGAPPDU) {
	var aMFUENGAPID *ngapType.AMFUENGAPID
	var rANUENGAPID *ngapType.RANUENGAPID
	var nASPDU *ngapType.NASPDU
	var cause *ngapType.Cause

	if message == nil {
		ran.Log.Errorln("NGAP Message is nil")
		return
	}
	initiatingMessage := message.InitiatingMessage
	if initiatingMessage == nil {
		ran.Log.Errorln("InitiatingMessage is nil")
		return
	}
	nASNonDeliveryIndication := initiatingMessage.Value.NASNonDeliveryIndication
	if nASNonDeliveryIndication == nil {
		ran.Log.Errorln("NASNonDeliveryIndication is nil")
		return
	}

	ran.Log.Infoln("handle Nas Non Delivery Indication")

	for _, ie := range nASNonDeliveryIndication.ProtocolIEs.List {
		switch ie.Id.Value {
		case ngapType.ProtocolIEIDAMFUENGAPID:
			aMFUENGAPID = ie.Value.AMFUENGAPID
			if aMFUENGAPID == nil {
				ran.Log.Errorln("AmfUeNgapID is nil")
				return
			}
		case ngapType.ProtocolIEIDRANUENGAPID:
			rANUENGAPID = ie.Value.RANUENGAPID
			if rANUENGAPID == nil {
				ran.Log.Errorln("RanUeNgapID is nil")
				return
			}
		case ngapType.ProtocolIEIDNASPDU:
			nASPDU = ie.Value.NASPDU
			if nASPDU == nil {
				ran.Log.Errorln("NasPdu is nil")
				return
			}
		case ngapType.ProtocolIEIDCause:
			cause = ie.Value.Cause
			if cause == nil {
				ran.Log.Errorln("Cause is nil")
				return
			}
		}
	}

	if rANUENGAPID == nil {
		ran.Log.Errorln("RANUENGAPID IE missing from NASNonDeliveryIndication")
		return
	}
	if nASPDU == nil {
		ran.Log.Errorln("NASPDU IE missing from NASNonDeliveryIndication")
		return
	}

	ranUe := findRanUeByRanNgapID(ran, rANUENGAPID)
	if ranUe == nil {
		ran.Log.Errorf("No UE Context[RanUeNgapID: %d]", rANUENGAPID.Value)
		return
	}

	ran.Log.Debugf("RanUeNgapID[%d] AmfUeNgapID[%d]", ranUe.RanUeNgapId, ranUe.AmfUeNgapId)

	printAndGetCause(ran, cause)

	nas.HandleNAS(ctx, ranUe, ngapType.ProcedureCodeNASNonDeliveryIndication, nASPDU.Value)
}

func HandleRanConfigurationUpdate(ran *context.AmfRan, message *ngapType.NGAPPDU) {
	var rANNodeName *ngapType.RANNodeName
	var supportedTAList *ngapType.SupportedTAList
	var pagingDRX *ngapType.PagingDRX

	var cause ngapType.Cause

	if message == nil {
		ran.Log.Errorln("NGAP Message is nil")
		return
	}

	sendAcknowledge := false
	// The tracking areas this update replaces, and the identity they were published under, kept
	// so their exported state can be retired once the RAN's lock is released - SetRanStats and
	// the metrics helpers take the read lock, which cannot be acquired from inside the write lock
	// held below.
	var departedTAList []context.SupportedTAI
	var previousName, previousGnbIP string
	shouldSend := func() bool {
		ran.LockRanState()
		defer ran.UnlockRanState()

		previousName = ran.Name
		previousGnbIP = ran.GnbIp

		initiatingMessage := message.InitiatingMessage
		if initiatingMessage == nil {
			ran.Log.Errorln("Initiating Message is nil")
			return false
		}
		rANConfigurationUpdate := initiatingMessage.Value.RANConfigurationUpdate
		if rANConfigurationUpdate == nil {
			ran.Log.Errorln("RAN Configuration is nil")
			return false
		}
		ran.Log.Infoln("handle Ran Configuration Update")
		for i := 0; i < len(rANConfigurationUpdate.ProtocolIEs.List); i++ {
			ie := rANConfigurationUpdate.ProtocolIEs.List[i]
			switch ie.Id.Value {
			case ngapType.ProtocolIEIDRANNodeName:
				rANNodeName = ie.Value.RANNodeName
				if rANNodeName == nil {
					ran.Log.Errorln("RAN Node Name is nil")
					return false
				}
				ran.Log.Debugf("decode IE RANNodeName = [%s]", rANNodeName.Value)
			case ngapType.ProtocolIEIDSupportedTAList:
				supportedTAList = ie.Value.SupportedTAList
				ran.Log.Debugln("decode IE SupportedTAList")
				if supportedTAList == nil {
					ran.Log.Errorln("Supported TA List is nil")
					return false
				}
			case ngapType.ProtocolIEIDDefaultPagingDRX:
				pagingDRX = ie.Value.DefaultPagingDRX
				if pagingDRX == nil {
					ran.Log.Errorln("PagingDRX is nil")
					return false
				}
				ran.Log.Debugf("decode IE PagingDRX = [%d]", pagingDRX.Value)
			}
		}
		if supportedTAList == nil {
			ran.Log.Warnln("RanConfigurationUpdate failure: Supported TA List is missing")
			cause.Present = ngapType.CausePresentMisc
			cause.Misc = &ngapType.CauseMisc{Value: ngapType.CauseMiscPresentUnspecified}
			// Neither ran.Name nor ran.SupportedTAList is touched by this failure, so
			// there is nothing departed to retire: a refused update must leave the RAN's
			// current identity and list, and what they published, exactly as they were.
			return true
		}

		// Built without touching ran.Name or ran.SupportedTAList: whether this update is
		// accepted is decided below from this candidate, and a refused update - RAN
		// Configuration Update Failure - must leave the RAN's current identity and list,
		// and what they published, exactly as they were. TS 38.413 clause 9.2.6.9 has the
		// RAN Node Name IE, when present, replace the value previously provided - same
		// semantics as NG Setup - but only once the update as a whole is accepted; staging
		// it here keeps a rename and a rejected TA list from being applied independently
		// of each other.
		candidateTAList := context.NewSupportedTAIList()

		for i := 0; i < len(supportedTAList.List); i++ {
			supportedTAItem := supportedTAList.List[i]
			tac := hex.EncodeToString(supportedTAItem.TAC.Value)
			// RATInformation is an optional Rel-18 extension on SupportedTAItem
			// (3GPP TS 38.413). When present it classifies this TAC's RAT
			// (e.g. NRLEO/NRMEO/NRGEO/NROTHERSAT) and lets later registration
			// flows assign an orbit-specific ue.RatType. Copy the value out
			// so the long-lived RAN context does not retain the decoded PDU.
			var ratInformation *ngapType.RATInformation
			if supportedTAItem.IEExtensions != nil {
				if found := supportedTAItem.IEExtensions.FindRATInformation(); found != nil {
					ratInformation = &ngapType.RATInformation{Value: found.Value}
				}
			}
			capOfSupportTai := cap(candidateTAList)
			for j := 0; j < len(supportedTAItem.BroadcastPLMNList.List); j++ {
				supportedTAI := context.NewSupportedTAI()
				supportedTAI.Tai.SetTac(tac)
				supportedTAI.RatInformation = ratInformation
				broadcastPLMNItem := supportedTAItem.BroadcastPLMNList.List[j]
				plmnId, err := ngapconv.PlmnIdToModels(broadcastPLMNItem.PLMNIdentity)
				if err != nil {
					ran.Log.Errorf("decode supported TA PLMN failed: %+v", err)
					continue
				}
				plmnIdCopy := plmnId
				supportedTAI.Tai.SetPlmnId(plmnIdCopy)
				capOfSNssaiList := cap(supportedTAI.SNssaiList)
				for k := 0; k < len(broadcastPLMNItem.TAISliceSupportList.List); k++ {
					tAISliceSupportItem := broadcastPLMNItem.TAISliceSupportList.List[k]
					if len(supportedTAI.SNssaiList) < capOfSNssaiList {
						snssai, err := ngapconv.SNssaiToModels(tAISliceSupportItem.SNSSAI)
						if err != nil {
							ran.Log.Errorf("decode supported TA S-NSSAI failed: %+v", err)
							continue
						}
						supportedTAI.SNssaiList = append(supportedTAI.SNssaiList, snssai)
					} else {
						break
					}
				}
				ran.Log.Debugf("PLMN_ID %+v TAC %s", plmnId, tac)
				if len(candidateTAList) < capOfSupportTai {
					candidateTAList = append(candidateTAList, supportedTAI)
				} else {
					break
				}
			}
		}

		if len(candidateTAList) == 0 {
			ran.Log.Warnln("RanConfigurationUpdate failure: No supported TA exist in RanConfigurationUpdate")
			cause.Present = ngapType.CausePresentMisc
			cause.Misc = &ngapType.CauseMisc{
				Value: ngapType.CauseMiscPresentUnspecified,
			}
		} else {
			var found bool
			taiList := make([]models.Tai, len(context.AMF_Self().SupportTaiLists))
			copy(taiList, context.AMF_Self().SupportTaiLists)
			for i := range taiList {
				taiList[i].SetTac(util.TACConfigToModels(taiList[i].GetTac()))
				ran.Log.Infof("Supported Tai List in AMF Plmn: %v, Tac: %v", taiList[i].GetPlmnId(), taiList[i].GetTac())
			}
			for i, tai := range candidateTAList {
				if context.InTaiList(tai.Tai, taiList) {
					found = true
					ran.Log.Debugf("SERVED_TAI_INDEX[%d]", i)
					break
				}
			}
			if !found {
				ran.Log.Warnln("RanConfigurationUpdate failure: Cannot find Served TAI in AMF")
				cause.Present = ngapType.CausePresentMisc
				cause.Misc = &ngapType.CauseMisc{
					Value: ngapType.CauseMiscPresentUnknownPLMNOrSNPN,
				}
			}
		}

		sendAcknowledge = cause.Present == ngapType.CausePresentNothing

		// TS 38.413 clause 8.7.2.2 says that when the Supported TA List IE is included, the
		// AMF shall overwrite the whole list of supported TAs and the slices of each - but
		// only once it has decided to accept the update. Committing the candidate name and
		// list ahead of that decision would have applied a rename, discarded the current
		// list, and retired their metrics, on an update the AMF went on to refuse.
		if sendAcknowledge {
			if len(ran.SupportedTAList) != 0 {
				departedTAList = make([]context.SupportedTAI, len(ran.SupportedTAList))
				copy(departedTAList, ran.SupportedTAList)
			}
			ran.SupportedTAList = candidateTAList
			if rANNodeName != nil {
				ran.Name = rANNodeName.Value
			}
		}

		return true
	}()
	if !shouldSend {
		return
	}

	// Replacing the list is only half of it: the gauge is written from the list, so a
	// tracking area that has just left it would never be written again and would keep its
	// last sample for ever. Retiring them here, outside the RAN's write lock.
	ran.RetireDepartedTacs(previousName, previousGnbIP, departedTAList)

	if sendAcknowledge {
		// Unlike NG Setup, this procedure has no response that republishes the gauge - and a
		// rename or list change just retired above may have deleted every series this RAN
		// had, old and new identity alike. The gNB sent this because it is still connected,
		// so publish that under whatever identity and list are now current, or the RAN goes
		// unrepresented until an unrelated connect or disconnect happens to touch it.
		ran.SetRanStats(context.RanConnected)
		ran.Log.Infoln("handle RanConfigurationUpdateAcknowledge")
		ngap_message.SendRanConfigurationUpdateAcknowledge(ran, nil)
	} else {
		ran.Log.Infoln("handle RanConfigurationUpdateAcknowledgeFailure")
		ngap_message.SendRanConfigurationUpdateFailure(ran, cause, nil)
	}
}

func HandleUplinkRanConfigurationTransfer(ran *context.AmfRan, message *ngapType.NGAPPDU) {
	var sONConfigurationTransferUL *ngapType.SONConfigurationTransfer

	if message == nil {
		ran.Log.Errorln("NGAP Message is nil")
		return
	}
	initiatingMessage := message.InitiatingMessage
	if initiatingMessage == nil {
		ran.Log.Errorln("InitiatingMessage is nil")
		return
	}
	uplinkRANConfigurationTransfer := initiatingMessage.Value.UplinkRANConfigurationTransfer
	if uplinkRANConfigurationTransfer == nil {
		ran.Log.Errorln("ErrorIndication is nil")
		return
	}

	for _, ie := range uplinkRANConfigurationTransfer.ProtocolIEs.List {
		switch ie.Id.Value {
		case ngapType.ProtocolIEIDSONConfigurationTransferUL: // optional, ignore
			sONConfigurationTransferUL = ie.Value.SONConfigurationTransferUL
			ran.Log.Debugln("decode IE SONConfigurationTransferUL")
			if sONConfigurationTransferUL == nil {
				ran.Log.Warnln("sONConfigurationTransferUL is nil")
			}
		}
	}

	if sONConfigurationTransferUL != nil {
		targetRanNodeID, err := ngapconv.RanIdToModels(sONConfigurationTransferUL.TargetRANNodeIDSON.GlobalRANNodeID)
		if err != nil {
			ran.Log.Errorf("decode target RAN node ID failed: %+v", err)
			return
		}

		// GNbId is only set for a Global gNB ID; ng-eNB and N3IWF targets leave it nil.
		if gnbID, ok := targetRanNodeID.GetGNbIdOk(); ok && gnbID.GetGNBValue() != "" {
			ran.Log.Debugf("targerRanID [%s]", gnbID.GetGNBValue())
		}

		aMFSelf := context.AMF_Self()

		targetRan, ok := aMFSelf.AmfRanFindByRanID(targetRanNodeID)
		if !ok {
			ran.Log.Warnln("targetRan is nil")
			return
		}

		ngap_message.SendDownlinkRanConfigurationTransfer(targetRan, sONConfigurationTransferUL)
	}
}

func HandleUplinkUEAssociatedNRPPATransport(ran *context.AmfRan, message *ngapType.NGAPPDU) {
	var aMFUENGAPID *ngapType.AMFUENGAPID
	var rANUENGAPID *ngapType.RANUENGAPID
	var routingID *ngapType.RoutingID
	var nRPPaPDU *ngapType.NRPPaPDU

	if message == nil {
		ran.Log.Errorln("NGAP Message is nil")
		return
	}
	initiatingMessage := message.InitiatingMessage
	if initiatingMessage == nil {
		ran.Log.Errorln("InitiatingMessage is nil")
		return
	}
	uplinkUEAssociatedNRPPaTransport := initiatingMessage.Value.UplinkUEAssociatedNRPPaTransport
	if uplinkUEAssociatedNRPPaTransport == nil {
		ran.Log.Errorln("uplinkUEAssociatedNRPPaTransport is nil")
		return
	}

	ran.Log.Infoln("handle Uplink UE Associated NRPPA Transpor")

	for _, ie := range uplinkUEAssociatedNRPPaTransport.ProtocolIEs.List {
		switch ie.Id.Value {
		case ngapType.ProtocolIEIDAMFUENGAPID: // reject
			aMFUENGAPID = ie.Value.AMFUENGAPID
			ran.Log.Debugln("decode IE aMFUENGAPID")
			if aMFUENGAPID == nil {
				ran.Log.Errorln("AmfUeNgapID is nil")
				return
			}
		case ngapType.ProtocolIEIDRANUENGAPID: // reject
			rANUENGAPID = ie.Value.RANUENGAPID
			ran.Log.Debugln("decode IE rANUENGAPID")
			if rANUENGAPID == nil {
				ran.Log.Errorln("RanUeNgapID is nil")
				return
			}
		case ngapType.ProtocolIEIDRoutingID: // reject
			routingID = ie.Value.RoutingID
			ran.Log.Debugln("decode IE routingID")
			if routingID == nil {
				ran.Log.Errorln("routingID is nil")
				return
			}
		case ngapType.ProtocolIEIDNRPPaPDU: // reject
			nRPPaPDU = ie.Value.NRPPaPDU
			ran.Log.Debugln("decode IE nRPPaPDU")
			if nRPPaPDU == nil {
				ran.Log.Errorln("nRPPaPDU is nil")
				return
			}
		}
	}

	if rANUENGAPID == nil {
		ran.Log.Errorln("RanUeNgapID is nil")
		return
	}

	if routingID == nil {
		ran.Log.Errorln("routingID is nil")
		return
	}

	if nRPPaPDU == nil {
		ran.Log.Errorln("nRPPaPDU is nil")
		return
	}

	ranUe := ran.RanUeFindByRanUeNgapID(rANUENGAPID.Value)
	if ranUe == nil {
		ran.Log.Errorf("No UE Context[RanUeNgapID: %d]", rANUENGAPID.Value)
		return
	}

	ran.Log.Debugf("RanUeNgapId[%d] AmfUeNgapId[%d]", ranUe.RanUeNgapId, ranUe.AmfUeNgapId)

	ranUe.RoutingID = hex.EncodeToString(routingID.Value)

	// TODO: Forward NRPPaPDU to LMF
}

func HandleUplinkNonUEAssociatedNRPPATransport(ran *context.AmfRan, message *ngapType.NGAPPDU) {
	var routingID *ngapType.RoutingID
	var nRPPaPDU *ngapType.NRPPaPDU

	if message == nil {
		ran.Log.Errorln("NGAP Message is nil")
		return
	}
	initiatingMessage := message.InitiatingMessage
	if initiatingMessage == nil {
		ran.Log.Errorln("Initiating Message is nil")
		return
	}
	uplinkNonUEAssociatedNRPPATransport := initiatingMessage.Value.UplinkNonUEAssociatedNRPPaTransport
	if uplinkNonUEAssociatedNRPPATransport == nil {
		ran.Log.Errorln("Uplink Non UE Associated NRPPA Transport is nil")
		return
	}

	ran.Log.Infoln("handle Uplink Non UE Associated NRPPA Transport")

	for i := 0; i < len(uplinkNonUEAssociatedNRPPATransport.ProtocolIEs.List); i++ {
		ie := uplinkNonUEAssociatedNRPPATransport.ProtocolIEs.List[i]
		switch ie.Id.Value {
		case ngapType.ProtocolIEIDRoutingID:
			routingID = ie.Value.RoutingID
			ran.Log.Debugln("decode IE RoutingID")

		case ngapType.ProtocolIEIDNRPPaPDU:
			nRPPaPDU = ie.Value.NRPPaPDU
			ran.Log.Debugln("decode IE NRPPaPDU")
		}
	}

	if routingID == nil {
		ran.Log.Errorln("RoutingID is nil")
		return
	}
	// Forward routingID to LMF
	// Described in (23.502 4.13.5.6)

	if nRPPaPDU == nil {
		ran.Log.Errorln("NRPPaPDU is nil")
		return
	}
	// TODO: Forward NRPPaPDU to LMF
}

func HandleLocationReport(ran *context.AmfRan, message *ngapType.NGAPPDU) {
	var aMFUENGAPID *ngapType.AMFUENGAPID
	var rANUENGAPID *ngapType.RANUENGAPID
	var userLocationInformation *ngapType.UserLocationInformation
	var uEPresenceInAreaOfInterestList *ngapType.UEPresenceInAreaOfInterestList
	var locationReportingRequestType *ngapType.LocationReportingRequestType

	if message == nil {
		ran.Log.Errorln("NGAP Message is nil")
		return
	}
	initiatingMessage := message.InitiatingMessage
	if initiatingMessage == nil {
		ran.Log.Errorln("InitiatingMessage is nil")
		return
	}
	locationReport := initiatingMessage.Value.LocationReport
	if locationReport == nil {
		ran.Log.Errorln("LocationReport is nil")
		return
	}

	ran.Log.Infoln("handle Location Report")
	for _, ie := range locationReport.ProtocolIEs.List {
		switch ie.Id.Value {
		case ngapType.ProtocolIEIDAMFUENGAPID: // reject
			aMFUENGAPID = ie.Value.AMFUENGAPID
			ran.Log.Debugln("decode IE AmfUeNgapID")
			if aMFUENGAPID == nil {
				ran.Log.Errorln("AmfUeNgapID is nil")
			}
		case ngapType.ProtocolIEIDRANUENGAPID: // reject
			rANUENGAPID = ie.Value.RANUENGAPID
			ran.Log.Debugln("decode IE RanUeNgapID")
			if rANUENGAPID == nil {
				ran.Log.Errorln("RanUeNgapID is nil")
			}
		case ngapType.ProtocolIEIDUserLocationInformation: // ignore
			userLocationInformation = ie.Value.UserLocationInformation
			ran.Log.Debugln("decode IE userLocationInformation")
			if userLocationInformation == nil {
				ran.Log.Warnln("userLocationInformation is nil")
			}
		case ngapType.ProtocolIEIDUEPresenceInAreaOfInterestList: // optional, ignore
			uEPresenceInAreaOfInterestList = ie.Value.UEPresenceInAreaOfInterestList
			ran.Log.Debugln("decode IE uEPresenceInAreaOfInterestList")
			if uEPresenceInAreaOfInterestList == nil {
				ran.Log.Warnln("uEPresenceInAreaOfInterestList is nil [optional]")
			}
		case ngapType.ProtocolIEIDLocationReportingRequestType: // ignore
			locationReportingRequestType = ie.Value.LocationReportingRequestType
			ran.Log.Debugln("decode IE LocationReportingRequestType")
			if locationReportingRequestType == nil {
				ran.Log.Warnln("LocationReportingRequestType is nil")
			}
		}
	}
	if rANUENGAPID == nil {
		ran.Log.Errorln("RanUeNgapID is missing")
		return
	}
	if userLocationInformation == nil {
		ran.Log.Warnln("userLocationInformation is missing")
		return
	}
	if locationReportingRequestType == nil {
		ran.Log.Warnln("LocationReportingRequestType is missing")
		return
	}

	ranUe := ran.RanUeFindByRanUeNgapID(rANUENGAPID.Value)
	if ranUe == nil {
		ran.Log.Errorf("No UE Context[RanUeNgapID: %d]", rANUENGAPID.Value)
		return
	}

	ranUe.UpdateLocation(userLocationInformation)

	ranUe.Log.Debugf("report Area[%d]", locationReportingRequestType.ReportArea.Value)

	switch locationReportingRequestType.EventType.Value {
	case ngapType.EventTypePresentDirect:
		ranUe.Log.Debugln("to report directly")

	case ngapType.EventTypePresentChangeOfServeCell:
		ranUe.Log.Debugln("to report upon change of serving cell")

	case ngapType.EventTypePresentUePresenceInAreaOfInterest:
		ranUe.Log.Debugln("to report UE presence in the area of interest")
		if uEPresenceInAreaOfInterestList == nil {
			ran.Log.Warnln("UEPresenceInAreaOfInterestList is missing")
			return
		}
		for _, uEPresenceInAreaOfInterestItem := range uEPresenceInAreaOfInterestList.List {
			uEPresence := uEPresenceInAreaOfInterestItem.UEPresence.Value
			referenceID := uEPresenceInAreaOfInterestItem.LocationReportingReferenceID.Value

			if locationReportingRequestType.AreaOfInterestList == nil {
				ran.Log.Warnln("AreaOfInterestList is missing")
				return
			}
			for _, AOIitem := range locationReportingRequestType.AreaOfInterestList.List {
				if referenceID == AOIitem.LocationReportingReferenceID.Value {
					ran.Log.Debugf("uEPresence[%d], presence AOI ReferenceID[%d]", uEPresence, referenceID)
				}
			}
		}

	case ngapType.EventTypePresentStopChangeOfServeCell:
		ranUe.Log.Debugln("to stop reporting at change of serving cell")
		ngap_message.SendLocationReportingControl(ranUe, nil, 0, locationReportingRequestType.EventType)
		// TODO: Clear location report

	case ngapType.EventTypePresentStopUePresenceInAreaOfInterest:
		ranUe.Log.Debugln("to stop reporting UE presence in the area of interest")
		if locationReportingRequestType.LocationReportingReferenceIDToBeCancelled == nil {
			ran.Log.Warnln("LocationReportingReferenceIDToBeCancelled is missing")
			return
		}
		ranUe.Log.Debugf("ReferenceID To Be Cancelled[%d]",
			locationReportingRequestType.LocationReportingReferenceIDToBeCancelled.Value)
		// TODO: Clear location report

	case ngapType.EventTypePresentCancelLocationReportingForTheUe:
		ranUe.Log.Debugln("to cancel location reporting for the UE")
		// TODO: Clear location report
	}
}

func HandleUERadioCapabilityInfoIndication(ran *context.AmfRan, message *ngapType.NGAPPDU) {
	var aMFUENGAPID *ngapType.AMFUENGAPID
	var rANUENGAPID *ngapType.RANUENGAPID

	var uERadioCapability *ngapType.UERadioCapability
	var uERadioCapabilityForPaging *ngapType.UERadioCapabilityForPaging

	if message == nil {
		ran.Log.Errorln("NGAP Message is nil")
		return
	}
	initiatingMessage := message.InitiatingMessage
	if initiatingMessage == nil {
		ran.Log.Errorln("InitiatingMessage is nil")
		return
	}
	uERadioCapabilityInfoIndication := initiatingMessage.Value.UERadioCapabilityInfoIndication
	if uERadioCapabilityInfoIndication == nil {
		ran.Log.Errorln("UERadioCapabilityInfoIndication is nil")
		return
	}

	ran.Log.Infoln("handle UE Radio Capability Info Indication")

	for i := 0; i < len(uERadioCapabilityInfoIndication.ProtocolIEs.List); i++ {
		ie := uERadioCapabilityInfoIndication.ProtocolIEs.List[i]
		switch ie.Id.Value {
		case ngapType.ProtocolIEIDAMFUENGAPID:
			aMFUENGAPID = ie.Value.AMFUENGAPID
			ran.Log.Debugln("decode IE AmfUeNgapID")
			if aMFUENGAPID == nil {
				ran.Log.Errorln("AmfUeNgapID is nil")
				return
			}
		case ngapType.ProtocolIEIDRANUENGAPID:
			rANUENGAPID = ie.Value.RANUENGAPID
			ran.Log.Debugln("decode IE RanUeNgapID")
			if rANUENGAPID == nil {
				ran.Log.Errorln("RanUeNgapID is nil")
				return
			}
		case ngapType.ProtocolIEIDUERadioCapability:
			uERadioCapability = ie.Value.UERadioCapability
			ran.Log.Debugln("decode IE UERadioCapability")
			if uERadioCapability == nil {
				ran.Log.Errorln("UERadioCapability is nil")
				return
			}
		case ngapType.ProtocolIEIDUERadioCapabilityForPaging:
			uERadioCapabilityForPaging = ie.Value.UERadioCapabilityForPaging
			ran.Log.Debugln("decode IE UERadioCapabilityForPaging")
			if uERadioCapabilityForPaging == nil {
				ran.Log.Errorln("UERadioCapabilityForPaging is nil")
				return
			}
		}
	}

	if rANUENGAPID == nil {
		ran.Log.Errorln("RANUENGAPID IE missing from UERadioCapabilityInfoIndication")
		return
	}

	ranUe := findRanUeByRanNgapID(ran, rANUENGAPID)
	if ranUe == nil {
		ran.Log.Errorf("No UE Context[RanUeNgapID: %d]", rANUENGAPID.Value)
		return
	}
	ran.Log.Debugf("RanUeNgapID[%d] AmfUeNgapID[%d]", ranUe.RanUeNgapId, ranUe.AmfUeNgapId)
	amfUe := ranUe.AmfUe

	if amfUe == nil {
		ranUe.Log.Errorln("amfUe is nil")
		return
	}
	if uERadioCapability != nil {
		amfUe.UeRadioCapability = hex.EncodeToString(uERadioCapability.Value)
	}
	if uERadioCapabilityForPaging != nil {
		amfUe.UeRadioCapabilityForPaging = &context.UERadioCapabilityForPaging{}
		if uERadioCapabilityForPaging.UERadioCapabilityForPagingOfNR != nil {
			amfUe.UeRadioCapabilityForPaging.NR = hex.EncodeToString(
				uERadioCapabilityForPaging.UERadioCapabilityForPagingOfNR.Value)
		}
		if uERadioCapabilityForPaging.UERadioCapabilityForPagingOfEUTRA != nil {
			amfUe.UeRadioCapabilityForPaging.EUTRA = hex.EncodeToString(
				uERadioCapabilityForPaging.UERadioCapabilityForPagingOfEUTRA.Value)
		}
	}

	// TS 38.413 8.14.1.2/TS 23.502 4.2.8a step5/TS 23.501, clause 5.4.4.1.
	// send its most up to date UE Radio Capability information to the RAN in the N2 REQUEST message.
}

func HandleAMFconfigurationUpdateFailure(ran *context.AmfRan, message *ngapType.NGAPPDU) {
	var cause *ngapType.Cause
	var criticalityDiagnostics *ngapType.CriticalityDiagnostics
	if message == nil {
		ran.Log.Errorln("NGAP Message is nil")
		return
	}
	unsuccessfulOutcome := message.UnsuccessfulOutcome
	if unsuccessfulOutcome == nil {
		ran.Log.Errorln("Unsuccessful Message is nil")
		return
	}

	AMFconfigurationUpdateFailure := unsuccessfulOutcome.Value.AMFConfigurationUpdate
	if AMFconfigurationUpdateFailure == nil {
		ran.Log.Errorln("AMFConfigurationUpdateFailure is nil")
		return
	}

	ran.Log.Infoln("handle AMF Confioguration Update Failure")

	for _, ie := range AMFconfigurationUpdateFailure.ProtocolIEs.List {
		switch ie.Id.Value {
		case ngapType.ProtocolIEIDCause:
			cause = ie.Value.Cause
			ran.Log.Debugln("decode IE Cause")
			if cause == nil {
				ran.Log.Errorln("Cause is nil")
				return
			}
		case ngapType.ProtocolIEIDCriticalityDiagnostics:
			criticalityDiagnostics = ie.Value.CriticalityDiagnostics
			ran.Log.Debugln("decode IE CriticalityDiagnostics")
		}
	}

	//	TODO: Time To Wait

	if criticalityDiagnostics != nil {
		printCriticalityDiagnostics(ran, criticalityDiagnostics)
	}
}

func HandleAMFconfigurationUpdateAcknowledge(ran *context.AmfRan, message *ngapType.NGAPPDU) {
	var aMFTNLAssociationSetupList *ngapType.AMFTNLAssociationSetupList
	var criticalityDiagnostics *ngapType.CriticalityDiagnostics
	var aMFTNLAssociationFailedToSetupList *ngapType.TNLAssociationList
	if message == nil {
		ran.Log.Errorln("NGAP Message is nil")
		return
	}
	successfulOutcome := message.SuccessfulOutcome
	if successfulOutcome == nil {
		ran.Log.Errorln("SuccessfulOutcome is nil")
		return
	}
	aMFConfigurationUpdateAcknowledge := successfulOutcome.Value.AMFConfigurationUpdate
	if aMFConfigurationUpdateAcknowledge == nil {
		ran.Log.Errorln("AMFConfigurationUpdateAcknowledge is nil")
		return
	}

	ran.Log.Infoln("handle AMF Configuration Update Acknowledge")

	for i := 0; i < len(aMFConfigurationUpdateAcknowledge.ProtocolIEs.List); i++ {
		ie := aMFConfigurationUpdateAcknowledge.ProtocolIEs.List[i]
		switch ie.Id.Value {
		case ngapType.ProtocolIEIDAMFTNLAssociationSetupList:
			aMFTNLAssociationSetupList = ie.Value.AMFTNLAssociationSetupList
			ran.Log.Debugln("decode IE AMFTNLAssociationSetupList")
			if aMFTNLAssociationSetupList == nil {
				ran.Log.Errorln("AMFTNLAssociationSetupList is nil")
				return
			}
		case ngapType.ProtocolIEIDCriticalityDiagnostics:
			criticalityDiagnostics = ie.Value.CriticalityDiagnostics
			ran.Log.Debugln("decode IE Criticality Diagnostics")

		case ngapType.ProtocolIEIDAMFTNLAssociationFailedToSetupList:
			aMFTNLAssociationFailedToSetupList = ie.Value.AMFTNLAssociationFailedToSetupList
			ran.Log.Debugln("decode IE AMFTNLAssociationFailedToSetupList")
			if aMFTNLAssociationFailedToSetupList == nil {
				ran.Log.Errorln("AMFTNLAssociationFailedToSetupList is nil")
				return
			}
		}
	}

	if criticalityDiagnostics != nil {
		printCriticalityDiagnostics(ran, criticalityDiagnostics)
	}
}

func HandleErrorIndication(ran *context.AmfRan, message *ngapType.NGAPPDU) {
	var aMFUENGAPID *ngapType.AMFUENGAPID
	var rANUENGAPID *ngapType.RANUENGAPID
	var cause *ngapType.Cause
	var criticalityDiagnostics *ngapType.CriticalityDiagnostics

	if message == nil {
		ran.Log.Errorln("NGAP Message is nil")
		return
	}
	initiatingMessage := message.InitiatingMessage
	if initiatingMessage == nil {
		ran.Log.Errorln("InitiatingMessage is nil")
		return
	}
	errorIndication := initiatingMessage.Value.ErrorIndication
	if errorIndication == nil {
		ran.Log.Errorln("ErrorIndication is nil")
		return
	}

	for _, ie := range errorIndication.ProtocolIEs.List {
		switch ie.Id.Value {
		case ngapType.ProtocolIEIDAMFUENGAPID:
			aMFUENGAPID = ie.Value.AMFUENGAPID
			ran.Log.Debugln("decode IE AmfUeNgapID")
			if aMFUENGAPID == nil {
				ran.Log.Errorln("AmfUeNgapID is nil")
			}
		case ngapType.ProtocolIEIDRANUENGAPID:
			rANUENGAPID = ie.Value.RANUENGAPID
			ran.Log.Debugln("decode IE RanUeNgapID")
			if rANUENGAPID == nil {
				ran.Log.Errorln("RanUeNgapID is nil")
			}
		case ngapType.ProtocolIEIDCause:
			cause = ie.Value.Cause
			ran.Log.Debugln("decode IE Cause")
		case ngapType.ProtocolIEIDCriticalityDiagnostics:
			criticalityDiagnostics = ie.Value.CriticalityDiagnostics
			ran.Log.Debugln("decode IE CriticalityDiagnostics")
		}
	}

	if cause == nil && criticalityDiagnostics == nil {
		ran.Log.Errorln("[ErrorIndication] both Cause IE and CriticalityDiagnostics IE are nil, should have at least one")
		return
	}

	if cause != nil {
		printAndGetCause(ran, cause)
	}

	if criticalityDiagnostics != nil {
		printCriticalityDiagnostics(ran, criticalityDiagnostics)
	}

	recoverPendingMessageAfterStaleUeNgapID(ran, aMFUENGAPID, rANUENGAPID, cause)

	// TODO: handle the remaining causes and criticalityDiagnostics
}

// causeIsUnknownUeNgapID reports whether the gNB is saying it does not recognise the UE
// this message was about -- as opposed to any of the many other things an error
// indication can carry, none of which mean the UE context is stale.
func causeIsUnknownUeNgapID(cause *ngapType.Cause) bool {
	if cause == nil || cause.Present != ngapType.CausePresentRadioNetwork || cause.RadioNetwork == nil {
		return false
	}

	switch cause.RadioNetwork.Value {
	case ngapType.CauseRadioNetworkPresentUnknownLocalUENGAPID,
		ngapType.CauseRadioNetworkPresentInconsistentRemoteUENGAPID:
		return true
	default:
		return false
	}
}

// recoverPendingMessageAfterStaleUeNgapID pages a UE whose gNB has just said it does not
// know the UE-NGAP-ID the AMF addressed it by.
//
// This is the only notice the AMF gets. The procedure that chose to send over N2 rather
// than page did so because this UE looked connected, the write to the gNB succeeded, and
// it answered its caller N1N2_TRANSFER_INITIATED -- so nothing upstream is waiting, and
// nothing will retry. Meanwhile the message the SMF handed over is still held here, and
// the UE stays unreachable until it happens to come back on its own; observed once as
// PDUSessionResourceSetupRequest followed by this indication, with the UE recovering 35 s
// later by its own service request.
//
// No lock on this side could have prevented it: the AMF's view was self-consistent, and
// it was the peer that had released the UE. Repairing the outcome is the remedy, not
// trying to win a race that is not ours to win.
func recoverPendingMessageAfterStaleUeNgapID(
	ran *context.AmfRan,
	amfUeNgapID *ngapType.AMFUENGAPID,
	ranUeNgapID *ngapType.RANUENGAPID,
	cause *ngapType.Cause,
) {
	if !causeIsUnknownUeNgapID(cause) {
		return
	}

	ranUe := findRanUeByAmfNgapID(ran, amfUeNgapID)
	if ranUe == nil {
		ranUe = findRanUeByRanNgapID(ran, ranUeNgapID)
	}

	if ranUe == nil {
		// Both sides agree the UE is not here, which is the one case where there is
		// nothing to repair.
		ran.Log.Infoln("error indication reports an unknown UE-NGAP-ID that this AMF does not hold either")
		return
	}

	// Capture before removing: Remove clears the link in both directions.
	amfUe := ranUe.GetAmfUe()

	// Remove first. The choice between sending over N2 and paging is made by asking
	// whether this UE has a live connection, and that has to stop answering yes for a
	// gNB that just said it does not know the UE -- otherwise the next transfer repeats
	// this failure, and the paging below would be built for a UE that still looks
	// connected.
	//
	// The AMF-assigned id is unique across this AMF, not within one gNB, so the lookup
	// above can land on a UE belonging to a different gNB -- one a path switch has just
	// moved away from this one, say. Removing that one and paging its subscriber on the
	// word of an unrelated peer is worse than doing nothing, so the UE is removed only
	// while this gNB still serves it, checked in the same step as the removal.
	if !ranUe.RemoveFromRan(ran) {
		ran.Log.Warnln("error indication names a UE-NGAP-ID held for a different gNB, or one already released; ignoring it")
		return
	}

	if amfUe == nil {
		ran.Log.Infoln("released a stale UE context the gNB no longer knows; it carried no UE")
		return
	}

	// On the UE's event channel, where its messages take the pending message and stop T3513. An
	// ERROR INDICATION is not dispatched there: FetchRanUeContext looks up no UE for it.
	anType := ran.AccessType()
	amfUe.RunSerialized(func() {
		restoreSentSetup(amfUe, ranUe, anType)
		pageForPendingMessage(amfUe, anType)
	})
}

// restoreSentSetup makes the setup that was sent on ranUe, a connection the gNB does not know, and
// that the gNB has not answered, pending again for amfUe, unless another message is. If the UE has
// connected again nothing pages it, and its session may have been set up since, so the sender is told
// instead. It must be called on the UE's event channel.
func restoreSentSetup(amfUe *context.AmfUe, ranUe *context.RanUe, anType models.AccessType) {
	sent := ranUe.SentPendingSetup
	ranUe.SentPendingSetup = nil
	if sent == nil || amfUe.N1N2Message != nil {
		return
	}
	amfUe.N1N2Message = sent
	if amfUe.HasLiveRanConnection(anType) &&
		callback.SendN1N2TransferFailureNotification(amfUe, models.N1N2MESSAGETRANSFERCAUSE_FAILURE_CAUSE_UNSPECIFIED) {
		amfUe.N1N2Message = nil
	}
}

// pageForPendingMessage pages amfUe for the message it still holds, if any, once the connection
// that message was sent on turned out to be stale. It must be called on the UE's event channel.
func pageForPendingMessage(amfUe *context.AmfUe, anType models.AccessType) {
	// A message with a FailureCause is not to be delivered to the UE any more.
	if amfUe.N1N2Message == nil || amfUe.N1N2Message.FailureCause != "" {
		amfUe.GmmLog.Infoln("released a stale UE context the gNB no longer knows; nothing was pending for it")
		return
	}

	if amfUe.HasLiveRanConnection(anType) {
		amfUe.GmmLog.Infoln("released a stale UE context; the UE has connected again, so it is not paged")
		return
	}

	if onGoing := amfUe.GetOnGoing(anType); onGoing.Procedure == context.OnGoingProcedurePaging {
		amfUe.GmmLog.Infoln("released a stale UE context; a paging procedure is already running for it")
		return
	}

	amfUe.SetOnGoing(anType, &context.OnGoingProcedureWithPrio{
		Procedure: context.OnGoingProcedurePaging,
	})

	pkg, err := ngap_message.BuildPaging(amfUe, nil, anType == models.ACCESSTYPE_NON_3_GPP_ACCESS)
	if err != nil {
		amfUe.GmmLog.Errorf("build paging after a stale UE-NGAP-ID failed: %v", err)
		// Paging was never sent, so no T3513 will fire to clear the transient state set
		// above; reset it so the UE is not left in an OnGoingProcedurePaging conflict.
		// The message is kept until its sender has been told, as when T3513 runs out.
		if callback.SendN1N2TransferFailureNotification(amfUe, models.N1N2MESSAGETRANSFERCAUSE_UE_NOT_RESPONDING) {
			amfUe.N1N2Message = nil
		}
		amfUe.SetOnGoing(anType, &context.OnGoingProcedureWithPrio{
			Procedure: context.OnGoingProcedureNothing,
		})

		return
	}

	amfUe.GmmLog.Infoln("gNB does not know this UE; released the stale context and paging for the pending message")
	ngap_message.SendPaging(amfUe, pkg)
}

func HandleCellTrafficTrace(ran *context.AmfRan, message *ngapType.NGAPPDU) {
	var aMFUENGAPID *ngapType.AMFUENGAPID
	var rANUENGAPID *ngapType.RANUENGAPID
	var nGRANTraceID *ngapType.NGRANTraceID
	var nGRANCGI *ngapType.NGRANCGI
	var traceCollectionEntityIPAddress *ngapType.TransportLayerAddress

	var ranUe *context.RanUe

	var iesCriticalityDiagnostics ngapType.CriticalityDiagnosticsIEList

	if message == nil {
		ran.Log.Errorln("NGAP Message is nil")
		return
	}
	initiatingMessage := message.InitiatingMessage // ignore
	if initiatingMessage == nil {
		ran.Log.Errorln("InitiatingMessage is nil")
		return
	}
	cellTrafficTrace := initiatingMessage.Value.CellTrafficTrace
	if cellTrafficTrace == nil {
		ran.Log.Errorln("CellTrafficTrace is nil")
		return
	}

	ran.Log.Infoln("handle Cell Traffic Trace")

	for _, ie := range cellTrafficTrace.ProtocolIEs.List {
		switch ie.Id.Value {
		case ngapType.ProtocolIEIDAMFUENGAPID: // reject
			aMFUENGAPID = ie.Value.AMFUENGAPID
			ran.Log.Debugln("decode IE AmfUeNgapID")
		case ngapType.ProtocolIEIDRANUENGAPID: // reject
			rANUENGAPID = ie.Value.RANUENGAPID
			ran.Log.Debugln("decode IE RanUeNgapID")

		case ngapType.ProtocolIEIDNGRANTraceID: // ignore
			nGRANTraceID = ie.Value.NGRANTraceID
			ran.Log.Debugln("decode IE NGRANTraceID")
		case ngapType.ProtocolIEIDNGRANCGI: // ignore
			nGRANCGI = ie.Value.NGRANCGI
			ran.Log.Debugln("decode IE NGRANCGI")
		case ngapType.ProtocolIEIDTraceCollectionEntityIPAddress: // ignore
			traceCollectionEntityIPAddress = ie.Value.TraceCollectionEntityIPAddress
			ran.Log.Debugln("decode IE TraceCollectionEntityIPAddress")
		}
	}
	if aMFUENGAPID == nil {
		ran.Log.Errorln("AmfUeNgapID is nil")
		item := buildCriticalityDiagnosticsIEItem(ngapType.ProtocolIEIDAMFUENGAPID)
		iesCriticalityDiagnostics.List = append(iesCriticalityDiagnostics.List, item)
	}
	if rANUENGAPID == nil {
		ran.Log.Errorln("RanUeNgapID is nil")
		item := buildCriticalityDiagnosticsIEItem(ngapType.ProtocolIEIDRANUENGAPID)
		iesCriticalityDiagnostics.List = append(iesCriticalityDiagnostics.List, item)
	}

	if len(iesCriticalityDiagnostics.List) > 0 {
		procedureCode := ngapType.ProcedureCodeCellTrafficTrace
		triggeringMessage := ngapType.TriggeringMessagePresentInitiatingMessage
		procedureCriticality := ngapType.CriticalityPresentIgnore
		criticalityDiagnostics := buildCriticalityDiagnostics(&procedureCode, &triggeringMessage, &procedureCriticality,
			&iesCriticalityDiagnostics)
		ngap_message.SendErrorIndication(ran, nil, nil, nil, &criticalityDiagnostics)
		return
	}

	if aMFUENGAPID != nil {
		ranUe = context.AMF_Self().RanUeFindByAmfUeNgapID(aMFUENGAPID.Value)
		if ranUe == nil {
			ran.Log.Errorf("No UE Context[AmfUeNgapID: %d]", aMFUENGAPID.Value)
			cause := ngapType.Cause{
				Present: ngapType.CausePresentRadioNetwork,
				RadioNetwork: &ngapType.CauseRadioNetwork{
					Value: ngapType.CauseRadioNetworkPresentUnknownLocalUENGAPID,
				},
			}
			ngap_message.SendErrorIndication(ran, nil, nil, &cause, nil)
			return
		}
	}

	ranUe.SetRan(ran)
	ran.Log.Debugf("UE: AmfUeNgapID[%d], RanUeNgapID[%d]", ranUe.AmfUeNgapId, ranUe.RanUeNgapId)

	if nGRANTraceID == nil || nGRANCGI == nil || traceCollectionEntityIPAddress == nil {
		ran.Log.Errorln("CellTrafficTrace missing NGRANTraceID, NGRANCGI, or TraceCollectionEntityIPAddress IE")
		return
	}
	if len(nGRANTraceID.Value) != 8 {
		ran.Log.Errorf("CellTrafficTrace NGRANTraceID has unexpected length (%d bytes, want 8)", len(nGRANTraceID.Value))
		return
	}

	ranUe.Trsr = hex.EncodeToString(nGRANTraceID.Value[6:])

	ranUe.Log.Debugf("TRSR[%s]", ranUe.Trsr)

	switch nGRANCGI.Present {
	case ngapType.NGRANCGIPresentNRCGI:
		plmnID, err := ngapconv.PlmnIdToModels(nGRANCGI.NRCGI.PLMNIdentity)
		if err != nil {
			ranUe.Log.Errorf("decode NRCGI PLMN failed: %+v", err)
			break
		}
		cellID := ngapConvert.BitStringToHex(&nGRANCGI.NRCGI.NRCellIdentity.Value)
		ranUe.Log.Debugf("NRCGI[plmn: %s, cellID: %s]", plmnID, cellID)
	case ngapType.NGRANCGIPresentEUTRACGI:
		plmnID, err := ngapconv.PlmnIdToModels(nGRANCGI.EUTRACGI.PLMNIdentity)
		if err != nil {
			ranUe.Log.Errorf("decode EUTRACGI PLMN failed: %+v", err)
			break
		}
		cellID := ngapConvert.BitStringToHex(&nGRANCGI.EUTRACGI.EUTRACellIdentity.Value)
		ranUe.Log.Debugf("EUTRACGI[plmn: %s, cellID: %s]", plmnID, cellID)
	}

	tceIpv4, tceIpv6 := ngapConvert.IPAddressToString(*traceCollectionEntityIPAddress)
	if tceIpv4 != "" {
		ranUe.Log.Debugf("TCE IP Address[v4: %s]", tceIpv4)
	}
	if tceIpv6 != "" {
		ranUe.Log.Debugf("TCE IP Address[v6: %s]", tceIpv6)
	}

	// TODO: TS 32.422 4.2.2.10
	// When AMF receives this new NG signalling message containing the Trace Recording Session Reference (TRSR)
	// and Trace Reference (TR), the AMF shall look up the SUPI/IMEI(SV) of the given call from its database and
	// shall send the SUPI/IMEI(SV) numbers together with the Trace Recording Session Reference and Trace Reference
	// to the Trace Collection Entity.
}

func printAndGetCause(ran *context.AmfRan, cause *ngapType.Cause) (present int, value aper.Enumerated) {
	if cause == nil {
		ran.Log.Errorln("Cause is nil")
		return 0, 0
	}
	present = cause.Present
	switch cause.Present {
	case ngapType.CausePresentRadioNetwork:
		if cause.RadioNetwork == nil {
			ran.Log.Errorln("Cause RadioNetwork is nil")
			return present, 0
		}
		ran.Log.Warnf("Cause RadioNetwork[%d]", cause.RadioNetwork.Value)
		value = cause.RadioNetwork.Value
	case ngapType.CausePresentTransport:
		if cause.Transport == nil {
			ran.Log.Errorln("Cause Transport is nil")
			return present, 0
		}
		ran.Log.Warnf("Cause Transport[%d]", cause.Transport.Value)
		value = cause.Transport.Value
	case ngapType.CausePresentProtocol:
		if cause.Protocol == nil {
			ran.Log.Errorln("Cause Protocol is nil")
			return present, 0
		}
		ran.Log.Warnf("Cause Protocol[%d]", cause.Protocol.Value)
		value = cause.Protocol.Value
	case ngapType.CausePresentNas:
		if cause.Nas == nil {
			ran.Log.Errorln("Cause Nas is nil")
			return present, 0
		}
		ran.Log.Warnf("Cause Nas[%d]", cause.Nas.Value)
		value = cause.Nas.Value
	case ngapType.CausePresentMisc:
		if cause.Misc == nil {
			ran.Log.Errorln("Cause Misc is nil")
			return present, 0
		}
		ran.Log.Warnf("Cause Misc[%d]", cause.Misc.Value)
		value = cause.Misc.Value
	default:
		ran.Log.Errorf("Invalid Cause group[%d]", cause.Present)
	}
	return present, value
}

func printCriticalityDiagnostics(ran *context.AmfRan, criticalityDiagnostics *ngapType.CriticalityDiagnostics) {
	ran.Log.Debugln("criticality Diagnostics")

	if criticalityDiagnostics.ProcedureCriticality != nil {
		switch criticalityDiagnostics.ProcedureCriticality.Value {
		case ngapType.CriticalityPresentReject:
			ran.Log.Debugln("procedure Criticality: Reject")
		case ngapType.CriticalityPresentIgnore:
			ran.Log.Debugln("procedure Criticality: Ignore")
		case ngapType.CriticalityPresentNotify:
			ran.Log.Debugln("procedure Criticality: Notify")
		}
	}

	if criticalityDiagnostics.IEsCriticalityDiagnostics != nil {
		for _, ieCriticalityDiagnostics := range criticalityDiagnostics.IEsCriticalityDiagnostics.List {
			ran.Log.Debugf("IE ID: %d", ieCriticalityDiagnostics.IEID.Value)

			switch ieCriticalityDiagnostics.IECriticality.Value {
			case ngapType.CriticalityPresentReject:
				ran.Log.Debugln("criticality Reject")
			case ngapType.CriticalityPresentNotify:
				ran.Log.Debugln("criticality Notify")
			}

			switch ieCriticalityDiagnostics.TypeOfError.Value {
			case ngapType.TypeOfErrorPresentNotUnderstood:
				ran.Log.Debugln("type of error: Not understood")
			case ngapType.TypeOfErrorPresentMissing:
				ran.Log.Debugln("type of error: Missing")
			}
		}
	}
}

func buildCriticalityDiagnostics(
	procedureCode *int64,
	triggeringMessage *aper.Enumerated,
	procedureCriticality *aper.Enumerated,
	iesCriticalityDiagnostics *ngapType.CriticalityDiagnosticsIEList) (
	criticalityDiagnostics ngapType.CriticalityDiagnostics,
) {
	if procedureCode != nil {
		criticalityDiagnostics.ProcedureCode = new(ngapType.ProcedureCode)
		criticalityDiagnostics.ProcedureCode.Value = *procedureCode
	}

	if triggeringMessage != nil {
		criticalityDiagnostics.TriggeringMessage = new(ngapType.TriggeringMessage)
		criticalityDiagnostics.TriggeringMessage.Value = *triggeringMessage
	}

	if procedureCriticality != nil {
		criticalityDiagnostics.ProcedureCriticality = new(ngapType.Criticality)
		criticalityDiagnostics.ProcedureCriticality.Value = *procedureCriticality
	}

	if iesCriticalityDiagnostics != nil {
		criticalityDiagnostics.IEsCriticalityDiagnostics = iesCriticalityDiagnostics
	}

	return criticalityDiagnostics
}

func buildCriticalityDiagnosticsIEItem(ieID int64) (
	item ngapType.CriticalityDiagnosticsIEItem,
) {
	item = ngapType.CriticalityDiagnosticsIEItem{
		IECriticality: ngapType.Criticality{
			Value: ngapType.CriticalityPresentReject,
		},
		IEID: ngapType.ProtocolIEID{
			Value: ieID,
		},
		TypeOfError: ngapType.TypeOfError{
			Value: ngapType.TypeOfErrorPresentMissing,
		},
	}

	return item
}
