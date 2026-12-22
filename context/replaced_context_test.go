// SPDX-FileCopyrightText: 2026 Forsway Scandinavia AB
// SPDX-License-Identifier: Apache-2.0

package context

import "testing"

// A UE that registers again can get a new context, which HandleInitialRegistration stores in the
// pool over the one before it. Removing the old one afterwards must leave the new one there.
func TestRemovingAReplacedContextLeavesItsReplacementInThePool(t *testing.T) {
	const supi = "imsi-208930100009931"
	self := AMF_Self()
	if self.EnableDbStore {
		t.Fatal("the datastore is enabled: a miss in the pool could be answered from it")
	}

	t.Cleanup(func() { self.UePool.Delete(supi) })

	replaced, current := &AmfUe{}, &AmfUe{}
	for _, ue := range []*AmfUe{replaced, current} {
		ue.init()
		self.AddAmfUeToUePool(ue, supi)
	}

	replaced.Remove()
	if found, ok := self.AmfUeFindBySupi(supi); !ok || found != current {
		t.Errorf("after the replaced context's removal, a lookup by SUPI found %p, want the current context %p",
			found, current)
	}

	current.Remove()
	if _, ok := self.AmfUeFindBySupi(supi); ok {
		t.Error("the current context is still in the pool after its own removal")
	}
}
