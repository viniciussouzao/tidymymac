package commands

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"strings"
	"testing"
	"time"

	"github.com/viniciussouzao/tidymymac/internal/cleaner"
	"github.com/viniciussouzao/tidymymac/internal/config"
)

type mockCleanRunner struct {
	category           cleaner.Category
	name               string
	entries            []cleaner.FileEntry
	scanErr            error
	cleanErr           error
	cleanResult        *cleaner.CleanResult
	deletesWholeDomain bool

	// cleanedEntries records whatever was actually passed to Clean, so tests
	// can assert protected entries never reach it.
	cleanedEntries []cleaner.FileEntry
	// cleanCalled records whether Clean was invoked at all, so tests can
	// assert a whole-domain cleaner was skipped entirely rather than called
	// with a partial entry list.
	cleanCalled bool
}

func (m *mockCleanRunner) Category() cleaner.Category { return m.category }
func (m *mockCleanRunner) Name() string               { return m.name }
func (m *mockCleanRunner) Description() string        { return "mock cleaner" }
func (m *mockCleanRunner) RequiresSudo() bool         { return false }
func (m *mockCleanRunner) DeletesWholeDomain() bool   { return m.deletesWholeDomain }

func (m *mockCleanRunner) Scan(_ context.Context, _ func(cleaner.ScanProgress)) (*cleaner.ScanResult, error) {
	if m.scanErr != nil {
		return &cleaner.ScanResult{Category: m.category}, m.scanErr
	}

	total := int64(0)
	for _, entry := range m.entries {
		total += entry.Size
	}

	return &cleaner.ScanResult{
		Category:   m.category,
		Entries:    m.entries,
		TotalSize:  total,
		TotalFiles: len(m.entries),
	}, nil
}

func (m *mockCleanRunner) Clean(_ context.Context, entries []cleaner.FileEntry, dryRun bool, _ func(cleaner.CleanProgress)) (*cleaner.CleanResult, error) {
	m.cleanCalled = true
	m.cleanedEntries = entries
	if m.cleanErr != nil {
		return nil, m.cleanErr
	}

	if m.cleanResult != nil {
		return m.cleanResult, nil
	}

	var bytesFreed int64
	for _, entry := range entries {
		bytesFreed += entry.Size
	}

	return &cleaner.CleanResult{
		Category:     m.category,
		FilesDeleted: len(entries),
		BytesFreed:   bytesFreed,
		DryRun:       dryRun,
	}, nil
}

func newMockCleanRegistry(mocks ...*mockCleanRunner) *cleaner.Registry {
	r := cleaner.NewRegistry()
	for _, c := range mocks {
		r.Register(c)
	}
	return r
}

func TestRunClean_PreservesRegistryOrder(t *testing.T) {
	r := newMockCleanRegistry(
		&mockCleanRunner{category: "first"},
		&mockCleanRunner{category: "second"},
		&mockCleanRunner{category: "third"},
	)

	result, err := RunClean(t.Context(), r, nil, CleanerOptions{}, nil)
	if err != nil {
		t.Fatalf("RunClean() error: %v", err)
	}

	want := []cleaner.Category{"first", "second", "third"}
	if len(result.Categories) != len(want) {
		t.Fatalf("got %d categories, want %d", len(result.Categories), len(want))
	}

	for i, category := range want {
		if result.Categories[i].Category != category {
			t.Errorf("Categories[%d] = %q, want %q", i, result.Categories[i].Category, category)
		}
	}
}

func TestRunClean_AggregatesDeletedTotals(t *testing.T) {
	r := newMockCleanRegistry(
		&mockCleanRunner{
			category: "cat_a",
			entries:  []cleaner.FileEntry{{Path: "/tmp/a", Size: 1024}, {Path: "/tmp/b", Size: 512}},
		},
		&mockCleanRunner{
			category: "cat_b",
			entries:  []cleaner.FileEntry{{Path: "/tmp/c", Size: 2048}},
		},
	)

	result, err := RunClean(t.Context(), r, nil, CleanerOptions{}, nil)
	if err != nil {
		t.Fatalf("RunClean() error: %v", err)
	}

	if result.TotalFiles != 3 {
		t.Errorf("TotalFiles = %d, want 3", result.TotalFiles)
	}
	if result.TotalSize != 3584 {
		t.Errorf("TotalSize = %d, want 3584", result.TotalSize)
	}
	if result.TotalSizeHuman != "3.5 KB" {
		t.Errorf("TotalSizeHuman = %q, want %q", result.TotalSizeHuman, "3.5 KB")
	}
}

