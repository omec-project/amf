// Copyright (C) 2022-2026 Intel Corporation
// SPDX-FileCopyrightText: 2021 Open Networking Foundation <info@opennetworking.org>
// Copyright 2019 free5GC.org
//
// SPDX-License-Identifier: Apache-2.0
//

package ngap

import (
	ctxt "context"
	"encoding/binary"
	"fmt"
	"net"
	"os"

	"github.com/ishidawataru/sctp"
	"github.com/omec-project/amf/context"
	"github.com/omec-project/amf/logger"
	"github.com/omec-project/amf/metrics"
	"github.com/omec-project/amf/msgtypes/ngapmsgtypes"
	"github.com/omec-project/amf/protos/sdcoreAmfServer"
	"github.com/omec-project/ngap/v2"
	"github.com/omec-project/ngap/v2/ngapType"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
)

var tracer = otel.Tracer("amf/ngap")

func DispatchLb(ctx ctxt.Context, sctplbMsg *sdcoreAmfServer.SctplbMessage, Amf2RanMsgChan chan *sdcoreAmfServer.AmfMessage) {
	if sctplbMsg == nil {
		logger.NgapLog.Errorln("dispatchLb received nil SCTP LB message")
		return
	}

	logger.NgapLog.Infof("dispatchLb GnbId:%v GnbIp: %v %T", sctplbMsg.GnbId, sctplbMsg.GnbIpAddr, Amf2RanMsgChan)
	var ran *context.AmfRan
	amfSelf := context.AMF_Self()

	if sctplbMsg.GnbId != "" {
		var ok bool
		ran, ok = amfSelf.AmfRanFindByGnbId(sctplbMsg.GnbId)
		if !ok {
			logger.NgapLog.Infof("create a new NG connection for: %s", sctplbMsg.GnbId)
			ran = amfSelf.NewAmfRanId(sctplbMsg.GnbId)
			ran.Amf2RanMsgChan = Amf2RanMsgChan
			logger.NgapLog.Infof("dispatchLb, Create new Amf RAN", sctplbMsg.GnbId)
		}
	} else if sctplbMsg.GnbIpAddr != "" {
		logger.NgapLog.Infoln("GnbIpAddress received but no GnbId")
		ran = context.NewAmfRanDefault()
		ran.SupportedTAList = context.NewSupportedTAIList()
		ran.Amf2RanMsgChan = Amf2RanMsgChan
		ran.Log = logger.NgapLog.With(logger.FieldRanAddr, sctplbMsg.GnbIpAddr)
		ran.GnbIp = sctplbMsg.GnbIpAddr
		logger.NgapLog.Infoln("dispatchLb, Create new Amf RAN with GnbIpAddress", sctplbMsg.GnbIpAddr)
	}

	if ran == nil {
		logger.NgapLog.Errorln("dispatchLb could not resolve or create RAN context")
		return
	}

	if len(sctplbMsg.Msg) == 0 {
		logger.NgapLog.Infof("dispatchLb, Message of size 0 - ", sctplbMsg.GnbId)
		ran.Log.Infoln("RAN close the connection")
		ran.Remove()
		return
	}

	pdu, err := ngap.Decoder(sctplbMsg.Msg)
	if err != nil {
		ran.Log.Errorf("NGAP decode error: %+v", err)
		logger.NgapLog.Infoln("dispatchLb, decode Messgae error", sctplbMsg.GnbId)
		return
	}

	metrics.SetNgapLastMessage()

	ranUe, ngapId := FetchRanUeContext(ran, pdu)
	if ngapId != nil {
		//ranUe.Log.Debugln("RanUe RanNgapId AmfNgapId: ", ranUe.RanUeNgapId, ranUe.AmfUeNgapId)
		/* checking whether same AMF instance can handle this message */
		/* redirect it to correct owner if required */
		if amfSelf.EnableDbStore {
			id, err := amfSelf.Drsm.FindOwnerInt32ID(int32(ngapId.Value))
			if id == nil || err != nil {
				ran.Log.Warnf("dispatchLb, Couldn't find owner for amfUeNgapid: %v", ngapId.Value)
			} else if id.PodName != os.Getenv("HOSTNAME") {
				rsp := &sdcoreAmfServer.AmfMessage{}
				rsp.VerboseMsg = "Redirect Msg From AMF Pod !"
				rsp.Msgtype = sdcoreAmfServer.MsgType_REDIRECT_MSG
				rsp.AmfId = os.Getenv("HOSTNAME")
				/* TODO set only pod name, for this release setting pod ip to simplify logic in sctplb */
				logger.NgapLog.Infof("dispatchLb, amfNgapId: %v is not for this amf instance, redirect to amf instance: %v %v", ngapId.Value, id.PodName, id.PodIp)
				rsp.RedirectId = id.PodIp
				rsp.GnbId = ran.GnbId
				rsp.Msg = make([]byte, len(sctplbMsg.Msg))
				copy(rsp.Msg, sctplbMsg.Msg)
				ran.Amf2RanMsgChan = Amf2RanMsgChan
				ran.Amf2RanMsgChan <- rsp
				if amfUe := ranUe.GetAmfUe(); amfUe != nil {
					amfUe.Remove()
				}
				if ranUe != nil {
					if err := ranUe.Remove(); err != nil {
						ran.Log.Errorf("could not remove ranUe: %v", err)
					}
				}
				return
			} else {
				ran.Log.Debugf("DispatchLb, amfNgapId: %v for this amf instance", ngapId.Value)
			}
		}
	}

	/* uecontext is found, submit the message to transaction queue*/
	if amfUe := ranUe.GetAmfUe(); amfUe != nil {
		eventChannel := amfUe.SetEventChannel(ctx)
		// amfUe.TxLog.Infoln("Uecontext found. queuing ngap message to uechannel")
		ngapMsg := context.NgapMsg{
			Ran:       ran,
			NgapMsg:   pdu,
			SctplbMsg: sctplbMsg,
			Handler:   NgapMsgHandler,
		}

		if !eventChannel.SubmitMessage(ngapMsg) {
			ran.Log.Debugln("UE removed; dropping its NGAP message")
		}
	} else {
		go DispatchNgapMsg(ctx, ran, pdu, sctplbMsg)
	}
}

