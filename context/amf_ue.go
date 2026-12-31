// Copyright (C) 2022-2026 Intel Corporation
// SPDX-FileCopyrightText: 2021 Open Networking Foundation <info@opennetworking.org>
// Copyright 2019 free5GC.org
//
// SPDX-License-Identifier: Apache-2.0
//

package context

import (
	ctxt "context"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	gojson "github.com/goccy/go-json"
	"github.com/omec-project/amf/factory"
	"github.com/omec-project/amf/logger"
	"github.com/omec-project/amf/metrics"
	"github.com/omec-project/amf/protos/sdcoreAmfServer"
	"github.com/omec-project/nas/v2/nasMessage"
	"github.com/omec-project/nas/v2/nasType"
	"github.com/omec-project/nas/v2/security"
	"github.com/omec-project/ngap/v2/ngapType"
	"github.com/omec-project/openapi/v2/models"
	"github.com/omec-project/util/fsm"
	"github.com/omec-project/util/idgenerator"
	mi "github.com/omec-project/util/metricinfo"
	"github.com/omec-project/util/ueauth"
	"go.uber.org/zap"
)

type OnGoingProcedure string

const (
	OnGoingProcedureNothing      OnGoingProcedure = "Nothing"
	OnGoingProcedurePaging       OnGoingProcedure = "Paging"
	OnGoingProcedureN2Handover   OnGoingProcedure = "N2Handover"
	OnGoingProcedureRegistration OnGoingProcedure = "Registration"
	OnGoingProcedureAbort        OnGoingProcedure = "Abort"
)

const (
	NgRanCgiPresentNRCGI    int32 = 0
	NgRanCgiPresentEUTRACGI int32 = 1
)

const (
	RecommendRanNodePresentRanNode int32 = 0
	RecommendRanNodePresentTAI     int32 = 1
)

// GMM state for UE
const (
	Deregistered            fsm.StateType = "Deregistered"
	DeregistrationInitiated fsm.StateType = "DeregistrationInitiated"
	Authentication          fsm.StateType = "Authentication"
	SecurityMode            fsm.StateType = "SecurityMode"
	ContextSetup            fsm.StateType = "ContextSetup"
	Registered              fsm.StateType = "Registered"
)

type AmfUe struct {
	// Mutex sync.Mutex `json:"mutex,omitempty" yaml:"mutex" bson:"mutex,omitempty"`
	Mutex sync.Mutex `json:"-"`
	// identityMu guards the UE identity fields (Supi/Pei/Gpsi/Tmsi/Guti,
	// RegistrationType5GS and SuciRaw), the user-location and reachability fields the service
	// handlers read (RatType/Location/Tai/Reachability), and registeredAtProcedureStart,
	// so they can be read safely
	// from goroutines other than the one running the UE's NAS procedure (e.g. SBI
	// handlers, logging). Use the Get*/Set* accessors below; do not touch those
	// fields directly across goroutines. It is deliberately separate from Mutex
	// (which guards RanUe/CM state) so an accessor can never self-deadlock against a
	// Mutex holder. Keep this list current: a reader checking whether a field is
	// protected finds a definitive-looking enumeration, and one that has fallen
	// behind the code is how the next sweep concludes a shared field is unshared.
	identityMu sync.RWMutex `json:"-"`
	/* the AMF which serving this AmfUe now */
	// Not persisted. It points at the process-wide AMF context, which init() sets on
	// every UE, so serialising it wrote a copy of the whole singleton -- RanUePool,
	// NfService, the subscription tables -- into each UE document, and restoring one
	// decoded straight back into that live singleton: two restores at once are
	// "fatal error: concurrent map writes", and one alone silently overwrites the
	// running AMF's own state with a snapshot from whenever that UE was stored.
	ServingAMF *AMFContext `json:"-"` // never nil

	/* Gmm State */
	State map[models.AccessType]*fsm.State `json:"-"`
	// registeredAtProcedureStart holds, per access, whether the registration procedure
	// under way began from the Registered state. The UE is still registered during that
	// procedure although State has left Registered. See SetRegisteredAtProcedureStart.
	registeredAtProcedureStart map[models.AccessType]bool
	/* Registration procedure related context */
	RegistrationType5GS                uint8                           `json:"registrationType5GS,omitempty"`
	IdentityTypeUsedForRegistration    uint8                           `json:"identityTypeUsedForRegistration,omitempty"`
	RegistrationRequest                *nasMessage.RegistrationRequest `json:"registrationRequest,omitempty"`
	ServingAmfChanged                  bool                            `json:"servingAmfChanged,omitempty"`
	DeregistrationTargetAccessType     uint8                           `json:"deregistrationTargetAccessType,omitempty"` // only used when deregistration procedure is initialized by the network
	RegistrationAcceptForNon3GPPAccess []byte                          `json:"registrationAcceptForNon3GPPAccess,omitempty"`
	RetransmissionOfInitialNASMsg      bool                            `json:"retransmissionOfInitialNASMsg,omitempty"`
	/* Used for AMF relocation */
	TargetAmfProfile *models.NFProfileDiscovery `json:"targetAmfProfile,omitempty"`
	TargetAmfUri     string                     `json:"targetAmfUri,omitempty"`
	/* Ue Identity*/
	PlmnId models.PlmnId `json:"plmnId"`
	Suci   string        `json:"suci,omitempty"`
	// SuciRaw is the same identity in the octets the UE sent. Kept because the
	// formatted Suci string cannot be parsed back into the members TS 33.128's sUCI
	// record member requires without losing information — see amf/lawfulintercept.
	SuciRaw             []byte `json:"suciRaw,omitempty"`
	Supi                string `json:"supi,omitempty"`
	UnauthenticatedSupi bool   `json:"unauthenticatedSupi,omitempty"`
	Gpsi                string `json:"gpsi,omitempty"`
	Pei                 string `json:"pei,omitempty"`
	Tmsi                int32  `json:"tmsi,omitempty"` // 5G-Tmsi
	Guti                string `json:"guti,omitempty"`
	GroupID             string `json:"groupID,omitempty"`
	EBI                 int32  `json:"ebi,omitempty"`
	/* Ue Identity*/
	EventSubscriptionsInfo map[string]*AmfUeEventSubscription `json:"eventSubscriptionInfo,omitempty"`
	/* User Location*/
	RatType                  models.RatType      `json:"ratType,omitempty"`
	Location                 models.UserLocation `json:"location"`
	Tai                      models.Tai          `json:"tai"`
	LocationChanged          bool                `json:"locationChanged,omitempty"`
	LastVisitedRegisteredTai models.Tai          `json:"lastVisitedRegisteredTai"`
	TimeZone                 string              `json:"timezone,omitempty"`
	/* context about udm */
	UdmId                             string                                    `json:"udmId,omitempty"`
	NudmUECMUri                       string                                    `json:"nudmUECMUri,omitempty"`
	NudmSDMUri                        string                                    `json:"nudmSDMUri,omitempty"`
	SubscriptionDataValid             bool                                      `json:"subscriptionDataValid,omitempty"`
	Reachability                      models.UeReachability                     `json:"reachability,omitempty"`
	SubscribedData                    models.AccessAndMobilitySubscriptionData  `json:"subscribedData"`
	SmfSelectionData                  *models.SmfSelectionSubscriptionData      `json:"smfSelectionData,omitempty"`
	UeContextInSmfData                *models.UeContextInSmfData                `json:"ueContextInSmfData,omitempty"`
	TraceData                         *models.TraceData                         `json:"traceData,omitempty"`
	UdmGroupId                        string                                    `json:"udmGroupId,omitempty"`
	SubscribedNssai                   []models.SubscribedSnssai                 `json:"subscribeNssai,omitempty"`
	AccessAndMobilitySubscriptionData *models.AccessAndMobilitySubscriptionData `json:"accessAndMobilitySubscriptionData,omitempty"`
	/* contex abut ausf */
	AusfGroupId                       string                      `json:"ausfGroupId,omitempty"`
	AusfId                            string                      `json:"ausfId,omitempty"`
	AusfUri                           string                      `json:"ausfUri,omitempty"`
	RoutingIndicator                  string                      `json:"routingIndicator,omitempty"`
	AuthenticationCtx                 *models.UEAuthenticationCtx `json:"authenticationCtx,omitempty"`
	AuthFailureCauseSynchFailureTimes int                         `json:"authFailureCauseSynchFailureTimes,omitempty"`
	ABBA                              []uint8                     `json:"abba,omitempty"`
	Kseaf                             string                      `json:"kseaf,omitempty"`
	Kamf                              string                      `json:"kamf,omitempty"`
	/* context about PCF */
	PcfId                        string                    `json:"pcfId,omitempty"`
	PcfUri                       string                    `json:"pcfUri,omitempty"`
	PolicyAssociationId          string                    `json:"policyAssociationId,omitempty"`
	AmPolicyUri                  string                    `json:"amPolicyUri,omitempty"`
	AmPolicyAssociation          *models.PolicyAssociation `json:"amPolicyAssociation,omitempty"`
	RequestTriggerLocationChange bool                      `json:"requestTriggerLocationChange,omitempty"` // true if AmPolicyAssociation.Trigger contains REQUESTTRIGGER_LOC_CH
	ConfigurationUpdateMessage   []byte                    `json:"configurationUpdateMessage,omitempty"`
	/* UeContextForHandover*/
	HandoverNotifyUri string `json:"handoverNotifyUri,omitempty"`
	/* N1N2Message */
	N1N2MessageIDGenerator          *idgenerator.IDGenerator `json:"n1n2MessageIDGenerator,omitempty"`
	N1N2Message                     *N1N2Message             `json:"-"`
	N1N2MessageSubscribeIDGenerator *idgenerator.IDGenerator `json:"n1n2MessageSubscribeIDGenerator,omitempty"`
	// map[int64]models.UeN1N2InfoSubscriptionCreateData; use n1n2MessageSubscriptionID as key
	N1N2MessageSubscription sync.Map `json:"n1n2MessageSubscription"`
	/* Pdu Sesseion context */
	SmContextList sync.Map `json:"-"` // map[int32]*SmContext, pdu session id as key
	/* Related Context*/
	//RanUe map[models.AccessType]*RanUe `json:"ranUe,omitempty" yaml:"ranUe" bson:"ranUe,omitempty"`
	RanUe map[models.AccessType]*RanUe `json:"ranUe,omitempty"`
	/* other */
	OnGoing                       map[models.AccessType]*OnGoingProcedureWithPrio `json:"onGoing,omitempty"`
	UeRadioCapability             string                                          `json:"ueRadioCapability,omitempty"` // OCTET string
	Capability5GMM                nasType.Capability5GMM                          `json:"capability5GMM"`
	ConfigurationUpdateIndication nasType.ConfigurationUpdateIndication           `json:"configurationUpdateIndication"`
	/* context related to Paging */
	UeRadioCapabilityForPaging                 *UERadioCapabilityForPaging                 `json:"ueRadioCapabilityForPaging,omitempty"`
	InfoOnRecommendedCellsAndRanNodesForPaging *InfoOnRecommendedCellsAndRanNodesForPaging `json:"infoOnRecommendedCellsAndRanNodesForPaging,omitempty"`
	UESpecificDRX                              uint8                                       `json:"ueSpecificDRX,omitempty"`
	/* Security Context */
	SecurityContextAvailable bool                         `json:"securityContextAvailable,omitempty"`
	UESecurityCapability     nasType.UESecurityCapability `json:"ueSecurityCapability"` // for security command
	NgKsi                    models.NgKsi                 `json:"ngKsi"`
	MacFailed                bool                         `json:"macFailed,omitempty"` // set to true if the integrity check of current NAS message is failed
	KnasInt                  [16]uint8                    `json:"knasInt,omitempty"`   // 16 byte
	KnasEnc                  [16]uint8                    `json:"knasEnc,omitempty"`   // 16 byte
	Kgnb                     []uint8                      `json:"kgnb,omitempty"`      // 32 byte
	Kn3iwf                   []uint8                      `json:"kn3iwf,omitempty"`    // 32 byte
	NH                       []uint8                      `json:"nh,omitempty"`        // 32 byte
	NCC                      uint8                        `json:"ncc,omitempty"`       // 0..7
	// ULCount                  security.Count               `json:"ulCount,omitempty" yaml:"ulCount" bson:"ulCount,omitempty"`
	// DLCount                  security.Count               `json:"dlCount,omitempty" yaml:"dlCount" bson:"dlCount,omitempty"`
	ULCount      security.Count `json:"-"`
	DLCount      security.Count `json:"-"`
	CipheringAlg uint8          `json:"cipheringAlg,omitempty"`
	IntegrityAlg uint8          `json:"integrityAlg,omitempty"`
	/* Registration Area */
	RegistrationArea map[models.AccessType][]models.Tai `json:"registrationArea,omitempty"`
	LadnInfo         []LADN                             `json:"ladnInfo,omitempty"`
	/* Network Slicing related context and Nssf */
	NssfId                            string                                       `json:"nssfId,omitempty"`
	NssfUri                           string                                       `json:"nssfUri,omitempty"`
	NetworkSliceInfo                  *models.AuthorizedNetworkSliceInfo           `json:"networkSliceInfo,omitempty"`
	AllowedNssai                      map[models.AccessType][]models.AllowedSnssai `json:"allowedNssai,omitempty"`
	ConfiguredNssai                   []models.ConfiguredSnssai                    `json:"configuredNssai,omitempty"`
	NetworkSlicingSubscriptionChanged bool                                         `json:"networkSlicingSubscriptionChanged,omitempty"`
	/* T3513(Paging) */
	T3513 *Timer `json:"t3513Value,omitempty"` // for paging
	/* T3565(Notification) */
	T3565 *Timer `json:"t3565Value,omitempty"` // for NAS Notification
	// t3560 holds, for each access, the timer that retransmits the AUTHENTICATION REQUEST or
	// SECURITY MODE COMMAND sent over it. Use GetT3560, SetT3560 and StopT3560. Not persisted: a
	// timer does not outlive the process that runs it.
	t3560 map[models.AccessType]*Timer
	/* T3550 (for registration accept retransmission) */
	T3550 *Timer `json:"t3550Value,omitempty"`
	// T3550AccessType is the access whose REGISTRATION ACCEPT T3550 guards. There is one T3550
	// per UE, so a context setup failure, an INITIAL CONTEXT SETUP FAILURE or a REGISTRATION
	// COMPLETE on one access stops it only if it is that access's.
	T3550AccessType models.AccessType `json:"-"`
	/* T3522 (for deregistration request) */
	T3522 *Timer `json:"t3522Value,omitempty"`
	/* Ue Context Release Cause */
	ReleaseCause map[models.AccessType]*CauseAll `json:"releaseCause,omitempty"`
	/* T3502 (Assigned by AMF, and used by UE to initialize registration procedure) */
	T3502Value                      int `json:"t3502Value,omitempty"`                      // Second
	T3512Value                      int `json:"t3512Value,omitempty"`                      // default 54 min
	Non3gppDeregistrationTimerValue int `json:"non3gppDeregistrationTimerValue,omitempty"` // default 54 min

	// AmfInstanceName and Ip
	AmfInstanceName string        `json:"amfInstanceName,omitempty"`
	AmfInstanceIp   string        `json:"amfInstanceIp,omitempty"`
	EventChannel    *EventChannel `json:"-"`
	// removed is set by Remove, under Mutex. A channel created afterwards is created
	// stopped, so a caller still holding this UE cannot start a goroutine that nothing
	// would ever stop.
	removed bool
	// logger
	// NASLog      *logrus.Entry `json:"nasLog,omitempty" yaml:"nasLog" bson:"nasLog,omitempty"`
	// GmmLog      *logrus.Entry `json:"gmmLog,omitempty" yaml:"gmmLog" bson:"gmmLog,omitempty"`
	// TxLog       *logrus.Entry `json:"txLog,omitempty" yaml:"txLog" bson:"txLog,omitempty"`
	// ProducerLog *logrus.Entry `json:"producerLog,omitempty" yaml:"producerLog" bson:"producerLog,omitempty"`
	NASLog      *zap.SugaredLogger `json:"-"`
	GmmLog      *zap.SugaredLogger `json:"-"`
	TxLog       *zap.SugaredLogger `json:"-"`
	ProducerLog *zap.SugaredLogger `json:"-"`
}