func TestRunClean_HasErrorsWhenScanFails(t *testing.T) {
	r := newMockCleanRegistry(
		&mockCleanRunner{category: "ok_cat", entries: []cleaner.FileEntry{{Path: "/tmp/a", Size: 100}}},
		&mockCleanRunner{category: "fail_cat", scanErr: errors.New("scan failed")},
	)

	result, err := RunClean(t.Context(), r, nil, CleanerOptions{}, nil)
	if err != nil {
		t.Fatalf("RunClean() should not return a top-level error, got: %v", err)
	}
	if !result.HasErrors {
		t.Fatal("HasErrors = false, want true")
	}

	var failed *CleanCategoryResult
	for i := range result.Categories {
		if result.Categories[i].Category == "fail_cat" {
			failed = &result.Categories[i]
			break
		}
	}
	if failed == nil {
		t.Fatal("failed category not present in results")
	}
	if failed.ErrMsg != "scan failed" {
		t.Errorf("ErrMsg = %q, want %q", failed.ErrMsg, "scan failed")
	}
}

func TestRunClean_HasErrorsWhenCleanFails(t *testing.T) {
	r := newMockCleanRegistry(
		&mockCleanRunner{category: "cat_a", cleanErr: errors.New("clean failed")},
	)

	result, err := RunClean(t.Context(), r, nil, CleanerOptions{}, nil)
	if err != nil {
		t.Fatalf("RunClean() should not return a top-level error, got: %v", err)
	}
	if !result.HasErrors {
		t.Fatal("HasErrors = false, want true")
	}
	if result.Categories[0].ErrMsg != "clean failed" {
		t.Errorf("ErrMsg = %q, want %q", result.Categories[0].ErrMsg, "clean failed")
	}
}

func TestRunClean_DetailedPopulatesFiles(t *testing.T) {
	entries := []cleaner.FileEntry{
		{Path: "/tmp/a", Size: 100, ModTime: time.Now()},
		{Path: "/tmp/b", Size: 200, ModTime: time.Now()},
	}
	r := newMockCleanRegistry(&mockCleanRunner{category: "cat_a", entries: entries})

	detailed, err := RunClean(t.Context(), r, nil, CleanerOptions{Detailed: true}, nil)
	if err != nil {
		t.Fatalf("RunClean(detailed) error: %v", err)
	}
	if len(detailed.Categories[0].Files) != 2 {
		t.Errorf("Files count = %d, want 2", len(detailed.Categories[0].Files))
	}

	summary, err := RunClean(t.Context(), r, nil, CleanerOptions{Detailed: false}, nil)
	if err != nil {
		t.Fatalf("RunClean(summary) error: %v", err)
	}
	if len(summary.Categories[0].Files) != 0 {
		t.Errorf("Files should be empty without Detailed, got %d entries", len(summary.Categories[0].Files))
	}
}

func TestRunClean_StripsProtectedEntriesBeforeClean(t *testing.T) {
	mock := &mockCleanRunner{
		category: "cat_a",
		entries: []cleaner.FileEntry{
			{Path: "/Users/vini/Secrets/file.txt", Size: 100},
			{Path: "/Users/vini/Downloads/file.txt", Size: 200},
		},
	}
	r := newMockCleanRegistry(mock)
	cfg, err := config.New([]string{"/Users/vini/Secrets"}, nil)
	if err != nil {
		t.Fatalf("config.New() error: %v", err)
	}

	result, err := RunClean(t.Context(), r, nil, CleanerOptions{Config: cfg}, nil)
	if err != nil {
		t.Fatalf("RunClean() error: %v", err)
	}

	if len(mock.cleanedEntries) != 1 || mock.cleanedEntries[0].Path != "/Users/vini/Downloads/file.txt" {
		t.Fatalf("protected entry reached Clean(): %+v", mock.cleanedEntries)
	}
	if result.TotalFiles != 1 || result.TotalSize != 200 {
		t.Errorf("TotalFiles/TotalSize = %d/%d, want 1/200", result.TotalFiles, result.TotalSize)
	}
}

