// Copyright (C) 2026 Intel Corporation
// SPDX-License-Identifier: Apache-2.0

package producer

import (
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/omec-project/amf/context"
	"github.com/omec-project/openapi/v2/models"
	"github.com/omec-project/openapi/v2/utils"
)

// assertMandatoryIeMissing checks for a 400 MANDATORY_IE_MISSING whose detail names wantIe,
// so each test shows which check rejected the request.
func assertMandatoryIeMissing(t *testing.T, problem *models.ProblemDetails, wantIe string) {
	t.Helper()
	if problem == nil {
		t.Fatal("no ProblemDetails, want a 400 MANDATORY_IE_MISSING")
	}
	if problem.GetStatus() != http.StatusBadRequest || problem.GetCause() != utils.CauseMandatoryIeMissing {
		t.Fatalf("status %d cause %q (%s), want 400 %s", problem.GetStatus(), problem.GetCause(),
			problem.GetDetail(), utils.CauseMandatoryIeMissing)
	}
	if !strings.Contains(problem.GetDetail(), wantIe) {
		t.Fatalf("detail %q does not name %s", problem.GetDetail(), wantIe)
	}
}

// binaryPart opens a file holding data, as the multipart decoder hands a binary part over.
func binaryPart(t *testing.T, data []byte) *os.File {
	t.Helper()
	path := filepath.Join(t.TempDir(), "part.bin")
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatalf("write binary part: %v", err)
	}
	file, err := os.Open(path)
	if err != nil {
		t.Fatalf("open binary part: %v", err)
	}
	t.Cleanup(func() { _ = file.Close() })
	return file
}

// smTransferRequest builds an SM-class N2 transfer carrying smInfo (none if nil) and an N2
// binary part, so it passes the attachment check and reaches the smInfo checks.
func smTransferRequest(t *testing.T, smInfo *models.N2SmInformation) models.N1N2MessageTransferRequest {
	t.Helper()
	container := models.NewN2InfoContainer(models.N2INFORMATIONCLASS_SM)
	if smInfo != nil {
		container.SetSmInfo(*smInfo)
	}
	data := models.NewN1N2MessageTransferReqData()
	data.SetPduSessionId(1)
	data.SetN2InfoContainer(*container)
	request := models.NewN1N2MessageTransferRequest()
	request.SetJsonData(*data)
	request.SetBinaryDataN2Information(binaryPart(t, []byte{0x00, 0x01}))
	return *request
}

// SM-class N2 information without smInfo is rejected before it is forwarded or queued,
// since both paths dereference it (TS 29.518 clause 6.1.6.2.15).
func TestN1N2TransferRejectsSmClassWithoutSmInfo(t *testing.T) {
	ue := resultUe(t, "imsi-208930100009411")

	_, _, problem, transferErr := N1N2MessageTransferProcedure(ue.GetSupi(), n1n2MessagesURI, smTransferRequest(t, nil))

	if transferErr != nil {
		t.Fatalf("transfer error %+v, want a ProblemDetails", transferErr)
	}
	assertMandatoryIeMissing(t, problem, "[SmInfo]")
}

// A PDU Session Resource Setup Request without an S-NSSAI is rejected: the NGAP item needs
// one (TS 38.413 clause 9.2.1.1), and building it dereferenced the absent sNssai.
func TestN1N2TransferRejectsSetupRequestWithoutSnssai(t *testing.T) {
	ue := resultUe(t, "imsi-208930100009412")

	smInfo := models.NewN2SmInformation(1)
	content := models.NewN2InfoContent(*models.NewRefToBinaryData("n2"))
	content.SetNgapIeType(models.NGAPIETYPE_PDU_RES_SETUP_REQ)
	smInfo.SetN2InfoContent(*content)

	_, _, problem, transferErr := N1N2MessageTransferProcedure(ue.GetSupi(), n1n2MessagesURI, smTransferRequest(t, smInfo))

	if transferErr != nil {
		t.Fatalf("transfer error %+v, want a ProblemDetails", transferErr)
	}
	assertMandatoryIeMissing(t, problem, "[SNssai]")
}

