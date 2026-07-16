package usageevidence

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/multica-ai/multica/server/internal/usageledger"
)

func TestCorpusRunsReducersAndServerAcknowledgedReplay(t *testing.T) {
	manifest, _, err := LoadManifest(filepath.Join("..", "usagev2", "testdata", "evidence_manifest.json"))
	if err != nil {
		t.Fatal(err)
	}
	summary, err := Corpus(context.Background(), manifest)
	if err != nil {
		t.Fatal(err)
	}
	if !summary.Pass || summary.SampleCount < MinimumCorpusSize || summary.ParsedCandidates != summary.SampleCount || summary.ReducedEvents != summary.SampleCount {
		t.Fatalf("corpus did not traverse the parser/reducer: %+v", summary)
	}
	if summary.ServerOutboxAcks < 100 || summary.DeliveryTransport != "isolated_http_tenant" {
		t.Fatalf("corpus did not receive enough server receipts: %+v", summary)
	}
}

func TestCanaryRequiresProvenanceDimensionsAndClosedCoverage(t *testing.T) {
	manifest := testManifest()
	manifestSHA := testHash("manifest")
	missing := EvaluateCanary(manifest, manifestSHA, CanaryInput{})
	if missing.Status != "N/A" || missing.Pass {
		t.Fatalf("missing canary must be N/A and fail closed: %+v", missing)
	}
	fixture := EvaluateCanary(manifest, manifestSHA, CanaryInput{Fixture: true})
	if fixture.Status != "fail" || fixture.Pass {
		t.Fatalf("fixture canary must fail: %+v", fixture)
	}

	passing := testCanaryInput(manifest, manifestSHA)
	manifest.ExpectedCanaryInventorySHA = passing.ExpectedInventorySHA
	passed := EvaluateCanary(manifest, manifestSHA, passing)
	if !passed.Pass || passed.ErrorRatio == nil || *passed.ErrorRatio >= manifest.ErrorThreshold {
		t.Fatalf("valid canary should pass: %+v", passed)
	}
	if passed.DimensionCount != 9 || passed.CoverageClosed != passed.CoverageExpected || passed.MachineCount != 3 {
		t.Fatalf("canary dimension or coverage summary is incomplete: %+v", passed)
	}
	if passed.InventoryExpected != 9 || passed.ExpectedInventorySHA != passing.ExpectedInventorySHA || passed.CanaryInventoryHash != manifest.CanaryInventoryHash {
		t.Fatalf("canary inventory provenance is incomplete: %+v", passed)
	}

	hashMismatch := passing
	hashMismatch.ManifestSHA = testHash("other-manifest")
	failed := EvaluateCanary(manifest, manifestSHA, hashMismatch)
	if failed.Status != "fail" || !strings.Contains(failed.Reason, "manifest hash") {
		t.Fatalf("manifest mismatch must fail: %+v", failed)
	}
	baseMismatch := passing
	baseMismatch.BaseCommit = strings.Repeat("b", 40)
	failed = EvaluateCanary(manifest, manifestSHA, baseMismatch)
	if failed.Status != "fail" || !strings.Contains(failed.Reason, "base commit") {
		t.Fatalf("base mismatch must fail: %+v", failed)
	}
	baselineMismatch := passing
	baselineMismatch.BaselineHash = testHash("other-baseline")
	failed = EvaluateCanary(manifest, manifestSHA, baselineMismatch)
	if failed.Status != "fail" || !strings.Contains(failed.Reason, "baseline hash") {
		t.Fatalf("baseline mismatch must fail: %+v", failed)
	}
	allowlistMismatch := passing
	allowlistMismatch.AllowlistHash = testHash("other-allowlist")
	failed = EvaluateCanary(manifest, manifestSHA, allowlistMismatch)
	if failed.Status != "fail" || !strings.Contains(failed.Reason, "allowlist hash") {
		t.Fatalf("allowlist mismatch must fail: %+v", failed)
	}
	inventoryContractMismatch := passing
	inventoryContractMismatch.CanaryInventoryHash = testHash("other-inventory-contract")
	failed = EvaluateCanary(manifest, manifestSHA, inventoryContractMismatch)
	if failed.Status != "fail" || !strings.Contains(failed.Reason, "inventory descriptor hash") {
		t.Fatalf("inventory contract mismatch must fail: %+v", failed)
	}
	inventoryHashMismatch := passing
	inventoryHashMismatch.ExpectedInventorySHA = testHash("other-inventory")
	failed = EvaluateCanary(manifest, manifestSHA, inventoryHashMismatch)
	if failed.Status != "fail" || !strings.Contains(failed.Reason, "inventory hash") {
		t.Fatalf("inventory hash mismatch must fail: %+v", failed)
	}
	damagedInventory := passing
	damagedInventory.ExpectedInventory = append([]CanaryDimension(nil), passing.ExpectedInventory...)
	damagedInventory.ExpectedInventory[0].Model = "claude-opus-4-7"
	failed = EvaluateCanary(manifest, manifestSHA, damagedInventory)
	if failed.Status != "fail" || !strings.Contains(failed.Reason, "inventory hash") {
		t.Fatalf("damaged expected inventory must fail: %+v", failed)
	}
	frozenEnvelope := passing
	frozenEnvelope.ExpectedInventory = append([]CanaryDimension(nil), passing.ExpectedInventory...)
	frozenEnvelope.Samples = append([]CanarySample(nil), passing.Samples...)
	frozenEnvelope.Coverage = append([]CanaryCoverage(nil), passing.Coverage...)
	extraDimension := CanaryDimension{
		MachineID: passing.Samples[1].MachineID, SourceID: passing.Samples[1].SourceID,
		Provider: passing.Samples[1].Provider, Model: "claude-opus-4-7", Day: passing.Samples[1].Day,
	}
	frozenEnvelope.ExpectedInventory = append(frozenEnvelope.ExpectedInventory, extraDimension)
	frozenEnvelope.Samples = append(frozenEnvelope.Samples, CanarySample{
		MachineID: extraDimension.MachineID, SourceID: extraDimension.SourceID,
		Provider: extraDimension.Provider, Model: extraDimension.Model, Day: extraDimension.Day,
		LocalTokens: 100_000, ServerTokens: 0,
	})
	day, err := time.Parse("2006-01-02", extraDimension.Day)
	if err != nil {
		t.Fatal(err)
	}
	frozenEnvelope.Coverage = append(frozenEnvelope.Coverage, CanaryCoverage{
		MachineID: extraDimension.MachineID, SourceID: extraDimension.SourceID,
		Provider: extraDimension.Provider, Model: extraDimension.Model, Day: extraDimension.Day,
		LocalClosedThrough: day.Add(24 * time.Hour), ServerClosedThrough: day.Add(24 * time.Hour),
	})
	frozenSHA, err := ExpectedInventorySHA256(
		frozenEnvelope.WindowStart,
		frozenEnvelope.WindowEnd,
		frozenEnvelope.ExpectedInventory,
	)
	if err != nil {
		t.Fatal(err)
	}
	frozenEnvelope.ExpectedInventorySHA = frozenSHA
	frozenManifest := manifest
	frozenManifest.ExpectedCanaryInventorySHA = frozenSHA
	// Drop the extra high-error row from all three mutable arrays and recompute
	// their internally consistent hash. The remaining nine rows still satisfy
	// the three-machine/every-day minimum, so only the pre-window manifest seal
	// can detect the cherry-pick.
	cherryPickedEnvelope := passing
	failed = EvaluateCanary(frozenManifest, manifestSHA, cherryPickedEnvelope)
	if failed.Status != "fail" || !strings.Contains(failed.Reason, "frozen canary manifest") {
		t.Fatalf("synchronously cherry-picked inventory envelope must fail: %+v", failed)
	}

	openCoverage := passing
	openCoverage.Coverage = append([]CanaryCoverage(nil), passing.Coverage...)
	openCoverage.Coverage[0].PendingOutbox = 1
	insufficient := EvaluateCanary(manifest, manifestSHA, openCoverage)
	if insufficient.Status != "N/A" || insufficient.Pass || !strings.Contains(insufficient.Reason, "not closed") {
		t.Fatalf("open coverage must remain N/A: %+v", insufficient)
	}
	missingDay := passing
	missingDay.Samples = append([]CanarySample(nil), passing.Samples[:8]...)
	failed = EvaluateCanary(manifest, manifestSHA, missingDay)
	if failed.Status != "fail" || failed.Pass || !strings.Contains(failed.Reason, "exactly match") {
		t.Fatalf("missing sample inventory row must fail: %+v", failed)
	}
	missingCoverage := passing
	missingCoverage.Coverage = append([]CanaryCoverage(nil), passing.Coverage[:8]...)
	failed = EvaluateCanary(manifest, manifestSHA, missingCoverage)
	if failed.Status != "fail" || failed.Pass || !strings.Contains(failed.Reason, "exactly match") {
		t.Fatalf("missing coverage inventory row must fail: %+v", failed)
	}
	extraSample := passing
	extraSample.Samples = append([]CanarySample(nil), passing.Samples...)
	extraSample.Samples = append(extraSample.Samples, CanarySample{
		MachineID: "machine-extra", SourceID: "source-extra", Provider: "claude", Model: "claude-opus-4-7",
		Day: passing.WindowStart.Format("2006-01-02"), LocalTokens: 1, ServerTokens: 1,
	})
	failed = EvaluateCanary(manifest, manifestSHA, extraSample)
	if failed.Status != "fail" || failed.Pass || !strings.Contains(failed.Reason, "exactly match") {
		t.Fatalf("extra sample dimension must fail: %+v", failed)
	}
	extraCoverage := passing
	extraCoverage.Coverage = append([]CanaryCoverage(nil), passing.Coverage...)
	extraCoverage.Coverage = append(extraCoverage.Coverage, CanaryCoverage{
		MachineID: "machine-extra", SourceID: "source-extra", Provider: "claude", Model: "claude-opus-4-7",
		Day: passing.WindowStart.Format("2006-01-02"), LocalClosedThrough: passing.WindowStart.Add(24 * time.Hour),
		ServerClosedThrough: passing.WindowStart.Add(24 * time.Hour),
	})
	failed = EvaluateCanary(manifest, manifestSHA, extraCoverage)
	if failed.Status != "fail" || failed.Pass || !strings.Contains(failed.Reason, "exactly match") {
		t.Fatalf("extra coverage dimension must fail: %+v", failed)
	}
	damagedModel := passing
	damagedModel.Samples = append([]CanarySample(nil), passing.Samples...)
	damagedModel.Samples[0].Model = "claude-opus-4-7"
	failed = EvaluateCanary(manifest, manifestSHA, damagedModel)
	if failed.Status != "fail" || failed.Pass || !strings.Contains(failed.Reason, "exactly match") {
		t.Fatalf("damaged sample dimension must fail: %+v", failed)
	}
	missingZeroRow := passing
	missingZeroRow.Samples = append([]CanarySample(nil), passing.Samples[1:]...)
	failed = EvaluateCanary(manifest, manifestSHA, missingZeroRow)
	if failed.Status != "fail" || failed.Pass || !strings.Contains(failed.Reason, "exactly match") {
		t.Fatalf("an inventoried zero row must not be droppable: %+v", failed)
	}
	highError := passing
	highError.Samples = append([]CanarySample(nil), passing.Samples...)
	highError.Samples[1].ServerTokens = 0
	failed = EvaluateCanary(manifest, manifestSHA, highError)
	if failed.Status != "fail" || failed.Pass || !strings.Contains(failed.Reason, "threshold") {
		t.Fatalf("high-error inventoried row must fail the threshold: %+v", failed)
	}
	cherryPicked := highError
	cherryPicked.Samples = append(cherryPicked.Samples[:1:1], cherryPicked.Samples[2:]...)
	failed = EvaluateCanary(manifest, manifestSHA, cherryPicked)
	if failed.Status != "fail" || failed.Pass || !strings.Contains(failed.Reason, "exactly match") {
		t.Fatalf("dropping a high-error row while retaining low-error rows must fail: %+v", failed)
	}
	futureWindow := passing
	futureWindow.WindowEnd = time.Now().UTC().Truncate(24 * time.Hour).Add(24 * time.Hour)
	futureWindow.WindowStart = futureWindow.WindowEnd.Add(-72 * time.Hour)
	insufficient = EvaluateCanary(manifest, manifestSHA, futureWindow)
	if insufficient.Status != "N/A" || insufficient.Pass || !strings.Contains(insufficient.Reason, "natural time") {
		t.Fatalf("an unelapsed wall-clock window must remain N/A: %+v", insufficient)
	}
	tooLong := passing
	tooLong.WindowEnd = tooLong.WindowStart.Add(8 * 24 * time.Hour)
	failed = EvaluateCanary(manifest, manifestSHA, tooLong)
	if failed.Status != "fail" || !strings.Contains(failed.Reason, "seven day") {
		t.Fatalf("a canary beyond the observation limit must fail: %+v", failed)
	}

	threshold := passing
	threshold.Samples = append([]CanarySample(nil), passing.Samples...)
	threshold.Samples[1].ServerTokens = 0
	failed = EvaluateCanary(manifest, manifestSHA, threshold)
	if failed.Status != "fail" || failed.Pass {
		t.Fatalf("threshold breach must fail: %+v", failed)
	}
	zeroLocal := passing
	zeroLocal.Samples = append([]CanarySample(nil), passing.Samples...)
	zeroLocal.Samples[1].LocalTokens = 0
	zeroLocal.Samples[1].ServerTokens = 1
	failed = EvaluateCanary(manifest, manifestSHA, zeroLocal)
	if failed.Status != "fail" || failed.Pass {
		t.Fatalf("local zero/server positive must fail: %+v", failed)
	}
}

