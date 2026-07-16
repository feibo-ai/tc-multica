package handler

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/multica-ai/multica/server/internal/usageingest"
)

func TestUsageV2IngestRevisionRepairTombstoneAndCoverage(t *testing.T) {
	ctx := context.Background()
	runtimeID, taskID, _ := createUsageV2Fixture(t, ctx)
	registration := usageV2TestRegistration()

	registerUsageV2TestSource(t, runtimeID, registration)
	registerUsageV2TestSource(t, runtimeID, registration)

	eventTime := time.Now().UTC().Add(-time.Hour).Truncate(time.Second)
	event := usageingest.Event{
		EventKey:            usageV2TestHash("event"),
		SourceRevision:      1,
		PayloadHash:         usageV2TestHash("payload-1"),
		SourceState:         "countable",
		EventAt:             eventTime,
		ModelRaw:            "claude-sonnet-4-6",
		InputUncachedTokens: 10,
		OutputTokens:        5,
		ReasoningTokens:     2,
	}
	request := usageingest.Request{
		Registration: registration,
		Rows:         []usageingest.Row{{ClientRowID: "event-1", Kind: "event", Event: &event}},
	}
	response := ingestUsageV2TestRequest(t, runtimeID, request, http.StatusOK)
	if got := response.Outcomes[0]; got.Status != "accepted" || got.EffectiveState != "countable" || got.ResolutionSeq == nil || *got.ResolutionSeq != 1 {
		t.Fatalf("initial event outcome=%+v", got)
	}
	response = ingestUsageV2TestRequest(t, runtimeID, request, http.StatusOK)
	if got := response.Outcomes[0]; got.Status != "duplicate" || got.ResolutionSeq == nil || *got.ResolutionSeq != 1 {
		t.Fatalf("duplicate event outcome=%+v", got)
	}
	stale := event
	stale.SourceRevision = 0 // validation proves schema failures are batch-atomic.
	wouldOtherwiseWrite := event
	wouldOtherwiseWrite.EventKey = usageV2TestHash("must-rollback")
	wouldOtherwiseWrite.PayloadHash = usageV2TestHash("must-rollback-payload")
	bad := request
	bad.Rows = []usageingest.Row{
		{ClientRowID: "valid-before-bad", Kind: "event", Event: &wouldOtherwiseWrite},
		{ClientRowID: "bad", Kind: "event", Event: &stale},
	}
	ingestUsageV2TestRequest(t, runtimeID, bad, http.StatusBadRequest)
	var canonicalRevision int64
	if err := testPool.QueryRow(ctx, `SELECT source_revision FROM usage_event WHERE generation_id = $1 AND event_key = $2`, registration.GenerationID, event.EventKey).Scan(&canonicalRevision); err != nil || canonicalRevision != 1 {
		t.Fatalf("schema failure changed canonical revision=%d err=%v", canonicalRevision, err)
	}
	var rolledBackCount int
	if err := testPool.QueryRow(ctx, `SELECT count(*) FROM usage_event WHERE generation_id = $1 AND event_key = $2`, registration.GenerationID, wouldOtherwiseWrite.EventKey).Scan(&rolledBackCount); err != nil || rolledBackCount != 0 {
		t.Fatalf("schema-invalid batch wrote valid sibling row count=%d err=%v", rolledBackCount, err)
	}

	conflicting := event
	conflicting.PayloadHash = usageV2TestHash("payload-conflict")
	conflicting.OutputTokens = 8
	request.Rows = []usageingest.Row{{ClientRowID: "conflict", Kind: "event", Event: &conflicting}}
	response = ingestUsageV2TestRequest(t, runtimeID, request, http.StatusOK)
	conflictOutcome := response.Outcomes[0]
	if conflictOutcome.Status != "revision_conflict" || conflictOutcome.EffectiveState != "conflict" || conflictOutcome.ResolutionSeq == nil || *conflictOutcome.ResolutionSeq != 2 || len(conflictOutcome.ConflictHashes) != 1 {
		t.Fatalf("revision conflict outcome=%+v", conflictOutcome)
	}
	var canonicalHash string
	if err := testPool.QueryRow(ctx, `SELECT payload_hash FROM usage_event WHERE generation_id = $1 AND event_key = $2`, registration.GenerationID, event.EventKey).Scan(&canonicalHash); err != nil || canonicalHash != event.PayloadHash {
		t.Fatalf("conflict replaced canonical hash=%q err=%v", canonicalHash, err)
	}

	repair := event
	repair.SourceRevision = 2
	repair.PayloadHash = usageV2TestHash("payload-2")
	repair.OutputTokens = 9
	repair.ExpectedResolutionSeq = ptrInt64(1)
	repair.ResolvesConflictHashes = conflictOutcome.ConflictHashes
	request.Rows = []usageingest.Row{{ClientRowID: "bad-repair", Kind: "event", Event: &repair}}
	response = ingestUsageV2TestRequest(t, runtimeID, request, http.StatusOK)
	if got := response.Outcomes[0]; got.Status != "revision_conflict" || got.ReasonCode != "repair_cas_or_conflict_hash_mismatch" {
		t.Fatalf("bad repair outcome=%+v", got)
	}
	repair.ExpectedResolutionSeq = ptrInt64(2)
	request.Rows[0].Event = &repair
	response = ingestUsageV2TestRequest(t, runtimeID, request, http.StatusOK)
	if got := response.Outcomes[0]; got.Status != "accepted" || got.EffectiveState != "countable" || got.ResolutionSeq == nil || *got.ResolutionSeq != 3 {
		t.Fatalf("repair outcome=%+v", got)
	}

	tombstone := repair
	tombstone.SourceRevision = 3
	tombstone.PayloadHash = usageV2TestHash("tombstone")
	tombstone.SourceState = "tombstoned"
	tombstone.InputUncachedTokens = 0
	tombstone.OutputTokens = 0
	tombstone.ReasoningTokens = 0
	tombstone.ResolvesConflictHashes = nil
	tombstone.ExpectedResolutionSeq = nil
	request.Rows = []usageingest.Row{{ClientRowID: "tombstone", Kind: "event", Event: &tombstone}}
	response = ingestUsageV2TestRequest(t, runtimeID, request, http.StatusOK)
	if got := response.Outcomes[0]; got.Status != "accepted" || got.EffectiveState != "tombstoned" || got.ResolutionSeq == nil || *got.ResolutionSeq != 4 {
		t.Fatalf("tombstone outcome=%+v", got)
	}
	replay := event
	replay.SourceRevision = 99
	replay.PayloadHash = usageV2TestHash("replay")
	request.Rows = []usageingest.Row{{ClientRowID: "replay", Kind: "event", Event: &replay}}
	response = ingestUsageV2TestRequest(t, runtimeID, request, http.StatusOK)
	if got := response.Outcomes[0]; got.Status != "terminal" || got.EffectiveState != "tombstoned" {
		t.Fatalf("post-tombstone replay outcome=%+v", got)
	}

	nowHour := time.Now().UTC().Truncate(time.Hour)
	coverage := usageingest.CoverageRequest{
		Registration:    registration,
		CoverageStartAt: &nowHour,
		ClosedThrough:   ptrTime(nowHour.Add(time.Hour)),
		HealthState:     "healthy",
		LastObservedAt:  ptrTime(time.Now().UTC()),
		FromHour:        nowHour,
		ToHour:          nowHour.Add(time.Hour),
	}
	w := callUsageV2Handler(t, runtimeID, "/usage-v2/coverage", coverage, testHandler.ReportUsageV2Coverage)
	if w.Code != http.StatusOK {
		t.Fatalf("coverage status=%d body=%s", w.Code, w.Body.String())
	}
	var state string
	if err := testPool.QueryRow(ctx, `SELECT coverage_state FROM usage_legacy_compat_coverage lc JOIN usage_source_instance si ON si.scope_id = lc.scope_id WHERE si.id = $1 AND bucket_hour = $2`, registration.SourceInstanceID, nowHour).Scan(&state); err != nil || state != "complete" {
		t.Fatalf("healthy-zero coverage state=%q err=%v", state, err)
	}

	_ = taskID
}