// A request whose multipart body had no JSON part leaves JsonData unset.
func TestN1N2TransferRejectsMissingJsonData(t *testing.T) {
	ue := resultUe(t, "imsi-208930100009413")

	_, _, problem, transferErr := N1N2MessageTransferProcedure(ue.GetSupi(), n1n2MessagesURI, *models.NewN1N2MessageTransferRequest())

	if transferErr != nil {
		t.Fatalf("transfer error %+v, want a ProblemDetails", transferErr)
	}
	assertMandatoryIeMissing(t, problem, "[N1MessageContainer]/[N2InfoContainer]")
}

// A declared container whose binary part is missing or empty is rejected instead of paging the
// UE for a transfer that would fail once it responds.
func TestN1N2TransferRejectsDeclaredContainerWithoutAttachment(t *testing.T) {
	for name, tc := range map[string]struct {
		supi   string
		build  func(*models.N1N2MessageTransferReqData, *models.N1N2MessageTransferRequest)
		wantIe string
	}{
		"N2 container, no part": {
			supi: "imsi-208930100009415",
			build: func(data *models.N1N2MessageTransferReqData, _ *models.N1N2MessageTransferRequest) {
				data.SetN2InfoContainer(*models.NewN2InfoContainer(models.N2INFORMATIONCLASS_SM))
			},
			wantIe: "[binaryDataN2Information]",
		},
		"N1 container, empty part": {
			supi: "imsi-208930100009416",
			build: func(data *models.N1N2MessageTransferReqData, request *models.N1N2MessageTransferRequest) {
				data.SetN1MessageContainer(*models.NewN1MessageContainer(models.N1MESSAGECLASS_SM,
					*models.NewRefToBinaryData("n1")))
				request.SetBinaryDataN1Message(binaryPart(t, nil))
			},
			wantIe: "[binaryDataN1Message]",
		},
	} {
		t.Run(name, func(t *testing.T) {
			ue := resultUe(t, tc.supi)
			data := models.NewN1N2MessageTransferReqData()
			data.SetPduSessionId(1)
			request := models.NewN1N2MessageTransferRequest()
			tc.build(data, request)
			request.SetJsonData(*data)

			_, _, problem, transferErr := N1N2MessageTransferProcedure(ue.GetSupi(), n1n2MessagesURI, *request)

			if transferErr != nil {
				t.Fatalf("transfer error %+v, want a ProblemDetails", transferErr)
			}
			assertMandatoryIeMissing(t, problem, tc.wantIe)
		})
	}
}

// A handover whose target RAN node ID is null fails before a UE context is created
// (TS 29.518 clause 6.1.6.2.44 makes it mandatory), instead of answering 201.
func TestCreateUEContextRejectsNullTargetRanNodeId(t *testing.T) {
	const ueContextID = "imsi-208930100009417"
	targetId := models.NewNgRanTargetId(*models.NewNullableGlobalRanNodeId(nil),
		*models.NewTai(*models.NewPlmnId("208", "93"), "000001"))
	createData := models.NewUeContextCreateData(*models.NewUeContext(), *targetId,
		*models.NewN2InfoContent(*models.NewRefToBinaryData("n2")), nil)
	request := models.NewCreateUEContextRequest()
	request.SetJsonData(*createData)

	created, createErr := createUEContextProcedure(ueContextID, *request)

	if created != nil {
		t.Fatalf("created %+v, want a handover failure", created)
	}
	problem, _ := createErr.GetErrorOk()
	if problem.GetStatus() != http.StatusForbidden || problem.GetCause() != utils.CauseHandoverFailure {
		t.Fatalf("status %d cause %q, want 403 %s", problem.GetStatus(), problem.GetCause(), utils.CauseHandoverFailure)
	}
	if _, ok := context.AMF_Self().AmfUeFindByUeContextID(ueContextID); ok {
		t.Error("a UE context was created for the failed handover")
	}
}

