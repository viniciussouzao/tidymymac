package elevate

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/viniciussouzao/tidymymac/internal/cleaner"
	"github.com/viniciussouzao/tidymymac/internal/commands"
	"github.com/viniciussouzao/tidymymac/internal/config"
	"github.com/viniciussouzao/tidymymac/internal/safety"
)

// The app-bundle job.
//
// Smart Uninstall cannot remove an application bundle that belongs to root
// (an App Store app in /Applications). Rather than elevate the whole
// uninstall -- whose leftovers all live in the user's own ~/Library and need
// no privilege at all -- the plan can carry exactly one bundle for the helper
// to remove, and nothing else.
//
// The two-fence model still applies, with fence 2 rebuilt for a single path,
// because the uninstaller is built per target and has no place in the
// registry the category job re-scans:
//
//	fence 1 (intent)  the bundle path and bundle id the user approved
//	fence 2 (domain)  a fresh discovery of installed applications, run as
//	                  root, under the one root a root-owned bundle lives in
//
// The bundle is removed only if the fresh discovery finds an application at
// exactly that path with exactly that bundle id, so a forged plan pointing at
// anything that is not an installed third-party application -- a system
// directory, an Apple app, a path reached through a symlink -- is refused
// before anything is touched.

// appBundleRoot is the only directory a bundle removed by the helper may live
// under. ~/Applications is deliberately absent: the user owns it, so its
// bundles never need root.
const appBundleRoot = "/Applications"

// AppBundleRemoval is the app-bundle job: one application bundle the user
// approved for removal in the Smart Uninstall flow.
type AppBundleRemoval struct {
	BundlePath string `json:"bundle_path"`
	BundleID   string `json:"bundle_id"`
}

// NewAppBundlePlan builds the plan that removes target's bundle and nothing
// else.
func NewAppBundlePlan(target cleaner.AppTarget, dryRun bool) Plan {
	return Plan{
		Version: PlanSchemaVersion,
		DryRun:  dryRun,
		AppBundle: &AppBundleRemoval{
			BundlePath: target.BundlePath,
			BundleID:   target.BundleID,
		},
	}
}

// AppBundleRemoved interprets an Invoke outcome for an app-bundle plan. It
// returns nil only when the helper ran and removed the bundle; otherwise an
// error that says, as honestly as Invoke's contract allows, what happened.
func AppBundleRemoved(result Result, err error) error {
	if err != nil {
		return err
	}
	for _, category := range result.Clean.Categories {
		if category.Category != cleaner.CategoryAppUninstall {
			continue
		}
		if category.ErrMsg != "" {
			return fmt.Errorf("%s", category.ErrMsg)
		}
		if category.PartialErrors > 0 {
			reasons := make([]string, 0, len(category.PartialErrorDetails))
			for _, detail := range category.PartialErrorDetails {
				reasons = append(reasons, detail.Reason)
			}
			return fmt.Errorf("the elevated helper could not remove the bundle: %s", strings.Join(reasons, "; "))
		}
		if category.DeletedFiles == 1 {
			return nil
		}
	}
	return fmt.Errorf("the elevated helper returned no outcome for the bundle; re-scan to check whether it was removed")
}

// runAppBundleJob is the root side of the app-bundle job. Every check runs
// before anything is removed, and any failure is returned as an error, which
// the hidden command turns into HelperGuardRejectedExitCode: "nothing was
// deleted". Only a failure of the removal itself travels inside the Result.
func runAppBundleJob(ctx context.Context, plan Plan, cfg *config.Config, env helperEnv) (Result, error) {
	job := plan.AppBundle
	root := env.appBundleRoot
	if root == "" {
		root = appBundleRoot
	}

	if !cleaner.IsValidThirdPartyBundleID(job.BundleID) {
		return Result{}, fmt.Errorf("refusing to remove %q: %q is not a third-party bundle identifier", job.BundlePath, job.BundleID)
	}

	path := job.BundlePath
	if !filepath.IsAbs(path) || filepath.Clean(path) != path || filepath.Ext(path) != ".app" ||
		!strings.HasPrefix(path, root+string(filepath.Separator)) {
		return Result{}, fmt.Errorf("refusing to remove %q: only an application bundle under %s can be removed with elevated privileges", path, root)
	}

	// No component of the path may be a symlink: the bundle must be exactly
	// the directory the user saw, not wherever a link swapped in later points.
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil {
		return Result{}, fmt.Errorf("refusing to remove %q: %w", path, err)
	}
	if resolved != path {
		return Result{}, fmt.Errorf("refusing to remove %q: its path goes through a symbolic link (resolves to %q)", path, resolved)
	}
	info, err := os.Lstat(path)
	if err != nil {
		return Result{}, fmt.Errorf("refusing to remove %q: %w", path, err)
	}
	if !info.IsDir() {
		return Result{}, fmt.Errorf("refusing to remove %q: it is not an application bundle directory", path)
	}

	// Fence 2: the bundle must be an installed application, found fresh.
	apps, _ := cleaner.DiscoverInstalledApps(ctx, []string{root}, nil)
	var target *cleaner.AppTarget
	for i := range apps {
		if apps[i].BundlePath == path {
			target = &apps[i]
			break
		}
	}
	if target == nil {
		return Result{}, fmt.Errorf("refusing to remove %q: no installed application was found there", path)
	}
	if target.BundleID != job.BundleID {
		return Result{}, fmt.Errorf("refusing to remove %q: its bundle identifier is %q, not the approved %q", path, target.BundleID, job.BundleID)
	}

	if cfg != nil && (cfg.IsProtected(path) || cfg.ContainsProtected(path)) {
		return Result{}, fmt.Errorf("refusing to remove %q: it is, or contains, a protected path", path)
	}

	running, err := env.appRunning(ctx, safety.ProcessTarget{BundleID: target.BundleID, BundlePath: target.BundlePath})
	if err != nil {
		return Result{}, fmt.Errorf("refusing to remove %q: could not verify whether it is running: %w", path, err)
	}
	if running {
		return Result{}, fmt.Errorf("refusing to remove %q: the application is running; quit it first", path)
	}

	// The same preflight an unprivileged Clean runs, now as root: a bundle
	// that even root cannot fully remove (an immutable file inside) is left
	// untouched rather than half-deleted.
	if err := cleaner.CheckAppBundleRemovable(ctx, path); err != nil {
		return Result{}, fmt.Errorf("refusing to remove %q: %w", path, err)
	}

	name := cleaner.CategoryAppUninstall.DisplayName()
	category := commands.CleanCategoryResult{Category: cleaner.CategoryAppUninstall, Name: name}
	if plan.DryRun {
		category.DeletedFiles = 1
	} else {
		progressf(env.progress, "removing %s as root\n", path)
		if err := cleaner.RemoveAppBundle(path); err != nil {
			category.PartialErrors = 1
			category.PartialErrorDetails = []commands.ItemError{{Path: path, Reason: err.Error()}}
		} else {
			category.DeletedFiles = 1
		}
	}

	return Result{
		Version: ResultSchemaVersion,
		Clean: commands.CleanResult{
			CleanedAt:  time.Now().UTC(),
			TotalFiles: category.DeletedFiles,
			HasErrors:  category.PartialErrors > 0,
			Categories: []commands.CleanCategoryResult{category},
		},
		Intersections: []CategoryIntersection{{
			Category: cleaner.CategoryAppUninstall,
			Name:     name,
			Approved: 1,
			Matched:  1,
		}},
	}, nil
}
