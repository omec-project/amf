// SPDX-FileCopyrightText: 2021 Open Networking Foundation <info@opennetworking.org>
// Copyright 2019 free5GC.org
//
// SPDX-License-Identifier: Apache-2.0
//

package message

import (
	"encoding/base64"
	"encoding/hex"
	"fmt"

	"github.com/go-viper/mapstructure/v2"
	"github.com/omec-project/amf/context"
	"github.com/omec-project/amf/factory"
	"github.com/omec-project/amf/lawfulintercept"
	"github.com/omec-project/amf/logger"
	"github.com/omec-project/amf/nas/nas_security"
	"github.com/omec-project/amf/nasconv"
	"github.com/omec-project/nas/v2"
	"github.com/omec-project/nas/v2/nasConvert"
	"github.com/omec-project/nas/v2/nasMessage"
	"github.com/omec-project/nas/v2/nasType"
	"github.com/omec-project/openapi/v2/models"
)

func ExtractAv5gAka(authCtx *models.UEAuthenticationCtx) (*models.Av5gAka, error) {
	if authCtx == nil {
		return nil, fmt.Errorf("ue authentication context is nil")
	}

	if authData := authCtx.GetVar5gAuthData(); authData.Av5gAka != nil {
		return authData.Av5gAka, nil
	}

	// Keep compatibility with older payload shapes that were decoded into maps.
	var av5gAka models.Av5gAka
	if err := mapstructure.Decode(authCtx.GetVar5gAuthData(), &av5gAka); err != nil {
		return nil, fmt.Errorf("Var5gAuthData Convert Type Error: %w", err)
	}
	if av5gAka.GetRand() == "" || av5gAka.GetAutn() == "" {
		return nil, fmt.Errorf("5gAuthData does not contain a 5G AKA vector")
	}

	return &av5gAka, nil
}

func BuildDLNASTransport(ue *context.AmfUe, anType models.AccessType, payloadContainerType uint8,
	nasPdu []byte, pduSessionId uint8, cause *uint8, backoffTimerUint *uint8, backoffTimer uint8,
) ([]byte, error) {
	m := nas.NewMessage()
	m.GmmMessage = nas.NewGmmMessage()
	m.GmmHeader.SetMessageType(nas.MsgTypeDLNASTransport)

	m.SecurityHeader = nas.SecurityHeader{
		ProtocolDiscriminator: nasMessage.Epd5GSMobilityManagementMessage,
		SecurityHeaderType:    nas.SecurityHeaderTypeIntegrityProtectedAndCiphered,
	}

	dLNASTransport := nasMessage.NewDLNASTransport(0)
	dLNASTransport.SetSecurityHeaderType(nas.SecurityHeaderTypePlainNas)
	dLNASTransport.SetExtendedProtocolDiscriminator(nasMessage.Epd5GSMobilityManagementMessage)
	dLNASTransport.SetMessageType(nas.MsgTypeDLNASTransport)
	dLNASTransport.SetPayloadContainerType(payloadContainerType)
	dLNASTransport.PayloadContainer.SetLen(uint16(len(nasPdu)))
	dLNASTransport.SetPayloadContainerContents(nasPdu)

	if pduSessionId != 0 {
		dLNASTransport.PduSessionID2Value = new(nasType.PduSessionID2Value)
		dLNASTransport.PduSessionID2Value.SetIei(nasMessage.DLNASTransportPduSessionID2ValueType)
		dLNASTransport.SetPduSessionID2Value(pduSessionId)
	}
	if cause != nil {
		dLNASTransport.Cause5GMM = new(nasType.Cause5GMM)
		dLNASTransport.Cause5GMM.SetIei(nasMessage.DLNASTransportCause5GMMType)
		dLNASTransport.SetCauseValue(*cause)
	}
	if backoffTimerUint != nil {
		dLNASTransport.BackoffTimerValue = new(nasType.BackoffTimerValue)
		dLNASTransport.BackoffTimerValue.SetIei(nasMessage.DLNASTransportBackoffTimerValueType)
		dLNASTransport.BackoffTimerValue.SetLen(1)
		dLNASTransport.BackoffTimerValue.SetUnitTimerValue(*backoffTimerUint)
		dLNASTransport.BackoffTimerValue.SetTimerValue(backoffTimer)
	}

	m.DLNASTransport = dLNASTransport

	nasMsg, err := nas_security.Encode(ue, m, anType)
	if err != nil {
		return nil, err
	}
	// Lawful Interception: **the seam every downlink UE-policy container crosses.**
	//
	// TS 33.128 clause 6.2.2.2.12 triggers AMFUEPolicyTransfer on the UE's MANAGE UE POLICY
	// COMPLETE, and its uEPolicy is the MANAGE UE POLICY COMMAND that COMPLETE confirms — a
	// container this AMF relays downlink. So the COMMAND is noted here, and the record is
	// produced when the COMPLETE arrives uplink.
	//
	// Not on SendDLNASTransport, because one relay path builds the message here and hands it
	// to NGAP itself without calling that function; the two paths that relay a pending N1N2
	// policy message call it. On the builder, which every path must call to have a message at
	// all, a relay path added later is covered without anybody remembering to.
	//
	// Noted only once the message is encoded: a build that fails produces no message, and noting
	// its COMMAND would replace a pending COMMAND under the same PTI, or push another out of the
	// bounded cache, for a transfer that never happened.
	//
	// **The trade, stated rather than hidden:** this notes the COMMAND once the message is
	// encoded rather than after the bytes leave. A message built and then not
	// transmitted — the caller returning on an error between here and its send — is held as
	// relayed; a UE that never received it does not complete it, so no record follows. The
	// lower seam, ngap_message.SendDownlinkNasTransport, is common to all three paths but is
	// handed only bytes: it cannot tell a policy container from an SM one without parsing what
	// it forwards.
	if payloadContainerType == nasMessage.PayloadContainerTypeUEPolicy {
		noteUEPolicyCommand(ue, nasPdu)
	}
	return nasMsg, nil
}

