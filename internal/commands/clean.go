package commands

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"sync"
	"time"

	"github.com/viniciussouzao/tidymymac/internal/cleaner"
	"github.com/viniciussouzao/tidymymac/internal/config"
	"github.com/viniciussouzao/tidymymac/pkg/utils"
)

// CleanerOptions defines options for the cleaning process.
type CleanerOptions struct {
	Detailed bool
	DryRun   bool
	Config   *config.Config
}

// CleanCategoryResult represents the result of cleaning a specific category.
type CleanCategoryResult struct {
	Category     cleaner.Category    `json:"category"`
	Name         string              `json:"name"`
	DeletedFiles int                 `json:"deleted_files"`
	DeletedSize  int64               `json:"deleted_size_bytes"`
	Files        []cleaner.FileEntry `json:"files,omitempty"`
	Err          error               `json:"-"`
	ErrMsg       string              `json:"error,omitempty"`
	// PartialErrors counts non-fatal per-item errors the cleaner collected
	// while continuing with the rest of its entries. The category may still
	// have reclaimed space; DeletedFiles/DeletedSize stay accurate and are
	// still folded into the totals, but HasErrors is set on the overall
	// result so a partial failure never renders as a clean success.
	PartialErrors int `json:"partial_errors,omitempty"`
	// HeldForReview counts entries a non-interactive clean kept because their
	// cleaner rated them below Safe (see cleaner.CandidateExplainer): they
	// need a human to look at them in the interactive review first. They are
	// not errors.
	HeldForReview int `json:"held_for_review,omitempty"`
	// PartialErrorDetails carries the first MaxPartialErrorDetails of those
	// errors, so the user can be told which path failed and why. It is
	// bounded to keep the JSON output (and the elevated helper's stdout
	// result) small even for a category with thousands of failures;
	// PartialErrorsTruncated says when the bound was hit.
	PartialErrorDetails    []ItemError `json:"partial_error_details,omitempty"`
	PartialErrorsTruncated bool        `json:"partial_errors_truncated,omitempty"`
	// Skipped reports that the cleaner deliberately refused the whole batch
	// and touched nothing (cleaner.CleanResult.Skipped) -- e.g. the app
	// uninstaller declining to delete the files of a running application.
	// Without it the outcome is indistinguishable from success: zero deleted
	// files, no error. It is NOT an error by itself; how a caller renders it
	// or turns it into an exit status is the caller's decision.
	Skipped bool `json:"skipped,omitempty"`
	// SkipReason is the cleaner's user-facing explanation for Skipped, carried
	// verbatim from cleaner.CleanResult.SkipReason.
	SkipReason string `json:"skip_reason,omitempty"`
}

// ItemError is one non-fatal per-item failure inside a category. Path is
// empty when the underlying error did not identify one.
type ItemError struct {
	Path   string `json:"path,omitempty"`
	Reason string `json:"reason"`
	// Command is the shell command a human (or a saved script) can run to
	// finish the job, set only when the error carries one -- see
	// cleaner.PermissionFixError.
	Command string `json:"command,omitempty"`
	// Kept marks an item the cleaner deliberately left in place rather than
	// failed to remove (cleaner.PreservedError). Its Command, when set, only
	// finishes the job after the category's bundle command has succeeded.
	Kept bool `json:"kept,omitempty"`
}

// MaxPartialErrorDetails bounds CleanCategoryResult.PartialErrorDetails.
const MaxPartialErrorDetails = 50

// itemErrors converts a cleaner's collected errors into bounded, structured
// ItemError values.
//
// cleaner.PermissionFixError is checked first so its actionable Command
// survives into the output; falling through to the generic *fs.PathError
// case below would find the same underlying error via errors.As (it wraps
// one) but keep only the bare "permission denied" and drop the command.
//
// *fs.PathError (what os.Remove & co. return) is split into path and
// reason, but only via a direct type assertion, not errors.As: unwrapping
// through an enriching wrapper here would throw away that wrapper's message
// the same way the PermissionFixError case would if it were checked second.
// Anything else is carried as its message.
func itemErrors(errs []error) (details []ItemError, truncated bool) {
	for _, err := range errs {
		if err == nil {
			continue
		}
		if len(details) == MaxPartialErrorDetails {
			return details, true
		}
		var fixErr *cleaner.PermissionFixError
		if errors.As(err, &fixErr) {
			details = append(details, ItemError{Path: fixErr.Path, Reason: err.Error(), Command: fixErr.Command})
			continue
		}
		var kept *cleaner.PreservedError
		if errors.As(err, &kept) {
			details = append(details, ItemError{Path: kept.Path, Reason: err.Error(), Command: kept.Command, Kept: true})
			continue
		}
		if pathErr, ok := err.(*fs.PathError); ok {
			details = append(details, ItemError{Path: pathErr.Path, Reason: pathErr.Err.Error()})
			continue
		}
		details = append(details, ItemError{Reason: err.Error()})
	}
	return details, false
}

