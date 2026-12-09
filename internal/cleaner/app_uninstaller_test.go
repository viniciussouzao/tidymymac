package cleaner

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

func newTestUninstaller(home string, target AppTarget) *AppUninstaller {
	return &AppUninstaller{
		target:          target,
		homeDir:         home,
		bundleIDReader:  readAppBundleID,
		pathSizeFetcher: func(context.Context, string) (int64, error) { return 4096, nil },
		installedAppsFinder: func(context.Context) ([]AppTarget, error) {
			return []AppTarget{target}, nil
		},
	}
}

func TestAppUninstallerScanExcludesLeftoversWhenAnotherCopyExists(t *testing.T) {
	home := t.TempDir()
	library := filepath.Join(home, "Library")
	leftover := createDir(t, library, "Application Support", "com.acme.editor")
	bundle := createDir(t, t.TempDir(), "Acme Editor.app")
	target := AppTarget{BundlePath: bundle, BundleID: "com.acme.editor", Name: "Acme Editor"}
	c := newTestUninstaller(home, target)
	c.installedAppsFinder = func(context.Context) ([]AppTarget, error) {
		return []AppTarget{
			target,
			{BundlePath: "/Applications/Acme Editor copy.app", BundleID: target.BundleID, Name: target.Name},
		}, nil
	}

	result, err := c.Scan(t.Context(), nil)
	if err != nil {
		t.Fatalf("Scan() error: %v", err)
	}
	for _, entry := range result.Entries {
		if entry.Path == leftover {
			t.Fatalf("shared leftover %q was offered while another copy remains", leftover)
		}
	}
	if len(result.Errors) != 1 || !strings.Contains(result.Errors[0].Error(), "another installation") {
		t.Fatalf("Errors = %v, want an explanation that leftovers were excluded", result.Errors)
	}
}

func TestUninstallRechecksOtherCopiesBeforeDeletingLeftovers(t *testing.T) {
	for _, discoveryFails := range []bool{false, true} {
		t.Run(fmt.Sprint(discoveryFails), func(t *testing.T) {
			home := t.TempDir()
			leftover := createDir(t, filepath.Join(home, "Library"), "Application Support", "com.acme.editor")
			bundle := createDir(t, t.TempDir(), "Editor.app")
			target := AppTarget{BundlePath: bundle, BundleID: "com.acme.editor", Name: "Editor"}
			c := newTestUninstaller(home, target)
			c.SetProcessChecker(&fakeProcessChecker{running: false})
			scan, err := c.Scan(t.Context(), nil)
			if err != nil {
				t.Fatal(err)
			}
			if len(scan.Entries) != 2 {
				t.Fatalf("expected bundle and leftover: %v", scan.Entries)
			}
			c.installedAppsFinder = func(context.Context) ([]AppTarget, error) {
				if discoveryFails {
					return nil, errors.New("discovery failed")
				}
				return []AppTarget{target, {BundlePath: "/Applications/Copy.app", BundleID: target.BundleID}}, nil
			}
			result, err := c.Clean(t.Context(), scan.Entries, false, nil)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := os.Stat(leftover); err != nil {
				t.Fatalf("leftover was not preserved: %v", err)
			}
			if _, err := os.Stat(bundle); !os.IsNotExist(err) {
				t.Fatalf("bundle not removed: %v", err)
			}
			if len(result.Errors) != 1 || result.FilesDeleted != 1 {
				t.Fatalf("unexpected result: %+v", result)
			}
		})
	}
}

func candidateByPath(t *testing.T, candidates []rawCandidate, path string) rawCandidate {
	t.Helper()

	for _, c := range candidates {
		if c.entry.Path == path {
			return c
		}
	}
	t.Fatalf("expected candidate for %q, got %v", path, candidatePaths(candidates))
	return rawCandidate{}
}

func candidatePaths(candidates []rawCandidate) []string {
	paths := make([]string, 0, len(candidates))
	for _, c := range candidates {
		paths = append(paths, c.entry.Path)
	}
	return paths
}

func TestAppUninstallerMetadata(t *testing.T) {
	c := NewAppUninstaller(AppTarget{BundlePath: "/Applications/Foo.app", BundleID: "com.acme.foo", Name: "Foo"})

	if c.Category() != CategoryAppUninstall {
		t.Errorf("Category() = %q, want %q", c.Category(), CategoryAppUninstall)
	}
	if c.Name() != "Uninstall Foo" {
		t.Errorf("Name() = %q, want %q", c.Name(), "Uninstall Foo")
	}
	if c.Description() == "" {
		t.Error("Description() is empty")
	}
	if c.RequiresSudo() {
		t.Error("RequiresSudo() = true, want false")
	}
	if c.DeletesWholeDomain() {
		t.Error("DeletesWholeDomain() = true, want false")
	}
	if c.Target().BundleID != "com.acme.foo" {
		t.Errorf("Target().BundleID = %q, want %q", c.Target().BundleID, "com.acme.foo")
	}
}

func TestAppUninstallerImplementsCleaner(t *testing.T) {
	var _ Cleaner = NewAppUninstaller(AppTarget{})
}

func TestFindLeftoverCandidatesMatchReasons(t *testing.T) {
	home := t.TempDir()
	library := filepath.Join(home, "Library")

	exact := createDir(t, library, "Application Support", "com.acme.editor")
	knownPath := createDir(t, library, "Application Support", "Acme Editor")
	prefix := createDir(t, library, "Caches", "com.acme.editor.ShipIt")
	nameOnly := createDir(t, library, "Logs", "acmeeditor")
	prefs := createSparseFile(t, filepath.Join(library, "Preferences"), "com.acme.editor.plist", 128)
	agent := createSparseFile(t, filepath.Join(library, "LaunchAgents"), "com.acme.editor.plist", 64)
	group := createDir(t, library, "Group Containers", "group.com.acme.editor.shared")

	unrelatedVendor := createDir(t, library, "Caches", "com.other.editor")
	// Same vendor, different product: a shared vendor prefix is not evidence.
	sameVendor := createDir(t, library, "Caches", "com.acme.launcher")
	sameVendorGroup := createDir(t, library, "Group Containers", "group.com.acme.suite")
	// Shares the target id as a plain string prefix but not as a dotted one.
	longerID := createDir(t, library, "Caches", "com.acme.editorpro")
	unrelatedName := createDir(t, library, "Caches", "Spotify")
	notAPlist := createSparseFile(t, filepath.Join(library, "Preferences"), "com.acme.editor.lockfile", 32)

	c := newTestUninstaller(home, AppTarget{
		BundlePath: "/Applications/Acme Editor.app",
		BundleID:   "com.acme.editor",
		Name:       "Acme Editor",
	})

	candidates, _, err := c.findLeftoverCandidates(t.Context(), nil)
	if err != nil {
		t.Fatalf("findLeftoverCandidates() error: %v", err)
	}

	wantReason := map[string]string{
		exact:     matchSourceExactBundleID,
		knownPath: matchSourceKnownAppPath,
		prefix:    matchSourceBundleIDPrefix,
		nameOnly:  matchSourceNameHeuristic,
		prefs:     matchSourceExactBundleID,
		agent:     matchSourceExactBundleID,
		group:     matchSourceBundleIDPrefix,
	}
	for path, want := range wantReason {
		got := candidateByPath(t, candidates, path)
		if got.reason.Source != want {
			t.Errorf("candidate %q reason = %q, want %q", path, got.reason.Source, want)
		}
		if got.reason.Detail != path {
			t.Errorf("candidate %q reason detail = %q, want the path", path, got.reason.Detail)
		}
		if got.entry.Category != CategoryAppUninstall {
			t.Errorf("candidate %q category = %q, want %q", path, got.entry.Category, CategoryAppUninstall)
		}
	}

	found := map[string]bool{}
	for _, candidate := range candidates {
		found[candidate.entry.Path] = true
	}
	for _, path := range []string{unrelatedVendor, unrelatedName, notAPlist, sameVendor, sameVendorGroup, longerID} {
		if found[path] {
			t.Errorf("did not expect candidate %q", path)
		}
	}
}

