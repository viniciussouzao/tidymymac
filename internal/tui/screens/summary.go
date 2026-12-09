package screens

import (
	"errors"
	"fmt"
	"io/fs"
	"sort"
	"strings"
	"time"

	"github.com/charmbracelet/x/ansi"

	"github.com/viniciussouzao/tidymymac/internal/celebration"
	"github.com/viniciussouzao/tidymymac/internal/cleaner"
	"github.com/viniciussouzao/tidymymac/internal/tui/styles"
	"github.com/viniciussouzao/tidymymac/pkg/utils"
)

// SummaryModel is the final screen showing cleanup results.
type SummaryModel struct {
	Results    []*cleaner.CleanResult
	TotalFreed int64
	TotalFiles int
	TotalTime  time.Duration
	ErrorCount int
	// KeptCount counts the selected items the cleaner deliberately kept
	// (cleaner.PreservedError) -- reported, but not as failures.
	KeptCount   int
	DryRun      bool
	Celebration string
	Width       int
	Height      int
	// ShowErrors expands every category's collapsed error summary into the
	// full per-item list (path: reason) already carried on CleanResult.Errors
	// -- toggled by the user, never computed here.
	ShowErrors bool

	// Breakdown carries, per category, how many entries were Protected or
	// excluded by the user on the review screen before this run's plan was
	// even built -- see ReviewBreakdown and App.reviewBreakdown. A category
	// with a zero-value (or absent) entry shows no suffix; the existing
	// Skipped/SkipReason rendering (the sudo-skip "not selected" case)
	// already covers the rest of the card's "separa itens limpos, excluídos
	// pelo usuário, protegidos e não selecionados" requirement on its own.
	Breakdown map[cleaner.Category]ReviewBreakdown

	// SavedScriptPath and SaveScriptErr report the outcome of the last "save
	// fix script" key press (App wires this up when PendingCommands() is
	// non-empty). Both stay empty until the user asks; this screen never
	// writes to disk on its own.
	SavedScriptPath string
	SaveScriptErr   error

	// ExecuteHint, when set, replaces the default dry-run footer's
	// "tidymymac execute" advice -- the Smart Uninstall flow is re-run with
	// --execute instead.
	ExecuteHint string
}

// NewSummary creates a summary from clean results.
func NewSummary(results []*cleaner.CleanResult, dryRun bool, breakdown map[cleaner.Category]ReviewBreakdown) SummaryModel {
	m := SummaryModel{
		Results:   results,
		DryRun:    dryRun,
		Breakdown: breakdown,
	}

	for _, r := range results {
		if r == nil {
			continue
		}
		if r.Skipped {
			continue
		}
		m.TotalFreed += r.BytesFreed
		m.TotalFiles += r.FilesDeleted
		m.TotalTime += r.Duration
		failed, kept := splitErrors(r.Errors)
		m.ErrorCount += failed
		m.KeptCount += kept
	}

	if !dryRun {
		m.Celebration = celebration.Message(celebrationResults(results))
	}

	return m
}

func celebrationResults(results []*cleaner.CleanResult) []celebration.Result {
	converted := make([]celebration.Result, 0, len(results))
	for _, result := range results {
		if result == nil || result.Skipped {
			continue
		}
		converted = append(converted, celebration.Result{
			Category:   result.Category,
			BytesFreed: result.BytesFreed,
			Failed:     hasFailure(result.Errors),
		})
	}
	return converted
}

// SetSize updates dimensions.
func (m *SummaryModel) SetSize(w, h int) {
	m.Width = w
	m.Height = h
}

// ToggleShowErrors expands or collapses each category's error detail list.
func (m *SummaryModel) ToggleShowErrors() {
	m.ShowErrors = !m.ShowErrors
}

// PendingCommands collects the shell commands that finish what this run
// could not do itself, in the order a script must run them: first every
// cleaner.PermissionFixError command (a root-owned .app bundle AppUninstaller
// declined to elevate for -- see its doc comment), then the follow-up command
// of every cleaner.PreservedError kept because of it. The follow-ups remove
// support files, which is only an uninstall once the bundle is gone, so they
// are never returned without at least one bundle command ahead of them; the
// generated script stops at the first failure. Duplicates are dropped, so a
// re-run that hits the same stuck bundle twice does not double the script.
func (m SummaryModel) PendingCommands() []string {
	fixes, followUps := m.pendingCommandGroups()
	commands := make([]string, 0, len(fixes)+len(followUps))
	commands = append(commands, fixes...)
	return append(commands, followUps...)
}

