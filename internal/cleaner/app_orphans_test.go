package cleaner

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestAppOrphansCleanerMetadata(t *testing.T) {
	c := NewAppOrphansCleaner()
	if c.Category() != CategoryAppOrphans {
		t.Errorf("Category() = %q, want %q", c.Category(), CategoryAppOrphans)
	}
	if c.Name() != "App Orphans" {
		t.Errorf("Name() = %q, want %q", c.Name(), "App Orphans")
	}
	if c.RequiresSudo() {
		t.Error("RequiresSudo() = true, want false")
	}
	if c.Description() == "" {
		t.Error("Description() is empty")
	}
}

func TestAppOrphansCleanerScanFindsOnlyMissingBundleIDs(t *testing.T) {
	home := t.TempDir()
	appRoot := filepath.Join(home, "Applications")
	createTestApp(t, appRoot, "Live.app", "com.example.LiveApp")
	createTestApp(t, appRoot, "Helper.app", "com.example.LiveApp.Helper")

	library := filepath.Join(home, "Library")
	createDir(t, library, "Application Support", "com.example.OldApp")
	createDir(t, library, "Caches", "com.example.OldApp")
	createSparseFile(t, filepath.Join(library, "Preferences"), "com.example.OldApp.plist", 128)
	createSparseFile(t, filepath.Join(library, "Logs"), "com.example.OldApp", 256)
	createDir(t, library, "Saved Application State", "com.example.OldApp.savedState")
	createDir(t, library, "HTTPStorages", "com.example.OldApp")
	createDir(t, library, "WebKit", "com.example.OldApp")

	createDir(t, library, "Caches", "com.example.LiveApp")
	createDir(t, library, "Caches", "com.example.LiveApp.Helper")
	createDir(t, library, "Caches", "com.apple.TextEdit")
	createDir(t, library, "Caches", "Spotify")
	createSparseFile(t, filepath.Join(library, "Preferences"), "com.example.OldApp.lockfile", 64)

	c := &AppOrphansCleaner{
		homeDir:         home,
		appSearchRoots:  []string{appRoot},
		bundleIDReader:  readAppBundleID,
		pathSizeFetcher: func(context.Context, string) (int64, error) { return 4096, nil },
	}

	result, err := c.Scan(t.Context(), nil)
	if err != nil {
		t.Fatalf("Scan() error: %v", err)
	}
	if len(result.Errors) != 0 {
		t.Fatalf("Scan() errors = %v, want none", result.Errors)
	}
	if result.TotalFiles != 7 {
		t.Fatalf("TotalFiles = %d, want 7", result.TotalFiles)
	}

	got := map[string]bool{}
	for _, entry := range result.Entries {
		got[entry.Path] = true
		if entry.Category != CategoryAppOrphans {
			t.Errorf("entry Category = %q, want %q", entry.Category, CategoryAppOrphans)
		}
	}

	want := []string{
		filepath.Join(library, "Application Support", "com.example.OldApp"),
		filepath.Join(library, "Caches", "com.example.OldApp"),
		filepath.Join(library, "Preferences", "com.example.OldApp.plist"),
		filepath.Join(library, "Logs", "com.example.OldApp"),
		filepath.Join(library, "Saved Application State", "com.example.OldApp.savedState"),
		filepath.Join(library, "HTTPStorages", "com.example.OldApp"),
		filepath.Join(library, "WebKit", "com.example.OldApp"),
	}
	for _, path := range want {
		if !got[path] {
			t.Errorf("expected orphan path %q", path)
		}
	}

	notWant := []string{
		filepath.Join(library, "Caches", "com.example.LiveApp"),
		filepath.Join(library, "Caches", "com.example.LiveApp.Helper"),
		filepath.Join(library, "Caches", "com.apple.TextEdit"),
		filepath.Join(library, "Caches", "Spotify"),
		filepath.Join(library, "Preferences", "com.example.OldApp.lockfile"),
	}
	for _, path := range notWant {
		if got[path] {
			t.Errorf("did not expect path %q", path)
		}
	}
}

