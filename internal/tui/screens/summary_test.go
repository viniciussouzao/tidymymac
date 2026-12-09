package screens

import (
	"errors"
	"io/fs"
	"strings"
	"testing"

	"github.com/charmbracelet/x/ansi"

	"github.com/viniciussouzao/tidymymac/internal/cleaner"
)

func TestNewSummaryShowsOneCelebrationForSuccessfulCleanup(t *testing.T) {
	summary := NewSummary([]*cleaner.CleanResult{
		{Category: cleaner.CategoryTemp, BytesFreed: 50 << 20, FilesDeleted: 2},
		{Category: cleaner.CategoryDocker, BytesFreed: 2 << 30, FilesDeleted: 1},
	}, false, nil)

	if summary.Celebration == "" {
		t.Fatal("Celebration is empty after reclaiming space")
	}
	if !strings.Contains(summary.Celebration, cleaner.CategoryDocker.DisplayName()) {
		t.Errorf("Celebration = %q, want it to use the largest successful category", summary.Celebration)
	}

	view := summary.View()
	if got := strings.Count(view, summary.Celebration); got != 1 {
		t.Errorf("summary renders celebration %d times, want 1\n%s", got, view)
	}
	if strings.Index(view, summary.Celebration) < strings.Index(view, "Total") {
		t.Errorf("celebration must appear below the total\n%s", view)
	}
}

func TestNewSummaryOmitsCelebrationForDryRunZeroSpaceAndFailures(t *testing.T) {
	tests := []struct {
		name    string
		results []*cleaner.CleanResult
		dryRun  bool
	}{
		{
			name:    "dry run",
			results: []*cleaner.CleanResult{{Category: cleaner.CategoryTemp, BytesFreed: 50 << 20}},
			dryRun:  true,
		},
		{
			name:    "zero bytes",
			results: []*cleaner.CleanResult{{Category: cleaner.CategoryTemp}},
		},
		{
			name:    "all failed",
			results: []*cleaner.CleanResult{{Category: cleaner.CategoryDocker, BytesFreed: 2 << 30, Errors: []error{errors.New("clean failed")}}},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			summary := NewSummary(tt.results, tt.dryRun, nil)
			if summary.Celebration != "" {
				t.Errorf("Celebration = %q, want empty", summary.Celebration)
			}
		})
	}
}

func TestNewSummaryCelebratesOnlySuccessfulCategoriesInPartialCleanup(t *testing.T) {
	summary := NewSummary([]*cleaner.CleanResult{
		{Category: cleaner.CategoryDocker, BytesFreed: 8 << 30, Errors: []error{errors.New("permission denied")}},
		{Category: cleaner.CategoryLogs, BytesFreed: 200 << 20},
	}, false, nil)

	if !strings.Contains(summary.Celebration, cleaner.CategoryLogs.DisplayName()) {
		t.Errorf("Celebration = %q, want successful category %q", summary.Celebration, cleaner.CategoryLogs.DisplayName())
	}
	if strings.Contains(summary.Celebration, cleaner.CategoryDocker.DisplayName()) {
		t.Errorf("Celebration = %q, must not use failed category", summary.Celebration)
	}
}

func TestSummaryShowErrorsExpandsPerItemDetail(t *testing.T) {
	summary := NewSummary([]*cleaner.CleanResult{
		{
			Category: cleaner.CategoryDocker,
			Errors: []error{
				errors.New("/private/tmp/locked: operation not permitted"),
				errors.New("/private/tmp/gone: no such file or directory"),
			},
		},
	}, false, nil)

	collapsed := summary.View()
	if !strings.Contains(collapsed, "(2 errors)") {
		t.Errorf("collapsed view = %q, want the (N errors) summary", collapsed)
	}
	if strings.Contains(collapsed, "operation not permitted") {
		t.Errorf("collapsed view must not leak per-item detail:\n%s", collapsed)
	}
	if !strings.Contains(collapsed, "e to show error details") {
		t.Errorf("collapsed view is missing the toggle hint:\n%s", collapsed)
	}

	summary.ToggleShowErrors()
	if !summary.ShowErrors {
		t.Fatal("ToggleShowErrors did not set ShowErrors")
	}

	expanded := summary.View()
	if !strings.Contains(expanded, "operation not permitted") || !strings.Contains(expanded, "no such file or directory") {
		t.Errorf("expanded view is missing per-item detail:\n%s", expanded)
	}
	if !strings.Contains(expanded, "e to hide error details") {
		t.Errorf("expanded view is missing the toggle-off hint:\n%s", expanded)
	}

	summary.ToggleShowErrors()
	if summary.ShowErrors {
		t.Fatal("ToggleShowErrors did not clear ShowErrors on a second call")
	}
}

