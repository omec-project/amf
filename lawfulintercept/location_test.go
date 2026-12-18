// SPDX-FileCopyrightText: 2026 Forsway Scandinavia AB
// SPDX-License-Identifier: Apache-2.0

package lawfulintercept

import (
	"reflect"
	"testing"

	amfctx "github.com/omec-project/amf/context"
	"github.com/omec-project/openapi/v2/models"
	"github.com/omec-project/util/li/iri"
)

// AMFLocationUpdate and AMFIdentifierAssociation make location mandatory, and TS 33.128
// (tables 6.2.2.2.4-1 and 6.2.2.2.7-1) asks a location taken from NGAP to be encoded as
// Location.locationInfo.userLocation: the tracking area and the NR cell the RAN reported. It is
// said to be current only while the UE is connected; for an idle UE it is the last the RAN
// reported. Where no NR location can be rendered the records keep the minimal form, because
// util refuses an empty location in them.
func TestTheLocationRecordsCarryTheUEsNRCell(t *testing.T) {
	plmn := models.PlmnId{Mcc: "262", Mnc: "01"}
	nrCell := func(tac, cell string) *amfctx.NrCellLocation {
		return &amfctx.NrCellLocation{Tai: *models.NewTai(plmn, tac), Ncgi: *models.NewNcgi(plmn, cell)}
	}
	wantNR := iri.UserLocation{NRLocation: iri.NRLocation{
		TAI:  iri.TAI{PLMNID: iri.PLMNID{MCC: "262", MNC: "01"}, TAC: []byte{0, 0, 1}},
		NCGI: iri.NCGI{PLMNID: iri.PLMNID{MCC: "262", MNC: "01"}, NRCellID: 0x123456789},
	}}
	minimal := iri.Location{LocationInfo: iri.LocationInfo{CurrentLocation: true}}
	current := iri.Location{LocationInfo: iri.LocationInfo{UserLocation: wantNR, CurrentLocation: true}}
	lastKnown := iri.Location{LocationInfo: iri.LocationInfo{UserLocation: wantNR}}

	for _, tc := range []struct {
		name      string
		nr        *amfctx.NrCellLocation
		connected bool
		want      iri.Location
	}{
		{"a connected UE in an NR cell", nrCell("000001", "123456789"), true, current},
		{"an idle UE last seen in an NR cell", nrCell("000001", "123456789"), false, lastKnown},
		{"no NR location", nil, true, minimal},
		{"a cell identity of eight digits", nrCell("000001", "12345678"), true, minimal},
		{"a cell identity that is not hex", nrCell("000001", "12345678z"), true, minimal},
		{"a tracking area code that is not hex", nrCell("00000z", "123456789"), true, minimal},
	} {
		t.Run(tc.name, func(t *testing.T) {
			id := targetIdentity()
			id.NrLocation = tc.nr
			id.Connected3gpp = tc.connected

			records := []struct {
				name string
				got  iri.Location
				ev   any
			}{
				{"the location update", amfLocationUpdate(id).Location, amfLocationUpdate(id)},
				{"the identifier association", amfIdentifierAssociation(id, nil).Location, amfIdentifierAssociation(id, nil)},
			}
			for _, r := range records {
				if !reflect.DeepEqual(r.got, tc.want) {
					t.Errorf("%s carries the location %+v, want %+v", r.name, r.got, tc.want)
				}
				if _, err := iri.EncodeXIRI(r.ev); err != nil {
					t.Errorf("%s does not encode: %v", r.name, err)
				}
			}
		})
	}
}