func TestOutboxRemainsPendingUntilMatchingServerReceipt(t *testing.T) {
	ctx := context.Background()
	store := prepareReplayStore(t, ctx, 3)
	defer store.Close()

	rejected := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
		http.Error(writer, "unavailable", http.StatusServiceUnavailable)
	}))
	if _, err := deliverOutbox(ctx, store, rejected.Client(), rejected.URL); err == nil {
		t.Fatal("server failure must not acknowledge the durable outbox")
	}
	rejected.Close()
	items, err := store.ListDueOutbox(ctx, 10)
	if err != nil || len(items) != 3 {
		t.Fatalf("server rejection changed outbox: count=%d err=%v", len(items), err)
	}
	mismatched := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
		writer.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(writer).Encode(replayResponse{Results: []replayResult{{
			ID: items[0].ID, EventKey: testHash("wrong-event"), SourceRevision: items[0].SourceRevision,
			Outcome: string(usageledger.OutcomeAccepted),
		}}})
	}))
	if _, err := deliverOutbox(ctx, store, mismatched.Client(), mismatched.URL); err == nil {
		t.Fatal("a partial or mismatched server receipt must not acknowledge the durable outbox")
	}
	mismatched.Close()
	items, err = store.ListDueOutbox(ctx, 10)
	if err != nil || len(items) != 3 {
		t.Fatalf("mismatched receipt changed outbox: count=%d err=%v", len(items), err)
	}

	accepted := httptest.NewServer(isolatedReplayHandler())
	defer accepted.Close()
	acked, err := deliverOutbox(ctx, store, accepted.Client(), accepted.URL)
	if err != nil || acked != 3 {
		t.Fatalf("matching server receipts were not acknowledged: acked=%d err=%v", acked, err)
	}
	items, err = store.ListDueOutbox(ctx, 1)
	if err != nil || len(items) != 0 {
		t.Fatalf("server-confirmed outbox remains pending: count=%d err=%v", len(items), err)
	}
}

