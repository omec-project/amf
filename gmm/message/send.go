// SPDX-FileCopyrightText: 2021 Open Networking Foundation <info@opennetworking.org>
// Copyright 2019 free5GC.org
//
// SPDX-License-Identifier: Apache-2.0
//

package message

import (
	"time"

	"github.com/omec-project/amf/context"
	"github.com/omec-project/amf/lawfulintercept"
	"github.com/omec-project/amf/logger"
	ngap_message "github.com/omec-project/amf/ngap/message"
	"github.com/omec-project/amf/producer/callback"
	"github.com/omec-project/nas/v2/nasMessage"
	"github.com/omec-project/nas/v2/nasType"
	"github.com/omec-project/ngap/v2/ngapType"
	"github.com/omec-project/openapi/v2/models"
)

// backOffTimerUint = 7 means backoffTimer is null
func SendDLNASTransport(ue *context.RanUe, anType models.AccessType, payloadContainerType uint8, nasPdu []byte,
	pduSessionId int32, cause uint8, backOffTimerUint *uint8, backOffTimer uint8,
) {
	sendDLNASTransportWithin(ue, anType, payloadContainerType, nasPdu, pduSessionId, cause,
		backOffTimerUint, backOffTimer, 0)
}

// SendPendingDLNASTransport is SendDLNASTransport for a pending N1 message, and reports whether it sent
// it. The message is kept and sent again if it did not, so it waits for room in the SCTP load balancer's queue only for
// RetryQueueTimeout.
func SendPendingDLNASTransport(ue *context.RanUe, anType models.AccessType, payloadContainerType uint8, nasPdu []byte,
	pduSessionId int32, cause uint8, backOffTimerUint *uint8, backOffTimer uint8,
) bool {
	return sendDLNASTransportWithin(ue, anType, payloadContainerType, nasPdu, pduSessionId, cause,
		backOffTimerUint, backOffTimer, ngap_message.RetryQueueTimeout)
}

func sendDLNASTransportWithin(ue *context.RanUe, anType models.AccessType, payloadContainerType uint8, nasPdu []byte,
	pduSessionId int32, cause uint8, backOffTimerUint *uint8, backOffTimer uint8, queueTimeout time.Duration,
) bool {
	if ue == nil {
		logger.GmmLog.Error("RanUe is nil")
		return false
	}
	amfUe := ue.GetAmfUe()
	if amfUe == nil {
		logger.GmmLog.Error("AmfUe is nil")
		return false
	}
	amfUe.GmmLog.Infoln("send DL NAS Transport")
	var causePtr *uint8
	if cause != 0 {
		causePtr = &cause
	}
	nasMsg, err := BuildDLNASTransport(amfUe, anType, payloadContainerType, nasPdu,
		uint8(pduSessionId), causePtr, backOffTimerUint, backOffTimer)
	if err != nil {
		amfUe.GmmLog.Error(err.Error())
		return false
	}
	return ngap_message.SendDownlinkNasTransportWithin(ue, nasMsg, nil, queueTimeout)
}

// noteUEPolicyCommand is the Lawful Interception hook, reached through a package variable
// so a test can observe which of this package's paths raise it. In production it is the
// same function.
var noteUEPolicyCommand = lawfulintercept.NoteUEPolicyCommand

// liReportRegistration is the Lawful Interception hook for a registration that completes
// without a REGISTRATION COMPLETE, reached through a package variable so a test can observe
// it. In production it is the same function.
var liReportRegistration = lawfulintercept.ReportRegistration

// liReportRegistrationReject and liReportDeregistration are the Lawful Interception hooks for a
// REGISTRATION REJECT and a T3522 abort, package variables so a test can observe the reject's
// arguments and a source test can name the abort's calls. In production they are those functions.
var (
	liReportRegistrationReject = lawfulintercept.ReportRegistrationReject
	liReportDeregistration     = lawfulintercept.ReportDeregistration
)

