// Copyright (C) 2022-2026 Intel Corporation
// SPDX-FileCopyrightText: 2021 Open Networking Foundation <info@opennetworking.org>
// Copyright 2019 free5GC.org
//
// SPDX-License-Identifier: Apache-2.0
//

package context

import (
	"fmt"
	"math"
	"net"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	gojson "github.com/goccy/go-json"
	"github.com/omec-project/amf/factory"
	"github.com/omec-project/amf/logger"
	"github.com/omec-project/openapi/v2/models"
	"github.com/omec-project/openapi/v2/nfConfigApi"
	"github.com/omec-project/util/drsm"
	"github.com/omec-project/util/idgenerator"
)

var (
	amfContext                                                = AMFContext{}
	tmsiGenerator                    *idgenerator.IDGenerator = nil
	amfUeNGAPIDGenerator             *idgenerator.IDGenerator = nil
	amfStatusSubscriptionIDGenerator *idgenerator.IDGenerator = nil
	amfContextMutex                  sync.Mutex
)

func init() {
	AMF_Self().LadnPool = make(map[string]*LADN)
	AMF_Self().EventSubscriptionIDGenerator = idgenerator.NewGenerator(1, math.MaxInt32)
	AMF_Self().Name = "amf"
	AMF_Self().UriScheme = models.URISCHEME_HTTPS
	AMF_Self().RelativeCapacity = 0xff
	AMF_Self().ServedGuamiList = make([]models.Guami, 0, MaxNumOfServedGuamiList)
	AMF_Self().PlmnSupportList = make([]models.PlmnSnssai, 0, maxNumOfPLMNs)
	AMF_Self().NfService = make(map[models.ServiceName]models.NFService)
	AMF_Self().NetworkName.Full = "aether"
	if !AMF_Self().EnableDbStore {
		tmsiGenerator = idgenerator.NewGenerator(1, math.MaxInt32)
		amfStatusSubscriptionIDGenerator = idgenerator.NewGenerator(1, math.MaxInt32)
		amfUeNGAPIDGenerator = idgenerator.NewGenerator(1, maxValueOfAmfUeNgapId)
	}
}

type AMFContext struct {
	Rcvd                            bool
	Drsm                            drsm.DrsmInterface
	EventSubscriptionIDGenerator    *idgenerator.IDGenerator
	EventSubscriptions              sync.Map
	UePool                          sync.Map         // map[supi]*AmfUe
	RanUePool                       sync.Map         // map[AmfUeNgapID]*RanUe
	AmfRanPool                      sync.Map         // map[net.Conn]*AmfRan
	LadnPool                        map[string]*LADN // dnn as key
	SupportTaiLists                 []models.Tai
	ServedGuamiList                 []models.Guami
	PlmnSupportList                 []models.PlmnSnssai
	RelativeCapacity                int64
	NfId                            string
	Name                            string
	NfService                       map[models.ServiceName]models.NFService // nfservice that amf support
	UriScheme                       models.UriScheme
	BindingIPv4                     string
	SBIPort                         int
	Key                             string
	PEM                             string
	NgapPort                        int
	SctpGrpcPort                    int
	RegisterIPv4                    string
	HttpIPv6Address                 string
	TNLWeightFactor                 int64
	SupportDnnLists                 []string
	AMFStatusSubscriptions          sync.Map // map[subscriptionID]models.SubscriptionData
	NfStatusSubscriptions           sync.Map // map[NfInstanceID]models.NrfSubscriptionData.SubscriptionId
	NrfUri                          string
	SecurityAlgorithm               SecurityAlgorithm
	NetworkName                     factory.NetworkName
	NgapIpList                      []string // NGAP Server IP
	T3502Value                      int      // unit is second
	T3512Value                      int      // unit is second
	Non3gppDeregistrationTimerValue int      // unit is second
	// read-only fields
	T3513Cfg                 factory.TimerValue
	T3522Cfg                 factory.TimerValue
	T3550Cfg                 factory.TimerValue
	T3560Cfg                 factory.TimerValue
	T3565Cfg                 factory.TimerValue
	EnableSctpLb             bool
	EnableDbStore            bool
	EnableNrfCaching         bool
	NrfCacheEvictionInterval time.Duration
}