func prepareReplayStore(t *testing.T, ctx context.Context, count int) *usageledger.Store {
	t.Helper()
	directory := t.TempDir()
	if err := os.Chmod(directory, 0o700); err != nil {
		t.Fatal(err)
	}
	store, err := usageledger.Open(ctx, filepath.Join(directory, "ledger.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	manifest := testManifest()
	registration := usageledger.SourceRegistration{
		SourceInstanceID: usageledger.NewSourceInstanceID(), GenerationID: usageledger.NewGenerationID(),
		Provider: "claude", SourceKind: "fixture", PathFingerprint: testHash("fixture-root"),
	}
	if err := store.RegisterSource(ctx, registration); err != nil {
		t.Fatal(err)
	}
	if err := store.AssignWorkspace(ctx, registration.SourceInstanceID, isolatedTenant, []string{isolatedTenant}); err != nil {
		t.Fatal(err)
	}
	events := make([]usageledger.LocalEvent, 0, count)
	for ordinal := 0; ordinal < count; ordinal++ {
		candidate := candidateAt(manifest, ordinal*2)
		event, err := reduceCandidate(manifest, candidate)
		if err != nil {
			t.Fatal(err)
		}
		payload, err := json.Marshal(event)
		if err != nil {
			t.Fatal(err)
		}
		events = append(events, usageledger.LocalEvent{
			EventKey: eventKey(event.KeyParts), SourceRevision: 1, PayloadHash: sha256Bytes(payload),
			SourceState: string(event.State), EventAt: event.EventAt, Payload: payload,
		})
	}
	result, err := store.CommitScan(ctx, usageledger.ScanCommit{
		SourceInstanceID: registration.SourceInstanceID, GenerationID: registration.GenerationID,
		FileID: "fixture", Cursor: json.RawMessage(`{"done":true}`), Events: events,
	})
	if err != nil || result.Accepted != count {
		t.Fatalf("prepare evidence outbox: result=%+v err=%v", result, err)
	}
	return store
}

func testCanaryInput(manifest Manifest, manifestSHA string) CanaryInput {
	input := CanaryInput{
		ManifestSHA: manifestSHA, WindowStart: manifest.WindowStart, WindowEnd: manifest.WindowStart.Add(72 * time.Hour),
		BaseCommit: manifest.BaseCommit, BaselineHash: manifest.BaselineHash, AllowlistHash: manifest.AllowlistHash,
		CanaryInventoryHash: manifest.CanaryInventoryHash,
	}
	for machine := 1; machine <= 3; machine++ {
		provider := "claude"
		model := "claude-sonnet-4-6"
		if machine == 2 {
			provider = "codex"
			model = "gpt-5.4"
		}
		for dayOffset := 0; dayOffset < 3; dayOffset++ {
			day := input.WindowStart.Add(time.Duration(dayOffset) * 24 * time.Hour)
			sample := CanarySample{
				MachineID: string(rune('a' + machine)), SourceID: "source-" + string(rune('a'+machine)),
				Provider: provider, Model: model, Day: day.Format("2006-01-02"),
				LocalTokens: 100_000, ServerTokens: 99_500,
			}
			input.Samples = append(input.Samples, sample)
			input.Coverage = append(input.Coverage, CanaryCoverage{
				MachineID: sample.MachineID, SourceID: sample.SourceID, Provider: provider, Model: model, Day: sample.Day,
				LocalClosedThrough: day.Add(24 * time.Hour), ServerClosedThrough: day.Add(24 * time.Hour),
			})
		}
	}
	input.Samples[0].LocalTokens = 0
	input.Samples[0].ServerTokens = 0
	for _, sample := range input.Samples {
		input.ExpectedInventory = append(input.ExpectedInventory, CanaryDimension{
			MachineID: sample.MachineID, SourceID: sample.SourceID, Provider: sample.Provider, Model: sample.Model, Day: sample.Day,
		})
	}
	inventorySHA, err := ExpectedInventorySHA256(input.WindowStart, input.WindowEnd, input.ExpectedInventory)
	if err != nil {
		panic(err)
	}
	input.ExpectedInventorySHA = inventorySHA
	return input
}

func testManifest() Manifest {
	baseline := "baseline"
	allowlist := "allowlist"
	return Manifest{
		SchemaVersion: ManifestSchemaVersion, Fixture: true, Seed: "test", CandidateCount: 10_000,
		MockOutboxAckCount: 100, ErrorThreshold: 0.01, BaseCommit: strings.Repeat("a", 40),
		WindowStart:        time.Date(2026, 7, 1, 0, 0, 0, 0, time.UTC),
		WindowEnd:          time.Date(2026, 7, 8, 0, 0, 0, 0, time.UTC),
		BaselineDescriptor: baseline, BaselineHash: testHash(baseline),
		AllowlistDescriptor: allowlist, AllowlistHash: testHash(allowlist),
		CanaryInventoryDescriptor: "independent source registry snapshot", CanaryInventoryHash: testHash("independent source registry snapshot"),
		ExpectedCorpusSHA: testHash("corpus"),
	}
}

func testHash(value string) string {
	digest := sha256.Sum256([]byte(value))
	return hex.EncodeToString(digest[:])
}