func TestAppOrphansCleanerScanEmptyHomeDir(t *testing.T) {
	c := &AppOrphansCleaner{homeDir: ""}
	result, err := c.Scan(t.Context(), nil)
	if err != nil {
		t.Fatalf("Scan() error: %v", err)
	}
	if result == nil {
		t.Fatal("Scan() returned nil result")
	}
	if len(result.Entries) != 0 {
		t.Errorf("expected 0 entries with empty homeDir, got %d", len(result.Entries))
	}
}

func TestAppOrphansCleanerScanProgress(t *testing.T) {
	home := t.TempDir()
	createDir(t, filepath.Join(home, "Library"), "Caches", "com.example.OldApp")

	c := &AppOrphansCleaner{
		homeDir:         home,
		appSearchRoots:  []string{filepath.Join(home, "Applications")},
		bundleIDReader:  readAppBundleID,
		pathSizeFetcher: func(context.Context, string) (int64, error) { return 1, nil },
	}

	var calls int
	_, err := c.Scan(t.Context(), func(p ScanProgress) {
		calls++
		if p.Category != CategoryAppOrphans {
			t.Errorf("progress Category = %q, want %q", p.Category, CategoryAppOrphans)
		}
	})
	if err != nil {
		t.Fatalf("Scan() error: %v", err)
	}
	if calls == 0 {
		t.Error("expected at least one progress callback")
	}
}

func TestAppOrphansCleanerScanContextCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	c := NewAppOrphansCleaner()
	_, err := c.Scan(ctx, nil)
	if err == nil {
		t.Fatal("expected context cancellation error")
	}
}

func TestAppOrphansCleanerCleanDryRun(t *testing.T) {
	c, filePath, dirPath := newOrphanCleanFixture(t)
	entries := []FileEntry{
		{Path: filePath, Size: 1024, Category: CategoryAppOrphans},
		{Path: dirPath, Size: 2048, IsDir: true, Category: CategoryAppOrphans},
	}

	result, err := c.Clean(t.Context(), entries, true, nil)
	if err != nil {
		t.Fatalf("Clean(dryRun=true) error: %v", err)
	}
	if !result.DryRun {
		t.Error("DryRun = false, want true")
	}
	if result.FilesDeleted != 2 {
		t.Errorf("FilesDeleted = %d, want 2", result.FilesDeleted)
	}
	if _, err := os.Stat(filePath); err != nil {
		t.Error("file should still exist after dry run")
	}
	if _, err := os.Stat(dirPath); err != nil {
		t.Error("directory should still exist after dry run")
	}
}

func TestAppOrphansCleanerCleanActualDeletion(t *testing.T) {
	c, filePath, dirPath := newOrphanCleanFixture(t)
	entries := []FileEntry{
		{Path: filePath, Size: 1024, Category: CategoryAppOrphans},
		{Path: dirPath, Size: 2048, IsDir: true, Category: CategoryAppOrphans},
	}

	result, err := c.Clean(t.Context(), entries, false, nil)
	if err != nil {
		t.Fatalf("Clean() error: %v", err)
	}
	if result.FilesDeleted != 2 {
		t.Errorf("FilesDeleted = %d, want 2", result.FilesDeleted)
	}
	if _, err := os.Stat(filePath); !os.IsNotExist(err) {
		t.Error("file should have been deleted")
	}
	if _, err := os.Stat(dirPath); !os.IsNotExist(err) {
		t.Error("directory should have been deleted")
	}
}

func TestAppOrphansCleanerCleanContextCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	c := NewAppOrphansCleaner()
	_, err := c.Clean(ctx, []FileEntry{{Path: "/tmp/file", Size: 1, Category: CategoryAppOrphans}}, false, nil)
	if err == nil {
		t.Fatal("expected context cancellation error")
	}
}

