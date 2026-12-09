package tui

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/viniciussouzao/tidymymac/internal/cleaner"
	"github.com/viniciussouzao/tidymymac/internal/commands"
	"github.com/viniciussouzao/tidymymac/internal/config"
	"github.com/viniciussouzao/tidymymac/internal/elevate"
	"github.com/viniciussouzao/tidymymac/internal/tui/screens"
)

// uninstallAppAtCleaning builds an uninstall-flow App for a bundle in its own
// directory, sitting at the start of cleaning with that bundle approved. With
// lockParent the bundle's directory is read-only, which is how a root-owned
// /Applications looks to this process.
func uninstallAppAtCleaning(t *testing.T, execute, lockParent bool) (App, string) {
	t.Helper()
	if os.Geteuid() == 0 {
		t.Skip("running as root: nothing needs elevation")
	}
	appDir := t.TempDir()
	bundle := filepath.Join(appDir, "Acme.app")
	if err := os.MkdirAll(filepath.Join(bundle, "Contents"), 0o755); err != nil {
		t.Fatal(err)
	}
	if lockParent {
		if err := os.Chmod(appDir, 0o555); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(appDir, 0o755) })
	}

	target := cleaner.AppTarget{BundlePath: bundle, BundleID: "com.acme.editor", Name: "Acme"}
	a := NewUninstallApp(context.Background(), execute, &config.Config{}, &target, cleaner.ConfidenceSafe)
	t.Cleanup(a.cancel)

	results := map[cleaner.Category]*cleaner.ScanResult{
		cleaner.CategoryAppUninstall: {
			Category:   cleaner.CategoryAppUninstall,
			Entries:    []cleaner.FileEntry{{Path: bundle, IsDir: true, Category: cleaner.CategoryAppUninstall}},
			TotalFiles: 1,
		},
	}
	a.cleaningScr = screens.NewCleaningModel(results, !execute)
	return a, bundle
}

func TestStartBundleElevationOnlyForRootOwnedBundleWhenExecuting(t *testing.T) {
	cases := []struct {
		name       string
		execute    bool
		lockParent bool
		want       bool
	}{
		{name: "execute, root-owned", execute: true, lockParent: true, want: true},
		{name: "execute, user-owned", execute: true, lockParent: false, want: false},
		{name: "dry run, root-owned", execute: false, lockParent: true, want: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			a, _ := uninstallAppAtCleaning(t, tc.execute, tc.lockParent)
			if got := a.startBundleElevation() != nil; got != tc.want {
				t.Errorf("startBundleElevation() dispatched = %v, want %v", got, tc.want)
			}
		})
	}
}

// The dry-run preview of the TUI shows a root-owned bundle as removable: the
// executing run will ask for the password first.
func TestUninstallAppPreviewsRootOwnedBundleAsRemovable(t *testing.T) {
	a, bundle := uninstallAppAtCleaning(t, false, true)
	c, _ := a.registry.Get(cleaner.CategoryAppUninstall)
	result, err := c.Clean(t.Context(), []cleaner.FileEntry{{Path: bundle, IsDir: true}}, true, nil)
	if err != nil {
		t.Fatalf("Clean() error: %v", err)
	}
	if len(result.Errors) != 0 || result.FilesDeleted != 1 {
		t.Errorf("preview = %d deleted, errors %v; want the bundle shown as removable", result.FilesDeleted, result.Errors)
	}
}

func TestBundleElevateRunSendsOnlyTheBundle(t *testing.T) {
	var got []elevate.Plan
	prev := invokeBundleElevation
	t.Cleanup(func() { invokeBundleElevation = prev })

	target := cleaner.AppTarget{BundlePath: "/Applications/Acme.app", BundleID: "com.acme.editor"}
	removed := elevate.Result{Clean: commands.CleanResult{Categories: []commands.CleanCategoryResult{{
		Category: cleaner.CategoryAppUninstall, DeletedFiles: 1,
	}}}}

	invokeBundleElevation = func(_ context.Context, plan elevate.Plan) (elevate.Result, error) {
		got = append(got, plan)
		return removed, nil
	}
	run := &bundleElevateRun{ctx: t.Context(), target: target, path: target.BundlePath}
	if err := run.Run(); err != nil {
		t.Fatalf("Run() = %v, want nil", err)
	}
	if len(got) != 1 || got[0].AppBundle == nil || got[0].AppBundle.BundlePath != target.BundlePath ||
		got[0].AppBundle.BundleID != target.BundleID || len(got[0].Categories) != 0 || got[0].DryRun {
		t.Fatalf("plans = %+v, want one executing app-bundle job for the target", got)
	}

	invokeBundleElevation = func(context.Context, elevate.Plan) (elevate.Result, error) {
		return elevate.Result{}, elevate.ErrElevationFailed
	}
	run = &bundleElevateRun{ctx: t.Context(), target: target, path: target.BundlePath}
	if err := run.Run(); !errors.Is(err, elevate.ErrElevationFailed) {
		t.Fatalf("Run() = %v, want ErrElevationFailed", err)
	}
}

// A failed password step is explained on the category's result, ahead of the
// clean's own bundle error and kept leftovers.
func TestHandleCleanCompleteExplainsFailedBundleElevation(t *testing.T) {
	a, bundle := uninstallAppAtCleaning(t, true, true)
	a.bundleElevationErr = elevate.ErrElevationFailed

	bundleErr := &cleaner.PermissionFixError{Path: bundle, Command: "sudo rm -rf x", Err: os.ErrPermission}
	model, _ := a.handleCleanComplete(cleanCompleteMsg{
		category: cleaner.CategoryAppUninstall,
		result:   &cleaner.CleanResult{Category: cleaner.CategoryAppUninstall, Errors: []error{bundleErr}},
	})
	app := model.(App)
	if app.bundleElevationErr != nil {
		t.Errorf("bundleElevationErr = %v, want it consumed", app.bundleElevationErr)
	}
	results := app.cleaningScr.Results()
	if len(results) != 1 || len(results[0].Errors) != 2 {
		t.Fatalf("results = %+v, want the elevation failure plus the bundle error", results)
	}
	if !strings.Contains(results[0].Errors[0].Error(), "administrator privileges failed") {
		t.Errorf("first error = %q, want the elevation failure", results[0].Errors[0])
	}
}