func Dispatch(conn net.Conn, msg []byte) {
	if conn == nil {
		logger.NgapLog.Errorln("dispatch received nil connection")
		return
	}

	var ran *context.AmfRan
	amfSelf := context.AMF_Self()

	ctx := ctxt.Background()

	ran, ok := amfSelf.AmfRanFindByConn(conn)
	if !ok {
		if len(msg) == 0 {
			// No existing RAN context for this connection: either the connection
			// closed before any NGAP message arrived, or an SCTP notification
			// already triggered ran.Remove(). Skip creating a transient context.
			logger.NgapLog.Debugf("RAN context not found for closing connection[addr: %+v], nothing to remove",
				conn.RemoteAddr())
			return
		}
		logger.NgapLog.Infof("Create a new NG connection for: %+v", conn.RemoteAddr())
		ran = amfSelf.NewAmfRan(conn)
	}

	if len(msg) == 0 {
		ran.Log.Infoln("RAN close the connection")
		ran.Remove()
		return
	}

	// The caller reuses its read buffer, and the aper decoder returns fixed-size octet strings
	// (PLMN, TAC, 5G-TMSI) as sub-slices of the bytes it parses. Today those bytes are already a
	// copy, because IE values are open types whose contents the decoder copies out, but that is
	// the decoder's detail, so decode from a private copy rather than depend on it.
	pdu, err := ngap.Decoder(append([]byte(nil), msg...))
	if err != nil {
		ran.Log.Errorf("NGAP decode error: %+v", err)
		return
	}

	metrics.SetNgapLastMessage()

	ranUe, _ := FetchRanUeContext(ran, pdu)

	/* uecontext is found, submit the message to transaction queue*/
	// One read of the association, used throughout. This runs on the connection's only
	// reader goroutine, which has no recover(), so a re-read that lands after a release
	// clears the pointer ends the process for every UE on every gNB, not just this one.
	if amfUe := ranUe.GetAmfUe(); amfUe != nil {
		eventChannel := amfUe.SetEventChannel(ctx)
		amfUe.TxLog.Infoln("Uecontext found. queuing ngap message to uechannel")
		ngapMsg := context.NgapMsg{
			Ran:       ran,
			NgapMsg:   pdu,
			SctplbMsg: nil,
			Handler:   NgapMsgHandler,
		}
		// One locked read of the RanUe's RAN. A RanUe restored from the datastore with no RAN has
		// none; the message is still queued, so that a Path Switch Request for it from the node it
		// moved to reaches its handler.
		// The GnbIds are read under the lock NG Setup writes them under (GetGnbId).
		switch servingRan, gnbID := ranUe.ServingRan(), ran.GetGnbId(); {
		case servingRan == nil:
			amfUe.TxLog.Infof("UE has no serving RAN; message from RAN gNB id:%s", gnbID)
		case servingRan.GetGnbId() == gnbID:
			amfUe.TxLog.Infoln("gnbid match")
			adoptConnIfNotLive(servingRan, ran, conn)
		default:
			amfUe.TxLog.Infoln("gnbid differ")
			amfUe.TxLog.Infof("In case of Xn handover source RAN gNB id:%s, target RAN gNB id:%s",
				servingRan.GetGnbId(), gnbID)
		}
		if !eventChannel.SubmitMessage(ngapMsg) {
			ran.Log.Debugln("UE removed; dropping its NGAP message")
		}
	} else {
		go DispatchNgapMsg(ctx, ran, pdu, nil)
	}
}