type AMFContextEventSubscription struct {
	// Mutex guards in-place mutations of this subscription and snapshots taken for responses. The
	// object is shared through the EventSubscriptions sync.Map, whose own synchronization only
	// covers the map entry, not the value: concurrent modify requests mutate EventSubscription and
	// Expiry, and a response returned to one request is serialized by the HTTP layer while another
	// may be mutating the same object.
	Mutex             sync.Mutex
	IsAnyUe           bool
	IsGroupUe         bool
	UeSupiList        []string
	Expiry            *time.Time
	EventSubscription models.AmfEventSubscription
}

type SecurityAlgorithm struct {
	IntegrityOrder []uint8 // slice of security.AlgIntegrityXXX
	CipheringOrder []uint8 // slice of security.AlgCipheringXXX
}

func (context *AMFContext) TmsiAllocate() int32 {
	var val int32
	var err error
	if context.EnableDbStore {
		val, err = context.Drsm.AllocateInt32ID()
	} else {
		var tmp int64
		tmp, err = AllocateUniqueID(&tmsiGenerator, "tmsi")
		val = int32(tmp)
	}
	if err != nil {
		logger.ContextLog.Errorf("Allocate TMSI error: %+v", err)
		return -1
	}
	logger.ContextLog.Infof("Allocate TMSI : %v", val)
	return val
}

func (context *AMFContext) AllocateAmfUeNgapID() (int64, error) {
	var val int64
	var err error
	if context.EnableDbStore {
		var tmp int32
		tmp, err = context.Drsm.AllocateInt32ID()
		// A stored context with no RAN association carries amfUeNgapId 0, so a live UE
		// given 0 could not be told apart from those. drsm can hand it out -- its ids
		// are (chunk << 10) | offset, and chunk 0 can be drawn -- so take the next one.
		// Zero stays allocated and is never used; the other allocator starts at 1.
		if err == nil && tmp == 0 {
			tmp, err = context.Drsm.AllocateInt32ID()
		}
		val = int64(tmp)
	} else {
		val, err = AllocateUniqueID(&amfUeNGAPIDGenerator, "amfUeNgapID")
	}
	if err != nil {
		logger.ContextLog.Errorf("Allocate NgapID error: %+v", err)
		return -1, err
	}

	logger.ContextLog.Infof("Allocate AmfUeNgapID : %v", val)
	return val, nil
}

func (context *AMFContext) AllocateGutiToUe(ue *AmfUe) {
	servedGuami := context.ServedGuamiList[0]
	tmsi := context.TmsiAllocate()
	ue.SetTmsi(tmsi)

	guamiPlmnID := servedGuami.GetPlmnId()
	plmnID := guamiPlmnID.GetMcc() + guamiPlmnID.GetMnc()
	tmsiStr := fmt.Sprintf("%08x", tmsi)
	ue.SetGuti(plmnID + servedGuami.GetAmfId() + tmsiStr)
}

func (context *AMFContext) ReAllocateGutiToUe(ue *AmfUe) {
	var err error
	servedGuami := context.ServedGuamiList[0]
	oldTmsi := ue.GetTmsi()
	if context.EnableDbStore {
		err = context.Drsm.ReleaseInt32ID(oldTmsi)
	} else {
		tmsiGenerator.FreeID(int64(oldTmsi))
	}
	if err != nil {
		logger.ContextLog.Errorf("Error releasing tmsi: %v", err)
	}
	tmsi := context.TmsiAllocate()
	ue.SetTmsi(tmsi)

	guamiPlmnID := servedGuami.GetPlmnId()
	plmnID := guamiPlmnID.GetMcc() + guamiPlmnID.GetMnc()
	tmsiStr := fmt.Sprintf("%08x", tmsi)
	ue.SetGuti(plmnID + servedGuami.GetAmfId() + tmsiStr)
}

func (context *AMFContext) AllocateRegistrationArea(ue *AmfUe, anType models.AccessType) {
	// clear the previous registration area if need
	if ue.RegistrationAreaLen(anType) > 0 {
		ue.SetRegistrationArea(anType, nil)
	}

	// allocate a new tai list as a registration area to ue
	// TODO: algorithm to choose TAI list

	taiList := make([]models.Tai, len(context.SupportTaiLists))
	copy(taiList, context.SupportTaiLists)
	for i := range taiList {
		tmp, err := strconv.ParseUint(taiList[i].GetTac(), 10, 32)
		if err != nil {
			logger.ContextLog.Errorf("Could not convert TAC to int: %v", err)
		}
		taiList[i].SetTac(fmt.Sprintf("%06x", tmp))
		logger.ContextLog.Infof("Supported Tai List in AMF Plmn: %v, Tac: %v", taiList[i].GetPlmnId(), taiList[i].GetTac())
	}
	for _, supportTai := range taiList {
		if reflect.DeepEqual(supportTai, ue.Tai) {
			ue.AppendRegistrationArea(anType, supportTai)
			break
		}
	}
}

