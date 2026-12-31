// SPDX-FileCopyrightText: 2022-present Intel Corporation
// SPDX-FileCopyrightText: 2021 Open Networking Foundation <info@opennetworking.org>
// Copyright 2019 free5GC.org
//
// SPDX-License-Identifier: Apache-2.0
//

package gmm

import (
	ctxt "context"
	"fmt"

	"github.com/omec-project/amf/context"
	gmm_message "github.com/omec-project/amf/gmm/message"
	"github.com/omec-project/amf/lawfulintercept"
	"github.com/omec-project/amf/logger"
	"github.com/omec-project/amf/util"
	"github.com/omec-project/nas/v2"
	"github.com/omec-project/nas/v2/nasMessage"
	"github.com/omec-project/nas/v2/security"
	"github.com/omec-project/openapi/v2/models"
	"github.com/omec-project/util/fsm"
)

func DeRegistered(ctx ctxt.Context, state *fsm.State, event fsm.EventType, args fsm.ArgsType) {
	switch event {
	case fsm.EntryEvent:
		amfUe := args[ArgAmfUe].(*context.AmfUe)
		accessType := args[ArgAccessType].(models.AccessType)
		amfUe.ClearRegistrationRequestData(accessType)
		amfUe.GmmLog.Debugln("EntryEvent at GMM State[DeRegistered]")
	case GmmMessageEvent:
		amfUe := args[ArgAmfUe].(*context.AmfUe)
		procedureCode := args[ArgProcedureCode].(int64)
		gmmMessage := args[ArgNASMessage].(*nas.GmmMessage)
		accessType := args[ArgAccessType].(models.AccessType)
		amfUe.GmmLog.Debugln("GmmMessageEvent at GMM State[DeRegistered]")
		switch gmmMessage.GetMessageType() {
		case nas.MsgTypeRegistrationRequest:
			if err := HandleRegistrationRequest(ctx, amfUe, accessType, procedureCode, gmmMessage.RegistrationRequest); err != nil {
				logger.GmmLog.Errorln(err)
			} else {
				if err := GmmFSM.SendEvent(ctx, state, StartAuthEvent, fsm.ArgsType{
					ArgAmfUe:         amfUe,
					ArgAccessType:    accessType,
					ArgProcedureCode: procedureCode,
				}); err != nil {
					logger.GmmLog.Errorln(err)
				}
			}
		case nas.MsgTypeServiceRequest:
			if err := HandleServiceRequest(ctx, amfUe, accessType, gmmMessage.ServiceRequest); err != nil {
				logger.GmmLog.Errorln(err)
			}
		default:
			amfUe.GmmLog.Errorf("state mismatch: receieve gmm message[message type 0x%0x] at %s state",
				gmmMessage.GetMessageType(), state.Current())
		}
	case NwInitiatedDeregistrationEvent:
		amfUe := args[ArgAmfUe].(*context.AmfUe)
		accessType := args[ArgAccessType].(models.AccessType)
		if err := NetworkInitiatedDeregistrationProcedure(ctx, amfUe, accessType); err != nil {
			logger.GmmLog.Errorln(err)
		}
	case StartAuthEvent:
		logger.GmmLog.Debugln(event)
		amfUe := args[ArgAmfUe].(*context.AmfUe)
		amfUe.SetRegisteredAtProcedureStart(args[ArgAccessType].(models.AccessType), false)
	case fsm.ExitEvent:
		logger.GmmLog.Debugln(event)
	default:
		logger.GmmLog.Errorf("Unknown event [%+v]", event)
	}
}