func TestSummaryShowErrorsWrapsLongPathsAndKeepsCauseVisible(t *testing.T) {
	longPath := "/var/folders/example/AppTranslocation/Caffeine.app/Contents/Frameworks/Sparkle.framework/Versions/B/Resources/very/deep/file"
	summary := NewSummary([]*cleaner.CleanResult{
		{
			Category: cleaner.CategoryApplicationCaches,
			Errors:   []error{&fs.PathError{Op: "remove", Path: longPath, Err: errors.New("operation not permitted")}},
		},
	}, false, nil)
	summary.SetSize(54, 30)

	collapsed := summary.View()
	if !strings.Contains(collapsed, "(1 error)") {
		t.Errorf("collapsed view = %q, want the singular error summary", collapsed)
	}
	if strings.Contains(collapsed, longPath) {
		t.Errorf("collapsed view must not append a long error to the category row:\n%s", collapsed)
	}

	summary.ToggleShowErrors()
	expanded := summary.View()
	var detail strings.Builder
	var detailLines int
	for _, line := range strings.Split(expanded, "\n") {
		plain := ansi.Strip(line)
		if !strings.HasPrefix(plain, "        ") || strings.TrimSpace(plain) == "" {
			continue
		}
		detailLines++
		detail.WriteString(strings.TrimSpace(plain))
		if width := ansi.StringWidth(line); width > summary.Width {
			t.Errorf("rendered line width = %d, terminal width = %d: %q", width, summary.Width, line)
		}
	}
	if !strings.Contains(detail.String(), "operation not permitted") {
		t.Errorf("expanded view clipped the error cause:\n%s", expanded)
	}
	if detailLines != 1 {
		t.Errorf("path error rendered across %d detail lines, want one compact line:\n%s", detailLines, expanded)
	}
}

func TestSummaryShowErrorsSanitizesControlCharacters(t *testing.T) {
	summary := NewSummary([]*cleaner.CleanResult{{
		Category: cleaner.CategoryApplicationCaches,
		Errors:   []error{errors.New("/tmp/unsafe\x1b[31m: denied\nnext")},
	}}, false, nil)
	summary.ToggleShowErrors()

	view := summary.View()
	if strings.Contains(view, "unsafe\x1b[31m") || strings.Contains(view, "denied\nnext") {
		t.Errorf("expanded error contains unsanitized control characters: %q", view)
	}
	if !strings.Contains(view, `unsafe\e[31m: denied\nnext`) {
		t.Errorf("expanded error does not contain the sanitized detail: %q", view)
	}
}

// TestSummaryShowErrorsKeepsWrappedMessageForPermissionFixError guards
// against the bug a real uninstall run hit: cleaner.PermissionFixError wraps
// a *fs.PathError (so a permission-denied removal it describes can still be
// found by errors.As), but errorDetail's compact "path: reason" rendering
// must not kick in for it -- that would throw away the actionable message
// ("run `sudo rm -rf ...`") and print the bare "permission denied" the
// wrapped PathError carries instead.
func TestSummaryShowErrorsKeepsWrappedMessageForPermissionFixError(t *testing.T) {
	fixErr := &cleaner.PermissionFixError{
		Path:    "/Applications/Foo.app",
		Command: "sudo rm -rf '/Applications/Foo.app'",
		Err:     &fs.PathError{Op: "unlinkat", Path: "/Applications/Foo.app/Contents/_CodeSignature/CodeResources", Err: errors.New("permission denied")},
	}
	summary := NewSummary([]*cleaner.CleanResult{
		{Category: cleaner.CategoryAppUninstall, Errors: []error{fixErr}},
	}, false, nil)
	summary.ToggleShowErrors()

	expanded := summary.View()
	if !strings.Contains(expanded, "elevated permissions") {
		t.Errorf("expanded view dropped the actionable message:\n%s", expanded)
	}
	if !strings.Contains(expanded, "sudo rm -rf") {
		t.Errorf("expanded view dropped the fix command:\n%s", expanded)
	}
}