func TestRunClean_DryRunAlsoStripsProtectedEntries(t *testing.T) {
	mock := &mockCleanRunner{
		category: "cat_a",
		entries: []cleaner.FileEntry{
			{Path: "/Users/vini/Secrets/file.txt", Size: 100},
		},
	}
	r := newMockCleanRegistry(mock)
	cfg, err := config.New([]string{"/Users/vini/Secrets"}, nil)
	if err != nil {
		t.Fatalf("config.New() error: %v", err)
	}

	_, err = RunClean(t.Context(), r, nil, CleanerOptions{Config: cfg, DryRun: true}, nil)
	if err != nil {
		t.Fatalf("RunClean() error: %v", err)
	}

	if len(mock.cleanedEntries) != 0 {
		t.Errorf("dry-run must also strip protected entries before Clean(), got %+v", mock.cleanedEntries)
	}
}

func TestRunClean_ReportsCorrectTotalsExcludingProtected(t *testing.T) {
	r := newMockCleanRegistry(&mockCleanRunner{
		category: "cat_a",
		entries: []cleaner.FileEntry{
			{Path: "/Users/vini/Secrets/a", Size: 100},
			{Path: "/Users/vini/Secrets/b", Size: 300},
			{Path: "/Users/vini/Downloads/c", Size: 50},
		},
	})
	cfg, err := config.New([]string{"/Users/vini/Secrets"}, nil)
	if err != nil {
		t.Fatalf("config.New() error: %v", err)
	}

	result, err := RunClean(t.Context(), r, nil, CleanerOptions{Detailed: true, Config: cfg}, nil)
	if err != nil {
		t.Fatalf("RunClean() error: %v", err)
	}

	if result.TotalFiles != 1 || result.TotalSize != 50 {
		t.Errorf("TotalFiles/TotalSize = %d/%d, want 1/50", result.TotalFiles, result.TotalSize)
	}
	if len(result.Categories[0].Files) != 1 {
		t.Errorf("detailed Files should also exclude protected entries, got %+v", result.Categories[0].Files)
	}
}

func TestRunClean_SkipsWholeDomainCleanerWhenAnyEntryProtected(t *testing.T) {
	mock := &mockCleanRunner{
		category:           "cat_a",
		deletesWholeDomain: true,
		entries: []cleaner.FileEntry{
			{Path: "/Users/vini/Secrets/file.txt", Size: 100},
			{Path: "/Users/vini/Downloads/file.txt", Size: 200},
		},
	}
	r := newMockCleanRegistry(mock)
	cfg, err := config.New([]string{"/Users/vini/Secrets"}, nil)
	if err != nil {
		t.Fatalf("config.New() error: %v", err)
	}

	result, err := RunClean(t.Context(), r, nil, CleanerOptions{Config: cfg}, nil)
	if err != nil {
		t.Fatalf("RunClean() error: %v", err)
	}

	if mock.cleanCalled {
		t.Fatal("a whole-domain cleaner must never be invoked when any of its entries are protected")
	}
	if !result.HasErrors {
		t.Fatal("HasErrors = false, want true (the skip must be visible to the caller)")
	}
	if result.Categories[0].ErrMsg == "" {
		t.Error("expected a message explaining why the category was skipped")
	}
}

func TestRunClean_WholeDomainCleanerRunsWhenNothingProtected(t *testing.T) {
	mock := &mockCleanRunner{
		category:           "cat_a",
		deletesWholeDomain: true,
		entries: []cleaner.FileEntry{
			{Path: "/Users/vini/Downloads/file.txt", Size: 200},
		},
	}
	r := newMockCleanRegistry(mock)
	cfg, err := config.New([]string{"/Users/vini/Secrets"}, nil)
	if err != nil {
		t.Fatalf("config.New() error: %v", err)
	}

	result, err := RunClean(t.Context(), r, nil, CleanerOptions{Config: cfg}, nil)
	if err != nil {
		t.Fatalf("RunClean() error: %v", err)
	}

	if !mock.cleanCalled {
		t.Fatal("a whole-domain cleaner with nothing protected in its category must still run")
	}
	if result.HasErrors {
		t.Errorf("HasErrors = true, want false: %+v", result.Categories[0])
	}
}

