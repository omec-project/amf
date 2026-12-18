// SPDX-FileCopyrightText: 2026 Forsway Scandinavia AB
// SPDX-License-Identifier: Apache-2.0

package context

import (
	"net"
	"testing"
	"time"

	"github.com/omec-project/openapi/v2/models"
)

// The snapshot carries the UE's NR cell and tracking area for the interception records'
// location, and whether the UE is connected, which decides whether that location is current.
// A RanUe keeps each RAT's last report, so the snapshot reports the NR location only while it
// is the newer: a UE that moved to an E-UTRA cell would otherwise be placed in the NR cell it
// left.
func TestTheSnapshotCarriesTheUEsCurrentNRLocation(t *testing.T) {
	plmn := models.PlmnId{Mcc: "208", Mnc: "93"}
	earlier := time.Date(2026, 12, 8, 10, 0, 0, 0, time.UTC)
	later := earlier.Add(time.Minute)
	nrAt := func(ts *time.Time) *models.NrLocation {
		nr := models.NewNrLocation(*models.NewTai(plmn, "000001"), *models.NewNcgi(plmn, "000000010"))
		if ts != nil {
			nr.SetUeLocationTimestamp(*ts)
		}
		return nr
	}
	eutraAt := func(ts time.Time) *models.EutraLocation {
		eutra := models.NewEutraLocation(*models.NewTai(plmn, "000002"), *models.NewEcgi(plmn, "0000001"))
		eutra.SetUeLocationTimestamp(ts)
		return eutra
	}

	for _, tc := range []struct {
		name   string
		loc    models.UserLocation
		wantNR bool
	}{
		{"no location", models.UserLocation{}, false},
		{"an NR cell", models.UserLocation{NrLocation: nrAt(&later)}, true},
		{"an NR cell after an E-UTRA one", models.UserLocation{NrLocation: nrAt(&later), EutraLocation: eutraAt(earlier)}, true},
		{"an E-UTRA cell after an NR one", models.UserLocation{NrLocation: nrAt(&earlier), EutraLocation: eutraAt(later)}, false},
		{"an E-UTRA cell after an NR one with no time", models.UserLocation{NrLocation: nrAt(nil), EutraLocation: eutraAt(later)}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ue := &AmfUe{}
			ue.init()
			ue.SetLocation(tc.loc)

			got := ue.IdentitySnapshot().NrLocation
			if !tc.wantNR {
				if got != nil {
					t.Fatalf("the snapshot reports the NR location %+v, want none", got)
				}
				return
			}
			if got == nil {
				t.Fatal("the snapshot reports no NR location, want the UE's NR cell")
			}
			if got.Tai.GetPlmnId() != plmn || got.Tai.GetTac() != "000001" ||
				got.Ncgi.GetPlmnId() != plmn || got.Ncgi.GetNrCellId() != "000000010" {
				t.Errorf("the snapshot reports %+v, want TAI 208-93/000001 and cell 000000010", *got)
			}
		})
	}
}

// Connected means a live N2 connection, not a RanUe: a context restored from the database
// carries a RanUe, and the location stored with it is the last one known before the restart,
// which the interception records must not mark as current.
func TestTheSnapshotSaysWhetherTheUEIsConnected(t *testing.T) {
	withSctpLb(t, false)
	liveConn, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatalf("open a connection to stand in for the association: %v", err)
	}
	defer liveConn.Close()

	ue := &AmfUe{}
	ue.init()
	if ue.IdentitySnapshot().Connected3gpp {
		t.Fatal("a UE with no N2 connection is reported connected")
	}
	ue.RanUe[models.ACCESSTYPE__3_GPP_ACCESS] = &RanUe{Ran: &AmfRan{Conn: liveConn}}
	if !ue.IdentitySnapshot().Connected3gpp {
		t.Error("a UE with an N2 connection over 3GPP access is reported not connected")
	}

	// The shape a context comes back in from the database: a RanUe whose RAN lost its
	// transport in serialisation.
	restored := ueWithRanUe(&RanUe{Ran: restoredRan()})
	if restored.IdentitySnapshot().Connected3gpp {
		t.Error("a UE restored from the database, with no live N2 connection, is reported connected")
	}
}

// The snapshot reads the RanUe's RAN, which a path switch repoints with SetRan under the RanUe's
// own lock while the interception scan takes snapshots on another goroutine. Under -race this
// fails if the snapshot reads the RAN without that lock.
func TestTheSnapshotDoesNotRaceAPathSwitch(t *testing.T) {
	withSctpLb(t, false)
	liveConn, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatalf("open a connection to stand in for the association: %v", err)
	}
	defer liveConn.Close()

	source, target := &AmfRan{Conn: liveConn}, &AmfRan{Conn: liveConn}
	ranUe := &RanUe{Ran: source}
	ue := ueWithRanUe(ranUe)

	done := make(chan struct{})
	go func() {
		defer close(done)
		for i := range 200 {
			if i%2 == 0 {
				ranUe.SetRan(target)
			} else {
				ranUe.SetRan(source)
			}
		}
	}()
	for range 200 {
		if !ue.IdentitySnapshot().Connected3gpp {
			t.Fatal("a UE whose RAN is switching between two live associations was reported not connected")
		}
	}
	<-done
}