// serialisablePendingMessage copies a pending N1N2 message into a form that can be
// stored and read back.
//
// Two things went wrong here before. It shared the live JsonData pointer and then
// replaced its containers with empty ones, so storing a context **destroyed** the
// pending message it was storing -- the copy-back that followed only ever copied the
// empty container onto itself. And the empty containers it wrote carried empty 3GPP
// enum values, which the strict decoders reject, so the whole stored context became
// undecodable: the AMF reported a UE that was present in the database as absent, and
// answered 404 to a request to page it.
//
// So: copy rather than share, and omit a container that has no content rather than
// writing one the reader will refuse.
func serialisablePendingMessage(pending *N1N2Message) *N1N2Message {
	if pending == nil {
		return nil
	}

	stored := *pending

	reqData, ok := pending.Request.GetJsonDataOk()
	if !ok {
		return &stored
	}

	jsonData := *reqData

	jsonData.N1MessageContainer = nil
	if src, ok := reqData.GetN1MessageContainerOk(); ok && src.GetN1MessageClass() != "" {
		jsonData.SetN1MessageContainer(*src)
	}

	jsonData.N2InfoContainer = nil
	if src, ok := reqData.GetN2InfoContainerOk(); ok && src.GetN2InformationClass() != "" {
		jsonData.SetN2InfoContainer(*src)
	}

	stored.Request.SetJsonData(jsonData)

	return &stored
}

func (ue *AmfUe) MarshalJSON() ([]byte, error) {
	// The encoder walks maps that other goroutines write while holding this very
	// mutex -- RanUe is written by AttachRanUe and DetachRanUe -- so marshalling them
	// unguarded ends the process with "concurrent map iteration and map write", which
	// takes every UE on this AMF with it. Being on the UE's own EventChannel
	// goroutine is not protection: the writers run on other goroutines.
	//
	// Safe to take here: no caller holds it. StoreContextInDB is reached from the gmm
	// and ngap handlers, context/db.go's own locking is a separate package-level
	// mutex, and nothing in this function calls back into a method that locks.
	ue.Mutex.Lock()
	defer ue.Mutex.Unlock()

	// And identityMu, because the alias below hands the whole struct to the encoder,
	// including the fields that lock guards. Guarding their accessors is not enough while
	// something walks them directly: a store running against a registration's SetTai or
	// SetLocation races on the same words. Order is ue.Mutex then identityMu, and nothing
	// takes them the other way round - the identity accessors take identityMu alone and
	// call nothing that locks.
	ue.identityMu.RLock()
	defer ue.identityMu.RUnlock()

	type Alias AmfUe
	stateVal := make(map[models.AccessType]string)
	smCtxListVal := make(map[string]SmContext)
	var ranUeNgapIDVal, amfUeNgapIDVal int64
	var gnbId string
	if ranUe := ue.RanUe[models.ACCESSTYPE__3_GPP_ACCESS]; ranUe != nil {
		ranUeNgapIDVal = ranUe.RanUeNgapId
		amfUeNgapIDVal = ranUe.AmfUeNgapId

		// Guarded: a RanUe exists before it is attached to a RAN, and one restored from
		// the database may have no live RAN at all. Storing such a context used to
		// panic here.
		if ranUe.Ran != nil {
			gnbId = ranUe.Ran.GnbId
		}
	}

	for access, state := range ue.State {
		stateVal[access] = string(state.Current())
	}
	n1n2MsgPtr := serialisablePendingMessage(ue.N1N2Message)

	ue.SmContextList.Range(func(key, val any) bool {
		smContext := val.(*SmContext)
		pduSessId := smContext.PduSessionID()
		newSmCtx := NewSmContext(pduSessId)
		newSmCtx.SetPduSessionID(smContext.PduSessionID())
		newSmCtx.SetSmContextRef(smContext.SmContextRef())
		newSmCtx.SetSmfUri(smContext.SmfUri())
		newSmCtx.SetSmfID(smContext.SmfID())
		newSmCtx.SetSnssai(smContext.Snssai())
		newSmCtx.SetDnn(smContext.Dnn())
		newSmCtx.SetAccessType(smContext.AccessType())
		newSmCtx.SetHSmfID(smContext.HSmfID())
		newSmCtx.SetVSmfID(smContext.VSmfID())
		newSmCtx.SetNsInstance(smContext.NsInstance())

		pduSessIdStr := strconv.FormatInt(int64(pduSessId), 10)
		smCtxListVal[pduSessIdStr] = *newSmCtx
		return true
	})

	customAmfUe := CustomFieldsAmfUe{
		State:       stateVal,
		SmCtxList:   smCtxListVal,
		ULCount:     ue.ULCount.Get(),
		DLCount:     ue.DLCount.Get(),
		RanUeNgapId: ranUeNgapIDVal,
		AmfUeNgapId: amfUeNgapIDVal,
		N1N2Message: n1n2MsgPtr,
		RanId:       gnbId,
	}

	return gojson.Marshal(&struct {
		CustomAmfUe CustomFieldsAmfUe `json:"customFieldsAmfUe"`
		*Alias
	}{
		CustomAmfUe: customAmfUe,
		Alias:       (*Alias)(ue),
	})
}

func (ue *AmfUe) UnmarshalJSON(data []byte) error {
	type Alias AmfUe
	auxCustom := &struct {
		CustomAmfUe CustomFieldsAmfUe `json:"customFieldsAmfUe"`
		*Alias
	}{
		Alias: (*Alias)(ue),
	}
	if err := gojson.Unmarshal(data, &auxCustom); err != nil {
		logger.ContextLog.Errorln("AMFUe Unmarshal failed : ", err)
		return err
	}

	aux := auxCustom.CustomAmfUe
	ran, ok := AMF_Self().AmfRanFindByGnbId(aux.RanId)
	if !ok {
		logger.ContextLog.Warnln("Ran Connection is not Exist with GnbID: ", aux.RanId)
	}
	for index, states := range aux.State {
		ue.State[index] = fsm.NewState(fsm.StateType(states))
	}
	// A RanUe in the document for an access other than 3GPP is kept only if its RAN is of that
	// access: a genuine one is keyed by its own RAN's type. An AMF that predates this change
	// invented one at every restore, with the 3GPP RAN or none, and stored it with the context.
	// Restoring that again would bring back what the rest of this function no longer creates --
	// and for an idle UE, whose custom fields no longer match it, with ids that may now belong
	// to another UE.
	for anType, ranUe := range ue.RanUe {
		if anType == models.ACCESSTYPE__3_GPP_ACCESS {
			continue
		}
		if ranUe == nil || ranUe.Ran == nil || ranUe.Ran.AccessType() != anType {
			delete(ue.RanUe, anType)
		}
	}
	// The custom fields describe the 3GPP RanUe alone -- MarshalJSON takes them from it -- so
	// only that RanUe takes them, and only it is created when the document holds none: an idle
	// UE is stored without one, and DbFetch restores no UE without a 3GPP RanUe. A RanUe for
	// any other access comes only from the document. Creating one would put the UE on an access
	// it is not on, with the 3GPP RanUe's ids: a deregistration then read the other access as
	// still in use, and Remove released the shared id twice.
	if _, ok := aux.State[models.ACCESSTYPE__3_GPP_ACCESS]; ok {
		ranUe := ue.RanUe[models.ACCESSTYPE__3_GPP_ACCESS]
		if ranUe == nil {
			ranUe = &RanUe{}
			ue.RanUe[models.ACCESSTYPE__3_GPP_ACCESS] = ranUe
		}
		ranUe.RanUeNgapId = aux.RanUeNgapId
		ranUe.AmfUeNgapId = aux.AmfUeNgapId
		if ran != nil {
			ranUe.Ran = ran
		}
	}
	for _, ranUe := range ue.RanUe {
		if ranUe != nil {
			ranUe.Log = logger.NgapLog.With(logger.FieldAmfUeNgapID, fmt.Sprintf("AMF_UE_NGAP_ID:%d", ranUe.AmfUeNgapId))
		}
	}
	for key, val := range aux.SmCtxList {
		keyVal, err := strconv.ParseInt(key, 10, 32)
		if err != nil {
			logger.ContextLog.Errorf("Error parsing int from %s: %v", key, err)
		}
		ue.StoreSmContext(int32(keyVal), &val)
	}
	sqn := uint8(aux.ULCount & 0x000000ff)
	overflow := uint16((aux.ULCount & 0x00ffff00) >> 8)
	ue.ULCount.Set(overflow, sqn)
	sqn = uint8(aux.DLCount & 0x000000ff)
	overflow = uint16((aux.DLCount & 0x00ffff00) >> 8)
	ue.DLCount.Set(overflow, sqn)
	ue.N1N2Message = aux.N1N2Message
	return nil
}

type InterfaceType uint8

const (
	NgapMessage InterfaceType = iota
	SbiMessage
	NasMessage
)

type InterfaceMsg any

/*type InterfaceMsg struct {
	AnType        models.AccessType
	NasMsg        []byte
	ProcedureCode int64
	NgapMsg       *ngapType.NGAPPDU
	Ran           *AmfRan
	//MsgType is Nas or Sbi interface msg
	IntfType InterfaceType
}*/

type NasMsg struct {
	AnType        models.AccessType
	NasMsg        []byte
	ProcedureCode int64
	Context       ctxt.Context
	// Handler runs the message. It travels with the message rather than being set on the
	// UE's event channel, where the dispatcher rewrote it for every message while the
	// channel's goroutine read it.
	Handler func(*AmfUe, NasMsg)
}

