package api

import (
	"bytes"
	"encoding/json"
	"os"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/access"
	"github.com/crewship-ai/crewship/internal/appengine"
	"github.com/crewship-ai/crewship/internal/artifacts"
	"github.com/crewship-ai/crewship/internal/artifacts/kindguide"
	"github.com/crewship-ai/crewship/internal/contentpreview"
	"github.com/crewship-ai/crewship/internal/costvis"
	"github.com/crewship-ai/crewship/internal/devcontainer"
	"github.com/crewship-ai/crewship/internal/documents"
	"github.com/crewship-ai/crewship/internal/groupchat"
	"github.com/crewship-ai/crewship/internal/harbormaster"
	"github.com/crewship-ai/crewship/internal/mooring"
	"github.com/crewship-ai/crewship/internal/pipeline"
	"github.com/crewship-ai/crewship/internal/restrictedworkflow"
	"github.com/crewship-ai/crewship/internal/slides"
	"github.com/crewship-ai/crewship/internal/webhook"
	protocol "github.com/crewship-ai/crewship/mooring/protocol/generated/go"
)

// The spec's `required` list must be DERIVED from the response struct, not
// written next to it by hand.
//
// Hand-writing it re-creates the defect this whole exercise came out of: a
// description of what the code does, maintained beside the code, drifting from
// it. /api/v1/approvals had four such descriptions — the generated spec, the
// web client's zod schema, docs/api-reference/approvals.mdx and the Go struct.
// Three agreed with each other and none with the wire.
//
// So this test reads the one artifact that cannot drift, because it IS the
// wire: the `json` struct tags. A field without `,omitempty` is emitted on
// every response and belongs in `required`. A field with it may be absent and
// must not. Nothing here is a judgement call, which is the point — the
// generator's required list is checked against the encoder's own behaviour.
//
// Adding a pair to this table is the unit of work for tightening the spec:
// the pair goes red, its message names the exact fields, cmd/gen-openapi is
// updated, the ratchet in cmd/gen-openapi/response_shape_contract_test.go
// drops by one.
var responseShapeContracts = []struct {
	name string
	// JSON pointer into internal/api/openapi.gen.json, addressing the object
	// schema that describes this struct.
	pointer string
	// A zero value of the struct the handler serializes.
	value any
}{
	{name: "ChatAttachmentDocument", pointer: "/components/schemas/ChatAttachmentDocument", value: chatAttachmentDocumentResponse{}},
	{name: "ChatHandedWork", pointer: "/components/schemas/ChatHandedWorkV1", value: handedWorkList{}},
	{name: "ChatHandedWorkItem", pointer: "/components/schemas/ChatHandedWorkV1/properties/items/items", value: handedWorkItem{}},
	{name: "AssignmentStop", pointer: "/components/schemas/AssignmentStopV1", value: assignmentStopReceipt{}},
	{name: "ChatFiles", pointer: "/components/schemas/RemainingAgentChatFilesV1", value: chatFilesResponse{}},
	{name: "ChatFileItem", pointer: "/components/schemas/RemainingAgentChatFilesV1/properties/files/items", value: chatFileItem{}},
	{name: "ChatFileVersion", pointer: "/components/schemas/RemainingAgentChatFilesV1/properties/files/items/properties/versions/items", value: chatFileVersion{}},
	{name: "CraftAgentConfirmation", pointer: "/components/schemas/CraftAgentConfirmation", value: craftAgentConfirmationView{}},
	{name: "CraftDocumentView", pointer: "/components/schemas/CraftDocumentView", value: craftNativeViewResponse{}},
	{name: "CrewMiseLockProposal", pointer: "/components/schemas/CrewMiseLockProposal", value: devcontainer.MiseResolution{}},
	{name: "CrewMiseNativeLockBundle", pointer: "/components/schemas/CrewMiseNativeLockBundle", value: devcontainer.MiseLockBundle{}},
	{name: "CrewMiseResolvedTool", pointer: "/components/schemas/CrewMiseLockProposal/properties/tools/items", value: devcontainer.MiseResolvedTool{}},

	{name: "CrewCredentialModes", pointer: "/components/schemas/CrewCredentialModes", value: crewCredentialModesResponse{}},
	{name: "CrewCredentialModeItem", pointer: "/components/schemas/CrewCredentialModeItem", value: crewCredentialModeItem{}},
	{name: "CredentialAgentDeliveryExceptionView", pointer: "/components/schemas/CredentialAgentDeliveryExceptionView", value: credentialModeExceptionView{}},
	{name: "CredentialAgentDeliveryException", pointer: "/components/schemas/CredentialAgentDeliveryException", value: agentDeliveryExceptionResponse{}},

	{name: "WorkflowWaitpointDecidedV1", pointer: "/components/schemas/WorkflowWaitpointDecidedV1", value: waitpointDecided{}},
	{name: "RoutineTagReceiptV1", pointer: "/components/schemas/RoutineTagReceiptV1", value: routineTagReceipt{}},
	{name: "MemoryEntryResponse", pointer: "/components/schemas/MemoryEntryResponse", value: MemoryEntryResponse{}},
	{name: "ChatMemorySave", pointer: "/components/schemas/ChatMemorySave", value: ChatMemorySave{}},
	{name: "ChatMemorySaveItem", pointer: "/components/schemas/ChatMemorySave/properties/items/items", value: chatMemorySavedItem{}},
	{name: "ChatMemorySaveList", pointer: "/components/schemas/ChatMemorySaveList", value: ChatMemorySaveList{}},

	{name: "BedrockAssignmentResponse", pointer: "/components/schemas/BedrockAssignmentResponse", value: bedrockAssignmentResponse{}},
	{name: "DesignCreateResponse", pointer: "/components/schemas/DesignCreateResponse", value: designCreateResponse{}},
	{name: "DesignSnapshot", pointer: "/components/schemas/DesignSnapshot", value: designSnapshotResponse{}},
	{name: "DesignActor", pointer: "/components/schemas/DesignActor", value: designActorResponse{}},
	{name: "DesignOrigin", pointer: "/components/schemas/ArtifactProjectOrigin", value: designOriginResponse{}},
	{name: "DesignOperationsResponse", pointer: "/components/schemas/DesignOperationsResponse", value: designOperationsResponse{}},
	{name: "DesignVersionList", pointer: "/components/schemas/DesignVersionList", value: designVersionListResponse{}},
	{name: "DesignVersion", pointer: "/components/schemas/DesignVersion", value: artifacts.VersionInfo{}},
	{name: "DesignVersionReceipt", pointer: "/components/schemas/DesignVersionReceipt", value: artifacts.VersionReceipt{}},
	{name: "DesignCommentsResponse", pointer: "/components/schemas/DesignCommentsResponse", value: designCommentsResponse{}},
	{name: "DesignShareResponse", pointer: "/components/schemas/DesignShareResponse", value: designShareResponse{}},
	{name: "DesignAgentResponse", pointer: "/components/schemas/DesignAgentResponse", value: designAgentResponse{}},

	{name: "ArtifactKindGuide", pointer: "/components/schemas/ArtifactKindGuide", value: kindguide.Guide{}},
	{name: "ArtifactKindGuideList", pointer: "/components/schemas/ArtifactKindGuideList", value: artifactKindGuideList{}},
	{name: "ArtifactKindGuideSummary", pointer: "/components/schemas/ArtifactKindGuideSummary", value: artifactKindGuideSummary{}},
	{name: "ArtifactSlidesProjection", pointer: "/components/schemas/ArtifactSlidesProjection", value: artifacts.ArtifactSlidesProjection{}},
	{name: "ArtifactSlideAnchor", pointer: "/components/schemas/ArtifactSlideAnchor", value: artifacts.ArtifactSlideAnchor{}},
	{name: "ArtifactDataCollections", pointer: "/components/schemas/ArtifactDataCollections", value: artifactDataCollectionsResponse{}},
	{name: "ArtifactDataResponse", pointer: "/components/schemas/ArtifactDataResponse", value: artifactDataResponse{}},
	{name: "ArtifactDataBatchResponse", pointer: "/components/schemas/ArtifactDataBatchResponse", value: artifactDataBatchResponse{}},
	{name: "ArtifactDataDocument", pointer: "/components/schemas/ArtifactDataDocument", value: artifactDataDocumentResponse{}},
	{name: "ArtifactDataAuthor", pointer: "/components/schemas/ArtifactDataAuthor", value: artifactDataAuthor{}},
	{name: "ArtifactDataRowDeleted", pointer: "/components/schemas/ArtifactDataRowDeleted", value: artifactDataRowDeletedResponse{}},
	{name: "ArtifactFormResponse", pointer: "/components/schemas/ArtifactFormResponse", value: artifactFormResponse{}},
	{name: "ArtifactTaskResponse", pointer: "/components/schemas/ArtifactTaskResponse", value: artifactTaskResponse{}},
	{name: "ArtifactProposals", pointer: "/components/schemas/ArtifactProposals", value: artifactProposalsResponse{}},
	{name: "ArtifactProposal", pointer: "/components/schemas/ArtifactProposal", value: artifactProposal{}},
	{name: "ArtifactSetShown", pointer: "/components/schemas/ArtifactSetShown", value: artifactSetShown{}},
	{name: "ArtifactWaitingSet", pointer: "/components/schemas/ArtifactWaitingSet", value: artifactWaitingSet{}},
	{name: "ArtifactProposalDecided", pointer: "/components/schemas/ArtifactProposalDecided", value: artifactProposalDecided{}},
	{name: "ArtifactContentAccess", pointer: "/components/schemas/ArtifactContentAccess", value: artifactContentAccessResponse{}},
	{name: "ArtifactContentAccess agents", pointer: "/components/schemas/ArtifactContentAccess/properties/agents/items", value: artifactContentAccess{}},
	{name: "ArtifactContentAccess ended", pointer: "/components/schemas/ArtifactContentAccess/properties/ended/items", value: artifactContentStopped{}},
	{name: "ArtifactContentRequest", pointer: "/components/schemas/ArtifactContentRequest", value: artifactContentRequestView{}},
	{name: "ArtifactContentRequest pages", pointer: "/components/schemas/ArtifactContentRequest/properties/pages/items", value: artifactContentRequestChoice{}},
	{name: "ArtifactContentRequest collections", pointer: "/components/schemas/ArtifactContentRequest/properties/pages/items/properties/collections/items", value: artifactContentRequestCollection{}},
	{name: "ArtifactContentRequest page", pointer: "/components/schemas/ArtifactContentRequest/properties/page", value: artifactContentRequestPage{}},
	{name: "ArtifactEntryPhoto", pointer: "/components/schemas/ArtifactEntryPhoto", value: artifactEntryPhoto{}},
	{name: "ArtifactAddress", pointer: "/components/schemas/ArtifactAddress", value: artifactAddressResponse{}},
	{name: "ArtifactClientOpened", pointer: "/components/schemas/ArtifactClientOpened", value: clientOpenResponse{}},
	{name: "ArtifactClientClosed", pointer: "/components/schemas/ArtifactClientClosed", value: clientClosedResponse{}},
	{name: "ArtifactClientApp", pointer: "/components/schemas/ArtifactClientApp", value: clientAppResponse{}},
	{name: "ArtifactClientApp viewer", pointer: "/components/schemas/ArtifactClientApp/properties/viewer", value: clientViewer{}},
	{name: "ArtifactClientApp files", pointer: "/components/schemas/ArtifactClientApp/properties/files/items", value: clientSourceFile{}},
	{name: "ArtifactClientApp attachments", pointer: "/components/schemas/ArtifactClientApp/properties/attachments/items", value: clientAttachment{}},
	{name: "ArtifactClientApp drawings", pointer: "/components/schemas/ArtifactClientApp/properties/drawings/items", value: clientAppDrawing{}},
	{name: "ArtifactClientData", pointer: "/components/schemas/ArtifactClientData", value: clientDataResponse{}},
	{name: "ArtifactClientData collections", pointer: "/components/schemas/ArtifactClientData/properties/collections/items", value: clientCollection{}},
	{name: "ArtifactClientData photos", pointer: "/components/schemas/ArtifactClientData/properties/collections/items/properties/documents/items/properties/photos/items", value: clientPhoto{}},
	{name: "ArtifactClientData photo copy", pointer: "/components/schemas/ArtifactClientData/properties/collections/items/properties/documents/items/properties/photos/items/properties/large", value: clientPhotoCopy{}},

	{name: "ArtifactClientData collectionsdocuments", pointer: "/components/schemas/ArtifactClientData/properties/collections/items/properties/documents/items", value: clientDocument{}},
	{name: "ArtifactAnswers", pointer: "/components/schemas/ArtifactAnswers", value: clientFormResponse{}},
	{name: "ArtifactClientMessages", pointer: "/components/schemas/ArtifactClientMessages", value: clientMessagesResponse{}},
	{name: "ArtifactClientMessages messages", pointer: "/components/schemas/ArtifactClientMessages/properties/messages/items", value: clientMessage{}},
	{name: "ArtifactClientMessageSent", pointer: "/components/schemas/ArtifactClientMessageSent", value: clientSentResponse{}},
	{name: "ArtifactClientAsked", pointer: "/components/schemas/ArtifactClientAsked", value: clientLinkAskedResponse{}},
	{name: "ArtifactClientRelease", pointer: "/components/schemas/ArtifactClientRelease", value: clientReleaseResponse{}},
	{name: "ArtifactClientRelease shared", pointer: "/components/schemas/ArtifactClientRelease/properties/shared", value: clientReleaseOffer{}},
	{name: "ArtifactClientError pictures", pointer: "/components/schemas/ArtifactClientError/properties/pictures/items", value: clientPicture{}},
	{name: "ArtifactClientRelease drawings", pointer: "/components/schemas/ArtifactClientRelease/properties/shared/properties/drawings/items", value: clientDrawing{}},
	{name: "ArtifactClientPreview", pointer: "/components/schemas/ArtifactClientPreview", value: clientPreviewResponse{}},
	{name: "ArtifactPublicLink", pointer: "/components/schemas/ArtifactPublicLink", value: publicLinkResponse{}},
	{name: "ArtifactPublicLink shows", pointer: "/components/schemas/ArtifactPublicLink/properties/shows", value: publicLinkShows{}},
	{name: "ArtifactClient", pointer: "/components/schemas/ArtifactClient", value: clientRecipient{}},
	{name: "ArtifactClients", pointer: "/components/schemas/ArtifactClients", value: clientRecipientsResponse{}},
	{name: "ArtifactClientLinks", pointer: "/components/schemas/ArtifactClientLinks", value: clientLinksResponse{}},
	{name: "ArtifactClientLinks links", pointer: "/components/schemas/ArtifactClientLinks/properties/links/items", value: clientLinkResult{}},
	{name: "ArtifactClientErased", pointer: "/components/schemas/ArtifactClientErased", value: clientErasedResponse{}},
	{name: "ArtifactAllAnswers", pointer: "/components/schemas/ArtifactAllAnswers", value: clientAnswersResponse{}},
	{name: "ArtifactAllAnswers answers", pointer: "/components/schemas/ArtifactAllAnswers/properties/answers/items", value: clientAnswersEntry{}},
	{name: "ArtifactContentAccess", pointer: "/components/schemas/ArtifactContentAccess", value: artifactContentAccessResponse{}},
	{name: "ArtifactContentRequest", pointer: "/components/schemas/ArtifactContentRequest", value: artifactContentRequestView{}},
	{name: "ArtifactContentRequest pages", pointer: "/components/schemas/ArtifactContentRequest/properties/pages/items", value: artifactContentRequestChoice{}},
	{name: "ArtifactAddressTarget", pointer: "/components/schemas/ArtifactAddressTarget", value: artifactAddressTargetResponse{}},
	{name: "ArtifactDataRun", pointer: "/components/schemas/ArtifactDataRun", value: artifactDataRunResponse{}},
	{name: "ArtifactDataRunSummary", pointer: "/components/schemas/ArtifactDataRunSummary", value: artifactDataRunSummaryResponse{}},
	{name: "ArtifactDataRuns", pointer: "/components/schemas/ArtifactDataRuns", value: artifactDataRunsResponse{}},
	{name: "ArtifactDataRunError", pointer: "/components/schemas/ArtifactDataRunError", value: artifactDataRunOverlapResponse{}},
	{name: "NativeCraftAgentTaskReceipt", pointer: "/components/schemas/NativeCraftAgentTaskReceipt", value: craftNativeAgentTaskReceipt{}},
	{name: "NativeCraftAgentStopReceipt", pointer: "/components/schemas/NativeCraftAgentStopReceipt", value: craftNativeAgentStopReceipt{}},
	{name: "NativeCraftAgentTaskStatus", pointer: "/components/schemas/NativeCraftAgentTaskStatus", value: craftNativeAgentTaskStatus{}},
	{name: "NativeCraftAgentToolEvent", pointer: "/components/schemas/NativeCraftAgentToolEvent", value: craftNativeAgentToolEvent{}},
	{name: "NativeCraftAvailability", pointer: "/components/schemas/NativeCraftAvailability", value: craftNativeAvailabilityResponse{}},
	{name: "NativeCraftAgentAccess", pointer: "/components/schemas/NativeCraftAgentAccess", value: craftNativeAgentAccessResponse{}},
	{name: "NativeCraftAgentEdits", pointer: "/components/schemas/NativeCraftAgentEdits", value: craftNativeAgentEditsResponse{}},
	{name: "ChatArtifactReferencePage", pointer: "/components/schemas/ChatArtifactReferencePage", value: chatArtifactRefsPage{}},
	{name: "ChatArtifactReference", pointer: "/components/schemas/ChatArtifactReference", value: chatArtifactRef{}},
	{name: "ContentPreview", pointer: "/components/schemas/ContentPreview", value: contentPreviewResponse{}},
	{name: "ContentPreviewSheet", pointer: "/components/schemas/ContentPreviewSheet", value: contentpreview.Sheet{}},
	{name: "ContentPreviewPicture", pointer: "/components/schemas/ContentPreviewPicture", value: contentpreview.Picture{}},
	{name: "NativeCraftRenewal", pointer: "/components/schemas/NativeCraftRenewal", value: craftNativeRenewalResponse{}},
	{name: "NativeCraftSessionEnd", pointer: "/components/schemas/NativeCraftSessionEnd", value: craftNativeEndResponse{}},
	{name: "NativeCraftLease", pointer: "/components/schemas/NativeCraftLease", value: craftNativeLeaseResponse{}},
	{name: "NativeCraftHolder", pointer: "/components/schemas/NativeCraftHolder", value: craftNativeHolderResponse{}},
	{name: "NativeCraftPresence", pointer: "/components/schemas/NativeCraftPresence", value: craftPresenceResponse{}},
	{name: "NativeCraftPresencePeer", pointer: "/components/schemas/NativeCraftPresencePeer", value: craftPresencePeer{}},
	{name: "NativeCraftProposal", pointer: "/components/schemas/NativeCraftProposal", value: craftNativeProposalResponse{}},
	{name: "NativeCraftProposalList", pointer: "/components/schemas/NativeCraftProposalList", value: craftNativeProposalListResponse{}},
	{name: "NativeCraftVersionList", pointer: "/components/schemas/NativeCraftVersionList", value: craftNativeVersionsResponse{}},
	{name: "NativeCraftWorkbookImportStatus", pointer: "/components/schemas/NativeCraftWorkbookImportStatus", value: craftNativeImportStatusResponse{}},
	{name: "NativeCraftOperations", pointer: "/components/schemas/NativeCraftOperations", value: craftOperationsResponse{}},
	{name: "NativeCraftSheetCalculation", pointer: "/components/schemas/NativeCraftSheetCalculation", value: craftSheetCalculationResponse{}},
	{name: "NativeSheetActions", pointer: "/components/schemas/NativeSheetActions", value: sheetActionOffer{}},
	{name: "NativeSheetActionReceipt", pointer: "/components/schemas/NativeSheetActionReceipt", value: sheetActionReceipt{}},
	{name: "NativeCraftUndoReceipt", pointer: "/components/schemas/NativeCraftUndoReceipt", value: craftUndoReceipt{}},
	{name: "NativeCraftVersionDocument", pointer: "/components/schemas/NativeCraftVersionDocument", value: craftNativeVersionDocumentResponse{}},
	{name: "NativeCraftVersion", pointer: "/components/schemas/NativeCraftVersion", value: craftNativeVersionResponse{}},
	{name: "NativeCraftVersionAuthor", pointer: "/components/schemas/NativeCraftVersionAuthor", value: craftNativeVersionAuthorResponse{}},
	{name: "NativeCraftDecider", pointer: "/components/schemas/NativeCraftDecider", value: craftNativeDeciderResponse{}},
	{name: "NativeCraftVersionProposal", pointer: "/components/schemas/NativeCraftVersionProposal", value: craftNativeVersionProposalResponse{}},
	{name: "NativeCraftMergedSheetSave", pointer: "/components/schemas/NativeCraftMergedSheetSave", value: craftRealtimeMerged{}},
	{name: "NativeCraftProposalDocument", pointer: "/components/schemas/NativeCraftProposalDocument", value: craftNativeProposalDocumentResponse{}},
	{name: "NativeCraftProposalAcceptReceipt", pointer: "/components/schemas/NativeCraftProposalAcceptReceipt", value: craftNativeProposalAcceptResponse{}},
	{name: "NativeCraftRequest", pointer: "/components/schemas/NativeCraftRequest", value: craftNativeRequestResponse{}},
	{name: "NativeCraftInitializeReceipt", pointer: "/components/schemas/NativeCraftInitializeReceipt", value: craftNativeInitializeResponse{}},
	{name: "NativeCraftDocument", pointer: "/components/schemas/NativeCraftDocument", value: craftNativeDocumentResponse{}},
	{name: "NativeCraftPreview", pointer: "/components/schemas/NativeCraftPreview", value: craftNativePreviewResponse{}},
	{name: "NativeCraftShareReceipt", pointer: "/components/schemas/NativeCraftShareReceipt", value: craftNativeRestoreResponse{}},
	{name: "NativeCraftDocumentQuota", pointer: "/components/schemas/NativeCraftDocumentQuota", value: craftNativeDocumentQuotaResponse{}},
	{name: "NativeCraftSnapshotReceipt", pointer: "/components/schemas/NativeCraftSnapshotReceipt", value: craftWorkbookSaveReceipt{}},
	{name: "NativeCraftWorkbookMigrationReceipt", pointer: "/components/schemas/NativeCraftWorkbookMigrationReceipt", value: craftNativeWorkbookMigrationResponse{}},
	{name: "NativeCraftRestoreReceipt", pointer: "/components/schemas/NativeCraftRestoreReceipt", value: craftNativeRestoreResponse{}},
	{name: "MooringCommandSession", pointer: "/components/schemas/MooringCommandSession", value: commandProductHTTPResponse{}},
	{name: "MooringSession", pointer: "/components/schemas/MooringSession", value: collaborationHTTPSessionResponse{}},
	{name: "NativeArtifactEdit", pointer: "/components/schemas/NativeArtifactEdit", value: nativeArtifactEdit{}},
	{name: "NativeDocumentProvenance", pointer: "/components/schemas/NativeDocumentProvenance", value: nativeProvenanceResponse{}},
	{name: "ChatDocumentAccessList", pointer: "/components/schemas/ChatDocumentAccessList", value: chatDocumentAccessResponse{}},
	{name: "ChatDocumentAccess", pointer: "/components/schemas/ChatDocumentAccess", value: chatDocumentAccess{}},
	{name: "ChatDocumentTaskView", pointer: "/components/schemas/ChatDocumentTaskView", value: collaborationAgentTaskView{}},
	{name: "MooringSessionEditor", pointer: "/components/schemas/MooringSession/properties/editor", value: collaborationHTTPSessionEditor{}},
	{name: "MooringSessionVersions", pointer: "/components/schemas/MooringSession/properties/versions", value: protocol.Versions{}},
	{name: "SharedCrew", pointer: "/components/schemas/SharedCrew", value: sharedCrewResponse{}},
	{name: "SharedCrewAgent", pointer: "/components/schemas/SharedCrewAgent", value: sharedCrewAgent{}},
	{name: "CrewAccessMe", pointer: "/components/schemas/CrewAccessMe", value: crewAccessMeResponse{}},
	{name: "CredentialFolder", pointer: "/components/schemas/CredentialFolder", value: credentialFolderResponse{}},
	{name: "RestrictedRoutinePublicationValidation", pointer: "/components/schemas/RestrictedRoutinePublicationValidation", value: routinePublicationValidationResponse{}},
	{name: "RestrictedRoutinePublication", pointer: "/components/schemas/RestrictedRoutinePublication", value: routinePublicationResponse{}},
	{name: "RestrictedRoutineUnpublication", pointer: "/components/schemas/RestrictedRoutineUnpublication", value: routineUnpublicationResponse{}},
	{name: "WorkspaceArtifactCreationPolicyResponse", pointer: "/components/schemas/WorkspaceArtifactCreationPolicyResponse", value: WorkspaceArtifactCreationPolicyResponse{}},
	{name: "RoutineFolder", pointer: "/components/schemas/RoutineFolder", value: routineFolderResponse{}},
	{name: "RoutineFolderMoveResult", pointer: "/components/schemas/RoutineFolderMoveResult", value: routineFolderMoveResult{}},
	{name: "RoutineTemplate", pointer: "/components/schemas/RoutineTemplate", value: routineTemplateResponse{}},
	{name: "RoutineHealth", pointer: "/components/schemas/RoutineHealth", value: routineHealthResponse{}},
	{name: "RoutineHealthRow", pointer: "/components/schemas/RoutineHealthRow", value: routineHealthRow{}},
	{name: "RoutineCheckup", pointer: "/components/schemas/RoutineCheckup", value: checkupResponse{}},
	{name: "RoutineCheckupCheck", pointer: "/components/schemas/RoutineCheckupCheck", value: checkupCheck{}},
	{name: "RoutineTestResult", pointer: "/components/schemas/RoutineTestResult", value: pipeline.TestResult{}},
	{name: "WorkspaceArtifactCreationPolicyError", pointer: "/components/schemas/WorkspaceArtifactCreationPolicyError", value: WorkspaceArtifactCreationPolicyError{}},
	{name: "CrewProvisioningSummaryV1", pointer: "/components/schemas/CrewProvisioningSummaryV1", value: provisionSummaryResponse{}},
	{name: "CrewProvisioningSummaryCrew", pointer: "/components/schemas/CrewProvisioningSummaryV1/properties/failed/items", value: provisionSummaryCrew{}},
	{name: "CrewBudgetV1", pointer: "/components/schemas/CrewBudgetV1", value: crewBudgetResponse{}},
	{name: "AgentReleasedV1", pointer: "/components/schemas/AgentReleasedV1", value: agentReleasedResponse{}},
	{name: "CrewPolicyResponseV1", pointer: "/components/schemas/CrewPolicyResponseV1", value: crewPolicyResponse{}},
	{name: "DocumentAvailability", pointer: "/components/schemas/DocumentAvailability", value: DocumentAvailability{}},
	// The engine adds the resolved anchor fields to each stored row.
	{name: "DocumentComment", pointer: "/components/schemas/DocumentComment", value: documents.Comment{}},
	{name: "ArtifactProjectAvailability", pointer: "/components/schemas/ArtifactProjectAvailability", value: artifactProjectAvailabilityResponse{}},
	{name: "ArtifactStorageUsage", pointer: "/components/schemas/ArtifactStorageUsage", value: artifacts.WorkspaceStorageUsage{}},
	{name: "ArtifactFiles", pointer: "/components/schemas/ArtifactFiles", value: artifactFilesResponse{}},
	{name: "ArtifactFile", pointer: "/components/schemas/ArtifactFile", value: artifactFileEntry{}},
	{name: "ArtifactFileSource", pointer: "/components/schemas/ArtifactFile/properties/source", value: artifactFileSourceKey{}},
	{name: "ArtifactFilesDiff", pointer: "/components/schemas/ArtifactFilesDiff", value: artifacts.FilesDiff{}},
	{name: "ArtifactFilesReceipt", pointer: "/components/schemas/ArtifactFilesReceipt", value: artifactFilesReceipt{}},
	{name: "ArtifactProjectSnapshot", pointer: "/components/schemas/ArtifactProjectSnapshot", value: artifactProjectSnapshotResponse{}},
	{name: "ArtifactProjectMutationResponse", pointer: "/components/schemas/ArtifactProjectMutationResponse", value: artifactProjectMutationResponse{}},
	{name: "ArtifactProjectShareResponse", pointer: "/components/schemas/ArtifactProjectShareResponse", value: artifactProjectShareResponse{}},
	{name: "ArtifactLibraryPublication", pointer: "/components/schemas/ArtifactLibraryPublication", value: artifactLibraryResponse{}},
	{name: "ArtifactLibraryPin", pointer: "/components/schemas/ArtifactLibraryPin", value: artifactLibraryPinResponse{}},
	{name: "ArtifactLibraryPinResult", pointer: "/components/schemas/ArtifactLibraryPinResult", value: artifactLibraryPinResult{}},
	{name: "ArtifactLibraryPinFiles", pointer: "/components/schemas/ArtifactLibraryPinFiles", value: artifactLibraryPinFilesResponse{}},
	{name: "ArtifactLibraryPinFile", pointer: "/components/schemas/ArtifactLibraryPinFiles/properties/files/items", value: artifactLibraryPinFileBody{}},
	{name: "ArtifactLibraryUpdate", pointer: "/components/schemas/ArtifactLibraryUpdate", value: artifacts.LibraryUpdate{}},
	{name: "ArtifactLibraryChanges", pointer: "/components/schemas/ArtifactLibraryUpdate/properties/changes", value: artifacts.LibraryChanges{}},
	{name: "ArtifactProjectReply", pointer: "/components/schemas/ArtifactProjectReply", value: artifactProjectReply{}},
	{name: "ArtifactProjectComment", pointer: "/components/schemas/ArtifactProjectComment", value: artifactProjectComment{}},
	{name: "DocumentChatResultsResponse", pointer: "/components/schemas/DocumentChatResults", value: DocumentChatResultsResponse{}},
	{name: "DocumentChatResult", pointer: "/components/schemas/DocumentChatResults/properties/results/items", value: DocumentChatResult{}},
	{name: "DocumentStateResponse", pointer: "/components/schemas/DocumentState", value: DocumentStateResponse{}},
	{name: "DocumentCheckpointList", pointer: "/components/schemas/DocumentCheckpointList", value: documentCheckpointListResponse{}},
	{name: "DocumentCheckpointSummary", pointer: "/components/schemas/DocumentCheckpointList/properties/checkpoints/items", value: documentCheckpointSummary{}},
	{name: "DocumentCheckpoint", pointer: "/components/schemas/DocumentCheckpoint", value: documentCheckpointResponse{}},
	{name: "DocumentPeople", pointer: "/components/schemas/DocumentPeople", value: documentPeopleResponse{}},
	{name: "DocumentPerson", pointer: "/components/schemas/DocumentPeople/properties/people/items", value: documentPerson{}},
	{name: "DocumentRestoreReceipt", pointer: "/components/schemas/DocumentRestoreReceipt", value: documentRestoreResponse{}},
	{name: "DocumentProposalList", pointer: "/components/schemas/DocumentProposalList", value: DocumentProposalList{}},
	{name: "DocumentProposal", pointer: "/components/schemas/DocumentProposal", value: DocumentProposalWire{}},
	{name: "DocumentProposalDetail", pointer: "/components/schemas/DocumentProposalDetail", value: DocumentProposalWire{}},
	{name: "DocumentProposalReceipt", pointer: "/components/schemas/DocumentProposalReceipt", value: DocumentProposalReceipt{}},
	{name: "MooringManifest", pointer: "/components/schemas/MooringManifest", value: mooring.Manifest{}},
	{name: "MooringCreated", pointer: "/components/schemas/MooringCreated", value: mooringCreatedResponse{}},
	{name: "MooringRead", pointer: "/components/schemas/MooringRead", value: mooringRead{}},
	{name: "MooringReceipt", pointer: "/components/schemas/MooringReceipt", value: mooring.Receipt{}},
	{name: "MooringMandate", pointer: "/components/schemas/MooringMandate", value: mooringMandate{}},
	{name: "MooringRevoked", pointer: "/components/schemas/MooringRevoked", value: mooringRevoked{}},
	{name: "WorkbookState", pointer: "/components/schemas/WorkbookState", value: appengine.State{}},
	{name: "WorkbookReceipt", pointer: "/components/schemas/WorkbookReceipt", value: appengine.Receipt{}},
	{name: "WorkbookStatus", pointer: "/components/schemas/WorkbookStatus", value: appengine.Status{}},
	{name: "WorkbookEditorSession", pointer: "/components/schemas/WorkbookEditorSession", value: gridcraftEditorSession{}},
	{name: "WorkbookCommits", pointer: "/components/schemas/WorkbookCommits", value: gridcraftFeed{}},
	{name: "WorkbookCommit", pointer: "/components/schemas/WorkbookCommit", value: gridcraftFeedCommit{}},
	{name: "WorkbookMandate", pointer: "/components/schemas/WorkbookMandate", value: gridcraftMandate{}},
	{name: "NativeSlidesState", pointer: "/components/schemas/NativeSlidesState", value: slides.State{}},
	{name: "NativeSlidesReceipt", pointer: "/components/schemas/NativeSlidesReceipt", value: slides.Receipt{}},
	{name: "DocumentNode", pointer: "/components/schemas/DocumentNode", value: DocumentNode{}},
	{name: "DocumentAttributes", pointer: "/components/schemas/DocumentNode/properties/attrs", value: DocumentAttributes{}},
	{name: "DocumentOutlineBlock", pointer: "/components/schemas/DocumentState/properties/outline/items", value: DocumentOutlineBlock{}},
	{name: "DocumentBlockHash", pointer: "/components/schemas/DocumentState/properties/blocks/items", value: DocumentBlockHash{}},
	{name: "DocumentMutationResponse", pointer: "/components/schemas/DocumentReceipt", value: DocumentMutationResponse{}},
	{name: "DocumentInitializationState", pointer: "/components/schemas/DocumentInitializationState", value: DocumentInitializationState{}},
	{name: "DocumentInitializeResponse", pointer: "/components/schemas/DocumentInitializeReceipt", value: DocumentInitializeResponse{}},
	{name: "ChatProposalResponse", pointer: "/components/schemas/ChatProposalResponse", value: proposalResponse{}},
	{name: "ChatProposalPage", pointer: "/components/schemas/ChatProposalPage", value: proposalPage{}},
	{name: "MemberAccessPolicy", pointer: "/components/schemas/MemberAccessPolicy", value: access.Policy{}},
	{name: "AccessPresetPreview", pointer: "/components/schemas/AccessPresetPreview", value: access.PresetPreview{}},
	{name: "WorkspacePageOwnershipListResponse", pointer: "/components/schemas/WorkspacePageOwnershipListResponse", value: WorkspacePageOwnershipListResponse{}},
	{name: "WorkspacePageOwnershipSummary", pointer: "/components/schemas/WorkspacePageOwnershipSummary", value: WorkspacePageOwnershipSummary{}},
	{name: "RoutineOriginBinding", pointer: "/components/schemas/RoutineOriginBinding", value: routineOriginBindingResponse{}},
	{name: "FailedIssueMutationJob", pointer: "/components/schemas/FailedIssueMutationJob", value: failedIssueMutationJob{}},
	{name: "FailedIssueMutationPage", pointer: "/components/schemas/FailedIssueMutationPage", value: failedIssueMutationPage{}},
	{name: "RoutineOriginDraftBinding", pointer: "/components/schemas/RoutineOriginDraftBinding", value: routineOriginDraftBinding{}},
	{name: "RoutineOriginScheduleBinding", pointer: "/components/schemas/RoutineOriginScheduleBinding", value: routineOriginScheduleBinding{}},
	{name: "ChatRunPreflight", pointer: "/components/schemas/ChatRunPreflight", value: chatRunPreflightResponse{}},
	{name: "ChatRunPreflight payer", pointer: "/components/schemas/ChatRunPreflight/properties/payer", value: chatRunPayer{}},
	{name: "ChatRunPreflight gate", pointer: "/components/schemas/ChatRunPreflight/properties/gate", value: chatRunGateProjection{}},
	{name: "ChatRunPreflight budget", pointer: "/components/schemas/ChatRunPreflight/properties/budgets/items", value: chatRunBudget{}},
	{name: "ChatDecisionReference", pointer: "/components/schemas/ChatDecisionReference", value: chatDecisionWire{}},
	{name: "ChatDecisionReferencePage", pointer: "/components/schemas/ChatDecisionReferencePage", value: ChatCardPage{}},
	{name: "ChatDecisionVersionConflict", pointer: "/components/schemas/ChatDecisionVersionConflict", value: ChatCardVersionConflict{}},
	{name: "ChatEntityReferencePage", pointer: "/components/schemas/ChatEntityReferencePage", value: EntityRefPage{}},
	{name: "ChatEntityOperation", pointer: "/components/schemas/ChatEntityOperation", value: EntityOperationResponse{}},
	{name: "WorkspacePendingRunResponseV1", pointer: "/components/schemas/WorkspacePendingRunResponseV1", value: pendingRunReceipt{}},
	{name: "WorkspacePendingRunsResponseV1[]", pointer: "/components/schemas/WorkspacePendingRunsResponseV1/items", value: pendingRunReceipt{}},
	{name: "RestrictedAgentProfile", pointer: "/components/schemas/RestrictedAgentProfile", value: restrictedAgentProfileResponse{}},
	{name: "RestrictedOperationMode", pointer: "/components/schemas/RestrictedOperationMode", value: restrictedOperationModeResponse{}},
	{name: "RestrictedChatMode", pointer: "/components/schemas/RestrictedChatMode", value: restrictedChatModeResponse{}},
	{name: "RestrictedCLIContext", pointer: "/components/schemas/RestrictedCLIContext", value: restrictedCLIContextResponse{}},
	{name: "RestrictedContextEntry", pointer: "/components/schemas/RestrictedContextEntry", value: access.ContextEntry{}},
	{name: "RestrictedContextList", pointer: "/components/schemas/RestrictedContextList", value: restrictedContextListResponse{}},
	{name: "RestrictedAttemptOutcome", pointer: "/components/schemas/RestrictedAttemptOutcome", value: access.Outcome{}},
	{name: "RestrictedOutputFile", pointer: "/components/schemas/RestrictedOutputFile", value: access.FileVersion{}},
	{name: "RestrictedOutputFiles", pointer: "/components/schemas/RestrictedOutputFiles", value: restrictedOutputFilesResponse{}},
	{name: "GuestIssueIntake", pointer: "/paths/~1api~1v1~1workspaces~1{workspaceId}~1projects~1{projectId}~1guest-intake/get/responses/200/content/application~1json/schema", value: guestIssueIntake{}},
	{name: "GuestIssueProject", pointer: "/paths/~1api~1v1~1workspaces~1{workspaceId}~1restricted-issue-projects/get/responses/200/content/application~1json/schema/items", value: guestIssueProject{}},
	{name: "GuestIssueComment", pointer: "/paths/~1api~1v1~1workspaces~1{workspaceId}~1restricted-issues~1{issueId}~1comments/get/responses/200/content/application~1json/schema/items", value: guestIssueComment{}},
	{name: "RestrictedRoutineLibraryItem", pointer: "/components/schemas/RestrictedRoutineLibraryItem", value: guestRoutineLibraryItem{}},
	{name: "RestrictedRoutineDefinition", pointer: "/components/schemas/RestrictedRoutineDefinition", value: guestRoutineDefinition{}},
	{name: "RestrictedRoutineDraft", pointer: "/components/schemas/RestrictedRoutineDraft", value: guestRoutineDraft{}},
	{name: "SharedRoutineRun", pointer: "/components/schemas/SharedRoutineRun", value: guestRoutineRun{}},
	{name: "SharedRoutineRunResult", pointer: "/components/schemas/SharedRoutineRunResult", value: guestRoutineRunResult{}},

	{name: "GuestProjectMilestone", pointer: "/paths/~1api~1v1~1workspaces~1{workspaceId}~1restricted-projects~1{projectId}~1milestones/get/responses/200/content/application~1json/schema/items", value: guestProjectMilestone{}},
	{name: "GuestIssueDeletion", pointer: "/paths/~1api~1v1~1workspaces~1{workspaceId}~1restricted-issues~1{issueId}~1deletion/get/responses/200/content/application~1json/schema", value: guestIssueDeletion{}},
	{name: "GuestProjectDetails", pointer: "/paths/~1api~1v1~1workspaces~1{workspaceId}~1restricted-projects~1{projectId}/get/responses/200/content/application~1json/schema", value: guestProjectDetails{}},
	{name: "RestrictedRoutine", pointer: "/components/schemas/RestrictedRoutine", value: restrictedworkflow.CatalogRoutine{}},
	{name: "RestrictedRoutineInput", pointer: "/components/schemas/RestrictedRoutineInput", value: restrictedworkflow.CatalogInput{}},
	{name: "RestrictedWorkflowResult", pointer: "/components/schemas/RestrictedWorkflowResult", value: restrictedworkflow.Result{}},
	{name: "RestrictedPage", pointer: "/components/schemas/RestrictedPage", value: restrictedPage{}},
	{name: "RestrictedPageAction", pointer: "/components/schemas/RestrictedPageAction", value: restrictedPageAction{}},
	{name: "RestrictedPageInput", pointer: "/components/schemas/RestrictedPageInput", value: restrictedPageInput{}},
	{name: "RestrictedPageWorkflowStatus", pointer: "/components/schemas/RestrictedPageWorkflowStatus", value: restrictedPageWorkflowStatusResponse{}},
	{name: "ChatShareListResponse", pointer: "/components/schemas/ChatShareListResponse", value: chatShareListResponse{}},
	{name: "ChatShareMessagesResponse", pointer: "/components/schemas/ChatShareMessagesResponse", value: chatShareMessagesResponse{}},
	{name: "ChatRerunAccepted", pointer: "/components/schemas/ChatRerunAccepted", value: RerunAccepted{}},
	{name: "ChatRerunConflict", pointer: "/components/schemas/ChatRerunConflict", value: RerunConflict{}},
	{name: "ChatContextSummary", pointer: "/components/schemas/ChatContextSummary", value: chatContextSummaryResponse{}},
	{name: "ChatStartResult", pointer: "/components/schemas/ChatStartResult", value: chatStartResponse{}},
	{name: "AgentCard", pointer: "/components/schemas/AgentCard", value: agentCardResponse{}},
	{name: "AgentCard tool", pointer: "/components/schemas/AgentCard/properties/tools/items", value: agentCardTool{}},
	{name: "AgentCard memory", pointer: "/components/schemas/AgentCard/properties/memory", value: agentCardMemory{}},
	{name: "AgentCard skill", pointer: "/components/schemas/AgentCard/properties/skills/items", value: agentCardSkill{}},
	{name: "ChatArtifactsAudience", pointer: "/components/schemas/ChatArtifactsAudience", value: chatArtifactsAudience{}},
	{name: "RoutineCostEstimate", pointer: "/components/schemas/RoutineCostEstimate", value: routineCostEstimate{}},
	{name: "RoutineAccessMe", pointer: "/components/schemas/RoutineAccessMe", value: routineAccessMeResponse{}},
	{name: "CredentialAccessMe", pointer: "/components/schemas/CredentialAccessMe", value: credentialAccessMeResponse{}},
	{name: "RoutineFixtureResult", pointer: "/components/schemas/RoutineFixtureResult", value: pipeline.FixtureStepResult{}},
	{name: "RoutineDraft", pointer: "/components/schemas/RoutineDraft", value: pipeline.Draft{}},
	{name: "RoutineDraftList", pointer: "/components/schemas/RoutineDraftList/items", value: routineDraftListEntry{}},
	{name: "RoutinePublishResponse", pointer: "/components/schemas/RoutinePublishResponse", value: pipelineSaveResponse{}},
	{
		name:    "GET .../pipelines/calendar",
		pointer: "/components/schemas/RoutineCalendarResponse",
		value:   routineCalendarResponse{},
	},
	{
		name:    "GET .../pipeline-runs/{runId}/executions (page)",
		pointer: "/components/schemas/PipelineRunStepExecutionList",
		value:   pipelineRunStepExecutionList{},
	},
	{
		name:    "GET .../pipeline-runs/{runId}/executions?execution_id=",
		pointer: "/components/schemas/PipelineRunStepExecutionOutput",
		value:   pipelineRunStepExecutionOutput{},
	},
	{
		name:    "GET .../pipeline-runs/{runId}/artifacts (page)",
		pointer: "/components/schemas/PipelineRunArtifactList",
		value:   pipelineRunArtifactList{},
	},
	{
		name:    "GET .../pipeline-runs/{runId}/artifacts?artifact_id=",
		pointer: "/components/schemas/PipelineRunArtifactContent",
		value:   pipelineRunArtifactContent{},
	},
	{
		name:    "PUT /api/v1/crews/{crewId}/issues/{identifier}/review-policy",
		pointer: "/components/schemas/IssueReviewPolicyResponse",
		value:   issueReviewPolicyResponse{},
	},
	{
		name:    "GET /api/v1/inbox rows[]",
		pointer: "/components/schemas/FinalInboxList/properties/rows/items",
		value:   inboxItemResponse{},
	},
	{
		name:    "GET /api/v1/inbox envelope",
		pointer: "/components/schemas/FinalInboxList",
		value:   inboxListResponse{},
	},
	{
		name:    "GET /api/v1/approvals rows[]",
		pointer: "/paths/~1api~1v1~1approvals/get/responses/200/content/application~1json/schema/properties/rows/items",
		value:   harbormaster.Request{},
	},
	// ── B2: the daily surfaces ─────────────────────────────────────────────
	// These three already carried a `required` list. It was written by hand and
	// it is incomplete — which is the failure mode this test exists to make
	// impossible to leave in place.
	{
		name:    "Workspace",
		pointer: "/components/schemas/Workspace",
		value:   workspaceResponse{},
	},
	{
		name:    "Crew",
		pointer: "/components/schemas/Crew",
		value:   crewResponse{},
	},
	{
		name:    "Agent",
		pointer: "/components/schemas/Agent",
		value:   agentResponse{},
	},
	{
		name:    "Agent.crew",
		pointer: "/components/schemas/AgentCrew",
		value:   agentCrewInfo{},
	},
	{
		// Added after a mechanical edit appended Crew's and Agent's required
		// fields onto THIS schema's list instead of theirs. The cross-check
		// caught that crew and agent were still wrong; nothing caught the
		// corruption here, because Project had no pair. A schema being edited
		// gets a pair first.
		name:    "Project",
		pointer: "/components/schemas/Project",
		value:   projectResponse{},
	},
	{
		name:    "Issue",
		pointer: "/components/schemas/Issue",
		value:   issueResponse{},
	},
	{
		name:    "Issue.labels[]",
		pointer: "/components/schemas/Label",
		value:   labelResponse{},
	},
	{
		name:    "Skill",
		pointer: "/components/schemas/Skill",
		value:   skillResponse{},
	},
	{
		name:    "GET /api/v1/skills/{skillId}",
		pointer: "/components/schemas/SkillDetail",
		value:   skillDetailResponse{},
	},
	// ── #1849: components that were authored for these routes but never wired ──
	{name: "POST /api/v1/agents/hire", pointer: "/components/schemas/HireResponse", value: hireResponse{}},
	{name: "GET /api/v1/agents/{agentId}/credentials[]", pointer: "/components/schemas/AgentCredential", value: agentCredentialResponse{}},
	{name: "GET /api/v1/credentials?paginate=true", pointer: "/components/schemas/CredentialPage", value: credentialListPage{}},
	{name: "POST .../pipelines/runs/{runId}/replay", pointer: "/components/schemas/RunResult", value: pipeline.RunResult{}},
	{name: "RunResult.would_execute[]", pointer: "/components/schemas/DryRunStep", value: pipeline.DryRunStep{}},
	{
		name:    "WorkspaceCounts",
		pointer: "/components/schemas/WorkspaceCounts",
		value:   workspaceCounts{},
	},
	{
		name:    "CrewCounts",
		pointer: "/components/schemas/CrewCounts",
		value:   crewCountResponse{},
	},
	{
		name:    "AgentCounts",
		pointer: "/components/schemas/AgentCounts",
		value:   agentCounts{},
	},
	// ── B3: admin and keeper ───────────────────────────────────────────────
	// Inline schemas, so the pointer addresses the path rather than a
	// component. Note what is NOT here: /admin/stats, /admin/workspaces and
	// /admin/users serialize structs declared INSIDE their handler functions,
	// and a function-local type cannot be named from a test. See §2b of the
	// PRD — those need their DTO promoted to package level before the
	// mechanism can reach them at all.
	{
		name:    "GET /api/v1/admin/security-posture",
		pointer: "/paths/~1api~1v1~1admin~1security-posture/get/responses/200/content/application~1json/schema",
		value:   securityPostureResponse{},
	},
	{
		name:    "GET /api/v1/admin/memory/config",
		pointer: "/paths/~1api~1v1~1admin~1memory~1config/get/responses/200/content/application~1json/schema",
		value:   memoryConfigResponse{},
	},
	{
		name:    "GET /api/v1/admin/memory/stats",
		pointer: "/paths/~1api~1v1~1admin~1memory~1stats/get/responses/200/content/application~1json/schema",
		value:   memoryStatsResponse{},
	},
	{
		name:    "GET /api/v1/admin/memory/versions",
		pointer: "/paths/~1api~1v1~1admin~1memory~1versions/get/responses/200/content/application~1json/schema",
		value:   memVersionsListResponse{},
	},
	// ── B3: credentials ────────────────────────────────────────────────────
	// All three already carried a hand-written required list, and all three
	// were silently wrong the same way: nullable `*T` fields with no
	// `,omitempty` were left out, on the reading that a nullable field cannot
	// be required. It can. Required means present; a *string with no omitempty
	// is present on every response, as null.
	{
		name:    "Credential",
		pointer: "/components/schemas/Credential",
		value:   credentialResponse{},
	},
	{name: "CredentialDependents", pointer: "/components/schemas/CredentialDependents", value: credentialDependentsResponse{}},
	{name: "CredentialRoutineDependent", pointer: "/components/schemas/CredentialRoutineDependent", value: credentialRoutineDependent{}},
	{
		name:    "CredentialField",
		pointer: "/components/schemas/CredentialField",
		value:   credentialFieldResponse{},
	},
	{
		name:    "CredentialBinding",
		pointer: "/components/schemas/CredentialBinding",
		value:   credentialBindingResponse{},
	},
	// ── B4: keeper ─────────────────────────────────────────────────────────
	{
		name:    "GET /api/v1/admin/keeper/health",
		pointer: "/paths/~1api~1v1~1admin~1keeper~1health/get/responses/200/content/application~1json/schema",
		value:   keeperHealthResponse{},
	},
	{
		name:    "GET /api/v1/admin/keeper/config",
		pointer: "/paths/~1api~1v1~1admin~1keeper~1config/get/responses/200/content/application~1json/schema",
		value:   keeperConfigResponse{},
	},
	{
		name:    "GET /api/v1/admin/keeper/aux",
		pointer: "/paths/~1api~1v1~1admin~1keeper~1aux/get/responses/200/content/application~1json/schema",
		value:   keeperAuxResponse{},
	},
	{
		name:    "GET /api/v1/admin/keeper/judge/models",
		pointer: "/paths/~1api~1v1~1admin~1keeper~1judge~1models/get/responses/200/content/application~1json/schema",
		value:   judgeModelsResponse{},
	},
	// ── B4: connectors, integrations, profile ──────────────────────────────
	{name: "ConnectorListItem", pointer: "/components/schemas/ConnectorListItem", value: ConnectorListItem{}},
	{name: "ConnectorVerifyResponse", pointer: "/components/schemas/ConnectorVerifyResponse", value: VerifyResponse{}},
	{name: "ConnectorInstallResponse", pointer: "/components/schemas/ConnectorInstallResponse", value: InstallResponse{}},
	{name: "CredentialProbeResponse", pointer: "/components/schemas/CredentialProbeResponse", value: testResult{}},
	{name: "CredentialRotation", pointer: "/components/schemas/CredentialRotation", value: rotationResponse{}},
	{name: "AgentIntegrationBinding", pointer: "/components/schemas/AgentIntegrationBinding", value: agentMCPBindingResponse{}},
	{name: "IntegrationTool", pointer: "/components/schemas/IntegrationTool", value: toolBindingResponse{}},
	{name: "Profile", pointer: "/components/schemas/Profile", value: userProfileResponse{}},
	// Workspace chat roots and their actual nested row encodings.
	{name: "WorkspaceConversation", pointer: "/components/schemas/WorkspaceConversation", value: groupchat.Conversation{}},
	{name: "WorkspaceConversationMessage", pointer: "/components/schemas/WorkspaceConversationMessage", value: groupchat.Message{}},
	{name: "WorkspaceConversationActivity", pointer: "/components/schemas/WorkspaceConversationActivity", value: groupchat.ActivitySettings{}},
	{name: "WorkspaceConversationList", pointer: "/components/schemas/WorkspaceConversationList", value: workspaceConversationListResponse{}},
	{name: "WorkspaceConversationMessages", pointer: "/components/schemas/WorkspaceConversationMessages", value: workspaceConversationMessagesResponse{}},
	{name: "WorkspaceConversationParticipants", pointer: "/components/schemas/WorkspaceConversationParticipants", value: workspaceConversationParticipantsResponse{}},
	{name: "WorkspaceConversationAgents", pointer: "/components/schemas/WorkspaceConversationAgents", value: workspaceConversationAgentsResponse{}},
	{name: "WorkspaceConversationAgentJobs", pointer: "/components/schemas/WorkspaceConversationAgentJobs", value: workspaceConversationAgentJobsResponse{}},
	{name: "WorkspaceConversationParticipant", pointer: "/components/schemas/WorkspaceConversationParticipant", value: groupchat.Member{}},
	{name: "WorkspaceConversationAgent", pointer: "/components/schemas/WorkspaceConversationAgent", value: groupchat.AgentMember{}},
	{name: "WorkspaceConversationAgentJob", pointer: "/components/schemas/WorkspaceConversationAgentJob", value: groupchat.Job{}},
	{name: "CredentialTestResponse", pointer: "/components/schemas/CredentialTestResponse", value: testConnectionResponse{}},
	// ── Agent credential readiness (#2183) ─────────────────────────────────
	{name: "AgentCredentialReadiness", pointer: "/components/schemas/RemainingAgentCredentialReadinessV1", value: agentCredentialReadinessResponse{}},
	{name: "AgentCredentialReadiness.model_credential", pointer: "/components/schemas/RemainingAgentCredentialReadinessV1/properties/model_credential", value: agentModelCredential{}},
	{name: "GET, PUT and DELETE /api/v1/agents/{agentId}/approval-owner", pointer: "/components/schemas/RemainingAgentApprovalOwnerV1", value: approvalOwnerResponse{}},
	// ── The durable work ledger (§9) ───────────────────────────────────────
	// Every field on these views is emitted unconditionally, so `required` is
	// the whole field set. That matters most for WorkCancelResponse: `outcome`
	// is what separates "stopped" from "asked, and it may still be running",
	// and a schema that let it be absent would let a UI show the wrong one.
	{name: "WorkItem", pointer: "/components/schemas/WorkItem", value: workItemView{}},
	{name: "WorkItemDetail", pointer: "/components/schemas/WorkItemDetail", value: workItemDetailView{}},
	{name: "WorkItemPage", pointer: "/components/schemas/WorkItemPage", value: workItemPage{}},
	{name: "WorkAttempt", pointer: "/components/schemas/WorkAttempt", value: workAttemptView{}},
	{name: "WorkEvent", pointer: "/components/schemas/WorkEvent", value: workEventView{}},
	{name: "WorkCancelResponse", pointer: "/components/schemas/WorkCancelResponse", value: workCancelResponse{}},
	{name: "WebhookDelivery", pointer: "/components/schemas/WebhookDelivery", value: webhookDeliveryView{}},
	{name: "WebhookDeliveryPage", pointer: "/components/schemas/WebhookDeliveryPage", value: webhookDeliveryPage{}},
	{name: "RoutineWebhookReceipt", pointer: "/components/schemas/RoutineWebhookReceipt", value: routineReceiptView{}},
	{name: "RoutineWebhookReceiptPage", pointer: "/components/schemas/RoutineWebhookReceiptPage", value: routineReceiptPage{}},
	// ── 2026-09-15 audit (#2583) ───────────────────────────────────────────
	// Schemas the audit found drifted from their structs. The field SET is
	// graded by openapi_schema_keys_test.go; this table adds the required
	// list, which Run had never carried at all.
	{name: "Run", pointer: "/components/schemas/Run", value: runResponse{}},
	{name: "RunList", pointer: "/components/schemas/RunList", value: runListResponse{}},
	{name: "CrewAssignmentsResponseV1[]", pointer: "/components/schemas/CrewAssignmentsResponseV1/items", value: assignmentListItem{}},
	{name: "GET /api/v1/admin/backups/status", pointer: "/components/schemas/FinalAdminPlatformBackupStatus", value: backupStatusResponse{}},
	{name: "GET /api/v1/admin/backups/verify", pointer: "/components/schemas/FinalAdminPlatformBackupVerify", value: backupVerifyResponse{}},
	{name: "POST /api/v1/admin/backups/restore", pointer: "/components/schemas/FinalAdminPlatformBackupRestore", value: backupRestoreResponse{}},
	{name: "POST .../trigger 202", pointer: "/components/schemas/FinalWebhookFire/oneOf/0", value: webhook.AcceptedReceipt{}},
	{name: "POST .../trigger 200", pointer: "/components/schemas/FinalWebhookFire/oneOf/1", value: webhook.IgnoredReceipt{}},
}

