// SPDX-FileCopyrightText: 2021 Open Networking Foundation <info@opennetworking.org>
// Copyright 2019 free5GC.org
//
// SPDX-License-Identifier: Apache-2.0
//

package nas_security

import (
	"encoding/hex"
	"fmt"
	"reflect"
	"sync"

	"github.com/omec-project/amf/context"
	"github.com/omec-project/amf/logger"
	"github.com/omec-project/amf/nasconv"
	"github.com/omec-project/nas/v2"
	"github.com/omec-project/nas/v2/nasConvert"
	"github.com/omec-project/nas/v2/nasMessage"
	"github.com/omec-project/nas/v2/security"
	"github.com/omec-project/openapi/v2/models"
)

var mutex sync.Mutex

func Encode(ue *context.AmfUe, msg *nas.Message, accessType models.AccessType) ([]byte, error) {
	if ue == nil {
		return nil, fmt.Errorf("amfUe is nil")
	}
	if msg == nil {
		return nil, fmt.Errorf("nas message is empty")
	}

	// Plain NAS message
	if !ue.SecurityContextAvailable {
		return msg.PlainNasEncode()
	} else {
		// security protected NAS Message
		// a security protected NAS message must be integrity protected, and ciphering is optional
		needCiphering := false
		switch msg.SecurityHeaderType {
		case nas.SecurityHeaderTypeIntegrityProtected:
			ue.NASLog.Debugln("security header type: Integrity Protected")
		case nas.SecurityHeaderTypeIntegrityProtectedAndCiphered:
			ue.NASLog.Debugln("security header type: Integrity Protected And Ciphered")
			needCiphering = true
		case nas.SecurityHeaderTypeIntegrityProtectedWithNew5gNasSecurityContext:
			ue.NASLog.Debugln("security header type: Integrity Protected With New 5G Security Context")
			ue.ULCount.Set(0, 0)
			ue.DLCount.Set(0, 0)
		default:
			return nil, fmt.Errorf("wrong security header type: 0x%0x", msg.SecurityHeaderType)
		}

		// encode plain nas first
		payload, err := msg.PlainNasEncode()
		if err != nil {
			return nil, fmt.Errorf("plain NAS encode error: %+v", err)
		}

		ue.NASLog.Debugf("plain payload: %+v", hex.Dump(payload))

		if needCiphering {
			ue.NASLog.Debugf("encrypt NAS message (algorithm: %+v, DLCount: 0x%0x)", ue.CipheringAlg, ue.DLCount.Get())
			ue.NASLog.Debugf("NAS ciphering key: %0x", ue.KnasEnc)
			if err = security.NASEncrypt(ue.CipheringAlg, ue.KnasEnc, ue.DLCount.Get(), GetBearerType(accessType),
				security.DirectionDownlink, payload); err != nil {
				return nil, fmt.Errorf("encrypt error: %+v", err)
			}
		}

		// add sequece number
		payload = append([]byte{ue.DLCount.SQN()}, payload[:]...)

		ue.NASLog.Debugf("calculate NAS MAC (algorithm: %+v, DLCount: 0x%0x)", ue.IntegrityAlg, ue.DLCount.Get())
		ue.NASLog.Debugf("NAS integrity key: %0x", ue.KnasInt)
		mutex.Lock()
		defer mutex.Unlock()
		mac32, err := security.NASMacCalculate(ue.IntegrityAlg, ue.KnasInt, ue.DLCount.Get(), GetBearerType(accessType),
			security.DirectionDownlink, payload)
		if err != nil {
			return nil, fmt.Errorf("MAC calcuate error: %+v", err)
		}
		// Add mac value
		ue.NASLog.Debugf("MAC: 0x%08x", mac32)
		payload = append(mac32, payload[:]...)

		// Add EPD and Security Type
		msgSecurityHeader := []byte{msg.ProtocolDiscriminator, msg.SecurityHeaderType}
		payload = append(msgSecurityHeader, payload[:]...)

		// Increase DL Count
		ue.DLCount.AddOne()
		return payload, nil
	}
}

func StmsiToGuti(buf [7]byte) (guti string) {
	amfSelf := context.AMF_Self()
	servedGuami := amfSelf.ServedGuamiList[0]

	tmpReginID := servedGuami.GetAmfId()[:2]
	amfID := hex.EncodeToString(buf[1:3])
	tmsi5G := hex.EncodeToString(buf[3:])

	plmnID := servedGuami.GetPlmnId()
	guti = plmnID.GetMcc() + plmnID.GetMnc() + tmpReginID + amfID + tmsi5G

	return
}