func TestFindLeftoverCandidatesGroupContainersAlwaysShared(t *testing.T) {
	home := t.TempDir()
	library := filepath.Join(home, "Library")

	group := createDir(t, library, "Group Containers", "group.com.acme.editor.shared")
	exactGroup := createDir(t, library, "Group Containers", "group.com.acme.editor")
	nonShared := createDir(t, library, "Caches", "com.acme.editor")

	c := newTestUninstaller(home, AppTarget{BundleID: "com.acme.editor", Name: "Acme Editor"})

	candidates, _, err := c.findLeftoverCandidates(t.Context(), nil)
	if err != nil {
		t.Fatalf("findLeftoverCandidates() error: %v", err)
	}

	for _, path := range []string{group, exactGroup} {
		got := candidateByPath(t, candidates, path)
		if !got.shared {
			t.Errorf("candidate %q shared = false, want true", path)
		}
	}
	if got := candidateByPath(t, candidates, exactGroup); got.reason.Source != matchSourceExactBundleID {
		t.Errorf("group container with exact bundle id reason = %q, want %q", got.reason.Source, matchSourceExactBundleID)
	}
	if got := candidateByPath(t, candidates, nonShared); got.shared {
		t.Errorf("candidate %q shared = true, want false", nonShared)
	}
}

func TestFindLeftoverCandidatesSameVendorDifferentAppIsNotACandidate(t *testing.T) {
	home := t.TempDir()
	library := filepath.Join(home, "Library")

	launcher := createDir(t, library, "Application Support", "com.acme.launcher")
	launcherPrefs := createSparseFile(t, filepath.Join(library, "Preferences"), "com.acme.launcher.plist", 64)

	c := newTestUninstaller(home, AppTarget{BundleID: "com.acme.editor", Name: "Acme Editor"})

	candidates, _, err := c.findLeftoverCandidates(t.Context(), nil)
	if err != nil {
		t.Fatalf("findLeftoverCandidates() error: %v", err)
	}

	for _, candidate := range candidates {
		if candidate.entry.Path == launcher || candidate.entry.Path == launcherPrefs {
			t.Fatalf("a sibling product sharing only the vendor prefix was offered: %q (%s)",
				candidate.entry.Path, candidate.reason.Source)
		}
	}
}

func TestFindLeftoverCandidatesIgnoresInstalledBundle(t *testing.T) {
	home := t.TempDir()
	appRoot := filepath.Join(home, "Applications")
	bundle := createTestApp(t, appRoot, "Acme Editor.app", "com.acme.editor")

	c := newTestUninstaller(home, AppTarget{
		BundlePath: bundle,
		BundleID:   "com.acme.editor",
		Name:       "Acme Editor",
	})

	candidates, _, err := c.findLeftoverCandidates(t.Context(), nil)
	if err != nil {
		t.Fatalf("findLeftoverCandidates() error: %v", err)
	}
	if len(candidates) != 0 {
		t.Fatalf("expected no leftover candidates, got %v", candidatePaths(candidates))
	}
}

func TestAppUninstallerScanAggregates(t *testing.T) {
	home := t.TempDir()
	library := filepath.Join(home, "Library")
	createDir(t, library, "Application Support", "com.acme.editor")
	createSparseFile(t, filepath.Join(library, "Preferences"), "com.acme.editor.plist", 128)

	c := newTestUninstaller(home, AppTarget{BundleID: "com.acme.editor", Name: "Acme Editor"})

	var progressCalls int
	result, err := c.Scan(t.Context(), func(p ScanProgress) {
		progressCalls++
		if p.Category != CategoryAppUninstall {
			t.Errorf("progress Category = %q, want %q", p.Category, CategoryAppUninstall)
		}
	})
	if err != nil {
		t.Fatalf("Scan() error: %v", err)
	}
	if result.TotalFiles != 2 || len(result.Entries) != 2 {
		t.Fatalf("TotalFiles = %d, entries = %d, want 2 and 2", result.TotalFiles, len(result.Entries))
	}
	if result.TotalSize != 4096+128 {
		t.Errorf("TotalSize = %d, want %d", result.TotalSize, 4096+128)
	}
	if progressCalls == 0 {
		t.Error("expected at least one progress callback")
	}
}

func TestAppUninstallerScanEmptyHomeDir(t *testing.T) {
	c := &AppUninstaller{target: AppTarget{BundleID: "com.acme.editor"}}

	result, err := c.Scan(t.Context(), nil)
	if err != nil {
		t.Fatalf("Scan() error: %v", err)
	}
	if len(result.Entries) != 0 {
		t.Errorf("expected 0 entries with empty homeDir, got %d", len(result.Entries))
	}
}

func TestAppUninstallerScanContextCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	c := NewAppUninstaller(AppTarget{BundleID: "com.acme.editor", Name: "Acme Editor"})
	if _, err := c.Scan(ctx, nil); err == nil {
		t.Fatal("expected context cancellation error")
	}
}

func TestAppUninstallerCleanDryRunAndDeletion(t *testing.T) {
	tests := []struct {
		name       string
		dryRun     bool
		wantExists bool
	}{
		{name: "dry run keeps files", dryRun: true, wantExists: true},
		{name: "execute removes files", dryRun: false, wantExists: false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			filePath := createSparseFile(t, dir, "com.acme.editor.plist", 1024)
			dirPath := filepath.Join(dir, "com.acme.editor")
			if err := os.MkdirAll(dirPath, 0o755); err != nil {
				t.Fatal(err)
			}
			createSparseFile(t, dirPath, "payload.bin", 2048)

			// A real BundlePath plus a not-running checker: a non-dry-run Clean
			// deliberately refuses when the bundle path is unknown, so this
			// test has to give it a target it can actually verify.
			c := NewAppUninstaller(AppTarget{
				BundlePath: "/Applications/Acme Editor.app",
				BundleID:   "com.acme.editor",
				Name:       "Acme Editor",
			})
			c.SetProcessChecker(&fakeProcessChecker{running: false})
			entries := []FileEntry{
				{Path: filePath, Size: 1024, Category: CategoryAppUninstall},
				{Path: dirPath, Size: 2048, IsDir: true, Category: CategoryAppUninstall},
				{Path: filepath.Join(dir, "gone"), Size: 8, Category: CategoryAppUninstall},
			}

			result, err := c.Clean(t.Context(), entries, tt.dryRun, nil)
			if err != nil {
				t.Fatalf("Clean() error: %v", err)
			}
			if result.DryRun != tt.dryRun {
				t.Errorf("DryRun = %v, want %v", result.DryRun, tt.dryRun)
			}
			if result.FilesDeleted != 3 {
				t.Errorf("FilesDeleted = %d, want 3 (missing path counts as success)", result.FilesDeleted)
			}
			if len(result.Errors) != 0 {
				t.Errorf("Errors = %v, want none", result.Errors)
			}

			_, fileErr := os.Stat(filePath)
			_, dirErr := os.Stat(dirPath)
			if tt.wantExists && (fileErr != nil || dirErr != nil) {
				t.Error("dry run must not remove anything")
			}
			if !tt.wantExists && (!os.IsNotExist(fileErr) || !os.IsNotExist(dirErr)) {
				t.Error("entries should have been deleted")
			}
		})
	}
}

func TestAppUninstallerCleanContextCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	c := NewAppUninstaller(AppTarget{BundleID: "com.acme.editor"})
	_, err := c.Clean(ctx, []FileEntry{{Path: "/tmp/file", Size: 1, Category: CategoryAppUninstall}}, false, nil)
	if err == nil {
		t.Fatal("expected context cancellation error")
	}
}

func TestDiscoverInstalledApps(t *testing.T) {
	home := t.TempDir()
	appRoot := filepath.Join(home, "Applications")
	createTestApp(t, appRoot, "Acme Editor.app", "com.acme.editor")
	createTestApp(t, appRoot, "Launcher.app", "com.acme.launcher")
	createTestApp(t, appRoot, "TextEdit.app", "com.apple.TextEdit")
	createDir(t, appRoot, "NotAnApp")
	createTestApp(t, filepath.Join(appRoot, "Acme Editor.app", "Contents", "Helpers"), "Helper.app", "com.acme.editor.helper")

	apps, err := DiscoverInstalledApps(t.Context(), []string{appRoot}, readAppBundleID)
	if err != nil {
		t.Fatalf("DiscoverInstalledApps() error: %v", err)
	}

	got := map[string]AppTarget{}
	for _, app := range apps {
		got[app.BundleID] = app
	}

	if len(got) != 2 {
		t.Fatalf("discovered %d apps, want 2: %v", len(got), got)
	}
	editor, ok := got["com.acme.editor"]
	if !ok {
		t.Fatal("expected com.acme.editor to be discovered")
	}
	if editor.Name != "Acme Editor" {
		t.Errorf("Name = %q, want %q", editor.Name, "Acme Editor")
	}
	if editor.BundlePath != filepath.Join(appRoot, "Acme Editor.app") {
		t.Errorf("BundlePath = %q, want the bundle dir", editor.BundlePath)
	}
	if _, ok := got["com.apple.TextEdit"]; ok {
		t.Error("Apple bundles must not be listed as uninstallable apps")
	}
	if _, ok := got["com.acme.editor.helper"]; ok {
		t.Error("nested helper bundles must not be listed separately")
	}
}

func TestDiscoverInstalledAppsMissingRoot(t *testing.T) {
	apps, err := DiscoverInstalledApps(t.Context(), []string{filepath.Join(t.TempDir(), "nope")}, readAppBundleID)
	if err != nil {
		t.Fatalf("DiscoverInstalledApps() error: %v", err)
	}
	if len(apps) != 0 {
		t.Errorf("expected no apps, got %v", apps)
	}
}

func TestNormalizeAppName(t *testing.T) {
	tests := []struct {
		in   string
		want string
	}{
		{"Acme Editor", "acmeeditor"},
		{"acme-editor", "acmeeditor"},
		{"Acme  Editor!", "acmeeditor"},
		{"Slack", "slack"},
		{"SlackBot", "slackbot"},
		{"", ""},
	}

	for _, tt := range tests {
		if got := normalizeAppName(tt.in); got != tt.want {
			t.Errorf("normalizeAppName(%q) = %q, want %q", tt.in, got, tt.want)
		}
	}
}

func TestLeftoverBaseName(t *testing.T) {
	tests := []struct {
		rel  string
		name string
		want string
	}{
		{"Caches", "com.acme.editor", "com.acme.editor"},
		{"Preferences", "com.acme.editor.plist", "com.acme.editor"},
		{"Preferences", "com.acme.editor.lockfile", ""},
		{"LaunchAgents", "com.acme.editor.plist", "com.acme.editor"},
		{"Saved Application State", "com.acme.editor.savedState", "com.acme.editor"},
		{"Saved Application State", "com.acme.editor", ""},
		{"Group Containers", "group.com.acme.suite", "com.acme.suite"},
	}

	for _, tt := range tests {
		if got := leftoverBaseName(tt.rel, tt.name); got != tt.want {
			t.Errorf("leftoverBaseName(%q, %q) = %q, want %q", tt.rel, tt.name, got, tt.want)
		}
	}
}

// The .app bundle is a removal candidate in its own right: without it an
// "uninstall" would only sweep up the traces and leave the application itself
// installed. It is the exact resolved target, so it scores at the top of the
// evidence table and lands in Safe.
func TestScanIncludesAppBundleAsCandidate(t *testing.T) {
	home := t.TempDir()
	library := filepath.Join(home, "Library")
	leftover := createDir(t, library, "Application Support", "com.acme.editor")
	bundle := createTestApp(t, filepath.Join(home, "Applications"), "Acme Editor.app", "com.acme.editor")

	c := newTestUninstaller(home, AppTarget{
		BundlePath: bundle,
		BundleID:   "com.acme.editor",
		Name:       "Acme Editor",
	})

	result, err := c.Scan(t.Context(), nil)
	if err != nil {
		t.Fatalf("Scan() error: %v", err)
	}

	var bundleEntry *FileEntry
	for i, entry := range result.Entries {
		if entry.Path == bundle {
			bundleEntry = &result.Entries[i]
		}
	}
	if bundleEntry == nil {
		t.Fatalf("Scan entries %v do not include the bundle %q", entryPaths(result.Entries), bundle)
	}
	if !bundleEntry.IsDir {
		t.Error("bundle entry IsDir = false, want true: a .app is a directory")
	}
	if bundleEntry.Size != 4096 {
		t.Errorf("bundle entry Size = %d, want the size fetcher's 4096", bundleEntry.Size)
	}
	if bundleEntry.Category != CategoryAppUninstall {
		t.Errorf("bundle entry Category = %q, want %q", bundleEntry.Category, CategoryAppUninstall)
	}

	got, ok := c.ExplainCandidate(*bundleEntry)
	if !ok {
		t.Fatal("the bundle entry was not explained: it must go through the same scoring pipeline")
	}
	if got.Band != ConfidenceSafe {
		t.Errorf("bundle Band = %q, want %q", got.Band, ConfidenceSafe)
	}
	if got.Score != weightAppBundleItself || len(got.Reasons) != 1 || got.Reasons[0].Source != matchSourceAppBundleItself {
		t.Errorf("bundle evidence = %+v, want the single source %q at weight %d",
			got, matchSourceAppBundleItself, weightAppBundleItself)
	}
	if got.Reasons[0].Detail != bundle {
		t.Errorf("bundle reason detail = %q, want the path", got.Reasons[0].Detail)
	}
	if got.Shared || got.ContainerData {
		t.Errorf("bundle flags = %+v, want neither shared nor container data", got)
	}

	// The leftovers are still there: the bundle is an addition, not a swap.
	if _, ok := c.ExplainCandidate(FileEntry{Path: leftover}); !ok {
		t.Errorf("leftover %q disappeared from the scan", leftover)
	}
	// And it is listed exactly once.
	var count int
	for _, entry := range result.Entries {
		if entry.Path == bundle {
			count++
		}
	}
	if count != 1 {
		t.Errorf("bundle listed %d times, want exactly 1", count)
	}
}