func TestOrphanCandidateBundleID(t *testing.T) {
	tests := []struct {
		root string
		name string
		want string
		ok   bool
	}{
		{root: "/Users/me/Library/Caches", name: "com.example.App", want: "com.example.App", ok: true},
		{root: "/Users/me/Library/Preferences", name: "com.example.App.plist", want: "com.example.App", ok: true},
		{root: "/Users/me/Library/Saved Application State", name: "com.example.App.savedState", want: "com.example.App", ok: true},
		{root: "/Users/me/Library/Caches", name: "com.apple.TextEdit", ok: false},
		{root: "/Users/me/Library/Caches", name: "Spotify", ok: false},
		{root: "/Users/me/Library/Preferences", name: "com.example.App.lockfile", ok: false},
		// Decorations each folder adds to the identifier.
		{root: "/Users/me/Library/HTTPStorages", name: "com.openai.codex.binarycookies", want: "com.openai.codex", ok: true},
		{root: "/Users/me/Library/HTTPStorages", name: "com.openai.codex", want: "com.openai.codex", ok: true},
		{root: "/Users/me/Library/Preferences", name: "group.com.nordvpn.macos.firebase.plist", want: "com.nordvpn.macos.firebase", ok: true},
		{root: "/Users/me/Library/Containers", name: "S8EX82NJP6.com.macpaw.CleanMyMac-mas.HealthMonitor", want: "com.macpaw.CleanMyMac-mas.HealthMonitor", ok: true},
		// macOS's own domains are never application leftovers.
		{root: "/Users/me/Library/Preferences", name: "systemgroup.com.apple.icloud.searchpartyd.sharedsettings.plist", ok: false},
		{root: "/Users/me/Library/Preferences", name: "group.com.apple.notes.plist", ok: false},
		{root: "/Users/me/Library/Preferences", name: "org.cups.PrintingPrefs.plist", ok: false},
		{root: "/Users/me/Library/Caches", name: "com.Apple.Something", ok: false},
	}

	for _, tt := range tests {
		got, ok := orphanCandidateBundleID(tt.root, tt.name)
		if ok != tt.ok || got != tt.want {
			t.Errorf("orphanCandidateBundleID(%q, %q) = %q, %v; want %q, %v", tt.root, tt.name, got, ok, tt.want, tt.ok)
		}
	}
}

func TestReadXMLBundleID(t *testing.T) {
	got := readXMLBundleID([]byte(testInfoPlist("com.example.App")))
	if got != "com.example.App" {
		t.Errorf("readXMLBundleID() = %q, want %q", got, "com.example.App")
	}
}

func createTestApp(t *testing.T, root, name, bundleID string) string {
	t.Helper()

	appDir := filepath.Join(root, name)
	contentsDir := filepath.Join(appDir, "Contents")
	if err := os.MkdirAll(contentsDir, 0o755); err != nil {
		t.Fatalf("failed to create app contents: %v", err)
	}
	if err := os.WriteFile(filepath.Join(contentsDir, "Info.plist"), []byte(testInfoPlist(bundleID)), 0o644); err != nil {
		t.Fatalf("failed to write Info.plist: %v", err)
	}
	return appDir
}

func createDir(t *testing.T, base string, parts ...string) string {
	t.Helper()

	path := filepath.Join(append([]string{base}, parts...)...)
	if err := os.MkdirAll(path, 0o755); err != nil {
		t.Fatalf("failed to create dir %q: %v", path, err)
	}
	return path
}

func testInfoPlist(bundleID string) string {
	return `<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
	<key>CFBundleIdentifier</key>
	<string>` + bundleID + `</string>
</dict>
</plist>
`
}