func Registered(ctx ctxt.Context, state *fsm.State, event fsm.EventType, args fsm.ArgsType) {
	switch event {
	case fsm.EntryEvent:
		// clear stored registration request data for this registration
		amfUe := args[ArgAmfUe].(*context.AmfUe)
		accessType := args[ArgAccessType].(models.AccessType)
		amfUe.ClearRegistrationRequestData(accessType)
		amfUe.GmmLog.Debugln("EntryEvent at GMM State[Registered]")
		// store context in DB. Registration procedure is complete.
		amfUe.PublishUeCtxtInfo(accessType)
		context.StoreContextInDB(amfUe)
	case GmmMessageEvent:
		amfUe := args[ArgAmfUe].(*context.AmfUe)
		procedureCode := args[ArgProcedureCode].(int64)
		gmmMessage := args[ArgNASMessage].(*nas.GmmMessage)
		accessType := args[ArgAccessType].(models.AccessType)
		amfUe.GmmLog.Debugln("GmmMessageEvent at GMM State[Registered]")
		switch gmmMessage.GetMessageType() {
		// Mobility Registration update / Periodic Registration update
		case nas.MsgTypeRegistrationRequest:
			if err := HandleRegistrationRequest(ctx, amfUe, accessType, procedureCode, gmmMessage.RegistrationRequest); err != nil {
				logger.GmmLog.Errorln(err)
			} else {
				if err := GmmFSM.SendEvent(ctx, state, StartAuthEvent, fsm.ArgsType{
					ArgAmfUe:         amfUe,
					ArgAccessType:    accessType,
					ArgProcedureCode: procedureCode,
				}); err != nil {
					logger.GmmLog.Errorln(err)
				}
			}
		case nas.MsgTypeULNASTransport:
			if err := HandleULNASTransport(ctx, amfUe, accessType, gmmMessage.ULNASTransport); err != nil {
				logger.GmmLog.Errorln(err)
			}
		case nas.MsgTypeConfigurationUpdateComplete:
			if err := HandleConfigurationUpdateComplete(amfUe, gmmMessage.ConfigurationUpdateComplete); err != nil {
				logger.GmmLog.Errorln(err)
			}
		case nas.MsgTypeServiceRequest:
			if err := HandleServiceRequest(ctx, amfUe, accessType, gmmMessage.ServiceRequest); err != nil {
				logger.GmmLog.Errorln(err)
			}
		case nas.MsgTypeNotificationResponse:
			if err := HandleNotificationResponse(amfUe, gmmMessage.NotificationResponse); err != nil {
				logger.GmmLog.Errorln(err)
			}
		case nas.MsgTypeDeregistrationRequestUEOriginatingDeregistration:
			if err := GmmFSM.SendEvent(ctx, state, InitDeregistrationEvent, fsm.ArgsType{
				ArgAmfUe:      amfUe,
				ArgAccessType: accessType,
				ArgNASMessage: gmmMessage,
			}); err != nil {
				logger.GmmLog.Errorln(err)
			}
		case nas.MsgTypeStatus5GMM:
			if err := HandleStatus5GMM(amfUe, accessType, gmmMessage.Status5GMM); err != nil {
				logger.GmmLog.Errorln(err)
			}
		default:
			amfUe.GmmLog.Errorf("state mismatch: receieve gmm message[message type 0x%0x] at %s state",
				gmmMessage.GetMessageType(), state.Current())
		}
	case StartAuthEvent:
		logger.GmmLog.Debugln(event)
		// The UE stays registered on this access while the procedure runs, and a procedure
		// that fails leaves it deregistered; see lawfulintercept.ReportAbortedRegistration.
		amfUe := args[ArgAmfUe].(*context.AmfUe)
		amfUe.SetRegisteredAtProcedureStart(args[ArgAccessType].(models.AccessType), true)
	case InitDeregistrationEvent:
		logger.GmmLog.Debugln(event)
	case NwInitiatedDeregistrationEvent:
		amfUe := args[ArgAmfUe].(*context.AmfUe)
		accessType := args[ArgAccessType].(models.AccessType)
		if err := NetworkInitiatedDeregistrationProcedure(ctx, amfUe, accessType); err != nil {
			logger.GmmLog.Errorln(err)
		}
	/*TODO */
	case SliceInfoAddEvent:
	case SliceInfoDeleteEvent:
	case fsm.ExitEvent:
		logger.GmmLog.Debugln(event)
	default:
		logger.GmmLog.Errorf("Unknown event [%+v]", event)
	}
}

