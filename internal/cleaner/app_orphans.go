package cleaner

import (
	"bytes"
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode"
)

var appOrphanLibraryDirs = []string{
	"Application Support",
	"Caches",
	"Containers",
	"Preferences",
	"Logs",
	"Saved Application State",
	"HTTPStorages",
	"WebKit",
}

// AppOrphansCleaner scans and cleans leftovers of applications that are no
// longer installed. Every candidate carries a confidence verdict (see
// ExplainCandidate): only data no installed application can own is Safe; the
// rest needs a human look before it goes.
type AppOrphansCleaner struct {
	homeDir         string
	appSearchRoots  []string
	bundleIDReader  func(context.Context, string) (string, error)
	pathSizeFetcher func(context.Context, string) (int64, error)
	// spotlightApps lists application bundles anywhere on disk, beyond
	// appSearchRoots. nil skips that search (tests).
	spotlightApps func(context.Context) ([]string, error)
	// now is the clock used to tell recently modified data; nil is time.Now.
	now func() time.Time

	confMu      sync.RWMutex
	confidences map[string]Confidence
}

// NewAppOrphansCleaner creates a new instance of AppOrphansCleaner.
func NewAppOrphansCleaner() *AppOrphansCleaner {
	home, err := os.UserHomeDir()
	if err != nil {
		home = ""
	}

	return &AppOrphansCleaner{
		homeDir:         home,
		appSearchRoots:  defaultAppSearchRoots(home),
		bundleIDReader:  readAppBundleID,
		pathSizeFetcher: getPathSizeBestEffort,
		spotlightApps:   spotlightInstalledApps,
	}
}

func (c *AppOrphansCleaner) Category() Category { return CategoryAppOrphans }

func (c *AppOrphansCleaner) Name() string { return "App Orphans" }

func (c *AppOrphansCleaner) Description() string {
	return "Leftover files from apps no longer installed"
}

func (c *AppOrphansCleaner) RequiresSudo() bool { return false }

func (c *AppOrphansCleaner) DeletesWholeDomain() bool { return false }

// SupportsItemSelection reports that each leftover can be kept or removed on
// its own: only the Safe ones are pre-selected.
func (c *AppOrphansCleaner) SupportsItemSelection() bool { return true }

func (c *AppOrphansCleaner) setDefaults() {
	if len(c.appSearchRoots) == 0 {
		c.appSearchRoots = defaultAppSearchRoots(c.homeDir)
	}
	if c.bundleIDReader == nil {
		c.bundleIDReader = readAppBundleID
	}
	if c.pathSizeFetcher == nil {
		c.pathSizeFetcher = getPathSizeBestEffort
	}
	if c.now == nil {
		c.now = time.Now
	}
}