func BuildNotification(ue *context.AmfUe, anType models.AccessType) ([]byte, error) {
	m := nas.NewMessage()
	m.GmmMessage = nas.NewGmmMessage()
	m.GmmHeader.SetMessageType(nas.MsgTypeNotification)

	m.SecurityHeader = nas.SecurityHeader{
		ProtocolDiscriminator: nasMessage.Epd5GSMobilityManagementMessage,
		SecurityHeaderType:    nas.SecurityHeaderTypeIntegrityProtectedAndCiphered,
	}

	notification := nasMessage.NewNotification(0)
	notification.SetSecurityHeaderType(nas.SecurityHeaderTypePlainNas)
	notification.SetExtendedProtocolDiscriminator(nasMessage.Epd5GSMobilityManagementMessage)
	notification.SetMessageType(nas.MsgTypeNotification)
	switch anType {
	case models.ACCESSTYPE__3_GPP_ACCESS:
		notification.SetAccessType(nasMessage.AccessType3GPP)
	case models.ACCESSTYPE_NON_3_GPP_ACCESS:
		notification.SetAccessType(nasMessage.AccessTypeNon3GPP)
	default:
		logger.GmmLog.Errorf("invalid access network type: %s", anType)
	}

	m.Notification = notification

	return nas_security.Encode(ue, m, anType)
}

func BuildIdentityRequest(typeOfIdentity uint8) ([]byte, error) {
	m := nas.NewMessage()
	m.GmmMessage = nas.NewGmmMessage()
	m.GmmHeader.SetMessageType(nas.MsgTypeIdentityRequest)

	identityRequest := nasMessage.NewIdentityRequest(0)
	identityRequest.SetExtendedProtocolDiscriminator(nasMessage.Epd5GSMobilityManagementMessage)
	identityRequest.SetSecurityHeaderType(nas.SecurityHeaderTypePlainNas)
	identityRequest.SetSpareHalfOctet(0)
	identityRequest.SetMessageType(nas.MsgTypeIdentityRequest)
	identityRequest.SetTypeOfIdentity(typeOfIdentity)

	m.IdentityRequest = identityRequest

	return m.PlainNasEncode()
}

func BuildAuthenticationRequest(ue *context.AmfUe) ([]byte, error) {
	m := nas.NewMessage()
	m.GmmMessage = nas.NewGmmMessage()
	m.GmmHeader.SetMessageType(nas.MsgTypeAuthenticationRequest)

	authenticationRequest := nasMessage.NewAuthenticationRequest(0)
	authenticationRequest.SetExtendedProtocolDiscriminator(nasMessage.Epd5GSMobilityManagementMessage)
	authenticationRequest.SetSecurityHeaderType(nas.SecurityHeaderTypePlainNas)
	authenticationRequest.SpareHalfOctetAndSecurityHeaderType.SetSpareHalfOctet(0)
	authenticationRequest.SetMessageType(nas.MsgTypeAuthenticationRequest)
	authenticationRequest.SpareHalfOctetAndNgksi = nasconv.SpareHalfOctetAndNgksiToNas(ue.NgKsi)
	authenticationRequest.ABBA.SetLen(uint8(len(ue.ABBA)))
	authenticationRequest.SetABBAContents(ue.ABBA)

	switch ue.AuthenticationCtx.AuthType {
	case models.AUTHTYPE__5_G_AKA:
		const authParamLen = 16
		var tmpArray [authParamLen]byte
		av5gAka, err := ExtractAv5gAka(ue.AuthenticationCtx)
		if err != nil {
			logger.GmmLog.Error(err.Error())
			return nil, err
		}

		rand, err := hex.DecodeString(av5gAka.GetRand())
		if err != nil {
			return nil, err
		}
		if len(rand) != len(tmpArray) {
			return nil, fmt.Errorf("decoded RAND must be %d bytes, got %d", len(tmpArray), len(rand))
		}
		authenticationRequest.AuthenticationParameterRAND = nasType.NewAuthenticationParameterRAND(nasMessage.AuthenticationRequestAuthenticationParameterRANDType)
		copy(tmpArray[:], rand)
		authenticationRequest.SetRANDValue(tmpArray)

		autn, err := hex.DecodeString(av5gAka.GetAutn())
		if err != nil {
			return nil, err
		}
		if len(autn) != len(tmpArray) {
			return nil, fmt.Errorf("decoded AUTN must be %d bytes, got %d", len(tmpArray), len(autn))
		}
		authenticationRequest.AuthenticationParameterAUTN = nasType.NewAuthenticationParameterAUTN(nasMessage.AuthenticationRequestAuthenticationParameterAUTNType)
		authenticationRequest.AuthenticationParameterAUTN.SetLen(uint8(len(tmpArray)))
		copy(tmpArray[:], autn)
		authenticationRequest.SetAUTN(tmpArray)
	case models.AUTHTYPE_EAP_AKA_PRIME:
		if ue.AuthenticationCtx == nil || ue.AuthenticationCtx.GetVar5gAuthData().String == nil {
			return nil, fmt.Errorf("5gAuthData does not contain an EAP-AKA' payload")
		}
		rawEapMsg, err := base64.StdEncoding.DecodeString(*ue.AuthenticationCtx.GetVar5gAuthData().String)
		if err != nil {
			return nil, err
		}
		authenticationRequest.EAPMessage = nasType.NewEAPMessage(nasMessage.AuthenticationRequestEAPMessageType)
		authenticationRequest.EAPMessage.SetLen(uint16(len(rawEapMsg)))
		authenticationRequest.SetEAPMessage(rawEapMsg)
	}

	m.AuthenticationRequest = authenticationRequest

	return m.PlainNasEncode()
}