// retransmitWhile sends nasMsg to amfUe again on a timer's expiry, and logs it. It does so on the UE's
// event channel, where its messages stop and clear the timer, and only while current reports that the
// timer is still the one recorded: an expiry can be under way when the timer is stopped, and the
// message must not follow the procedure that sent it. Nor is it sent if the connection has been released
// or given to another UE context by then. That is checked as the send starts and not held through it, as
// for any other downlink message: a release waits for no send, which can block on the RAN's socket. The
// send waits only a bounded time for the load balancer, so that it does not hold up the UE's messages.
func retransmitWhile(amfUe *context.AmfUe, ue *context.RanUe, nasMsg []byte, current func() bool,
	format string, expireTimes int32,
) {
	amfUe.RunSerialized(func() {
		if !current() || ue.GetAmfUe() != amfUe {
			return
		}
		amfUe.GmmLog.Warnf(format, expireTimes)
		ngap_message.SendDownlinkNasTransportWithin(ue, nasMsg, nil, ngap_message.RetryQueueTimeout)
	})
}

// SendNotification must be called on the UE's event channel. T3565, which it starts, is stopped and
// cleared there, and its last expiry is handled there, so not before this has recorded the timer,
// however short it is.
func SendNotification(ue *context.RanUe, nasMsg []byte) {
	if ue == nil {
		logger.GmmLog.Errorln("RanUe is nil")
		return
	}
	amfUe := ue.GetAmfUe()
	if amfUe == nil {
		logger.GmmLog.Errorln("AmfUe is nil")
		return
	}
	amfUe.GmmLog.Infoln("send Notification")

	if context.AMF_Self().T3565Cfg.Enable {
		cfg := context.AMF_Self().T3565Cfg
		var t3565 *context.Timer
		t3565 = context.NewTimer(cfg.ExpireTime, cfg.MaxRetryTimes, func(expireTimes int32) {
			retransmitWhile(amfUe, ue, nasMsg, func() bool { return amfUe.T3565 == t3565 },
				"T3565 expires, retransmit Notification (retry: %d)", expireTimes)
		}, func() {
			amfUe.GmmLog.Warnf("T3565 Expires %d times, abort notification procedure", cfg.MaxRetryTimes)
			// Serialized with the UE's messages, which stop and clear T3565, and only while T3565 is
			// still this timer: one queued ahead of this may have answered the Notification, or
			// started another, whose message must not be reported as failed.
			amfUe.RunSerialized(func() {
				if amfUe.T3565 != t3565 {
					amfUe.GmmLog.Infoln("T3565 abort is stale (the timer was stopped or replaced); nothing to do")
					return
				}
				amfUe.T3565 = nil // clear the timer
				if amfUe.GetOnGoing(models.ACCESSTYPE__3_GPP_ACCESS).Procedure != context.OnGoingProcedureN2Handover {
					callback.SendN1N2TransferFailureNotification(amfUe, models.N1N2MESSAGETRANSFERCAUSE_UE_NOT_RESPONDING)
				}
			})
		})
		amfUe.T3565 = t3565
	}
}

func SendIdentityRequest(ue *context.RanUe, typeOfIdentity uint8) {
	if ue == nil {
		logger.GmmLog.Error("RanUe is nil")
		return
	}
	amfUe := ue.GetAmfUe()
	if amfUe == nil {
		logger.GmmLog.Error("AmfUe is nil")
		return
	}
	amfUe.GmmLog.Infoln("send Identity Request")

	nasMsg, err := BuildIdentityRequest(typeOfIdentity)
	if err != nil {
		amfUe.GmmLog.Errorln(err.Error())
		return
	}
	ngap_message.SendDownlinkNasTransport(ue, nasMsg, nil)
}