func (context *AMFContext) NewAMFStatusSubscription(subscriptionData models.SubscriptionDataAmf) (subscriptionID string) {
	var id int32
	var err error
	if context.EnableDbStore {
		id, err = context.Drsm.AllocateInt32ID()
	} else {
		var tmp int64
		tmp, err = amfStatusSubscriptionIDGenerator.Allocate()
		id = int32(tmp)
	}
	if err != nil {
		logger.ContextLog.Errorf("Allocate subscriptionID error: %+v", err)
		return ""
	}

	subscriptionID = strconv.Itoa(int(id))
	context.AMFStatusSubscriptions.Store(subscriptionID, subscriptionData)
	return
}

// Return Value: (subscriptionData *models.SubScriptionData, ok bool)
func (context *AMFContext) FindAMFStatusSubscription(subscriptionID string) (*models.SubscriptionDataAmf, bool) {
	if value, ok := context.AMFStatusSubscriptions.Load(subscriptionID); ok {
		subscriptionData := value.(models.SubscriptionDataAmf)
		return &subscriptionData, ok
	} else {
		return nil, false
	}
}

func (context *AMFContext) DeleteAMFStatusSubscription(subscriptionID string) {
	context.AMFStatusSubscriptions.Delete(subscriptionID)
	if id, err := strconv.ParseInt(subscriptionID, 10, 64); err != nil {
		logger.ContextLog.Error(err)
	} else {
		if context.EnableDbStore {
			err = context.Drsm.ReleaseInt32ID(int32(id))
		} else {
			amfStatusSubscriptionIDGenerator.FreeID(id)
		}
		if err != nil {
			logger.ContextLog.Error(err)
		}
	}
}

func (context *AMFContext) NewEventSubscription(subscriptionID string, subscription *AMFContextEventSubscription) {
	context.EventSubscriptions.Store(subscriptionID, subscription)
}

func (context *AMFContext) FindEventSubscription(subscriptionID string) (*AMFContextEventSubscription, bool) {
	if value, ok := context.EventSubscriptions.Load(subscriptionID); ok {
		return value.(*AMFContextEventSubscription), ok
	} else {
		return nil, false
	}
}

func (context *AMFContext) DeleteEventSubscription(subscriptionID string) {
	context.EventSubscriptions.Delete(subscriptionID)
	if id, err := strconv.ParseInt(subscriptionID, 10, 32); err != nil {
		logger.ContextLog.Error(err)
	} else {
		context.EventSubscriptionIDGenerator.FreeID(id)
	}
}

// AddAmfUeToUePool stores ue in the pool under supi, and returns the other context of the UE it
// replaced there, or nil if there was none.
func (context *AMFContext) AddAmfUeToUePool(ue *AmfUe, supi string) (replaced *AmfUe) {
	if len(supi) == 0 {
		logger.ContextLog.Errorf("Supi is nil")
	}
	ue.SetSupi(supi)
	if previous, loaded := context.UePool.Swap(supi, ue); loaded && previous.(*AmfUe) != ue {
		replaced = previous.(*AmfUe)
	}
	return replaced
}

func (context *AMFContext) NewAmfUe(supi string) *AmfUe {
	amfContextMutex.Lock()
	defer amfContextMutex.Unlock()
	ue := AmfUe{}
	ue.init()

	if supi != "" {
		context.AddAmfUeToUePool(&ue, supi)
	}

	context.AllocateGutiToUe(&ue)

	return &ue
}

func (context *AMFContext) AmfUeFindByUeContextID(ueContextID string) (*AmfUe, bool) {
	if strings.HasPrefix(ueContextID, "imsi") {
		return context.AmfUeFindBySupi(ueContextID)
	}
	if strings.HasPrefix(ueContextID, "imei") {
		return context.AmfUeFindByPei(ueContextID)
	}
	if strings.HasPrefix(ueContextID, "5g-guti") {
		guti := ueContextID[strings.LastIndex(ueContextID, "-")+1:]
		return context.AmfUeFindByGuti(guti)
	}
	return nil, false
}

