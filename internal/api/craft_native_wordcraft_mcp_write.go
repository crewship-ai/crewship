package api

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/crewship-ai/crewship/internal/artifacts"
	"github.com/crewship-ai/crewship/internal/craftapps"
	"github.com/crewship-ai/crewship/internal/craftsession"
	"github.com/crewship-ai/crewship/internal/mooring"
)

const wordCraftMCPAppendName = "append_text"

var wordCraftMCPAppendTool = json.RawMessage(`{"name":"append_text","description":"Append text at the end of the attached Word document. Pass the read_receipt from get_text or inspect_document for the revision you read.","inputSchema":{"type":"object","properties":{"read_receipt":{"type":"string"},"text":{"type":"string","minLength":1,"maxLength":8192}},"required":["text","read_receipt"],"additionalProperties":false},"annotations":{"readOnlyHint":false}}`)

type wordCraftAppendInput struct {
	Text        string `json:"text"`
	ReadReceipt string `json:"read_receipt"`
}

func wordCraftMCPAppendArgs(params json.RawMessage) (wordCraftAppendInput, bool) {
	var name string
	var args map[string]json.RawMessage
	var input wordCraftAppendInput
	fields, ok := nativeAgentEngineParams(params, []string{"name", "arguments"}, "_meta")
	valid := ok && json.Unmarshal(fields["name"], &name) == nil && name == wordCraftMCPAppendName &&
		json.Unmarshal(fields["arguments"], &args) == nil && len(args) == 2 &&
		json.Unmarshal(args["text"], &input.Text) == nil &&
		json.Unmarshal(args["read_receipt"], &input.ReadReceipt) == nil &&
		len(input.Text) > 0 && len(input.Text) <= 8<<10 && utf8.ValidString(input.Text) && !strings.ContainsRune(input.Text, 0)
	return input, valid
}

type wordCraftCommitReceipt struct {
	ID          string `json:"id"`
	Application string `json:"application"`
	PageID      string `json:"page_id"`
	RunID       string `json:"run_id"`
	ChatID      string `json:"chat_id"`
	EnginePin   string `json:"engine_pin"`
	Tool        string `json:"tool"`
	BaseVersion int64  `json:"base_version,string"`
	Version     int64  `json:"version,string"`
	Undoable    bool   `json:"undoable"`
}

func (m *craftNativeAgentManager) hostedMCPWriteAllowed(ctx context.Context, tx *sql.Tx, e *craftNativeAgentEntry) bool {
	a := &e.chat.authority
	switch e.grant.Application {
	case craftapps.Sheet:
		return m.gridCraftMCPWriteAllowed(ctx, tx, a)
	case craftapps.Word:
		return e.chat.consentVersion > 0 && m.config.WordCraftMCPWritePilot != nil && m.human.pages.artifactMasterToken != "" &&
			m.config.WordCraftMCPWritePilot(ctx, tx, a.AgentID, a.CrewID)
	default:
		return false
	}
}

func (m *craftNativeAgentManager) wordCraftMCPAppend(ctx context.Context, e *craftNativeAgentEntry, doc qualifiedNativeDocumentProfile, manager *craftsession.Manager, base int64, invocation, text string) (any, string) {
	ctx, cancel := context.WithTimeout(ctx, craftNativeChatRunEngineWindow)
	defer cancel()
	cfg := doc.application.Store
	cfg.Enabled, cfg.Leases, cfg.Authorize = m.human.enabled, m.human.leases, m.human.authorizeNative
	store := mooring.NewNativeStore(m.human.pages.db, cfg)
	requestID := hostedMCPRequestID(craftapps.Word, e.grant.Scope, store.EnginePin(), invocation)
	input, _ := json.Marshal(wordCraftAppendInput{Text: text})
	audit, fresh, err := m.beginHostedMCPClaim(ctx, &e.chat.authority, craftapps.Word, craftNativeAgentToolRequest{
		Operation: "wordcraft-mcp", RequestID: requestID, BaseVersion: strconv.FormatInt(base, 10), Commands: input,
	})
	switch {
	case errors.Is(err, errSheetApplyAuditRequestConflict):
		return nil, "invocation_conflict"
	case errors.Is(err, errSheetApplyAuditLimit):
		return nil, gridCraftMCPAuditLimit
	case errors.Is(err, errSheetApplyAuditClaimBusy):
		return nil, CraftSheetReasonBusy
	case err != nil || audit.ID == "":
		return nil, gridCraftMCPCapabilityUnavailable
	case !fresh:
		return replayWordCraftCommit(audit)
	}
	ctx = context.WithValue(ctx, hostedMCPReceiverWriteKey{}, true)
	ctx = context.WithValue(ctx, craftNativeAgentDirectWriteKey{}, true)
	result, reason := m.commitWordCraftAppend(ctx, e, store, manager, audit, requestID, base, text)
	if reason == "" {
		return wordCraftMCPCommitResult(result)
	}

	// A refused claim cannot subsequently commit. If the transaction saved a
	// receipt before a lost response, the recorded receipt wins.
	auditCtx, auditCancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
	defer auditCancel()
	db := m.human.pages.db
	if _, err := db.ExecContext(auditCtx, `UPDATE chat_sheet_apply_audits SET state='refused', reason=?
		WHERE id=? AND application='wordcraft' AND state='pending'`, reason, audit.ID); err != nil {
		return nil, "outcome_unavailable"
	}
	if err := db.QueryRowContext(auditCtx, `SELECT state, COALESCE(reason,''), receipt FROM chat_sheet_apply_audits
		WHERE id=? AND application='wordcraft'`, audit.ID).Scan(&audit.State, &audit.Reason, &audit.receipt); err != nil {
		return nil, "outcome_unavailable"
	}
	return replayWordCraftCommit(audit)
}