// pendingCommandGroups returns PendingCommands split into its two parts:
// the elevated bundle removals, and the kept items' follow-ups (always empty
// when there is no bundle removal to run first).
func (m SummaryModel) pendingCommandGroups() (fixes, followUps []string) {
	seen := make(map[string]bool)
	for _, r := range m.Results {
		if r == nil {
			continue
		}
		for _, err := range r.Errors {
			var fixErr *cleaner.PermissionFixError
			if errors.As(err, &fixErr) {
				if fixErr.Command != "" && !seen[fixErr.Command] {
					seen[fixErr.Command] = true
					fixes = append(fixes, fixErr.Command)
				}
				continue
			}
			var kept *cleaner.PreservedError
			if errors.As(err, &kept) && kept.Command != "" && !seen[kept.Command] {
				seen[kept.Command] = true
				followUps = append(followUps, kept.Command)
			}
		}
	}
	if len(fixes) == 0 {
		return nil, nil
	}
	return fixes, followUps
}

// isKept reports whether err is a deliberate keep rather than a failure.
func isKept(err error) bool {
	var kept *cleaner.PreservedError
	return errors.As(err, &kept)
}

// hasFailure reports whether errs holds at least one real failure.
func hasFailure(errs []error) bool {
	failed, _ := splitErrors(errs)
	return failed > 0
}

// splitErrors counts a result's real failures and its deliberately kept items.
func splitErrors(errs []error) (failed, kept int) {
	for _, err := range errs {
		if isKept(err) {
			kept++
		} else {
			failed++
		}
	}
	return failed, kept
}

// View renders the summary screen.
func (m SummaryModel) View() string {
	var b strings.Builder

	if m.DryRun {
		b.WriteString(styles.SuccessTitle.Render("Dry Run Complete!"))
	} else {
		b.WriteString(styles.SuccessTitle.Render("Cleanup Complete!"))
	}
	b.WriteString("\n\n")

	// Table header.
	header := fmt.Sprintf("  %-22s %12s %10s", "Category", "Space", "Files")
	b.WriteString(styles.Dim.Render(header))
	b.WriteString("\n")
	b.WriteString(styles.Dim.Render("  " + strings.Repeat("─", 46)))
	b.WriteString("\n")

	for _, r := range m.Results {
		if r.Skipped {
			reason := r.SkipReason
			if reason == "" {
				reason = "skipped"
			}
			line := fmt.Sprintf("  %-22s %12s %10s",
				r.Category.DisplayName(),
				"—",
				"—",
			)
			b.WriteString(styles.Dim.Render(line))
			b.WriteString(styles.Warning.Render(" (" + reason + ")"))
			b.WriteString("\n")
			continue
		}
		line := fmt.Sprintf("  %-22s %12s %10d",
			r.Category.DisplayName(),
			utils.FormatBytes(r.BytesFreed),
			r.FilesDeleted,
		)
		b.WriteString(styles.Plain.Render(line))

		if bd, ok := m.Breakdown[r.Category]; ok && (bd.ExcludedByUser > 0 || bd.Protected > 0) {
			var parts []string
			if bd.ExcludedByUser > 0 {
				parts = append(parts, fmt.Sprintf("%d not selected", bd.ExcludedByUser))
			}
			if bd.Protected > 0 {
				parts = append(parts, fmt.Sprintf("%d protected", bd.Protected))
			}
			b.WriteString(styles.Dim.Render(" (" + strings.Join(parts, ", ") + ")"))
		}

		if failed, kept := splitErrors(r.Errors); !m.ShowErrors && (failed > 0 || kept > 0) {
			var parts []string
			if failed > 0 {
				parts = append(parts, fmt.Sprintf("%d error%s", failed, pluralSuffix(failed, "", "s")))
			}
			if kept > 0 {
				parts = append(parts, fmt.Sprintf("%d kept", kept))
			}
			style := styles.Warning
			if failed > 0 {
				style = styles.Error
			}
			b.WriteString(style.Render(" (" + strings.Join(parts, ", ") + ")"))
		}
		b.WriteString("\n")

		if m.ShowErrors {
			for _, e := range r.Errors {
				b.WriteString(m.errorDetail(e))
				b.WriteString("\n")
			}
		}
	}

	// A category the user deselected down to zero entries never reaches
	// Clean at all -- App.SelectedResults drops it from the plan before
	// cleaning starts, so it has no CleanResult and would otherwise vanish
	// from this screen entirely, silently. Breakdown still knows about it
	// (captured before that filtering ran), so render it explicitly rather
	// than let "I deselected everything in a category" look identical to
	// "this category was never scanned".
	rendered := make(map[cleaner.Category]bool, len(m.Results))
	for _, r := range m.Results {
		if r != nil {
			rendered[r.Category] = true
		}
	}
	var nothingSelected []cleaner.Category
	for cat, bd := range m.Breakdown {
		if rendered[cat] || bd.ExcludedByUser == 0 {
			continue
		}
		nothingSelected = append(nothingSelected, cat)
	}
	sort.Slice(nothingSelected, func(i, j int) bool { return nothingSelected[i] < nothingSelected[j] })
	for _, cat := range nothingSelected {
		line := fmt.Sprintf("  %-22s %12s %10s", cat.DisplayName(), "—", "—")
		b.WriteString(styles.Dim.Render(line))
		b.WriteString(styles.Warning.Render(" (nothing selected)"))
		b.WriteString("\n")
	}

	b.WriteString(styles.Dim.Render("  " + strings.Repeat("─", 46)))
	b.WriteString("\n")

	totalLine := fmt.Sprintf("  %-22s %12s %10d", "Total", utils.FormatBytes(m.TotalFreed), m.TotalFiles)
	b.WriteString(styles.Success.Render(totalLine))
	b.WriteString("\n\n")
	if m.Celebration != "" {
		b.WriteString(styles.Success.Render("  " + m.Celebration))
		b.WriteString("\n\n")
	}

	b.WriteString(styles.Dim.Render(fmt.Sprintf("  Time elapsed: %s", m.TotalTime.Round(time.Millisecond))))
	b.WriteString("\n")

	if m.ErrorCount > 0 {
		b.WriteString(styles.Warning.Render(fmt.Sprintf("  %d error%s occurred (permission denied, etc.)", m.ErrorCount, pluralSuffix(m.ErrorCount, "", "s"))))
		b.WriteString("\n")
	}
	if m.KeptCount > 0 {
		b.WriteString(styles.Warning.Render(fmt.Sprintf("  %d selected item%s kept on purpose (see details)", m.KeptCount, pluralSuffix(m.KeptCount, "", "s"))))
		b.WriteString("\n")
	}

	if m.DryRun {
		b.WriteString("\n")
		hint := m.ExecuteHint
		if hint == "" {
			hint = "Run 'tidymymac execute' to actually delete these files."
		}
		b.WriteString(styles.Warning.Render("  " + hint))
		b.WriteString("\n")
	}

	fixes, followUps := m.pendingCommandGroups()
	if len(fixes) > 0 {
		b.WriteString("\n")
		noun := "item needs"
		if len(fixes) > 1 {
			noun = "items need"
		}
		line := fmt.Sprintf("  %d %s manual removal (permission denied) -- press s to save a fix script", len(fixes), noun)
		if len(followUps) > 0 {
			line += fmt.Sprintf(" (it then also removes the %d item%s kept because of it)", len(followUps), pluralSuffix(len(followUps), "", "s"))
		}
		b.WriteString(styles.Warning.Render(line))
		b.WriteString("\n")
	}
	if m.SavedScriptPath != "" {
		b.WriteString("\n")
		b.WriteString(styles.Success.Render("  fix script saved: " + m.SavedScriptPath))
		b.WriteString("\n")
	} else if m.SaveScriptErr != nil {
		b.WriteString("\n")
		b.WriteString(styles.Error.Render("  could not save fix script: " + m.SaveScriptErr.Error()))
		b.WriteString("\n")
	}

	b.WriteString("\n")
	helpText := "  Press enter to re-run or q to quit"
	if m.ErrorCount > 0 || m.KeptCount > 0 {
		if m.ShowErrors {
			helpText += " | e to hide error details"
		} else {
			helpText += " | e to show error details"
		}
	}
	if len(fixes) > 0 {
		helpText += " | s to save fix script"
	}
	b.WriteString(styles.Help.Render(helpText))

	return b.String()
}