func TestUsageV2ClaimBeforeEventAndCrossRuntimeReplay(t *testing.T) {
	ctx := context.Background()
	runtimeID, taskID, task2ID := createUsageV2Fixture(t, ctx)
	registration := usageV2TestRegistration()
	registerUsageV2TestSource(t, runtimeID, registration)
	startedAt := time.Now().UTC().Add(-time.Minute).Truncate(time.Second)
	eventKey := usageV2TestHash("claim-first-event")
	capture := usageingest.TaskCapture{
		TaskID: taskID, Provider: "claude", Mode: "transcript",
		StartedAt: startedAt, BaselineHash: usageV2TestHash("baseline-1"),
	}
	claim := usageingest.Claim{
		EventKey: eventKey, TaskID: taskID, ClaimRevision: 1, Status: "active",
		EvidenceKind: "claude", EvidenceHash: usageV2TestHash("evidence-1"),
		BaselinePresent: true, UniqueThreadPin: true, AfterBaseline: true, LineageValid: true,
	}
	request := usageingest.Request{Registration: registration, Rows: []usageingest.Row{
		{ClientRowID: "claim", Kind: "claim", Claim: &claim},
		{ClientRowID: "capture", Kind: "task_capture", TaskCapture: &capture},
	}}
	response := ingestUsageV2TestRequest(t, runtimeID, request, http.StatusOK)
	if got := response.Outcomes[0]; got.Status != "accepted" || got.EffectiveState != "pending" {
		t.Fatalf("claim-before-event outcome=%+v", got)
	}
	event := usageingest.Event{
		EventKey: eventKey, SourceRevision: 1, PayloadHash: usageV2TestHash("claim-event"),
		SourceState: "countable", EventAt: time.Now().UTC().Truncate(time.Second),
		ModelRaw: "claude-sonnet-4-6", InputUncachedTokens: 4, OutputTokens: 2,
	}
	request.Rows = []usageingest.Row{{ClientRowID: "event", Kind: "event", Event: &event}}
	response = ingestUsageV2TestRequest(t, runtimeID, request, http.StatusOK)
	if got := response.Outcomes[0]; got.Status != "accepted" || got.EffectiveState != "countable" || got.ResolutionSeq == nil || *got.ResolutionSeq != 2 {
		t.Fatalf("event after claim outcome=%+v", got)
	}
	var attribution string
	if err := testPool.QueryRow(ctx, `SELECT attribution_kind FROM usage_event_resolution WHERE generation_id = $1 AND event_key = $2`, registration.GenerationID, eventKey).Scan(&attribution); err != nil || attribution != "task" {
		t.Fatalf("claim attribution=%q err=%v", attribution, err)
	}

	capture2 := capture
	capture2.TaskID = task2ID
	capture2.BaselineHash = usageV2TestHash("baseline-2")
	claim2 := claim
	claim2.TaskID = task2ID
	claim2.EvidenceHash = usageV2TestHash("evidence-2")
	request.Rows = []usageingest.Row{
		{ClientRowID: "capture-2", Kind: "task_capture", TaskCapture: &capture2},
		{ClientRowID: "claim-2", Kind: "claim", Claim: &claim2},
	}
	response = ingestUsageV2TestRequest(t, runtimeID, request, http.StatusOK)
	if got := response.Outcomes[1]; got.Status != "claim_conflict" || got.EffectiveState != "conflict" || got.ResolutionSeq == nil || *got.ResolutionSeq != 3 {
		t.Fatalf("competing claim outcome=%+v", got)
	}
	if _, err := testPool.Exec(ctx, `DELETE FROM usage_v2_hourly_dirty WHERE generation_id = $1`, registration.GenerationID); err != nil {
		t.Fatal(err)
	}
	transfer := usageingest.ClaimTransferRequest{
		Registration: registration, ExpectedOldTaskID: taskID, NewTaskID: task2ID,
		Reason: "verified competing task ownership", ExpectedClaimRevision: 1, ExpectedResolutionSeq: 3,
		EvidenceKind: "claude", EvidenceHash: claim2.EvidenceHash,
		BaselinePresent: true, UniqueThreadPin: true, AfterBaseline: true, LineageValid: true,
	}
	w := callUsageV2HandlerParams(t, runtimeID, "/usage-v2/claims/"+eventKey+"/transfer", transfer,
		testHandler.TransferUsageV2Claim, map[string]string{"eventKey": eventKey})
	if w.Code != http.StatusOK {
		t.Fatalf("claim transfer status=%d body=%s", w.Code, w.Body.String())
	}
	var transferResponse usageingest.ClaimTransferResponse
	if err := json.Unmarshal(w.Body.Bytes(), &transferResponse); err != nil {
		t.Fatal(err)
	}
	if transferResponse.ResultingClaimRevision != 2 || transferResponse.ResultingResolutionSeq != 4 || transferResponse.EffectiveState != "countable" {
		t.Fatalf("claim transfer response=%+v", transferResponse)
	}
	var transferredTask string
	var transferredRevision, transferAuditCount, openClaimConflicts, transferDirtyKeys int
	if err := testPool.QueryRow(ctx, `SELECT task_id::text, claim_revision FROM usage_event_claim WHERE generation_id = $1 AND event_key = $2`, registration.GenerationID, eventKey).Scan(&transferredTask, &transferredRevision); err != nil {
		t.Fatal(err)
	}
	if transferredTask != task2ID || transferredRevision != 2 {
		t.Fatalf("transferred claim task=%s revision=%d", transferredTask, transferredRevision)
	}
	if err := testPool.QueryRow(ctx, `SELECT count(*) FROM usage_claim_transfer_audit WHERE generation_id = $1 AND event_key = $2`, registration.GenerationID, eventKey).Scan(&transferAuditCount); err != nil {
		t.Fatal(err)
	}
	if err := testPool.QueryRow(ctx, `SELECT count(*) FROM usage_event_claim_conflict WHERE generation_id = $1 AND event_key = $2 AND resolved_at IS NULL`, registration.GenerationID, eventKey).Scan(&openClaimConflicts); err != nil {
		t.Fatal(err)
	}
	if err := testPool.QueryRow(ctx, `SELECT count(*) FROM usage_v2_hourly_dirty WHERE generation_id = $1`, registration.GenerationID).Scan(&transferDirtyKeys); err != nil {
		t.Fatal(err)
	}
	if transferAuditCount != 1 || openClaimConflicts != 0 || transferDirtyKeys != 3 {
		t.Fatalf("transfer audit=%d open_conflicts=%d dirty_keys=%d", transferAuditCount, openClaimConflicts, transferDirtyKeys)
	}
	// Stale CAS is a request-level 409 and must not append another audit or
	// advance either revision.
	w = callUsageV2HandlerParams(t, runtimeID, "/usage-v2/claims/"+eventKey+"/transfer", transfer,
		testHandler.TransferUsageV2Claim, map[string]string{"eventKey": eventKey})
	if w.Code != http.StatusConflict {
		t.Fatalf("stale transfer CAS status=%d body=%s", w.Code, w.Body.String())
	}
	var resolutionSeq int
	if err := testPool.QueryRow(ctx, `SELECT resolution_seq FROM usage_event_resolution WHERE generation_id = $1 AND event_key = $2`, registration.GenerationID, eventKey).Scan(&resolutionSeq); err != nil {
		t.Fatal(err)
	}
	if resolutionSeq != 4 {
		t.Fatalf("stale CAS advanced resolution_seq=%d", resolutionSeq)
	}

	otherRuntimeID := createUsageV2Runtime(t, ctx, "claude")
	w = callUsageV2HandlerParams(t, otherRuntimeID, "/usage-v2/claims/"+eventKey+"/transfer", transfer,
		testHandler.TransferUsageV2Claim, map[string]string{"eventKey": eventKey})
	if w.Code != http.StatusNotFound {
		t.Fatalf("cross-runtime transfer status=%d body=%s", w.Code, w.Body.String())
	}
	if err := testPool.QueryRow(ctx, `SELECT count(*) FROM usage_claim_transfer_audit WHERE generation_id = $1 AND event_key = $2`, registration.GenerationID, eventKey).Scan(&transferAuditCount); err != nil || transferAuditCount != 1 {
		t.Fatalf("cross-runtime transfer changed audit_count=%d err=%v", transferAuditCount, err)
	}
	request.Rows = []usageingest.Row{{ClientRowID: "cross-runtime", Kind: "event", Event: &event}}
	w = callUsageV2Handler(t, otherRuntimeID, "/usage-v2/ingest", request, testHandler.IngestUsageV2)
	if w.Code != http.StatusNotFound {
		t.Fatalf("cross-runtime replay status=%d body=%s", w.Code, w.Body.String())
	}
	var scopeCount int
	if err := testPool.QueryRow(ctx, `SELECT count(*) FROM usage_accounting_scope WHERE runtime_id = $1`, otherRuntimeID).Scan(&scopeCount); err != nil || scopeCount != 0 {
		t.Fatalf("cross-runtime replay wrote scope count=%d err=%v", scopeCount, err)
	}
}