func Authentication(ctx ctxt.Context, state *fsm.State, event fsm.EventType, args fsm.ArgsType) {
	var amfUe *context.AmfUe
	switch event {
	case fsm.EntryEvent:
		amfUe = args[ArgAmfUe].(*context.AmfUe)
		amfUe.GmmLog = amfUe.GmmLog.With(logger.FieldSuci, amfUe.Suci)
		amfUe.TxLog = amfUe.TxLog.With(logger.FieldSuci, amfUe.Suci)
		amfUe.GmmLog.Debugln("entryEvent at GMM State[Authentication]")
		amfUe.PublishUeCtxtInfo(args[ArgAccessType].(models.AccessType))
		fallthrough
	case AuthRestartEvent:
		amfUe = args[ArgAmfUe].(*context.AmfUe)
		accessType := args[ArgAccessType].(models.AccessType)
		amfUe.GmmLog.Debugln("authRestartEvent at GMM State[Authentication]")

		pass, err := AuthenticationProcedure(ctx, amfUe, accessType)
		if err != nil {
			if err := GmmFSM.SendEvent(ctx, state, AuthErrorEvent, fsm.ArgsType{
				ArgAmfUe:      amfUe,
				ArgAccessType: accessType,
			}); err != nil {
				logger.GmmLog.Errorln(err)
			}
			// AuthErrorEvent transitions straight to Deregistered, whose entry does not publish -- a
			// re-authentication with an already-resolved SUPI (Add already sent) needs the Del here.
			if amfUe.State[accessType].Current() == context.Deregistered {
				amfUe.PublishUeCtxtInfo(accessType)
			}
		}
		if pass {
			if err := GmmFSM.SendEvent(ctx, state, AuthSuccessEvent, fsm.ArgsType{
				ArgAmfUe:      amfUe,
				ArgAccessType: accessType,
			}); err != nil {
				logger.GmmLog.Errorln(err)
			}
		}
	case GmmMessageEvent:
		amfUe = args[ArgAmfUe].(*context.AmfUe)
		gmmMessage := args[ArgNASMessage].(*nas.GmmMessage)
		accessType := args[ArgAccessType].(models.AccessType)
		amfUe.GmmLog.Debugln("GmmMessageEvent at GMM State[Authentication]")

		switch gmmMessage.GetMessageType() {
		case nas.MsgTypeIdentityResponse:
			if err := HandleIdentityResponse(amfUe, gmmMessage.IdentityResponse); err != nil {
				logger.GmmLog.Errorln(err)
			}
			err := GmmFSM.SendEvent(ctx, state, AuthRestartEvent, fsm.ArgsType{ArgAmfUe: amfUe, ArgAccessType: accessType})
			if err != nil {
				logger.GmmLog.Errorln(err)
			}
		case nas.MsgTypeAuthenticationResponse:
			// HandleAuthenticationResponse already publishes the Add on first SUPI resolution and
			// drives the SecurityMode entry (which publishes its own Mod) on success; a trailing,
			// unconditional publish here would duplicate that Add if the transition failed and
			// state stayed Authentication with the SUPI now set. But on auth failure the FSM moves
			// to Deregistered, whose entry doesn't publish -- so a UE with an already-resolved SUPI
			// (e.g. re-authentication) needs the Del published here; the unresolved-SUPI guard in
			// PublishUeCtxtInfo suppresses a spurious Del for a UE that never got a SUPI.
			if err := HandleAuthenticationResponse(ctx, amfUe, accessType, gmmMessage.AuthenticationResponse); err != nil {
				logger.GmmLog.Errorln(err)
			}
			if amfUe.State[accessType].Current() == context.Deregistered {
				amfUe.PublishUeCtxtInfo(accessType)
			}
		case nas.MsgTypeAuthenticationFailure:
			if err := HandleAuthenticationFailure(ctx, amfUe, accessType, gmmMessage.AuthenticationFailure); err != nil {
				logger.GmmLog.Errorln(err)
			}
			// Some failure causes send AuthFailEvent straight to Deregistered, whose entry does not
			// publish -- a re-authentication with an already-resolved SUPI needs the Del here.
			if amfUe.State[accessType].Current() == context.Deregistered {
				amfUe.PublishUeCtxtInfo(accessType)
			}
		case nas.MsgTypeStatus5GMM:
			if err := HandleStatus5GMM(amfUe, accessType, gmmMessage.Status5GMM); err != nil {
				logger.GmmLog.Errorln(err)
			}
		default:
			logger.GmmLog.Errorf("UE state mismatch: receieve gmm message[message type 0x%0x] at %s state",
				gmmMessage.GetMessageType(), state.Current())
			// called SendEvent() to move to deregistered state if state mismatch occurs
			err := GmmFSM.SendEvent(ctx, state, AuthFailEvent, fsm.ArgsType{
				ArgAmfUe:      amfUe,
				ArgAccessType: accessType,
			})
			if err != nil {
				logger.GmmLog.Errorln(err)
			} else {
				amfUe.GmmLog.Info("state reset to Deregistered")
			}
		}
	case AuthSuccessEvent:
		logger.GmmLog.Debugln(event)
	case AuthFailEvent:
		logger.GmmLog.Debugln(event)
		logger.GmmLog.Warnln("reject authentication")
		// Lawful Interception IRI-POI: this event leaves the access Deregistered.
		reportAbortedRegistration(args[ArgAmfUe].(*context.AmfUe),
			args[ArgAccessType].(models.AccessType), false)
	case AuthErrorEvent:
		amfUe := args[ArgAmfUe].(*context.AmfUe)
		accessType := args[ArgAccessType].(models.AccessType)
		logger.GmmLog.Debugln(event)
		// Lawful Interception IRI-POI: this event leaves the access Deregistered.
		reportAbortedRegistration(amfUe, accessType, false)
		if err := HandleAuthenticationError(amfUe, accessType); err != nil {
			logger.GmmLog.Errorln(err)
		}
	case NwInitiatedDeregistrationEvent:
		amfUe := args[ArgAmfUe].(*context.AmfUe)
		accessType := args[ArgAccessType].(models.AccessType)
		if err := NetworkInitiatedDeregistrationProcedure(ctx, amfUe, accessType); err != nil {
			logger.GmmLog.Errorln(err)
		}
	case fsm.ExitEvent:
		// clear authentication related data at exit
		amfUe := args[ArgAmfUe].(*context.AmfUe)
		amfUe.GmmLog.Debugln(event)
		// However the procedure ended, its AUTHENTICATION REQUEST is no longer to be retransmitted:
		// T3560 runs only in 5GMM-COMMON-PROCEDURE-INITIATED (TS 24.501 table 10.2.2).
		amfUe.StopT3560(args[ArgAccessType].(models.AccessType))
		amfUe.AuthenticationCtx = nil
		amfUe.AuthFailureCauseSynchFailureTimes = 0
	default:
		logger.GmmLog.Errorf("Unknown event [%+v]", event)
	}
}