// TestAppOrphansCleanerScanSizeWarningNamesThePath: du fails with a bare
// "exit status 1" when macOS hides part of a folder; the warning must say
// which folder, or it tells the user nothing.
func TestAppOrphansCleanerScanSizeWarningNamesThePath(t *testing.T) {
	home := t.TempDir()
	library := filepath.Join(home, "Library")
	createDir(t, library, "Caches", "com.example.OldApp")

	c := &AppOrphansCleaner{
		homeDir:         home,
		appSearchRoots:  []string{filepath.Join(home, "Applications")},
		bundleIDReader:  readAppBundleID,
		pathSizeFetcher: func(context.Context, string) (int64, error) { return 0, errors.New("exit status 1") },
	}

	result, err := c.Scan(t.Context(), nil)
	if err != nil {
		t.Fatalf("Scan() error: %v", err)
	}
	want := filepath.Join(library, "Caches", "com.example.OldApp")
	found := false
	for _, e := range result.Errors {
		if strings.Contains(e.Error(), want) {
			found = true
		}
	}
	if !found {
		t.Fatalf("Scan() errors = %v, want one naming %s", result.Errors, want)
	}
}

// newOrphanCleanFixture builds a cleaner over a temp home with one orphaned
// preferences file and one orphaned cache folder, and no installed apps.
func newOrphanCleanFixture(t *testing.T) (c *AppOrphansCleaner, filePath, dirPath string) {
	t.Helper()
	home := t.TempDir()
	library := filepath.Join(home, "Library")
	filePath = createSparseFile(t, filepath.Join(library, "Preferences"), "com.example.OldApp.plist", 1024)
	dirPath = createDir(t, library, "Caches", "com.example.OldApp")
	createSparseFile(t, dirPath, "payload.bin", 2048)
	c = &AppOrphansCleaner{
		homeDir:         home,
		appSearchRoots:  []string{filepath.Join(home, "Applications")},
		bundleIDReader:  readAppBundleID,
		pathSizeFetcher: func(context.Context, string) (int64, error) { return 2048, nil },
	}
	return c, filePath, dirPath
}

// orphanFixture is a temp home with an Applications folder; apps and Library
// items are added per test.
type orphanFixture struct {
	home, apps, library string
	spotlight           []string
	spotlightErr        error
	now                 time.Time
}

func newOrphanFixture(t *testing.T) *orphanFixture {
	t.Helper()
	home := t.TempDir()
	return &orphanFixture{
		home:    home,
		apps:    filepath.Join(home, "Applications"),
		library: filepath.Join(home, "Library"),
		now:     time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC),
	}
}

func (f *orphanFixture) cleaner() *AppOrphansCleaner {
	c := &AppOrphansCleaner{
		homeDir:         f.home,
		appSearchRoots:  []string{f.apps},
		bundleIDReader:  readAppBundleID,
		pathSizeFetcher: func(context.Context, string) (int64, error) { return 4096, nil },
		now:             func() time.Time { return f.now },
	}
	if f.spotlight != nil || f.spotlightErr != nil {
		c.spotlightApps = func(context.Context) ([]string, error) { return f.spotlight, f.spotlightErr }
	}
	return c
}

// leftover creates a Library item modified a year before the fixture's clock,
// so it does not count as recently used.
func (f *orphanFixture) leftover(t *testing.T, rel, name string, dir bool) string {
	t.Helper()
	var path string
	if dir {
		path = createDir(t, f.library, rel, name)
	} else {
		path = createSparseFile(t, filepath.Join(f.library, rel), name, 64)
	}
	old := f.now.AddDate(-1, 0, 0)
	if err := os.Chtimes(path, old, old); err != nil {
		t.Fatal(err)
	}
	return path
}

// embed puts a bundle of the given extension, with its own identifier, inside
// an app bundle.
func embed(t *testing.T, appDir, rel, bundleID string) {
	t.Helper()
	contents := filepath.Join(appDir, "Contents", rel, "Contents")
	if err := os.MkdirAll(contents, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(contents, "Info.plist"), []byte(testInfoPlist(bundleID)), 0o644); err != nil {
		t.Fatal(err)
	}
}