func TestRunClean_WholeDomainSkipAppliesInDryRunToo(t *testing.T) {
	mock := &mockCleanRunner{
		category:           "cat_a",
		deletesWholeDomain: true,
		entries: []cleaner.FileEntry{
			{Path: "/Users/vini/Secrets/file.txt", Size: 100},
		},
	}
	r := newMockCleanRegistry(mock)
	cfg, err := config.New([]string{"/Users/vini/Secrets"}, nil)
	if err != nil {
		t.Fatalf("config.New() error: %v", err)
	}

	_, err = RunClean(t.Context(), r, nil, CleanerOptions{Config: cfg, DryRun: true}, nil)
	if err != nil {
		t.Fatalf("RunClean() error: %v", err)
	}
	if mock.cleanCalled {
		t.Error("dry-run must also skip a whole-domain cleaner when something is protected, so the preview is honest")
	}
}

func TestRunClean_SkipsWholeDomainCleanerWhenScanFindsNothing(t *testing.T) {
	mock := &mockCleanRunner{
		category:           "cat_a",
		deletesWholeDomain: true,
		// entries deliberately nil: this is what buildCleanScanResult hands
		// back for a --from-file prepared scan that never mentions cat_a at
		// all, and what a stale/expired --from-file entry set revalidates
		// down to -- indistinguishable, at this point, from a category that
		// is genuinely already clean.
		entries: nil,
	}
	r := newMockCleanRegistry(mock)

	result, err := RunClean(t.Context(), r, nil, CleanerOptions{}, nil)
	if err != nil {
		t.Fatalf("RunClean() error: %v", err)
	}
	if mock.cleanCalled {
		t.Fatal("a whole-domain cleaner must never run against zero reviewed entries -- it shells out to a command that clears its entire domain regardless of what was passed in")
	}
	if result.HasErrors {
		t.Errorf("HasErrors = true, want false: %+v", result.Categories[0])
	}
	if result.Categories[0].DeletedFiles != 0 || result.Categories[0].DeletedSize != 0 {
		t.Errorf("Categories[0] = %+v, want a benign zero result", result.Categories[0])
	}
}

func TestRunClean_WholeDomainZeroEntriesSkipDoesNotApplyInDryRun(t *testing.T) {
	// Dry-run cleaners never shell out for real regardless of entries (see
	// e.g. HomebrewCleaner.Clean's dryRun branch), so there is nothing to
	// protect against here -- Clean still runs, purely to produce the
	// (harmless, zero) preview.
	mock := &mockCleanRunner{category: "cat_a", deletesWholeDomain: true, entries: nil}
	r := newMockCleanRegistry(mock)

	_, err := RunClean(t.Context(), r, nil, CleanerOptions{DryRun: true}, nil)
	if err != nil {
		t.Fatalf("RunClean() error: %v", err)
	}
	if !mock.cleanCalled {
		t.Error("dry-run should still call Clean with zero entries; only --execute needs the guard")
	}
}

func TestRunCleanWithPreparedScanResult_NeverRunsWholeDomainCleanerForACategoryTheScanFileOmits(t *testing.T) {
	// The scenario this must close: a --from-file scan that only covers
	// "other_cat" must never cause a registered whole-domain cleaner it
	// doesn't even mention to run at all -- buildCleanScanResult hands that
	// cleaner back an empty (not erroring) ScanResult, which previously let
	// it straight through to Clean().
	mock := &mockCleanRunner{category: "whole_domain_cat", deletesWholeDomain: true}
	other := &mockCleanRunner{category: "other_cat", entries: []cleaner.FileEntry{{Path: "/tmp/a", Size: 5}}}
	r := newMockCleanRegistry(mock, other)

	prepared := PreparedScanResult{
		Result: ScanResult{
			Categories: []ScanCategoryResult{
				{Category: "other_cat", TotalFiles: 1, Files: other.entries},
			},
		},
	}

	result, err := RunCleanWithPreparedScanResult(t.Context(), r, prepared, []string{"whole_domain_cat", "other_cat"}, CleanerOptions{}, nil)
	if err != nil {
		t.Fatalf("RunCleanWithPreparedScanResult() error: %v", err)
	}
	if mock.cleanCalled {
		t.Fatal("whole_domain_cat must never be cleaned when the prepared scan never mentions it")
	}
	if result.HasErrors {
		t.Errorf("HasErrors = true, want false: %+v", result.Categories)
	}
}