// The modify used to store a *SubscriptionDataAmf while every reader asserts the value
// type, so the next lookup or status notification panicked.
func TestAMFStatusSubscribeModifyKeepsSubscriptionReadable(t *testing.T) {
	amfSelf := context.AMF_Self()
	original := models.NewSubscriptionDataAmf("http://nf.example/status")
	original.SetGuamiList([]models.Guami{*models.NewGuami(*models.NewPlmnIdNid("208", "93"), "cafe00")})
	subscriptionID := amfSelf.NewAMFStatusSubscription(*original)
	t.Cleanup(func() { amfSelf.AMFStatusSubscriptions.Delete(subscriptionID) })

	update := models.NewSubscriptionDataAmf("http://nf.example/status2")
	update.SetGuamiList([]models.Guami{*models.NewGuami(*models.NewPlmnIdNid("208", "93"), "cafe01")})

	if _, problem := AMFStatusChangeSubscribeModifyProcedure(subscriptionID, *update); problem != nil {
		t.Fatalf("modify failed: %s", problem.GetDetail())
	}

	stored, ok := amfSelf.FindAMFStatusSubscription(subscriptionID)
	if !ok {
		t.Fatal("subscription not found after the modify")
	}
	if got := stored.GetAmfStatusUri(); got != "http://nf.example/status2" {
		t.Errorf("AmfStatusUri = %q, want the updated URI", got)
	}
	guamis := stored.GetGuamiList()
	if len(guamis) != 1 || guamis[0].GetAmfId() != "cafe01" {
		t.Errorf("GuamiList = %+v, want only the updated GUAMI", guamis)
	}
	if originalGuamis := original.GetGuamiList(); originalGuamis[0].GetAmfId() != "cafe00" {
		t.Errorf("the original list was overwritten in place: %+v", originalGuamis)
	}
}

// ranNodeId is mandatory in RegistrationContextContainer (TS 29.518 clause 6.1.6.2.20) but
// nullable in the model; a null one is rejected instead of dereferenced.
func TestN1MessageNotifyRejectsNullRanNodeId(t *testing.T) {
	ueContext := models.NewUeContext()
	ueContext.SetSupi("imsi-208930100009414")
	container := models.NewRegistrationContextContainer(*ueContext, models.ACCESSTYPE__3_GPP_ACCESS, 1,
		*models.NewNullableGlobalRanNodeId(nil), "amf1", *models.NewUserLocation())
	notification := models.NewN1MessageNotification(*models.NewN1MessageContainer(models.N1MESSAGECLASS__5_GMM,
		*models.NewRefToBinaryData("n1")))
	notification.SetRegistrationCtxtContainer(*container)
	request := models.NewN1MessageNotifyRequest()
	request.SetJsonData(*notification)

	assertMandatoryIeMissing(t, N1MessageNotifyProcedure(*request), "[RanNodeId]")
}

// SM N2 information without n2InfoContent is rejected before paging, as gmm's delivery check
// would drop it later (TS 29.518 clause 6.1.6.2.26).
func TestN1N2TransferRejectsSmInfoWithoutN2InfoContent(t *testing.T) {
	ue := resultUe(t, "imsi-208930100009415")

	_, _, problem, transferErr := N1N2MessageTransferProcedure(ue.GetSupi(), n1n2MessagesURI,
		smTransferRequest(t, models.NewN2SmInformation(1)))

	if transferErr != nil {
		t.Fatalf("transfer error %+v, want a ProblemDetails", transferErr)
	}
	assertMandatoryIeMissing(t, problem, "[N2InfoContent]")
}