// SendAuthenticationRequest must be called on the UE's event channel, for T3560 as SendNotification
// for T3565.
func SendAuthenticationRequest(ue *context.RanUe) {
	if ue == nil {
		logger.GmmLog.Error("RanUe is nil")
		return
	}
	amfUe := ue.GetAmfUe()
	if amfUe == nil {
		logger.GmmLog.Error("AmfUe is nil")
		return
	}

	amfUe.GmmLog.Infoln("send Authentication Request")

	if amfUe.AuthenticationCtx == nil {
		amfUe.GmmLog.Errorln("authentication Context of UE is nil")
		return
	}

	nasMsg, err := BuildAuthenticationRequest(amfUe)
	if err != nil {
		amfUe.GmmLog.Errorln(err.Error())
		return
	}
	ngap_message.SendDownlinkNasTransport(ue, nasMsg, nil)

	if context.AMF_Self().T3560Cfg.Enable {
		cfg := context.AMF_Self().T3560Cfg
		accessType := models.ACCESSTYPE__3_GPP_ACCESS
		if ue.Ran != nil {
			accessType = ue.Ran.AccessType()
		}
		var t3560 *context.Timer
		t3560 = context.NewTimer(cfg.ExpireTime, cfg.MaxRetryTimes, func(expireTimes int32) {
			retransmitWhile(amfUe, ue, nasMsg, func() bool { return amfUe.GetT3560(accessType) == t3560 },
				"T3560 expires, retransmit Authentication Request (retry: %d)", expireTimes)
		}, func() {
			amfUe.GmmLog.Warnf("T3560 Expires %d times, abort authentication procedure & ongoing 5GMM procedure",
				cfg.MaxRetryTimes)
			// Remove() deletes the whole UE; publish the Del first or a resolved-SUPI subscriber is
			// left stale in Kafka (the Add published on SUPI resolution never gets a matching Del).
			// Serialized with the EventChannel so this can't race an in-flight NAS message for the
			// same UE (e.g. a concurrent AuthenticationResponse publishing an Add). Re-checked inside
			// the closure: an AuthenticationResponse already queued ahead of this one can advance the
			// UE past Authentication before this runs, and this abort is then stale. So it is if the
			// UE is back in Authentication with another T3560.
			amfUe.RunSerialized(func() {
				if amfUe.State[accessType].Current() != context.Authentication || amfUe.GetT3560(accessType) != t3560 {
					amfUe.GmmLog.Infof("T3560 abort for accessType[%v] is stale (state is now %v); skipping removal",
						accessType, amfUe.State[accessType].Current())
					return
				}
				// Lawful Interception IRI-POI: the UE context goes, and every access with it.
				lawfulintercept.ReportAbortedRegistration(amfUe, accessType, true)
				amfUe.PublishUeCtxtInfoOnRemoval(accessType)
				amfUe.Remove()
			})
		})
		// Stops the T3560 of a request still awaiting its answer, which this one replaces.
		amfUe.SetT3560(accessType, t3560)
	}
}

func SendServiceAccept(ue *context.RanUe, anType models.AccessType, serviceType uint8, pDUSessionStatus *[16]bool,
	reactivationResult *[16]bool, errPduSessionId, errCause []uint8,
) {
	if ue == nil {
		logger.GmmLog.Error("RanUe is nil")
		return
	}
	amfUe := ue.GetAmfUe()
	if amfUe == nil {
		logger.GmmLog.Error("AmfUe is nil")
		return
	}
	amfUe.GmmLog.Infoln("send Service Accept")

	nasMsg, err := BuildServiceAccept(amfUe, anType, pDUSessionStatus, reactivationResult, errPduSessionId, errCause)
	if err != nil {
		amfUe.GmmLog.Errorln(err.Error())
		return
	}
	ngap_message.SendDownlinkNasTransport(ue, nasMsg, nil)
	// Reported here rather than in the caller because this function returns no
	// error: a build failure above logs and returns, and a caller that reported
	// afterwards would claim an accept that was never built.
	lawfulintercept.ReportServiceAccept(amfUe, serviceType)
}