func (context *AMFContext) AmfUeFindBySupi(supi string) (ue *AmfUe, ok bool) {
	if value, loadOk := context.UePool.Load(supi); loadOk {
		ue = value.(*AmfUe)
		ok = loadOk
	} else if context.EnableDbStore {
		ue, ok = DbFetchUeBySupi(supi)
		if ue != nil && ok {
			// DbFetch has published it; storing it again here would undo a release that
			// ran since.
			logger.ContextLog.Infoln("Ue with supi found in DB : ", supi)
		} else {
			logger.ContextLog.Infoln("Ue with Supi not found locally and in DB: ", supi)
		}
	} else {
		logger.ContextLog.Infoln("Ue with Supi not found : ", supi)
	}

	return
}

func (context *AMFContext) AmfUeFindByPei(pei string) (ue *AmfUe, ok bool) {
	context.UePool.Range(func(key, value any) bool {
		candidate := value.(*AmfUe)
		if ok = (candidate.GetPei() == pei); ok {
			ue = candidate
			return false
		}
		return true
	})
	return
}

func (context *AMFContext) AmfUeFindBySuci(suci string) (ue *AmfUe, ok bool) {
	context.UePool.Range(func(key, value any) bool {
		candidate := value.(*AmfUe)
		if ok = (candidate.Suci == suci); ok {
			ue = candidate
			return false
		}
		return true
	})
	return
}

func (context *AMFContext) AmfUeDeleteBySuci(suci string) (ue *AmfUe, ok bool) {
	context.UePool.Range(func(key, value any) bool {
		candidate := value.(*AmfUe)
		if ok = (candidate.Suci == suci); ok {
			context.UePool.Delete(candidate.GetSupi())
			candidate.TxLog.Infof("uecontext removed based on suci")
			candidate.Remove()
			return false
		}
		return true
	})
	return
}

func (context *AMFContext) NewAmfRan(conn net.Conn) *AmfRan {
	ran := AmfRan{}
	ran.SupportedTAList = NewSupportedTAIList()
	ran.RanUeList = make(map[int64]*RanUe)
	ran.Conn = conn
	ran.GnbIp = conn.RemoteAddr().String()
	ran.Log = logger.NgapLog.With(logger.FieldRanAddr, conn.RemoteAddr().String())
	context.AmfRanPool.Store(conn, &ran)
	return &ran
}

// use net.Conn to find RAN context, return *AmfRan and ok bit
func (context *AMFContext) AmfRanFindByConn(conn net.Conn) (*AmfRan, bool) {
	if value, ok := context.AmfRanPool.Load(conn); ok {
		return value.(*AmfRan), ok
	}
	return nil, false
}

func (context *AMFContext) NewAmfRanAddr(remoteAddr string) *AmfRan {
	ran := AmfRan{}
	ran.SupportedTAList = NewSupportedTAIList()
	ran.RanUeList = make(map[int64]*RanUe)
	ran.GnbIp = remoteAddr
	ran.Log = logger.NgapLog.With(logger.FieldRanAddr, remoteAddr)
	context.AmfRanPool.Store(remoteAddr, &ran)
	return &ran
}

func (context *AMFContext) NewAmfRanId(GnbId string) *AmfRan {
	ran := AmfRan{}
	ran.SupportedTAList = NewSupportedTAIList()
	ran.RanUeList = make(map[int64]*RanUe)
	ran.GnbId = GnbId
	ran.Log = logger.NgapLog.With(logger.FieldRanId, GnbId)
	context.AmfRanPool.Store(GnbId, &ran)
	return &ran
}

// identifiesOneNode reports whether gnbId can name a single NG-RAN node: it is not empty and
// carries a node ID after the "<mcc>:<mnc>:" prefix SetRanId gives it.
func identifiesOneNode(gnbId string) bool {
	return gnbId != "" && !strings.HasSuffix(gnbId, ":")
}