// adoptConnIfNotLive gives servingRan, the RAN a UE is on, the connection conn of sender, a RAN
// with the same GnbId, unless servingRan is the live RAN of a connection of its own. The copy of a
// RAN that a UE context restored from the datastore holds has no connection, or keeps one that has
// since closed, and the UE is unreachable until it takes the one its node uses now. A live RAN
// keeps its own: the GnbId is only what the sender claimed at NG Setup, and replacing the
// connection would send the downlink of every UE on servingRan to the sender.
func adoptConnIfNotLive(servingRan, sender *context.AmfRan, conn net.Conn) {
	if servingRan == sender {
		return
	}
	if live, ok := context.AMF_Self().AmfRanFindByConn(servingRan.Conn); ok && live == servingRan {
		sender.Log.Warnf("message for a UE served by another live NG connection with the same RAN gNB id:%s; "+
			"that connection is kept", servingRan.GetGnbId())
		return
	}
	servingRan.Conn = conn
}

// NgapMsgHandler handles, on ue's event channel, an NGAP message Dispatch or DispatchLb queued
// there, with a context that says so (context.OnEventChannelOf).
func NgapMsgHandler(ue *context.AmfUe, msg context.NgapMsg) {
	DispatchNgapMsg(context.OnEventChannelOf(ctxt.Background(), ue), msg.Ran, msg.NgapMsg, msg.SctplbMsg)
}