type NgapMsg struct {
	SctplbMsg *sdcoreAmfServer.SctplbMessage
	NgapMsg   *ngapType.NGAPPDU
	Ran       *AmfRan
	// Handler runs the message; see NasMsg.Handler.
	Handler func(*AmfUe, NgapMsg)
}

type SbiResponseMsg struct {
	RespData       any
	LocationHeader string
	ProblemDetails any
	TransferErr    any
}

type SbiMsg struct {
	Msg         any
	UeContextId string
	ReqUri      string
	// Handler runs the message. It travels with the message, rather than being set on
	// the UE's event channel, so that requests queued for one UE each run their own.
	Handler func(ctx ctxt.Context, s1, s2 string, msg any) (any, string, any, any)

	Result chan SbiResponseMsg
}

type ConfigMsg struct {
	Msg  any
	Supi string
	Sst  string
	Sd   string
}

// MarshalJSON reads the report counter atomically, so persisting one UE's context does not
// race a report raised for another UE of the same any-UE subscription -- they share the
// counter, and the encoder would otherwise dereference it directly. The alias keeps the
// document shape exactly as the default marshaller produced it.
func (subscription AmfUeEventSubscription) MarshalJSON() ([]byte, error) {
	type alias AmfUeEventSubscription

	copied := alias(subscription)

	if subscription.RemainReports != nil {
		remaining := atomic.LoadInt32(subscription.RemainReports)
		copied.RemainReports = &remaining
	}

	return gojson.Marshal(copied)
}

type AmfUeEventSubscription struct {
	Timestamp         time.Time
	AnyUe             bool
	RemainReports     *int32
	EventSubscription *models.ExtAmfEventSubscription
}

type N1N2Message struct {
	Request     models.N1N2MessageTransferRequest
	Status      models.N1N2MessageTransferCause
	ResourceUri string
	// N1Msg and N2Info hold the payloads as they were when the message was stored.
	// Request carries the JSON data only: its multipart files are removed once the
	// transfer is answered. A message stored before that may still hold binary
	// fields, readers the transfer procedure has already drained.
	N1Msg  []byte
	N2Info []byte
	// FailureCause is set once the message is not to be delivered any more: it is pending only until
	// its sender has been told of the failure, with this cause.
	FailureCause models.N1N2MessageTransferCause `json:",omitempty"`
	// Notifying is set while a notification of that failure is waiting for its answer.
	Notifying bool `json:"-"`
}

// Payloads returns the N1 message and N2 information of a pending message.
//
// The bytes captured at storage time are authoritative. Reading Request's binary
// fields again returns zero bytes and no error, because the transfer procedure
// consumed them before storing the message: that is how a paged UE came back and
// received a PDU Session Resource Setup carrying an empty transfer, leaving it
// connected with no user plane and nothing in the log to say why. Reading the
// fields is kept as a fallback for a message that predates the captured bytes,
// and a container declared without content is now an error rather than an empty
// item on the wire.
func (m *N1N2Message) Payloads() ([]byte, []byte, error) {
	n1Msg, n2Info := m.N1Msg, m.N2Info

	if len(n1Msg) == 0 {
		if f := m.Request.GetBinaryDataN1Message(); f != nil {
			b, err := io.ReadAll(f)
			if err != nil {
				return nil, nil, fmt.Errorf("read stored N1 message: %w", err)
			}

			n1Msg = b
		}
	}

	if len(n2Info) == 0 {
		if f := m.Request.GetBinaryDataN2Information(); f != nil {
			b, err := io.ReadAll(f)
			if err != nil {
				return nil, nil, fmt.Errorf("read stored N2 information: %w", err)
			}

			n2Info = b
		}
	}

	if reqData, ok := m.Request.GetJsonDataOk(); ok {
		if reqData.HasN1MessageContainer() && len(n1Msg) == 0 {
			return nil, nil, errors.New("N1MessageContainer present but BinaryDataN1Message is missing")
		}

		if reqData.HasN2InfoContainer() && len(n2Info) == 0 {
			return nil, nil, errors.New("N2InfoContainer present but BinaryDataN2Information is missing")
		}
	}

	return n1Msg, n2Info, nil
}

type OnGoingProcedureWithPrio struct {
	Procedure OnGoingProcedure
	Ppi       int32 // Paging priority
}

type UERadioCapabilityForPaging struct {
	NR    string // OCTET string
	EUTRA string // OCTET string
}

// TS 38.413 9.3.1.100
type InfoOnRecommendedCellsAndRanNodesForPaging struct {
	RecommendedCells    []RecommendedCell  // RecommendedCellsForPaging
	RecommendedRanNodes []RecommendRanNode // RecommendedRanNodesForPaging
}

// TS 38.413 9.3.1.71
type RecommendedCell struct {
	NgRanCGI         NGRANCGI
	TimeStayedInCell *int64
}

// TS 38.413 9.3.1.101
type RecommendRanNode struct {
	Present         int32
	GlobalRanNodeId *models.GlobalRanNodeId
	Tai             *models.Tai
}

type NGRANCGI struct {
	Present  int32
	NRCGI    *models.Ncgi
	EUTRACGI *models.Ecgi
}

func (ue *AmfUe) init() {
	ue.ServingAMF = AMF_Self()
	ue.State = make(map[models.AccessType]*fsm.State)
	ue.State[models.ACCESSTYPE__3_GPP_ACCESS] = fsm.NewState(Deregistered)
	ue.State[models.ACCESSTYPE_NON_3_GPP_ACCESS] = fsm.NewState(Deregistered)
	ue.UnauthenticatedSupi = true
	ue.EventSubscriptionsInfo = make(map[string]*AmfUeEventSubscription)
	ue.RanUe = make(map[models.AccessType]*RanUe)
	ue.RegistrationArea = make(map[models.AccessType][]models.Tai)
	ue.AllowedNssai = make(map[models.AccessType][]models.AllowedSnssai)
	ue.N1N2MessageIDGenerator = idgenerator.NewGenerator(1, 2147483647)
	ue.N1N2MessageSubscribeIDGenerator = idgenerator.NewGenerator(1, 2147483647)
	ue.OnGoing = make(map[models.AccessType]*OnGoingProcedureWithPrio)
	ue.OnGoing[models.ACCESSTYPE_NON_3_GPP_ACCESS] = new(OnGoingProcedureWithPrio)
	ue.OnGoing[models.ACCESSTYPE_NON_3_GPP_ACCESS].Procedure = OnGoingProcedureNothing
	ue.OnGoing[models.ACCESSTYPE__3_GPP_ACCESS] = new(OnGoingProcedureWithPrio)
	ue.OnGoing[models.ACCESSTYPE__3_GPP_ACCESS].Procedure = OnGoingProcedureNothing
	ue.ReleaseCause = make(map[models.AccessType]*CauseAll)
	ue.AmfInstanceName = os.Getenv("HOSTNAME")
	ue.AmfInstanceIp = os.Getenv("POD_IP")
	// ue.TransientInfo = make(chan AmfUeTransientInfo, 10)
	ue.GmmLog = logger.GmmLog
	ue.NASLog = logger.NasLog
	ue.TxLog = logger.GmmLog
	ue.ProducerLog = logger.ProducerLog
}

// UeIdentity is a consistent snapshot of a UE's identity fields, taken under
// identityMu. Consumers running on a goroutine other than the UE's NAS procedure
// (SBI handlers, logging, the LI start-of-interception scan, …) must read the
// identity via IdentitySnapshot or the Get* accessors rather than touching the
// fields directly, which races the NAS writers (Set* accessors).
type UeIdentity struct {
	Supi                string
	Pei                 string
	Gpsi                string
	Guti                string
	Tmsi                int32
	RegistrationType5GS uint8

	// SuciRaw is the 5GS mobile identity as the UE sent it, kept in its octet form
	// rather than as the formatted Suci string. TS 33.128's sUCI is a SEQUENCE of six
	// members, and recovering them from the string is lossy — the routing indicator's
	// leading zeros are gone and the scheme output has been through a nibble swap.
	// Cleared when the UE registers by another identity, a 5G-GUTI in the common case,
	// so the records of that registration report the SUCI as unavailable.
	SuciRaw []byte

	// TaiList is the 3GPP-access registration area, which is what TS 33.128 means by
	// fiveGSTAIList: "tracking areas associated with the registration area within
	// which the UE is current registered". Not the serving TAI, which the AMF also
	// holds. Only the 3GPP-access area is snapshotted, so a UE registered over
	// non-3GPP access reports none — including one that was registered over 3GPP
	// access too and has deregistered from it (see IdentitySnapshot).
	TaiList []models.Tai

	// RatType backs the AMF's own rATType. The SMF reports its own from SMContext.
	RatType models.RatType

	// NrLocation is the tracking area and NR cell the RAN last reported for the UE in NGAP's
	// User Location Information, nil when there is none or when the RAN's latest report was
	// from an E-UTRA cell. TS 33.128 encodes a location the AMF takes from NGAP as
	// Location.locationInfo.userLocation, of which util's li/iri models only the NR form.
	NrLocation *NrCellLocation

	// Connected3gpp is whether the UE held a live N2 connection over 3GPP access when the
	// snapshot was taken (HasLiveRanConnection), so that NrLocation is the RAN's current
	// report rather than the last one before the UE went idle or the AMF restarted.
	Connected3gpp bool
}

// NrCellLocation is the tracking area and NR cell global identity of an NR user location.
type NrCellLocation struct {
	Tai  models.Tai
	Ncgi models.Ncgi
}

// nrCellLocation copies the NR half of a user location, or returns nil when there is none or
// when an E-UTRA report is the newer of the two. A RanUe's location keeps each RAT's last
// report, so a UE that moved from an NR cell to an E-UTRA one would otherwise go on reporting
// the NR cell it left. Caller holds identityMu.
func nrCellLocation(loc models.UserLocation) *NrCellLocation {
	nr, ok := loc.GetNrLocationOk()
	if !ok {
		return nil
	}
	ncgi, _ := nr.GetNcgiOk()
	if ncgi.GetNrCellId() == "" {
		return nil
	}
	if eutra, ok := loc.GetEutraLocationOk(); ok && eutra.HasUeLocationTimestamp() &&
		(!nr.HasUeLocationTimestamp() || eutra.GetUeLocationTimestamp().After(nr.GetUeLocationTimestamp())) {
		return nil
	}

	tai, _ := nr.GetTaiOk()
	return &NrCellLocation{
		Tai:  *models.NewTai(tai.GetPlmnId(), tai.GetTac()),
		Ncgi: *models.NewNcgi(ncgi.GetPlmnId(), ncgi.GetNrCellId()),
	}
}

// IdentitySnapshot returns a consistent copy of ue's identity fields.
//
// The registration area is guarded by Mutex, not identityMu, so it is copied first and
// under its own lock. Taken before identityMu rather than inside it: MarshalJSON holds
// Mutex while it reads identity fields, and nesting the two here in the other order
// would invert that.
//
// The 3GPP area is left out while 3GPP access is Deregistered. The area is allocated
// during a registration and is not cleared when that access deregisters, so a UE still
// registered over non-3GPP access keeps the 3GPP area it left; reporting it would name
// tracking areas the UE is no longer registered in. The area is filtered on this one
// state, not cleared: a registration under way keeps it, so its records report the area
// that registration allocated, and a UE registering over 3GPP access again reports its
// earlier area from authentication until the new one is allocated at ContextSetup.
func (ue *AmfUe) IdentitySnapshot() UeIdentity {
	var taiList []models.Tai
	// A UE without a 3GPP state machine is one built by a test; init gives every UE both.
	if st := ue.State[models.ACCESSTYPE__3_GPP_ACCESS]; st == nil || !st.Is(Deregistered) {
		taiList = ue.GetRegistrationArea(models.ACCESSTYPE__3_GPP_ACCESS)
	}
	// Also under Mutex, and for the same reason taken before identityMu. A live connection, not
	// CmConnect's RanUe: a context restored from the database carries a RanUe whether or not the
	// UE was connected, and its location is then the last one known, not the current one.
	connected := ue.HasLiveRanConnection(models.ACCESSTYPE__3_GPP_ACCESS)

	ue.identityMu.RLock()
	defer ue.identityMu.RUnlock()
	return UeIdentity{
		Supi:                ue.Supi,
		Pei:                 ue.Pei,
		Gpsi:                ue.Gpsi,
		Guti:                ue.Guti,
		Tmsi:                ue.Tmsi,
		RegistrationType5GS: ue.RegistrationType5GS,
		SuciRaw:             append([]byte(nil), ue.SuciRaw...),
		TaiList:             taiList,
		RatType:             ue.RatType,
		NrLocation:          nrCellLocation(ue.Location),
		Connected3gpp:       connected,
	}
}

// Identity-field accessors. Reads take a shared lock; writes take an exclusive
// lock. They guard only the identity fields via identityMu and never take
// ue.Mutex, so they are safe to call from code already holding ue.Mutex.

func (ue *AmfUe) GetSupi() string {
	ue.identityMu.RLock()
	defer ue.identityMu.RUnlock()
	return ue.Supi
}