// A queued transfer keeps the JSON data only: the HTTP handler removes the multipart files
// once the procedure answers, and the payloads are kept as bytes.
func TestQueuedTransferRequestDropsFileHandles(t *testing.T) {
	request := smTransferRequest(t, models.NewN2SmInformation(1))
	request.SetBinaryDataN1Message(binaryPart(t, []byte{0x7e}))
	requestData, _ := request.GetJsonDataOk()

	queued := queuedTransferRequest(requestData)

	if queued.HasBinaryDataN1Message() || queued.HasBinaryDataN2Information() || queued.HasBinaryMtData() {
		t.Fatal("queued request still holds multipart file handles")
	}
	queuedData, ok := queued.GetJsonDataOk()
	if !ok || queuedData.GetPduSessionId() != 1 || !queuedData.HasN2InfoContainer() {
		t.Fatalf("queued JSON data %+v, want the request's", queuedData)
	}
}

// notifyRequest builds an N1 message notification with a non-null RAN node ID, so the
// notification gets past the ranNodeId check.
func notifyRequest(supi string, n1Msg *os.File) *models.N1MessageNotifyRequest {
	ueContext := models.NewUeContext()
	ueContext.SetSupi(supi)
	gnbId := models.NewGNbId(22, "000102")
	ranNodeId := models.NewGlobalRanNodeIdWithDefaults()
	// Set, not passed to NewGlobalRanNodeId: the generated constructor drops its plmnId argument.
	ranNodeId.SetPlmnId(*models.NewPlmnId("208", "93"))
	ranNodeId.SetGNbId(*gnbId)
	container := models.NewRegistrationContextContainer(*ueContext, models.ACCESSTYPE__3_GPP_ACCESS, 7,
		*models.NewNullableGlobalRanNodeId(ranNodeId), "amf1", *models.NewUserLocation())
	notification := models.NewN1MessageNotification(*models.NewN1MessageContainer(models.N1MESSAGECLASS__5_GMM,
		*models.NewRefToBinaryData("n1")))
	notification.SetRegistrationCtxtContainer(*container)
	request := models.NewN1MessageNotifyRequest()
	request.SetJsonData(*notification)
	if n1Msg != nil {
		request.SetBinaryDataN1Message(n1Msg)
	}
	return request
}

// The registration request is read before the notification is accepted: without it, a 204 would
// leave the registration unprocessed.
func TestN1MessageNotifyRejectsMissingN1Part(t *testing.T) {
	for name, n1Msg := range map[string]*os.File{
		"absent": nil,
		"empty":  binaryPart(t, nil),
	} {
		t.Run(name, func(t *testing.T) {
			problem := N1MessageNotifyProcedure(*notifyRequest("imsi-208930100009416", n1Msg))
			assertMandatoryIeMissing(t, problem, "[binaryDataN1Message]")
		})
	}
}

// A PDU Session Resource Modify Request or Release Command for a UE in CM-IDLE is refused with
// 409 UE_IN_CM_IDLE_STATE (TS 29.518 clause 5.2.2.3.1.2). A Modify Request used to be stored
// and answered 202, but the stored-message delivery forwards setup requests only.
func TestN1N2TransferRefusesModifyAndReleaseForIdleUe(t *testing.T) {
	for name, tc := range map[string]struct {
		supi       string
		ngapIeType models.NgapIeType
	}{
		"modify request":  {supi: "imsi-208930100009431", ngapIeType: models.NGAPIETYPE_PDU_RES_MOD_REQ},
		"release command": {supi: "imsi-208930100009432", ngapIeType: models.NGAPIETYPE_PDU_RES_REL_CMD},
	} {
		t.Run(name, func(t *testing.T) {
			ue := resultUe(t, tc.supi)
			smContext := context.NewSmContext(1)
			smContext.SetAccessType(models.ACCESSTYPE__3_GPP_ACCESS)
			ue.SmContextList.Store(int32(1), smContext)

			content := models.NewN2InfoContent(*models.NewRefToBinaryData("n2"))
			content.SetNgapIeType(tc.ngapIeType)
			smInfo := models.NewN2SmInformation(1)
			smInfo.SetN2InfoContent(*content)

			_, _, problem, transferErr := N1N2MessageTransferProcedure(ue.GetSupi(), n1n2MessagesURI,
				smTransferRequest(t, smInfo))

			if problem != nil {
				t.Fatalf("ProblemDetails %+v, want a 409 transfer error", problem)
			}
			if transferErr == nil {
				t.Fatal("no transfer error, want 409 UE_IN_CM_IDLE_STATE")
			}
			errorDetails := transferErr.GetError()
			if errorDetails.GetStatus() != http.StatusConflict || errorDetails.GetCause() != utils.CauseUeInCmIdleState {
				t.Fatalf("status %d cause %q, want 409 %s", errorDetails.GetStatus(), errorDetails.GetCause(),
					utils.CauseUeInCmIdleState)
			}
			if ue.N1N2Message != nil {
				t.Error("the refused transfer was stored for delivery")
			}
		})
	}
}