func TestOpenAPIRequired_MatchesTheStructsOwnJSONTags(t *testing.T) {
	raw, err := os.ReadFile("openapi.gen.json")
	if err != nil {
		t.Fatalf("read spec: %v", err)
	}
	var doc any
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("parse spec: %v", err)
	}

	for _, tc := range responseShapeContracts {
		t.Run(tc.name, func(t *testing.T) {
			schema, ok := resolvePointer(doc, tc.pointer).(map[string]any)
			if !ok {
				t.Fatalf("no object schema at %s — the pointer is stale", tc.pointer)
			}

			always, sometimes := jsonFieldsOf(reflect.TypeOf(tc.value))
			declared := map[string]bool{}
			if props, ok := schema["properties"].(map[string]any); ok {
				for name := range props {
					declared[name] = true
				}
			}
			required := map[string]bool{}
			if list, ok := schema["required"].([]any); ok {
				for _, name := range list {
					if s, ok := name.(string); ok {
						required[s] = true
					}
				}
			}

			var missing, spurious []string
			for _, f := range always {
				// A cost field is emitted for OWNER/ADMIN only: writeCostAwareJSON
				// removes every costvis key for other roles whatever the tag says
				// (#3590), so it must not be required.
				if _, money := costvis.Keys[f]; money {
					continue
				}
				// Only grade fields the schema actually describes; a schema may
				// legitimately document a subset while it is being tightened.
				if declared[f] && !required[f] {
					missing = append(missing, f)
				}
			}
			for f := range required {
				if sometimes[f] {
					spurious = append(spurious, f)
				}
			}
			sort.Strings(missing)
			sort.Strings(spurious)

			if len(missing) > 0 {
				t.Errorf("these fields are emitted on every response (no `,omitempty`) but are not in `required`:\n  %s\n"+
					"Until they are, a body that omits them — or renames them all — validates, and the contract gate cannot see it.",
					strings.Join(missing, ", "))
			}
			if len(spurious) > 0 {
				t.Errorf("these fields carry `,omitempty` but are marked `required`:\n  %s\n"+
					"A response that legitimately omits them would be reported as a contract violation, which is how a gate earns being ignored.",
					strings.Join(spurious, ", "))
			}
		})
	}
}