func TestUsageV2CapabilityAdvertised(t *testing.T) {
	t.Setenv("ANALYTICS_DISABLED", "true")
	w := httptest.NewRecorder()
	testHandler.GetConfig(w, httptest.NewRequest(http.MethodGet, "/api/config", nil))
	if w.Code != http.StatusOK {
		t.Fatalf("GetConfig status=%d", w.Code)
	}
	var payload struct {
		UsageIngestVersions []string `json:"usage_ingest_versions"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &payload); err != nil {
		t.Fatal(err)
	}
	if len(payload.UsageIngestVersions) != 2 || payload.UsageIngestVersions[1] != "v2" {
		t.Fatalf("usage_ingest_versions=%v", payload.UsageIngestVersions)
	}
}

func TestUsageV2MultiRootRegistrationSealsAccountingGenerationAndHandover(t *testing.T) {
	ctx := context.Background()
	runtimeID := createUsageV2Runtime(t, ctx, "claude")
	source1, source2 := uuid.NewString(), uuid.NewString()
	sourceIDs := []string{source1, source2}
	handover := time.Now().UTC().Truncate(time.Hour).Add(2 * time.Hour)
	base := usageingest.Registration{
		SchemaVersion: 2, SourceInstanceIDs: sourceIDs,
		Provider: "claude", SourceKind: "claude_config",
		SourceSetHash: usageingest.SourceSetHash(sourceIDs),
		ParserVersion: "claude-test-v1", TaxonomyVersion: "usage-v2",
		RequestedHandoverAt: &handover,
	}
	first := base
	first.SourceInstanceID = source1
	first.GenerationID = uuid.NewString()
	firstResponse := registerUsageV2TestSource(t, runtimeID, first)
	if firstResponse.AccountingGenerationStatus != "pending_source_set" || firstResponse.HandoverAt != nil {
		t.Fatalf("first root registration=%+v", firstResponse)
	}
	var selectionCount int
	if err := testPool.QueryRow(ctx, `
		SELECT count(*)
		  FROM usage_accounting_selection selection
		  JOIN usage_accounting_scope scope ON scope.id = selection.scope_id
		 WHERE scope.runtime_id = $1`, runtimeID,
	).Scan(&selectionCount); err != nil || selectionCount != 0 {
		t.Fatalf("pending source set selection_count=%d err=%v", selectionCount, err)
	}
	second := base
	second.SourceInstanceID = source2
	second.GenerationID = uuid.NewString()
	secondResponse := registerUsageV2TestSource(t, runtimeID, second)
	if secondResponse.AccountingGenerationStatus != "active" || secondResponse.AccountingGenerationID == "" || secondResponse.HandoverAt == nil || !secondResponse.HandoverAt.Equal(handover) {
		t.Fatalf("second root registration=%+v", secondResponse)
	}
	var memberCount int
	if err := testPool.QueryRow(ctx, `
		SELECT count(*) FROM usage_accounting_generation_member
		 WHERE accounting_generation_id = $1`, secondResponse.AccountingGenerationID,
	).Scan(&memberCount); err != nil || memberCount != 2 {
		t.Fatalf("accounting generation member_count=%d err=%v", memberCount, err)
	}
	var selectionMode string
	var lowerBound time.Time
	var upperInfinite, selectsBeforeU, selectsAtU bool
	if err := testPool.QueryRow(ctx, `
		SELECT count(*), min(selection_mode), min(lower(selection_window)),
		       bool_and(upper_inf(selection_window)),
		       bool_and(selection_window @> ($2::timestamptz - interval '1 microsecond')),
		       bool_and(selection_window @> $2::timestamptz)
		  FROM usage_accounting_selection selection
		  JOIN usage_accounting_scope scope ON scope.id = selection.scope_id
		 WHERE scope.runtime_id = $1`, runtimeID, handover,
	).Scan(&selectionCount, &selectionMode, &lowerBound, &upperInfinite, &selectsBeforeU, &selectsAtU); err != nil {
		t.Fatal(err)
	}
	if selectionCount != 1 || selectionMode != "legacy_selected" ||
		!lowerBound.Equal(time.Unix(0, 0).UTC()) || !upperInfinite || !selectsBeforeU || !selectsAtU {
		t.Fatalf("initial selection count=%d mode=%s lower=%s upper_inf=%v U-=%v U=%v",
			selectionCount, selectionMode, lowerBound, upperInfinite, selectsBeforeU, selectsAtU)
	}
	firstAgain := registerUsageV2TestSource(t, runtimeID, first)
	if firstAgain.AccountingGenerationID != secondResponse.AccountingGenerationID || firstAgain.AccountingGenerationStatus != "active" {
		t.Fatalf("idempotent multi-root registration=%+v", firstAgain)
	}
	differentHandover := handover.Add(time.Hour)
	first.RequestedHandoverAt = &differentHandover
	w := callUsageV2Handler(t, runtimeID, "/usage-v2/sources", first, testHandler.RegisterUsageV2Source)
	if w.Code != http.StatusConflict {
		t.Fatalf("handover mutation status=%d body=%s", w.Code, w.Body.String())
	}
	var storedHandover time.Time
	if err := testPool.QueryRow(ctx, `SELECT handover_at FROM usage_accounting_scope WHERE runtime_id = $1`, runtimeID).Scan(&storedHandover); err != nil || !storedHandover.Equal(handover) {
		t.Fatalf("handover changed to %s err=%v", storedHandover, err)
	}
}

func TestUsageV2LastRootRegistrationRollsBackWhenSelectionCannotInitialize(t *testing.T) {
	ctx := context.Background()
	runtimeID := createUsageV2Runtime(t, ctx, "claude")
	source1, source2 := uuid.NewString(), uuid.NewString()
	handover := time.Now().UTC().Truncate(time.Hour).Add(2 * time.Hour)
	base := usageingest.Registration{
		SchemaVersion: 2, SourceInstanceIDs: []string{source1, source2},
		Provider: "claude", SourceKind: "claude_config",
		ParserVersion: "claude-test-v1", TaxonomyVersion: "usage-v2",
		RequestedHandoverAt: &handover,
	}
	base.SourceSetHash = usageingest.SourceSetHash(base.SourceInstanceIDs)
	first := base
	first.SourceInstanceID = source1
	first.GenerationID = uuid.NewString()
	registerUsageV2TestSource(t, runtimeID, first)

	var scopeID string
	if err := testPool.QueryRow(ctx, `SELECT id FROM usage_accounting_scope WHERE runtime_id = $1`, runtimeID).Scan(&scopeID); err != nil {
		t.Fatal(err)
	}
	tx, err := testPool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, `SELECT set_config('multica.usage_v2_selection_write', 'on', true)`); err != nil {
		_ = tx.Rollback(ctx)
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO usage_accounting_selection (
			scope_id, selection_window, selection_mode, source_set_hash, reason
		) VALUES ($1, tstzrange(TIMESTAMPTZ '1970-01-01 00:00:00+00', $2, '[)'),
			'legacy_selected', $3, 'test closed history')`, scopeID, handover, base.SourceSetHash,
	); err != nil {
		_ = tx.Rollback(ctx)
		t.Fatal(err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}

	second := base
	second.SourceInstanceID = source2
	second.GenerationID = uuid.NewString()
	w := callUsageV2Handler(t, runtimeID, "/usage-v2/sources", second, testHandler.RegisterUsageV2Source)
	if w.Code != http.StatusInternalServerError {
		t.Fatalf("last root registration status=%d body=%s", w.Code, w.Body.String())
	}
	var sourceCount, activeAccountingCount int
	var storedHandover *time.Time
	if err := testPool.QueryRow(ctx, `SELECT count(*) FROM usage_source_instance WHERE id = $1`, source2).Scan(&sourceCount); err != nil {
		t.Fatal(err)
	}
	if err := testPool.QueryRow(ctx, `
		SELECT count(*) FROM usage_accounting_generation
		 WHERE scope_id = $1 AND status = 'active'`, scopeID,
	).Scan(&activeAccountingCount); err != nil {
		t.Fatal(err)
	}
	if err := testPool.QueryRow(ctx, `SELECT handover_at FROM usage_accounting_scope WHERE id = $1`, scopeID).Scan(&storedHandover); err != nil {
		t.Fatal(err)
	}
	if sourceCount != 0 || activeAccountingCount != 0 || storedHandover != nil {
		t.Fatalf("failed registration leaked source=%d active_generation=%d handover=%v",
			sourceCount, activeAccountingCount, storedHandover)
	}
}

func TestUsageV2TaskCaptureSupportsMultipleRootsWithoutMixingModes(t *testing.T) {
	ctx := context.Background()
	runtimeID, taskID, _ := createUsageV2Fixture(t, ctx)
	sourceIDs := []string{uuid.NewString(), uuid.NewString()}
	base := usageingest.Registration{
		SchemaVersion: 2, SourceInstanceIDs: sourceIDs, Provider: "claude",
		SourceKind: "claude_config", SourceSetHash: usageingest.SourceSetHash(sourceIDs),
		ParserVersion: "claude-test-v1", TaxonomyVersion: "usage-v2",
	}
	registrations := make([]usageingest.Registration, 0, 2)
	for _, sourceID := range sourceIDs {
		registration := base
		registration.SourceInstanceID = sourceID
		registration.GenerationID = uuid.NewString()
		registerUsageV2TestSource(t, runtimeID, registration)
		registrations = append(registrations, registration)
	}
	startedAt := time.Now().UTC().Add(-time.Minute).Truncate(time.Second)
	for index, registration := range registrations {
		capture := usageingest.TaskCapture{
			TaskID: taskID, Provider: "claude", Mode: "transcript", StartedAt: startedAt,
			BaselineHash: usageV2TestHash("root-baseline-" + string(rune('a'+index))),
		}
		response := ingestUsageV2TestRequest(t, runtimeID, usageingest.Request{
			Registration: registration,
			Rows:         []usageingest.Row{{ClientRowID: "capture", Kind: "task_capture", TaskCapture: &capture}},
		}, http.StatusOK)
		if response.Outcomes[0].Status != "accepted" {
			t.Fatalf("root %d capture outcome=%+v", index, response.Outcomes[0])
		}
	}
	var captureCount int
	if err := testPool.QueryRow(ctx, `SELECT count(*) FROM usage_task_capture WHERE task_id = $1`, taskID).Scan(&captureCount); err != nil || captureCount != 2 {
		t.Fatalf("multi-root task captures=%d err=%v", captureCount, err)
	}
	terminal := usageingest.TaskCapture{
		TaskID: taskID, Provider: "claude", Mode: "terminal_snapshot", StartedAt: startedAt,
		BaselineHash: usageV2TestHash("terminal-baseline"),
	}
	response := ingestUsageV2TestRequest(t, runtimeID, usageingest.Request{
		Registration: registrations[1],
		Rows:         []usageingest.Row{{ClientRowID: "terminal", Kind: "task_capture", TaskCapture: &terminal}},
	}, http.StatusOK)
	if response.Outcomes[0].Status != "claim_conflict" || response.Outcomes[0].ReasonCode != "task_capture_mode_conflict" {
		t.Fatalf("cross-root mode conflict outcome=%+v", response.Outcomes[0])
	}
}

func TestUsageV2ScheduledSourceSetRotationPreservesClosedSelectedHistory(t *testing.T) {
	ctx := context.Background()
	runtimeID := createUsageV2Runtime(t, ctx, "claude")
	realNow := time.Now().UTC()
	baseNow := realNow
	previousNow := testHandler.UsageIngest.Now
	testHandler.UsageIngest.Now = func() time.Time { return baseNow }
	t.Cleanup(func() { testHandler.UsageIngest.Now = previousNow })

	sourceA, sourceB, sourceC := uuid.NewString(), uuid.NewString(), uuid.NewString()
	generationA, generationB, generationC := uuid.NewString(), uuid.NewString(), uuid.NewString()
	oldSources := []string{sourceA, sourceB}
	handover := realNow.Truncate(time.Hour).Add(2 * time.Hour)
	oldBase := usageingest.Registration{
		SchemaVersion: 2, SourceInstanceIDs: oldSources, Provider: "claude",
		SourceKind: "claude_config", SourceSetHash: usageingest.SourceSetHash(oldSources),
		ParserVersion: "claude-test-v1", TaxonomyVersion: "usage-v2",
		RequestedHandoverAt: &handover,
	}
	oldA := oldBase
	oldA.SourceInstanceID, oldA.GenerationID = sourceA, generationA
	oldB := oldBase
	oldB.SourceInstanceID, oldB.GenerationID = sourceB, generationB
	registerUsageV2TestSource(t, runtimeID, oldA)
	oldRegistered := registerUsageV2TestSource(t, runtimeID, oldB)
	if _, err := testPool.Exec(ctx, `
		SELECT append_usage_accounting_selection($1, $2, 'v2', $3, 'rotation history test', NULL)
		  FROM usage_accounting_scope scope
		 WHERE scope.runtime_id = $4`,
		mustUsageV2ScopeID(t, ctx, runtimeID), handover,
		oldRegistered.AccountingGenerationID, runtimeID,
	); err != nil {
		t.Fatalf("select old accounting generation: %v", err)
	}

	event := usageingest.Event{
		EventKey: usageV2TestHash("rotation-history-event"), SourceRevision: 1,
		PayloadHash: usageV2TestHash("rotation-history-payload"), SourceState: "countable",
		EventAt: handover.Add(10 * time.Minute), ModelRaw: "claude-sonnet-4-6",
		InputUncachedTokens: 11, OutputTokens: 7,
	}
	ingestUsageV2TestRequest(t, runtimeID, usageingest.Request{
		Registration: oldA,
		Rows:         []usageingest.Row{{ClientRowID: "old-event", Kind: "event", Event: &event}},
	}, http.StatusOK)
	if _, err := testPool.Exec(ctx, `SELECT rollup_usage_v2_dirty_window(now() + interval '1 day', 5000)`); err != nil {
		t.Fatalf("roll up old selected event: %v", err)
	}

	nextSources := []string{sourceB, sourceC}
	nextBase := usageingest.Registration{
		SchemaVersion: 2, SourceInstanceIDs: nextSources, Provider: "claude",
		SourceKind: "claude_config", SourceSetHash: usageingest.SourceSetHash(nextSources),
		ParserVersion: "claude-test-v1", TaxonomyVersion: "usage-v2",
	}
	nextB := nextBase
	nextB.SourceInstanceID, nextB.GenerationID = sourceB, generationB
	nextC := nextBase
	nextC.SourceInstanceID, nextC.GenerationID = sourceC, generationC
	effectiveFrom := handover.Add(2 * time.Hour)
	rotation := usageingest.SourceSetRotationRequest{
		SchemaVersion: usageingest.SchemaVersion, ExpectedSourceSetHash: oldBase.SourceSetHash,
		EffectiveFrom: effectiveFrom, Reason: "root B retained, root A removed, root C added",
		Registrations: []usageingest.Registration{nextB, nextC},
	}
	w := callUsageV2Handler(t, runtimeID, "/usage-v2/source-set/rotate", rotation, testHandler.RotateUsageV2SourceSet)
	if w.Code != http.StatusOK {
		t.Fatalf("schedule rotation status=%d body=%s", w.Code, w.Body.String())
	}
	var scheduled usageingest.SourceSetRotationResponse
	if err := json.Unmarshal(w.Body.Bytes(), &scheduled); err != nil {
		t.Fatal(err)
	}
	if scheduled.Status != "scheduled" || scheduled.NextAccountingGeneration == "" ||
		!scheduled.EffectiveFrom.Equal(effectiveFrom) {
		t.Fatalf("scheduled rotation=%+v", scheduled)
	}
	w = callUsageV2Handler(t, runtimeID, "/usage-v2/source-set/rotate", rotation, testHandler.RotateUsageV2SourceSet)
	if w.Code != http.StatusOK {
		t.Fatalf("idempotent rotation status=%d body=%s", w.Code, w.Body.String())
	}
	var repeated usageingest.SourceSetRotationResponse
	if err := json.Unmarshal(w.Body.Bytes(), &repeated); err != nil {
		t.Fatal(err)
	}
	if repeated.RotationID != scheduled.RotationID || repeated.NextAccountingGeneration != scheduled.NextAccountingGeneration {
		t.Fatalf("idempotent rotation changed identity first=%+v repeated=%+v", scheduled, repeated)
	}
	w = callUsageV2Handler(t, runtimeID, "/usage-v2/sources", nextC, testHandler.RegisterUsageV2Source)
	if w.Code != http.StatusConflict {
		t.Fatalf("staged source registered before boundary status=%d body=%s", w.Code, w.Body.String())
	}
	var registrationConflict struct {
		Code                 string `json:"code"`
		CurrentSourceSetHash string `json:"current_source_set_hash"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &registrationConflict); err != nil ||
		registrationConflict.Code != "source_set_rotation_required" ||
		registrationConflict.CurrentSourceSetHash != oldBase.SourceSetHash {
		t.Fatalf("registration conflict=%+v err=%v", registrationConflict, err)
	}

	baseNow = effectiveFrom.Add(time.Millisecond)
	registerUsageV2TestSource(t, runtimeID, nextB)
	registerUsageV2TestSource(t, runtimeID, nextC)
	w = callUsageV2Handler(t, runtimeID, "/usage-v2/sources", oldA, testHandler.RegisterUsageV2Source)
	if w.Code != http.StatusGone {
		t.Fatalf("removed source status=%d body=%s", w.Code, w.Body.String())
	}

	var oldGenerationStatus, oldSourceStatus, nextGenerationStatus, rotationStatus string
	if err := testPool.QueryRow(ctx, `
		SELECT old_generation.status, old_source.status, next_generation.status, rotation.status
		  FROM usage_generation old_generation
		  JOIN usage_source_instance old_source ON old_source.id = old_generation.source_instance_id
		  JOIN usage_accounting_generation next_generation ON next_generation.id = $2
		  JOIN usage_source_set_rotation rotation ON rotation.next_accounting_generation_id = next_generation.id
		 WHERE old_generation.id = $1`, generationA, scheduled.NextAccountingGeneration,
	).Scan(&oldGenerationStatus, &oldSourceStatus, &nextGenerationStatus, &rotationStatus); err != nil {
		t.Fatal(err)
	}
	if oldGenerationStatus != "revoked" || oldSourceStatus != "revoked" ||
		nextGenerationStatus != "active" || rotationStatus != "applied" {
		t.Fatalf("rotation states old_generation=%s old_source=%s next_generation=%s rotation=%s",
			oldGenerationStatus, oldSourceStatus, nextGenerationStatus, rotationStatus)
	}
	var selectedInput int64
	if err := testPool.QueryRow(ctx, `
		SELECT input_uncached_tokens FROM usage_selected_hourly
		 WHERE runtime_id = $1 AND generation_id = $2 AND bucket_hour = $3`,
		runtimeID, generationA, handover,
	).Scan(&selectedInput); err != nil || selectedInput != 11 {
		t.Fatalf("closed selected history input=%d err=%v", selectedInput, err)
	}
	var oldContributionCount, oldHourlyCount int
	if err := testPool.QueryRow(ctx, `SELECT count(*) FROM usage_event_contribution WHERE generation_id = $1`, generationA).Scan(&oldContributionCount); err != nil {
		t.Fatal(err)
	}
	if err := testPool.QueryRow(ctx, `SELECT count(*) FROM usage_v2_hourly WHERE generation_id = $1`, generationA).Scan(&oldHourlyCount); err != nil {
		t.Fatal(err)
	}
	if oldContributionCount != 0 || oldHourlyCount != 1 {
		t.Fatalf("revoke projection contribution=%d hourly=%d", oldContributionCount, oldHourlyCount)
	}
}

func TestUsageV2SourceSetRevokeIsAtomicAndIdempotent(t *testing.T) {
	ctx := context.Background()
	runtimeID := createUsageV2Runtime(t, ctx, "claude")
	sourceA, sourceB := uuid.NewString(), uuid.NewString()
	sourceIDs := []string{sourceA, sourceB}
	handover := time.Now().UTC().Truncate(time.Hour).Add(2 * time.Hour)
	base := usageingest.Registration{
		SchemaVersion: 2, SourceInstanceIDs: sourceIDs, Provider: "claude",
		SourceKind: "claude_config", SourceSetHash: usageingest.SourceSetHash(sourceIDs),
		ParserVersion: "claude-test-v1", TaxonomyVersion: "usage-v2",
		RequestedHandoverAt: &handover,
	}
	first := base
	first.SourceInstanceID, first.GenerationID = sourceA, uuid.NewString()
	second := base
	second.SourceInstanceID, second.GenerationID = sourceB, uuid.NewString()
	registerUsageV2TestSource(t, runtimeID, first)
	registerUsageV2TestSource(t, runtimeID, second)
	first.RequestedHandoverAt = nil
	second.RequestedHandoverAt = nil
	revoke := usageingest.SourceSetRevokeRequest{
		SchemaVersion: usageingest.SchemaVersion, SourceSetHash: base.SourceSetHash,
		Reason: "secure purge", Registrations: []usageingest.Registration{first, second},
	}
	w := callUsageV2Handler(t, runtimeID, "/usage-v2/source-set/revoke", revoke, testHandler.RevokeUsageV2SourceSet)
	if w.Code != http.StatusOK {
		t.Fatalf("source-set revoke status=%d body=%s", w.Code, w.Body.String())
	}
	var response usageingest.SourceSetRevokeResponse
	if err := json.Unmarshal(w.Body.Bytes(), &response); err != nil {
		t.Fatal(err)
	}
	if response.Status != "revoked" || len(response.Revoked) != 2 {
		t.Fatalf("source-set revoke response=%+v", response)
	}
	var activeSources, activeGenerations, revocations int
	if err := testPool.QueryRow(ctx, `
		SELECT
			(SELECT count(*) FROM usage_source_instance WHERE id = ANY($1::uuid[]) AND status = 'active'),
			(SELECT count(*) FROM usage_generation WHERE id = ANY($2::uuid[]) AND status = 'active'),
			(SELECT count(*) FROM usage_generation_revocation WHERE generation_id = ANY($2::uuid[]))`,
		[]string{first.SourceInstanceID, second.SourceInstanceID},
		[]string{first.GenerationID, second.GenerationID},
	).Scan(&activeSources, &activeGenerations, &revocations); err != nil {
		t.Fatal(err)
	}
	if activeSources != 0 || activeGenerations != 0 || revocations != 2 {
		t.Fatalf("source-set revoke active_sources=%d active_generations=%d revocations=%d",
			activeSources, activeGenerations, revocations)
	}
	w = callUsageV2Handler(t, runtimeID, "/usage-v2/source-set/revoke", revoke, testHandler.RevokeUsageV2SourceSet)
	if w.Code != http.StatusOK {
		t.Fatalf("idempotent source-set revoke status=%d body=%s", w.Code, w.Body.String())
	}
	if err := json.Unmarshal(w.Body.Bytes(), &response); err != nil {
		t.Fatal(err)
	}
	if response.Status != "already_revoked" || len(response.Revoked) != 2 {
		t.Fatalf("idempotent source-set revoke response=%+v", response)
	}
}

func mustUsageV2ScopeID(t *testing.T, ctx context.Context, runtimeID string) string {
	t.Helper()
	var scopeID string
	if err := testPool.QueryRow(ctx, `SELECT id::text FROM usage_accounting_scope WHERE runtime_id = $1`, runtimeID).Scan(&scopeID); err != nil {
		t.Fatal(err)
	}
	return scopeID
}

func TestUsageV2RevokedGenerationReturns410WithoutWriting(t *testing.T) {
	ctx := context.Background()
	runtimeID := createUsageV2Runtime(t, ctx, "claude")
	registration := usageV2TestRegistration()
	registered := registerUsageV2TestSource(t, runtimeID, registration)
	revoke := usageingest.GenerationRevokeRequest{Registration: registration, Reason: "installation secret reset"}
	w := callUsageV2HandlerParams(t, runtimeID, "/usage-v2/generations/"+registration.GenerationID+"/revoke", revoke,
		testHandler.RevokeUsageV2Generation, map[string]string{"generationId": registration.GenerationID})
	if w.Code != http.StatusOK {
		t.Fatalf("revoke generation status=%d body=%s", w.Code, w.Body.String())
	}
	var generationStatus, sourceStatus, accountingStatus string
	var revocationCount int
	if err := testPool.QueryRow(ctx, `SELECT status FROM usage_generation WHERE id = $1`, registration.GenerationID).Scan(&generationStatus); err != nil {
		t.Fatal(err)
	}
	if err := testPool.QueryRow(ctx, `SELECT status FROM usage_source_instance WHERE id = $1`, registration.SourceInstanceID).Scan(&sourceStatus); err != nil {
		t.Fatal(err)
	}
	if err := testPool.QueryRow(ctx, `SELECT status FROM usage_accounting_generation WHERE id = $1`, registered.AccountingGenerationID).Scan(&accountingStatus); err != nil {
		t.Fatal(err)
	}
	if err := testPool.QueryRow(ctx, `SELECT count(*) FROM usage_generation_revocation WHERE generation_id = $1`, registration.GenerationID).Scan(&revocationCount); err != nil {
		t.Fatal(err)
	}
	if generationStatus != "revoked" || sourceStatus != "revoked" || accountingStatus != "revoked" || revocationCount != 1 {
		t.Fatalf("revoke states generation=%s source=%s accounting=%s tombstones=%d", generationStatus, sourceStatus, accountingStatus, revocationCount)
	}
	event := usageingest.Event{
		EventKey: usageV2TestHash("revoked-event"), SourceRevision: 1,
		PayloadHash: usageV2TestHash("revoked-payload"), SourceState: "countable",
		EventAt: time.Now().UTC().Truncate(time.Second), ModelRaw: "claude-sonnet-4-6",
		InputUncachedTokens: 1, OutputTokens: 1,
	}
	request := usageingest.Request{Registration: registration, Rows: []usageingest.Row{
		{ClientRowID: "revoked", Kind: "event", Event: &event},
	}}
	ingestUsageV2TestRequest(t, runtimeID, request, http.StatusGone)
	var eventCount int
	if err := testPool.QueryRow(ctx, `SELECT count(*) FROM usage_event WHERE generation_id = $1`, registration.GenerationID).Scan(&eventCount); err != nil || eventCount != 0 {
		t.Fatalf("410 request wrote event_count=%d err=%v", eventCount, err)
	}
	// Rotation is intentionally a revoke followed by bootstrap with fresh
	// random source/generation IDs. With no active accounting generation the
	// scope adopts the new full source-set hash and seals a fresh generation.
	rotated := usageV2TestRegistration()
	rotatedResponse := registerUsageV2TestSource(t, runtimeID, rotated)
	if rotatedResponse.AccountingGenerationStatus != "active" || rotatedResponse.AccountingGenerationID == registered.AccountingGenerationID {
		t.Fatalf("rotated registration=%+v old=%+v", rotatedResponse, registered)
	}
	var rotatedHash string
	if err := testPool.QueryRow(ctx, `SELECT source_set_hash FROM usage_accounting_scope WHERE runtime_id = $1`, runtimeID).Scan(&rotatedHash); err != nil || rotatedHash != rotated.SourceSetHash {
		t.Fatalf("rotated source_set_hash=%s err=%v", rotatedHash, err)
	}
}

func usageV2TestRegistration() usageingest.Registration {
	sourceID := uuid.NewString()
	registration := usageingest.Registration{
		SchemaVersion: 2, SourceInstanceID: sourceID, SourceInstanceIDs: []string{sourceID}, GenerationID: uuid.NewString(),
		Provider: "claude", SourceKind: "claude_config",
		ParserVersion: "claude-test-v1", TaxonomyVersion: "usage-v2",
	}
	registration.SourceSetHash = usageingest.SourceSetHash(registration.SourceInstanceIDs)
	return registration
}

func createUsageV2Fixture(t *testing.T, ctx context.Context) (string, string, string) {
	runtimeID := createUsageV2Runtime(t, ctx, "claude")
	createAgent := func() string {
		var agentID string
		if err := testPool.QueryRow(ctx, `
			INSERT INTO agent (
				workspace_id, name, description, runtime_mode, runtime_config,
				runtime_id, visibility, max_concurrent_tasks, owner_id
			) VALUES ($1, $2, '', 'local', '{}'::jsonb, $3, 'private', 2, $4)
			RETURNING id`, testWorkspaceID, "usage-v2-agent-"+uuid.NewString(), runtimeID, testUserID,
		).Scan(&agentID); err != nil {
			t.Fatalf("create usage v2 agent: %v", err)
		}
		return agentID
	}
	agentID := createAgent()
	agent2ID := createAgent()
	var issueID string
	if err := testPool.QueryRow(ctx, `
		INSERT INTO issue (
			workspace_id, title, status, priority, creator_type, creator_id, number, position
		) VALUES ($1, $2, 'in_progress', 'none', 'member', $3,
			(SELECT COALESCE(MAX(number), 95000) + 1 FROM issue WHERE workspace_id = $1), 0)
		RETURNING id`, testWorkspaceID, "usage-v2-issue-"+uuid.NewString(), testUserID,
	).Scan(&issueID); err != nil {
		t.Fatalf("create usage v2 issue: %v", err)
	}
	createTask := func(taskAgentID string) string {
		var taskID string
		if err := testPool.QueryRow(ctx, `
			INSERT INTO agent_task_queue (agent_id, issue_id, runtime_id, status, started_at)
			VALUES ($1, $2, $3, 'running', now()) RETURNING id`, taskAgentID, issueID, runtimeID,
		).Scan(&taskID); err != nil {
			t.Fatalf("create usage v2 task: %v", err)
		}
		return taskID
	}
	taskID := createTask(agentID)
	task2ID := createTask(agent2ID)
	t.Cleanup(func() {
		testPool.Exec(ctx, `DELETE FROM usage_accounting_scope WHERE runtime_id = $1`, runtimeID)
		testPool.Exec(ctx, `DELETE FROM issue WHERE id = $1`, issueID)
		testPool.Exec(ctx, `DELETE FROM agent WHERE id = $1`, agentID)
		testPool.Exec(ctx, `DELETE FROM agent WHERE id = $1`, agent2ID)
		testPool.Exec(ctx, `DELETE FROM agent_runtime WHERE id = $1`, runtimeID)
	})
	return runtimeID, taskID, task2ID
}

func createUsageV2Runtime(t *testing.T, ctx context.Context, provider string) string {
	var runtimeID string
	if err := testPool.QueryRow(ctx, `
		INSERT INTO agent_runtime (
			workspace_id, daemon_id, name, runtime_mode, provider, status,
			device_info, metadata, owner_id, last_seen_at
		) VALUES ($1, $2, $3, 'local', $4, 'online', '', '{}'::jsonb, $5, now())
		RETURNING id`, testWorkspaceID, "usage-v2-daemon-"+uuid.NewString(), "Usage v2 runtime", provider, testUserID,
	).Scan(&runtimeID); err != nil {
		t.Fatalf("create usage v2 runtime: %v", err)
	}
	t.Cleanup(func() {
		testPool.Exec(ctx, `DELETE FROM usage_accounting_scope WHERE runtime_id = $1`, runtimeID)
		testPool.Exec(ctx, `DELETE FROM agent_runtime WHERE id = $1`, runtimeID)
	})
	return runtimeID
}

func registerUsageV2TestSource(t *testing.T, runtimeID string, registration usageingest.Registration) usageingest.RegistrationResponse {
	w := callUsageV2Handler(t, runtimeID, "/usage-v2/sources", registration, testHandler.RegisterUsageV2Source)
	if w.Code != http.StatusOK {
		t.Fatalf("register usage source status=%d body=%s", w.Code, w.Body.String())
	}
	var response usageingest.RegistrationResponse
	if err := json.Unmarshal(w.Body.Bytes(), &response); err != nil {
		t.Fatal(err)
	}
	if response.Assignment != "assigned" || len(response.UsageIngestVersions) != 2 {
		t.Fatalf("registration response=%+v", response)
	}
	return response
}

func ingestUsageV2TestRequest(t *testing.T, runtimeID string, request usageingest.Request, wantStatus int) usageingest.Response {
	w := callUsageV2Handler(t, runtimeID, "/usage-v2/ingest", request, testHandler.IngestUsageV2)
	if w.Code != wantStatus {
		t.Fatalf("ingest status=%d want=%d body=%s", w.Code, wantStatus, w.Body.String())
	}
	var response usageingest.Response
	if wantStatus == http.StatusOK {
		if err := json.Unmarshal(w.Body.Bytes(), &response); err != nil {
			t.Fatal(err)
		}
	}
	return response
}

func callUsageV2Handler(t *testing.T, runtimeID, suffix string, body any, handler http.HandlerFunc) *httptest.ResponseRecorder {
	return callUsageV2HandlerParams(t, runtimeID, suffix, body, handler, nil)
}

func callUsageV2HandlerParams(t *testing.T, runtimeID, suffix string, body any, handler http.HandlerFunc, params map[string]string) *httptest.ResponseRecorder {
	t.Helper()
	req := newDaemonTokenRequest(http.MethodPost, "/api/daemon/runtimes/"+runtimeID+suffix, body, testWorkspaceID, "usage-v2-daemon")
	rctx := chi.NewRouteContext()
	rctx.URLParams.Add("runtimeId", runtimeID)
	for key, value := range params {
		rctx.URLParams.Add(key, value)
	}
	req = req.WithContext(context.WithValue(req.Context(), chi.RouteCtxKey, rctx))
	w := httptest.NewRecorder()
	handler(w, req)
	return w
}

func usageV2TestHash(value string) string {
	digest := sha256.Sum256([]byte(value))
	return hex.EncodeToString(digest[:])
}

func ptrInt64(value int64) *int64        { return &value }
func ptrTime(value time.Time) *time.Time { return &value }