func scanOrphans(t *testing.T, c *AppOrphansCleaner) (map[string]Confidence, *ScanResult) {
	t.Helper()
	result, err := c.Scan(t.Context(), nil)
	if err != nil {
		t.Fatalf("Scan() error: %v", err)
	}
	got := map[string]Confidence{}
	for _, e := range result.Entries {
		conf, ok := c.ExplainCandidate(e)
		if !ok {
			t.Fatalf("entry %s has no verdict", e.Path)
		}
		got[e.Path] = conf
	}
	return got, result
}

// TestAppOrphansIgnoresDataOfInstalledApps: every case here was reported as
// an orphan on a real Mac although its application was installed.
func TestAppOrphansIgnoresDataOfInstalledApps(t *testing.T) {
	f := newOrphanFixture(t)
	nord := createTestApp(t, f.apps, "NordVPN.app", "com.nordvpn.macos")
	embed(t, nord, "Library/SystemExtensions/com.nordvpn.macos.Shield.systemextension", "com.nordvpn.macos.Shield")
	embed(t, nord, "PlugIns/NordLynx.appex", "com.nordvpn.macos.NordLynx")
	telegram := createTestApp(t, f.apps, "Telegram.app", "ru.keepcoder.Telegram")
	embed(t, telegram, "PlugIns/TelegramShare.appex", "ru.keepcoder.Telegram.TelegramShare")
	office := createTestApp(t, f.apps, "Microsoft Word.app", "com.microsoft.Word")
	embed(t, office, "XPCServices/pasteboard.xpc", "com.microsoft.pasteboard-xpc")
	createTestApp(t, f.apps, "Visual Studio Code.app", "com.microsoft.VSCode")
	createTestApp(t, f.apps, "ChatGPT.app", "com.openai.codex")

	keep := []string{
		f.leftover(t, "Containers", "com.nordvpn.macos.NordLynx", true),
		f.leftover(t, "Containers", "com.nordvpn.macos.Shield", true),
		f.leftover(t, "Containers", "ru.keepcoder.Telegram.TelegramShare", true),
		f.leftover(t, "Containers", "com.microsoft.pasteboard-xpc", true),
		f.leftover(t, "Caches", "com.microsoft.VSCode.ShipIt", true),
		f.leftover(t, "Caches", "com.Microsoft.vscode", true),
		f.leftover(t, "HTTPStorages", "com.openai.codex.binarycookies", false),
		f.leftover(t, "Preferences", "group.com.nordvpn.macos.firebase.plist", false),
		f.leftover(t, "Preferences", "systemgroup.com.apple.icloud.searchpartyd.sharedsettings.plist", false),
		f.leftover(t, "Preferences", "org.cups.PrintingPrefs.plist", false),
	}
	orphan := f.leftover(t, "Caches", "com.example.GoneApp", true)

	got, _ := scanOrphans(t, f.cleaner())
	for _, path := range keep {
		if _, ok := got[path]; ok {
			t.Errorf("%s reported as an orphan; its application is installed or it belongs to macOS", path)
		}
	}
	if conf, ok := got[orphan]; !ok || !conf.IsSafe() {
		t.Errorf("real orphan %s = %+v, %v; want a Safe candidate", orphan, conf, ok)
	}
}

// TestAppOrphansFindsAppsOutsideTheSearchRoots: Spotlight knows about apps
// installed elsewhere (a game in Steam's library, an app built in Xcode's
// DerivedData); one sitting in the Trash does not count as installed.
func TestAppOrphansFindsAppsOutsideTheSearchRoots(t *testing.T) {
	f := newOrphanFixture(t)
	steam := filepath.Join(f.library, "Application Support", "Steam", "steamapps", "common", "Database Detective")
	game := createTestApp(t, steam, "copOS.app", "com.HsuCorp.copOS")
	trashed := createTestApp(t, filepath.Join(f.home, ".Trash"), "Old.app", "com.example.Trashed")
	f.spotlight = []string{game, trashed}

	gameData := f.leftover(t, "Preferences", "com.HsuCorp.copOS.plist", false)
	trashedData := f.leftover(t, "Caches", "com.example.Trashed", true)

	got, _ := scanOrphans(t, f.cleaner())
	if _, ok := got[gameData]; ok {
		t.Errorf("%s reported as an orphan; Spotlight found its app", gameData)
	}
	if _, ok := got[trashedData]; !ok {
		t.Errorf("%s not reported; an app in the Trash is not installed", trashedData)
	}
}