// CleanResult represents the overall result of the cleaning process.
type CleanResult struct {
	CleanedAt      time.Time             `json:"cleaned_at"`
	TotalFiles     int                   `json:"total_files"`
	TotalSize      int64                 `json:"total_size_bytes"`
	TotalSizeHuman string                `json:"total_size_human"`
	HasErrors      bool                  `json:"has_errors"`
	Categories     []CleanCategoryResult `json:"categories"`
}

// RevalidationSummary provides a summary of the revalidation process during cleaning.
type RevalidationSummary struct {
	RevalidatedFiles int `json:"revalidated_files"`
	MissingFiles     int `json:"missing_files"`
	TypeChangedFiles int `json:"type_changed_files"`
	EmptyCategories  int `json:"empty_categories"`
}

// CleanOutput represents the output of the cleaning process, including results and optional revalidation summary.
type CleanOutput struct {
	ScanWarnings []string             `json:"scan_warnings,omitempty"`
	Result       CleanResult          `json:"result"`
	Revalidation *RevalidationSummary `json:"revalidation,omitempty"`
}

// CleanEventType defines the type of events emitted during the cleaning process.
type CleanEventType string

const (
	CleanEventStarted  CleanEventType = "started"
	CleanEventProgress CleanEventType = "progress"
	CleanEventDone     CleanEventType = "done"
)

// CleanEvent represents an event emitted during the cleaning process, including its type, category, progress, and any associated errors.
type CleanEvent struct {
	Type     CleanEventType
	Category cleaner.Category
	Name     string
	Progress cleaner.CleanProgress
	Result   *CleanCategoryResult
	Err      error
}

// RunClean executes the cleaning process for the selected categories and returns the results.
func RunClean(ctx context.Context, registry *cleaner.Registry, selected []string, opts CleanerOptions, onEvent func(CleanEvent)) (CleanResult, error) {
	return runClean(ctx, registry, selected, opts, ScanResult{}, false, onEvent)
}