func TestAppBundleCandidate(t *testing.T) {
	home := t.TempDir()
	bundle := createTestApp(t, filepath.Join(home, "Applications"), "Acme Editor.app", "com.acme.editor")
	sizer := func(context.Context, string) (int64, error) { return 8192, nil }

	t.Run("no bundle path", func(t *testing.T) {
		if _, ok := appBundleCandidate(t.Context(), AppTarget{BundleID: "com.acme.editor"}, sizer); ok {
			t.Error("ok = true for a target with no bundle path, want false")
		}
	})

	t.Run("bundle not on disk", func(t *testing.T) {
		target := AppTarget{BundlePath: filepath.Join(home, "Applications", "Gone.app")}
		if _, ok := appBundleCandidate(t.Context(), target, sizer); ok {
			t.Error("ok = true for a bundle that is not on disk, want false")
		}
	})

	t.Run("size fetcher failure still yields a candidate", func(t *testing.T) {
		failing := func(context.Context, string) (int64, error) { return 0, errors.New("du exploded") }
		got, ok := appBundleCandidate(t.Context(), AppTarget{BundlePath: bundle}, failing)
		if !ok {
			t.Fatal("ok = false; an unmeasurable bundle must still be offered for removal")
		}
		if got.entry.Path != bundle {
			t.Errorf("entry path = %q, want %q", got.entry.Path, bundle)
		}
	})

	got, ok := appBundleCandidate(t.Context(), AppTarget{BundlePath: bundle}, sizer)
	if !ok {
		t.Fatal("ok = false for a real bundle")
	}
	if got.entry.Size != 8192 {
		t.Errorf("entry size = %d, want the fetcher's 8192", got.entry.Size)
	}
	if got.reason.Source != matchSourceAppBundleItself || got.reason.Weight != weightAppBundleItself {
		t.Errorf("reason = %+v, want %q at %d", got.reason, matchSourceAppBundleItself, weightAppBundleItself)
	}
	if got.shared || got.isContainerData {
		t.Errorf("candidate flags = %+v, want neither shared nor container data", got)
	}
}

func TestCleanRemovesAppBundleWhenWritable(t *testing.T) {
	home := t.TempDir()
	bundle := createTestApp(t, filepath.Join(home, "Applications"), "Acme Editor.app", "com.acme.editor")
	leftover := createDir(t, filepath.Join(home, "Library"), "Application Support", "com.acme.editor")

	c := newTestUninstaller(home, AppTarget{
		BundlePath: bundle,
		BundleID:   "com.acme.editor",
		Name:       "Acme Editor",
	})
	c.SetProcessChecker(&fakeProcessChecker{running: false})

	scanned, err := c.Scan(t.Context(), nil)
	if err != nil {
		t.Fatalf("Scan() error: %v", err)
	}

	result, err := c.Clean(t.Context(), scanned.Entries, false, nil)
	if err != nil {
		t.Fatalf("Clean() error: %v", err)
	}
	if len(result.Errors) != 0 {
		t.Fatalf("Errors = %v, want none", result.Errors)
	}
	if result.Skipped {
		t.Errorf("Skipped = true (%q), want false", result.SkipReason)
	}
	if result.FilesDeleted != len(scanned.Entries) {
		t.Errorf("FilesDeleted = %d, want %d", result.FilesDeleted, len(scanned.Entries))
	}
	for _, path := range []string{bundle, leftover} {
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Errorf("%q should have been deleted (stat err = %v)", path, err)
		}
	}
}

// A bundle the current user cannot remove (the /Applications-owned-by-root
// case, simulated with a read-only parent directory) is reported as a per-entry
// error with an actionable message, and the leftovers are preserved: wiping the
// settings of an app that stays installed resets it rather than uninstalling
// it. It is still not a Skipped result -- "skipped" is reserved for the
// running-app refusal -- and every preserved leftover carries its own reason.
func TestCleanPreservesLeftoversWhenAppBundleCannotBeRemoved(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("running as root: no path is unwritable")
	}

	for _, dryRun := range []bool{false, true} {
		t.Run(fmt.Sprintf("dryRun=%v", dryRun), func(t *testing.T) {
			home := t.TempDir()
			appRoot := filepath.Join(home, "Applications")
			bundle := createTestApp(t, appRoot, "Acme Editor.app", "com.acme.editor")
			leftover := createDir(t, filepath.Join(home, "Library"), "Application Support", "com.acme.editor")
			prefs := createSparseFile(t, filepath.Join(home, "Library", "Preferences"), "com.acme.editor.plist", 64)

			c := newTestUninstaller(home, AppTarget{
				BundlePath: bundle,
				BundleID:   "com.acme.editor",
				Name:       "Acme Editor",
			})
			c.SetProcessChecker(&fakeProcessChecker{running: false})

			scanned, err := c.Scan(t.Context(), nil)
			if err != nil {
				t.Fatalf("Scan() error: %v", err)
			}
			if len(scanned.Entries) != 3 {
				t.Fatalf("expected bundle + 2 leftovers, got %v", scanned.Entries)
			}
			// Put the bundle last: it must be handled first regardless of order.
			entries := append(scanned.Entries[1:], scanned.Entries[0])

			// Removing a directory entry needs write permission on its *parent*,
			// so locking appRoot is what makes the bundle unremovable. Restored
			// on cleanup so t.TempDir() can clean itself up.
			if err := os.Chmod(appRoot, 0o555); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = os.Chmod(appRoot, 0o755) })

			result, err := c.Clean(t.Context(), entries, dryRun, nil)
			if err != nil {
				t.Fatalf("Clean() error: %v", err)
			}

			if result.Skipped {
				t.Errorf("Skipped = true (%q); a permission failure is not a skip", result.SkipReason)
			}
			if result.FilesDeleted != 0 || result.BytesFreed != 0 {
				t.Errorf("FilesDeleted = %d, BytesFreed = %d, want nothing reported as removed",
					result.FilesDeleted, result.BytesFreed)
			}
			if len(result.Errors) != 3 {
				t.Fatalf("Errors = %v, want the bundle failure plus one per preserved leftover", result.Errors)
			}

			var fixErr *PermissionFixError
			if !errors.As(result.Errors[0], &fixErr) {
				t.Fatalf("first error = %q, want a *PermissionFixError for the bundle", result.Errors[0])
			}
			if fixErr.Path != bundle {
				t.Errorf("PermissionFixError.Path = %q, want %q", fixErr.Path, bundle)
			}
			if want := "sudo rm -rf " + shellQuote(bundle); fixErr.Command != want {
				t.Errorf("Command = %q, want %q", fixErr.Command, want)
			}
			for _, e := range result.Errors[1:] {
				if !strings.Contains(e.Error(), "preserving") || !strings.Contains(e.Error(), "still installed") {
					t.Errorf("leftover error = %q, want it to say the file was preserved and why", e)
				}
				// Kept, not failed -- and with the command that finishes the
				// uninstall once the bundle's own sudo command has run.
				var kept *PreservedError
				if !errors.As(e, &kept) {
					t.Errorf("leftover error = %q, want a *PreservedError", e)
					continue
				}
				if kept.Path != leftover && kept.Path != prefs {
					t.Errorf("PreservedError.Path = %q, want one of the leftovers", kept.Path)
				}
				if want := "rm -rf " + shellQuote(kept.Path); kept.Command != want {
					t.Errorf("PreservedError.Command = %q, want %q", kept.Command, want)
				}
			}

			for _, path := range []string{bundle, leftover, prefs} {
				if _, err := os.Stat(path); err != nil {
					t.Errorf("%q must still be on disk: %v", path, err)
				}
			}
		})
	}
}

// When the user deliberately deselected the bundle, cleaning only the leftovers
// of an app that stays installed is an explicit choice and is honored.
func TestCleanRemovesLeftoversWhenBundleNotSelected(t *testing.T) {
	home := t.TempDir()
	bundle := createTestApp(t, filepath.Join(home, "Applications"), "Acme Editor.app", "com.acme.editor")
	leftover := createDir(t, filepath.Join(home, "Library"), "Application Support", "com.acme.editor")

	c := newTestUninstaller(home, AppTarget{BundlePath: bundle, BundleID: "com.acme.editor", Name: "Acme Editor"})
	c.SetProcessChecker(&fakeProcessChecker{running: false})

	scanned, err := c.Scan(t.Context(), nil)
	if err != nil {
		t.Fatalf("Scan() error: %v", err)
	}
	var leftovers []FileEntry
	for _, e := range scanned.Entries {
		if e.Path != bundle {
			leftovers = append(leftovers, e)
		}
	}

	result, err := c.Clean(t.Context(), leftovers, false, nil)
	if err != nil {
		t.Fatalf("Clean() error: %v", err)
	}
	if len(result.Errors) != 0 {
		t.Fatalf("Errors = %v, want none", result.Errors)
	}
	if _, err := os.Stat(leftover); !os.IsNotExist(err) {
		t.Errorf("leftover should have been removed (stat err = %v)", err)
	}
	if _, err := os.Stat(bundle); err != nil {
		t.Errorf("an unselected bundle must be left alone: %v", err)
	}
}

