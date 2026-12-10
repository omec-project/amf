// Copyright (C) 2026 Intel Corporation
// SPDX-License-Identifier: Apache-2.0

package context

import (
	"testing"

	"github.com/omec-project/nas/v2/nasType"
	"github.com/omec-project/ngap/v2/aper"
)

// The UE Security Capabilities IE carries the NAS UE security capability unmodified and
// untruncated (TS 38.413 9.3.1.86): bits 7 to 1 of each NAS octet (TS 24.501 9.11.3.54) become
// the first to seventh bit of the matching NGAP bitmap, and an octet the UE did not send maps to
// "no algorithm but the null one".
func TestNgapUESecurityCapabilities(t *testing.T) {
	tests := []struct {
		name string
		nas  []uint8
		want [4]uint8 // first octet of NR encryption, NR integrity, E-UTRA encryption, E-UTRA integrity
	}{
		{"no capabilities stored", nil, [4]uint8{}},
		{"NR only", []uint8{0xf0, 0xe0}, [4]uint8{0xe0, 0xc0, 0x00, 0x00}},
		{"NR and E-UTRA", []uint8{0x28, 0x20, 0x60, 0x20}, [4]uint8{0x50, 0x40, 0xc0, 0x40}},
		{"every algorithm", []uint8{0xff, 0xff, 0xff, 0xff}, [4]uint8{0xfe, 0xfe, 0xfe, 0xfe}},
		{"spare octets ignored", []uint8{0x20, 0x20, 0x20, 0x20, 0xff, 0xff}, [4]uint8{0x40, 0x40, 0x40, 0x40}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ue := &AmfUe{}
			if tt.nas != nil {
				capability := nasType.NewUESecurityCapability(0)
				capability.SetLen(uint8(len(tt.nas)))
				copy(capability.Buffer, tt.nas)
				ue.UESecurityCapability = *capability
			}

			caps := ue.NgapUESecurityCapabilities()
			for i, bitmap := range []struct {
				name  string
				value aper.BitString
			}{
				{"NR encryption", caps.NRencryptionAlgorithms.Value},
				{"NR integrity", caps.NRintegrityProtectionAlgorithms.Value},
				{"E-UTRA encryption", caps.EUTRAencryptionAlgorithms.Value},
				{"E-UTRA integrity", caps.EUTRAintegrityProtectionAlgorithms.Value},
			} {
				bytes, length := bitmap.value.Bytes, bitmap.value.BitLength
				if length != 16 || len(bytes) != 2 {
					t.Errorf("%s bitmap is %d bits in %d octets, want 16 in 2", bitmap.name, length, len(bytes))
					continue
				}
				if bytes[0] != tt.want[i] || bytes[1] != 0 {
					t.Errorf("%s bitmap = %x, want %02x00", bitmap.name, bytes, tt.want[i])
				}
			}
		})
	}
}
