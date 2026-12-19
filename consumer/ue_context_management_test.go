// Copyright (C) 2026 Intel Corporation
// SPDX-License-Identifier: Apache-2.0

package consumer

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path"
	"testing"

	amfContext "github.com/omec-project/amf/context"
	"github.com/omec-project/amf/factory"
	"github.com/omec-project/openapi/v2/models"
)

func TestImsVoPsIndication(t *testing.T) {
	tests := []struct {
		name string
		cfg  *factory.Configuration
		want models.ImsVoPs
	}{
		{"no configuration", nil, models.IMSVOPS_HOMOGENEOUS_NON_SUPPORT},
		{"feature support not configured", &factory.Configuration{}, models.IMSVOPS_HOMOGENEOUS_NON_SUPPORT},
		{
			"IMS VoPS supported",
			&factory.Configuration{NetworkFeatureSupport5GS: &factory.NetworkFeatureSupport5GS{Enable: true, ImsVoPS: 1}},
			models.IMSVOPS_HOMOGENEOUS_SUPPORT,
		},
		{
			"IMS VoPS not supported",
			&factory.Configuration{NetworkFeatureSupport5GS: &factory.NetworkFeatureSupport5GS{Enable: true, ImsVoPS: 0}},
			models.IMSVOPS_HOMOGENEOUS_NON_SUPPORT,
		},
		{
			"feature support IE disabled",
			&factory.Configuration{NetworkFeatureSupport5GS: &factory.NetworkFeatureSupport5GS{Enable: false, ImsVoPS: 1}},
			models.IMSVOPS_HOMOGENEOUS_NON_SUPPORT,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			origAmfConfig := factory.AmfConfig
			t.Cleanup(func() { factory.AmfConfig = origAmfConfig })
			factory.AmfConfig = factory.Config{Configuration: tc.cfg}

			if got := imsVoPsIndication(); got != tc.want {
				t.Fatalf("imsVoPsIndication() = %s, want %s", got, tc.want)
			}
		})
	}
}

func TestUeCmRegistrationSendsConfiguredImsVoPs(t *testing.T) {
	self := amfContext.AMF_Self()
	originalNfID := self.NfId
	originalServedGuamiList := append([]models.Guami(nil), self.ServedGuamiList...)
	origAmfConfig := factory.AmfConfig
	t.Cleanup(func() {
		self.NfId = originalNfID
		self.ServedGuamiList = originalServedGuamiList
		factory.AmfConfig = origAmfConfig
	})
	self.NfId = testNfInstanceID
	self.ServedGuamiList = []models.Guami{{
		PlmnId: models.PlmnIdNid{Mcc: "001", Mnc: "01"},
		AmfId:  testAmfID,
	}}

	tests := []struct {
		name       string
		accessType models.AccessType
		imsVoPS    uint8
		wantPath   string
		want       models.ImsVoPs
	}{
		{"3GPP supported", models.ACCESSTYPE__3_GPP_ACCESS, 1, "amf-3gpp-access", models.IMSVOPS_HOMOGENEOUS_SUPPORT},
		{"3GPP not supported", models.ACCESSTYPE__3_GPP_ACCESS, 0, "amf-3gpp-access", models.IMSVOPS_HOMOGENEOUS_NON_SUPPORT},
		{"non-3GPP supported", models.ACCESSTYPE_NON_3_GPP_ACCESS, 1, "amf-non-3gpp-access", models.IMSVOPS_HOMOGENEOUS_SUPPORT},
		{"non-3GPP not supported", models.ACCESSTYPE_NON_3_GPP_ACCESS, 0, "amf-non-3gpp-access", models.IMSVOPS_HOMOGENEOUS_NON_SUPPORT},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			factory.AmfConfig = factory.Config{Configuration: &factory.Configuration{
				NetworkFeatureSupport5GS: &factory.NetworkFeatureSupport5GS{Enable: true, ImsVoPS: tc.imsVoPS},
			}}

			var receivedMethod, receivedPath string
			var received map[string]any
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				receivedMethod = r.Method
				receivedPath = r.URL.Path
				defer r.Body.Close()
				body, err := io.ReadAll(r.Body)
				if err != nil {
					t.Errorf("failed to read request body: %v", err)
				}
				if err := json.Unmarshal(body, &received); err != nil {
					t.Errorf("failed to decode request body: %v", err)
				}
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusOK)
				if _, err := w.Write(body); err != nil {
					t.Errorf("failed to write response body: %v", err)
				}
			}))
			defer server.Close()

			ue := &amfContext.AmfUe{
				NudmUECMUri: server.URL,
				Supi:        testSupi,
				PlmnId:      models.PlmnId{Mcc: "001", Mnc: "01"},
			}

			problemDetails, err := UeCmRegistration(t.Context(), ue, tc.accessType, true)
			if err != nil {
				t.Fatalf("UeCmRegistration returned error: %v", err)
			}
			if problemDetails != nil {
				t.Fatalf("expected no problem details, got %+v", problemDetails)
			}
			// Close waits for the handler, which orders its writes before these reads.
			server.Close()
			if receivedMethod != http.MethodPut {
				t.Fatalf("expected PUT request, got %s", receivedMethod)
			}
			if path.Base(receivedPath) != tc.wantPath {
				t.Fatalf("unexpected request path %s", receivedPath)
			}
			if got := received["imsVoPs"]; got != string(tc.want) {
				t.Fatalf("imsVoPs = %v, want %s", got, tc.want)
			}
			wantCallback := self.GetSbiUri() + "/namf-callback/v1/" + testSupi + "/deregistration-notify"
			if got := received["deregCallbackUri"]; got != wantCallback {
				t.Fatalf("deregCallbackUri = %v, want %s", got, wantCallback)
			}
		})
	}
}