// errorDetail keeps both the path and its cause visible inside the terminal.
// Files under App Translocation and deeply nested caches commonly exceed the
// viewport width; rendering the raw error on one line lets the terminal clip
// the trailing ": reason", which is the most useful part of the message.
func (m SummaryModel) errorDetail(err error) string {
	const indent = "        "

	// A deliberately kept item is not a failure: same layout, warning color.
	style := styles.Error
	if isKept(err) {
		style = styles.Warning
	}

	detail := utils.SanitizeForTerminal(err.Error())
	if m.Width <= len(indent)+1 {
		return style.Render(indent + detail)
	}

	// os.Remove and friends return *fs.PathError directly (not wrapped).
	// Keep these common per-item failures to one compact line: preserve the
	// basename and the reason, and elide only the middle of the path. This
	// avoids doubling the vertical space for dozens of failures while still
	// making the cause readable.
	//
	// This is a direct type assertion, not errors.As: an error that wraps a
	// *fs.PathError with its own added context (e.g. cleaner.PermissionFixError,
	// whose message explains how to fix the failure by hand) must fall
	// through to the generic rendering below instead of having that context
	// discarded in favor of the bare "path: reason" it wraps.
	if pathErr, ok := err.(*fs.PathError); ok {
		path := utils.SanitizeForTerminal(pathErr.Path)
		reason := utils.SanitizeForTerminal(pathErr.Err.Error())
		available := m.Width - len(indent) - 2
		pathWidth := available - ansi.StringWidth(": "+reason)
		if pathWidth >= 12 {
			line := indent + truncatePath(path, pathWidth) + ": " + reason
			return style.Render(line)
		}
	}

	wrapped := ansi.Hardwrap(detail, m.Width-len(indent)-2, false)
	lines := strings.Split(wrapped, "\n")
	for i := range lines {
		lines[i] = style.Render(indent + lines[i])
	}
	return strings.Join(lines, "\n")
}
