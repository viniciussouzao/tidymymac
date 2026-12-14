package cmd

import (
	"errors"
	"testing"

	"github.com/viniciussouzao/tidymymac/internal/commands"
)

func TestScanFailure(t *testing.T) {
	tests := []struct {
		name   string
		result commands.ScanResult
		want   string
	}{
		{
			name: "warnings only exit cleanly",
			result: commands.ScanResult{Categories: []commands.ScanCategoryResult{
				{Name: "Application Caches", Warnings: []string{"operation not permitted"}},
			}},
		},
		{
			// HasErrors without a failed category used to print
			// "scan completed with errors in: " with nothing after it.
			name: "HasErrors with no failed category exits cleanly",
			result: commands.ScanResult{HasErrors: true, Categories: []commands.ScanCategoryResult{
				{Name: "Temporary Files"},
			}},
		},
		{
			name: "failed categories are named",
			result: commands.ScanResult{HasErrors: true, Categories: []commands.ScanCategoryResult{
				{Name: "Docker", Err: errors.New("daemon not running")},
				{Name: "Downloads"},
				{Name: "Xcode", Err: errors.New("boom")},
			}},
			want: "scan completed with errors in: Docker, Xcode",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := scanFailure(tt.result)
			if tt.want == "" {
				if err != nil {
					t.Fatalf("scanFailure() = %v, want nil", err)
				}
				return
			}
			if err == nil || err.Error() != tt.want {
				t.Fatalf("scanFailure() = %v, want %q", err, tt.want)
			}
		})
	}
}