func (ue *AmfUe) GetPei() string { ue.identityMu.RLock(); defer ue.identityMu.RUnlock(); return ue.Pei }

func (ue *AmfUe) GetGpsi() string {
	ue.identityMu.RLock()
	defer ue.identityMu.RUnlock()
	return ue.Gpsi
}

func (ue *AmfUe) GetGuti() string {
	ue.identityMu.RLock()
	defer ue.identityMu.RUnlock()
	return ue.Guti
}

func (ue *AmfUe) GetTmsi() int32 {
	ue.identityMu.RLock()
	defer ue.identityMu.RUnlock()
	return ue.Tmsi
}

func (ue *AmfUe) GetRegistrationType5GS() uint8 {
	ue.identityMu.RLock()
	defer ue.identityMu.RUnlock()
	return ue.RegistrationType5GS
}

func (ue *AmfUe) SetSupi(v string) { ue.identityMu.Lock(); ue.Supi = v; ue.identityMu.Unlock() }
func (ue *AmfUe) SetPei(v string)  { ue.identityMu.Lock(); ue.Pei = v; ue.identityMu.Unlock() }
func (ue *AmfUe) SetGpsi(v string) { ue.identityMu.Lock(); ue.Gpsi = v; ue.identityMu.Unlock() }
func (ue *AmfUe) SetGuti(v string) { ue.identityMu.Lock(); ue.Guti = v; ue.identityMu.Unlock() }
func (ue *AmfUe) SetTmsi(v int32)  { ue.identityMu.Lock(); ue.Tmsi = v; ue.identityMu.Unlock() }

// SetRegisteredAtProcedureStart records whether the registration procedure starting on access
// began from the Registered state. Every registration procedure starts with the GMM state
// machine's StartAuthEvent, which sets it, so the value always describes the procedure under way.
func (ue *AmfUe) SetRegisteredAtProcedureStart(access models.AccessType, registered bool) {
	ue.identityMu.Lock()
	defer ue.identityMu.Unlock()
	if ue.registeredAtProcedureStart == nil {
		ue.registeredAtProcedureStart = map[models.AccessType]bool{}
	}
	ue.registeredAtProcedureStart[access] = registered
}

// RegisteredAtProcedureStart reports whether the registration procedure on access began from
// the Registered state.
func (ue *AmfUe) RegisteredAtProcedureStart(access models.AccessType) bool {
	ue.identityMu.RLock()
	defer ue.identityMu.RUnlock()
	return ue.registeredAtProcedureStart[access]
}

// TakeRegisteredAtProcedureStart reports whether the registration procedure on access began
// from the Registered state, and clears it, so a procedure that ends is accounted for once.
func (ue *AmfUe) TakeRegisteredAtProcedureStart(access models.AccessType) bool {
	ue.identityMu.Lock()
	defer ue.identityMu.Unlock()
	was := ue.registeredAtProcedureStart[access]
	delete(ue.registeredAtProcedureStart, access)
	return was
}

// SetSuciRaw stores the 5GS mobile identity octets alongside the formatted Suci. It
// copies, because the caller's buffer is a slice of the decoded NAS message and does
// not outlive the procedure.
func (ue *AmfUe) SetSuciRaw(v []byte) {
	ue.identityMu.Lock()
	ue.SuciRaw = append([]byte(nil), v...)
	ue.identityMu.Unlock()
}

func (ue *AmfUe) SetRegistrationType5GS(v uint8) {
	ue.identityMu.Lock()
	ue.RegistrationType5GS = v
	ue.identityMu.Unlock()
}

// User-location and reachability accessors. RatType, Location and Tai are written
// by the UE's NAS and NGAP procedures and read by the Namf_EventExposure,
// Namf_Location, Namf_MT and OAM handlers, which run on HTTP goroutines; they take
// identityMu for the same reason the identity fields do. Reachability has no writer
// anywhere in the tree -- it is brought under the lock as the same shape rather than
// the same defect, so that it is not the one unguarded field in a guarded set.
//
// Location and Tai copy in both directions. models.UserLocation is five
// pointer-bearing members (EutraLocation, NrLocation, N3gaLocation and the two
// Nullable wrappers, each of which holds a *Location), and models.Tai holds a *Nid,
// so passing either by value duplicates the pointers and the copy's members go on
// aliasing the live state. A lock around a shallow copy leaves the read exactly
// where it was, one level down, at a call site that now reads as deliberate. The
// setters copy too, so that what the UE holds is owned by the UE and no caller
// retains a path into it.

func (ue *AmfUe) GetRatType() models.RatType {
	ue.identityMu.RLock()
	defer ue.identityMu.RUnlock()
	return ue.RatType
}

func (ue *AmfUe) SetRatType(v models.RatType) {
	ue.identityMu.Lock()
	ue.RatType = v
	ue.identityMu.Unlock()
}

func (ue *AmfUe) GetReachability() models.UeReachability {
	ue.identityMu.RLock()
	defer ue.identityMu.RUnlock()
	return ue.Reachability
}

func (ue *AmfUe) GetLocation() models.UserLocation {
	ue.identityMu.RLock()
	defer ue.identityMu.RUnlock()
	data, err := gojson.Marshal(ue.Location)
	if err != nil {
		logger.ContextLog.Errorf("failed to marshal UserLocation: %v", err)
		return models.UserLocation{}
	}
	var location models.UserLocation
	if err := gojson.Unmarshal(data, &location); err != nil {
		logger.ContextLog.Errorf("failed to unmarshal UserLocation: %v", err)
		return models.UserLocation{}
	}
	return location
}

func (ue *AmfUe) SetLocation(v models.UserLocation) {
	data, err := gojson.Marshal(v)
	if err != nil {
		logger.ContextLog.Errorf("failed to marshal UserLocation: %v", err)
		return
	}
	var location models.UserLocation
	if err := gojson.Unmarshal(data, &location); err != nil {
		logger.ContextLog.Errorf("failed to unmarshal UserLocation: %v", err)
		return
	}
	ue.identityMu.Lock()
	ue.Location = location
	ue.identityMu.Unlock()
}

func (ue *AmfUe) GetTai() models.Tai {
	ue.identityMu.RLock()
	defer ue.identityMu.RUnlock()
	tai := models.NewTai(ue.Tai.GetPlmnId(), ue.Tai.GetTac())
	if ue.Tai.HasNid() {
		tai.SetNid(ue.Tai.GetNid())
	}
	return *tai
}

func (ue *AmfUe) SetTai(v models.Tai) {
	tai := models.NewTai(v.GetPlmnId(), v.GetTac())
	if v.HasNid() {
		tai.SetNid(v.GetNid())
	}
	ue.identityMu.Lock()
	ue.Tai = *tai
	ue.identityMu.Unlock()
}

func (ue *AmfUe) CmConnect(anType models.AccessType) bool {
	ue.Mutex.Lock()
	defer ue.Mutex.Unlock()

	if _, ok := ue.RanUe[anType]; !ok {
		return false
	}
	return true
}

// HasLiveRanConnection reports whether an N2 message for this UE can actually reach a
// RAN node right now.
//
// This is a narrower question than CmConnect, which answers "is this UE associated
// over this access type" and is used for lookups where a stale RanUe is acceptable --
// GetAnType is one such caller.
//
// A record of a past connection is not a connection. A context restored from the
// database carries a RanUe, and that RanUe carries an AmfRan, but only the fields that
// survive serialisation: Conn and Amf2RanMsgChan are json:"-" and come back nil, as
// does the logger. Treating that as connected sent N2 messages into an association
// that no longer existed, panicked in the send path on the nil logger, had the panic
// swallowed by a recover that blamed the gNB, and still answered the SMF as though the
// message had gone -- so an idle UE stayed unreachable after every AMF restart,
// because nothing ever paged it.
func (ue *AmfUe) HasLiveRanConnection(anType models.AccessType) bool {
	ue.Mutex.Lock()
	defer ue.Mutex.Unlock()

	ranUe, ok := ue.RanUe[anType]
	if !ok || ranUe == nil {
		return false
	}
	// Read under the lock SetRan writes Ran under, which Mutex does not cover: a path switch
	// repoints the RanUe while the interception scan takes the UE's snapshot.
	ran, _ := ranUe.listedAt()
	if ran == nil {
		return false
	}

	// Under SCTP load balancing the AMF holds no socket of its own: messages leave
	// through a channel, so Conn being nil means nothing there and the channel is what
	// has to exist.
	if AMF_Self().EnableSctpLb {
		return ran.Amf2RanMsgChan != nil
	}

	return ran.Conn != nil
}

func (ue *AmfUe) CmIdle(anType models.AccessType) bool {
	return !ue.CmConnect(anType)
}

// UsesExtendedNasSmTimers reports whether this UE's access warrants the extended NAS session
// management timer values, which the AMF signals to the SMF as ExtendedNasSmTimerInd.
//
// TS 24.501 table 10.3.2 (Timers of 5GS session management - SMF side) carries the satellite
// values, and its NOTE 5 names only NR(MEO) and NR(GEO). Subclause 4.23.4 is what sends the SMF to
// that table when the AMF indicates extended timers; the RAT types are named by the note, not by
// the subclause.
//
// This is deliberately narrower than IsNtn, which is true for NR(LEO) and NR(OTHER_SAT) as well: at
// 600 to 1200 km a LEO round trip is tens of milliseconds, so the base timer values are conformant
// there and extending them would delay every recovery for no reason. NR(OTHER_SAT) is unnamed by
// that note and takes the base values by the letter of the specification.
//
// The orbit reaches ue.RatType at registration, upgraded from the RATInformation the serving RAN
// advertised for the TAC at NGSetup. Where a RAN advertises nothing — which is every RAN in
// reach at the time of writing — RatType stays generic NR and this is false, so the deployment
// runs on configured timer values rather than on a signalled indication.
func (ue *AmfUe) UsesExtendedNasSmTimers() bool {
	return RatUsesExtendedNasSmTimers(ue.GetRatType())
}

// RatUsesExtendedNasSmTimers is the same question asked of a RAT type the caller already has.
// A caller that has snapshotted the UE's RAT for a request must decide from that snapshot:
// asking the UE again can answer for a different access than the one the request carries, and
// the two travel together to the SMF.
func RatUsesExtendedNasSmTimers(ratType models.RatType) bool {
	switch ratType {
	case models.RATTYPE_NR_MEO, models.RATTYPE_NR_GEO:
		return true
	}

	return false
}

// IsNtn reports whether the UE is currently being served over NR
// Non-Terrestrial access, based on the Rel-18 RatType set during
// registration (see HandleRegistrationRequest).
func (ue *AmfUe) IsNtn() bool {
	switch ue.GetRatType() {
	case models.RATTYPE_NR_LEO, models.RATTYPE_NR_MEO, models.RATTYPE_NR_GEO, models.RATTYPE_NR_OTHER_SAT:
		return true
	}
	return false
}

// removalHook is called by Remove with the UE it removes. It is for a package this one cannot
// import: amf/lawfulintercept holds per-UE state keyed by the UE, and registers a hook so
// that state ends with the context on every path that removes one, rather than only on the
// paths that remembered to tell it.
var removalHook atomic.Pointer[func(*AmfUe)]

// SetRemovalHook registers f to be called by Remove with the UE being removed, replacing any
// hook registered before; nil clears it. f runs on the removing goroutine, after the UE is
// marked removed and outside its lock, so it must not block.
func SetRemovalHook(f func(*AmfUe)) {
	if f == nil {
		removalHook.Store(nil)
		return
	}
	removalHook.Store(&f)
}

func (ue *AmfUe) Remove() {
	ue.Mutex.Lock()
	ranUes := make([]*RanUe, 0, len(ue.RanUe))
	for _, ranUe := range ue.RanUe {
		ranUes = append(ranUes, ranUe)
	}
	// Under the lock that creating the channel takes, like every other read of it.
	eventChannel := ue.EventChannel
	ue.removed = true
	ue.Mutex.Unlock()

	if hook := removalHook.Load(); hook != nil {
		(*hook)(ue)
	}

	// TryLock, not Lock: Remove must never wait on a handler's own admitMu hold -- the NGAP
	// connection reader that calls this on a DRSM ownership mismatch depends on returning
	// without stalling behind one, the same requirement TestRemoveDoesNotBlockBehindARunning-
	// Handler pins.
	//
	// Winning it (admitMu was free, so the goroutine was not between a message's removed
	// check and its handler call) is what the mark above alone cannot guarantee: without it,
	// the goroutine could still be about to check removed on a message already dequeued, and
	// read it before this write is visible. Held across the teardown below, not just the
	// mark, so a check that runs immediately after either sees removed with nothing left to
	// race -- the RanUe detach, the pool delete -- or, losing the race outright, never ran
	// this close to the teardown to begin with.
	//
	// Losing it means a handler is already admitted and running on this same goroutine --
	// mid-call or, reentrantly, this very call to Remove -- and this teardown proceeds
	// unsynchronized against it exactly as it would against any other handler already in
	// flight when Remove is called: left to finish, not raced or waited on. Admission is a
	// one-way gate once granted; closing that window too would mean either waiting here,
	// which the requirement above forbids, or deferring this teardown through the channel
	// itself, which changes how soon a caller of Remove can rely on the pool and RAN state
	// actually being gone -- a larger change than this bug warrants.
	locked := eventChannel != nil && eventChannel.admitMu.TryLock()

	for _, ranUe := range ranUes {
		if err := ranUe.Remove(); err != nil {
			logger.ContextLog.Errorf("Remove RanUe error: %v", err)
		}
	}

	tmsi := ue.GetTmsi()
	if AMF_Self().EnableDbStore {
		if err := AMF_Self().Drsm.ReleaseInt32ID(tmsi); err != nil {
			logger.ContextLog.Errorf("error releasing RanUe: %v", err)
		}
	} else {
		tmsiGenerator.FreeID(int64(tmsi))
	}

	if supi := ue.GetSupi(); len(supi) > 0 {
		// Only while the pool holds this context: a later registration of the same UE may have
		// stored another one over it.
		AMF_Self().UePool.CompareAndDelete(supi, ue)
	}

	if locked {
		eventChannel.admitMu.Unlock()
	}

	if eventChannel != nil {
		eventChannel.Event <- "quit"
	}
}