func SendConfigurationUpdateCommand(amfUe *context.AmfUe, accessType models.AccessType,
	networkSlicingIndication *nasType.NetworkSlicingIndication,
) {
	amfUe.GmmLog.Infoln("configuration Update Command")

	nasMsg, err := BuildConfigurationUpdateCommand(amfUe, accessType, networkSlicingIndication)
	if err != nil {
		amfUe.GmmLog.Errorln(err.Error())
		return
	}
	mobilityRestrictionList := ngap_message.BuildIEMobilityRestrictionList(amfUe)
	ngap_message.SendDownlinkNasTransport(amfUe.GetRanUe(accessType), nasMsg, &mobilityRestrictionList)
}

func SendAuthenticationReject(ue *context.RanUe, eapMsg string) {
	if ue == nil {
		logger.GmmLog.Error("RanUe is nil")
		return
	}
	amfUe := ue.GetAmfUe()
	if amfUe == nil {
		logger.GmmLog.Error("AmfUe is nil")
		return
	}
	amfUe.GmmLog.Infoln("send Authentication Reject")

	nasMsg, err := BuildAuthenticationReject(amfUe, eapMsg)
	if err != nil {
		amfUe.GmmLog.Errorln(err.Error())
		return
	}
	ngap_message.SendDownlinkNasTransport(ue, nasMsg, nil)
}

func SendAuthenticationResult(ue *context.RanUe, eapSuccess bool, eapMsg string) {
	if ue == nil {
		logger.GmmLog.Error("RanUe is nil")
		return
	}
	amfUe := ue.GetAmfUe()
	if amfUe == nil {
		logger.GmmLog.Errorln("AmfUe is nil")
		return
	}

	amfUe.GmmLog.Infoln("send Authentication Result")

	nasMsg, err := BuildAuthenticationResult(amfUe, eapSuccess, eapMsg)
	if err != nil {
		amfUe.GmmLog.Errorln(err.Error())
		return
	}
	ngap_message.SendDownlinkNasTransport(ue, nasMsg, nil)
}

func SendServiceReject(ue *context.RanUe, pDUSessionStatus *[16]bool, cause uint8) {
	if ue == nil {
		logger.GmmLog.Error("RanUe is nil")
		return
	}
	amfUe := ue.GetAmfUe()
	if amfUe == nil {
		logger.GmmLog.Error("AmfUe is nil")
		return
	}
	amfUe.GmmLog.Infoln("send Service Reject")

	nasMsg, err := BuildServiceReject(pDUSessionStatus, cause)
	if err != nil {
		amfUe.GmmLog.Errorln(err.Error())
		return
	}
	ngap_message.SendDownlinkNasTransport(ue, nasMsg, nil)
}

// T3502: This IE may be included to indicate a value for timer T3502 during the initial registration
// eapMessage: if the REGISTRATION REJECT message is used to convey EAP-failure message
func SendRegistrationReject(ue *context.RanUe, cause5GMM uint8, eapMessage string) {
	if ue == nil {
		logger.GmmLog.Error("RanUe is nil")
		return
	}
	amfUe := ue.GetAmfUe()
	if amfUe == nil {
		logger.GmmLog.Error("AmfUe is nil")
		return
	}
	amfUe.GmmLog.Infoln("send Registration Reject")

	nasMsg, err := BuildRegistrationReject(amfUe, cause5GMM, eapMessage)
	if err != nil {
		amfUe.GmmLog.Errorln(err.Error())
		return
	}

	// Lawful Interception IRI-POI: every registration reject is sent from here, so this is
	// where an AMFUnsuccessfulProcedure xIRI is emitted for a tasked target. After the build,
	// so a reject that could not be built is not reported. Silent no-op unless LI is
	// configured (and unless the UE is identified enough to match a task).
	liReportRegistrationReject(amfUe, cause5GMM)

	ngap_message.SendDownlinkNasTransport(ue, nasMsg, nil)
}