// runClean is the internal implementation of the cleaning process, allowing for optional use of a prepared scan result.
func runClean(ctx context.Context, registry *cleaner.Registry, selected []string, opts CleanerOptions, preparedScan ScanResult, usePreparedScan bool, onEvent func(CleanEvent)) (CleanResult, error) {
	cleaners, err := resolveCleaners(registry, selected, opts.Config)
	if err != nil {
		return CleanResult{}, err
	}

	var (
		wg     sync.WaitGroup
		mu     sync.Mutex
		result = CleanResult{
			CleanedAt:  time.Now().UTC(),
			Categories: make([]CleanCategoryResult, 0, len(cleaners)),
		}
	)

	wg.Add(len(cleaners))

	for _, c := range cleaners {
		c := c

		go func() {
			defer wg.Done()

			name := c.Category().DisplayName()

			if onEvent != nil {
				onEvent(CleanEvent{
					Type:     CleanEventStarted,
					Category: c.Category(),
					Name:     name,
				})
			}

			scanResult, scanErr := buildCleanScanResult(c, preparedScan, usePreparedScan)
			if !usePreparedScan {
				scanResult, scanErr = c.Scan(ctx, nil)
			}

			if scanErr == nil && scanResult != nil {
				scanResult.Entries = opts.Config.Tag(scanResult.Entries)
				if protected := config.CountProtected(scanResult.Entries); protected > 0 && c.DeletesWholeDomain() {
					// This cleaner cannot honor a filtered entry list (it
					// shells out to a command that clears its entire
					// domain), so there's no way to run it without also
					// deleting protected paths. Skip the category entirely
					// rather than silently ignoring the protection.
					scanErr = fmt.Errorf("skipped: %d protected path(s) found in this category, and %s cannot selectively clean around them", protected, name)
				} else {
					scanResult.Entries = config.StripProtected(scanResult.Entries)
				}
			}

			// A whole-domain cleaner shells out to a command that clears its
			// entire domain regardless of which entries are passed in -- so
			// zero reviewed entries must never be read as "run it anyway".
			// That matters most exactly when entries can under-report reality:
			// a stale --from-file scan, a category the file never mentioned
			// (buildCleanScanResult then hands back an empty result rather
			// than an error), or every entry having been revalidated away.
			// Skipping is indistinguishable on screen from "genuinely already
			// clean" (both report 0 files, 0 bytes, no error), which is the
			// same trade-off the elevated helper makes for an empty
			// plan/scan intersection.
			skipEmptyWholeDomain := !opts.DryRun && c.DeletesWholeDomain() && scanResult != nil && len(scanResult.Entries) == 0

			heldForReview := 0
			if scanErr == nil && scanResult != nil {
				// Smart Uninstall is excluded: its caller has already narrowed
				// the entries to the user's own --min-confidence.
				if explainer, ok := c.(cleaner.CandidateExplainer); ok && c.Category() != cleaner.CategoryAppUninstall {
					scanResult, heldForReview = keepSafeEntries(ctx, c, explainer, scanResult, usePreparedScan)
				}
			}

			var cleanRunResult *cleaner.CleanResult
			var cleanErr error
			if scanErr == nil && !skipEmptyWholeDomain {
				cleanRunResult, cleanErr = c.Clean(ctx, scanResult.Entries, opts.DryRun, func(progress cleaner.CleanProgress) {
					if onEvent != nil {
						onEvent(CleanEvent{
							Type:     CleanEventProgress,
							Category: c.Category(),
							Name:     name,
							Progress: progress,
						})
					}
				})
			}

			item := CleanCategoryResult{
				Category:      c.Category(),
				Name:          name,
				HeldForReview: heldForReview,
			}

			if scanResult != nil && opts.Detailed {
				item.Files = scanResult.Entries
			}

			if cleanRunResult != nil {
				item.DeletedFiles = cleanRunResult.FilesDeleted
				item.DeletedSize = cleanRunResult.BytesFreed
				item.PartialErrors = len(cleanRunResult.Errors)
				item.PartialErrorDetails, item.PartialErrorsTruncated = itemErrors(cleanRunResult.Errors)
				// A cleaner that refused the batch outright must not read as a
				// successful no-op downstream; carry its reason through to the
				// output verbatim.
				item.Skipped = cleanRunResult.Skipped
				item.SkipReason = cleanRunResult.SkipReason
			}

			if scanErr != nil {
				item.Err = scanErr
				item.ErrMsg = scanErr.Error()
			} else if cleanErr != nil {
				item.Err = cleanErr
				item.ErrMsg = cleanErr.Error()
			}

			mu.Lock()
			defer mu.Unlock()

			result.Categories = append(result.Categories, item)
			// A partial failure is still a failure for exit-status purposes,
			// but what was reclaimed is real and stays in the totals.
			if item.Err != nil || item.PartialErrors > 0 {
				result.HasErrors = true
			}
			if item.Err == nil {
				result.TotalSize += item.DeletedSize
				result.TotalFiles += item.DeletedFiles
			}

			if onEvent != nil {
				itemCopy := item
				onEvent(CleanEvent{
					Type:     CleanEventDone,
					Category: c.Category(),
					Name:     name,
					Result:   &itemCopy,
					Err:      item.Err,
				})
			}
		}()
	}

	wg.Wait()

	// Order categories according to the registry
	resultMap := make(map[cleaner.Category]CleanCategoryResult)
	for _, cat := range result.Categories {
		resultMap[cat.Category] = cat
	}

	ordered := make([]CleanCategoryResult, 0, len(cleaners))
	for _, c := range cleaners {
		if r, ok := resultMap[c.Category()]; ok {
			ordered = append(ordered, r)
		}
	}

	result.Categories = ordered
	result.TotalSizeHuman = utils.FormatBytes(result.TotalSize)

	return result, nil
}

// keepSafeEntries narrows a scan to the entries its cleaner rates Safe. A
// non-interactive clean has nobody to review the rest, so they are kept and
// counted. An entry the cleaner has no verdict for is kept too: no evidence is
// not a reason to delete.
//
// Verdicts come from the cleaner's own last Scan. When the entries came from
// a scan file instead, the cleaner is scanned again first so it has them; if
// that fails, every entry is kept.
func keepSafeEntries(ctx context.Context, c cleaner.Cleaner, explainer cleaner.CandidateExplainer, scan *cleaner.ScanResult, rescan bool) (*cleaner.ScanResult, int) {
	if rescan {
		if _, err := c.Scan(ctx, nil); err != nil {
			narrowed := *scan
			narrowed.Entries = nil
			narrowed.TotalFiles = 0
			narrowed.TotalSize = 0
			return &narrowed, len(scan.Entries)
		}
	}

	narrowed := *scan
	narrowed.Entries = make([]cleaner.FileEntry, 0, len(scan.Entries))
	narrowed.TotalSize = 0
	held := 0
	for _, entry := range scan.Entries {
		if conf, ok := explainer.ExplainCandidate(entry); ok && conf.IsSafe() {
			narrowed.Entries = append(narrowed.Entries, entry)
			narrowed.TotalSize += entry.Size
			continue
		}
		held++
	}
	narrowed.TotalFiles = len(narrowed.Entries)
	return &narrowed, held
}