// AmfRanFindByGnbId returns the RAN with this GnbId, in either SCTP mode.
//
// AmfRanPool is keyed three ways: by net.Conn when the AMF terminates SCTP itself
// (NewAmfRan), by remote address (NewAmfRanAddr), and by GnbId string only on the sctplb
// path (NewAmfRanId). A Load therefore hits on the sctplb path and can never hit on the
// direct-SCTP one -- even though SetRanId has populated GnbId there just the same. So the
// Load is the fast path and the range is what makes the answer correct in both modes;
// HandleSCTPNotificationLb already walks the pool on this same field.
//
// The range is skipped for an id that cannot identify one gNB, because a loose match on such
// an id is worse than no match. SetRanId builds GnbId as "<mcc>:<mnc>:" and then appends the
// gNB value, and ngapconv.RanIdToModels leaves that value empty -- without returning an
// error -- whenever the GNBID arrives on the CHOICE's extension arm rather than
// GNBIDPresentGNBID. The result is a trailing colon: non-empty, and shared by every gNB on
// that PLMN whose id degenerated the same way. An empty GnbId is the same problem from the
// other side: a RAN that has not yet completed NG Setup has none.
//
// The Load is left unguarded. That key is whatever the caller stored, so its behaviour is
// unchanged from before this fallback existed.
func (context *AMFContext) AmfRanFindByGnbId(gnbId string) (*AmfRan, bool) {
	if value, ok := context.AmfRanPool.Load(gnbId); ok {
		return value.(*AmfRan), ok
	}

	if !identifiesOneNode(gnbId) {
		return nil, false
	}

	var ran *AmfRan
	var found bool
	context.AmfRanPool.Range(func(_, value any) bool {
		amfRan := value.(*AmfRan)
		if amfRan.GnbId == gnbId {
			ran, found = amfRan, true
			return false
		}
		return true
	})

	return ran, found
}

// use ranNodeID to find RAN context, return *AmfRan and ok bit.
// A registered RAN is only compared against ranNodeID when both carry the same node ID type;
// the others are skipped, since the node ID members of models.GlobalRanNodeId are optional.
// A Global RAN Node ID is the PLMN plus the node ID (TS 38.413 9.3.1.5), and node IDs are only
// unique within a PLMN, so the PLMN must match as well.
func (context *AMFContext) AmfRanFindByRanID(ranNodeID models.GlobalRanNodeId) (*AmfRan, bool) {
	var ran *AmfRan
	var ok bool
	context.AmfRanPool.Range(func(key, value any) bool {
		amfRan, isRan := value.(*AmfRan)
		if !isRan {
			return true
		}
		identity := amfRan.nodeIdentity()
		if identity.id == nil {
			return true
		}
		if sameRanNodeID(identity.present, identity.id, &ranNodeID) {
			ran = amfRan
			ok = true
			return false
		}
		return true
	})
	return ran, ok
}

// ranNodeIDValue returns the node ID of the type present carried by id, and whether id carries
// one of that type.
func ranNodeIDValue(present int, id *models.GlobalRanNodeId) (string, bool) {
	switch present {
	case RanPresentGNbId:
		if gnbID, ok := id.GetGNbIdOk(); ok {
			return gnbID.GetGNBValue(), true
		}
	case RanPresentNgeNbId:
		if id.HasNgeNbId() {
			return id.GetNgeNbId(), true
		}
	case RanPresentN3IwfId:
		if id.HasN3IwfId() {
			return id.GetN3IwfId(), true
		}
	}
	return "", false
}

// sameRanNodeID reports whether a and b carry the same PLMN and the same node ID of the type
// present. A Global RAN Node ID is the PLMN plus the node ID (TS 38.413 9.3.1.5), and node IDs
// are only unique within a PLMN. A gNB ID is a bit string of 22 to 32 bits (TS 38.413 9.3.1.6), so
// two of different lengths differ even when their hexadecimal values do not; the lengths are
// compared only when both are known, since a gNB ID parsed from a GnbId has none.
func sameRanNodeID(present int, a, b *models.GlobalRanNodeId) bool {
	aPlmn, bPlmn := a.GetPlmnId(), b.GetPlmnId()
	if aPlmn.GetMcc() != bPlmn.GetMcc() || aPlmn.GetMnc() != bPlmn.GetMnc() {
		return false
	}
	aValue, aOk := ranNodeIDValue(present, a)
	bValue, bOk := ranNodeIDValue(present, b)
	if aOk && bOk && present == RanPresentGNbId {
		aGnbID, bGnbID := a.GetGNbId(), b.GetGNbId()
		// 0 is no length.
		if aLength, bLength := aGnbID.GetBitLength(), bGnbID.GetBitLength(); aLength != 0 && bLength != 0 &&
			aLength != bLength {
			return false
		}
	}
	return aOk && bOk && aValue == bValue
}