// An immutable file inside the bundle (chflags uchg) cannot be unlinked whatever
// the permission bits say. The preflight must catch it before os.RemoveAll
// starts, so nothing in the bundle is touched and the leftovers are preserved.
func TestCleanRefusesBundleWithImmutableFileWithoutPartialRemoval(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("running as root")
	}

	home := t.TempDir()
	bundle := createTestApp(t, filepath.Join(home, "Applications"), "Acme Editor.app", "com.acme.editor")
	leftover := createDir(t, filepath.Join(home, "Library"), "Application Support", "com.acme.editor")
	binary := filepath.Join(bundle, "Contents", "MacOS", "Acme Editor")
	if err := os.MkdirAll(filepath.Dir(binary), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(binary, []byte("bin"), 0o755); err != nil {
		t.Fatal(err)
	}
	locked := filepath.Join(bundle, "Contents", "Resources", "locked.dat")
	if err := os.MkdirAll(filepath.Dir(locked), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(locked, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Chflags(locked, bsdFlagUserImmutable); err != nil {
		t.Skipf("chflags not supported here: %v", err)
	}
	t.Cleanup(func() { _ = syscall.Chflags(locked, 0) })

	c := newTestUninstaller(home, AppTarget{BundlePath: bundle, BundleID: "com.acme.editor", Name: "Acme Editor"})
	c.SetProcessChecker(&fakeProcessChecker{running: false})

	scanned, err := c.Scan(t.Context(), nil)
	if err != nil {
		t.Fatalf("Scan() error: %v", err)
	}
	result, err := c.Clean(t.Context(), scanned.Entries, false, nil)
	if err != nil {
		t.Fatalf("Clean() error: %v", err)
	}

	var fixErr *PermissionFixError
	if len(result.Errors) == 0 || !errors.As(result.Errors[0], &fixErr) {
		t.Fatalf("Errors = %v, want a *PermissionFixError for the bundle first", result.Errors)
	}
	for _, path := range []string{binary, locked, filepath.Join(bundle, "Contents", "Info.plist"), leftover} {
		if _, err := os.Stat(path); err != nil {
			t.Errorf("%q was removed; the bundle must be left intact and the leftovers preserved: %v", path, err)
		}
	}
}

// TestCleanReportsPermissionErrorForNestedBundleFileWithoutBlockingLeftovers
// covers the case a real run hit: os.RemoveAll can fail on a file buried
// several levels inside the bundle (here Contents/_CodeSignature/CodeResources,
// mirroring a real app's code signature) rather than on the bundle's own
// parent directory, as the sibling test above does. The failing path *inside*
// the returned error is the nested file, not BundlePath -- describeRemovalError
// must still recognize this as the bundle-removal case (it matches on
// entry.Path, the top-level Scan entry for the whole bundle, not on which
// path os.RemoveAll happened to name in its error) and produce the same
// actionable PermissionFixError rather than a bare "permission denied".
func TestCleanReportsPermissionErrorForNestedBundleFileWithoutBlockingLeftovers(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("running as root: no path is unwritable")
	}

	home := t.TempDir()
	appRoot := filepath.Join(home, "Applications")
	bundle := createTestApp(t, appRoot, "Acme Editor.app", "com.acme.editor")

	codeSigDir := filepath.Join(bundle, "Contents", "_CodeSignature")
	if err := os.MkdirAll(codeSigDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(codeSigDir, "CodeResources"), []byte("sig"), 0o644); err != nil {
		t.Fatal(err)
	}

	c := newTestUninstaller(home, AppTarget{
		BundlePath: bundle,
		BundleID:   "com.acme.editor",
		Name:       "Acme Editor",
	})
	c.SetProcessChecker(&fakeProcessChecker{running: false})

	scanned, err := c.Scan(t.Context(), nil)
	if err != nil {
		t.Fatalf("Scan() error: %v", err)
	}

	// Unlike the sibling test, appRoot and the bundle itself stay writable --
	// only _CodeSignature loses write permission, so os.RemoveAll gets all
	// the way down to CodeResources before it fails.
	if err := os.Chmod(codeSigDir, 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(codeSigDir, 0o755) })

	result, err := c.Clean(t.Context(), scanned.Entries, false, nil)
	if err != nil {
		t.Fatalf("Clean() error: %v", err)
	}

	if len(result.Errors) != 1 {
		t.Fatalf("Errors = %v, want exactly one (the bundle)", result.Errors)
	}
	// The preflight refuses before os.RemoveAll starts, so the bundle is not
	// left half-deleted: everything outside _CodeSignature is still there.
	if _, err := os.Stat(filepath.Join(bundle, "Contents", "Info.plist")); err != nil {
		t.Errorf("Info.plist was removed although the bundle could not be removed as a whole: %v", err)
	}

	var fixErr *PermissionFixError
	if !errors.As(result.Errors[0], &fixErr) {
		t.Fatalf("errors.As(*PermissionFixError) = false, got %q -- the nested failing path must not defeat the bundle-level match", result.Errors[0])
	}
	if fixErr.Path != bundle {
		t.Errorf("Path = %q, want the bundle path %q, not the nested file that actually failed", fixErr.Path, bundle)
	}
	wantCommand := "sudo rm -rf " + shellQuote(bundle)
	if fixErr.Command != wantCommand {
		t.Errorf("Command = %q, want %q", fixErr.Command, wantCommand)
	}
}

// TestAppUninstallerImplementsSizeGrowthGuard pins the opt-in itself: the
// review screen only re-measures for cleaners that implement the interface.
func TestAppUninstallerImplementsSizeGrowthGuard(t *testing.T) {
	var c any = NewAppUninstaller(AppTarget{Name: "Slack"})
	if _, ok := c.(SizeGrowthGuard); !ok {
		t.Fatal("AppUninstaller must implement SizeGrowthGuard")
	}
	if got := NewAppUninstaller(AppTarget{}).ReconfirmGrowthThreshold(); got != 100*1024*1024 {
		t.Errorf("threshold = %d, want 100 MiB", got)
	}
}

func TestAppUninstallerRevalidateEntrySize(t *testing.T) {
	dir := t.TempDir()
	filePath := createSparseFile(t, dir, "com.acme.editor.plist", 4096)
	dirPath := createDir(t, dir, "Application Support", "Acme Editor")
	createAllocatedFile(t, dirPath, "payload.bin", 8192)

	// The real fetcher, so the directory branch matches Scan's own du-based
	// measurement rather than a stub's idea of it.
	c := NewAppUninstaller(AppTarget{Name: "Acme Editor"})

	fileSize, err := c.RevalidateEntrySize(t.Context(), FileEntry{Path: filePath})
	if err != nil {
		t.Fatalf("file RevalidateEntrySize() error: %v", err)
	}
	if fileSize != 4096 {
		t.Errorf("file size = %d, want 4096", fileSize)
	}

	dirSize, err := c.RevalidateEntrySize(t.Context(), FileEntry{Path: dirPath, IsDir: true})
	if err != nil {
		t.Fatalf("directory RevalidateEntrySize() error: %v", err)
	}
	if dirSize < 8192 {
		t.Errorf("directory size = %d, want at least 8192", dirSize)
	}
}