func (c *AppOrphansCleaner) Scan(ctx context.Context, progress func(ScanProgress)) (*ScanResult, error) {
	if c.homeDir == "" {
		c.storeConfidences(nil)
		return &ScanResult{Category: CategoryAppOrphans}, nil
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	c.setDefaults()

	start := time.Now()
	result := &ScanResult{Category: CategoryAppOrphans}

	inv, err := c.buildAppInventory(ctx)
	if err != nil {
		return nil, err
	}
	result.Errors = append(result.Errors, inv.warnings...)

	confidences := map[string]Confidence{}
	libraryDir := filepath.Join(c.homeDir, "Library")
	for _, rel := range appOrphanLibraryDirs {
		if err := ctx.Err(); err != nil {
			return result, err
		}

		root := filepath.Join(libraryDir, rel)
		c.scanLibraryRoot(ctx, root, inv, result, confidences)

		if progress != nil {
			progress(ScanProgress{
				Category:   CategoryAppOrphans,
				FilesFound: result.TotalFiles,
				BytesFound: result.TotalSize,
				CurrentDir: root,
			})
		}
	}

	// Leftovers of the same application sit next to each other.
	sort.SliceStable(result.Entries, func(i, j int) bool {
		a, b := OrphanBundleID(result.Entries[i].Path), OrphanBundleID(result.Entries[j].Path)
		if !strings.EqualFold(a, b) {
			return strings.ToLower(a) < strings.ToLower(b)
		}
		return result.Entries[i].Path < result.Entries[j].Path
	})
	c.storeConfidences(confidences)

	result.Duration = time.Since(start)
	if progress != nil {
		progress(ScanProgress{
			Category:   CategoryAppOrphans,
			FilesFound: result.TotalFiles,
			BytesFound: result.TotalSize,
			CurrentDir: libraryDir,
		})
	}

	return result, nil
}

// ExplainCandidate reports the verdict the last Scan recorded for entry.
func (c *AppOrphansCleaner) ExplainCandidate(entry FileEntry) (Confidence, bool) {
	c.confMu.RLock()
	defer c.confMu.RUnlock()
	conf, ok := c.confidences[filepath.Clean(entry.Path)]
	return conf, ok
}

func (c *AppOrphansCleaner) storeConfidences(confidences map[string]Confidence) {
	c.confMu.Lock()
	c.confidences = confidences
	c.confMu.Unlock()
}

// Clean removes the given leftovers. Before touching anything it checks each
// entry again against a fresh inventory of installed applications -- an app
// installed since the scan owns its data again -- and that the entry is a
// direct child of one of the Library folders this cleaner scans, so a stale or
// hand-edited scan file cannot point it anywhere else.
func (c *AppOrphansCleaner) Clean(ctx context.Context, entries []FileEntry, dryRun bool, progress func(CleanProgress)) (*CleanResult, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	c.setDefaults()

	start := time.Now()
	result := &CleanResult{Category: CategoryAppOrphans, DryRun: dryRun}
	total := totalSize(entries)

	inv, err := c.buildAppInventory(ctx)
	if err != nil {
		return result, err
	}

	for i, entry := range entries {
		if err := ctx.Err(); err != nil {
			return result, err
		}

		if err := c.verifyOrphan(entry.Path, inv); err != nil {
			result.Errors = append(result.Errors, err)
			continue
		}

		if !dryRun {
			if err := removeOrphanEntry(ctx, entry); err != nil {
				result.Errors = append(result.Errors, err)
				continue
			}
		}

		result.FilesDeleted++
		result.BytesFreed += entry.Size

		if progress != nil && (i%10 == 0 || i == len(entries)-1) {
			progress(CleanProgress{
				Category:     CategoryAppOrphans,
				FilesDeleted: result.FilesDeleted,
				FilesTotal:   len(entries),
				BytesDeleted: result.BytesFreed,
				BytesTotal:   total,
				CurrentFile:  entry.Path,
			})
		}
	}

	result.Duration = time.Since(start)
	return result, nil
}

// verifyOrphan refuses an entry this cleaner would not have offered: one
// outside its Library folders, one whose name is not an orphan candidate, or
// one an installed application owns.
func (c *AppOrphansCleaner) verifyOrphan(path string, inv *appInventory) error {
	path = filepath.Clean(path)
	parent := filepath.Dir(path)
	libraryDir := filepath.Join(c.homeDir, "Library")
	inScope := false
	for _, rel := range appOrphanLibraryDirs {
		if c.homeDir != "" && parent == filepath.Join(libraryDir, rel) {
			inScope = true
			break
		}
	}
	if !inScope {
		return fmt.Errorf("refusing to remove %s: it is not an application leftover in ~/Library", path)
	}
	id, ok := orphanCandidateBundleID(parent, filepath.Base(path))
	if !ok {
		return fmt.Errorf("refusing to remove %s: its name is not an application identifier", path)
	}
	if owner, owned := inv.owner(id); owned {
		return fmt.Errorf("refusing to remove %s: it belongs to %s, which is installed", path, owner)
	}
	return nil
}

// removeOrphanEntry deletes one leftover. A folder is checked first: os.RemoveAll
// is not atomic, and a sandbox container macOS protects would otherwise be
// left half-deleted.
func removeOrphanEntry(ctx context.Context, entry FileEntry) error {
	if entry.IsDir {
		if err := checkBundleRemovable(ctx, entry); err != nil {
			return fmt.Errorf("cannot remove %s: %w", entry.Path, err)
		}
		if err := os.RemoveAll(entry.Path); err != nil {
			return err
		}
		return nil
	}
	if err := os.Remove(entry.Path); err != nil && !os.IsNotExist(err) {
		return err
	}
	return nil
}

func (c *AppOrphansCleaner) scanLibraryRoot(ctx context.Context, root string, inv *appInventory, result *ScanResult, confidences map[string]Confidence) {
	entries, err := os.ReadDir(root)
	if err != nil {
		if !os.IsNotExist(err) {
			result.Errors = append(result.Errors, err)
		}
		return
	}

	for _, entry := range entries {
		if err := ctx.Err(); err != nil {
			result.Errors = append(result.Errors, err)
			return
		}

		bundleID, ok := orphanCandidateBundleID(root, entry.Name())
		if !ok {
			continue
		}
		if _, owned := inv.owner(bundleID); owned {
			continue
		}

		info, err := entry.Info()
		if err != nil {
			result.Errors = append(result.Errors, err)
			continue
		}

		path := filepath.Join(root, entry.Name())
		isDir := info.IsDir()
		size := info.Size()
		if isDir {
			size, err = c.pathSizeFetcher(ctx, path)
			var partial *PartialSizeError
			switch {
			case errors.As(err, &partial):
				// Part of the folder is unreadable (macOS privacy protection
				// on a sandbox container): keep it with what could be
				// measured, and say the size is a lower bound.
				result.Errors = append(result.Errors, fmt.Errorf("%s: size is a lower bound: %w", path, err))
			case err != nil:
				result.Errors = append(result.Errors, fmt.Errorf("measuring %s: %w", path, err))
				continue
			}
		}

		result.Entries = append(result.Entries, FileEntry{
			Path:     path,
			Size:     size,
			IsDir:    isDir,
			ModTime:  info.ModTime(),
			Category: CategoryAppOrphans,
		})
		result.TotalSize += size
		result.TotalFiles++
		confidences[path] = classifyOrphan(bundleID, filepath.Base(root), info.ModTime(), inv, c.now())
	}
}

func defaultAppSearchRoots(homeDir string) []string {
	roots := []string{"/Applications"}
	if homeDir != "" {
		roots = append(roots, filepath.Join(homeDir, "Applications"))
	}
	return roots
}

// orphanCandidateBundleID returns the bundle identifier a Library item is
// filed under, with the decorations each folder adds removed ("x.plist",
// "x.savedState", "x.binarycookies", "group.x", "<TeamID>.x"), or ok == false
// when the item is not an application's data: a name that is not a
// reverse-DNS identifier, or a macOS component.
func orphanCandidateBundleID(root, name string) (string, bool) {
	base := name
	switch filepath.Base(root) {
	case "Preferences":
		if !strings.HasSuffix(base, ".plist") {
			return "", false
		}
		base = strings.TrimSuffix(base, ".plist")
		base = strings.TrimPrefix(base, "group.")
	case "Saved Application State":
		if !strings.HasSuffix(base, ".savedState") {
			return "", false
		}
		base = strings.TrimSuffix(base, ".savedState")
	case "HTTPStorages":
		base = strings.TrimSuffix(base, ".binarycookies")
	case "Containers":
		if team, rest, ok := strings.Cut(base, "."); ok && isTeamID(team) {
			base = rest
		}
	}

	if isSystemDomain(base) || !isValidThirdPartyBundleID(base) {
		return "", false
	}
	return base, true
}

// OrphanBundleID returns the bundle identifier an App Orphans entry is filed
// under, for grouping an application's leftovers together; "" when path is
// not one.
func OrphanBundleID(path string) string {
	id, ok := orphanCandidateBundleID(filepath.Dir(path), filepath.Base(path))
	if !ok {
		return ""
	}
	return id
}

// systemDomainPrefixes are identifiers macOS itself uses that do not start
// with "com.apple.".
var systemDomainPrefixes = []string{
	"systemgroup.",
	"org.cups.",
}

// isSystemDomain reports whether id belongs to macOS rather than to an
// application: any identifier with an "apple" component
// ("systemgroup.com.apple.icloud.searchpartyd", "group.com.apple.notes"), or
// one of systemDomainPrefixes.
func isSystemDomain(id string) bool {
	lower := strings.ToLower(id)
	for _, prefix := range systemDomainPrefixes {
		if strings.HasPrefix(lower, prefix) {
			return true
		}
	}
	for _, part := range strings.Split(lower, ".") {
		if part == "apple" {
			return true
		}
	}
	return false
}

func isValidThirdPartyBundleID(bundleID string) bool {
	if bundleID == "" || strings.HasPrefix(bundleID, "com.apple.") {
		return false
	}

	parts := strings.Split(bundleID, ".")
	if len(parts) < 3 {
		return false
	}

	for _, part := range parts {
		if part == "" {
			return false
		}
		for _, r := range part {
			if r > unicode.MaxASCII || (!unicode.IsLetter(r) && !unicode.IsDigit(r) && r != '-') {
				return false
			}
		}
	}

	return true
}

func readAppBundleID(ctx context.Context, plistPath string) (string, error) {
	data, err := os.ReadFile(plistPath)
	if err != nil {
		return "", err
	}

	if bundleID := readXMLBundleID(data); bundleID != "" {
		return bundleID, nil
	}

	cmd := exec.CommandContext(ctx, "plutil", "-extract", "CFBundleIdentifier", "raw", "-o", "-", plistPath)
	out, err := cmd.Output()
	if err != nil {
		return "", err
	}

	return strings.TrimSpace(string(out)), nil
}

func readXMLBundleID(data []byte) string {
	decoder := xml.NewDecoder(bytes.NewReader(data))
	var previousKey string

	for {
		tok, err := decoder.Token()
		if err != nil {
			return ""
		}

		start, ok := tok.(xml.StartElement)
		if !ok {
			continue
		}

		switch start.Name.Local {
		case "key":
			var key string
			if err := decoder.DecodeElement(&key, &start); err != nil {
				return ""
			}
			previousKey = key
		case "string":
			var value string
			if err := decoder.DecodeElement(&value, &start); err != nil {
				return ""
			}
			if previousKey == "CFBundleIdentifier" {
				return strings.TrimSpace(value)
			}
			previousKey = ""
		}
	}
}
