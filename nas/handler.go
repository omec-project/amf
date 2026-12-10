// SPDX-FileCopyrightText: 2021 Open Networking Foundation <info@opennetworking.org>
// Copyright 2019 free5GC.org
//
// SPDX-License-Identifier: Apache-2.0
//

package nas

import (
	ctxt "context"
	"os"

	"github.com/omec-project/amf/context"
	"github.com/omec-project/amf/logger"
	"github.com/omec-project/amf/nas/nas_security"
	"github.com/omec-project/amf/protos/sdcoreAmfServer"
	"github.com/omec-project/ngap/v2/ngapType"
	"github.com/omec-project/openapi/v2/models"
)

func HandleNAS(ctx ctxt.Context, ue *context.RanUe, procedureCode int64, nasPdu []byte) {
	amfSelf := context.AMF_Self()

	if ue == nil {
		logger.NasLog.Errorln("RanUe is nil")
		return
	}

	if nasPdu == nil {
		ue.Log.Errorln("nasPdu is nil")
		return
	}

	// Read the association once and work from that pointer for the rest of the
	// function. Re-reading it is what makes this path fatal rather than merely wrong:
	// a release running on another goroutine clears it, and nothing here recovers from
	// a nil dereference.
	amfUe := ue.GetAmfUe()
	if amfUe == nil {
		amfUe = nas_security.FetchUeContextWithMobileIdentity(nasPdu)
		ue.SetAmfUe(amfUe)

		if amfUe == nil {
			amfUe = amfSelf.NewAmfUe("")
			ue.SetAmfUe(amfUe)
		} else {
			if amfSelf.EnableSctpLb && amfSelf.EnableDbStore {
				/* checking the guti-ue belongs to this amf instance */
				id, err := amfSelf.Drsm.FindOwnerInt32ID(amfUe.GetTmsi())
				if err != nil {
					logger.NasLog.Errorf("error checking guti-ue: %v", err)
				}
				if id != nil && id.PodName != os.Getenv("HOSTNAME") {
					rsp := &sdcoreAmfServer.AmfMessage{}
					rsp.VerboseMsg = "Redirecting Msg From AMF Pod !"
					rsp.Msgtype = sdcoreAmfServer.MsgType_REDIRECT_MSG
					rsp.AmfId = os.Getenv("HOSTNAME")
					/* TODO for this release setting pod ip to simplify logic in sctplb */
					rsp.RedirectId = id.PodIp
					rsp.GnbId = ue.Ran.GnbId
					rsp.Msg = ue.SctplbMsg
					amfUe.Remove()
					ue.Ran.Amf2RanMsgChan <- rsp
					return
				}
			}
		}

		ue.Log.Infoln("Antype from new RanUe:", ue.Ran.AccessType())
		// AnType is set in SetRanId function. This is called
		// when we handle NGSetup. In case of sctplb enabled,
		// we dont call this function when AMF restarts. So we
		// need to set the AnType from stored Information.
		// LearnAnType sets it only when NG Setup has not, under the lock it is read under.
		if amfSelf.EnableSctpLb {
			ue.Ran.LearnAnType(models.ACCESSTYPE__3_GPP_ACCESS)
		}
		amfUe.AttachRanUe(ue)

		eventChannel := amfUe.SetEventChannel(ctx)

		nasMsg := context.NasMsg{
			Context:       ctx,
			AnType:        ue.Ran.AccessType(),
			NasMsg:        nasPdu,
			ProcedureCode: procedureCode,
			Handler:       DispatchMsg,
		}
		if !eventChannel.SubmitMessage(nasMsg) {
			ue.Log.Debugln("UE removed; dropping its NAS message")
		}

		return
	}
	if amfSelf.EnableSctpLb {
		ue.Ran.LearnAnType(models.ACCESSTYPE__3_GPP_ACCESS)
	}

	// The NAS message of an Initial UE Message for a UE the AMF holds runs on the UE's event
	// channel, as one for a UE found by its NAS identity above does. Dispatch finds a UE named by
	// its 5G-S-TMSI and queues the whole Initial UE Message there, so its NAS message is handled
	// here, where it is. One HandleInitialUEMessage found only itself -- the UE was restored or
	// registered after Dispatch looked for it -- runs on a goroutine of its own, and handled
	// there the message would race the UE's other work: a Service Request activating a PDU
	// session's user plane while a path switch of the connection it replaced deactivates it. That
	// one is queued.
	if procedureCode == ngapType.ProcedureCodeInitialUEMessage && !context.RunsOnEventChannelOf(ctx, amfUe) {
		nasMsg := context.NasMsg{
			Context:       ctx,
			AnType:        ue.Ran.AccessType(),
			NasMsg:        nasPdu,
			ProcedureCode: procedureCode,
			Handler:       DispatchMsg,
		}
		if !amfUe.SetEventChannel(ctx).SubmitMessage(nasMsg) {
			ue.Log.Debugln("UE removed; dropping its NAS message")
		}
		return
	}

	msg, err := nas_security.Decode(amfUe, ue.Ran.AccessType(), nasPdu)
	if err != nil {
		amfUe.NASLog.Errorln(err)
		return
	}
	if err := Dispatch(ctx, amfUe, ue.Ran.AccessType(), procedureCode, msg); err != nil {
		amfUe.NASLog.Errorf("handle NAS Error: %v", err)
	}
}

func DispatchMsg(amfUe *context.AmfUe, transInfo context.NasMsg) {
	amfUe.NASLog.Infoln("handle Nas Message")
	msg, err := nas_security.Decode(amfUe, transInfo.AnType, transInfo.NasMsg)
	if err != nil {
		amfUe.NASLog.Errorln(err)
		return
	}

	if err := Dispatch(transInfo.Context, amfUe, transInfo.AnType, transInfo.ProcedureCode, msg); err != nil {
		amfUe.NASLog.Errorf("handle NAS Error: %v", err)
	}
}