// TestAppUninstallerRevalidateEntrySizeDetectsGrowth is the reason the guard
// exists: a still-running target can write gigabytes into its own support
// folder while the user sits on the review screen, and the re-measurement must
// report the new size so the caller can compare it against the threshold and
// ask again.
func TestAppUninstallerRevalidateEntrySizeDetectsGrowth(t *testing.T) {
	const scanned = int64(16 * 1024)

	// Scripted fetcher instead of writing 100+ MiB to disk: the first call is
	// what Scan saw, the second is the app-grew-since-then measurement.
	var calls int
	grown := scanned + sensitiveSizeGrowthThreshold + 1
	c := NewAppUninstaller(AppTarget{Name: "Acme Editor"})
	c.pathSizeFetcher = func(context.Context, string) (int64, error) {
		calls++
		if calls == 1 {
			return scanned, nil
		}
		return grown, nil
	}

	entry := FileEntry{Path: filepath.Join(t.TempDir(), "Acme Editor"), IsDir: true}

	first, err := c.RevalidateEntrySize(t.Context(), entry)
	if err != nil {
		t.Fatalf("first RevalidateEntrySize() error: %v", err)
	}
	if first != scanned {
		t.Fatalf("first size = %d, want %d", first, scanned)
	}

	second, err := c.RevalidateEntrySize(t.Context(), entry)
	if err != nil {
		t.Fatalf("second RevalidateEntrySize() error: %v", err)
	}
	if growth := second - first; growth < c.ReconfirmGrowthThreshold() {
		t.Errorf("growth = %d, want at least the reconfirmation threshold %d",
			growth, c.ReconfirmGrowthThreshold())
	}
}

func TestAppUninstallerRevalidateEntrySizeHonorsCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	_, err := NewAppUninstaller(AppTarget{}).RevalidateEntrySize(ctx, FileEntry{Path: t.TempDir(), IsDir: true})
	if err == nil {
		t.Fatal("expected context cancellation error")
	}
}

func entryPaths(entries []FileEntry) []string {
	paths := make([]string, 0, len(entries))
	for _, entry := range entries {
		paths = append(paths, entry.Path)
	}
	return paths
}

// Real-world shapes found on a developer Mac: Ollama ("com.electron.ollama")
// next to Docker Desktop's "com.electron.dockerdesktop.plist"; VS Code
// ("com.microsoft.VSCode") next to Windows App's container; two installed apps
// both named "Steam". None of the other app's data may be offered.
func TestFindLeftoverCandidatesNeverClaimsAnotherInstalledApp(t *testing.T) {
	home := t.TempDir()
	library := filepath.Join(home, "Library")

	own := createSparseFile(t, filepath.Join(library, "Preferences"), "com.electron.ollama.plist", 64)
	// Vendors are not consistent about case; APFS does not care.
	ownOddCase := createDir(t, library, "Caches", "COM.Electron.Ollama")
	ownHelper := createDir(t, library, "Caches", "com.electron.ollama.ShipIt")
	docker := createSparseFile(t, filepath.Join(library, "Preferences"), "com.electron.dockerdesktop.plist", 64)
	// Another installed app whose id extends the target's.
	pluginApp := createDir(t, library, "Application Support", "com.electron.ollama.studio")
	pluginAppHelper := createDir(t, library, "Caches", "com.electron.ollama.studio.helper")
	// A directory named after both the target and another installed app.
	sharedName := createDir(t, library, "Application Support", "Ollama")

	target := AppTarget{BundlePath: "/Applications/Ollama.app", BundleID: "com.electron.ollama", Name: "Ollama"}
	c := newTestUninstaller(home, target)
	others := []AppTarget{
		{BundlePath: "/Applications/Docker.app", BundleID: "com.electron.dockerdesktop", Name: "Docker"},
		{BundlePath: "/Applications/Ollama Studio.app", BundleID: "com.electron.ollama.studio", Name: "Ollama Studio"},
		{BundlePath: "/Users/x/Applications/Ollama.app", BundleID: "dev.wrapper.ollama", Name: "Ollama"},
	}

	candidates, _, err := c.findLeftoverCandidates(t.Context(), others)
	if err != nil {
		t.Fatalf("findLeftoverCandidates() error: %v", err)
	}

	want := map[string]string{
		own:        matchSourceExactBundleID,
		ownOddCase: matchSourceExactBundleID,
		ownHelper:  matchSourceBundleIDPrefix,
	}
	for path, source := range want {
		if got := candidateByPath(t, candidates, path); got.reason.Source != source {
			t.Errorf("candidate %q reason = %q, want %q", path, got.reason.Source, source)
		}
	}
	for _, candidate := range candidates {
		switch candidate.entry.Path {
		case docker, pluginApp, pluginAppHelper, sharedName:
			t.Errorf("another installed app's data was offered: %q (%s)", candidate.entry.Path, candidate.reason.Source)
		}
	}
}

// du exits non-zero as soon as any part of the tree is unreadable, while still
// printing a total for the rest. That is what macOS privacy protection does to
// another app's ~/Library/Containers/<id>/Data, simulated here with chmod 000.
func TestGetPathSizeBestEffortKeepsPartialTotal(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("running as root: nothing is unreadable")
	}

	root := t.TempDir()
	createAllocatedFile(t, root, "readable.bin", 64*1024)
	locked := createDir(t, root, "Data")
	createAllocatedFile(t, locked, "hidden.bin", 64*1024)
	if err := os.Chmod(locked, 0o000); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(locked, 0o755) })

	if _, err := getPathSize(t.Context(), root); err == nil {
		t.Fatal("fixture invalid: getPathSize should fail on a partly unreadable tree")
	}

	size, err := getPathSizeBestEffort(t.Context(), root)
	var partial *PartialSizeError
	if !errors.As(err, &partial) {
		t.Fatalf("err = %v, want *PartialSizeError", err)
	}
	if size <= 0 || partial.Size != size {
		t.Errorf("size = %d, partial.Size = %d, want the same positive lower bound", size, partial.Size)
	}
	if partial.Path != root || !strings.Contains(partial.Reason, "Data") {
		t.Errorf("partial = %+v, want the path and du's complaint about Data", partial)
	}

	fullSize, err := getPathSizeBestEffort(t.Context(), filepath.Join(root, "readable.bin"))
	if err != nil || fullSize <= 0 {
		t.Errorf("readable path: size = %d, err = %v, want a size and no error", fullSize, err)
	}
	if _, err := getPathSizeBestEffort(t.Context(), filepath.Join(root, "missing")); err == nil || errors.As(err, &partial) {
		t.Errorf("missing path: err = %v, want a plain error (no total at all)", err)
	}
}