func TestRunClean_FailedCategoryExcludedFromTotals(t *testing.T) {
	r := newMockCleanRegistry(
		&mockCleanRunner{category: "ok_cat", entries: []cleaner.FileEntry{{Path: "/tmp/a", Size: 500}}},
		&mockCleanRunner{category: "fail_cat", cleanErr: errors.New("boom")},
	)

	result, err := RunClean(t.Context(), r, nil, CleanerOptions{}, nil)
	if err != nil {
		t.Fatalf("RunClean() should not return a top-level error, got: %v", err)
	}
	if result.TotalSize != 500 {
		t.Errorf("TotalSize = %d, want 500", result.TotalSize)
	}
	if result.TotalFiles != 1 {
		t.Errorf("TotalFiles = %d, want 1", result.TotalFiles)
	}
}

// TestRunClean_PartialErrorsAreStructuredAndSetHasErrors: a cleaner that
// deletes some entries and fails on others must report both -- the reclaimed
// counts stay in the totals, the failures are carried as path+reason, and
// the run as a whole is flagged so a partial failure never exits as success.
func TestRunClean_PartialErrorsAreStructuredAndSetHasErrors(t *testing.T) {
	r := newMockCleanRegistry(&mockCleanRunner{
		category: "cat_a",
		entries:  []cleaner.FileEntry{{Path: "/tmp/a", Size: 10}, {Path: "/tmp/b", Size: 20}},
		cleanResult: &cleaner.CleanResult{
			Category:     "cat_a",
			FilesDeleted: 1,
			BytesFreed:   10,
			Errors: []error{
				&fs.PathError{Op: "remove", Path: "/tmp/b", Err: errors.New("operation not permitted")},
				errors.New("something else went wrong"),
			},
		},
	})

	result, err := RunClean(t.Context(), r, nil, CleanerOptions{}, nil)
	if err != nil {
		t.Fatalf("RunClean() error: %v", err)
	}
	if !result.HasErrors {
		t.Fatal("HasErrors = false, want true for a partial failure")
	}
	if result.TotalFiles != 1 || result.TotalSize != 10 {
		t.Fatalf("totals = %d files / %d bytes, want the reclaimed 1 / 10 kept", result.TotalFiles, result.TotalSize)
	}

	cat := result.Categories[0]
	if cat.Err != nil || cat.ErrMsg != "" {
		t.Fatalf("a partial failure must not be reported as a fatal category error: %+v", cat)
	}
	if cat.PartialErrors != 2 || cat.PartialErrorsTruncated {
		t.Fatalf("PartialErrors/Truncated = %d/%t, want 2/false", cat.PartialErrors, cat.PartialErrorsTruncated)
	}
	want := []ItemError{
		{Path: "/tmp/b", Reason: "operation not permitted"},
		{Reason: "something else went wrong"},
	}
	if len(cat.PartialErrorDetails) != len(want) {
		t.Fatalf("PartialErrorDetails = %+v, want %+v", cat.PartialErrorDetails, want)
	}
	for i := range want {
		if cat.PartialErrorDetails[i] != want[i] {
			t.Fatalf("PartialErrorDetails[%d] = %+v, want %+v", i, cat.PartialErrorDetails[i], want[i])
		}
	}

	// The whole point: it must survive the trip through JSON, which is how
	// both --output json and the elevated helper's result carry it.
	data, err := json.Marshal(result)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	var decoded CleanResult
	if err := json.Unmarshal(data, &decoded); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	got := decoded.Categories[0]
	if got.PartialErrors != 2 || len(got.PartialErrorDetails) != 2 || got.PartialErrorDetails[0].Path != "/tmp/b" {
		t.Fatalf("partial errors did not survive JSON: %+v", got)
	}
}

