// SPDX-FileCopyrightText: 2026 Forsway Scandinavia AB
// SPDX-License-Identifier: Apache-2.0

package gmm_test

import (
	ctxt "context"
	"net/http"
	"net/url"
	"os"
	"testing"
	"time"

	gojson "github.com/goccy/go-json"
	"github.com/omec-project/amf/context"
	"github.com/omec-project/amf/factory"
	ngaputil "github.com/omec-project/amf/ngap/util"
	"github.com/omec-project/amf/producer"
	"github.com/omec-project/openapi/v2/models"
	"github.com/omec-project/util/drsm"
	"github.com/omec-project/util/httpwrapper"
	"github.com/omec-project/util/mongoapi"
	"go.mongodb.org/mongo-driver/v2/bson"
)

// storedContext serves one UE's stored context to every lookup. The embedded interface is nil: any
// other datastore call panics.
type storedContext struct {
	mongoapi.DBInterface
	raw []byte
}

func (s storedContext) RestfulAPIGetOne(string, bson.M) (map[string]any, error) {
	doc := map[string]any{}
	return doc, gojson.Unmarshal(s.raw, &doc)
}

// acceptingDrsm accepts every release.
type acceptingDrsm struct{ drsm.DrsmInterface }

func (acceptingDrsm) ReleaseInt32ID(int32) error { return nil }

// registeredUe returns a registered UE with a RAN connection and the given PDU session, which is
// not in the pool.
func registeredUe(t *testing.T, supi, gnbID string, pduSessionID int32) *context.AmfUe {
	t.Helper()

	const access = models.ACCESSTYPE__3_GPP_ACCESS
	self := context.AMF_Self()
	ran := self.NewAmfRanId(gnbID)
	ran.AnType = access
	ran.Conn = &ngaputil.TestConn{}
	t.Cleanup(func() { self.AmfRanPool.Delete(gnbID) })

	ue := self.NewAmfUe("")
	ue.SetSupi(supi)
	// A strict decode refuses an empty ngKSI type.
	ue.NgKsi = models.NgKsi{Tsc: models.SCTYPE_NATIVE, Ksi: 0}
	ue.State[access].Set(context.Registered)
	ranUe, err := ran.NewRanUe(1)
	if err != nil {
		t.Fatalf("NewRanUe: %v", err)
	}
	ue.AttachRanUe(ranUe)
	session := context.NewSmContext(pduSessionID)
	session.SetAccessType(access)
	ue.StoreSmContext(pduSessionID, session)
	return ue
}

// After a restart the AMF holds no UE. One that registers by its SUCI gets a new context, and the
// UDM has the AMF deregister the UE's old registration, for which the AMF restores the old context
// by SUPI. The UE does not answer that deregistration, so T3522 aborts it and removes the old
// context, by then replaced in the pool by the new one. The SMF must still reach the new one.
func TestARegisteredUeIsFoundAfterItsOldContextIsDeregistered(t *testing.T) {
	const (
		supi    = "imsi-208930100009941"
		session = 2
	)
	self := context.AMF_Self()
	config, store, ids, client := factory.AmfConfig.Configuration, self.EnableDbStore, self.Drsm, mongoapi.CommonDBClient
	guamis, t3522 := self.ServedGuamiList, self.T3522Cfg
	t.Cleanup(func() {
		factory.AmfConfig.Configuration, self.EnableDbStore, self.Drsm, mongoapi.CommonDBClient = config, store, ids, client
		self.ServedGuamiList, self.T3522Cfg = guamis, t3522
		self.UePool.Delete(supi)
	})
	noKafka := false
	factory.AmfConfig.Configuration = &factory.Configuration{KafkaInfo: factory.KafkaInfo{EnableKafka: &noKafka}}
	self.ServedGuamiList = []models.Guami{{PlmnId: models.PlmnIdNid{Mcc: "208", Mnc: "93"}, AmfId: "cafe00"}}
	self.T3522Cfg = factory.TimerValue{Enable: true, ExpireTime: 250 * time.Millisecond, MaxRetryTimes: 1}

	raw, err := gojson.Marshal(registeredUe(t, supi, "208:93:0000b1", 1))
	if err != nil {
		t.Fatalf("marshalling the old context: %v", err)
	}
	current := registeredUe(t, supi, "208:93:0000b2", session)
	self.EnableDbStore, self.Drsm, mongoapi.CommonDBClient = true, acceptingDrsm{}, storedContext{raw: raw}
	t.Cleanup(current.Remove)

	deregistration := models.DeregistrationData{}
	deregistration.SetDeregReason("SUBSCRIPTION_WITHDRAWN")
	answer := producer.HandleDeregistrationNotification(ctxt.Background(), &httpwrapper.Request{
		Params: map[string]string{"supi": supi},
		URL:    &url.URL{Path: "/deregistration-notify"},
		Body:   deregistration,
	})
	if answer.Status != http.StatusNoContent {
		t.Fatalf("the deregistration notification was answered %d, want 204", answer.Status)
	}
	old, ok := self.AmfUeFindBySupiLocal(supi)
	if !ok || !old.State[models.ACCESSTYPE__3_GPP_ACCESS].Is(context.DeregistrationInitiated) {
		t.Fatal("the notification did not restore the old context and start deregistering it")
	}

	// As HandleInitialRegistration does, but without its abort of the old deregistration
	// (abortReplacedDeregistration), so that T3522 is what ends it.
	self.AddAmfUeToUePool(current, supi)

	// The old context's goroutine runs the removal and ends after it, and accepts no message then.
	deadline := time.Now().Add(5 * time.Second)
	for old.EventChannel.SubmitMessage(context.FuncMsg(func() {})) {
		time.Sleep(time.Millisecond)
		if time.Now().After(deadline) {
			t.Fatal("T3522 did not remove the old context")
		}
	}

	if found, _ := self.AmfUeFindBySupiLocal(supi); found != current {
		t.Errorf("after the old context's removal the pool holds %p, want the current context %p", found, current)
	}

	n1Msg, err := os.CreateTemp(t.TempDir(), "n1")
	if err != nil {
		t.Fatal(err)
	}
	if _, err = n1Msg.Write([]byte{0x2e}); err != nil {
		t.Fatal(err)
	}
	data := models.NewN1N2MessageTransferReqData()
	data.SetPduSessionId(session)
	data.SetN1MessageContainer(models.N1MessageContainer{N1MessageClass: models.N1MESSAGECLASS_SM})
	answer = producer.HandleN1N2MessageTransferRequest(&httpwrapper.Request{
		Params: map[string]string{"ueContextId": supi, "reqUri": "/n1-n2-messages"},
		Body:   models.N1N2MessageTransferRequest{JsonData: data, BinaryDataN1Message: &n1Msg},
	})
	if answer.Status != http.StatusOK {
		t.Errorf("a transfer for the registered UE's session was answered %d, want 200: %+v", answer.Status, answer.Body)
	}
}
