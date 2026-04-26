package main

import (
	"os"
	"path/filepath"
	"testing"
)

func TestCompareVersions(t *testing.T) {
	cases := []struct {
		name     string
		a, b     string
		want     int
		wantErr  bool
	}{
		{"equal", "v0.4.2", "v0.4.2", 0, false},
		{"equal_no_v", "0.4.2", "v0.4.2", 0, false},
		{"a_lt_b_patch", "v0.4.1", "v0.4.2", -1, false},
		{"a_gt_b_patch", "v0.4.2", "v0.4.1", 1, false},
		{"a_lt_b_minor", "v0.4.9", "v0.5.0", -1, false},
		{"a_lt_b_major", "v0.9.9", "v1.0.0", -1, false},
		{"prerelease_lt_release", "v1.0.0-rc.1", "v1.0.0", -1, false},
		{"release_gt_prerelease", "v1.0.0", "v1.0.0-beta", 1, false},
		{"prerelease_lex", "v1.0.0-alpha", "v1.0.0-beta", -1, false},
		{"build_metadata_ignored", "v1.0.0+abc", "v1.0.0+def", 0, false},
		{"dev_lt_release", "0.0.0-dev", "v0.4.2", -1, false},
		{"release_gt_dev", "v0.4.2", "0.0.0-dev", 1, false},
		{"dev_eq_dev", "0.0.0-dev", "0.0.0-dev", 0, false},
		{"bad_a", "not-a-version", "v1.0.0", 0, true},
		{"bad_b", "v1.0.0", "1.x.0", 0, true},
		{"too_few_parts", "v1.0", "v1.0.0", 0, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := compareVersions(tc.a, tc.b)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("compareVersions(%q,%q) want error, got nil (result=%d)", tc.a, tc.b, got)
				}
				return
			}
			if err != nil {
				t.Fatalf("compareVersions(%q,%q) unexpected err: %v", tc.a, tc.b, err)
			}
			if got != tc.want {
				t.Fatalf("compareVersions(%q,%q)=%d, want %d", tc.a, tc.b, got, tc.want)
			}
		})
	}
}

func TestDetectPlatform(t *testing.T) {
	cases := []struct {
		name           string
		goos, goarch   string
		wantOS, wantA  string
		wantErr        bool
	}{
		{"darwin_amd64", "darwin", "amd64", "darwin", "amd64", false},
		{"darwin_arm64", "darwin", "arm64", "darwin", "arm64", false},
		{"linux_amd64", "linux", "amd64", "linux", "amd64", false},
		{"linux_arm64", "linux", "arm64", "linux", "arm64", false},
		{"windows_amd64", "windows", "amd64", "windows", "amd64", false},
		{"windows_arm64_unsupported", "windows", "arm64", "", "", true},
		{"freebsd_unsupported", "freebsd", "amd64", "", "", true},
		{"unknown_arch", "linux", "386", "", "", true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			os, arch, err := detectPlatform(tc.goos, tc.goarch)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("detectPlatform(%q,%q) want error, got (%q,%q)", tc.goos, tc.goarch, os, arch)
				}
				return
			}
			if err != nil {
				t.Fatalf("detectPlatform(%q,%q) unexpected err: %v", tc.goos, tc.goarch, err)
			}
			if os != tc.wantOS || arch != tc.wantA {
				t.Fatalf("detectPlatform(%q,%q)=(%q,%q), want (%q,%q)",
					tc.goos, tc.goarch, os, arch, tc.wantOS, tc.wantA)
			}
		})
	}
}

func TestReadChecksumFor(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "sums.txt")
	body := "" +
		"abc123  dfseo_0.5.0_darwin_arm64\n" +
		"def456 *dfseo_0.5.0_linux_amd64\n" +
		"\n" + // blank line, must not break parsing
		"# comment-ish line\n" +
		"deadbeef  some_other_file\n"
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatalf("write: %v", err)
	}

	got, err := readChecksumFor(path, "dfseo_0.5.0_darwin_arm64")
	if err != nil {
		t.Fatalf("darwin_arm64: %v", err)
	}
	if got != "abc123" {
		t.Fatalf("darwin_arm64 hash = %q want %q", got, "abc123")
	}

	got, err = readChecksumFor(path, "dfseo_0.5.0_linux_amd64")
	if err != nil {
		t.Fatalf("linux_amd64: %v", err)
	}
	if got != "def456" {
		t.Fatalf("linux_amd64 hash = %q want %q", got, "def456")
	}

	if _, err := readChecksumFor(path, "not_in_file"); err == nil {
		t.Fatal("missing artifact: want error, got nil")
	}
}