// SM N2 information names its NGAP IE type (TS 29.518 clause 6.1.6.2.26), and only the types this
// AMF relays are accepted. An unset or unsupported type used to be stored for an idle UE and
// answered 202, though delivery sends setup requests only.
func TestN1N2TransferRejectsMissingOrUnsupportedNgapIeType(t *testing.T) {
	for name, tc := range map[string]struct {
		supi       string
		ngapIeType models.NgapIeType
		wantStatus int32
		wantCause  string
	}{
		"missing":     {supi: "imsi-208930100009441", wantStatus: http.StatusBadRequest, wantCause: utils.CauseMandatoryIeMissing},
		"unsupported": {supi: "imsi-208930100009442", ngapIeType: models.NGAPIETYPE_HANDOVER_CMD, wantStatus: http.StatusNotImplemented, wantCause: utils.CauseNotImplemented},
	} {
		t.Run(name, func(t *testing.T) {
			ue := resultUe(t, tc.supi)
			smContext := context.NewSmContext(1)
			smContext.SetAccessType(models.ACCESSTYPE__3_GPP_ACCESS)
			ue.SmContextList.Store(int32(1), smContext)

			content := models.NewN2InfoContent(*models.NewRefToBinaryData("n2"))
			if tc.ngapIeType != "" {
				content.SetNgapIeType(tc.ngapIeType)
			}
			smInfo := models.NewN2SmInformation(1)
			smInfo.SetN2InfoContent(*content)

			_, _, problem, transferErr := N1N2MessageTransferProcedure(ue.GetSupi(), n1n2MessagesURI,
				smTransferRequest(t, smInfo))

			if transferErr != nil {
				t.Fatalf("transfer error %+v, want a ProblemDetails", transferErr)
			}
			if problem.GetStatus() != tc.wantStatus || problem.GetCause() != tc.wantCause {
				t.Fatalf("status %d cause %q, want %d %s", problem.GetStatus(), problem.GetCause(), tc.wantStatus, tc.wantCause)
			}
			if ue.N1N2Message != nil {
				t.Error("the rejected transfer was stored for delivery")
			}
		})
	}
}