func BuildServiceAccept(ue *context.AmfUe, anType models.AccessType, pDUSessionStatus *[16]bool,
	reactivationResult *[16]bool, errPduSessionId, errCause []uint8,
) ([]byte, error) {
	m := nas.NewMessage()
	m.GmmMessage = nas.NewGmmMessage()
	m.GmmHeader.SetMessageType(nas.MsgTypeServiceAccept)

	m.SecurityHeader = nas.SecurityHeader{
		ProtocolDiscriminator: nasMessage.Epd5GSMobilityManagementMessage,
		SecurityHeaderType:    nas.SecurityHeaderTypeIntegrityProtectedAndCiphered,
	}

	serviceAccept := nasMessage.NewServiceAccept(0)
	serviceAccept.SetExtendedProtocolDiscriminator(nasMessage.Epd5GSMobilityManagementMessage)
	serviceAccept.SetSecurityHeaderType(nas.SecurityHeaderTypePlainNas)
	serviceAccept.SetMessageType(nas.MsgTypeServiceAccept)
	if pDUSessionStatus != nil {
		serviceAccept.PDUSessionStatus = new(nasType.PDUSessionStatus)
		serviceAccept.PDUSessionStatus.SetIei(nasMessage.ServiceAcceptPDUSessionStatusType)
		serviceAccept.PDUSessionStatus.SetLen(2)
		serviceAccept.PDUSessionStatus.Buffer = nasConvert.PSIToBuf(*pDUSessionStatus)
	}
	if reactivationResult != nil {
		serviceAccept.PDUSessionReactivationResult = new(nasType.PDUSessionReactivationResult)
		serviceAccept.PDUSessionReactivationResult.SetIei(nasMessage.ServiceAcceptPDUSessionReactivationResultType)
		serviceAccept.PDUSessionReactivationResult.SetLen(2)
		serviceAccept.PDUSessionReactivationResult.Buffer = nasConvert.PSIToBuf(*reactivationResult)
	}
	if errPduSessionId != nil {
		serviceAccept.PDUSessionReactivationResultErrorCause = new(nasType.PDUSessionReactivationResultErrorCause)
		serviceAccept.PDUSessionReactivationResultErrorCause.SetIei(
			nasMessage.ServiceAcceptPDUSessionReactivationResultErrorCauseType)
		buf := nasConvert.PDUSessionReactivationResultErrorCauseToBuf(errPduSessionId, errCause)
		serviceAccept.PDUSessionReactivationResultErrorCause.SetLen(uint16(len(buf)))
		serviceAccept.PDUSessionReactivationResultErrorCause.Buffer = buf
	}
	m.ServiceAccept = serviceAccept

	return nas_security.Encode(ue, m, anType)
}

func BuildAuthenticationReject(ue *context.AmfUe, eapMsg string) ([]byte, error) {
	m := nas.NewMessage()
	m.GmmMessage = nas.NewGmmMessage()
	m.GmmHeader.SetMessageType(nas.MsgTypeAuthenticationReject)

	authenticationReject := nasMessage.NewAuthenticationReject(0)
	authenticationReject.SetExtendedProtocolDiscriminator(nasMessage.Epd5GSMobilityManagementMessage)
	authenticationReject.SetSecurityHeaderType(nas.SecurityHeaderTypePlainNas)
	authenticationReject.SetSpareHalfOctet(0)
	authenticationReject.SetMessageType(nas.MsgTypeAuthenticationReject)

	if eapMsg != "" {
		rawEapMsg, err := base64.StdEncoding.DecodeString(eapMsg)
		if err != nil {
			return nil, err
		}
		authenticationReject.EAPMessage = nasType.NewEAPMessage(nasMessage.AuthenticationRejectEAPMessageType)
		authenticationReject.SetLen(uint16(len(rawEapMsg)))
		authenticationReject.SetEAPMessage(rawEapMsg)
	}

	m.AuthenticationReject = authenticationReject

	return m.PlainNasEncode()
}

func BuildAuthenticationResult(ue *context.AmfUe, eapSuccess bool, eapMsg string) ([]byte, error) {
	m := nas.NewMessage()
	m.GmmMessage = nas.NewGmmMessage()
	m.GmmHeader.SetMessageType(nas.MsgTypeAuthenticationResult)

	authenticationResult := nasMessage.NewAuthenticationResult(0)
	authenticationResult.SetExtendedProtocolDiscriminator(nasMessage.Epd5GSMobilityManagementMessage)
	authenticationResult.SetSecurityHeaderType(nas.SecurityHeaderTypePlainNas)
	authenticationResult.SpareHalfOctetAndSecurityHeaderType.SetSpareHalfOctet(0)
	authenticationResult.SetMessageType(nas.MsgTypeAuthenticationResult)
	authenticationResult.SpareHalfOctetAndNgksi = nasconv.SpareHalfOctetAndNgksiToNas(ue.NgKsi)
	rawEapMsg, err := base64.StdEncoding.DecodeString(eapMsg)
	if err != nil {
		return nil, err
	}
	authenticationResult.EAPMessage.SetLen(uint16(len(rawEapMsg)))
	authenticationResult.SetEAPMessage(rawEapMsg)

	if eapSuccess {
		authenticationResult.ABBA = nasType.NewABBA(nasMessage.AuthenticationResultABBAType)
		authenticationResult.ABBA.SetLen(uint8(len(ue.ABBA)))
		authenticationResult.SetABBAContents(ue.ABBA)
	}

	m.AuthenticationResult = authenticationResult

	return m.PlainNasEncode()
}

// T3346 Timer and EAP are not Supported
func BuildServiceReject(pDUSessionStatus *[16]bool, cause uint8) ([]byte, error) {
	m := nas.NewMessage()
	m.GmmMessage = nas.NewGmmMessage()
	m.GmmHeader.SetMessageType(nas.MsgTypeServiceReject)

	serviceReject := nasMessage.NewServiceReject(0)
	serviceReject.SetExtendedProtocolDiscriminator(nasMessage.Epd5GSMobilityManagementMessage)
	serviceReject.SetSecurityHeaderType(nas.SecurityHeaderTypePlainNas)
	serviceReject.SetMessageType(nas.MsgTypeServiceReject)
	serviceReject.SetCauseValue(cause)
	if pDUSessionStatus != nil {
		serviceReject.PDUSessionStatus = new(nasType.PDUSessionStatus)
		serviceReject.PDUSessionStatus.SetIei(nasMessage.ServiceAcceptPDUSessionStatusType)
		serviceReject.PDUSessionStatus.SetLen(2)
		serviceReject.PDUSessionStatus.Buffer = nasConvert.PSIToBuf(*pDUSessionStatus)
	}

	m.ServiceReject = serviceReject

	return m.PlainNasEncode()
}