// eapSuccess: only used when authType is EAP-AKA', set the value to false if authType is not EAP-AKA'
// eapMessage: only used when authType is EAP-AKA', set the value to "" if authType is not EAP-AKA'
func SendSecurityModeCommand(ue *context.RanUe, anType models.AccessType, eapSuccess bool, eapMessage string) {
	if ue == nil {
		logger.GmmLog.Error("RanUe is nil")
		return
	}
	amfUe := ue.GetAmfUe()
	if amfUe == nil {
		logger.GmmLog.Error("AmfUe is nil")
		return
	}
	amfUe.GmmLog.Infoln("send Security Mode Command")

	nasMsg, err := BuildSecurityModeCommand(amfUe, anType, eapSuccess, eapMessage)
	if err != nil {
		amfUe.GmmLog.Errorln(err.Error())
		return
	}
	ngap_message.SendDownlinkNasTransport(ue, nasMsg, nil)

	if context.AMF_Self().T3560Cfg.Enable {
		cfg := context.AMF_Self().T3560Cfg
		var t3560 *context.Timer
		t3560 = context.NewTimer(cfg.ExpireTime, cfg.MaxRetryTimes, func(expireTimes int32) {
			retransmitWhile(amfUe, ue, nasMsg, func() bool { return amfUe.GetT3560(anType) == t3560 },
				"T3560 expires, retransmit Security Mode Command (retry: %d)", expireTimes)
		}, func() {
			amfUe.GmmLog.Warnf("T3560 Expires %d times, abort security mode control procedure", cfg.MaxRetryTimes)
			// Remove() deletes the whole UE; publish the Del first or a resolved-SUPI subscriber is
			// left stale in Kafka (the Add published on SUPI resolution never gets a matching Del).
			// Serialized with the EventChannel so this can't race an in-flight NAS message for the
			// same UE (e.g. a concurrent SecurityModeComplete publishing a Mod). Re-checked inside the
			// closure: a response already queued ahead of this one can advance the UE past
			// SecurityMode before this runs, and this abort is then stale. So it is if the UE is back
			// in SecurityMode with another T3560.
			amfUe.RunSerialized(func() {
				if amfUe.State[anType].Current() != context.SecurityMode || amfUe.GetT3560(anType) != t3560 {
					amfUe.GmmLog.Infof("T3560 abort for accessType[%v] is stale (state is now %v); skipping removal",
						anType, amfUe.State[anType].Current())
					return
				}
				// Lawful Interception IRI-POI: the UE context goes, and every access with it.
				lawfulintercept.ReportAbortedRegistration(amfUe, anType, true)
				amfUe.PublishUeCtxtInfoOnRemoval(anType)
				amfUe.Remove()
			})
		})
		// Stops the T3560 of a command still awaiting its answer, which this one replaces.
		amfUe.SetT3560(anType, t3560)
	}
}