// TestSummaryPendingCommandsDedupesAndRendersHint covers the "s to save fix
// script" affordance: PendingCommands collects the Command from every
// PermissionFixError across all categories, in order, without duplicates,
// and the hint/help text only appear when there is at least one.
func TestSummaryPendingCommandsDedupesAndRendersHint(t *testing.T) {
	dup := &cleaner.PermissionFixError{Path: "/Applications/Foo.app", Command: "sudo rm -rf '/Applications/Foo.app'", Err: fs.ErrPermission}
	other := &cleaner.PermissionFixError{Path: "/Applications/Bar.app", Command: "sudo rm -rf '/Applications/Bar.app'", Err: fs.ErrPermission}

	summary := NewSummary([]*cleaner.CleanResult{
		{Category: cleaner.CategoryAppUninstall, Errors: []error{dup, dup, other}},
	}, false, nil)

	got := summary.PendingCommands()
	want := []string{dup.Command, other.Command}
	if len(got) != len(want) {
		t.Fatalf("PendingCommands() = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("PendingCommands()[%d] = %q, want %q", i, got[i], want[i])
		}
	}

	view := summary.View()
	if !strings.Contains(view, "s to save a fix script") {
		t.Errorf("view is missing the save-script hint:\n%s", view)
	}
	if !strings.Contains(view, "s to save fix script") {
		t.Errorf("help line is missing the save-script key hint:\n%s", view)
	}

	summary.SavedScriptPath = "/tmp/tidymymac-fix-20260921-000000.sh"
	saved := summary.View()
	if !strings.Contains(saved, summary.SavedScriptPath) {
		t.Errorf("view does not confirm the saved script path:\n%s", saved)
	}
}

func TestSummaryPendingCommandsEmptyWithoutFixErrors(t *testing.T) {
	summary := NewSummary([]*cleaner.CleanResult{
		{Category: cleaner.CategoryDocker, Errors: []error{errors.New("boom")}},
	}, false, nil)

	if got := summary.PendingCommands(); len(got) != 0 {
		t.Errorf("PendingCommands() = %v, want none", got)
	}
	if view := summary.View(); strings.Contains(view, "fix script") {
		t.Errorf("view must not mention the fix script without a PermissionFixError:\n%s", view)
	}
}

func TestSummaryNoErrorsOmitsToggleHint(t *testing.T) {
	summary := NewSummary([]*cleaner.CleanResult{
		{Category: cleaner.CategoryTemp, BytesFreed: 10, FilesDeleted: 1},
	}, false, nil)

	view := summary.View()
	if strings.Contains(view, "show error details") || strings.Contains(view, "hide error details") {
		t.Errorf("view must not offer an error toggle when nothing failed:\n%s", view)
	}
}

func TestNewSummaryIgnoresNilResults(t *testing.T) {
	summary := NewSummary([]*cleaner.CleanResult{
		nil,
		{Category: cleaner.CategoryLogs, BytesFreed: 200 << 20, FilesDeleted: 3},
	}, false, nil)

	if summary.TotalFreed != 200<<20 || summary.TotalFiles != 3 {
		t.Errorf("totals = %d bytes / %d files, want only the non-nil result", summary.TotalFreed, summary.TotalFiles)
	}
	if !strings.Contains(summary.Celebration, cleaner.CategoryLogs.DisplayName()) {
		t.Errorf("Celebration = %q, want it to use the non-nil category", summary.Celebration)
	}
}

func TestSummary_RendersExcludedAndProtectedBreakdown(t *testing.T) {
	summary := NewSummary([]*cleaner.CleanResult{
		{Category: cleaner.CategoryDownloads, BytesFreed: 10, FilesDeleted: 1},
	}, false, map[cleaner.Category]ReviewBreakdown{
		cleaner.CategoryDownloads: {ExcludedByUser: 2, Protected: 1},
	})

	view := summary.View()
	if !strings.Contains(view, "(2 not selected, 1 protected)") {
		t.Errorf("View() missing the excluded/protected breakdown:\n%s", view)
	}
}