// T3346 timer are not supported
func BuildRegistrationReject(ue *context.AmfUe, cause5GMM uint8, eapMessage string) ([]byte, error) {
	m := nas.NewMessage()
	m.GmmMessage = nas.NewGmmMessage()
	m.GmmHeader.SetMessageType(nas.MsgTypeRegistrationReject)

	registrationReject := nasMessage.NewRegistrationReject(0)
	registrationReject.SetExtendedProtocolDiscriminator(nasMessage.Epd5GSMobilityManagementMessage)
	registrationReject.SetSecurityHeaderType(nas.SecurityHeaderTypePlainNas)
	registrationReject.SetSpareHalfOctet(0)
	registrationReject.SetMessageType(nas.MsgTypeRegistrationReject)
	registrationReject.SetCauseValue(cause5GMM)

	if ue.T3502Value != 0 {
		registrationReject.T3502Value = nasType.NewT3502Value(nasMessage.RegistrationRejectT3502ValueType)
		registrationReject.T3502Value.SetLen(1)
		t3502 := nasConvert.GPRSTimer2ToNas(ue.T3502Value)
		registrationReject.T3502Value.SetGPRSTimer2Value(t3502)
	}

	if eapMessage != "" {
		registrationReject.EAPMessage = nasType.NewEAPMessage(nasMessage.RegistrationRejectEAPMessageType)
		rawEapMsg, err := base64.StdEncoding.DecodeString(eapMessage)
		if err != nil {
			return nil, err
		}
		registrationReject.EAPMessage.SetLen(uint16(len(rawEapMsg)))
		registrationReject.SetEAPMessage(rawEapMsg)
	}

	m.RegistrationReject = registrationReject

	return m.PlainNasEncode()
}

// TS 24.501 8.2.25
func BuildSecurityModeCommand(ue *context.AmfUe, anType models.AccessType, eapSuccess bool, eapMessage string) ([]byte, error) {
	m := nas.NewMessage()
	m.GmmMessage = nas.NewGmmMessage()
	m.GmmHeader.SetMessageType(nas.MsgTypeSecurityModeCommand)

	m.SecurityHeader = nas.SecurityHeader{
		ProtocolDiscriminator: nasMessage.Epd5GSMobilityManagementMessage,
		SecurityHeaderType:    nas.SecurityHeaderTypeIntegrityProtectedWithNew5gNasSecurityContext,
	}

	securityModeCommand := nasMessage.NewSecurityModeCommand(0)
	securityModeCommand.SetExtendedProtocolDiscriminator(nasMessage.Epd5GSMobilityManagementMessage)
	securityModeCommand.SetSecurityHeaderType(nas.SecurityHeaderTypePlainNas)
	securityModeCommand.SpareHalfOctetAndSecurityHeaderType.SetSpareHalfOctet(0)
	securityModeCommand.SetMessageType(nas.MsgTypeSecurityModeCommand)

	securityModeCommand.SelectedNASSecurityAlgorithms.SetTypeOfCipheringAlgorithm(ue.CipheringAlg)
	securityModeCommand.SelectedNASSecurityAlgorithms.SetTypeOfIntegrityProtectionAlgorithm(ue.IntegrityAlg)

	securityModeCommand.SpareHalfOctetAndNgksi = nasconv.SpareHalfOctetAndNgksiToNas(ue.NgKsi)

	securityModeCommand.ReplayedUESecurityCapabilities.SetLen(ue.UESecurityCapability.GetLen())
	securityModeCommand.ReplayedUESecurityCapabilities.Buffer = ue.UESecurityCapability.Buffer

	if ue.GetPei() != "" {
		securityModeCommand.IMEISVRequest = nasType.NewIMEISVRequest(nasMessage.SecurityModeCommandIMEISVRequestType)
		securityModeCommand.SetIMEISVRequestValue(nasMessage.IMEISVNotRequested)
	} else {
		securityModeCommand.IMEISVRequest = nasType.NewIMEISVRequest(nasMessage.SecurityModeCommandIMEISVRequestType)
		securityModeCommand.SetIMEISVRequestValue(nasMessage.IMEISVRequested)
	}

	securityModeCommand.Additional5GSecurityInformation = nasType.NewAdditional5GSecurityInformation(nasMessage.SecurityModeCommandAdditional5GSecurityInformationType)
	securityModeCommand.Additional5GSecurityInformation.SetLen(1)
	if ue.RetransmissionOfInitialNASMsg {
		securityModeCommand.SetRINMR(1)
	} else {
		securityModeCommand.SetRINMR(0)
	}

	if ue.GetRegistrationType5GS() == nasMessage.RegistrationType5GSPeriodicRegistrationUpdating ||
		ue.GetRegistrationType5GS() == nasMessage.RegistrationType5GSMobilityRegistrationUpdating {
		securityModeCommand.SetHDP(1)
	} else {
		securityModeCommand.SetHDP(0)
	}

	if eapMessage != "" {
		securityModeCommand.EAPMessage = nasType.NewEAPMessage(nasMessage.SecurityModeCommandEAPMessageType)
		rawEapMsg, err := base64.StdEncoding.DecodeString(eapMessage)
		if err != nil {
			return nil, err
		}
		securityModeCommand.EAPMessage.SetLen(uint16(len(rawEapMsg)))
		securityModeCommand.SetEAPMessage(rawEapMsg)

		if eapSuccess {
			securityModeCommand.ABBA = nasType.NewABBA(nasMessage.SecurityModeCommandABBAType)
			securityModeCommand.ABBA.SetLen(uint8(len(ue.ABBA)))
			securityModeCommand.SetABBAContents(ue.ABBA)
		}
	}

	ue.SecurityContextAvailable = true
	m.SecurityModeCommand = securityModeCommand
	payload, err := nas_security.Encode(ue, m, anType)
	if err != nil {
		ue.SecurityContextAvailable = false
		return nil, err
	} else {
		return payload, nil
	}
}

