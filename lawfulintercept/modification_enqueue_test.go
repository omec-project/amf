// SPDX-FileCopyrightText: 2026 Forsway Scandinavia AB
// SPDX-License-Identifier: Apache-2.0

package lawfulintercept

import (
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/omec-project/util/li/iri"
	"github.com/omec-project/util/li/store"
	"github.com/omec-project/util/li/types"
	"github.com/omec-project/util/li/x2x3"
)

// addrSender records the address each record was enqueued for, in one log shared with the
// test, so the order of enqueues and of the modification's return can be compared.
type addrSender struct {
	addr string
	log  *eventLog
}

func (a addrSender) Send(*x2x3.PDU) error {
	a.log.add("send " + a.addr)
	return nil
}

type eventLog struct {
	mu     sync.Mutex
	events []string
}

func (l *eventLog) add(e string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.events = append(l.events, e)
}

func (l *eventLog) snapshot() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return slices.Clone(l.events)
}

// TestAModificationKeepingTheLabelWaitsForARecordReadBeforeIt pauses a record after
// deliverToTask has read its task and before it is enqueued, and in that window modifies the
// task the way util does — the store first, then applyTaskChange — removing one of its two
// destinations and keeping its label. util answers the ADMF when applyTaskChange returns, so
// that return must come after the paused record is enqueued: returning first acknowledged a
// modification while a record was still to go to the destination it removed.
func TestAModificationKeepingTheLabelWaitsForARecordReadBeforeIt(t *testing.T) {
	const kept, removed = "mdf-kept.example:4000", "mdf-removed.example:4000"

	log := &eventLog{}
	task := types.InterceptTask{
		XID:      testSubstitutionXID,
		Targets:  []types.TargetIdentifier{{Type: types.TargetSUPI, Value: testTargetSUPI}},
		Products: []types.ProductType{types.ProductIRI},
		State:    types.TaskActive,
		Deliveries: []types.DeliveryEndpoint{
			{Type: types.DeliveryX2, Address: kept},
			{Type: types.DeliveryX2, Address: removed},
		},
	}
	st := store.New()
	if !st.Activate(task) {
		t.Fatal("activate")
	}
	sub := &subsystem{
		store:     st,
		senderFor: func(addr string) sender { return addrSender{addr: addr, log: log} },
		ids:       x2x3.NewIdentity(testNEID, amfInterceptionPoint),
	}

	paused, release := make(chan struct{}), make(chan struct{})
	afterTaskRead = func() {
		close(paused)
		<-release
	}
	t.Cleanup(func() { afterTaskRead = nil })

	id := targetUE().IdentitySnapshot()
	tasks := sub.matchingTasks(id)
	delivered := make(chan struct{})
	go func() {
		defer close(delivered)
		sub.deliverIRI(tasks, targetsOf(id), time.Now(), x2x3.DirectionFromTarget,
			amfRegistration(id, iri.RegResult3GPPAccess))
	}()
	select {
	case <-paused:
	case <-time.After(10 * time.Second):
		t.Fatal("the record never reached the point after its task read")
	}

	narrowed := task
	narrowed.Deliveries = task.Deliveries[:1]
	sub.store.Activate(narrowed)
	acknowledged := make(chan struct{})
	go func() {
		defer close(acknowledged)
		sub.applyTaskChange(&task, &narrowed)
		log.add("acknowledged")
	}()

	select {
	case <-acknowledged:
		t.Error("the modification returned while a record read before it was still to be enqueued")
	case <-time.After(200 * time.Millisecond):
	}
	close(release)
	<-delivered
	<-acknowledged

	want := []string{"send " + kept, "send " + removed, "acknowledged"}
	if got := log.snapshot(); !slices.Equal(got, want) {
		t.Errorf("events = %q, want %q: the record read before the modification is enqueued "+
			"before it is acknowledged", got, want)
	}
}
