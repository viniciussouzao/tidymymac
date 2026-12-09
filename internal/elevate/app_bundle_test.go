package elevate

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
	"github.com/viniciussouzao/tidymymac/internal/safety"
)

// appRoot returns a symlink-free stand-in for /Applications. t.TempDir lives
// under /var, itself a symlink to /private/var on macOS, and the job refuses
// any path that goes through a symlink.
func appRoot(t *testing.T) string {
	t.Helper()
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return root
}

func createBundle(t *testing.T, dir, name, bundleID string) string {
	t.Helper()
	bundle := filepath.Join(dir, name)
	contents := filepath.Join(bundle, "Contents")
	if err := os.MkdirAll(filepath.Join(contents, "MacOS"), 0o755); err != nil {
		t.Fatal(err)
	}
	plist := `<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0"><dict><key>CFBundleIdentifier</key><string>` + bundleID + `</string></dict></plist>`
	if err := os.WriteFile(filepath.Join(contents, "Info.plist"), []byte(plist), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(contents, "MacOS", "app"), []byte("bin"), 0o755); err != nil {
		t.Fatal(err)
	}
	return bundle
}

func appBundleEnv(root string, running bool, runErr error) helperEnv {
	env := testEnv(testRegistry())
	env.appBundleRoot = root
	env.appRunning = func(context.Context, safety.ProcessTarget) (bool, error) { return running, runErr }
	return env
}

func runAppBundlePlan(t *testing.T, env helperEnv, plan Plan) (Result, error) {
	t.Helper()
	return runHelper(t.Context(), writeTestPlan(t, plan), env)
}

func TestAppBundleJobRemovesInstalledBundle(t *testing.T) {
	root := appRoot(t)
	bundle := createBundle(t, root, "Acme.app", "com.acme.editor")

	plan := NewAppBundlePlan(cleaner.AppTarget{BundlePath: bundle, BundleID: "com.acme.editor"}, false)
	result, err := runAppBundlePlan(t, appBundleEnv(root, false, nil), plan)
	if err != nil {
		t.Fatalf("runHelper() error: %v", err)
	}
	if err := AppBundleRemoved(result, nil); err != nil {
		t.Errorf("AppBundleRemoved() = %v, want nil", err)
	}
	if _, err := os.Stat(bundle); !os.IsNotExist(err) {
		t.Errorf("bundle should be gone (stat err = %v)", err)
	}
}

func TestAppBundleJobDryRunTouchesNothing(t *testing.T) {
	root := appRoot(t)
	bundle := createBundle(t, root, "Acme.app", "com.acme.editor")

	plan := NewAppBundlePlan(cleaner.AppTarget{BundlePath: bundle, BundleID: "com.acme.editor"}, true)
	result, err := runAppBundlePlan(t, appBundleEnv(root, false, nil), plan)
	if err != nil {
		t.Fatalf("runHelper() error: %v", err)
	}
	if err := AppBundleRemoved(result, nil); err != nil {
		t.Errorf("AppBundleRemoved() = %v, want the dry run reported as removable", err)
	}
	if _, err := os.Stat(bundle); err != nil {
		t.Errorf("a dry run must not remove the bundle: %v", err)
	}
}

