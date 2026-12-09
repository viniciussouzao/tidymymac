package scriptgen

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// chdirToTempDir points the working directory at a fresh temp dir for the
// duration of the test -- GenerateFix (like Generate) writes its output
// relative to os.Getwd() -- and restores the original on cleanup.
func chdirToTempDir(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	orig, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chdir(dir); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chdir(orig) })
	return dir
}

func TestGenerateFixWritesRunnableScriptWithEachCommand(t *testing.T) {
	chdirToTempDir(t)

	commands := []string{
		"sudo rm -rf '/Applications/Foo.app'",
		"sudo rm -rf '/Applications/Bar.app'",
	}

	path, err := GenerateFix(commands)
	if err != nil {
		t.Fatalf("GenerateFix() error: %v", err)
	}
	if filepath.Base(path) == "" || !strings.HasSuffix(path, ".sh") {
		t.Errorf("path = %q, want a .sh file", path)
	}

	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("Stat(%q) error: %v", path, err)
	}
	if info.Mode().Perm()&0o100 == 0 {
		t.Errorf("mode = %v, want the script to be executable", info.Mode())
	}

	content, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("ReadFile() error: %v", err)
	}
	got := string(content)

	if !strings.HasPrefix(got, "#!/bin/bash\n") {
		t.Errorf("script does not start with a shebang:\n%s", got)
	}
	for _, c := range commands {
		if !strings.Contains(got, c) {
			t.Errorf("script is missing command %q:\n%s", c, got)
		}
	}
	if !strings.Contains(got, "read -p") {
		t.Errorf("script does not confirm before running, want a read -p prompt:\n%s", got)
	}
}

func TestGenerateFixEscapesSingleQuotesInEchoedCommand(t *testing.T) {
	chdirToTempDir(t)

	command := `sudo rm -rf '/Applications/It'\''s Here.app'`
	path, err := GenerateFix([]string{command})
	if err != nil {
		t.Fatalf("GenerateFix() error: %v", err)
	}

	content, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("ReadFile() error: %v", err)
	}
	if !strings.Contains(string(content), command) {
		t.Errorf("script does not contain the literal command to run:\n%s", content)
	}
}