// SendDeregistrationRequest must be called on the UE's event channel, for T3522 as SendNotification
// for T3565.
func SendDeregistrationRequest(ue *context.RanUe, accessType uint8, reRegistrationRequired bool, cause5GMM uint8) {
	if ue == nil {
		logger.GmmLog.Error("RanUe is nil")
		return
	}
	amfUe := ue.GetAmfUe()
	if amfUe == nil {
		logger.GmmLog.Error("AmfUe is nil")
		return
	}
	amfUe.GmmLog.Infoln("send Deregistration Request")

	// setting accesstype
	amfUe.DeregistrationTargetAccessType = accessType

	nasMsg, err := BuildDeregistrationRequest(ue, accessType, reRegistrationRequired, cause5GMM)
	if err != nil {
		amfUe.GmmLog.Errorln(err.Error())
		// No request went out, so no deregistration is under way. The target access type is
		// what marks one, and a DEREGISTRATION ACCEPT that arrives while it is set is reported
		// as completing a network-initiated deregistration (HandleDeregistrationAccept).
		amfUe.DeregistrationTargetAccessType = 0
		return
	}
	ngap_message.SendDownlinkNasTransport(ue, nasMsg, nil)

	if context.AMF_Self().T3522Cfg.Enable {
		cfg := context.AMF_Self().T3522Cfg
		var t3522 *context.Timer
		t3522 = context.NewTimer(cfg.ExpireTime, cfg.MaxRetryTimes, func(expireTimes int32) {
			retransmitWhile(amfUe, ue, nasMsg, func() bool { return amfUe.T3522 == t3522 },
				"T3522 expires, retransmit Deregistration Request (retry: %d)", expireTimes)
		}, func() {
			amfUe.GmmLog.Warnf("T3522 Expires %d times, abort deregistration procedure", cfg.MaxRetryTimes)
			// Lawful Interception IRI-POI: each branch below that goes ahead deregisters the UE
			// and removes its context, so it reports an AMFDeregistration before writing the
			// state and an AMFIdentifierDeassociation after: Remove ends the binding on every
			// access. The deregistration names the access this procedure was for; a UE also
			// registered over the other access loses that registration with the context, and
			// it is not reported separately.
			// Remove() deletes the whole UE; publish the Del first or a resolved-SUPI subscriber is
			// left stale in Kafka (the Add published on SUPI resolution never gets a matching Del).
			// Serialized with the EventChannel so this can't race an in-flight NAS message for the
			// same UE (e.g. a concurrent DeregistrationAccept publishing a Del itself), nor the abort
			// of a replaced context's deregistration (abortReplacedDeregistration in gmm). One closure
			// for the check, the clearing and the removal, so that nothing runs between them.
			amfUe.RunSerialized(func() {
				// Whatever ran ahead of this may have stopped T3522, or started another deregistration
				// with its own. The state alone does not tell that one from this.
				if amfUe.T3522 != t3522 {
					amfUe.GmmLog.Infoln("T3522 abort is stale (the timer was stopped or replaced); skipping removal")
					return
				}
				amfUe.T3522 = nil // clear the timer
				// Each branch re-checks that the access is still DeregistrationInitiated: a message
				// other than a DeregistrationAccept ends the procedure and leaves T3522 running.
				switch accessType {
				case nasMessage.AccessType3GPP:
					if amfUe.State[models.ACCESSTYPE__3_GPP_ACCESS].Current() != context.DeregistrationInitiated {
						amfUe.GmmLog.Infof("T3522 abort for accessType[3GPP] is stale (state is now %v); skipping removal",
							amfUe.State[models.ACCESSTYPE__3_GPP_ACCESS].Current())
						return
					}
					amfUe.GmmLog.Warnln("UE accessType[3GPP] transfer to Deregistered state")
					liReportDeregistration(amfUe, true, lawfulintercept.DeregistrationScope(accessType), nil)
					amfUe.State[models.ACCESSTYPE__3_GPP_ACCESS].Set(context.Deregistered)
					lawfulintercept.ReportIdentifierDeassociation(amfUe, nil)
					amfUe.PublishUeCtxtInfoOnRemoval(models.ACCESSTYPE__3_GPP_ACCESS)
					amfUe.Remove()
				case nasMessage.AccessTypeNon3GPP:
					if amfUe.State[models.ACCESSTYPE_NON_3_GPP_ACCESS].Current() != context.DeregistrationInitiated {
						amfUe.GmmLog.Infof("T3522 abort for accessType[Non3GPP] is stale (state is now %v); skipping removal",
							amfUe.State[models.ACCESSTYPE_NON_3_GPP_ACCESS].Current())
						return
					}
					amfUe.GmmLog.Warnln("UE accessType[Non3GPP] transfer to Deregistered state")
					liReportDeregistration(amfUe, true, lawfulintercept.DeregistrationScope(accessType), nil)
					amfUe.State[models.ACCESSTYPE_NON_3_GPP_ACCESS].Set(context.Deregistered)
					lawfulintercept.ReportIdentifierDeassociation(amfUe, nil)
					amfUe.PublishUeCtxtInfoOnRemoval(models.ACCESSTYPE_NON_3_GPP_ACCESS)
					amfUe.Remove()
				default:
					threeGppDeregistering := amfUe.State[models.ACCESSTYPE__3_GPP_ACCESS].Current() == context.DeregistrationInitiated
					non3GppDeregistering := amfUe.State[models.ACCESSTYPE_NON_3_GPP_ACCESS].Current() == context.DeregistrationInitiated
					if !threeGppDeregistering && !non3GppDeregistering {
						amfUe.GmmLog.Infoln("T3522 abort for both access types is stale; skipping removal")
						return
					}
					amfUe.GmmLog.Warnln("UE accessType[3GPP] transfer to Deregistered state")
					amfUe.GmmLog.Warnln("UE accessType[Non3GPP] transfer to Deregistered state")
					liReportDeregistration(amfUe, true, lawfulintercept.DeregistrationScope(nasMessage.AccessTypeBoth), nil)
					amfUe.State[models.ACCESSTYPE__3_GPP_ACCESS].Set(context.Deregistered)
					amfUe.State[models.ACCESSTYPE_NON_3_GPP_ACCESS].Set(context.Deregistered)
					lawfulintercept.ReportIdentifierDeassociation(amfUe, nil)
					amfUe.PublishUeCtxtInfoOnRemoval(models.ACCESSTYPE__3_GPP_ACCESS)
					amfUe.Remove()
				}
			})
		})
		amfUe.T3522 = t3522
	}
}

