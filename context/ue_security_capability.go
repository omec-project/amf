// Copyright (C) 2026 Intel Corporation
// SPDX-License-Identifier: Apache-2.0

package context

import (
	"github.com/omec-project/ngap/v2/aper"
	"github.com/omec-project/ngap/v2/ngapConvert"
	"github.com/omec-project/ngap/v2/ngapType"
)

// ngapAlgorithmByte maps one algorithm octet of the NAS UE security capability (TS 24.501
// 9.11.3.54: bit 8 is the null algorithm, bits 7 to 1 are algorithms 1 to 7) to the first octet
// of the matching NGAP bitmap (TS 38.413 9.3.1.86: the first bit is algorithm 1, the fourth to
// seventh bits are bits 4 to 1 of the NAS octet). The null algorithm has no bit in NGAP, so the
// NAS octet moves one bit to the left. An octet the UE did not send maps to "no algorithm but
// the null one".
func ngapAlgorithmByte(nasOctets []uint8, index int) uint8 {
	if index >= len(nasOctets) {
		return 0
	}
	return nasOctets[index] << 1
}

// NgapUESecurityCapabilities returns the UE Security Capabilities IE (TS 38.413 9.3.1.86) for
// the UE 5G security capabilities the AMF stores for ue. TS 38.413 forbids modifying or
// truncating the capabilities received over NAS, so all seven NR algorithm bits are carried,
// and the E-UTRA ones the UE sent in octets 5 and 6 of the NAS IE, which an ng-eNB needs.
func (ue *AmfUe) NgapUESecurityCapabilities() ngapType.UESecurityCapabilities {
	stored := ue.UESecurityCapability.Buffer
	if int(ue.UESecurityCapability.Len) < len(stored) {
		stored = stored[:ue.UESecurityCapability.Len]
	}
	bitmap := func(index int) aper.BitString {
		return ngapConvert.ByteToBitString([]byte{ngapAlgorithmByte(stored, index), 0x00}, 16)
	}
	var caps ngapType.UESecurityCapabilities
	caps.NRencryptionAlgorithms.Value = bitmap(0)
	caps.NRintegrityProtectionAlgorithms.Value = bitmap(1)
	caps.EUTRAencryptionAlgorithms.Value = bitmap(2)
	caps.EUTRAintegrityProtectionAlgorithms.Value = bitmap(3)
	return caps
}
