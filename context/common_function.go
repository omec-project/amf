// Copyright 2019 free5GC.org
//
// SPDX-License-Identifier: Apache-2.0
//

package context

import (
	"reflect"
	"slices"

	"github.com/omec-project/amf/logger"
	"github.com/omec-project/openapi/v2/models"
)

func CompareUserLocation(loc1 models.UserLocation, loc2 models.UserLocation) bool {
	if loc1.HasEutraLocation() && loc2.HasEutraLocation() {
		eutraloc1 := loc1.GetEutraLocation()
		eutraloc2 := loc2.GetEutraLocation()
		eutraloc1.UeLocationTimestamp = nil
		eutraloc2.UeLocationTimestamp = nil
		return reflect.DeepEqual(eutraloc1, eutraloc2)
	}
	if loc1.HasN3gaLocation() && loc2.HasN3gaLocation() {
		return reflect.DeepEqual(loc1, loc2)
	}
	if loc1.HasNrLocation() && loc2.HasNrLocation() {
		nrloc1 := loc1.GetNrLocation()
		nrloc2 := loc2.GetNrLocation()
		nrloc1.UeLocationTimestamp = nil
		nrloc2.UeLocationTimestamp = nil
		return reflect.DeepEqual(nrloc1, nrloc2)
	}

	return false
}

func InTaiList(servedTai models.Tai, taiList []models.Tai) bool {
	for _, tai := range taiList {
		if reflect.DeepEqual(tai, servedTai) {
			return true
		}
	}
	return false
}

func IsTaiEqual(servedTai models.Tai, targetTai models.Tai) bool {
	servedPlmnID, targetPlmnID := servedTai.GetPlmnId(), targetTai.GetPlmnId()
	return servedPlmnID.GetMcc() == targetPlmnID.GetMcc() && servedPlmnID.GetMnc() == targetPlmnID.GetMnc() &&
		servedTai.GetTac() == targetTai.GetTac()
}

func TacInAreas(targetTac string, areas []models.Area) bool {
	for _, area := range areas {
		if slices.Contains(area.GetTacs(), targetTac) {
			return true
		}
	}
	return false
}

func AttachSourceUeTargetUe(sourceUe, targetUe *RanUe) {
	if sourceUe == nil {
		logger.ContextLog.Error("Source Ue is Nil")
		return
	}
	if targetUe == nil {
		logger.ContextLog.Error("Target Ue is Nil")
		return
	}
	amfUe := sourceUe.AmfUe
	if amfUe == nil {
		logger.ContextLog.Error("AmfUe is Nil")
		return
	}
	targetUe.SetAmfUe(amfUe)
	targetUe.SourceUe = sourceUe
	sourceUe.TargetUe = targetUe
}

func DetachSourceUeTargetUe(ranUe *RanUe) {
	if ranUe == nil {
		logger.ContextLog.Error("ranUe is Nil")
		return
	}
	if ranUe.TargetUe != nil {
		targetUe := ranUe.TargetUe

		ranUe.TargetUe = nil
		targetUe.SourceUe = nil
	} else if ranUe.SourceUe != nil {
		source := ranUe.SourceUe

		ranUe.SourceUe = nil
		source.TargetUe = nil
	}
}