// DetachRanUe drops the UE's RanUe over anType. The RanUe is counted as replaced, as AttachRanUe
// counts the one it replaces: it is no longer the UE's connection, and a path switch of it must
// not complete (RanUe.Replacements).
func (ue *AmfUe) DetachRanUe(anType models.AccessType) {
	ue.Mutex.Lock()
	defer ue.Mutex.Unlock()

	if old := ue.RanUe[anType]; old != nil {
		old.countReplacement()
	}
	delete(ue.RanUe, anType)
}

func (ue *AmfUe) GetRanUe(anType models.AccessType) *RanUe {
	ue.Mutex.Lock()
	defer ue.Mutex.Unlock()

	return ue.RanUe[anType]
}

// ranUeDetachGraceNanos is how long, in nanoseconds, AttachRanUe lets a replaced RanUe keep
// pointing at its UE before detaching it. A detach goroutine a test spawned can still be
// sleeping on this after that test has returned, so it is read and written atomically rather
// than as a plain time.Duration. Tests shrink it to avoid sleeping out the real duration.
var ranUeDetachGraceNanos atomic.Int64

func init() {
	ranUeDetachGraceNanos.Store(int64(2 * time.Second))
}

func ranUeDetachGrace() time.Duration {
	return time.Duration(ranUeDetachGraceNanos.Load())
}

func (ue *AmfUe) AttachRanUe(ranUe *RanUe) {
	/* detach any RanUe associated to it */
	anType := ranUe.Ran.AccessType()
	ue.Mutex.Lock()
	oldRanUe := ue.RanUe[anType]
	if oldRanUe == ranUe {
		ranUe.SetAmfUe(ue)
		ue.updateAttachedRanUeLogs(ranUe)
		ue.Mutex.Unlock()

		return
	}
	ue.RanUe[anType] = ranUe
	ranUe.SetAmfUe(ue)
	// Under the same lock as the RanUe map: the loggers carry the NGAP id of the RanUe
	// just attached, and methods holding this lock log through them.
	ue.updateAttachedRanUeLogs(ranUe)
	// Counted under the lock the timer checks the count under, so a timer that wakes after
	// this replacement sees it, and under the old RanUe's own lock, so that a path switch of it
	// either completes before this replacement or sees it (RanUe.countReplacement).
	var replacement uint64
	if oldRanUe != nil {
		replacement = oldRanUe.countReplacement()
	}
	ue.Mutex.Unlock()

	// A replaced RanUe that a RAN lists leaves RanUePool with its own release. One a restore
	// published, which no RAN has listed since, stands for a connection the RAN node has
	// normally dropped when the AMF terminates SCTP itself: after an AMF restart each RAN node
	// makes an NG Setup, which erases its UE contexts (TS 38.413 8.7.1.1). No release comes for
	// it, and once replaced it would stay in RanUePool until the process ends. Only that entry
	// is removed, and only while it still holds this RanUe: either id may since have gone to
	// another UE. Behind an SCTP load balancer an AMF restart is followed by no NG Setup, the
	// RAN node can still release the RanUe, and the stale-RanUe release path has to find it, so
	// it stays.
	if oldRanUe != nil && !AMF_Self().EnableSctpLb {
		oldRanUe.unpoolIfRestoredUnlisted()
	}

	if oldRanUe != nil {
		// Capture the logger before spawning: this goroutine sleeps, so it reads the value
		// long after the call returns. logger.ContextLog is a package variable that tests
		// reassign, and a deferred read of it here would race those writes from a goroutine
		// that outlives the test. Reading it now keeps the goroutine self-contained.
		detachLog := logger.ContextLog
		go func(oldRanUe *RanUe, anType models.AccessType, replacement uint64) {
			time.Sleep(ranUeDetachGrace())

			ue.Mutex.Lock()
			defer ue.Mutex.Unlock()

			// Detach the replaced RanUe unless it is the UE's current RanUe again, whatever
			// became of the one that replaced it, and only while it still points at this UE:
			// another UE's AttachRanUe, which holds that UE's lock and not this one, may have
			// taken it. DetachAmfUeIf checks and clears under the RanUe's own lock. Not if it
			// has been attached again and replaced since: that replacement's own timer gives
			// it a full grace period.
			if oldRanUe.replacements.Load() == replacement && ue.RanUe[anType] != oldRanUe &&
				oldRanUe.DetachAmfUeIf(ue) {
				detachLog.Infof("detached UeContext from OldRanUe %v", oldRanUe.AmfUeNgapId)
			}
		}(oldRanUe, anType, replacement)
	}
}

func (ue *AmfUe) updateAttachedRanUeLogs(ranUe *RanUe) {
	// set log information
	ue.NASLog = logger.NasLog.With(logger.FieldAmfUeNgapID, fmt.Sprintf("AMF_UE_NGAP_ID:%d", ranUe.AmfUeNgapId))
	ue.GmmLog = logger.GmmLog.With(logger.FieldAmfUeNgapID, fmt.Sprintf("AMF_UE_NGAP_ID:%d", ranUe.AmfUeNgapId))
	ue.TxLog = logger.GmmLog.With(logger.FieldAmfUeNgapID, fmt.Sprintf("AMF_UE_NGAP_ID:%d", ranUe.AmfUeNgapId))
}

func (ue *AmfUe) GetAnType() models.AccessType {
	if ue.CmConnect(models.ACCESSTYPE__3_GPP_ACCESS) {
		return models.ACCESSTYPE__3_GPP_ACCESS
	} else if ue.CmConnect(models.ACCESSTYPE_NON_3_GPP_ACCESS) {
		return models.ACCESSTYPE_NON_3_GPP_ACCESS
	}
	return ""
}

func (ue *AmfUe) GetCmInfo() (cmInfos []models.CmInfo) {
	var cmInfo models.CmInfo
	cmInfo.SetAccessType(models.ACCESSTYPE__3_GPP_ACCESS)
	if ue.CmConnect(cmInfo.GetAccessType()) {
		cmInfo.SetCmState(models.CMSTATE_CONNECTED)
	} else {
		cmInfo.SetCmState(models.CMSTATE_IDLE)
	}
	cmInfos = append(cmInfos, cmInfo)
	cmInfo.SetAccessType(models.ACCESSTYPE_NON_3_GPP_ACCESS)
	if ue.CmConnect(cmInfo.GetAccessType()) {
		cmInfo.SetCmState(models.CMSTATE_CONNECTED)
	} else {
		cmInfo.SetCmState(models.CMSTATE_IDLE)
	}
	cmInfos = append(cmInfos, cmInfo)
	return
}

func (ue *AmfUe) InAllowedNssai(targetSNssai models.Snssai, anType models.AccessType) bool {
	ue.Mutex.Lock()
	defer ue.Mutex.Unlock()

	for _, allowedSnssai := range ue.AllowedNssai[anType] {
		if reflect.DeepEqual(allowedSnssai.GetAllowedSnssai(), targetSNssai) {
			return true
		}
	}
	return false
}

// InSubscribedNssai reports whether targetSNssai is one of the UE's subscribed S-NSSAIs.
// An exact match (SST and SD) anywhere in the list wins. Only when there is none does it
// fall back to the first subscribed S-NSSAI with the same SST, and then it rewrites the
// target's SD to that subscribed S-NSSAI's SD (absent if the subscription has none).
func (ue *AmfUe) InSubscribedNssai(targetSNssai *models.Snssai) bool {
	if targetSNssai == nil {
		return false
	}
	for _, sNssai := range ue.SubscribedNssai {
		if subscribed, ok := sNssai.GetSubscribedSnssaiOk(); ok && reflect.DeepEqual(*subscribed, *targetSNssai) {
			return true
		}
	}
	for _, sNssai := range ue.SubscribedNssai {
		subscribed, ok := sNssai.GetSubscribedSnssaiOk()
		if !ok || subscribed.GetSst() != targetSNssai.GetSst() {
			continue
		}
		logger.ContextLog.Info("SST values match, SD values differ")
		if sd, hasSd := subscribed.GetSdOk(); hasSd {
			targetSNssai.SetSd(*sd)
		} else {
			targetSNssai.Sd = nil
		}
		return true
	}
	return false
}

// GetNsiInformationFromSnssai returns the network slice instance recorded for one
// allowed S-NSSAI. The returned pointer refers to the entry held in the map rather than
// to a copy, which is unchanged from before the lock was added: no writer here mutates an
// element in place, so nothing is written under a caller holding it.
func (ue *AmfUe) GetNsiInformationFromSnssai(anType models.AccessType, snssai models.Snssai) *models.NsiInformation {
	ue.Mutex.Lock()
	defer ue.Mutex.Unlock()

	for _, allowedSnssai := range ue.AllowedNssai[anType] {
		if reflect.DeepEqual(allowedSnssai.GetAllowedSnssai(), snssai) {
			// TODO: select NsiInformation based on operator policy
			if nsiInformationList := allowedSnssai.GetNsiInformationList(); len(nsiInformationList) != 0 {
				return &nsiInformationList[0]
			}
		}
	}
	return nil
}

func (ue *AmfUe) TaiListInRegistrationArea(taiList []models.Tai, accessType models.AccessType) bool {
	ue.Mutex.Lock()
	defer ue.Mutex.Unlock()

	for _, tai := range taiList {
		if !InTaiList(tai, ue.RegistrationArea[accessType]) {
			return false
		}
	}
	return true
}

func (ue *AmfUe) HasWildCardSubscribedDNN() bool {
	for _, snssaiInfo := range ue.SmfSelectionData.GetSubscribedSnssaiInfos() {
		for _, dnnInfo := range snssaiInfo.GetDnnInfos() {
			if *dnnInfo.GetDnn().String == "*" {
				return true
			}
		}
	}
	return false
}

// supiRegexp is pre-compiled once; DerivateKamf is called on every authentication.
var supiRegexp = regexp.MustCompile("(?:imsi|supi)-([0-9]{5,15})")

func (ue *AmfUe) SecurityContextIsValid() bool {
	return ue.SecurityContextAvailable && ue.NgKsi.GetKsi() != nasMessage.NasKeySetIdentifierNoKeyIsAvailable && !ue.MacFailed
}

// Kamf Derivation function defined in TS 33.501 Annex A.7
func (ue *AmfUe) DerivateKamf() {
	groups := supiRegexp.FindStringSubmatch(ue.Supi)
	if groups == nil {
		logger.NasLog.Errorln("supi is not correct")
		return
	}

	P0 := []byte(groups[1])
	L0 := ueauth.KDFLen(P0)
	P1 := ue.ABBA
	L1 := ueauth.KDFLen(P1)

	KseafDecode, err := hex.DecodeString(ue.Kseaf)
	if err != nil {
		logger.ContextLog.Error(err)
		return
	}
	KamfBytes, err := ueauth.GetKDFValue(KseafDecode, ueauth.FC_FOR_KAMF_DERIVATION, P0, L0, P1, L1)
	if err != nil {
		logger.ContextLog.Error(err)
		return
	}
	ue.Kamf = hex.EncodeToString(KamfBytes)
}

// Algorithm key Derivation function defined in TS 33.501 Annex A.9
func (ue *AmfUe) DerivateAlgKey() {
	// Security Key
	P0 := []byte{security.NNASEncAlg}
	L0 := ueauth.KDFLen(P0)
	P1 := []byte{ue.CipheringAlg}
	L1 := ueauth.KDFLen(P1)

	KamfBytes, err := hex.DecodeString(ue.Kamf)
	if err != nil {
		logger.ContextLog.Error(err)
		return
	}
	kenc, err := ueauth.GetKDFValue(KamfBytes, ueauth.FC_FOR_ALGORITHM_KEY_DERIVATION, P0, L0, P1, L1)
	if err != nil {
		logger.ContextLog.Error(err)
		return
	}
	copy(ue.KnasEnc[:], kenc[16:32])

	// Integrity Key
	P0 = []byte{security.NNASIntAlg}
	L0 = ueauth.KDFLen(P0)
	P1 = []byte{ue.IntegrityAlg}
	L1 = ueauth.KDFLen(P1)

	kint, err := ueauth.GetKDFValue(KamfBytes, ueauth.FC_FOR_ALGORITHM_KEY_DERIVATION, P0, L0, P1, L1)
	if err != nil {
		logger.ContextLog.Error(err)
		return
	}
	copy(ue.KnasInt[:], kint[16:32])
}