func TestSummary_OmitsBreakdownSuffixWhenZero(t *testing.T) {
	summary := NewSummary([]*cleaner.CleanResult{
		{Category: cleaner.CategoryDownloads, BytesFreed: 10, FilesDeleted: 1},
	}, false, map[cleaner.Category]ReviewBreakdown{
		cleaner.CategoryDownloads: {},
	})

	view := summary.View()
	if strings.Contains(view, "excluded") || strings.Contains(view, "protected") {
		t.Errorf("View() must not render a breakdown suffix when both counts are zero:\n%s", view)
	}
}

func TestSummary_SkippedRenderingUnaffectedByBreakdown(t *testing.T) {
	summary := NewSummary([]*cleaner.CleanResult{
		{Category: cleaner.CategoryTimeMachineSnapshots, Skipped: true, SkipReason: "requires sudo; skipped"},
	}, false, map[cleaner.Category]ReviewBreakdown{
		cleaner.CategoryTimeMachineSnapshots: {ExcludedByUser: 1},
	})

	view := summary.View()
	if !strings.Contains(view, "requires sudo; skipped") {
		t.Errorf("View() missing the existing Skipped rendering:\n%s", view)
	}
	if strings.Contains(view, "excluded") {
		t.Errorf("Skipped category must not also render the excluded breakdown suffix:\n%s", view)
	}
}

// A bundle the app could not remove keeps its leftovers on purpose: those are
// counted as kept rather than as errors, and the fix script removes them only
// after the bundle's own command.
func TestSummarySeparatesKeptItemsAndOrdersFollowUps(t *testing.T) {
	keptFirst := &cleaner.PreservedError{Path: "/L/Containers/a", Command: "rm -rf '/L/Containers/a'", Err: errors.New("preserving /L/Containers/a: kept")}
	shared := &cleaner.PreservedError{Path: "/L/Group Containers/g", Err: errors.New("refusing to remove /L/Group Containers/g: it is shared with other applications")}
	bundle := &cleaner.PermissionFixError{Path: "/Applications/Foo.app", Command: "sudo rm -rf '/Applications/Foo.app'", Err: fs.ErrPermission}
	keptLater := &cleaner.PreservedError{Path: "/L/Containers/b", Command: "rm -rf '/L/Containers/b'", Err: errors.New("preserving /L/Containers/b: kept")}

	summary := NewSummary([]*cleaner.CleanResult{
		{Category: cleaner.CategoryAppUninstall, Errors: []error{keptFirst, bundle, shared, keptLater}},
	}, false, nil)

	if summary.ErrorCount != 1 || summary.KeptCount != 3 {
		t.Errorf("ErrorCount = %d, KeptCount = %d, want 1 and 3", summary.ErrorCount, summary.KeptCount)
	}

	got := summary.PendingCommands()
	want := []string{bundle.Command, keptFirst.Command, keptLater.Command}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Errorf("PendingCommands() = %q, want %q (bundle first)", got, want)
	}

	view := ansi.Strip(summary.View())
	for _, s := range []string{"(1 error, 3 kept)", "1 error occurred", "3 selected items kept on purpose", "1 item needs manual removal", "also removes the 2 items kept"} {
		if !strings.Contains(view, s) {
			t.Errorf("view is missing %q:\n%s", s, view)
		}
	}
	if strings.Contains(view, "4 errors") {
		t.Errorf("kept items must not be counted as errors:\n%s", view)
	}
}

// Without a bundle command to run first, a follow-up would wipe the data of
// an app that stays installed, so none is offered.
func TestSummaryPendingCommandsNeverFollowUpsAlone(t *testing.T) {
	kept := &cleaner.PreservedError{Path: "/L/Containers/a", Command: "rm -rf '/L/Containers/a'", Err: errors.New("preserving")}
	summary := NewSummary([]*cleaner.CleanResult{
		{Category: cleaner.CategoryAppUninstall, Errors: []error{kept}},
	}, false, nil)

	if got := summary.PendingCommands(); len(got) != 0 {
		t.Errorf("PendingCommands() = %v, want none", got)
	}
	if view := summary.View(); strings.Contains(view, "fix script") {
		t.Errorf("view must not offer a fix script:\n%s", view)
	}
}
