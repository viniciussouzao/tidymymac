package cmd

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/viniciussouzao/tidymymac/internal/cleaner"
	"github.com/viniciussouzao/tidymymac/internal/commands"
	"github.com/viniciussouzao/tidymymac/internal/elevate"
)

// fakeBundleElevator is an uninstallRunningChecker that also implements
// uninstallBundleElevator, with a canned "does the bundle need root" answer.
type fakeBundleElevator struct {
	target    cleaner.AppTarget
	needs     bool
	elevation *bool
}

func (f *fakeBundleElevator) ExplainCandidate(cleaner.FileEntry) (cleaner.Confidence, bool) {
	return cleaner.Confidence{}, false
}
func (f *fakeBundleElevator) Target() cleaner.AppTarget                     { return f.target }
func (f *fakeBundleElevator) TargetIsRunning(context.Context) (bool, error) { return false, nil }
func (f *fakeBundleElevator) BundleRemovalNeedsElevation(_ context.Context, entries []cleaner.FileEntry) (cleaner.FileEntry, bool) {
	for _, e := range entries {
		if e.Path == f.target.BundlePath && f.needs {
			return e, true
		}
	}
	return cleaner.FileEntry{}, false
}
func (f *fakeBundleElevator) SetBundleElevation(enabled bool) { f.elevation = &enabled }

func stubBundleInvoke(t *testing.T, result elevate.Result, err error) *[]elevate.Plan {
	t.Helper()
	var plans []elevate.Plan
	prev := invokeElevated
	invokeElevated = func(_ context.Context, plan elevate.Plan) (elevate.Result, error) {
		plans = append(plans, plan)
		return result, err
	}
	t.Cleanup(func() { invokeElevated = prev })
	return &plans
}

func preparedWithBundle(bundle string) commands.PreparedScanResult {
	return commands.PreparedScanResult{Result: commands.ScanResult{Categories: []commands.ScanCategoryResult{{
		Category: cleaner.CategoryAppUninstall,
		Files:    []cleaner.FileEntry{{Path: bundle, IsDir: true}},
	}}}}
}

func removedResult() elevate.Result {
	return elevate.Result{Clean: commands.CleanResult{Categories: []commands.CleanCategoryResult{{
		Category: cleaner.CategoryAppUninstall, DeletedFiles: 1,
	}}}}
}

func TestElevateUninstallBundle(t *testing.T) {
	const bundle = "/Applications/Acme.app"
	target := cleaner.AppTarget{BundlePath: bundle, BundleID: "com.acme.editor", Name: "Acme"}

	cases := []struct {
		name          string
		needs         bool
		promptSudo    bool
		tty           bool
		dryRun        bool
		invokeErr     error
		wantInvoke    bool
		wantElevation *bool
		wantWarning   string
	}{
		{name: "user-owned bundle", needs: false, promptSudo: true, tty: true},
		{name: "no --prompt-sudo", needs: true, wantElevation: ptr(false), wantWarning: "--prompt-sudo"},
		{name: "no terminal", needs: true, promptSudo: true, wantElevation: ptr(false), wantWarning: "no controlling terminal"},
		{name: "dry run previews without prompting", needs: true, promptSudo: true, tty: true, dryRun: true, wantElevation: ptr(true)},
		{name: "execute removes the bundle", needs: true, promptSudo: true, tty: true, wantInvoke: true, wantElevation: ptr(true)},
		{
			name: "execute, elevation failed", needs: true, promptSudo: true, tty: true, wantInvoke: true, wantElevation: ptr(true),
			invokeErr: elevate.ErrElevationFailed, wantWarning: "could not remove",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			stubTerminals(t, tc.tty, tc.tty)
			plans := stubBundleInvoke(t, removedResult(), tc.invokeErr)
			f := &fakeBundleElevator{target: target, needs: tc.needs}

			warnings := elevateUninstallBundle(t.Context(), f, preparedWithBundle(bundle), tc.dryRun, tc.promptSudo)

			if tc.wantWarning == "" && len(warnings) != 0 {
				t.Errorf("warnings = %v, want none", warnings)
			}
			if tc.wantWarning != "" && (len(warnings) != 1 || !strings.Contains(warnings[0], tc.wantWarning)) {
				t.Errorf("warnings = %v, want one mentioning %q", warnings, tc.wantWarning)
			}
			if tc.wantInvoke != (len(*plans) == 1) {
				t.Fatalf("invoked %d time(s), want invoke = %v", len(*plans), tc.wantInvoke)
			}
			if tc.wantInvoke {
				plan := (*plans)[0]
				if plan.DryRun || len(plan.Categories) != 0 || plan.AppBundle == nil ||
					plan.AppBundle.BundlePath != bundle || plan.AppBundle.BundleID != target.BundleID {
					t.Errorf("plan = %+v, want an executing app-bundle job for the target only", plan)
				}
			}
			switch {
			case tc.wantElevation == nil && f.elevation != nil:
				t.Errorf("SetBundleElevation(%v) called, want no call", *f.elevation)
			case tc.wantElevation != nil && (f.elevation == nil || *f.elevation != *tc.wantElevation):
				t.Errorf("SetBundleElevation = %v, want %v", f.elevation, *tc.wantElevation)
			}
		})
	}
}

func TestElevateUninstallBundleIgnoresPlainRunningChecker(t *testing.T) {
	plans := stubBundleInvoke(t, elevate.Result{}, errors.New("must not be called"))
	var checker uninstallRunningChecker = plainRunningChecker{}
	if got := elevateUninstallBundle(t.Context(), checker, preparedWithBundle("/Applications/Acme.app"), false, true); len(got) != 0 {
		t.Errorf("warnings = %v, want none", got)
	}
	if len(*plans) != 0 {
		t.Errorf("invoked %d time(s), want none", len(*plans))
	}
}

type plainRunningChecker struct{}

func (plainRunningChecker) ExplainCandidate(cleaner.FileEntry) (cleaner.Confidence, bool) {
	return cleaner.Confidence{}, false
}
func (plainRunningChecker) Target() cleaner.AppTarget                     { return cleaner.AppTarget{} }
func (plainRunningChecker) TargetIsRunning(context.Context) (bool, error) { return false, nil }

func ptr[T any](v T) *T { return &v }