/*
fetch Guti if present incase of integrity protected Nas Message
*/
func FetchUeContextWithMobileIdentity(payload []byte) *context.AmfUe {
	if len(payload) < 2 {
		return nil
	}

	msg := new(nas.Message)
	msg.SecurityHeaderType = nas.GetSecurityHeaderType(payload) & 0x0f
	logger.CommLog.Debugf("securityHeaderType is %v", msg.SecurityHeaderType)
	switch msg.SecurityHeaderType {
	case nas.SecurityHeaderTypeIntegrityProtected:
		logger.CommLog.Infoln("security header type: Integrity Protected")
		if len(payload) <= 7 {
			logger.CommLog.Errorln("integrity protected NAS payload is too short")
			return nil
		}
		p := payload[7:]
		if err := msg.PlainNasDecode(&p); err != nil {
			return nil
		}
	case nas.SecurityHeaderTypePlainNas:
		logger.CommLog.Infoln("security header type: PlainNas Message")
		if err := msg.PlainNasDecode(&payload); err != nil {
			return nil
		}
	default:
		logger.CommLog.Infoln("security header type is not plain or integrity protected")
		return nil
	}
	if msg.GmmMessage == nil {
		logger.CommLog.Debugln("NAS message is not a 5GMM message")
		return nil
	}
	var ue *context.AmfUe = nil
	var guti string
	var guami models.Guami
	amfSelf := context.AMF_Self()
	if msg.GmmHeader.GetMessageType() == nas.MsgTypeRegistrationRequest {
		mobileIdentity5GSContents := msg.RegistrationRequest.GetMobileIdentity5GSContents()
		if len(mobileIdentity5GSContents) == 0 {
			logger.CommLog.Errorln("MobileIdentity5GSContents is empty in Registration Request")
			return nil
		}
		if nasMessage.MobileIdentity5GSType5gGuti == nasConvert.GetTypeOfIdentity(mobileIdentity5GSContents[0]) {
			guami, guti = nasconv.GutiToString(mobileIdentity5GSContents)
			logger.CommLog.Debugf("Guti received in Registration Request Message: %v", guti)
			if len(amfSelf.ServedGuamiList) == 0 {
				logger.CommLog.Warnln("no served GUAMI configured; clearing GUTI")
				guti = ""
			} else {
				guamiFound := false
				for _, servedGuami := range amfSelf.ServedGuamiList {
					if reflect.DeepEqual(guami, servedGuami) {
						guamiFound = true
						break
					}
				}
				if guamiFound {
					logger.CommLog.Debugln("GUAMI matched")
				} else {
					logger.CommLog.Debugln("GUAMI mismatch")
					guti = ""
				}
			}
		} else if nasMessage.MobileIdentity5GSTypeSuci == nasConvert.GetTypeOfIdentity(mobileIdentity5GSContents[0]) {
			suci, _, err := nasConvert.SuciToString(mobileIdentity5GSContents)
			if err != nil {
				logger.CommLog.Warnf("failed to decode SUCI from Registration Request mobile identity: %+v", err)
				return nil
			}
			// UeContext found based on SUCI which means context is exist in Network
			// (AMF) but not present in UE. Hence, AMF clear the existing context
			ue, _ = context.AMF_Self().AmfUeFindBySuci(suci)
			if ue != nil {
				ue.NASLog.Infof("UE Context derived from Suci: %v", suci)
				ue.SecurityContextAvailable = false
			}
			return ue
		}
	} else if msg.GmmHeader.GetMessageType() == nas.MsgTypeServiceRequest {
		mobileIdentity5GSContents := msg.TMSI5GS.Octet
		if len(amfSelf.ServedGuamiList) == 0 {
			logger.CommLog.Warnln("no served GUAMI configured; cannot derive GUTI from S-TMSI")
		} else if nasMessage.MobileIdentity5GSType5gSTmsi == nasConvert.GetTypeOfIdentity(mobileIdentity5GSContents[0]) {
			guti = StmsiToGuti(mobileIdentity5GSContents)
			logger.CommLog.Debugf("Guti derived from Service Request Message: %v", guti)
		}
	} else if msg.GmmHeader.GetMessageType() == nas.MsgTypeDeregistrationRequestUEOriginatingDeregistration {
		mobileIdentity5GSContents := msg.DeregistrationRequestUEOriginatingDeregistration.GetMobileIdentity5GSContents()
		if len(mobileIdentity5GSContents) == 0 {
			logger.CommLog.Errorln("MobileIdentity5GSContents is empty")
			return nil
		}
		if nasMessage.MobileIdentity5GSType5gGuti == nasConvert.GetTypeOfIdentity(mobileIdentity5GSContents[0]) {
			_, guti = nasconv.GutiToString(mobileIdentity5GSContents)
			logger.CommLog.Debugf("Guti received in Deregistraion Request Message: %v", guti)
		}
	}
	if guti != "" {
		ue, _ = context.AMF_Self().AmfUeFindByGuti(guti)
		if ue != nil {
			if msg.SecurityHeaderType == nas.SecurityHeaderTypePlainNas {
				ue.NASLog.Infof("UE Context derived from Guti but received in plain nas: %v", guti)
				return nil
			}
			ue.NASLog.Infof("UE Context derived from Guti: %v", guti)
			return ue
		} else {
			logger.CommLog.Warnf("UE Context not found from Guti: %v", guti)
		}
	}

	return nil
}