// Access Network key Derivation function defined in TS 33.501 Annex A.9
func (ue *AmfUe) DerivateAnKey(anType models.AccessType) {
	accessType := security.AccessType3GPP // Defalut 3gpp
	P0 := make([]byte, 4)
	binary.BigEndian.PutUint32(P0, ue.ULCount.Get())
	L0 := ueauth.KDFLen(P0)
	if anType == models.ACCESSTYPE_NON_3_GPP_ACCESS {
		accessType = security.AccessTypeNon3GPP
	}
	P1 := []byte{accessType}
	L1 := ueauth.KDFLen(P1)

	KamfBytes, err := hex.DecodeString(ue.Kamf)
	if err != nil {
		logger.ContextLog.Error(err)
		return
	}
	key, err := ueauth.GetKDFValue(KamfBytes, ueauth.FC_FOR_KGNB_KN3IWF_DERIVATION, P0, L0, P1, L1)
	if err != nil {
		logger.ContextLog.Error(err)
		return
	}
	switch accessType {
	case security.AccessType3GPP:
		ue.Kgnb = key
	case security.AccessTypeNon3GPP:
		ue.Kn3iwf = key
	}
}

// NH Derivation function defined in TS 33.501 Annex A.10
func (ue *AmfUe) DerivateNH(syncInput []byte) {
	nh, err := ue.deriveNH(syncInput)
	if err != nil {
		logger.ContextLog.Error(err)
		return
	}
	ue.NH = nh
}

// deriveNH derives an NH from KAMF and syncInput, the SYNC-input (TS 33.501 A.10).
func (ue *AmfUe) deriveNH(syncInput []byte) ([]byte, error) {
	kamf, err := hex.DecodeString(ue.Kamf)
	if err != nil {
		return nil, err
	}
	return ueauth.GetKDFValue(kamf, ueauth.FC_FOR_NH_DERIVATION, syncInput, ueauth.KDFLen(syncInput))
}

// NextNH returns the {NH, NCC} pair that follows the UE's current one -- the NH derived from the
// current NH, and the NCC one up (TS 33.501 6.9.2.1.1, A.10) -- without changing the UE's. A
// procedure that may yet fail to hand the pair over computes it with NextNH and makes it the UE's
// with SetNH once it does; UpdateNH does both at once.
func (ue *AmfUe) NextNH() ([]byte, uint8, error) {
	nh, err := ue.deriveNH(ue.NH)
	if err != nil {
		return nil, 0, err
	}
	// NCC valid range is 0–7
	return nh, (ue.NCC + 1) % 8, nil
}

// SetNH makes nh and ncc the UE's {NH, NCC} pair. It takes no lock, so it can be called while a
// RanUe's own lock is held (RanUe.WhileServedBy); like UpdateNH, it runs on the UE's NGAP handler.
func (ue *AmfUe) SetNH(nh []byte, ncc uint8) {
	ue.NH = nh
	ue.NCC = ncc
}

func (ue *AmfUe) UpdateSecurityContext(anType models.AccessType) {
	ue.DerivateAnKey(anType)
	switch anType {
	case models.ACCESSTYPE__3_GPP_ACCESS:
		ue.DerivateNH(ue.Kgnb)
	case models.ACCESSTYPE_NON_3_GPP_ACCESS:
		ue.DerivateNH(ue.Kn3iwf)
	}
	ue.NCC = 1
}

func (ue *AmfUe) UpdateNH() {
	// NCC valid range is 0–7
	ue.NCC = (ue.NCC + 1) % 8
	ue.DerivateNH(ue.NH)
}

func (ue *AmfUe) SelectSecurityAlg(intOrder, encOrder []uint8) {
	ue.CipheringAlg = security.AlgCiphering128NEA0
	ue.IntegrityAlg = security.AlgIntegrity128NIA0

	ueSupported := uint8(0)
	for _, intAlg := range intOrder {
		switch intAlg {
		case security.AlgIntegrity128NIA0:
			ueSupported = ue.UESecurityCapability.GetIA0_5G()
		case security.AlgIntegrity128NIA1:
			ueSupported = ue.UESecurityCapability.GetIA1_128_5G()
		case security.AlgIntegrity128NIA2:
			ueSupported = ue.UESecurityCapability.GetIA2_128_5G()
		case security.AlgIntegrity128NIA3:
			ueSupported = ue.UESecurityCapability.GetIA3_128_5G()
		}
		if ueSupported == 1 {
			ue.IntegrityAlg = intAlg
			break
		}
	}

	ueSupported = uint8(0)
	for _, encAlg := range encOrder {
		switch encAlg {
		case security.AlgCiphering128NEA0:
			ueSupported = ue.UESecurityCapability.GetEA0_5G()
		case security.AlgCiphering128NEA1:
			ueSupported = ue.UESecurityCapability.GetEA1_128_5G()
		case security.AlgCiphering128NEA2:
			ueSupported = ue.UESecurityCapability.GetEA2_128_5G()
		case security.AlgCiphering128NEA3:
			ueSupported = ue.UESecurityCapability.GetEA3_128_5G()
		}
		if ueSupported == 1 {
			ue.CipheringAlg = encAlg
			break
		}
	}
}

// this is clearing the transient data of registration request, this is called entrypoint of Deregistration and Registration state
func (ue *AmfUe) ClearRegistrationRequestData(accessType models.AccessType) {
	ue.RegistrationRequest = nil
	ue.SetRegistrationType5GS(0)
	ue.IdentityTypeUsedForRegistration = 0
	ue.AuthFailureCauseSynchFailureTimes = 0
	ue.ServingAmfChanged = false
	ue.RegistrationAcceptForNon3GPPAccess = nil
	if ranUe := ue.GetRanUe(accessType); ranUe != nil {
		ranUe.UeContextRequest = false
		ranUe.RecvdInitialContextSetupResponse = false
	}
	ue.RetransmissionOfInitialNASMsg = false
	ue.SetOnGoing(accessType, &OnGoingProcedureWithPrio{Procedure: OnGoingProcedureNothing})
}

// GetT3560 returns the T3560 of accessType, nil if none is running. A timer's callback compares it
// with its own timer, on the UE's event channel, to tell whether that has been stopped or replaced.
func (ue *AmfUe) GetT3560(accessType models.AccessType) *Timer {
	ue.Mutex.Lock()
	defer ue.Mutex.Unlock()

	return ue.t3560[accessType]
}

// SetT3560 records t3560 as the T3560 of accessType, and stops the one it replaces, if any.
func (ue *AmfUe) SetT3560(accessType models.AccessType, t3560 *Timer) {
	ue.Mutex.Lock()
	defer ue.Mutex.Unlock()

	if old := ue.t3560[accessType]; old != nil {
		old.Stop()
	}
	if ue.t3560 == nil {
		ue.t3560 = make(map[models.AccessType]*Timer)
	}
	ue.t3560[accessType] = t3560
}

// StopT3560 stops and clears the T3560 of accessType, if any. The other access's is left running.
func (ue *AmfUe) StopT3560(accessType models.AccessType) {
	ue.Mutex.Lock()
	defer ue.Mutex.Unlock()

	if t3560 := ue.t3560[accessType]; t3560 != nil {
		t3560.Stop()
		delete(ue.t3560, accessType)
	}
}

// this method called when we are reusing the same uecontext during the registration procedure
func (ue *AmfUe) ClearRegistrationData() {
	ue.Mutex.Lock()
	defer ue.Mutex.Unlock()

	// Allowed Nssai should be cleared first as it is a new Registration
	ue.SubscribedNssai = nil
	ue.AllowedNssai = make(map[models.AccessType][]models.AllowedSnssai)
	ue.SubscriptionDataValid = false
	// Clearing SMContextList locally
	ue.SmContextList.Range(func(key, _ any) bool {
		ue.SmContextList.Delete(key)
		return true
	})
}

// The maps below are serialised whenever a UE context is persisted, and the
// encoder reads them from whichever goroutine calls StoreContextInDB. Writing them
// from another goroutine at the same time is a fatal runtime error -- "concurrent
// map read and map write" -- which ends the process and every UE on this AMF, not
// just the procedure that was running. Both sides therefore go through ue.Mutex:
// MarshalJSON takes it to read, and these take it to write.
//
// They are deliberately small: no SBI call or channel send belongs inside them.

// The readers below pair with the mutators. Taking the lock is what removes the fatal
// "concurrent map read and map write"; that part is load-bearing and is covered by
// TestReadingAContextWhileEveryMapIsWritten.
//
// The two slice-valued maps additionally return a copy. That is defensive rather than
// required by anything here today: no current writer mutates an element in place --
// SetAllowedNssai replaces the whole slice and AppendAllowedNssai writes at index len,
// past whatever a caller's snapshot ranges over -- so a returned slice would not in
// fact be written under the caller. The copy costs a few entries and removes the
// question, but do not mistake it for a fix to an observed race.

// GetAllowedNssai returns a copy of the allowed NSSAI for one access type.
func (ue *AmfUe) GetAllowedNssai(anType models.AccessType) []models.AllowedSnssai {
	ue.Mutex.Lock()
	defer ue.Mutex.Unlock()

	allowed := ue.AllowedNssai[anType]
	if allowed == nil {
		return nil
	}

	return append([]models.AllowedSnssai(nil), allowed...)
}

// AllowedNssaiLen reports how many entries the allowed NSSAI holds, for callers that
// only need to know whether it is empty and should not pay for a copy.
func (ue *AmfUe) AllowedNssaiLen(anType models.AccessType) int {
	ue.Mutex.Lock()
	defer ue.Mutex.Unlock()

	return len(ue.AllowedNssai[anType])
}

// GetRegistrationArea returns a copy of the registration area for one access type.
func (ue *AmfUe) GetRegistrationArea(anType models.AccessType) []models.Tai {
	ue.Mutex.Lock()
	defer ue.Mutex.Unlock()

	area := ue.RegistrationArea[anType]
	if area == nil {
		return nil
	}

	return append([]models.Tai(nil), area...)
}

// GetReleaseCause returns why an access is being released, and whether one is recorded.
func (ue *AmfUe) GetReleaseCause(anType models.AccessType) (*CauseAll, bool) {
	ue.Mutex.Lock()
	defer ue.Mutex.Unlock()

	cause, ok := ue.ReleaseCause[anType]

	return cause, ok
}

// GetEventSubscription returns a snapshot of one event subscription, and whether it
// exists. See snapshot for what the copy does and does not cover.
func (ue *AmfUe) GetEventSubscription(id string) (*AmfUeEventSubscription, bool) {
	ue.Mutex.Lock()
	defer ue.Mutex.Unlock()

	subscription, ok := ue.EventSubscriptionsInfo[id]

	return subscription.snapshot(), ok
}

// snapshot copies a subscription and the report counter it points at, so a caller reading
// either outside the lock reads its own. The counter is the field that moves: it is
// decremented as reports are raised, and MarshalJSON walks these structs under ue.Mutex
// when the context is persisted, so handing out the live pointer put an unguarded read and
// a guarded one on the same int32.
//
// The copy is taken atomically because ue.Mutex is not enough on its own. A subscription for
// any UE is created once and its wrapper shallow-copied into every UE in the pool, so all of
// them point at one counter while each takes a different lock -- CreateAMFEventSubscription-
// Procedure assigns Options.MaxReports and then copies the struct per UE. Whether that shared
// budget is what the interface intends is not this change's question; making the accesses to
// it safe is.
//
// The nested EventSubscription is copied too, and the event list inside it. Sharing it left a
// snapshot stable in everything except the part a patch changes: the list a UE was given was the
// subscription's own array, and patching a subscription writes into that array.
func (subscription *AmfUeEventSubscription) snapshot() *AmfUeEventSubscription {
	if subscription == nil {
		return nil
	}

	copied := *subscription

	if subscription.RemainReports != nil {
		remaining := atomic.LoadInt32(subscription.RemainReports)
		copied.RemainReports = &remaining
	}

	// Nothing patches a UE's list today -- it is given one of its own when the subscription is
	// created -- and this is what keeps that from being load-bearing: whatever a reader is handed
	// here cannot be written through by anyone.
	//
	// The list, not what each event points at: an event is replaced or moved whole, never edited
	// in place, so that is the depth at which sharing matters.
	if subscription.EventSubscription != nil {
		events := *subscription.EventSubscription
		events.SetEventList(slices.Clone(subscription.EventSubscription.GetEventList()))
		copied.EventSubscription = &events
	}

	return &copied
}