func DispatchNgapMsg(ctx ctxt.Context, ran *context.AmfRan, pdu *ngapType.NGAPPDU, sctplbMsg *sdcoreAmfServer.SctplbMessage) {
	if ran == nil {
		logger.NgapLog.Errorln("DispatchNgapMsg called with nil RAN")
		return
	}

	if pdu == nil {
		ran.Log.Errorln("DispatchNgapMsg received nil NGAP PDU")
		return
	}

	var code int64
	switch pdu.Present {
	case ngapType.NGAPPDUPresentInitiatingMessage:
		if pdu.InitiatingMessage != nil {
			code = pdu.InitiatingMessage.ProcedureCode.Value
		}
	case ngapType.NGAPPDUPresentSuccessfulOutcome:
		if pdu.SuccessfulOutcome != nil {
			code = pdu.SuccessfulOutcome.ProcedureCode.Value
		}
	case ngapType.NGAPPDUPresentUnsuccessfulOutcome:
		if pdu.UnsuccessfulOutcome != nil {
			code = pdu.UnsuccessfulOutcome.ProcedureCode.Value
		}
	}
	procName := ngapType.ProcedureName(code)

	peer := "unknown"
	if ran.Conn != nil {
		if addr := ran.Conn.RemoteAddr(); addr != nil {
			peer = addr.String()
		}
	}

	if procName == "" {
		procName = fmt.Sprintf("UnknownProcedureCode_%d", code)
		logger.AppLog.Warnf("Encountered unknown NGAP procedure code: %d from RAN: %s", code, peer)
	}

	spanName := fmt.Sprintf("AMF NGAP %s", procName)
	ctx, span := tracer.Start(ctx, spanName,
		trace.WithAttributes(
			attribute.String("net.peer", peer),
			attribute.String("ngap.pdu_present", fmt.Sprintf("%d", pdu.Present)),
			attribute.String("ngap.procedureCode", procName),
		),
		trace.WithSpanKind(trace.SpanKindServer),
	)
	defer span.End()

	switch pdu.Present {
	case ngapType.NGAPPDUPresentInitiatingMessage:
		initiatingMessage := pdu.InitiatingMessage
		if initiatingMessage == nil {
			ran.Log.Errorln("Initiating Message is nil")
			return
		}

		metrics.IncrementNgapMsgStats(context.AMF_Self().NfId,
			ngapmsgtypes.NgapMsg[initiatingMessage.ProcedureCode.Value],
			"in",
			"",
			"")
		switch initiatingMessage.ProcedureCode.Value {
		case ngapType.ProcedureCodeNGSetup:
			HandleNGSetupRequest(ran, pdu)
		case ngapType.ProcedureCodeInitialUEMessage:
			HandleInitialUEMessage(ctx, ran, pdu, sctplbMsg)
		case ngapType.ProcedureCodeUplinkNASTransport:
			HandleUplinkNasTransport(ctx, ran, pdu)
		case ngapType.ProcedureCodeNGReset:
			HandleNGReset(ran, pdu)
		case ngapType.ProcedureCodeHandoverCancel:
			HandleHandoverCancel(ctx, ran, pdu)
		case ngapType.ProcedureCodeUEContextReleaseRequest:
			HandleUEContextReleaseRequest(ctx, ran, pdu)
		case ngapType.ProcedureCodeNASNonDeliveryIndication:
			HandleNasNonDeliveryIndication(ctx, ran, pdu)
		case ngapType.ProcedureCodeLocationReportingFailureIndication:
			HandleLocationReportingFailureIndication(ran, pdu)
		case ngapType.ProcedureCodeErrorIndication:
			HandleErrorIndication(ran, pdu)
		case ngapType.ProcedureCodeUERadioCapabilityInfoIndication:
			HandleUERadioCapabilityInfoIndication(ran, pdu)
		case ngapType.ProcedureCodeHandoverNotification:
			HandleHandoverNotify(ctx, ran, pdu)
		case ngapType.ProcedureCodeHandoverPreparation:
			HandleHandoverRequired(ctx, ran, pdu)
		case ngapType.ProcedureCodeRANConfigurationUpdate:
			HandleRanConfigurationUpdate(ran, pdu)
		case ngapType.ProcedureCodeRRCInactiveTransitionReport:
			HandleRRCInactiveTransitionReport(ran, pdu)
		case ngapType.ProcedureCodePDUSessionResourceNotify:
			HandlePDUSessionResourceNotify(ctx, ran, pdu)
		case ngapType.ProcedureCodePathSwitchRequest:
			HandlePathSwitchRequest(ctx, ran, pdu)
		case ngapType.ProcedureCodeLocationReport:
			HandleLocationReport(ran, pdu)
		case ngapType.ProcedureCodeUplinkUEAssociatedNRPPaTransport:
			HandleUplinkUEAssociatedNRPPATransport(ran, pdu)
		case ngapType.ProcedureCodeUplinkRANConfigurationTransfer:
			HandleUplinkRanConfigurationTransfer(ran, pdu)
		case ngapType.ProcedureCodePDUSessionResourceModifyIndication:
			HandlePDUSessionResourceModifyIndication(ctx, ran, pdu)
		case ngapType.ProcedureCodeCellTrafficTrace:
			HandleCellTrafficTrace(ran, pdu)
		case ngapType.ProcedureCodeUplinkRANStatusTransfer:
			HandleUplinkRanStatusTransfer(ran, pdu)
		case ngapType.ProcedureCodeUplinkNonUEAssociatedNRPPaTransport:
			HandleUplinkNonUEAssociatedNRPPATransport(ran, pdu)
		default:
			ran.Log.Warnf("Not implemented(choice: %d, procedureCode: %d)", pdu.Present, initiatingMessage.ProcedureCode.Value)
		}
	case ngapType.NGAPPDUPresentSuccessfulOutcome:
		successfulOutcome := pdu.SuccessfulOutcome
		if successfulOutcome == nil {
			ran.Log.Errorln("successful Outcome is nil")
			return
		}
		metrics.IncrementNgapMsgStats(context.AMF_Self().NfId,
			ngapmsgtypes.NgapMsg[successfulOutcome.ProcedureCode.Value],
			"in",
			"",
			"")
		switch successfulOutcome.ProcedureCode.Value {
		case ngapType.ProcedureCodeNGReset:
			HandleNGResetAcknowledge(ran, pdu)
		case ngapType.ProcedureCodeUEContextRelease:
			HandleUEContextReleaseComplete(ctx, ran, pdu)
		case ngapType.ProcedureCodePDUSessionResourceRelease:
			HandlePDUSessionResourceReleaseResponse(ctx, ran, pdu)
		case ngapType.ProcedureCodeUERadioCapabilityCheck:
			HandleUERadioCapabilityCheckResponse(ran, pdu)
		case ngapType.ProcedureCodeAMFConfigurationUpdate:
			HandleAMFconfigurationUpdateAcknowledge(ran, pdu)
		case ngapType.ProcedureCodeInitialContextSetup:
			HandleInitialContextSetupResponse(ctx, ran, pdu)
		case ngapType.ProcedureCodeUEContextModification:
			HandleUEContextModificationResponse(ran, pdu)
		case ngapType.ProcedureCodePDUSessionResourceSetup:
			HandlePDUSessionResourceSetupResponse(ctx, ran, pdu)
		case ngapType.ProcedureCodePDUSessionResourceModify:
			HandlePDUSessionResourceModifyResponse(ctx, ran, pdu)
		case ngapType.ProcedureCodeHandoverResourceAllocation:
			HandleHandoverRequestAcknowledge(ctx, ran, pdu)
		default:
			ran.Log.Warnf("Not implemented(choice: %d, procedureCode: %d)", pdu.Present, successfulOutcome.ProcedureCode.Value)
		}
	case ngapType.NGAPPDUPresentUnsuccessfulOutcome:
		unsuccessfulOutcome := pdu.UnsuccessfulOutcome
		if unsuccessfulOutcome == nil {
			ran.Log.Errorln("unsuccessful Outcome is nil")
			return
		}
		metrics.IncrementNgapMsgStats(context.AMF_Self().NfId,
			ngapmsgtypes.NgapMsg[unsuccessfulOutcome.ProcedureCode.Value],
			"in",
			"",
			"")
		switch unsuccessfulOutcome.ProcedureCode.Value {
		case ngapType.ProcedureCodeAMFConfigurationUpdate:
			HandleAMFconfigurationUpdateFailure(ran, pdu)
		case ngapType.ProcedureCodeInitialContextSetup:
			HandleInitialContextSetupFailure(ctx, ran, pdu)
		case ngapType.ProcedureCodeUEContextModification:
			HandleUEContextModificationFailure(ran, pdu)
		case ngapType.ProcedureCodeHandoverResourceAllocation:
			HandleHandoverFailure(ctx, ran, pdu)
		default:
			ran.Log.Warnf("Not implemented(choice: %d, procedureCode: %d)", pdu.Present, unsuccessfulOutcome.ProcedureCode.Value)
		}
	}
}