// Every guard refuses before anything is removed: the error return is what
// the hidden command maps to "nothing was deleted".
func TestAppBundleJobGuardsRefuseAndKeepBundle(t *testing.T) {
	root := appRoot(t)
	bundle := createBundle(t, root, "Acme.app", "com.acme.editor")
	apple := createBundle(t, root, "Pages.app", "com.apple.iWork.Pages")
	outside := createBundle(t, appRoot(t), "Elsewhere.app", "com.acme.elsewhere")
	notInstalled := filepath.Join(root, "Empty.app")
	if err := os.MkdirAll(notInstalled, 0o755); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(root, "Link.app")
	if err := os.Symlink(bundle, link); err != nil {
		t.Fatal(err)
	}
	linkedDir := filepath.Join(root, "Linked")
	if err := os.Symlink(filepath.Dir(outside), linkedDir); err != nil {
		t.Fatal(err)
	}

	cases := []struct {
		name    string
		path    string
		id      string
		running bool
		runErr  error
		cfg     func() (*config.Config, error)
		want    string
	}{
		{name: "outside the applications root", path: outside, id: "com.acme.elsewhere", want: "only an application bundle under"},
		{name: "not a .app", path: filepath.Join(root, "Acme.app", "Contents"), id: "com.acme.editor", want: "only an application bundle under"},
		{name: "unclean path", path: root + "/x/../Acme.app", id: "com.acme.editor", want: "only an application bundle under"},
		{name: "bundle id mismatch", path: bundle, id: "com.acme.other", want: "not the approved"},
		{name: "apple bundle id", path: apple, id: "com.apple.iWork.Pages", want: "not a third-party bundle identifier"},
		{name: "symlinked bundle", path: link, id: "com.acme.editor", want: "symbolic link"},
		{name: "symlinked parent", path: filepath.Join(linkedDir, "Elsewhere.app"), id: "com.acme.elsewhere", want: "symbolic link"},
		{name: "not an installed app", path: notInstalled, id: "com.acme.empty", want: "no installed application"},
		{name: "running", path: bundle, id: "com.acme.editor", running: true, want: "running"},
		{name: "running check failed", path: bundle, id: "com.acme.editor", runErr: errors.New("ps failed"), want: "could not verify"},
		{
			name: "protected path", path: bundle, id: "com.acme.editor", want: "protected path",
			cfg: func() (*config.Config, error) { return config.New([]string{bundle}, nil) },
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			env := appBundleEnv(root, tc.running, tc.runErr)
			if tc.cfg != nil {
				env.loadConfig = tc.cfg
			}
			plan := NewAppBundlePlan(cleaner.AppTarget{BundlePath: tc.path, BundleID: tc.id}, false)
			_, err := runAppBundlePlan(t, env, plan)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("runHelper() error = %v, want it to mention %q", err, tc.want)
			}
			for _, path := range []string{bundle, apple, outside, notInstalled} {
				if _, err := os.Stat(path); err != nil {
					t.Errorf("%q must be untouched: %v", path, err)
				}
			}
		})
	}
}

func TestAppBundlePlanCannotCarryCategories(t *testing.T) {
	root := appRoot(t)
	bundle := createBundle(t, root, "Acme.app", "com.acme.editor")
	plan := NewAppBundlePlan(cleaner.AppTarget{BundlePath: bundle, BundleID: "com.acme.editor"}, false)
	plan.Categories = validGuardPlan().Categories

	_, err := runAppBundlePlan(t, appBundleEnv(root, false, nil), plan)
	if err == nil || !strings.Contains(err.Error(), "combines an app bundle with categories") {
		t.Fatalf("runHelper() error = %v, want the mixed plan refused", err)
	}
	if _, err := os.Stat(bundle); err != nil {
		t.Errorf("bundle must be untouched: %v", err)
	}
}

func TestAppBundleRemovedInterpretsOutcome(t *testing.T) {
	invokeErr := errors.New("sudo authentication failed")
	if err := AppBundleRemoved(Result{}, invokeErr); !errors.Is(err, invokeErr) {
		t.Errorf("AppBundleRemoved(err) = %v, want the Invoke error back", err)
	}

	failed := Result{Clean: commands.CleanResult{Categories: []commands.CleanCategoryResult{{
		Category:            cleaner.CategoryAppUninstall,
		PartialErrors:       1,
		PartialErrorDetails: []commands.ItemError{{Reason: "operation not permitted"}},
	}}}}
	if err := AppBundleRemoved(failed, nil); err == nil || !strings.Contains(err.Error(), "operation not permitted") {
		t.Errorf("AppBundleRemoved(failed) = %v, want the removal failure", err)
	}

	if err := AppBundleRemoved(Result{}, nil); err == nil {
		t.Error("AppBundleRemoved(empty) = nil, want an unknown-outcome error")
	}
}