/*
payload either a security protected 5GS NAS message or a plain 5GS NAS message which
format is followed TS 24.501 9.1.1
*/
func Decode(ue *context.AmfUe, accessType models.AccessType, payload []byte) (*nas.Message, error) {
	if ue == nil {
		return nil, fmt.Errorf("amfUe is nil")
	}
	if len(payload) < 2 {
		return nil, fmt.Errorf("nas payload is too short")
	}

	msg := new(nas.Message)
	msg.SecurityHeaderType = nas.GetSecurityHeaderType(payload) & 0x0f
	ue.NASLog.Debugln("securityHeaderType is", msg.SecurityHeaderType)
	if msg.SecurityHeaderType == nas.SecurityHeaderTypePlainNas {
		// RRCEstablishmentCause 0 is for emergency service
		// SecurityContextAvailable first: this runs for every NAS message, and there is
		// no reason to take the UE lock when the cheap test already answers it. ranUe is
		// therefore non-nil only when the context is available.
		var ranUe *context.RanUe
		if ue.SecurityContextAvailable {
			ranUe = ue.GetRanUe(accessType)
			if ranUe == nil {
				// Refused, not decoded. Whether plain NAS may be accepted from a UE that holds a
				// security context turns on the RRC establishment cause, and the association
				// carrying it is gone -- so the one thing that could permit this message cannot
				// be established. Decoding it anyway read a missing association as an emergency
				// connection and accepted every message type, including the ones TS 24.501
				// subclause 4.4.4.3 withholds until NAS security is up.
				//
				// A missing association is a release that has already happened, not evidence of
				// an emergency. The caller logs this and drops the message, which also leaves the
				// security context alone: the non-emergency branch below clears it, and doing that
				// on a message this cannot place would let one unauthenticated packet cost a UE
				// its context.
				return nil, fmt.Errorf("plain NAS from a UE with a security context and no RAN association")
			}
		}

		if ranUe != nil && ranUe.RRCEstablishmentCause != "0" {
			ue.NASLog.Warnln("Received Plain NAS message")
			ue.MacFailed = false
			ue.SecurityContextAvailable = false
			if err := msg.PlainNasDecode(&payload); err != nil {
				return nil, err
			}

			if msg.GmmMessage == nil {
				return nil, fmt.Errorf("gmm message is nil")
			}

			// TS 24.501 4.4.4.3: Except the messages listed below, no NAS signalling messages shall be processed
			// by the receiving 5GMM entity in the AMF or forwarded to the 5GSM entity, unless the secure exchange
			// of NAS messages has been established for the NAS signalling connection
			switch msg.GmmHeader.GetMessageType() {
			case nas.MsgTypeRegistrationRequest:
				return msg, nil
			case nas.MsgTypeIdentityResponse:
				return msg, nil
			case nas.MsgTypeAuthenticationResponse:
				return msg, nil
			case nas.MsgTypeAuthenticationFailure:
				return msg, nil
			case nas.MsgTypeSecurityModeReject:
				return msg, nil
			case nas.MsgTypeDeregistrationRequestUEOriginatingDeregistration:
				return msg, nil
			case nas.MsgTypeDeregistrationAcceptUETerminatedDeregistration:
				return msg, nil
			default:
				return nil, fmt.Errorf(
					"UE can not send plain nas for non-emergency service when there is a valid security context")
			}
		} else {
			ue.MacFailed = false
			if err := msg.PlainNasDecode(&payload); err != nil {
				return nil, err
			}
			return msg, nil
		}
	} else { // Security protected NAS message
		// check payload lenth to prevent crash: 6 bytes of security header, the sequence
		// number, and at least one byte of plain NAS message
		if len(payload) <= 7 {
			return nil, fmt.Errorf("nas payload is too short")
		}

		securityHeader := payload[0:6]
		ue.NASLog.Debugln("securityHeader is", securityHeader)
		sequenceNumber := payload[6]
		ue.NASLog.Debugln("sequenceNumber", sequenceNumber)

		receivedMac32 := securityHeader[2:]
		// remove security Header except for sequece Number
		payload = payload[6:]

		// a security protected NAS message must be integrity protected, and ciphering is optional
		ciphered := false
		switch msg.SecurityHeaderType {
		case nas.SecurityHeaderTypeIntegrityProtected:
			ue.NASLog.Debugln("security header type: Integrity Protected")
		case nas.SecurityHeaderTypeIntegrityProtectedAndCiphered:
			ue.NASLog.Debugln("security header type: Integrity Protected And Ciphered")
			ciphered = true
		case nas.SecurityHeaderTypeIntegrityProtectedAndCipheredWithNew5gNasSecurityContext:
			ue.NASLog.Debugln("security header type: Integrity Protected And Ciphered With New 5G Security Context")
			ciphered = true
			ue.ULCount.Set(0, 0)
		default:
			return nil, fmt.Errorf("wrong security header type: 0x%0x", msg.SecurityHeaderType)
		}

		if ue.ULCount.SQN() > sequenceNumber {
			ue.NASLog.Debugf("set ULCount overflow")
			ue.ULCount.SetOverflow(ue.ULCount.Overflow() + 1)
		}
		ue.ULCount.SetSQN(sequenceNumber)

		ue.NASLog.Debugf("calculate NAS MAC (algorithm: %+v, ULCount: 0x%0x)", ue.IntegrityAlg, ue.ULCount.Get())
		ue.NASLog.Debugf("NAS integrity key: 0x%x", ue.KnasInt)
		mutex.Lock()
		defer mutex.Unlock()
		mac32, err := security.NASMacCalculate(ue.IntegrityAlg, ue.KnasInt, ue.ULCount.Get(), GetBearerType(accessType),
			security.DirectionUplink, payload)
		if err != nil {
			return nil, fmt.Errorf("MAC calcuate error: %+v", err)
		}

		if !reflect.DeepEqual(mac32, receivedMac32) {
			ue.NASLog.Warnf("NAS MAC verification failed(received: 0x%08x, expected: 0x%08x)", receivedMac32, mac32)
			ue.MacFailed = true
		} else {
			ue.NASLog.Debugf("cmac value: 0x%08x", mac32)
			ue.MacFailed = false
		}

		if ciphered {
			ue.NASLog.Debugf("decrypt NAS message (algorithm: %+v, ULCount: 0x%0x)", ue.CipheringAlg, ue.ULCount.Get())
			ue.NASLog.Debugf("NAS ciphering key: %0x", ue.KnasEnc)
			// decrypt payload without sequence number (payload[1])
			if err = security.NASEncrypt(ue.CipheringAlg, ue.KnasEnc, ue.ULCount.Get(), GetBearerType(accessType),
				security.DirectionUplink, payload[1:]); err != nil {
				return nil, fmt.Errorf("encrypt error: %+v", err)
			}
		}

		// remove sequece Number
		payload = payload[1:]
		if err = msg.PlainNasDecode(&payload); err != nil {
			return nil, err
		}

		/*
			integrity check failed, as per spec 24501 section 4.4.4.3 AMF shouldnt process or forward to SMF
			except below message types
		*/
		if ue.MacFailed {
			if msg.GmmMessage == nil {
				return nil, fmt.Errorf("mac verification for a non-5GMM nas message failed")
			}
			switch msg.GmmHeader.GetMessageType() {
			case nas.MsgTypeRegistrationRequest:
				return msg, nil
			case nas.MsgTypeIdentityResponse:
				return msg, nil
			case nas.MsgTypeAuthenticationResponse:
				return msg, nil
			case nas.MsgTypeAuthenticationFailure:
				return msg, nil
			case nas.MsgTypeSecurityModeReject:
				return msg, nil
			case nas.MsgTypeServiceRequest:
				return msg, nil
			case nas.MsgTypeDeregistrationRequestUEOriginatingDeregistration:
				return msg, nil
			case nas.MsgTypeDeregistrationAcceptUETerminatedDeregistration:
				return msg, nil
			default:
				return nil, fmt.Errorf("mac verification for the nas message [%v] failed", msg.GmmHeader.GetMessageType())
			}
		}

		return msg, nil
	}
}

func GetBearerType(accessType models.AccessType) uint8 {
	switch accessType {
	case models.ACCESSTYPE__3_GPP_ACCESS:
		return security.Bearer3GPP
	case models.ACCESSTYPE_NON_3_GPP_ACCESS:
		return security.BearerNon3GPP
	default:
		return security.OnlyOneBearer
	}
}