// A leftover that can only be partly measured is offered with its partial
// size and a warning; one that cannot be measured at all is left out, also
// with a warning. Neither disappears silently.
func TestScanWarnsInsteadOfSilentlyDroppingUnmeasurableLeftovers(t *testing.T) {
	home := t.TempDir()
	library := filepath.Join(home, "Library")
	partlyReadable := createDir(t, library, "Containers", "com.acme.editor")
	unmeasurable := createDir(t, library, "Application Support", "com.acme.editor")
	fine := createDir(t, library, "Caches", "com.acme.editor")

	bundle := createTestApp(t, filepath.Join(home, "Applications"), "Acme Editor.app", "com.acme.editor")
	c := newTestUninstaller(home, AppTarget{BundlePath: bundle, BundleID: "com.acme.editor", Name: "Acme Editor"})
	c.pathSizeFetcher = func(_ context.Context, path string) (int64, error) {
		switch path {
		case partlyReadable:
			return 44 * 1024, &PartialSizeError{Path: path, Size: 44 * 1024, Reason: "du: Data: Operation not permitted"}
		case unmeasurable:
			return 0, errors.New("du: boom")
		default:
			return 4096, nil
		}
	}

	result, err := c.Scan(t.Context(), nil)
	if err != nil {
		t.Fatalf("Scan() error: %v", err)
	}

	sizes := map[string]int64{}
	for _, e := range result.Entries {
		sizes[e.Path] = e.Size
	}
	if got, ok := sizes[partlyReadable]; !ok || got != 44*1024 {
		t.Errorf("partly readable leftover: offered = %v, size = %d, want offered with its partial size", ok, got)
	}
	if _, ok := sizes[unmeasurable]; ok {
		t.Errorf("unmeasurable leftover %q was offered", unmeasurable)
	}
	if _, ok := sizes[fine]; !ok {
		t.Errorf("measurable leftover %q missing", fine)
	}

	var warnings []string
	for _, e := range result.Errors {
		warnings = append(warnings, e.Error())
	}
	joined := strings.Join(warnings, "\n")
	for _, want := range []string{partlyReadable, "lower bound", "Full Disk Access", unmeasurable, "left out"} {
		if !strings.Contains(joined, want) {
			t.Errorf("scan warnings %q do not mention %q", warnings, want)
		}
	}
	if len(warnings) != 2 {
		t.Errorf("got %d warnings, want exactly one per affected leftover: %q", len(warnings), warnings)
	}

	// The confirm-time size guard must accept the same lower bound rather than
	// aborting the whole uninstall over an entry the user already chose.
	got, err := c.RevalidateEntrySize(t.Context(), FileEntry{Path: partlyReadable, IsDir: true})
	if err != nil || got != 44*1024 {
		t.Errorf("RevalidateEntrySize() = (%d, %v), want (%d, nil)", got, err, 44*1024)
	}
}

// The bundle itself keeps the partial measurement too instead of falling back
// to the directory's tiny Lstat size.
func TestAppBundleCandidateUsesPartialSize(t *testing.T) {
	bundle := createTestApp(t, t.TempDir(), "Acme Editor.app", "com.acme.editor")
	fetcher := func(_ context.Context, path string) (int64, error) {
		return 123 << 20, &PartialSizeError{Path: path, Size: 123 << 20}
	}
	got, ok := appBundleCandidate(t.Context(), AppTarget{BundlePath: bundle}, fetcher)
	if !ok {
		t.Fatal("bundle candidate missing")
	}
	if got.entry.Size != 123<<20 {
		t.Errorf("size = %d, want the partial measurement %d", got.entry.Size, 123<<20)
	}
}

// Visual Studio Code.app calls itself "Code" (CFBundleName) and keeps its
// user data in "Application Support/Code" -- found on a real macOS 15 VM,
// where uninstalling it left that 21 MB folder behind.
func TestFindLeftoverCandidatesMatchesBundleAltNames(t *testing.T) {
	home := t.TempDir()
	library := filepath.Join(home, "Library")
	support := createDir(t, library, "Application Support", "Code")
	logs := createDir(t, library, "Logs", "Code")
	// Alt names are only evidence in name-keyed roots.
	containers := createDir(t, library, "Containers", "Code")
	// Generic executable names are never evidence.
	generic := createDir(t, library, "Application Support", "Electron")
	// Another installed app with that very name owns the folder instead.
	otherOwned := createDir(t, library, "Caches", "Cursor")

	c := newTestUninstaller(home, AppTarget{
		BundlePath: "/Applications/Visual Studio Code.app",
		BundleID:   "com.microsoft.VSCode",
		Name:       "Visual Studio Code",
	})
	var gotPlist string
	c.bundleNamesReader = func(_ context.Context, path string) []string {
		gotPlist = path
		return []string{"Code", "Code", "Electron", "Visual Studio Code", "Cursor", "  "}
	}
	others := []AppTarget{{BundlePath: "/Applications/Cursor.app", BundleID: "com.todesktop.cursor", Name: "Cursor"}}

	candidates, _, err := c.findLeftoverCandidates(t.Context(), others)
	if err != nil {
		t.Fatalf("findLeftoverCandidates() error: %v", err)
	}
	if want := "/Applications/Visual Studio Code.app/Contents/Info.plist"; gotPlist != want {
		t.Errorf("bundleNamesReader got %q, want %q", gotPlist, want)
	}
	for _, path := range []string{support, logs} {
		if got := candidateByPath(t, candidates, path); got.reason.Source != matchSourceKnownAppPath {
			t.Errorf("candidate %q reason = %q, want %q", path, got.reason.Source, matchSourceKnownAppPath)
		}
	}
	for _, path := range []string{containers, generic, otherOwned} {
		for _, cand := range candidates {
			if cand.entry.Path == path {
				t.Errorf("did not expect candidate %q", path)
			}
		}
	}
}

// Google Chrome keeps its profile in "Application Support/Google/Chrome" and
// its cache in "Caches/Google/Chrome": one level below a vendor folder that
// other Google products share.
func TestFindLeftoverCandidatesMatchesAppFolderInsideVendorFolder(t *testing.T) {
	home := t.TempDir()
	library := filepath.Join(home, "Library")
	profile := createDir(t, library, "Application Support", "Google", "Chrome")
	cache := createDir(t, library, "Caches", "Google", "Chrome")
	byID := createDir(t, library, "Logs", "Google", "com.google.Chrome")
	sibling := createDir(t, library, "Application Support", "Google", "Chrome Canary")
	otherProduct := createDir(t, library, "Application Support", "Google", "DriveFS")
	vendorDir := filepath.Join(library, "Application Support", "Google")
	// Identifier-keyed roots never nest by vendor.
	notNestingRoot := createDir(t, library, "Containers", "Google", "Chrome")

	c := newTestUninstaller(home, AppTarget{
		BundlePath: "/Applications/Google Chrome.app",
		BundleID:   "com.google.Chrome",
		Name:       "Google Chrome",
	})
	c.bundleNamesReader = func(context.Context, string) []string {
		return []string{"Chrome", "Google Chrome"}
	}

	candidates, _, err := c.findLeftoverCandidates(t.Context(), nil)
	if err != nil {
		t.Fatalf("findLeftoverCandidates() error: %v", err)
	}

	want := map[string]string{
		profile: matchSourceKnownAppPath,
		cache:   matchSourceKnownAppPath,
		byID:    matchSourceExactBundleID,
	}
	for path, source := range want {
		got := candidateByPath(t, candidates, path)
		if got.reason.Source != source {
			t.Errorf("candidate %q reason = %q, want %q", path, got.reason.Source, source)
		}
		if conf := scoreCandidate([]MatchReason{got.reason}, confidenceFlags{}); path != byID && conf.IsSafe() {
			t.Errorf("candidate %q scored Safe; a vendor-nested name match must need a human look", path)
		}
	}
	for _, path := range []string{sibling, otherProduct, vendorDir, notNestingRoot} {
		for _, cand := range candidates {
			if cand.entry.Path == path {
				t.Errorf("did not expect candidate %q", path)
			}
		}
	}
}

func TestBundleIDVendor(t *testing.T) {
	cases := map[string]string{
		"com.google.Chrome":   "google",
		"org.mozilla.firefox": "mozilla",
		"com.apple.Safari":    "",
		"com.single":          "",
		"":                    "",
		"com..broken":         "",
	}
	for id, want := range cases {
		if got := bundleIDVendor(id); got != want {
			t.Errorf("bundleIDVendor(%q) = %q, want %q", id, got, want)
		}
	}
}