func HandleSCTPNotification(conn net.Conn, notificationData []byte) {
	if conn == nil {
		logger.NgapLog.Infof("handle global SCTP notification")
		handleGlobalSCTPNotification(notificationData)
		return
	}

	amfSelf := context.AMF_Self()
	logger.NgapLog.Infof("handle SCTP Notification[addr: %+v]", conn.RemoteAddr())

	ran, ok := amfSelf.AmfRanFindByConn(conn)
	if !ok {
		logger.NgapLog.Warnf("RAN context has been removed[addr: %+v]", conn.RemoteAddr())
		return
	}

	// Clean up stale connections in AmfRanPool
	amfSelf.AmfRanPool.Range(func(key, value any) bool {
		amfRan := value.(*context.AmfRan)
		if amfRan.Conn == nil {
			amfRan.Remove()
			ran.Log.Infoln("removed RAN with nil connection from AmfRan pool")
		}
		return true
	})

	// NotificationHeader = Type (2 bytes) + Flags (2 bytes) + Length (4 bytes) = 8 bytes
	if len(notificationData) < 8 {
		ran.Log.Warnf("notification data too short: %d bytes", len(notificationData))
		return
	}

	// Parse notification header using LittleEndian (host byte order)
	notificationType := sctp.SCTPNotificationType(binary.LittleEndian.Uint16(notificationData[0:2]))
	notificationFlags := binary.LittleEndian.Uint16(notificationData[2:4])
	notificationLength := binary.LittleEndian.Uint32(notificationData[4:8])

	ran.Log.Debugf("processing notification - Type: %d, Flags: %d, Length: %d",
		notificationType, notificationFlags, notificationLength)

	// Validate notification length matches actual data
	if uint32(len(notificationData)) < notificationLength {
		ran.Log.Warnf("notification data length mismatch: got %d bytes, expected %d",
			len(notificationData), notificationLength)
		return
	}

	switch notificationType {
	case sctp.SCTP_ASSOC_CHANGE:
		ran.Log.Infoln("SCTP_ASSOC_CHANGE notification")
		// SCTP Association Change Notification Structure:
		// notificationData = Type (2 bytes) + Flags (2 bytes) + Length (4 bytes) +
		// State (2 bytes) + Error (2 bytes) + outboundStreams (2 bytes) +
		// InboundStreams (2 bytes) + AssocID (4 bytes) = 20 bytes
		if len(notificationData) < 20 {
			ran.Log.Warnf("SCTP_ASSOC_CHANGE notification data too short: got %d bytes, need minimum 20",
				len(notificationData))
			return
		}
		state := sctp.SCTPState(binary.LittleEndian.Uint16(notificationData[8:10]))
		errorSctp := binary.LittleEndian.Uint16(notificationData[10:12])
		outboundStreams := binary.LittleEndian.Uint16(notificationData[12:14])
		inboundStreams := binary.LittleEndian.Uint16(notificationData[14:16])
		assocID := binary.LittleEndian.Uint32(notificationData[16:20])

		ran.Log.Debugf("association change - State: %v, Error: %d, Out: %d, In: %d, AssocID: %d",
			state, errorSctp, outboundStreams, inboundStreams, assocID)

		switch state {
		case sctp.SCTP_COMM_LOST:
			ran.Log.Infoln("SCTP state is SCTP_COMM_LOST, close the connection")
			ran.Remove()
		case sctp.SCTP_SHUTDOWN_COMP:
			ran.Log.Infoln("SCTP state is SCTP_SHUTDOWN_COMP, close the connection")
			ran.Remove()
		case sctp.SCTP_COMM_UP:
			ran.Log.Infoln("SCTP association is up")
		case sctp.SCTP_RESTART:
			ran.Log.Infoln("SCTP association restarted")
		default:
			ran.Log.Warnf("SCTP state[%d] is not handled", state)
		}

	case sctp.SCTP_SHUTDOWN_EVENT:
		ran.Log.Infoln("SCTP_SHUTDOWN_EVENT notification, close the connection")
		ran.Remove()

	case sctp.SCTP_PEER_ADDR_CHANGE:
		ran.Log.Infoln("SCTP_PEER_ADDR_CHANGE notification")

	case sctp.SCTP_REMOTE_ERROR:
		ran.Log.Warnln("SCTP_REMOTE_ERROR notification - peer reported error")

	case sctp.SCTP_SEND_FAILED:
		ran.Log.Warnln("SCTP_SEND_FAILED notification - message delivery failed")

	default:
		ran.Log.Warnf("unhandled notification type: %d", notificationType)
	}
}