// T3346 timer are not supported
func BuildDeregistrationRequest(ue *context.RanUe, accessType uint8, reRegistrationRequired bool,
	cause5GMM uint8,
) ([]byte, error) {
	m := nas.NewMessage()
	m.GmmMessage = nas.NewGmmMessage()
	m.GmmHeader.SetMessageType(nas.MsgTypeDeregistrationRequestUETerminatedDeregistration)

	deregistrationRequest := nasMessage.NewDeregistrationRequestUETerminatedDeregistration(0)
	deregistrationRequest.SetExtendedProtocolDiscriminator(nasMessage.Epd5GSMobilityManagementMessage)
	deregistrationRequest.SetSecurityHeaderType(nas.SecurityHeaderTypePlainNas)
	deregistrationRequest.SetSpareHalfOctet(0)
	deregistrationRequest.SetMessageType(nas.MsgTypeDeregistrationRequestUETerminatedDeregistration)

	deregistrationRequest.SetAccessType(accessType)
	deregistrationRequest.SetSwitchOff(0)
	if reRegistrationRequired {
		deregistrationRequest.SetReRegistrationRequired(nasMessage.ReRegistrationRequired)
	} else {
		deregistrationRequest.SetReRegistrationRequired(nasMessage.ReRegistrationNotRequired)
	}

	if cause5GMM != 0 {
		deregistrationRequest.Cause5GMM = nasType.NewCause5GMM(
			nasMessage.DeregistrationRequestUETerminatedDeregistrationCause5GMMType)
		deregistrationRequest.SetCauseValue(cause5GMM)
	}
	m.DeregistrationRequestUETerminatedDeregistration = deregistrationRequest

	if amfUe := ue.GetAmfUe(); amfUe != nil {
		m.SecurityHeader = nas.SecurityHeader{
			ProtocolDiscriminator: nasMessage.Epd5GSMobilityManagementMessage,
			SecurityHeaderType:    nas.SecurityHeaderTypeIntegrityProtectedAndCiphered,
		}
		var anType models.AccessType
		switch accessType {
		case nasMessage.AccessType3GPP:
			anType = models.ACCESSTYPE__3_GPP_ACCESS
		case nasMessage.AccessTypeNon3GPP:
			anType = models.ACCESSTYPE_NON_3_GPP_ACCESS
		default:
			logger.GmmLog.Errorf("invalid access network type: %d", accessType)
		}
		return nas_security.Encode(amfUe, m, anType)
	}
	return m.PlainNasEncode()
}

func BuildDeregistrationAccept() ([]byte, error) {
	m := nas.NewMessage()
	m.GmmMessage = nas.NewGmmMessage()
	m.GmmHeader.SetMessageType(nas.MsgTypeDeregistrationAcceptUEOriginatingDeregistration)

	deregistrationAccept := nasMessage.NewDeregistrationAcceptUEOriginatingDeregistration(0)
	deregistrationAccept.SetExtendedProtocolDiscriminator(nasMessage.Epd5GSMobilityManagementMessage)
	deregistrationAccept.SetSecurityHeaderType(nas.SecurityHeaderTypePlainNas)
	deregistrationAccept.SetSpareHalfOctet(0)
	deregistrationAccept.SetMessageType(nas.MsgTypeDeregistrationAcceptUEOriginatingDeregistration)

	m.DeregistrationAcceptUEOriginatingDeregistration = deregistrationAccept

	return m.PlainNasEncode()
}

// liReportIdentifierAssociation is the Lawful Interception identifier-association hook,
// reached through a package variable so a test can observe which of this package's paths
// call it.
//
// A test cannot do that by activating the subsystem: `active` is private to
// lawfulintercept, and Init needs mTLS material and a TCP bind this package's tests have
// no business standing up. Without a seam the hook is a silent no-op in every test, so a
// path that never calls it looks exactly like a path that does.
//
// In production it is the same function, a silent no-op when LI is not configured.
var liReportIdentifierAssociation = lawfulintercept.ReportIdentifierAssociation

