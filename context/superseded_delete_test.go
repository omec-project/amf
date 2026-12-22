// Copyright (C) 2026 Intel Corporation
// SPDX-License-Identifier: Apache-2.0

package context

import (
	ctxt "context"
	"slices"
	"testing"
	"time"
)

// A release of a context that the pool no longer holds must leave the stored context: it is
// matched by SUPI, and is the one the UE's current context is restored from after a restart.
func TestReleasingAReplacedContextKeepsTheStoredContext(t *testing.T) {
	const supi = "imsi-208930100009951"
	self := AMF_Self()
	fake := newOrderDB()
	withWriter(t, 1, 4, fake)
	originalDrsm := self.Drsm
	self.Drsm = releasingDrsm{}
	t.Cleanup(func() {
		self.Drsm = originalDrsm
		self.UePool.Delete(supi)
	})

	replaced, current := storableUe(supi), storableUe(supi)
	if previous := self.AddAmfUeToUePool(replaced, supi); previous != nil {
		t.Fatalf("pooling the first context replaced %p, want none", previous)
	}
	if previous := self.AddAmfUeToUePool(current, supi); previous != replaced {
		t.Fatalf("pooling the second context replaced %p, want %p", previous, replaced)
	}
	if previous := self.AddAmfUeToUePool(current, supi); previous != nil {
		t.Fatalf("pooling a context again replaced %p, want none", previous)
	}
	StoreContextInDB(current)

	RemoveUeAndDeleteItsContext(replaced)
	if found, _ := self.AmfUeFindBySupiLocal(supi); found != current {
		t.Errorf("the pool holds %p, want the current context %p", found, current)
	}

	// The current context's own release still deletes it, and only that delete lands.
	RemoveUeAndDeleteItsContext(current)
	got := fake.awaitLanded(t, 2)
	if want := []string{"store " + supi, "delete " + supi}; !slices.Equal(got, want) {
		t.Errorf("landed %v, want %v", got, want)
	}
	select {
	case op := <-fake.landed:
		t.Errorf("%q landed too: the replaced context's release deleted the stored context", op)
	default:
	}
}

// The pool is read when the delete's turn comes: a context pooled and stored while the delete
// waits in the queue must keep its document as well.
func TestAContextPooledWhileADeleteIsQueuedKeepsTheStoredContext(t *testing.T) {
	const supi = "imsi-208930100009952"
	self := AMF_Self()
	fake := newOrderDB()
	fake.holdStores()
	withWriter(t, 1, 4, fake)
	t.Cleanup(func() { self.UePool.Delete(supi) })

	released := storableUe(supi)
	StoreContextInDB(released)
	<-fake.storeEntered
	deleted := deleteInBackground(released)
	if !stillWaiting(deleted) {
		t.Fatal("the delete did not wait for the store ahead of it")
	}

	self.AddAmfUeToUePool(storableUe(supi), supi)
	close(fake.releaseStore)
	select {
	case <-deleted:
	case <-time.After(5 * time.Second):
		t.Fatal("DeleteContextFromDB never returned")
	}

	fake.awaitLanded(t, 1)
	select {
	case op := <-fake.landed:
		t.Errorf("%q landed: the delete was not skipped", op)
	default:
	}
}

func TestRunOnEventChannel(t *testing.T) {
	newUe := func(t *testing.T) *AmfUe {
		ue := storableUe("")
		ue.SetEventChannel(t.Context())
		return ue
	}

	t.Run("waits until fn has run", func(t *testing.T) {
		ue, ran := newUe(t), false
		if !ue.RunOnEventChannel(t.Context(), func() { ran = true }) || !ran {
			t.Error("fn had not run when the call returned")
		}
		ue.Remove()
	})

	t.Run("fn may remove the UE", func(t *testing.T) {
		ue := newUe(t)
		if !ue.RunOnEventChannel(t.Context(), ue.Remove) {
			t.Error("reported that fn did not run")
		}
	})

	t.Run("no event channel", func(t *testing.T) {
		if storableUe("").RunOnEventChannel(t.Context(), func() { t.Error("fn ran") }) {
			t.Error("reported that fn ran")
		}
	})

	t.Run("removed UE", func(t *testing.T) {
		ue := newUe(t)
		ue.Remove()
		if ue.RunOnEventChannel(t.Context(), func() { t.Error("fn ran") }) {
			t.Error("reported that fn ran")
		}
	})

	t.Run("stops waiting with ctx", func(t *testing.T) {
		ue := newUe(t)
		busy := make(chan struct{})
		ue.RunSerialized(func() { <-busy })
		ctx, cancel := ctxt.WithTimeout(t.Context(), 20*time.Millisecond)
		defer cancel()
		if ue.RunOnEventChannel(ctx, func() {}) {
			t.Error("reported that fn ran while the channel was busy")
		}
		close(busy)
		ue.Remove()
	})
}