func (context *AMFContext) DeleteAmfRan(conn net.Conn) {
	context.AmfRanPool.Delete(conn)
}

func (context *AMFContext) DeleteAmfRanId(gnbId string) {
	context.AmfRanPool.Delete(gnbId)
}

func (context *AMFContext) InPlmnSupportList(snssai models.Snssai) bool {
	for _, plmnSupportItem := range context.PlmnSupportList {
		for _, supportSnssai := range plmnSupportItem.GetSNssaiList() {
			if reflect.DeepEqual(supportSnssai, snssai) {
				return true
			}
		}
	}
	return false
}

func mapToByte(data map[string]any) (ret []byte) {
	ret, err := gojson.Marshal(data)
	if err != nil {
		logger.ContextLog.Error(err)
	}
	return
}

func (context *AMFContext) AmfUeFindByGutiLocal(guti string) (ue *AmfUe, ok bool) {
	context.UePool.Range(func(key, value any) bool {
		candidate := value.(*AmfUe)
		if ok = (candidate.GetGuti() == guti); ok {
			ue = candidate
			return false
		}
		return true
	})

	return
}

func (context *AMFContext) AmfUeFindBySupiLocal(supi string) (ue *AmfUe, ok bool) {
	context.UePool.Range(func(key, value any) bool {
		candidate := value.(*AmfUe)
		if ok = (candidate.GetSupi() == supi); ok {
			ue = candidate
			return false
		}
		return true
	})

	return
}

func (context *AMFContext) AmfUeFindByGuti(guti string) (ue *AmfUe, ok bool) {
	ue, ok = context.AmfUeFindByGutiLocal(guti)
	if ok {
		logger.ContextLog.Infoln("Guti found locally : ", guti)
	} else if context.EnableDbStore {
		ue, ok = DbFetchUeByGuti(guti)
		if ue != nil && ok {
			// DbFetch has published it; storing it again here would undo a release that
			// ran since.
			logger.ContextLog.Infoln("Ue with Guti found in DB : ", guti)
		} else {
			logger.ContextLog.Infoln("Ue with Guti not found locally and in DB: ", guti)
		}
	} else {
		logger.ContextLog.Infoln("Ue with Guti not found : ", guti)
	}
	return
}

func (context *AMFContext) AmfUeFindByPolicyAssociationID(polAssoId string) (ue *AmfUe, ok bool) {
	context.UePool.Range(func(key, value any) bool {
		candidate := value.(*AmfUe)
		if ok = (candidate.PolicyAssociationId == polAssoId); ok {
			ue = candidate
			return false
		}
		return true
	})
	return
}

func (context *AMFContext) RanUeFindByAmfUeNgapIDLocal(amfUeNgapID int64) *RanUe {
	if value, ok := context.RanUePool.Load(amfUeNgapID); ok {
		return value.(*RanUe)
	} else {
		return nil
	}
}

func (context *AMFContext) RanUeFindByAmfUeNgapID(amfUeNgapID int64) *RanUe {
	// 0 names no UE. The allocator never hands it out, and it is what every stored
	// context without a RAN association carries, so a lookup by it -- in the pool or
	// the datastore -- can only find a detached context, never the UE that was meant.
	if amfUeNgapID == 0 {
		logger.ContextLog.Warnln("ranUe lookup by AmfUeNgapID 0, which names no UE")
		return nil
	}
	ranUe := context.RanUeFindByAmfUeNgapIDLocal(amfUeNgapID)
	if ranUe != nil {
		return ranUe
	} else {
		if context.EnableDbStore {
			ranUe = DbFetchRanUeByAmfUeNgapID(amfUeNgapID)
			if ranUe != nil {
				// DbFetch has published it, under the id it was looked up by; storing it
				// again here would undo a release that ran since.
				return ranUe
			}
		}
	}

	logger.ContextLog.Errorf("ranUe not found with AmfUeNgapID")
	return nil
}

func (context *AMFContext) GetIPv4Uri() string {
	return context.GetSbiUri()
}

func (context *AMFContext) GetSbiUri() string {
	return fmt.Sprintf("%s://%s:%d", context.UriScheme, context.RegisterIPv4, context.SBIPort)
}

func (context *AMFContext) RegisterIPv4Address() string {
	if ip := net.ParseIP(context.RegisterIPv4); ip != nil && ip.To4() != nil {
		return context.RegisterIPv4
	}
	return ""
}