func TestReadBundleNamesReadsInfoPlist(t *testing.T) {
	dir := t.TempDir()
	plist := filepath.Join(dir, "Info.plist")
	content := `<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0"><dict>
<key>CFBundleName</key><string>Code</string>
<key>CFBundleExecutable</key><string>Electron</string>
</dict></plist>`
	if err := os.WriteFile(plist, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	got := readBundleNames(t.Context(), plist)
	if strings.Join(got, ",") != "Code,Electron" {
		t.Errorf("readBundleNames() = %v, want [Code Electron]", got)
	}
	if got := readBundleNames(t.Context(), filepath.Join(dir, "missing.plist")); len(got) != 0 {
		t.Errorf("readBundleNames(missing) = %v, want none", got)
	}
}

// A sandboxed App Store app files its App Group, and the containers of login
// items whose identifier carries the Team ID, under "<TeamID>.<identifier>"
// (CleanMyMac from the App Store, signed by S8EX82NJP6). Only the target's
// own Team ID is stripped, and the identifier behind it must still match.
func TestFindLeftoverCandidatesMatchesTeamIDPrefixedContainers(t *testing.T) {
	home := t.TempDir()
	library := filepath.Join(home, "Library")
	group := createDir(t, library, "Group Containers", "S8EX82NJP6.com.macpaw.CleanMyMac-mas")
	helper := createDir(t, library, "Containers", "S8EX82NJP6.com.macpaw.CleanMyMac-mas.HealthMonitor")
	// The vendor's other product under the same Team ID.
	otherProduct := createDir(t, library, "Group Containers", "S8EX82NJP6.com.macpaw.CleanMyMac5.CLI")
	// Same identifier, different signer: not the target's group.
	otherTeam := createDir(t, library, "Group Containers", "ABCDE12345.com.macpaw.CleanMyMac-mas")
	// Name-keyed roots never carry a Team ID prefix.
	notPrefixRoot := createDir(t, library, "Application Support", "S8EX82NJP6.com.macpaw.CleanMyMac-mas")

	c := newTestUninstaller(home, AppTarget{
		BundlePath: "/Applications/CleanMyMac_5_MAS.app",
		BundleID:   "com.macpaw.CleanMyMac-mas",
		Name:       "CleanMyMac_5_MAS",
	})
	var gotBundle string
	c.teamIDReader = func(_ context.Context, bundlePath string) string {
		gotBundle = bundlePath
		return "S8EX82NJP6"
	}

	candidates, _, err := c.findLeftoverCandidates(t.Context(), nil)
	if err != nil {
		t.Fatalf("findLeftoverCandidates() error: %v", err)
	}
	if gotBundle != "/Applications/CleanMyMac_5_MAS.app" {
		t.Errorf("teamIDReader got %q, want the bundle path", gotBundle)
	}

	gotGroup := candidateByPath(t, candidates, group)
	if gotGroup.reason.Source != matchSourceExactBundleID || !gotGroup.shared {
		t.Errorf("group candidate = %+v, want exact bundle id and shared", gotGroup)
	}
	if conf := scoreCandidate([]MatchReason{gotGroup.reason}, confidenceFlags{Shared: true}); conf.Band != ConfidenceCaution {
		t.Errorf("group band = %q, want %q", conf.Band, ConfidenceCaution)
	}

	gotHelper := candidateByPath(t, candidates, helper)
	if gotHelper.reason.Source != matchSourceBundleIDPrefix || !gotHelper.isContainerData {
		t.Errorf("helper candidate = %+v, want bundle id prefix and container data", gotHelper)
	}

	for _, path := range []string{otherProduct, otherTeam, notPrefixRoot} {
		for _, cand := range candidates {
			if cand.entry.Path == path {
				t.Errorf("did not expect candidate %q", path)
			}
		}
	}
}

// Without a readable Team ID (no reader, unsigned, Apple's own apps report
// "not set") nothing is stripped, so a prefixed name matches nothing.
func TestFindLeftoverCandidatesIgnoresTeamIDPrefixWithoutTeamID(t *testing.T) {
	for name, reader := range map[string]func(context.Context, string) string{
		"no reader": nil,
		"not set":   func(context.Context, string) string { return "not set" },
		"empty":     func(context.Context, string) string { return "" },
	} {
		t.Run(name, func(t *testing.T) {
			home := t.TempDir()
			group := createDir(t, filepath.Join(home, "Library"), "Group Containers", "S8EX82NJP6.com.macpaw.CleanMyMac-mas")
			c := newTestUninstaller(home, AppTarget{
				BundlePath: "/Applications/CleanMyMac_5_MAS.app",
				BundleID:   "com.macpaw.CleanMyMac-mas",
				Name:       "CleanMyMac_5_MAS",
			})
			c.teamIDReader = reader

			candidates, _, err := c.findLeftoverCandidates(t.Context(), nil)
			if err != nil {
				t.Fatalf("findLeftoverCandidates() error: %v", err)
			}
			for _, cand := range candidates {
				if cand.entry.Path == group {
					t.Errorf("did not expect candidate %q", group)
				}
			}
		})
	}
}

func TestParseTeamID(t *testing.T) {
	cases := map[string]string{
		"Executable=/x\nTeamIdentifier=S8EX82NJP6\nSealed Resources version=2\n": "S8EX82NJP6",
		"TeamIdentifier=not set\n":                   "",
		"/x.app: code object is not signed at all\n": "",
		"TeamIdentifier=s8ex82njp6\n":                "",
		"TeamIdentifier=S8EX82NJP6X\n":               "",
		"":                                           "",
		"  TeamIdentifier=UBF8T346G9  \nTeamIdentifier=X\n": "UBF8T346G9",
	}
	for out, want := range cases {
		if got := parseTeamID(out); got != want {
			t.Errorf("parseTeamID(%q) = %q, want %q", out, got, want)
		}
	}
}

func TestReadTeamIDUnsignedBundle(t *testing.T) {
	bundle := filepath.Join(t.TempDir(), "Unsigned.app")
	if err := os.MkdirAll(filepath.Join(bundle, "Contents"), 0o755); err != nil {
		t.Fatal(err)
	}
	if got := readTeamID(t.Context(), bundle); got != "" {
		t.Errorf("readTeamID(unsigned) = %q, want empty", got)
	}
}

// A shared Group Container kept because the bundle failed must never get a
// follow-up command: the fix script would then remove what Clean itself
// refuses to.
func TestCleanKeptSharedContainerGetsNoFollowUpCommand(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("running as root: no path is unwritable")
	}

	home := t.TempDir()
	appRoot := filepath.Join(home, "Applications")
	bundle := createTestApp(t, appRoot, "Acme Editor.app", "com.acme.editor")
	group := createDir(t, filepath.Join(home, "Library"), "Group Containers", "group.com.acme.editor")

	c := newTestUninstaller(home, AppTarget{BundlePath: bundle, BundleID: "com.acme.editor", Name: "Acme Editor"})
	c.SetProcessChecker(&fakeProcessChecker{running: false})

	scanned, err := c.Scan(t.Context(), nil)
	if err != nil {
		t.Fatalf("Scan() error: %v", err)
	}
	if err := os.Chmod(appRoot, 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(appRoot, 0o755) })

	result, err := c.Clean(t.Context(), scanned.Entries, false, nil)
	if err != nil {
		t.Fatalf("Clean() error: %v", err)
	}

	found := false
	for _, e := range result.Errors {
		var kept *PreservedError
		if !errors.As(e, &kept) || kept.Path != group {
			continue
		}
		found = true
		if kept.Command != "" {
			t.Errorf("shared container got Command %q, want none", kept.Command)
		}
		if !strings.Contains(e.Error(), "shared with other applications") {
			t.Errorf("error = %q, want it to say the container is shared", e)
		}
	}
	if !found {
		t.Fatalf("Errors = %v, want a *PreservedError for %q", result.Errors, group)
	}
	if _, err := os.Stat(group); err != nil {
		t.Errorf("the shared container must still be on disk: %v", err)
	}
}