func TestAppOrphansConfidence(t *testing.T) {
	f := newOrphanFixture(t)
	createTestApp(t, f.apps, "CopyQ.app", "io.github.hluk.CopyQ")
	createTestApp(t, f.apps, "Raycast.app", "com.raycast.macos")
	createTestApp(t, f.apps, "Editor.app", "com.acme.editor")

	safe := f.leftover(t, "Caches", "com.example.GoneApp", true)
	nameMatch := f.leftover(t, "Preferences", "com.copyq.copyq.plist", false)
	vendor := f.leftover(t, "Application Support", "com.acme.shared", true)
	// The vendor is also an installed app's name: stronger than a shared vendor.
	vendorNamedApp := f.leftover(t, "Application Support", "com.raycast.shared", true)
	sdk := f.leftover(t, "Preferences", "com.firebase.FIRInstallations.plist", false)
	container := f.leftover(t, "Containers", "com.example.GoneApp", true)
	recent := createDir(t, f.library, "Caches", "com.example.RecentApp")
	if err := os.Chtimes(recent, f.now.Add(-48*time.Hour), f.now.Add(-48*time.Hour)); err != nil {
		t.Fatal(err)
	}

	got, _ := scanOrphans(t, f.cleaner())
	tests := []struct {
		path   string
		band   ConfidenceBand
		source string
	}{
		{safe, ConfidenceSafe, orphanSourceNoOwner},
		{nameMatch, ConfidenceCaution, orphanSourceNameMatch},
		{vendor, ConfidenceReview, orphanSourceSameVendor},
		{vendorNamedApp, ConfidenceCaution, orphanSourceNameMatch},
		{sdk, ConfidenceReview, orphanSourceSharedSDK},
		{container, ConfidenceReview, orphanSourceNoOwner},
		{recent, ConfidenceReview, orphanSourceRecentlyModified},
	}
	for _, tt := range tests {
		conf, ok := got[tt.path]
		if !ok {
			t.Errorf("%s not reported", tt.path)
			continue
		}
		if conf.Band != tt.band {
			t.Errorf("%s band = %q, want %q (%+v)", filepath.Base(tt.path), conf.Band, tt.band, conf.Reasons)
		}
		found := false
		for _, r := range conf.Reasons {
			if r.Source == tt.source {
				found = true
			}
		}
		if !found {
			t.Errorf("%s reasons = %+v, want one from %s", filepath.Base(tt.path), conf.Reasons, tt.source)
		}
	}
	if !got[container].ContainerData {
		t.Error("a Containers leftover must be flagged as container data")
	}
}

// TestAppOrphansIncompleteInventoryIsNeverSafe: when installed apps cannot all
// be listed, an owner may have been missed, so nothing is pre-selected.
func TestAppOrphansIncompleteInventoryIsNeverSafe(t *testing.T) {
	f := newOrphanFixture(t)
	f.spotlightErr = errors.New("spotlight disabled")
	orphan := f.leftover(t, "Caches", "com.example.GoneApp", true)

	got, result := scanOrphans(t, f.cleaner())
	conf, ok := got[orphan]
	if !ok {
		t.Fatal("orphan not reported")
	}
	if conf.Band != ConfidenceCaution {
		t.Errorf("band = %q, want caution while the app inventory is incomplete", conf.Band)
	}
	if len(result.Errors) == 0 {
		t.Error("the incomplete inventory must surface as a warning")
	}
}