func SecurityMode(ctx ctxt.Context, state *fsm.State, event fsm.EventType, args fsm.ArgsType) {
	switch event {
	case fsm.EntryEvent:
		amfUe := args[ArgAmfUe].(*context.AmfUe)
		accessType := args[ArgAccessType].(models.AccessType)
		// set log information
		amfUe.NASLog = amfUe.NASLog.With(logger.FieldSupi, fmt.Sprintf("SUPI:%s", amfUe.GetSupi()))
		amfUe.TxLog = amfUe.TxLog.With(logger.FieldSupi, fmt.Sprintf("SUPI:%s", amfUe.GetSupi()))
		amfUe.GmmLog = amfUe.GmmLog.With(logger.FieldSupi, fmt.Sprintf("SUPI:%s", amfUe.GetSupi()))
		amfUe.ProducerLog = logger.ProducerLog.With(logger.FieldSupi, fmt.Sprintf("SUPI:%s", amfUe.GetSupi()))
		amfUe.PublishUeCtxtInfo(accessType)
		amfUe.GmmLog.Debugln("EntryEvent at GMM State[SecurityMode]")
		if amfUe.SecurityContextIsValid() {
			amfUe.GmmLog.Debugln("UE has a valid security context - skip security mode control procedure")
			if err := GmmFSM.SendEvent(ctx, state, SecurityModeSuccessEvent, fsm.ArgsType{
				ArgAmfUe:      amfUe,
				ArgAccessType: accessType,
				ArgNASMessage: amfUe.RegistrationRequest,
			}); err != nil {
				logger.GmmLog.Errorln(err)
			}
		} else {
			eapSuccess := args[ArgEAPSuccess].(bool)
			eapMessage := args[ArgEAPMessage].(string)
			// Select enc/int algorithm based on ue security capability & amf's policy,
			amfSelf := context.AMF_Self()
			amfUe.SelectSecurityAlg(amfSelf.SecurityAlgorithm.IntegrityOrder, amfSelf.SecurityAlgorithm.CipheringOrder)
			// Generate KnasEnc, KnasInt
			amfUe.DerivateAlgKey()
			if amfUe.CipheringAlg == security.AlgCiphering128NEA0 && amfUe.IntegrityAlg == security.AlgIntegrity128NIA0 {
				err := GmmFSM.SendEvent(ctx, state, SecuritySkipEvent, fsm.ArgsType{
					ArgAmfUe:      amfUe,
					ArgAccessType: accessType,
					ArgNASMessage: amfUe.RegistrationRequest,
				})
				if err != nil {
					logger.GmmLog.Errorln(err)
				}
			} else {
				gmm_message.SendSecurityModeCommand(amfUe.GetRanUe(accessType), accessType, eapSuccess, eapMessage)
			}
		}
	case GmmMessageEvent:
		amfUe := args[ArgAmfUe].(*context.AmfUe)
		procedureCode := args[ArgProcedureCode].(int64)
		gmmMessage := args[ArgNASMessage].(*nas.GmmMessage)
		accessType := args[ArgAccessType].(models.AccessType)
		amfUe.GmmLog.Debugln("GmmMessageEvent to GMM State[SecurityMode]")
		switch gmmMessage.GetMessageType() {
		case nas.MsgTypeSecurityModeComplete:
			if err := HandleSecurityModeComplete(ctx, amfUe, accessType, procedureCode, gmmMessage.SecurityModeComplete); err != nil {
				logger.GmmLog.Errorln(err)
			}
		case nas.MsgTypeSecurityModeReject:
			if err := HandleSecurityModeReject(amfUe, accessType, gmmMessage.SecurityModeReject); err != nil {
				logger.GmmLog.Errorln(err)
			}
			err := GmmFSM.SendEvent(ctx, state, SecurityModeFailEvent, fsm.ArgsType{
				ArgAmfUe:      amfUe,
				ArgAccessType: accessType,
			})
			if err != nil {
				logger.GmmLog.Errorln(err)
			}
		case nas.MsgTypeRegistrationRequest:
			// Sending AbortEvent to ongoing procedure
			err := GmmFSM.SendEvent(ctx, state, SecurityModeAbortEvent, fsm.ArgsType{
				ArgAmfUe:      amfUe,
				ArgAccessType: accessType,
			})
			if err != nil {
				logger.GmmLog.Errorln(err)
			}

			err = GmmFSM.SendEvent(ctx, state, GmmMessageEvent, fsm.ArgsType{
				ArgAmfUe:         amfUe,
				ArgAccessType:    accessType,
				ArgNASMessage:    gmmMessage,
				ArgProcedureCode: procedureCode,
			})
			if err != nil {
				logger.GmmLog.Errorln(err)
			}

		case nas.MsgTypeStatus5GMM:
			if err := HandleStatus5GMM(amfUe, accessType, gmmMessage.Status5GMM); err != nil {
				logger.GmmLog.Errorln(err)
			}
		default:
			amfUe.GmmLog.Errorf("state mismatch: receieve gmm message[message type 0x%0x] at %s state",
				gmmMessage.GetMessageType(), state.Current())
			// called SendEvent() to move to deregistered state if state mismatch occurs
			err := GmmFSM.SendEvent(ctx, state, SecurityModeFailEvent, fsm.ArgsType{
				ArgAmfUe:      amfUe,
				ArgAccessType: accessType,
			})
			if err != nil {
				logger.GmmLog.Errorln(err)
			} else {
				amfUe.GmmLog.Info("state reset to Deregistered")
			}
		}
	case SecurityModeAbortEvent:
		logger.GmmLog.Debugln(event)
		amfUe := args[ArgAmfUe].(*context.AmfUe)
		accessType := args[ArgAccessType].(models.AccessType)
		// stopping security mode command timer
		amfUe.SecurityContextAvailable = false
		amfUe.StopT3560(accessType)
		// Lawful Interception IRI-POI: this event leaves the access Deregistered.
		reportAbortedRegistration(amfUe, accessType, false)
		// SecurityModeAbortEvent always transitions SecurityMode -> Deregistered (see gmm/init.go), and
		// Deregistered's own EntryEvent never publishes; without this, the Add published on SUPI
		// resolution never gets a matching Del.
		amfUe.State[accessType].Set(context.Deregistered)
		amfUe.PublishUeCtxtInfo(accessType)
	case NwInitiatedDeregistrationEvent:
		logger.GmmLog.Debugln(event)
		amfUe := args[ArgAmfUe].(*context.AmfUe)
		accessType := args[ArgAccessType].(models.AccessType)
		amfUe.StopT3560(accessType)
		if err := NetworkInitiatedDeregistrationProcedure(ctx, amfUe, accessType); err != nil {
			logger.GmmLog.Errorln(err)
		}
	case SecurityModeSuccessEvent:
		logger.GmmLog.Debugln(event)
	case SecurityModeFailEvent:
		logger.GmmLog.Debugln(event)
		amfUe := args[ArgAmfUe].(*context.AmfUe)
		accessType := args[ArgAccessType].(models.AccessType)
		// Lawful Interception IRI-POI: this event leaves the access Deregistered.
		reportAbortedRegistration(amfUe, accessType, false)
		// SecurityModeFailEvent always transitions SecurityMode -> Deregistered (see gmm/init.go), and
		// Deregistered's own EntryEvent never publishes; without this, the Add published on SUPI
		// resolution never gets a matching Del.
		amfUe.State[accessType].Set(context.Deregistered)
		amfUe.PublishUeCtxtInfo(accessType)
	case fsm.ExitEvent:
		logger.GmmLog.Debugln(event)
		// As at the exit from Authentication, for the SECURITY MODE COMMAND.
		amfUe := args[ArgAmfUe].(*context.AmfUe)
		amfUe.StopT3560(args[ArgAccessType].(models.AccessType))
	default:
		logger.GmmLog.Errorf("unknown event [%+v]", event)
	}
}