// jsonFieldsOf splits a struct's JSON field names into those the encoder always
// emits and those it may omit. Embedded structs are flattened the way
// encoding/json flattens them.
func jsonFieldsOf(t reflect.Type) (always []string, sometimes map[string]bool) {
	sometimes = map[string]bool{}
	var walk func(reflect.Type)
	walk = func(t reflect.Type) {
		if t.Kind() == reflect.Pointer {
			t = t.Elem()
		}
		if t.Kind() != reflect.Struct {
			return
		}
		for i := 0; i < t.NumField(); i++ {
			f := t.Field(i)
			if f.Anonymous && f.Tag.Get("json") == "" {
				walk(f.Type)
				continue
			}
			if f.PkgPath != "" {
				continue // unexported: never serialized
			}
			tag := f.Tag.Get("json")
			if tag == "-" {
				continue
			}
			name, opts, _ := strings.Cut(tag, ",")
			if name == "" {
				name = f.Name // encoding/json falls back to the field name
			}
			if strings.Contains(opts, "omitempty") {
				sometimes[name] = true
			} else {
				always = append(always, name)
			}
		}
	}
	walk(t)
	return always, sometimes
}

// resolvePointer walks an RFC 6901 JSON pointer, with the usual ~1 / ~0
// unescaping, over a decoded document. A numeric token indexes an array, so a
// pointer can reach one branch of a oneOf.
func resolvePointer(doc any, pointer string) any {
	cur := doc
	for _, token := range strings.Split(strings.TrimPrefix(pointer, "/"), "/") {
		token = strings.ReplaceAll(token, "~1", "/")
		token = strings.ReplaceAll(token, "~0", "~")
		switch node := cur.(type) {
		case map[string]any:
			cur = node[token]
		case []any:
			i, err := strconv.Atoi(token)
			if err != nil || i < 0 || i >= len(node) {
				return nil
			}
			cur = node[i]
		default:
			return nil
		}
	}
	return cur
}

var _ = bytes.MinRead