// DecrementRemainReports takes one off the reports a subscription has left.
//
// The lock covers the map; the counter itself is decremented atomically, because a
// subscription for any UE shares one counter across every UE in the pool and each of those
// takes a different lock. Under ue.Mutex alone, two UEs raising a report at once would still
// lose a decrement and keep a subscription reporting past its budget.
func (ue *AmfUe) DecrementRemainReports(id string) {
	ue.Mutex.Lock()
	subscription, ok := ue.EventSubscriptionsInfo[id]
	ue.Mutex.Unlock()

	if !ok || subscription == nil || subscription.RemainReports == nil {
		return
	}

	atomic.AddInt32(subscription.RemainReports, -1)
}

// GetEventSubscriptions returns the event subscriptions this UE holds, in no
// particular order. Ranging the map itself is the same defect as reading it: the
// Namf_EventExposure handlers write it from their own goroutines, and Go's fatal
// "concurrent map iteration and map write" fires on that pair too.
func (ue *AmfUe) GetEventSubscriptions() []*AmfUeEventSubscription {
	ue.Mutex.Lock()
	defer ue.Mutex.Unlock()

	subscriptions := make([]*AmfUeEventSubscription, 0, len(ue.EventSubscriptionsInfo))
	for _, subscription := range ue.EventSubscriptionsInfo {
		subscriptions = append(subscriptions, subscription.snapshot())
	}

	return subscriptions
}

// SetAllowedNssai replaces the allowed NSSAI for one access type.
func (ue *AmfUe) SetAllowedNssai(anType models.AccessType, allowed []models.AllowedSnssai) {
	ue.Mutex.Lock()
	defer ue.Mutex.Unlock()

	ue.AllowedNssai[anType] = allowed
}

// AppendAllowedNssai adds one entry to the allowed NSSAI of an access type.
func (ue *AmfUe) AppendAllowedNssai(anType models.AccessType, allowed models.AllowedSnssai) {
	ue.Mutex.Lock()
	defer ue.Mutex.Unlock()

	ue.AllowedNssai[anType] = append(ue.AllowedNssai[anType], allowed)
}

// SetReleaseCause records why an access is being released, or clears it with nil.
func (ue *AmfUe) SetReleaseCause(anType models.AccessType, cause *CauseAll) {
	ue.Mutex.Lock()
	defer ue.Mutex.Unlock()

	ue.ReleaseCause[anType] = cause
}

// SetReleaseCauseIfConnectedBy records cause as the UE's release cause over anType, as
// SetReleaseCause does, but only while ranUe is the UE's connection over anType and has not been
// replaced since its count was replacements (RanUe.Replacements), and reports whether it did. The
// cause is the UE's over the whole access type: one recorded for a release of a connection that
// has been replaced would reach the release of the connection that replaced it. Replacements are
// counted under the lock this checks under (AttachRanUe, DetachRanUe).
func (ue *AmfUe) SetReleaseCauseIfConnectedBy(anType models.AccessType, ranUe *RanUe, replacements uint64,
	cause *CauseAll,
) bool {
	ue.Mutex.Lock()
	defer ue.Mutex.Unlock()

	if ue.RanUe[anType] != ranUe || ranUe.Replacements() != replacements {
		return false
	}
	ue.ReleaseCause[anType] = cause
	return true
}

// SetRegistrationArea replaces the registration area of an access type.
func (ue *AmfUe) SetRegistrationArea(anType models.AccessType, area []models.Tai) {
	ue.Mutex.Lock()
	defer ue.Mutex.Unlock()

	ue.RegistrationArea[anType] = area
}

// AppendRegistrationArea adds one TAI to the registration area of an access type.
func (ue *AmfUe) AppendRegistrationArea(anType models.AccessType, tai models.Tai) {
	ue.Mutex.Lock()
	defer ue.Mutex.Unlock()

	ue.RegistrationArea[anType] = append(ue.RegistrationArea[anType], tai)
}

// RegistrationAreaLen reports how many TAIs an access type has, for callers that
// only need the count and would otherwise read the map unguarded.
func (ue *AmfUe) RegistrationAreaLen(anType models.AccessType) int {
	ue.Mutex.Lock()
	defer ue.Mutex.Unlock()

	return len(ue.RegistrationArea[anType])
}

// SetEventSubscription stores an event-exposure subscription.
func (ue *AmfUe) SetEventSubscription(id string, subscription *AmfUeEventSubscription) {
	ue.Mutex.Lock()
	defer ue.Mutex.Unlock()

	ue.EventSubscriptionsInfo[id] = subscription
}

// SetEventSubscriptionExpiry updates the expiry carried in a stored subscription's options.
//
// Report generation reads the subscription expiry from each UE's own options (see
// NewAmfEventReport), so a modified expiry must be written here for later reports to reflect it --
// the context-level copy the modify procedure also updates is not on that read path.
//
// An any-UE/group subscription gives every UE its own AmfUeEventSubscription wrapper but a single
// shared *ExtAmfEventSubscription (CreateAMFEventSubscriptionProcedure copies the wrapper, not the
// pointer inside it). Writing options through that shared pointer would change every UE's options
// while holding only this UE's lock, racing reports and snapshots guarded by other UEs' locks. So
// the wrapper is deep-copied and this UE repointed at the copy before the write lands -- mirroring
// snapshot(), which clones the same object and its event list for the same reason.
func (ue *AmfUe) SetEventSubscriptionExpiry(id string, expiry time.Time) {
	ue.Mutex.Lock()
	defer ue.Mutex.Unlock()

	subscription, ok := ue.EventSubscriptionsInfo[id]
	if !ok || subscription == nil || subscription.EventSubscription == nil {
		return
	}
	options, ok := subscription.EventSubscription.GetOptionsOk()
	if !ok || options == nil {
		return
	}

	copied := *subscription.EventSubscription
	copied.SetEventList(slices.Clone(subscription.EventSubscription.GetEventList()))
	updatedOptions := *options
	updatedOptions.SetExpiry(expiry)
	copied.SetOptions(updatedOptions)
	subscription.EventSubscription = &copied
}

// DeleteEventSubscription removes an event-exposure subscription.
func (ue *AmfUe) DeleteEventSubscription(id string) {
	ue.Mutex.Lock()
	defer ue.Mutex.Unlock()

	delete(ue.EventSubscriptionsInfo, id)
}

func (ue *AmfUe) SetOnGoing(anType models.AccessType, onGoing *OnGoingProcedureWithPrio) {
	ue.Mutex.Lock()
	defer ue.Mutex.Unlock()

	prevOnGoing := ue.OnGoing[anType]
	ue.OnGoing[anType] = onGoing
	ue.GmmLog.Debugf("OnGoing[%s]->[%s] PPI[%d]->[%d]", prevOnGoing.Procedure, onGoing.Procedure,
		prevOnGoing.Ppi, onGoing.Ppi)
}

func (ue *AmfUe) GetOnGoing(anType models.AccessType) OnGoingProcedureWithPrio {
	ue.Mutex.Lock()
	defer ue.Mutex.Unlock()

	return *ue.OnGoing[anType]
}

// EndPaging stops and clears T3513, if it runs, and leaves no paging ongoing, on either access: there is
// one T3513 per UE. Cleared, so that a retransmission already queued finds it is no longer the UE's T3513.
// Left recorded as ongoing, a paging that is over would have later requests refused. It must be called on
// the UE's event channel, as whatever uses T3513.
func (ue *AmfUe) EndPaging() {
	if ue.T3513 != nil {
		ue.T3513.Stop()
		ue.T3513 = nil // clear the timer
	}

	ue.Mutex.Lock()
	defer ue.Mutex.Unlock()

	for anType, onGoing := range ue.OnGoing {
		if onGoing.Procedure == OnGoingProcedurePaging {
			ue.OnGoing[anType] = &OnGoingProcedureWithPrio{Procedure: OnGoingProcedureNothing}
		}
	}
}

func (ue *AmfUe) RemoveAmPolicyAssociation() {
	ue.AmPolicyAssociation = nil
	ue.PolicyAssociationId = ""
}

func (ue *AmfUe) CopyDataFromUeContextModel(ueContext models.UeContext) {
	if ueContext.GetSupi() != "" {
		ue.SetSupi(ueContext.GetSupi())
		ue.UnauthenticatedSupi = ueContext.GetSupiUnauthInd()
	}

	if ueContext.GetPei() != "" {
		ue.SetPei(ueContext.GetPei())
	}

	if ueContext.GetUdmGroupId() != "" {
		ue.UdmGroupId = ueContext.GetUdmGroupId()
	}

	if ueContext.GetAusfGroupId() != "" {
		ue.AusfGroupId = ueContext.GetAusfGroupId()
	}

	if ueContext.GetRoutingIndicator() != "" {
		ue.RoutingIndicator = ueContext.GetRoutingIndicator()
	}

	if ueContext.HasSubUeAmbr() {
		if ue.AccessAndMobilitySubscriptionData == nil {
			ue.AccessAndMobilitySubscriptionData = models.NewAccessAndMobilitySubscriptionData()
		}
		// subUeAmbr is the subscribed UE-AMBR the source AMF retrieved from the UDM
		// (TS 29.518 clause 6.1.6.2.25), so it is taken whether or not this UE already has one.
		ue.AccessAndMobilitySubscriptionData.SetSubscribedUeAmbr(ueContext.GetSubUeAmbr())
	}

	if ueContext.GetSubRfsp() != 0 {
		if ue.AccessAndMobilitySubscriptionData == nil {
			ue.AccessAndMobilitySubscriptionData = models.NewAccessAndMobilitySubscriptionData()
		}
		ue.AccessAndMobilitySubscriptionData.SetRfspIndex(ueContext.GetSubRfsp())
	}

	if len(ueContext.GetRestrictedRatList()) > 0 {
		if ue.AccessAndMobilitySubscriptionData == nil {
			ue.AccessAndMobilitySubscriptionData = models.NewAccessAndMobilitySubscriptionData()
		}
		ue.AccessAndMobilitySubscriptionData.SetRatRestrictions(ueContext.GetRestrictedRatList())
	}

	if len(ueContext.GetForbiddenAreaList()) > 0 {
		if ue.AccessAndMobilitySubscriptionData == nil {
			ue.AccessAndMobilitySubscriptionData = models.NewAccessAndMobilitySubscriptionData()
		}
		ue.AccessAndMobilitySubscriptionData.SetForbiddenAreas(ueContext.GetForbiddenAreaList())
	}

	if ueContext.HasServiceAreaRestriction() {
		if ue.AccessAndMobilitySubscriptionData == nil {
			ue.AccessAndMobilitySubscriptionData = models.NewAccessAndMobilitySubscriptionData()
		}
		ue.AccessAndMobilitySubscriptionData.SetServiceAreaRestriction(ueContext.GetServiceAreaRestriction())
	}

	if seafData, ok := ueContext.GetSeafDataOk(); ok {
		ue.NgKsi = seafData.GetNgKsi()
		keyAmf, _ := seafData.GetKeyAmfOk()
		if keyAmf.GetKeyType().IsValid() {
			if keyAmf.GetKeyType() == models.KEYAMFTYPE_KAMF {
				ue.Kamf = keyAmf.GetKeyVal()
			}
		}
		if nh, err := hex.DecodeString(seafData.GetNh()); err != nil {
			logger.ContextLog.Error(err)
			return
		} else {
			ue.NH = nh
		}
		ue.NCC = uint8(seafData.GetNcc())
	}

	if ueContext.GetPcfId() != "" {
		ue.PcfId = ueContext.GetPcfId()
	}

	if ueContext.GetPcfAmPolicyUri() != "" {
		ue.AmPolicyUri = ueContext.GetPcfAmPolicyUri()
	}

	if len(ueContext.GetAmPolicyReqTriggerList()) > 0 {
		if ue.AmPolicyAssociation == nil {
			ue.AmPolicyAssociation = models.NewPolicyAssociationWithDefaults()
		}
		for _, trigger := range ueContext.GetAmPolicyReqTriggerList() {
			switch trigger {
			case models.POLICYREQTRIGGER_LOCATION_CHANGE:
				ue.AmPolicyAssociation.SetTriggers(append(ue.AmPolicyAssociation.GetTriggers(), models.REQUESTTRIGGER_LOC_CH))
			case models.POLICYREQTRIGGER_PRA_CHANGE:
				ue.AmPolicyAssociation.SetTriggers(append(ue.AmPolicyAssociation.GetTriggers(), models.REQUESTTRIGGER_PRA_CH))
			// PolicyReqTrigger in the openapi models in use has no SARI_CHANGE or
			// RFSP_INDEX_CHANGE value, so there is nothing to map to SERV_AREA_CH / RFSP_CH.
			default:
				logger.ContextLog.Errorf("Policy trigger is %v", trigger)
				panic("Policy trigger error")
			}
		}
	}

	if len(ueContext.GetSessionContextList()) > 0 {
		for _, pduSessionContext := range ueContext.GetSessionContextList() {
			smContext := SmContext{
				Mu:              new(sync.RWMutex),
				PduSessionIDVal: pduSessionContext.GetPduSessionId(),
				SmContextRefVal: pduSessionContext.GetSmContextRef(),
				SnssaiVal:       pduSessionContext.GetSNssai(),
				DnnVal:          pduSessionContext.GetDnn(),
				AccessTypeVal:   pduSessionContext.GetAccessType(),
				HSmfIDVal:       pduSessionContext.GetHsmfId(),
				VSmfIDVal:       pduSessionContext.GetVsmfId(),
				NsInstanceVal:   pduSessionContext.GetNsInstance(),
			}
			ue.StoreSmContext(pduSessionContext.GetPduSessionId(), &smContext)
		}
	}

	if len(ueContext.GetMmContextList()) > 0 {
		for _, mmContext := range ueContext.GetMmContextList() {
			if mmContext.GetAccessType() == models.ACCESSTYPE__3_GPP_ACCESS {
				if nasSecurityMode, ok := mmContext.GetNasSecurityModeOk(); ok {
					switch nasSecurityMode.GetIntegrityAlgorithm() {
					case models.INTEGRITYALGORITHM_NIA0:
						ue.IntegrityAlg = security.AlgIntegrity128NIA0
					case models.INTEGRITYALGORITHM_NIA1:
						ue.IntegrityAlg = security.AlgIntegrity128NIA1
					case models.INTEGRITYALGORITHM_NIA2:
						ue.IntegrityAlg = security.AlgIntegrity128NIA2
					case models.INTEGRITYALGORITHM_NIA3:
						ue.IntegrityAlg = security.AlgIntegrity128NIA3
					}

					switch nasSecurityMode.GetCipheringAlgorithm() {
					case models.CIPHERINGALGORITHM_NEA0:
						ue.CipheringAlg = security.AlgCiphering128NEA0
					case models.CIPHERINGALGORITHM_NEA1:
						ue.CipheringAlg = security.AlgCiphering128NEA1
					case models.CIPHERINGALGORITHM_NEA2:
						ue.CipheringAlg = security.AlgCiphering128NEA2
					case models.CIPHERINGALGORITHM_NEA3:
						ue.CipheringAlg = security.AlgCiphering128NEA3
					}

					if mmContext.GetNasDownlinkCount() != 0 {
						overflow := uint16((uint32(mmContext.GetNasDownlinkCount()) & 0x00ffff00) >> 8)
						sqn := uint8(uint32(mmContext.GetNasDownlinkCount() & 0x000000ff))
						ue.DLCount.Set(overflow, sqn)
					}

					if mmContext.GetNasUplinkCount() != 0 {
						overflow := uint16((uint32(mmContext.GetNasUplinkCount()) & 0x00ffff00) >> 8)
						sqn := uint8(uint32(mmContext.GetNasUplinkCount() & 0x000000ff))
						ue.ULCount.Set(overflow, sqn)
					}

					// TS 29.518 Table 6.1.6.3.2.1
					if mmContext.GetUeSecurityCapability() != "" {
						// ue.SecurityCapabilities
						buf, err := base64.StdEncoding.DecodeString(mmContext.GetUeSecurityCapability())
						if err != nil {
							logger.ContextLog.Error(err)
							return
						}
						ue.UESecurityCapability.Buffer = buf
						ue.UESecurityCapability.SetLen(uint8(len(buf)))
					}
				}
			}

			if mmContext.HasAllowedNssai() {
				for _, snssai := range mmContext.GetAllowedNssai() {
					allowedSnssai := models.NewAllowedSnssai(snssai)
					ue.AppendAllowedNssai(mmContext.GetAccessType(), *allowedSnssai)
				}
			}
		}
	}
	if traceData, ok := ueContext.GetTraceDataOk(); ok {
		ue.TraceData = traceData
	}
}

