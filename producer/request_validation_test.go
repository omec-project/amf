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

// SM N2 information names its NGAP IE type (TS 29.518 clause 6.1.6.2.27), and only the types this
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

// The SM information's PDU session ID is the one forwarded or stored, so the session is looked up
// by it, and a request naming another session is refused (TS 29.518 clauses 6.1.6.2.18 and
// 6.1.6.2.26). The lookup used the request's ID, so the AMF could check one session and send
// another's setup.
func TestN1N2TransferRefusesConflictingPduSessionID(t *testing.T) {
	ue := resultUe(t, "imsi-208930100009481")
	for _, id := range []int32{1, 2} {
		smContext := context.NewSmContext(id)
		smContext.SetAccessType(models.ACCESSTYPE__3_GPP_ACCESS)
		ue.SmContextList.Store(id, smContext)
	}
	content := models.NewN2InfoContent(*models.NewRefToBinaryData("n2"))
	content.SetNgapIeType(models.NGAPIETYPE_PDU_RES_MOD_REQ)
	smInfo := models.NewN2SmInformation(2) // smTransferRequest names session 1
	smInfo.SetN2InfoContent(*content)

	_, _, problem, transferErr := N1N2MessageTransferProcedure(ue.GetSupi(), n1n2MessagesURI,
		smTransferRequest(t, smInfo))

	if transferErr != nil {
		t.Fatalf("transfer error %+v, want a ProblemDetails", transferErr)
	}
	if problem.GetStatus() != http.StatusBadRequest || problem.GetCause() != utils.CauseMandatoryIeIncorrect {
		t.Fatalf("status %d cause %q, want 400 %s", problem.GetStatus(), problem.GetCause(), utils.CauseMandatoryIeIncorrect)
	}
}

// An N1 message of a class this AMF does not deliver is refused with 501. It was sent with no
// payload container type to a connected UE, or stored for a delivery that does not send it.
func TestN1N2TransferRefusesUnsupportedN1Class(t *testing.T) {
	ue := resultUe(t, "imsi-208930100009482")
	data := models.NewN1N2MessageTransferReqData()
	data.SetN1MessageContainer(*models.NewN1MessageContainer(models.N1MESSAGECLASS__5_GMM,
		*models.NewRefToBinaryData("n1")))
	request := models.NewN1N2MessageTransferRequest()
	request.SetJsonData(*data)
	request.SetBinaryDataN1Message(binaryPart(t, []byte{0x7e}))

	_, _, problem, transferErr := N1N2MessageTransferProcedure(ue.GetSupi(), n1n2MessagesURI, *request)

	if transferErr != nil {
		t.Fatalf("transfer error %+v, want a ProblemDetails", transferErr)
	}
	if problem.GetStatus() != http.StatusNotImplemented || problem.GetCause() != utils.CauseNotImplemented {
		t.Fatalf("status %d cause %q, want 501 %s", problem.GetStatus(), problem.GetCause(), utils.CauseNotImplemented)
	}
	if ue.N1N2Message != nil {
		t.Error("the refused transfer was stored for delivery")
	}
}

// An N1 message sent with SM N2 information is the session's N1 SM container (TS 23.502 clause
// 4.2.3.3), so one of another class is refused with 400. It used to go out in the setup item with
// its own payload container type, or as session management data once stored.
func TestN1N2TransferRefusesNonSmN1WithSmN2(t *testing.T) {
	ue := resultUe(t, "imsi-208930100009483")
	smContext := context.NewSmContext(1)
	smContext.SetAccessType(models.ACCESSTYPE__3_GPP_ACCESS)
	ue.SmContextList.Store(int32(1), smContext)
	content := models.NewN2InfoContent(*models.NewRefToBinaryData("n2"))
	content.SetNgapIeType(models.NGAPIETYPE_PDU_RES_SETUP_REQ)
	smInfo := models.NewN2SmInformation(1)
	smInfo.SetN2InfoContent(*content)
	smInfo.SetSNssai(*models.NewSnssai(1))
	request := smTransferRequest(t, smInfo)
	data := request.GetJsonData()
	data.SetN1MessageContainer(*models.NewN1MessageContainer(models.N1MESSAGECLASS_LPP,
		*models.NewRefToBinaryData("n1")))
	request.SetJsonData(data)
	request.SetBinaryDataN1Message(binaryPart(t, []byte{0x01}))

	_, _, problem, transferErr := N1N2MessageTransferProcedure(ue.GetSupi(), n1n2MessagesURI, request)

	if transferErr != nil {
		t.Fatalf("transfer error %+v, want a ProblemDetails", transferErr)
	}
	if problem.GetStatus() != http.StatusBadRequest || problem.GetCause() != utils.CauseMandatoryIeIncorrect {
		t.Fatalf("status %d cause %q, want 400 %s", problem.GetStatus(), problem.GetCause(), utils.CauseMandatoryIeIncorrect)
	}
	if ue.N1N2Message != nil {
		t.Error("the refused transfer was stored for delivery")
	}
}
