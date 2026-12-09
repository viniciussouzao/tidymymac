package commands

import (
	"bytes"
	"errors"
	"io/fs"
	"strings"
	"testing"

	"github.com/viniciussouzao/tidymymac/internal/cleaner"
)

func TestWriteCleanOutput_JSON(t *testing.T) {
	output := CleanOutput{
		Result: CleanResult{
			TotalFiles:     2,
			TotalSize:      1536,
			TotalSizeHuman: "1.5 KB",
			Categories: []CleanCategoryResult{
				{Name: "Temporary Files", DeletedFiles: 2, DeletedSize: 1536},
			},
		},
		Revalidation: &RevalidationSummary{
			RevalidatedFiles: 2,
			MissingFiles:     1,
			TypeChangedFiles: 0,
			EmptyCategories:  0,
		},
	}

	var buf bytes.Buffer
	if err := WriteCleanOutput(&buf, output, "json"); err != nil {
		t.Fatalf("WriteCleanOutput() error: %v", err)
	}

	got := buf.String()
	for _, want := range []string{`"result"`, `"revalidation"`, `"revalidated_files": 2`, `"total_files": 2`} {
		if !strings.Contains(got, want) {
			t.Errorf("output missing %q\n%s", want, got)
		}
	}
	if strings.Contains(got, "celebration") {
		t.Errorf("JSON output must not include a celebration message\n%s", got)
	}
}

func TestWriteCleanOutput_UnsupportedFormat(t *testing.T) {
	var buf bytes.Buffer
	err := WriteCleanOutput(&buf, CleanOutput{}, "csv")
	if err == nil {
		t.Fatal("expected error for unsupported format")
	}
}

// TestItemErrors_PermissionFixErrorKeepsCommandAndMessage guards against the
// bug a real uninstall run hit: cleaner.PermissionFixError wraps a
// *fs.PathError, so checking for *fs.PathError via errors.As before checking
// for *cleaner.PermissionFixError would find the wrapped PathError first and
// keep only its bare "permission denied", discarding both the actionable
// message and the Command a saved script needs.
func TestItemErrors_PermissionFixErrorKeepsCommandAndMessage(t *testing.T) {
	inner := &fs.PathError{Op: "remove", Path: "/Applications/Foo.app/Contents/_CodeSignature/CodeResources", Err: fs.ErrPermission}
	fixErr := &cleaner.PermissionFixError{
		Path:    "/Applications/Foo.app",
		Command: "sudo rm -rf '/Applications/Foo.app'",
		Err:     inner,
	}

	details, truncated := itemErrors([]error{fixErr})
	if truncated {
		t.Fatalf("truncated = true for a single error")
	}
	if len(details) != 1 {
		t.Fatalf("details = %v, want exactly one", details)
	}

	got := details[0]
	if got.Path != "/Applications/Foo.app" {
		t.Errorf("Path = %q, want the bundle path from PermissionFixError, not the nested path from the wrapped *fs.PathError", got.Path)
	}
	if got.Command != "sudo rm -rf '/Applications/Foo.app'" {
		t.Errorf("Command = %q, want the fix command to survive", got.Command)
	}
	if !strings.Contains(got.Reason, "elevated permissions") {
		t.Errorf("Reason = %q, want the actionable message, not just the bare wrapped PathError", got.Reason)
	}
}

// TestItemErrors_PlainPathErrorUnaffected pins the common, unwrapped case
// (what os.Remove/os.RemoveAll return today for every cleaner other than
// AppUninstaller's bundle-removal special case): still split into Path and a
// short Reason, and no Command.
func TestItemErrors_PlainPathErrorUnaffected(t *testing.T) {
	err := &fs.PathError{Op: "remove", Path: "/tmp/leftover", Err: fs.ErrPermission}

	details, _ := itemErrors([]error{err})
	if len(details) != 1 {
		t.Fatalf("details = %v, want exactly one", details)
	}
	got := details[0]
	if got.Path != "/tmp/leftover" {
		t.Errorf("Path = %q, want %q", got.Path, "/tmp/leftover")
	}
	if got.Command != "" {
		t.Errorf("Command = %q, want empty for a plain removal error", got.Command)
	}
	if !errors.Is(err, fs.ErrPermission) {
		t.Fatalf("test setup: err should be a permission error")
	}
}

func TestItemErrors_PreservedErrorIsMarkedKept(t *testing.T) {
	kept := &cleaner.PreservedError{
		Path:    "/Users/me/Library/Containers/com.acme.editor",
		Command: "rm -rf '/Users/me/Library/Containers/com.acme.editor'",
		Err:     errors.New("preserving /Users/me/Library/Containers/com.acme.editor: Acme could not be removed"),
	}

	details, _ := itemErrors([]error{kept})
	if len(details) != 1 {
		t.Fatalf("details = %+v, want one", details)
	}
	got := details[0]
	if !got.Kept || got.Path != kept.Path || got.Command != kept.Command || got.Reason != kept.Error() {
		t.Errorf("detail = %+v, want kept with path, command and the full message", got)
	}
}