// SM Context realted function

func (ue *AmfUe) StoreSmContext(pduSessionID int32, smContext *SmContext) {
	ue.SmContextList.Store(pduSessionID, smContext)
}

func (ue *AmfUe) SmContextFindByPDUSessionID(pduSessionID int32) (*SmContext, bool) {
	if value, ok := ue.SmContextList.Load(pduSessionID); ok {
		return value.(*SmContext), true
	} else {
		return nil, false
	}
}

// IsRemoved reports whether Remove has run for the UE: its context is gone from this AMF -- it
// was released, or another AMF instance owns it now -- and nothing may act on it here or store it.
func (ue *AmfUe) IsRemoved() bool {
	ue.Mutex.Lock()
	defer ue.Mutex.Unlock()
	return ue.removed
}

// SetEventChannel returns the UE's event channel, creating it with ctx if the UE has none.
func (ue *AmfUe) SetEventChannel(ctx ctxt.Context) *EventChannel {
	ue.Mutex.Lock()
	defer ue.Mutex.Unlock()
	if ue.EventChannel == nil {
		ue.TxLog.Debugln("creating new AmfUe EventChannel")
		ue.EventChannel = ue.NewEventChannel()
		if ue.removed {
			close(ue.EventChannel.done)
		} else {
			go ue.EventChannel.Start(ctx)
		}
	}
	return ue.EventChannel
}

// RunSerialized submits fn to the UE's EventChannel, so it runs serialized with any in-flight
// NAS/NGAP message for this UE instead of racing it from an independent goroutine (e.g. a GMM
// procedure timer's abort callback publishing/removing while a message is still being handled).
// If the channel has not been created yet (e.g. a timer armed before this UE ever received a
// second message), it is created here under the same ue.Mutex SetEventChannel uses, so a
// concurrent SetEventChannel/message dispatch either happens fully before or fully after this
// call instead of racing a direct fn() invocation against the newly created channel's goroutine.
func (ue *AmfUe) RunSerialized(fn func()) {
	if !ue.eventChannel().SubmitMessage(FuncMsg(fn)) {
		ue.TxLog.Debugln("UE removed; not running work queued for it")
	}
}

// eventChannel returns the UE's event channel, first creating one if the UE has none, as
// a UE restored from the datastore does not. It goes through SetEventChannel, under the
// lock every creator takes, so whichever gets there first creates it and every other
// caller submits to that one.
//
// A channel created here is given a background context rather than a caller's: Start
// hands its context to every SBI message it will ever run, so a request's context,
// cancelled when that request ends, would reach all of them. A channel NGAP or NAS
// created first keeps the context they gave it.
func (ue *AmfUe) eventChannel() *EventChannel {
	return ue.SetEventChannel(ctxt.Background())
}

func (ue *AmfUe) NewEventChannel() (tx *EventChannel) {
	ue.TxLog.Infof("New EventChannel created")
	tx = &EventChannel{
		Message: make(chan any, 10),
		Event:   make(chan string, 10),
		AmfUe:   ue,
		done:    make(chan struct{}),
	}
	// tx.Message <- msg
	return tx
}

func getPublishUeCtxtInfoOp(state fsm.StateType) mi.SubscriberOp {
	switch state {
	case Deregistered:
		return mi.SubsOpDel
	case DeregistrationInitiated:
		return mi.SubsOpDel
	case Authentication:
		return mi.SubsOpAdd
	case SecurityMode:
		return mi.SubsOpMod
	case ContextSetup:
		return mi.SubsOpMod
	case Registered:
		return mi.SubsOpMod
	default:
		return mi.SubsOpMod
	}
}

// otherAccessType returns the access type other than the one given, since a UE only ever has the
// two (3GPP and non-3GPP).
func otherAccessType(accessType models.AccessType) models.AccessType {
	if accessType == models.ACCESSTYPE__3_GPP_ACCESS {
		return models.ACCESSTYPE_NON_3_GPP_ACCESS
	}
	return models.ACCESSTYPE__3_GPP_ACCESS
}

// AccessTypeForRemoval picks an access type to key a whole-UE removal's Kafka Del on, for SBI
// procedures (e.g. UE context release, inter-AMF registration status transfer) that remove the UE
// regardless of access: 3GPP, unless that access is already Deregistered and the other access is
// not, so a UE that only ever registered over non-3GPP still gets a Del reflecting its own state
// rather than 3GPP's untouched default.
func (ue *AmfUe) AccessTypeForRemoval() models.AccessType {
	if ue.State[models.ACCESSTYPE__3_GPP_ACCESS].Current() == Deregistered &&
		ue.State[models.ACCESSTYPE_NON_3_GPP_ACCESS].Current() != Deregistered {
		return models.ACCESSTYPE_NON_3_GPP_ACCESS
	}
	return models.ACCESSTYPE__3_GPP_ACCESS
}

// buildKafkaSubscriberContext computes the Kafka subscriber event for the given access type's GMM
// state, split out from PublishUeCtxtInfo so the op/context computation is testable without a live
// Kafka writer.
func (ueContext *AmfUe) buildKafkaSubscriberContext(accessType models.AccessType) (mi.CoreSubscriber, mi.SubscriberOp) {
	op := getPublishUeCtxtInfoOp(ueContext.State[accessType].Current())
	// The event is keyed only by IMSI with no per-access discriminator. Select the still-active
	// access's payload whenever this access's RanUe is gone (N2 release only removes the RanUe,
	// not the AmfUe, so op may still be Mod) or this access is Del while the other is still
	// active (downgrade Del to Mod too) -- either way, publishing from the missing/deregistering
	// access would overwrite the live record with zero RAN identifiers or stale state. Only
	// delete once both access types have left the FSM's registered states.
	if activeAccessType := otherAccessType(accessType); ueContext.State[activeAccessType] != nil &&
		getPublishUeCtxtInfoOp(ueContext.State[activeAccessType].Current()) != mi.SubsOpDel &&
		(op == mi.SubsOpDel || (op == mi.SubsOpMod && ueContext.GetRanUe(accessType) == nil)) {
		if op == mi.SubsOpDel {
			op = mi.SubsOpMod
		}
		accessType = activeAccessType
	}
	kafkaSmCtxt := mi.CoreSubscriber{}

	// Populate kafka sm ctxt struct
	kafkaSmCtxt.Imsi = ueContext.GetSupi()
	kafkaSmCtxt.AmfId = ueContext.ServingAMF.NfId
	kafkaSmCtxt.Guti = ueContext.GetGuti()
	kafkaSmCtxt.Tmsi = ueContext.GetTmsi()
	kafkaSmCtxt.AmfIp = ueContext.AmfInstanceIp
	if ranUe := ueContext.GetRanUe(accessType); ranUe != nil && ranUe.Ran != nil {
		kafkaSmCtxt.AmfNgapId = ranUe.AmfUeNgapId
		kafkaSmCtxt.RanNgapId = ranUe.RanUeNgapId
		kafkaSmCtxt.GnbId = ranUe.Ran.GnbId
		kafkaSmCtxt.TacId = ranUe.Tai.GetTac()
	}
	kafkaSmCtxt.AmfSubState = string(ueContext.State[accessType].Current())
	cmState := models.CMSTATE_IDLE
	if ueContext.CmConnect(accessType) {
		cmState = models.CMSTATE_CONNECTED
	}
	kafkaSmCtxt.UeState = string(cmState)

	return kafkaSmCtxt, op
}

// Collect Ctxt info and publish on Kafka stream for the given access type's GMM state.
func (ueContext *AmfUe) PublishUeCtxtInfo(accessType models.AccessType) {
	if !*factory.AmfConfig.Configuration.KafkaInfo.EnableKafka {
		return
	}

	// SUPI is unresolved until primary authentication completes (Authentication state carries
	// only the SUCI). Publishing here would key a subscriber entry off an empty imsi, and every
	// later event for the real imsi is a Mod that no Add ever preceded.
	if ueContext.GetSupi() == "" {
		return
	}

	kafkaSmCtxt, op := ueContext.buildKafkaSubscriberContext(accessType)

	// Send to stream
	if err := metrics.GetWriter().PublishUeCtxtEvent(kafkaSmCtxt, op); err != nil {
		logger.ContextLog.Errorf("Could not publish Ue Context Event: %v", err)
	}
}

// PublishUeCtxtInfoOnRemoval publishes an unconditional Del for the given access type, bypassing
// buildKafkaSubscriberContext's dual-access Mod downgrade. Callers use this right before Remove()
// tears down every access, so this context is gone even if the other access type's FSM state hasn't
// independently reached Deregistered. A context that has replaced it in UePool has the same SUPI.
func (ueContext *AmfUe) PublishUeCtxtInfoOnRemoval(accessType models.AccessType) {
	if !*factory.AmfConfig.Configuration.KafkaInfo.EnableKafka {
		return
	}
	if ueContext.GetSupi() == "" {
		return
	}

	kafkaSmCtxt, _ := ueContext.buildKafkaSubscriberContext(accessType)

	if err := metrics.GetWriter().PublishUeCtxtEvent(kafkaSmCtxt, mi.SubsOpDel); err != nil {
		logger.ContextLog.Errorf("Could not publish Ue Context Event: %v", err)
	}
}