func ContextSetup(ctx ctxt.Context, state *fsm.State, event fsm.EventType, args fsm.ArgsType) {
	switch event {
	case fsm.EntryEvent:
		amfUe, ok := args[ArgAmfUe].(*context.AmfUe)
		if !ok {
			logger.GmmLog.Errorln("invalid type assertion for ArgAmfUe")
			return
		}
		gmmMessage := args[ArgNASMessage]
		accessType, ok := args[ArgAccessType].(models.AccessType)
		if !ok {
			logger.GmmLog.Errorln("invalid type assertion for ArgAccessType")
			return
		}
		amfUe.GmmLog.Debugln("EntryEvent at GMM State[ContextSetup]")
		amfUe.PublishUeCtxtInfo(accessType)
		switch message := gmmMessage.(type) {
		case *nasMessage.RegistrationRequest:
			amfUe.RegistrationRequest = message
			switch amfUe.GetRegistrationType5GS() {
			case nasMessage.RegistrationType5GSInitialRegistration:
				if err := HandleInitialRegistration(ctx, amfUe, accessType); err != nil {
					logger.GmmLog.Errorln(err)
				}
			case nasMessage.RegistrationType5GSMobilityRegistrationUpdating:
				fallthrough
			case nasMessage.RegistrationType5GSPeriodicRegistrationUpdating:
				if err := HandleMobilityAndPeriodicRegistrationUpdating(ctx, amfUe, accessType); err != nil {
					logger.GmmLog.Errorln(err)
				}
			}
		case *nasMessage.ServiceRequest:
			if err := HandleServiceRequest(ctx, amfUe, accessType, message); err != nil {
				logger.GmmLog.Errorln(err)
			}
		default:
			logger.GmmLog.Errorf("UE state mismatch: receieve wrong gmm message")
		}
	case GmmMessageEvent:
		amfUe, ok := args[ArgAmfUe].(*context.AmfUe)
		if !ok {
			logger.GmmLog.Errorln("invalid type assertion for ArgAmfUe")
			return
		}
		gmmMessage, ok := args[ArgNASMessage].(*nas.GmmMessage)
		if !ok {
			logger.GmmLog.Errorln("invalid type assertion for ArgNASMessage")
			return
		}
		accessType, ok := args[ArgAccessType].(models.AccessType)
		if !ok {
			logger.GmmLog.Errorln("invalid type assertion for ArgAccessType")
			return
		}
		amfUe.GmmLog.Debugln("GmmMessageEvent at GMM State[ContextSetup]")
		switch gmmMessage.GetMessageType() {
		case nas.MsgTypeIdentityResponse:
			if err := HandleIdentityResponse(amfUe, gmmMessage.IdentityResponse); err != nil {
				logger.GmmLog.Errorln(err)
			}
			switch amfUe.GetRegistrationType5GS() {
			case nasMessage.RegistrationType5GSInitialRegistration:
				if err := HandleInitialRegistration(ctx, amfUe, accessType); err != nil {
					logger.GmmLog.Errorln(err)
					err = GmmFSM.SendEvent(ctx, state, ContextSetupFailEvent, fsm.ArgsType{
						ArgAmfUe:      amfUe,
						ArgAccessType: accessType,
					})
					if err != nil {
						logger.GmmLog.Errorln(err)
					}
				}
			case nasMessage.RegistrationType5GSMobilityRegistrationUpdating:
				fallthrough
			case nasMessage.RegistrationType5GSPeriodicRegistrationUpdating:
				if err := HandleMobilityAndPeriodicRegistrationUpdating(ctx, amfUe, accessType); err != nil {
					logger.GmmLog.Errorln(err)
					err = GmmFSM.SendEvent(ctx, state, ContextSetupFailEvent, fsm.ArgsType{
						ArgAmfUe:      amfUe,
						ArgAccessType: accessType,
					})
					if err != nil {
						logger.GmmLog.Errorln(err)
					}
				}
			}
		case nas.MsgTypeRegistrationComplete:
			if err := HandleRegistrationComplete(ctx, amfUe, accessType, gmmMessage.RegistrationComplete); err != nil {
				logger.GmmLog.Errorln(err)
			}
		case nas.MsgTypeStatus5GMM:
			if err := HandleStatus5GMM(amfUe, accessType, gmmMessage.Status5GMM); err != nil {
				logger.GmmLog.Errorln(err)
			}
		default:
			amfUe.GmmLog.Errorf("state mismatch: receieve gmm message[message type 0x%0x] at %s state",
				gmmMessage.GetMessageType(), state.Current())
			msgType := gmmMessage.GetMessageType()
			if msgType == nas.MsgTypeRegistrationRequest {
				// called SendEvent() to move to deregistered state if state mismatch occurs
				err := GmmFSM.SendEvent(ctx, state, ContextSetupFailEvent, fsm.ArgsType{
					ArgAmfUe:      amfUe,
					ArgAccessType: accessType,
				})
				if err != nil {
					logger.GmmLog.Errorln(err)
				} else {
					amfUe.GmmLog.Info("state reset to Deregistered")
				}
			}
		}
	case ContextSetupSuccessEvent:
		logger.GmmLog.Debugln(event)
	case NwInitiatedDeregistrationEvent:
		logger.GmmLog.Debugln(event)
		amfUe, ok := args[ArgAmfUe].(*context.AmfUe)
		if !ok {
			logger.GmmLog.Errorln("invalid type assertion for ArgAmfUe")
			return
		}
		accessType, ok := args[ArgAccessType].(models.AccessType)
		if !ok {
			logger.GmmLog.Errorln("invalid type assertion for ArgAccessType")
			return
		}
		// As at ContextSetupFailEvent: only this access's T3550, and none runs if it is disabled.
		if amfUe.T3550 != nil && amfUe.T3550AccessType == accessType {
			amfUe.T3550.Stop()
			amfUe.T3550 = nil
		}
		amfUe.State[accessType].Set(context.Registered)
		if err := NetworkInitiatedDeregistrationProcedure(ctx, amfUe, accessType); err != nil {
			logger.GmmLog.Errorln(err)
		}
	case ContextSetupFailEvent:
		logger.GmmLog.Debugln(event)
		amfUe, ok := args[ArgAmfUe].(*context.AmfUe)
		if !ok {
			logger.GmmLog.Errorln("invalid type assertion for ArgAmfUe")
			return
		}
		accessType, ok := args[ArgAccessType].(models.AccessType)
		if !ok {
			logger.GmmLog.Errorln("invalid type assertion for ArgAccessType")
			return
		}
		// The procedure is over, and with it the REGISTRATION ACCEPT T3550 guards, if T3550 is
		// this access's: a registration on the other access may be waiting on it.
		if amfUe.T3550 != nil && amfUe.T3550AccessType == accessType {
			amfUe.T3550.Stop()
			amfUe.T3550 = nil
		}
		// Lawful Interception IRI-POI: this event leaves the access Deregistered.
		reportAbortedRegistration(amfUe, accessType, false)
		// ContextSetupFailEvent always transitions ContextSetup -> Deregistered (see gmm/init.go), and
		// Deregistered's own EntryEvent never publishes; without this, the Add published on SUPI
		// resolution never gets a matching Del.
		amfUe.State[accessType].Set(context.Deregistered)
		amfUe.PublishUeCtxtInfo(accessType)
	case fsm.ExitEvent:
		logger.GmmLog.Debugln(event)
	default:
		logger.GmmLog.Errorf("unknown event [%+v]", event)
	}
}