func TestRunClean_PartialErrorDetailsAreBounded(t *testing.T) {
	errs := make([]error, MaxPartialErrorDetails+7)
	for i := range errs {
		errs[i] = &fs.PathError{Op: "remove", Path: fmt.Sprintf("/tmp/%d", i), Err: errors.New("busy")}
	}
	r := newMockCleanRegistry(&mockCleanRunner{
		category:    "cat_a",
		entries:     []cleaner.FileEntry{{Path: "/tmp/a", Size: 10}},
		cleanResult: &cleaner.CleanResult{Category: "cat_a", Errors: errs},
	})

	result, err := RunClean(t.Context(), r, nil, CleanerOptions{}, nil)
	if err != nil {
		t.Fatalf("RunClean() error: %v", err)
	}
	cat := result.Categories[0]
	if cat.PartialErrors != len(errs) {
		t.Fatalf("PartialErrors = %d, want the full count %d even when details are cut", cat.PartialErrors, len(errs))
	}
	if len(cat.PartialErrorDetails) != MaxPartialErrorDetails || !cat.PartialErrorsTruncated {
		t.Fatalf("details/truncated = %d/%t, want %d/true", len(cat.PartialErrorDetails), cat.PartialErrorsTruncated, MaxPartialErrorDetails)
	}
}

// TestRunClean_PropagatesSkippedResult pins the plumbing for a cleaner that
// refuses its whole batch (the app uninstaller declining to delete the files of
// a running application). Before this, Skipped/SkipReason were dropped here and
// the run was reported as zero deleted files with no error -- indistinguishable
// from a successful cleanup of an already-clean category.
func TestRunClean_PropagatesSkippedResult(t *testing.T) {
	const reason = "Slack is currently running; quit it before removing its files"

	r := newMockCleanRegistry(&mockCleanRunner{
		category: "app-uninstall",
		entries:  []cleaner.FileEntry{{Path: "/tmp/a", Size: 10}},
		cleanResult: &cleaner.CleanResult{
			Category:   "app-uninstall",
			Skipped:    true,
			SkipReason: reason,
		},
	})

	result, err := RunClean(t.Context(), r, nil, CleanerOptions{}, nil)
	if err != nil {
		t.Fatalf("RunClean() error: %v", err)
	}
	if len(result.Categories) != 1 {
		t.Fatalf("got %d categories, want 1", len(result.Categories))
	}

	cat := result.Categories[0]
	if !cat.Skipped {
		t.Error("Skipped = false, want true")
	}
	if cat.SkipReason != reason {
		t.Errorf("SkipReason = %q, want %q", cat.SkipReason, reason)
	}
	if cat.DeletedFiles != 0 || cat.DeletedSize != 0 {
		t.Errorf("deleted %d files / %d bytes, want nothing on a skipped category", cat.DeletedFiles, cat.DeletedSize)
	}
	// A skip is not an error: deciding what it means for the exit status is
	// the caller's job, not this layer's.
	if result.HasErrors {
		t.Error("HasErrors = true, want false: a skip is not a failure here")
	}

	var buf bytes.Buffer
	if err := WriteCleanOutput(&buf, CleanOutput{Result: result}, "json"); err != nil {
		t.Fatalf("WriteCleanOutput() error: %v", err)
	}

	var wrapper struct {
		Result CleanResult `json:"result"`
	}
	if err := json.Unmarshal(buf.Bytes(), &wrapper); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	decoded := wrapper.Result
	if len(decoded.Categories) != 1 || !decoded.Categories[0].Skipped || decoded.Categories[0].SkipReason != reason {
		t.Fatalf("skip did not survive JSON: %s", buf.String())
	}
}