func (m *craftNativeAgentManager) commitWordCraftAppend(ctx context.Context, e *craftNativeAgentEntry, store *mooring.NativeStore, manager *craftsession.Manager, audit sheetApplyAudit, requestID string, base int64, text string) (wordCraftCommitReceipt, string) {
	var result wordCraftCommitReceipt
	if base != e.chat.consentVersion {
		return result, CraftSheetReasonConsentStale
	}
	if err := m.directMandate(ctx, e); err != nil {
		return result, CraftSheetReasonProposal
	}
	state, err := store.Read(ctx, e.grant.Scope)
	if err != nil {
		return result, CraftSheetReasonEngineFailed
	}
	if state.LatestVersion != base {
		return result, "stale_version"
	}
	document, err := nativeAgentDocumentBytes(state)
	if err != nil {
		return result, CraftSheetReasonEngineFailed
	}
	presence := m.sheetPresence(ctx, e, craftSheetPresenceWrite, nil)
	defer presence.end()
	candidate, err := manager.PrepareHostedWordCraftAppend(ctx, document, text)
	if errors.Is(err, craftsession.ErrBusy) {
		return result, CraftSheetReasonBusy
	}
	if err != nil {
		return result, CraftSheetReasonEngineFailed
	}
	lease, err := m.human.leases.Acquire(ctx, e.grant.Scope, craftNativeAgentPrincipal(e))
	if err != nil {
		return result, wordCraftMCPCommitFailure(err)
	}
	defer func() {
		release, cancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
		defer cancel()
		_ = m.human.leases.Release(release, lease)
	}()
	saveCtx, cancel := context.WithCancel(ctx)
	finished := make(chan struct{})
	go func() {
		defer close(finished)
		ticker := time.NewTicker(5 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-saveCtx.Done():
				return
			case <-ticker.C:
				if _, err := m.human.leases.Renew(saveCtx, lease); err != nil {
					cancel()
					return
				}
			}
		}
	}()
	defer func() { cancel(); <-finished }()

	a := e.chat.authority
	result = wordCraftCommitReceipt{
		ID: audit.ID, Application: craftapps.Word, PageID: e.grant.Scope.ArtifactID, EnginePin: store.EnginePin(),
		RunID: a.RunID, ChatID: a.ChatID, Tool: wordCraftMCPAppendName, BaseVersion: base,
	}
	record := func(ctx context.Context, tx *sql.Tx, version artifacts.VersionReceipt, _ []byte) error {
		result.Version, result.Undoable = version.Version, version.Version == base+1
		raw, err := json.Marshal(result)
		if err != nil {
			return err
		}
		if result.Undoable {
			if err := recordCraftVersionOps(ctx, tx, craftVersionOps{
				WorkspaceID: e.grant.Scope.WorkspaceID, PageID: result.PageID,
				Version: result.Version, BaseVersion: result.BaseVersion,
				ActorKind: "agent", ActorID: a.AgentID, OperationID: result.ID, EnginePin: result.EnginePin,
				ChatID: result.ChatID, RunID: result.RunID, Calculate: "saved",
			}); err != nil {
				return err
			}
		}
		return audit.saveReceipt(ctx, tx, raw)
	}
	hash := sha256.Sum256(candidate)
	_, err = store.SaveAttemptWithUnchangedRecord(saveCtx, lease, base, "native-agent:"+requestID,
		"sha256:"+hex.EncodeToString(hash[:]), candidate, audit.ID, record, record)
	if err != nil {
		return result, wordCraftMCPCommitFailure(err)
	}
	if result.Version == 0 {
		return result, "outcome_unavailable"
	}
	return result, ""
}

func wordCraftMCPCommitFailure(err error) string {
	var refusal craftNativeChatRefusal
	switch {
	case errors.As(err, &refusal):
		return refusal.reason
	case errors.Is(err, artifacts.ErrVersionConflict):
		return "stale_version"
	case errors.Is(err, mooring.ErrEditLeaseBusy):
		return CraftSheetReasonHolderHuman
	case errors.Is(err, mooring.ErrEditLeaseStale):
		return CraftSheetReasonLeaseExpired
	default:
		return CraftSheetReasonEngineFailed
	}
}

func replayWordCraftCommit(audit sheetApplyAudit) (any, string) {
	switch audit.State {
	case "saved":
		var result wordCraftCommitReceipt
		if json.Unmarshal(audit.receipt, &result) == nil && result.ID == audit.ID &&
			result.Application == craftapps.Word && result.Version > 0 {
			return wordCraftMCPCommitResult(result)
		}
	case "refused":
		if audit.Reason != "" {
			return nil, audit.Reason
		}
	}
	return nil, "outcome_unavailable"
}

func wordCraftMCPCommitResult(result wordCraftCommitReceipt) (any, string) {
	raw, err := json.Marshal(result)
	if err != nil {
		return nil, "outcome_unavailable"
	}
	return map[string]any{"isError": false, "content": []map[string]string{{"type": "text", "text": string(raw)}}}, ""
}