func SendDeregistrationAccept(ue *context.RanUe) {
	if ue == nil {
		logger.GmmLog.Error("RanUe is nil")
		return
	}
	amfUe := ue.GetAmfUe()
	if amfUe == nil {
		logger.GmmLog.Error("AmfUe is nil")
		return
	}
	amfUe.GmmLog.Infoln("send Deregistration Accept")

	nasMsg, err := BuildDeregistrationAccept()
	if err != nil {
		amfUe.GmmLog.Errorln(err.Error())
		return
	}
	ngap_message.SendDownlinkNasTransport(ue, nasMsg, nil)
}

// SendRegistrationAccept sends the accept, with the setup items of pduSessionResourceSetupList if it
// goes in an Initial Context Setup Request. beforeRetry, if not nil, is called before each
// retransmission on T3550, and may remove items from that list that are not to be sent any more.
// onSent, if not nil, is called each time the accept has been sent, by the first send and by each
// retransmission, once those items have been sent with it or before it. It must be idempotent.
func SendRegistrationAccept(
	ue *context.AmfUe,
	anType models.AccessType,
	pDUSessionStatus *[16]bool,
	reactivationResult *[16]bool,
	errPduSessionId, errCause []uint8,
	pduSessionResourceSetupList *ngapType.PDUSessionResourceSetupListCxtReq,
	beforeRetry func(),
	onSent func(),
) {
	ue.GmmLog.Infoln("send Registration Accept")

	nasMsg, err := BuildRegistrationAccept(ue, anType, pDUSessionStatus, reactivationResult, errPduSessionId, errCause)
	if err != nil {
		ue.GmmLog.Errorln(err.Error())
		return
	}

	ranUe := ue.GetRanUe(anType)
	if ranUe == nil {
		ue.GmmLog.Errorln("Error in sending RegistrationAccept")
		return
	}

	setupsSent := pduSessionResourceSetupList == nil || len(pduSessionResourceSetupList.List) == 0
	reportSent := func(sent, withSetups bool) {
		if !sent {
			return
		}
		setupsSent = setupsSent || withSetups
		if setupsSent && onSent != nil {
			onSent()
		}
	}

	if ranUe.UeContextRequest {
		reportSent(ngap_message.SendInitialContextSetupRequest(
			ue, anType, nasMsg, pduSessionResourceSetupList, nil, nil, nil), true)
	} else {
		reportSent(ngap_message.SendDownlinkNasTransport(
			ue.GetRanUe(models.ACCESSTYPE__3_GPP_ACCESS), nasMsg, nil), false)
	}

	if context.AMF_Self().T3550Cfg.Enable {
		cfg := context.AMF_Self().T3550Cfg
		var t3550 *context.Timer
		t3550 = context.NewTimer(cfg.ExpireTime, cfg.MaxRetryTimes, func(expireTimes int32) {
			// Serialized with the UE's NAS messages, since onSent delivers and clears its pending
			// message, and only while T3550 is still this timer: a REGISTRATION COMPLETE or a
			// failure queued ahead of this ends the procedure. The sends wait only a bounded time
			// for the load balancer, so that they do not hold up those messages.
			ue.RunSerialized(func() {
				if ue.T3550 != t3550 {
					return
				}
				ranUe := ue.GetRanUe(anType)
				if ranUe == nil {
					// Not retransmitted, and T3550 left in place: it still runs, and its last
					// expiry ends the procedure as for any unanswered accept.
					ue.GmmLog.Warnln("[NAS] UE Context released, abort retransmission of Registration Accept")
					return
				}
				if beforeRetry != nil {
					beforeRetry()
				}
				if ranUe.UeContextRequest && !ranUe.RecvdInitialContextSetupResponse {
					reportSent(ngap_message.SendInitialContextSetupRequestWithin(ue, anType, nasMsg,
						pduSessionResourceSetupList, nil, nil, nil, ngap_message.RetryQueueTimeout), true)
				} else {
					ue.GmmLog.Warnf("T3550 expires, retransmit Registration Accept (retry: %d)", expireTimes)
					reportSent(ngap_message.SendDownlinkNasTransportWithin(
						ranUe, nasMsg, nil, ngap_message.RetryQueueTimeout), false)
				}
			})
		}, func() {
			ue.GmmLog.Warnf("T3550 Expires %d times, abort retransmission of Registration Accept", cfg.MaxRetryTimes)
			// Serialized with the UE's NAS messages, so it cannot interleave with a REGISTRATION
			// COMPLETE or a failure that ends the same procedure.
			ue.RunSerialized(func() { registrationAcceptUnanswered(ue, anType, t3550) })
		})
		ue.T3550 = t3550
		ue.T3550AccessType = anType
	}
}

// registrationAcceptUnanswered ends the registration whose REGISTRATION ACCEPT t3550 guarded
// when the UE never answered it: the access becomes Registered (TS 24.501 5.5.1.2.8 case c,
// 5.5.1.3.8 case c). It runs on the UE's NAS goroutine, and only while the access is still in
// ContextSetup with t3550 as its T3550: whatever ends the procedure otherwise, a REGISTRATION
// COMPLETE, a failure, or another accept, stops or replaces that timer, and registering the UE
// on a late expiry would undo it.
func registrationAcceptUnanswered(ue *context.AmfUe, anType models.AccessType, t3550 *context.Timer) {
	if st := ue.State[anType]; st == nil || !st.Is(context.ContextSetup) || ue.T3550 != t3550 {
		ue.GmmLog.Infof("T3550 ran out for a registration procedure that has ended; nothing to do")
		return
	}
	ue.T3550 = nil
	// Lawful Interception IRI-POI: the access becomes 5GMM-REGISTERED here instead of at
	// REGISTRATION COMPLETE, so the registration is reported here, before the state is
	// written as HandleRegistrationComplete reports it.
	liReportRegistration(ue, anType)
	ue.State[anType].Set(context.Registered)
	ue.ClearRegistrationRequestData(anType)
}