// TestRunClean_UnskippedCategoryOmitsSkipFields keeps the JSON contract quiet
// for the ordinary case: no skipped/skip_reason keys at all.
func TestRunClean_UnskippedCategoryOmitsSkipFields(t *testing.T) {
	r := newMockCleanRegistry(&mockCleanRunner{
		category: "cat_a",
		entries:  []cleaner.FileEntry{{Path: "/tmp/a", Size: 10}},
	})

	result, err := RunClean(t.Context(), r, nil, CleanerOptions{}, nil)
	if err != nil {
		t.Fatalf("RunClean() error: %v", err)
	}
	if result.Categories[0].Skipped || result.Categories[0].SkipReason != "" {
		t.Fatalf("unexpected skip on a normal category: %+v", result.Categories[0])
	}

	var buf bytes.Buffer
	if err := WriteCleanOutput(&buf, CleanOutput{Result: result}, "json"); err != nil {
		t.Fatalf("WriteCleanOutput() error: %v", err)
	}
	if strings.Contains(buf.String(), "skip") {
		t.Errorf("JSON mentions a skip for a normal category: %s", buf.String())
	}
}

// explainingCleanRunner is a mockCleanRunner whose entries carry per-item
// verdicts, like App Orphans.
type explainingCleanRunner struct {
	mockCleanRunner
	verdicts map[string]cleaner.Confidence
	scans    int
}

func (m *explainingCleanRunner) Scan(ctx context.Context, progress func(cleaner.ScanProgress)) (*cleaner.ScanResult, error) {
	m.scans++
	return m.mockCleanRunner.Scan(ctx, progress)
}

func (m *explainingCleanRunner) ExplainCandidate(entry cleaner.FileEntry) (cleaner.Confidence, bool) {
	conf, ok := m.verdicts[entry.Path]
	return conf, ok
}

// TestRunClean_KeepsEntriesThatNeedReview: a non-interactive clean has
// nobody to review an entry rated below Safe, so only Safe entries reach
// Clean; the rest are counted as held, not treated as errors.
func TestRunClean_KeepsEntriesThatNeedReview(t *testing.T) {
	m := &explainingCleanRunner{
		mockCleanRunner: mockCleanRunner{
			category: "cat_a",
			entries: []cleaner.FileEntry{
				{Path: "/tmp/safe", Size: 10},
				{Path: "/tmp/review", Size: 20},
				{Path: "/tmp/unexplained", Size: 30},
			},
		},
		verdicts: map[string]cleaner.Confidence{
			"/tmp/safe":   {Band: cleaner.ConfidenceSafe},
			"/tmp/review": {Band: cleaner.ConfidenceReview},
		},
	}
	r := cleaner.NewRegistry()
	r.Register(m)

	result, err := RunClean(t.Context(), r, nil, CleanerOptions{DryRun: true}, nil)
	if err != nil {
		t.Fatalf("RunClean() error: %v", err)
	}
	if len(m.cleanedEntries) != 1 || m.cleanedEntries[0].Path != "/tmp/safe" {
		t.Fatalf("Clean got %+v, want only the Safe entry", m.cleanedEntries)
	}
	if got := result.Categories[0].HeldForReview; got != 2 {
		t.Errorf("HeldForReview = %d, want 2", got)
	}
	if result.HasErrors {
		t.Error("HasErrors = true; entries held for review are not errors")
	}
}

// TestKeepSafeEntries_RescansForAScanFile: entries from a scan file have no
// verdict until the cleaner scans again.
func TestKeepSafeEntries_RescansForAScanFile(t *testing.T) {
	m := &explainingCleanRunner{
		mockCleanRunner: mockCleanRunner{category: "cat_a"},
		verdicts:        map[string]cleaner.Confidence{"/tmp/safe": {Band: cleaner.ConfidenceSafe}},
	}
	scan := &cleaner.ScanResult{Entries: []cleaner.FileEntry{{Path: "/tmp/safe", Size: 5}, {Path: "/tmp/gone", Size: 7}}}

	narrowed, held := keepSafeEntries(t.Context(), m, m, scan, true)
	if m.scans != 1 {
		t.Errorf("scans = %d, want 1", m.scans)
	}
	if held != 1 || len(narrowed.Entries) != 1 || narrowed.TotalSize != 5 || narrowed.TotalFiles != 1 {
		t.Errorf("narrowed = %+v, held = %d", narrowed, held)
	}

	m.scanErr = errors.New("boom")
	narrowed, held = keepSafeEntries(t.Context(), m, m, scan, true)
	if held != 2 || len(narrowed.Entries) != 0 {
		t.Errorf("after a failed rescan: narrowed = %+v, held = %d; want everything kept", narrowed, held)
	}
}