func (context *AMFContext) RegisterFQDN() string {
	if context.RegisterIPv4Address() != "" {
		return ""
	}
	return context.RegisterIPv4
}

func (context *AMFContext) InitNFService(serivceName []string, version string) {
	tmpVersion := strings.Split(version, ".")
	versionUri := "v" + tmpVersion[0]
	for index, nameString := range serivceName {
		name := models.ServiceName(nameString)
		ipEndPoint := models.NewIpEndPoint()
		ipEndPoint.SetTransport(models.TRANSPORTPROTOCOL_TCP)
		ipEndPoint.SetPort(int32(context.SBIPort))
		nfService := models.NFService{
			ServiceInstanceId: strconv.Itoa(index),
			ServiceName:       name,
			Versions: []models.NFServiceVersion{
				*models.NewNFServiceVersion(versionUri, version),
			},
			Scheme:          context.UriScheme,
			NfServiceStatus: models.NFSERVICESTATUS_REGISTERED,
			IpEndPoints: []models.IpEndPoint{
				*ipEndPoint,
			},
		}
		nfService.SetApiPrefix(context.GetSbiUri())
		if registerIPv4 := context.RegisterIPv4Address(); registerIPv4 != "" {
			nfService.GetIpEndPoints()[0].SetIpv4Address(registerIPv4)
		} else if fqdn := context.RegisterFQDN(); fqdn != "" {
			nfService.SetFqdn(fqdn)
		}
		context.NfService[name] = nfService
	}
}

// Reset AMF Context
func (context *AMFContext) Reset() {
	context.AmfRanPool.Range(func(key, value any) bool {
		context.UePool.Delete(key)
		return true
	})
	for key := range context.LadnPool {
		delete(context.LadnPool, key)
	}
	context.RanUePool.Range(func(key, value any) bool {
		context.RanUePool.Delete(key)
		return true
	})
	context.UePool.Range(func(key, value any) bool {
		context.UePool.Delete(key)
		return true
	})
	context.EventSubscriptions.Range(func(key, value any) bool {
		context.DeleteEventSubscription(key.(string))
		return true
	})
	for key := range context.NfService {
		delete(context.NfService, key)
	}
	context.SupportTaiLists = context.SupportTaiLists[:0]
	context.PlmnSupportList = context.PlmnSupportList[:0]
	context.ServedGuamiList = context.ServedGuamiList[:0]
	context.RelativeCapacity = 0xff
	context.NfId = ""
	context.UriScheme = models.URISCHEME_HTTPS
	context.SBIPort = 0
	context.BindingIPv4 = ""
	context.RegisterIPv4 = ""
	context.HttpIPv6Address = ""
	context.Name = "amf"
	context.NrfUri = ""
}

// Create new AMF context
func AMF_Self() *AMFContext {
	return &amfContext
}

func UpdateAmfContext(amfContext *AMFContext, newConfig []nfConfigApi.AccessAndMobility) error {
	amfContextMutex.Lock()
	defer amfContextMutex.Unlock()
	logger.ContextLog.Infoln("processing config update from polling service")
	if len(newConfig) == 0 {
		logger.ContextLog.Warnln("received empty access and mobility config, clearing dynamic AMF context")
		amfContext.SupportTaiLists = amfContext.SupportTaiLists[:0]
		amfContext.PlmnSupportList = amfContext.PlmnSupportList[:0]
		amfContext.ServedGuamiList = amfContext.ServedGuamiList[:0]
		amfContext.Rcvd = false
		return nil
	}
	newSupportedTais, newPlmnSnssaiList, newGuamiList := ConvertAccessAndMobilityList(newConfig)
	amfContext.SupportTaiLists = newSupportedTais
	amfContext.PlmnSupportList = newPlmnSnssaiList
	amfContext.ServedGuamiList = newGuamiList
	amfContext.Rcvd = true

	logger.ContextLog.Debugln("AMF context updated from dynamic config successfully")
	return nil
}