func handleGlobalSCTPNotification(notificationHeader []byte) {
	// notificationHeader = Type (2 bytes) + Flags (2 bytes) + Length (4 bytes) = 8 bytes
	if len(notificationHeader) < 8 {
		logger.NgapLog.Warnf("global notification data too short: %d bytes", len(notificationHeader))
		return
	}

	notificationType := sctp.SCTPNotificationType(binary.LittleEndian.Uint16(notificationHeader[0:2]))
	logger.NgapLog.Debugf("handling global SCTP notification of type: %d", notificationType)

	switch notificationType {
	case sctp.SCTP_SHUTDOWN_EVENT:
		logger.NgapLog.Warnln("global SCTP_SHUTDOWN_EVENT notification - listener shutting down")

	case sctp.SCTP_ASSOC_CHANGE:
		logger.NgapLog.Infoln("global SCTP_ASSOC_CHANGE notification")

	default:
		logger.NgapLog.Debugf("global notification type: %d", notificationType)
	}
}

func HandleSCTPNotificationLb(gnbId string) {
	logger.NgapLog.Infof("Handle SCTP Notification[GnbId: %+v]", gnbId)

	amfSelf := context.AMF_Self()
	ran, ok := amfSelf.AmfRanFindByGnbId(gnbId)
	if !ok {
		logger.NgapLog.Warnf("RAN context has been removed[gnbId: %+v]", gnbId)
		return
	}

	// Removing Stale Connections in AmfRanPool
	amfSelf.AmfRanPool.Range(func(key, value any) bool {
		amfRan := value.(*context.AmfRan)

		if amfRan.GnbId == gnbId {
			amfRan.Remove()
			ran.Log.Infoln("removed stale entry in AmfRan pool")
		}
		return true
	})

	ran.Log.Infoln("SCTP state is SCTP_SHUTDOWN_COMP, close the connection")
	ran.Remove()
}