// ApprovedCategory is one category's approved-for-deletion entries: freshly
// scanned, tagged, and stripped of protected paths, but not cleaned.
type ApprovedCategory struct {
	Category cleaner.Category
	Name     string
	Entries  []cleaner.FileEntry

	// Err is set when the scan itself failed, or when the category cannot
	// honor a filtered entry list (DeletesWholeDomain) and protected paths
	// were found in it -- the same "skip the whole category" rule runClean
	// applies per cleaner. Entries is empty whenever Err is set.
	Err error
}

// ResolveApprovedEntries scans, tags, and strips protected paths for exactly
// the given categories, without cleaning anything. It runs the identical
// per-category pipeline runClean's own loop applies right before calling
// Clean -- including honoring a prepared --from-file scan the same way --
// so a caller that needs a category's approved entries without cleaning it
// can't drift from what an ordinary clean run would have used.
//
// It exists for the elevated-helper path in cmd/clean.go: entries destined
// for elevate.Invoke must be gathered the same way as everything else clean
// deletes, not through a second, possibly-divergent implementation of scan
// + tag + strip.
func ResolveApprovedEntries(ctx context.Context, registry *cleaner.Registry, selected []string, cfg *config.Config, preparedScan ScanResult, usePreparedScan bool) ([]ApprovedCategory, error) {
	cleaners, err := resolveCleaners(registry, selected, cfg)
	if err != nil {
		return nil, err
	}

	results := make([]ApprovedCategory, len(cleaners))
	var wg sync.WaitGroup
	wg.Add(len(cleaners))

	for i, c := range cleaners {
		i, c := i, c

		go func() {
			defer wg.Done()

			name := c.Category().DisplayName()
			results[i] = ApprovedCategory{Category: c.Category(), Name: name}

			scanResult, scanErr := buildCleanScanResult(c, preparedScan, usePreparedScan)
			if !usePreparedScan {
				scanResult, scanErr = c.Scan(ctx, nil)
			}
			if scanErr != nil {
				results[i].Err = scanErr
				return
			}
			if scanResult == nil {
				return
			}

			scanResult.Entries = cfg.Tag(scanResult.Entries)
			if protected := config.CountProtected(scanResult.Entries); protected > 0 && c.DeletesWholeDomain() {
				results[i].Err = fmt.Errorf("skipped: %d protected path(s) found in this category, and %s cannot selectively clean around them", protected, name)
				return
			}
			results[i].Entries = config.StripProtected(scanResult.Entries)
		}()
	}

	wg.Wait()
	return results, nil
}

// buildCleanScanResult constructs a cleaner.ScanResult from a prepared ScanResult for a specific cleaner category.
// It helps avoid re-scanning if we already have the scan results available.
func buildCleanScanResult(c cleaner.Cleaner, preparedScan ScanResult, usePreparedScan bool) (*cleaner.ScanResult, error) {
	if !usePreparedScan {
		return nil, nil
	}

	for _, category := range preparedScan.Categories {
		if category.Category != c.Category() {
			continue
		}
		if category.ErrMsg != "" {
			return nil, fmt.Errorf("%s", category.ErrMsg)
		}
		return &cleaner.ScanResult{
			Category:   c.Category(),
			Entries:    category.Files,
			TotalFiles: category.TotalFiles,
			TotalSize:  category.TotalSize,
		}, nil
	}

	return &cleaner.ScanResult{Category: c.Category()}, nil
}

// WriteCleanOutput writes the CleanOutput to the provided writer in the specified format (e.g., JSON).
func WriteCleanOutput(w io.Writer, output CleanOutput, format string) error {
	switch format {
	case "json":
		enc := json.NewEncoder(w)
		enc.SetIndent("", "  ")
		return enc.Encode(output)
	default:
		return fmt.Errorf("unsupported format %q: must be json", format)
	}
}