func ConvertAccessAndMobilityList(newConfig []nfConfigApi.AccessAndMobility) ([]models.Tai, []models.PlmnSnssai, []models.Guami) {
	newSupportedTais := []models.Tai{}
	var newPlmnSnssaiList []models.PlmnSnssai
	var newGuamiList []models.Guami
	newPlmnSupportItemsMap := make(map[models.PlmnId]map[string]models.Snssai)

	for _, plmnSnssaiTacs := range newConfig {
		newPlmn := *models.NewPlmnId(plmnSnssaiTacs.PlmnId.GetMcc(), plmnSnssaiTacs.PlmnId.GetMnc())
		newSnssai := *models.NewSnssai(plmnSnssaiTacs.Snssai.GetSst())
		if plmnSnssaiTacs.Snssai.GetSd() != "" {
			newSnssai.SetSd(plmnSnssaiTacs.Snssai.GetSd())
		}
		if newPlmnSupportItemsMap[newPlmn] == nil {
			newPlmnSupportItemsMap[newPlmn] = map[string]models.Snssai{}
		}
		newPlmnSupportItemsMap[newPlmn][fmt.Sprintf("%d:%s", newSnssai.GetSst(), newSnssai.GetSd())] = newSnssai
		if len(plmnSnssaiTacs.GetTacs()) == 0 {
			logger.ContextLog.Warnf("empty TACs for %+v (SNssai: %+v)", plmnSnssaiTacs.GetPlmnId(), plmnSnssaiTacs.GetSnssai())
			continue
		}
		for _, tac := range plmnSnssaiTacs.GetTacs() {
			newTai := *models.NewTai(newPlmn, tac)
			newSupportedTais = append(newSupportedTais, newTai)
		}
	}
	newPlmnSnssaiList, newGuamiList = flattenPlmnSnssaiMap(newPlmnSupportItemsMap)
	return newSupportedTais, newPlmnSnssaiList, newGuamiList
}

func flattenPlmnSnssaiMap(plmnSnssaiMap map[models.PlmnId]map[string]models.Snssai) ([]models.PlmnSnssai, []models.Guami) {
	plmnSnssaiList := make([]models.PlmnSnssai, 0, len(plmnSnssaiMap))
	newGuamiList := []models.Guami{}
	for plmn, snssaiSet := range plmnSnssaiMap {
		snssaiList := make([]models.Snssai, 0, len(snssaiSet))
		for _, snssai := range snssaiSet {
			snssaiList = append(snssaiList, snssai)
		}
		sortSNssaiList(snssaiList)
		plmnSnssai := models.NewPlmnSnssai(plmn, snssaiList)
		plmnSnssaiList = append(plmnSnssaiList, *plmnSnssai)
		newGuami := models.NewGuami(*models.NewPlmnIdNid(plmn.GetMcc(), plmn.GetMnc()), factory.AmfConfig.Configuration.AmfId)
		newGuamiList = append(newGuamiList, *newGuami)
	}
	sortPlmnSnssaiList(plmnSnssaiList)
	sortGuamiList(newGuamiList)
	return plmnSnssaiList, newGuamiList
}

func sortPlmnSnssaiList(plmnSnssaiList []models.PlmnSnssai) {
	sort.Slice(plmnSnssaiList, func(i, j int) bool {
		plmnI, plmnJ := plmnSnssaiList[i].GetPlmnId(), plmnSnssaiList[j].GetPlmnId()
		if plmnI.GetMcc() != plmnJ.GetMcc() {
			return plmnI.GetMcc() < plmnJ.GetMcc()
		}
		if plmnI.GetMnc() != plmnJ.GetMnc() {
			return plmnI.GetMnc() < plmnJ.GetMnc()
		}
		return false
	})
}

func sortSNssaiList(snssaiList []models.Snssai) {
	sort.Slice(snssaiList, func(i, j int) bool {
		if snssaiList[i].GetSst() != snssaiList[j].GetSst() {
			return snssaiList[i].GetSst() < snssaiList[j].GetSst()
		}
		return lessSd(snssaiList[i].GetSd(), snssaiList[j].GetSd())
	})
}

// lessSd orders SDs lexicographically, except an absent SD (wildcard) always sorts last.
func lessSd(a, b string) bool {
	if a == "" {
		return false
	}
	if b == "" {
		return true
	}
	return a < b
}

func sortGuamiList(guamiList []models.Guami) {
	sort.Slice(guamiList, func(i, j int) bool {
		plmnI, plmnJ := guamiList[i].GetPlmnId(), guamiList[j].GetPlmnId()
		if plmnI.GetMcc() != plmnJ.GetMcc() {
			return plmnI.GetMcc() < plmnJ.GetMcc()
		}
		if plmnI.GetMnc() != plmnJ.GetMnc() {
			return plmnI.GetMnc() < plmnJ.GetMnc()
		}
		return false
	})
}