// TestAppOrphansKeepsPartlyReadableFolders: a folder du can only partly read
// is kept with its lower-bound size and a warning, not dropped.
func TestAppOrphansKeepsPartlyReadableFolders(t *testing.T) {
	f := newOrphanFixture(t)
	orphan := f.leftover(t, "Containers", "com.example.GoneApp", true)
	c := f.cleaner()
	c.pathSizeFetcher = func(_ context.Context, path string) (int64, error) {
		return 8192, &PartialSizeError{Path: path, Size: 8192, Reason: "Operation not permitted"}
	}

	_, result := scanOrphans(t, c)
	if len(result.Entries) != 1 || result.Entries[0].Path != orphan || result.Entries[0].Size != 8192 {
		t.Fatalf("entries = %+v, want the container with its partial size", result.Entries)
	}
	if len(result.Errors) != 1 || !strings.Contains(result.Errors[0].Error(), "lower bound") {
		t.Errorf("errors = %v, want one lower-bound warning", result.Errors)
	}
}

func TestAppOrphansScanGroupsEntriesByApp(t *testing.T) {
	f := newOrphanFixture(t)
	f.leftover(t, "Caches", "com.zeta.App", true)
	f.leftover(t, "Caches", "com.alpha.App", true)
	f.leftover(t, "Preferences", "com.zeta.App.plist", false)
	f.leftover(t, "Preferences", "com.alpha.App.plist", false)

	_, result := scanOrphans(t, f.cleaner())
	var ids []string
	for _, e := range result.Entries {
		ids = append(ids, OrphanBundleID(e.Path))
	}
	want := []string{"com.alpha.App", "com.alpha.App", "com.zeta.App", "com.zeta.App"}
	if strings.Join(ids, ",") != strings.Join(want, ",") {
		t.Errorf("entry order = %v, want %v", ids, want)
	}
}

// TestAppOrphansCleanRechecksEachEntry: Clean refuses what the scan would not
// offer now -- data of an app installed since, or a path outside the Library
// folders it scans -- and still removes real orphans.
func TestAppOrphansCleanRechecksEachEntry(t *testing.T) {
	f := newOrphanFixture(t)
	orphan := f.leftover(t, "Caches", "com.example.GoneApp", true)
	reinstalled := f.leftover(t, "Caches", "com.example.BackAgain", true)
	outside := createDir(t, f.home, "Documents", "com.example.GoneApp")
	c := f.cleaner()

	if _, err := c.Scan(t.Context(), nil); err != nil {
		t.Fatal(err)
	}
	createTestApp(t, f.apps, "BackAgain.app", "com.example.BackAgain")

	entries := []FileEntry{
		{Path: orphan, IsDir: true, Category: CategoryAppOrphans},
		{Path: reinstalled, IsDir: true, Category: CategoryAppOrphans},
		{Path: outside, IsDir: true, Category: CategoryAppOrphans},
	}
	result, err := c.Clean(t.Context(), entries, false, nil)
	if err != nil {
		t.Fatalf("Clean() error: %v", err)
	}
	if result.FilesDeleted != 1 || len(result.Errors) != 2 {
		t.Fatalf("FilesDeleted = %d, errors = %v; want 1 deleted and 2 refusals", result.FilesDeleted, result.Errors)
	}
	if _, err := os.Stat(orphan); !os.IsNotExist(err) {
		t.Error("the real orphan should have been removed")
	}
	for _, path := range []string{reinstalled, outside} {
		if _, err := os.Stat(path); err != nil {
			t.Errorf("%s was removed: %v", path, err)
		}
	}
}

func TestAppOrphansExplainCandidateBeforeScan(t *testing.T) {
	c := newOrphanFixture(t).cleaner()
	if _, ok := c.ExplainCandidate(FileEntry{Path: "/x"}); ok {
		t.Error("ExplainCandidate before any Scan must report no verdict")
	}
}