func DeregisteredInitiated(ctx ctxt.Context, state *fsm.State, event fsm.EventType, args fsm.ArgsType) {
	switch event {
	case fsm.EntryEvent:
		amfUe := args[ArgAmfUe].(*context.AmfUe)
		accessType := args[ArgAccessType].(models.AccessType)
		if args[ArgNASMessage] != nil {
			gmmMessage := args[ArgNASMessage].(*nas.GmmMessage)
			if gmmMessage != nil {
				amfUe.GmmLog.Debugln("EntryEvent at GMM State[DeregisteredInitiated]")
				if err := HandleDeregistrationRequest(ctx, amfUe, accessType,
					gmmMessage.DeregistrationRequestUEOriginatingDeregistration); err != nil {
					logger.GmmLog.Errorln(err)
				}
			}
		}
		amfUe.PublishUeCtxtInfo(accessType)
	case GmmMessageEvent:
		amfUe := args[ArgAmfUe].(*context.AmfUe)
		gmmMessage := args[ArgNASMessage].(*nas.GmmMessage)
		accessType := args[ArgAccessType].(models.AccessType)
		amfUe.GmmLog.Debugln("GmmMessageEvent at GMM State[DeregisteredInitiated]")
		switch gmmMessage.GetMessageType() {
		case nas.MsgTypeDeregistrationAcceptUETerminatedDeregistration:
			if err := HandleDeregistrationAccept(ctx, amfUe, accessType,
				gmmMessage.DeregistrationAcceptUETerminatedDeregistration); err != nil {
				logger.GmmLog.Errorln(err)
			}
		default:
			amfUe.GmmLog.Errorf("state mismatch: receieve gmm message[message type 0x%0x] at %s state",
				gmmMessage.GetMessageType(), state.Current())
			// Lawful Interception IRI-POI: the event below sets this access Deregistered, which
			// ends a network-initiated deregistration as an accept would, so it is reported as
			// HandleDeregistrationAccept reports it: before the state is written, and the binding
			// once it has been. A UE-originating deregistration reaches this state too, when it
			// named an access type HandleDeregistrationRequest does not act on, and that
			// handler reports nothing for it, since it deregisters no access; only
			// SendDeregistrationRequest sets the target access type that marks the network's.
			releasesBinding := false
			if amfUe.DeregistrationTargetAccessType != 0 {
				reportDeregistration(amfUe, true, lawfulintercept.AccessScope(accessType), nil)
				releasesBinding = deregisteringEveryAccess(amfUe, false, accessType)
				amfUe.DeregistrationTargetAccessType = 0
			}
			// called SendEvent() to move to deregistered state if state mismatch occurs
			err := GmmFSM.SendEvent(ctx, state, DeregistrationAcceptEvent, fsm.ArgsType{
				ArgAmfUe:      amfUe,
				ArgAccessType: accessType,
			})
			if err != nil {
				logger.GmmLog.Errorln(err)
			} else {
				amfUe.GmmLog.Info("state reset to Deregistered")
			}
			if releasesBinding {
				reportIdentifierDeassociation(amfUe, nil)
			}
		}
	case DeregistrationAcceptEvent:
		amfUe := args[ArgAmfUe].(*context.AmfUe)
		accessType := args[ArgAccessType].(models.AccessType)
		SetDeregisteredState(amfUe, util.AnTypeToNas(accessType))
		logger.GmmLog.Debugln(event)
	case fsm.ExitEvent:
		logger.GmmLog.Debugln(event)
	default:
		logger.GmmLog.Errorf("unknown event [%+v]", event)
	}
}

func SetDeregisteredState(amfUe *context.AmfUe, anType uint8) {
	amfUe.SubscriptionDataValid = false
	switch anType {
	case nasMessage.AccessType3GPP:
		amfUe.GmmLog.Warnln("UE accessType[3GPP] transfer to Deregistered state")
		amfUe.State[models.ACCESSTYPE__3_GPP_ACCESS].Set(context.Deregistered)
	case nasMessage.AccessTypeNon3GPP:
		amfUe.GmmLog.Warnln("UE accessType[Non3GPP] transfer to Deregistered state")
		amfUe.State[models.ACCESSTYPE_NON_3_GPP_ACCESS].Set(context.Deregistered)
	default:
		amfUe.GmmLog.Warnln("UE accessType[3GPP] transfer to Deregistered state")
		amfUe.State[models.ACCESSTYPE__3_GPP_ACCESS].Set(context.Deregistered)
		amfUe.GmmLog.Warnln("UE accessType[Non3GPP] transfer to Deregistered state")
		amfUe.State[models.ACCESSTYPE_NON_3_GPP_ACCESS].Set(context.Deregistered)
	}
}
