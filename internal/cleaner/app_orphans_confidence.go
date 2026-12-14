package cleaner

import (
	"fmt"
	"strings"
	"time"
)

// Evidence sources for App Orphans verdicts. Here the score says how sure we
// are that the item is an orphan -- that nothing installed still uses it.
const (
	// orphanSourceNoOwner: no installed application or embedded bundle has
	// this identifier or one it extends.
	orphanSourceNoOwner = "no_installed_owner"
	// orphanSourceSameVendor: an installed application comes from the same
	// vendor ("com.raycast.shared" next to "com.raycast.macos"), and vendors
	// share data between their products.
	orphanSourceSameVendor = "same_vendor_installed"
	// orphanSourceSharedSDK: the identifier is a library's, not an app's
	// (Firebase, Sparkle); any app embedding it may write there.
	orphanSourceSharedSDK = "shared_sdk_data"
	// orphanSourceRecentlyModified: written to recently, so something may
	// still be using it.
	orphanSourceRecentlyModified = "recently_modified"
	// orphanSourceNameMatch: a component of the identifier is an installed
	// app's name (CopyQ keeps its settings in "com.copyq.copyq" although it
	// is installed as "io.github.hluk.CopyQ").
	orphanSourceNameMatch = "matches_installed_app_name"
	// orphanSourceInventoryIncomplete: part of the search for installed apps
	// failed, so an owner may have been missed.
	orphanSourceInventoryIncomplete = "app_inventory_incomplete"
)

// Scores for each source; the weakest piece of evidence decides. A score is
// Safe at 90 or more, Review above 60, Caution otherwise (see bandForScore).
const (
	orphanScoreNoOwner             = 95
	orphanScoreRecentlyModified    = 80
	orphanScoreSameVendor          = 75
	orphanScoreSharedSDK           = 70
	orphanScoreNameMatch           = 50
	orphanScoreInventoryIncomplete = 40
)

// orphanRecentWindow is how recently an item must have been modified to count
// as possibly still in use.
const orphanRecentWindow = 30 * 24 * time.Hour

// sharedSDKPrefixes are identifiers of libraries that many applications embed
// and that write under their own name, not the app's. Data under them is not
// tied to any one application.
var sharedSDKPrefixes = []string{
	"com.crashlytics",
	"com.firebase.",
	"com.google.firebase.",
	"com.google.gmp.",
	"com.jetbrains.jbr",
	"io.fabric.",
	"io.sentry",
	"org.sparkle-project.",
	"org.swift.",
}

func isSharedSDKDomain(id string) bool {
	lower := strings.ToLower(id)
	for _, prefix := range sharedSDKPrefixes {
		if strings.HasPrefix(lower, prefix) {
			return true
		}
	}
	return false
}

// classifyOrphan scores a leftover no installed application owns outright.
// rel is the Library folder it lives in ("Containers", "Caches", ...).
func classifyOrphan(id, rel string, modTime time.Time, inv *appInventory, now time.Time) Confidence {
	score := orphanScoreNoOwner
	reasons := []MatchReason{{
		Source: orphanSourceNoOwner,
		Weight: orphanScoreNoOwner,
		Detail: fmt.Sprintf("no installed application uses %s", id),
	}}
	add := func(source string, weight int, detail string) {
		reasons = append(reasons, MatchReason{Source: source, Weight: weight, Detail: detail})
		if weight < score {
			score = weight
		}
	}

	if inv.incomplete {
		add(orphanSourceInventoryIncomplete, orphanScoreInventoryIncomplete,
			"some installed applications could not be listed, so the app that owns this may have been missed")
	}
	if name, ok := inv.nameMatch(id); ok {
		add(orphanSourceNameMatch, orphanScoreNameMatch,
			fmt.Sprintf("an installed application is named %q", name))
	}
	if isSharedSDKDomain(id) {
		add(orphanSourceSharedSDK, orphanScoreSharedSDK,
			"this is a library's data, which any application using it may write")
	} else if inv.sameVendor(id) {
		vendor, _ := orphanVendorKey(strings.ToLower(id))
		add(orphanSourceSameVendor, orphanScoreSameVendor,
			fmt.Sprintf("another %s application is installed", vendor))
	}
	if !modTime.IsZero() && now.Sub(modTime) < orphanRecentWindow {
		add(orphanSourceRecentlyModified, orphanScoreRecentlyModified,
			fmt.Sprintf("modified %s ago", roundAge(now.Sub(modTime))))
	}

	flags := confidenceFlags{ContainerData: rel == "Containers"}
	return Confidence{
		Score:         score,
		Band:          bandForScore(score, flags),
		Reasons:       reasons,
		ContainerData: flags.ContainerData,
	}
}

// roundAge renders a duration in days, or hours under a day.
func roundAge(d time.Duration) string {
	if d < 24*time.Hour {
		h := int(d.Hours())
		if h <= 1 {
			return "1 hour"
		}
		return fmt.Sprintf("%d hours", h)
	}
	days := int(d.Hours() / 24)
	if days == 1 {
		return "1 day"
	}
	return fmt.Sprintf("%d days", days)
}