// A Modify Request for a UE being paged is refused with 409 UE_IN_CM_IDLE_STATE before it can
// preempt that paging. It used to preempt it first, stopping T3513 and leaving the UE marked as
// paging with no timer to end it.
func TestN1N2TransferIdleRefusalKeepsOngoingPaging(t *testing.T) {
	ue := resultUe(t, "imsi-208930100009443")
	smContext := context.NewSmContext(1)
	smContext.SetAccessType(models.ACCESSTYPE__3_GPP_ACCESS)
	ue.SmContextList.Store(int32(1), smContext)
	ue.SetOnGoing(models.ACCESSTYPE__3_GPP_ACCESS, &context.OnGoingProcedureWithPrio{
		Procedure: context.OnGoingProcedurePaging, Ppi: 5,
	})
	expired := make(chan struct{}, 1)
	ue.T3513 = context.NewTimer(10*time.Millisecond, 1000, func(int32) {
		select {
		case expired <- struct{}{}:
		default:
		}
	}, func() {})
	t.Cleanup(ue.T3513.Stop)

	content := models.NewN2InfoContent(*models.NewRefToBinaryData("n2"))
	content.SetNgapIeType(models.NGAPIETYPE_PDU_RES_MOD_REQ)
	smInfo := models.NewN2SmInformation(1)
	smInfo.SetN2InfoContent(*content)
	request := smTransferRequest(t, smInfo)
	data := request.GetJsonData()
	data.SetPpi(1) // a higher paging priority than the ongoing paging's
	request.SetJsonData(data)

	_, _, problem, transferErr := N1N2MessageTransferProcedure(ue.GetSupi(), n1n2MessagesURI, request)

	if problem != nil || transferErr == nil {
		t.Fatalf("ProblemDetails %+v, transfer error %+v; want a 409 transfer error", problem, transferErr)
	}
	if cause := transferErr.GetError(); cause.GetCause() != utils.CauseUeInCmIdleState {
		t.Fatalf("cause %q, want %s", cause.GetCause(), utils.CauseUeInCmIdleState)
	}
	if ue.GetOnGoing(models.ACCESSTYPE__3_GPP_ACCESS).Procedure != context.OnGoingProcedurePaging {
		t.Error("the ongoing paging was ended")
	}
	// Drain an expiry that fired before the call, then wait for one after it.
	select {
	case <-expired:
	default:
	}
	select {
	case <-expired:
	case <-time.After(time.Second):
		t.Fatal("T3513 was stopped")
	}
}

// A RAN UE association that already serves a UE is not attached to a second context created for
// the notification: AttachRanUe would leave both contexts pointing at it. A repeated notification
// for the UE it serves is answered 204 and leaves that context in place.
func TestN1MessageNotifyRefusesRanUeOwnedByAnotherUe(t *testing.T) {
	self := context.AMF_Self()
	ran := self.NewAmfRanId("208:93:000102")
	ran.SetRanIdFromGnbId("208:93:000102")
	t.Cleanup(func() { self.AmfRanPool.Delete("208:93:000102") })
	ranUe, err := ran.NewRanUe(7)
	if err != nil {
		t.Fatalf("NewRanUe: %v", err)
	}
	t.Cleanup(func() { self.RanUePool.Delete(ranUe.AmfUeNgapId) })
	owner := resultUe(t, "imsi-208930100009451")
	ranUe.SetAmfUe(owner)

	t.Run("another UE", func(t *testing.T) {
		problem := N1MessageNotifyProcedure(*notifyRequest("imsi-208930100009452", binaryPart(t, []byte{0x7e})))

		if problem.GetStatus() != http.StatusBadRequest || problem.GetCause() != utils.CauseMandatoryIeIncorrect {
			t.Fatalf("status %d cause %q, want 400 %s", problem.GetStatus(), problem.GetCause(), utils.CauseMandatoryIeIncorrect)
		}
		if !strings.Contains(problem.GetDetail(), "already serves another UE") {
			t.Fatalf("detail %q, want the RAN UE refused as serving another UE", problem.GetDetail())
		}
	})
	t.Run("repeat for the same UE", func(t *testing.T) {
		if problem := N1MessageNotifyProcedure(*notifyRequest(owner.GetSupi(), binaryPart(t, []byte{0x7e}))); problem != nil {
			t.Fatalf("ProblemDetails %d %s, want none", problem.GetStatus(), problem.GetDetail())
		}
	})
	if ranUe.GetAmfUe() != owner {
		t.Error("the RAN UE association was moved to another context")
	}
}