func BuildRegistrationAccept(
	ue *context.AmfUe,
	anType models.AccessType,
	pDUSessionStatus *[16]bool,
	reactivationResult *[16]bool,
	errPduSessionId, errCause []uint8,
) ([]byte, error) {
	m := nas.NewMessage()
	m.GmmMessage = nas.NewGmmMessage()
	m.GmmHeader.SetMessageType(nas.MsgTypeRegistrationAccept)

	m.SecurityHeader = nas.SecurityHeader{
		ProtocolDiscriminator: nasMessage.Epd5GSMobilityManagementMessage,
		SecurityHeaderType:    nas.SecurityHeaderTypeIntegrityProtectedAndCiphered,
	}

	registrationAccept := nasMessage.NewRegistrationAccept(0)
	registrationAccept.SetExtendedProtocolDiscriminator(nasMessage.Epd5GSMobilityManagementMessage)
	registrationAccept.SetSecurityHeaderType(nas.SecurityHeaderTypePlainNas)
	registrationAccept.SetSpareHalfOctet(0)
	registrationAccept.SetMessageType(nas.MsgTypeRegistrationAccept)

	registrationAccept.RegistrationResult5GS.SetLen(1)
	registrationResult := uint8(0)
	if anType == models.ACCESSTYPE__3_GPP_ACCESS {
		registrationResult |= nasMessage.AccessType3GPP
		if ue.State[models.ACCESSTYPE_NON_3_GPP_ACCESS].Is(context.Registered) {
			registrationResult |= nasMessage.AccessTypeNon3GPP
		}
	} else {
		registrationResult |= nasMessage.AccessTypeNon3GPP
		if ue.State[models.ACCESSTYPE__3_GPP_ACCESS].Is(context.Registered) {
			registrationResult |= nasMessage.AccessType3GPP
		}
	}
	registrationAccept.SetRegistrationResultValue5GS(registrationResult)
	// TODO: set smsAllowed value of RegistrationResult5GS if need

	if ue.GetGuti() != "" {
		gutiNas := nasConvert.GutiToNas(ue.GetGuti())
		registrationAccept.GUTI5G = &gutiNas
		registrationAccept.GUTI5G.SetIei(nasMessage.RegistrationAcceptGUTI5GType)
	}

	amfSelf := context.AMF_Self()
	if len(amfSelf.PlmnSupportList) > 1 {
		registrationAccept.EquivalentPlmns = nasType.NewEquivalentPlmns(nasMessage.RegistrationAcceptEquivalentPlmnsType)
		var buf []uint8
		for _, plmnSupportItem := range amfSelf.PlmnSupportList {
			buf = append(buf, nasconv.PlmnIDToNas(plmnSupportItem.GetPlmnId())...)
		}
		registrationAccept.EquivalentPlmns.SetLen(uint8(len(buf)))
		copy(registrationAccept.EquivalentPlmns.Octet[:], buf)
	}

	if registrationArea := ue.GetRegistrationArea(anType); len(registrationArea) > 0 {
		registrationAccept.TAIList = nasType.NewTAIList(nasMessage.RegistrationAcceptTAIListType)
		taiListNas := nasconv.TaiListToNas(registrationArea)
		registrationAccept.TAIList.SetLen(uint8(len(taiListNas)))
		registrationAccept.SetPartialTrackingAreaIdentityList(taiListNas)
	}

	if allowedNssai := ue.GetAllowedNssai(anType); len(allowedNssai) > 0 {
		registrationAccept.AllowedNSSAI = nasType.NewAllowedNSSAI(nasMessage.RegistrationAcceptAllowedNSSAIType)
		var buf []uint8
		for _, allowedSnssai := range allowedNssai {
			buf = append(buf, nasconv.SnssaiToNas(allowedSnssai.GetAllowedSnssai())...)
		}
		registrationAccept.AllowedNSSAI.SetLen(uint8(len(buf)))
		registrationAccept.AllowedNSSAI.SetSNSSAIValue(buf)
	}
	/* TODO: DT-Trial: Commented below code because UE is not allowing rejected Nssais */
	/*
		if ue.NetworkSliceInfo != nil {
			if len(ue.NetworkSliceInfo.RejectedNssaiInPlmn) != 0 || len(ue.NetworkSliceInfo.RejectedNssaiInTa) != 0 {
				rejectedNssaiNas := nasconv.RejectedNssaiToNas(
					ue.NetworkSliceInfo.RejectedNssaiInPlmn, ue.NetworkSliceInfo.RejectedNssaiInTa)
				registrationAccept.RejectedNSSAI = &rejectedNssaiNas
				registrationAccept.RejectedNSSAI.SetIei(nasMessage.RegistrationAcceptRejectedNSSAIType)
			}
		}

		if includeConfiguredNssaiCheck(ue) {
			registrationAccept.ConfiguredNSSAI = nasType.NewConfiguredNSSAI(nasMessage.RegistrationAcceptConfiguredNSSAIType)
			var buf []uint8
			for _, snssai := range ue.ConfiguredNssai {
				buf = append(buf, nasconv.SnssaiToNas(*snssai.ConfiguredSnssai)...)
			}
			registrationAccept.ConfiguredNSSAI.SetLen(uint8(len(buf)))
			registrationAccept.ConfiguredNSSAI.SetSNSSAIValue(buf)
		}
	*/
	// 5gs network feature support
	if factory.AmfConfig.Configuration.Get5gsNwFeatSuppEnable() {
		registrationAccept.NetworkFeatureSupport5GS = nasType.NewNetworkFeatureSupport5GS(nasMessage.RegistrationAcceptNetworkFeatureSupport5GSType)
		registrationAccept.NetworkFeatureSupport5GS.SetLen(2)
		if anType == models.ACCESSTYPE__3_GPP_ACCESS {
			registrationAccept.SetIMSVoPS3GPP(factory.AmfConfig.Configuration.Get5gsNwFeatSuppImsVoPS())
		} else {
			registrationAccept.SetIMSVoPSN3GPP(factory.AmfConfig.Configuration.Get5gsNwFeatSuppImsVoPS())
		}
		registrationAccept.SetEMC(factory.AmfConfig.Configuration.Get5gsNwFeatSuppEmc())
		registrationAccept.SetEMF(factory.AmfConfig.Configuration.Get5gsNwFeatSuppEmf())
		registrationAccept.SetIWKN26(factory.AmfConfig.Configuration.Get5gsNwFeatSuppIwkN26())
		registrationAccept.SetMPSI(factory.AmfConfig.Configuration.Get5gsNwFeatSuppMpsi())
		registrationAccept.SetEMCN(factory.AmfConfig.Configuration.Get5gsNwFeatSuppEmcN3())
		registrationAccept.SetMCSI(factory.AmfConfig.Configuration.Get5gsNwFeatSuppMcsi())
	}

	if pDUSessionStatus != nil {
		registrationAccept.PDUSessionStatus = nasType.NewPDUSessionStatus(nasMessage.RegistrationAcceptPDUSessionStatusType)
		registrationAccept.PDUSessionStatus.SetLen(2)
		registrationAccept.PDUSessionStatus.Buffer = nasConvert.PSIToBuf(*pDUSessionStatus)
	}

	if reactivationResult != nil {
		registrationAccept.PDUSessionReactivationResult = nasType.NewPDUSessionReactivationResult(nasMessage.RegistrationAcceptPDUSessionReactivationResultType)
		registrationAccept.PDUSessionReactivationResult.SetLen(2)
		registrationAccept.PDUSessionReactivationResult.Buffer = nasConvert.PSIToBuf(*reactivationResult)
	}

	if errPduSessionId != nil {
		registrationAccept.PDUSessionReactivationResultErrorCause = nasType.NewPDUSessionReactivationResultErrorCause(
			nasMessage.RegistrationAcceptPDUSessionReactivationResultErrorCauseType)
		buf := nasConvert.PDUSessionReactivationResultErrorCauseToBuf(errPduSessionId, errCause)
		registrationAccept.PDUSessionReactivationResultErrorCause.SetLen(uint16(len(buf)))
		registrationAccept.PDUSessionReactivationResultErrorCause.Buffer = buf
	}

	if ue.LadnInfo != nil {
		registrationAccept.LADNInformation = nasType.NewLADNInformation(nasMessage.RegistrationAcceptLADNInformationType)
		buf := make([]uint8, 0)
		for _, ladn := range ue.LadnInfo {
			ladnNas := nasconv.LadnToNas(ladn.Dnn, ladn.TaiLists)
			buf = append(buf, ladnNas...)
		}
		registrationAccept.LADNInformation.SetLen(uint16(len(buf)))
		registrationAccept.SetLADND(buf)
	}

	if ue.NetworkSlicingSubscriptionChanged {
		registrationAccept.NetworkSlicingIndication = nasType.NewNetworkSlicingIndication(nasMessage.RegistrationAcceptNetworkSlicingIndicationType)
		registrationAccept.SetNSSCI(1)
		registrationAccept.SetDCNI(0)
		ue.NetworkSlicingSubscriptionChanged = false // reset the value
	}

	if anType == models.ACCESSTYPE__3_GPP_ACCESS && ue.AmPolicyAssociation != nil &&
		ue.AmPolicyAssociation.HasServAreaRes() {
		partialServiceAreaList, err := nasconv.PartialServiceAreaListToNas(ue.PlmnId, ue.AmPolicyAssociation.GetServAreaRes())
		if err != nil {
			return nil, fmt.Errorf("encode registration accept service area list: %w", err)
		}
		registrationAccept.ServiceAreaList = nasType.NewServiceAreaList(nasMessage.RegistrationAcceptServiceAreaListType)
		registrationAccept.ServiceAreaList.SetLen(uint8(len(partialServiceAreaList)))
		registrationAccept.SetPartialServiceAreaList(partialServiceAreaList)
	}

	// Temporary: commented this timer because UESIM is not supporting
	/*if anType == models.ACCESSTYPE__3_GPP_ACCESS && ue.T3512Value != 0 {
		registrationAccept.T3512Value = nasType.NewT3512Value(nasMessage.RegistrationAcceptT3512ValueType)
		registrationAccept.T3512Value.SetLen(1)
		t3512 := nasConvert.GPRSTimer3ToNas(ue.T3512Value)
		registrationAccept.T3512Value.Octet = t3512
	}*/

	if anType == models.ACCESSTYPE_NON_3_GPP_ACCESS {
		registrationAccept.Non3GppDeregistrationTimerValue = nasType.NewNon3GppDeregistrationTimerValue(nasMessage.RegistrationAcceptNon3GppDeregistrationTimerValueType)
		registrationAccept.Non3GppDeregistrationTimerValue.SetLen(1)
		timerValue := nasConvert.GPRSTimer2ToNas(ue.Non3gppDeregistrationTimerValue)
		registrationAccept.Non3GppDeregistrationTimerValue.SetGPRSTimer2Value(timerValue)
	}

	// Temporary: commented this timer because UESIM is not supporting
	/*if ue.T3502Value != 0 {
		registrationAccept.T3502Value = nasType.NewT3502Value(nasMessage.RegistrationAcceptT3502ValueType)
		registrationAccept.T3502Value.SetLen(1)
		t3502 := nasConvert.GPRSTimer2ToNas(ue.T3502Value)
		registrationAccept.T3502Value.SetGPRSTimer2Value(t3502)
	}*/

	if ue.UESpecificDRX != nasMessage.DRXValueNotSpecified {
		registrationAccept.NegotiatedDRXParameters = nasType.NewNegotiatedDRXParameters(nasMessage.RegistrationAcceptNegotiatedDRXParametersType)
		registrationAccept.NegotiatedDRXParameters.SetLen(1)
		registrationAccept.SetDRXValue(ue.UESpecificDRX)
	}

	m.RegistrationAccept = registrationAccept

	payload, err := nas_security.Encode(ue, m, anType)
	if err != nil {
		return nil, err
	}

	// Lawful Interception IRI-POI: TS 33.128 clause 6.2.2.2.7 generates an
	// AMFIdentifierAssociation whenever a REGISTRATION ACCEPT or a CONFIGURATION UPDATE
	// (5G-GUTI) is sent to a target UE, "regardless of whether the ... procedure is
	// subsequently successfully completed or not". So every accept carrying a 5G-GUTI reports
	// one. Silent no-op unless LI is configured and the UE is a target.
	//
	// **Here rather than on SendRegistrationAccept, because that is not the only path that
	// sends one.** HandleInitialRegistration's non-3GPP branch calls this builder directly and
	// stores the result in ue.RegistrationAcceptForNon3GPPAccess for the N3IWF's answer. Every
	// accept is built here, and this is where the 5G-GUTI IE is placed. The record is made once
	// the accept has been built, not once it has been sent: an accept that is stored or that
	// finds no RanUe leaves a record for a 5G-GUTI the UE did not receive. That is deliberate:
	// the clause generates the record regardless of whether the procedure completes.
	if ue.GetGuti() != "" {
		liReportIdentifierAssociation(ue, true)
	}

	return payload, nil
}

func BuildConfigurationUpdateCommand(ue *context.AmfUe, anType models.AccessType,
	networkSlicingIndication *nasType.NetworkSlicingIndication,
) ([]byte, error) {
	m := nas.NewMessage()
	m.GmmMessage = nas.NewGmmMessage()
	m.GmmHeader.SetMessageType(nas.MsgTypeConfigurationUpdateCommand)

	configurationUpdateCommand := nasMessage.NewConfigurationUpdateCommand(0)
	configurationUpdateCommand.SetExtendedProtocolDiscriminator(nasMessage.Epd5GSMobilityManagementMessage)
	configurationUpdateCommand.SetSecurityHeaderType(nas.SecurityHeaderTypePlainNas)
	configurationUpdateCommand.SetSpareHalfOctet(0)
	configurationUpdateCommand.SetMessageType(nas.MsgTypeConfigurationUpdateCommand)

	if ue.ConfigurationUpdateIndication.Octet != 0 {
		configurationUpdateCommand.ConfigurationUpdateIndication = nasType.NewConfigurationUpdateIndication(nasMessage.ConfigurationUpdateCommandConfigurationUpdateIndicationType)
		configurationUpdateCommand.ConfigurationUpdateIndication = &ue.ConfigurationUpdateIndication
	}

	if networkSlicingIndication != nil {
		configurationUpdateCommand.NetworkSlicingIndication = nasType.NewNetworkSlicingIndication(nasMessage.ConfigurationUpdateCommandNetworkSlicingIndicationType)
		configurationUpdateCommand.NetworkSlicingIndication = networkSlicingIndication
	}

	if ue.GetGuti() != "" {
		gutiNas := nasConvert.GutiToNas(ue.GetGuti())
		configurationUpdateCommand.GUTI5G = &gutiNas
		configurationUpdateCommand.GUTI5G.SetIei(nasMessage.ConfigurationUpdateCommandGUTI5GType)
	}

	if registrationArea := ue.GetRegistrationArea(anType); len(registrationArea) > 0 {
		configurationUpdateCommand.TAIList = nasType.NewTAIList(nasMessage.ConfigurationUpdateCommandTAIListType)
		taiListNas := nasconv.TaiListToNas(registrationArea)
		configurationUpdateCommand.TAIList.SetLen(uint8(len(taiListNas)))
		configurationUpdateCommand.SetPartialTrackingAreaIdentityList(taiListNas)
	}

	if allowedNssai := ue.GetAllowedNssai(anType); len(allowedNssai) > 0 {
		configurationUpdateCommand.AllowedNSSAI = nasType.NewAllowedNSSAI(nasMessage.ConfigurationUpdateCommandAllowedNSSAIType)
		var buf []uint8
		for _, allowedSnssai := range allowedNssai {
			buf = append(buf, nasconv.SnssaiToNas(allowedSnssai.GetAllowedSnssai())...)
		}
		configurationUpdateCommand.AllowedNSSAI.SetLen(uint8(len(buf)))
		configurationUpdateCommand.AllowedNSSAI.SetSNSSAIValue(buf)
	}

	if len(ue.ConfiguredNssai) > 0 {
		configurationUpdateCommand.ConfiguredNSSAI = nasType.NewConfiguredNSSAI(nasMessage.ConfigurationUpdateCommandConfiguredNSSAIType)
		var buf []uint8
		for _, snssai := range ue.ConfiguredNssai {
			buf = append(buf, nasconv.SnssaiToNas(snssai.GetConfiguredSnssai())...)
		}
		configurationUpdateCommand.ConfiguredNSSAI.SetLen(uint8(len(buf)))
		configurationUpdateCommand.ConfiguredNSSAI.SetSNSSAIValue(buf)
	}

	if ue.NetworkSliceInfo != nil {
		if len(ue.NetworkSliceInfo.GetRejectedNssaiInPlmn()) != 0 || len(ue.NetworkSliceInfo.GetRejectedNssaiInTa()) != 0 {
			rejectedNssaiNas := nasconv.RejectedNssaiToNas(
				ue.NetworkSliceInfo.GetRejectedNssaiInPlmn(), ue.NetworkSliceInfo.GetRejectedNssaiInTa())
			configurationUpdateCommand.RejectedNSSAI = &rejectedNssaiNas
			configurationUpdateCommand.RejectedNSSAI.SetIei(nasMessage.ConfigurationUpdateCommandRejectedNSSAIType)
		}
	}

	// TODO: UniversalTimeAndLocalTimeZone
	if anType == models.ACCESSTYPE__3_GPP_ACCESS && ue.AmPolicyAssociation != nil &&
		ue.AmPolicyAssociation.HasServAreaRes() {
		partialServiceAreaList, err := nasconv.PartialServiceAreaListToNas(ue.PlmnId, ue.AmPolicyAssociation.GetServAreaRes())
		if err != nil {
			return nil, fmt.Errorf("encode configuration update service area list: %w", err)
		}
		configurationUpdateCommand.ServiceAreaList = nasType.NewServiceAreaList(nasMessage.ConfigurationUpdateCommandServiceAreaListType)
		configurationUpdateCommand.ServiceAreaList.SetLen(uint8(len(partialServiceAreaList)))
		configurationUpdateCommand.SetPartialServiceAreaList(partialServiceAreaList)
	}

	amfSelf := context.AMF_Self()
	if amfSelf.NetworkName.Full != "" {
		fullNetworkName := nasConvert.FullNetworkNameToNas(amfSelf.NetworkName.Full)
		configurationUpdateCommand.FullNameForNetwork = &fullNetworkName
		configurationUpdateCommand.FullNameForNetwork.SetIei(nasMessage.ConfigurationUpdateCommandFullNameForNetworkType)
	}

	if amfSelf.NetworkName.Short != "" {
		shortNetworkName := nasConvert.ShortNetworkNameToNas(amfSelf.NetworkName.Short)
		configurationUpdateCommand.ShortNameForNetwork = &shortNetworkName
		configurationUpdateCommand.ShortNameForNetwork.SetIei(nasMessage.ConfigurationUpdateCommandShortNameForNetworkType)
	}

	if ue.TimeZone != "" {
		localTimeZone := nasConvert.LocalTimeZoneToNas(ue.TimeZone)
		localTimeZone.SetIei(nasMessage.ConfigurationUpdateCommandLocalTimeZoneType)
		configurationUpdateCommand.LocalTimeZone = nasType.NewLocalTimeZone(nasMessage.ConfigurationUpdateCommandLocalTimeZoneType)
		configurationUpdateCommand.LocalTimeZone = &localTimeZone
	}

	if ue.TimeZone != "" {
		daylightSavingTime := nasConvert.DaylightSavingTimeToNas(ue.TimeZone)
		daylightSavingTime.SetIei(nasMessage.ConfigurationUpdateCommandNetworkDaylightSavingTimeType)
		configurationUpdateCommand.NetworkDaylightSavingTime = nasType.NewNetworkDaylightSavingTime(nasMessage.ConfigurationUpdateCommandNetworkDaylightSavingTimeType)
		configurationUpdateCommand.NetworkDaylightSavingTime = &daylightSavingTime
	}

	if len(ue.LadnInfo) > 0 {
		configurationUpdateCommand.LADNInformation = nasType.NewLADNInformation(nasMessage.ConfigurationUpdateCommandLADNInformationType)
		var buf []uint8
		for _, ladn := range ue.LadnInfo {
			ladnNas := nasconv.LadnToNas(ladn.Dnn, ladn.TaiLists)
			buf = append(buf, ladnNas...)
		}
		configurationUpdateCommand.LADNInformation.SetLen(uint16(len(buf)))
		configurationUpdateCommand.SetLADND(buf)
	}

	m.ConfigurationUpdateCommand = configurationUpdateCommand

	payload, err := m.PlainNasEncode()
	if err != nil {
		return nil, err
	}

	// Lawful Interception IRI-POI: a CONFIGURATION UPDATE COMMAND carrying the 5G-GUTI
	// reports an AMFIdentifierAssociation, as a REGISTRATION ACCEPT does (see
	// BuildRegistrationAccept and TS 33.128 clause 6.2.2.2.7) — without a sUCI, because this
	// procedure uses none.
	if configurationUpdateCommand.GUTI5G != nil {
		liReportIdentifierAssociation(ue, false)
	}

	return payload, nil
}
