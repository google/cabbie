// Copyright 2026 Google LLC
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//      http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

// Package releasetest_test checks the repository files that the Release
// workflow (.github/workflows/release.yml) reads. Run it from the repository
// root with "go test ./releasetest/...".
package releasetest_test

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"testing"
)

// repoRoot is the repository root. go test runs tests in the package
// directory, so the root is its parent; other test runners may change it.
var repoRoot = ".."

// These are the commands in release.yml that read the version and release
// notes from CHANGELOG.md; parseChangelog implements them in Go.
const (
	versionCommand = `version=$(awk '/^## / { print substr($0, 4); exit }' CHANGELOG.md)`
	notesCommand   = `notes=$(awk '/^## / { if (seen) exit; seen = 1; next } seen' CHANGELOG.md | sed -e '/[^[:space:]]/,$!d')`
)

// semverPattern is the version pattern that release.yml accepts.
const semverPattern = `^(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)(-[0-9A-Za-z.-]+)?$`

// tagCheckLines look up the commit of the release tag and compare it with the
// commit being released. release.yml runs them in the version job, and in the
// release job, which has no checkout and so keeps its own copy. These lines,
// up to the comparison, must stay the same in both copies apart from
// indentation; the error message after them may differ.
var tagCheckLines = []string{
	`refs=$(git ls-remote "https://github.com/$GITHUB_REPOSITORY.git" "refs/tags/$tag" "refs/tags/$tag^{}")`,
	`tag_sha=$(awk -v t="refs/tags/$tag^{}" '$2 == t { print $1 }' <<<"$refs")`,
	`if [[ -z $tag_sha ]]; then`,
	`tag_sha=$(awk '{ print $1 }' <<<"$refs")`,
	`fi`,
	`if [[ -n $tag_sha && $tag_sha != "$GITHUB_SHA" ]]; then`,
}

var semverRE = regexp.MustCompile(semverPattern)

// readRepoFile returns the contents of a file in the repository, with CRLF
// line endings converted to LF.
func readRepoFile(t *testing.T, name string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(repoRoot, filepath.FromSlash(name)))
	if err != nil {
		t.Fatalf("Reading %s: %v", name, err)
	}
	return strings.ReplaceAll(string(b), "\r\n", "\n")
}

// changelogHeadings returns the version of every "## " heading in a changelog.
func changelogHeadings(text string) []string {
	var versions []string
	for _, line := range strings.Split(text, "\n") {
		if v, ok := strings.CutPrefix(line, "## "); ok {
			versions = append(versions, v)
		}
	}
	return versions
}

// parseChangelog returns the version and release notes that release.yml reads
// from a changelog: the text after the first "## " heading, and the lines
// between that heading and the next "## " heading without leading blank lines
// or trailing newlines.
func parseChangelog(text string) (version, notes string) {
	var lines []string
	seen := false
	for _, line := range strings.Split(text, "\n") {
		if v, ok := strings.CutPrefix(line, "## "); ok {
			if seen {
				break
			}
			seen = true
			version = v
			continue
		}
		if seen {
			lines = append(lines, line)
		}
	}
	for len(lines) > 0 && strings.TrimSpace(lines[0]) == "" {
		lines = lines[1:]
	}
	return version, strings.TrimRight(strings.Join(lines, "\n"), "\n")
}

func TestReleaseWorkflowReadsChangelog(t *testing.T) {
	workflow := readRepoFile(t, ".github/workflows/release.yml")
	for _, cmd := range []string{versionCommand, notesCommand, semverPattern} {
		if !strings.Contains(workflow, cmd) {
			t.Errorf("release.yml does not contain %q; update release_test.go to match release.yml", cmd)
		}
	}
}

func TestReleaseWorkflowChecksTagInBothJobs(t *testing.T) {
	var lines []string
	for _, l := range strings.Split(readRepoFile(t, ".github/workflows/release.yml"), "\n") {
		lines = append(lines, strings.TrimSpace(l))
	}
	workflow := "\n" + strings.Join(lines, "\n") + "\n"
	block := "\n" + strings.Join(tagCheckLines, "\n") + "\n"
	if n := strings.Count(workflow, block); n != 2 {
		t.Errorf("release.yml contains the tag check %d times, want 2 (version and release jobs); keep both copies the same:%s", n, block)
	}
	// Catch a third or partial copy that shares the ls-remote line, which
	// leaves the block count at 2.
	if n := strings.Count(workflow, tagCheckLines[0]); n != 2 {
		t.Errorf("release.yml runs %q %d times, want 2", tagCheckLines[0], n)
	}
}

func TestChangelogHeadings(t *testing.T) {
	versions := changelogHeadings(readRepoFile(t, "CHANGELOG.md"))
	if len(versions) == 0 {
		t.Fatal("CHANGELOG.md has no \"## \" version headings")
	}
	seen := make(map[string]bool)
	for _, v := range versions {
		if !semverRE.MatchString(v) {
			t.Errorf("CHANGELOG.md has heading %q, want \"## X.Y.Z\" or \"## X.Y.Z-suffix\"", "## "+v)
		}
		if seen[v] {
			t.Errorf("CHANGELOG.md has more than one \"## %s\" heading", v)
		}
		seen[v] = true
	}
}

func TestChangelogTopSectionHasNotes(t *testing.T) {
	version, notes := parseChangelog(readRepoFile(t, "CHANGELOG.md"))
	if strings.TrimSpace(notes) == "" {
		t.Errorf("CHANGELOG.md section %q has no release notes", version)
	}
	if strings.Contains(notes, "\n## ") {
		t.Errorf("Release notes for %q include the next section:\n%s", version, notes)
	}
}

// changelogTests are changelogs and the version and notes release.yml reads
// from them.
var changelogTests = []struct {
	desc        string
	changelog   string
	wantVersion string
	wantNotes   string
}{
	{
		desc:        "two_sections",
		changelog:   "# Changelog\n\n## 1.1.0\n\n- New.\n\n## 1.0.6\n\n- Old.\n",
		wantVersion: "1.1.0",
		wantNotes:   "- New.",
	},
	{
		desc:        "subheadings_stay_in_notes",
		changelog:   "## 2.0.0-rc1\n\n### Added\n\n- A.\n\n### Fixed\n\n- B.\n\n## 1.0.0\n- C.\n",
		wantVersion: "2.0.0-rc1",
		wantNotes:   "### Added\n\n- A.\n\n### Fixed\n\n- B.",
	},
	{
		desc:        "comment_before_first_heading",
		changelog:   "<!--\nThe first \"## X.Y.Z\" heading is the version.\n-->\n\n# Changelog\n\n## 1.2.3\n- Only.",
		wantVersion: "1.2.3",
		wantNotes:   "- Only.",
	},
	{
		desc:        "heading_without_space_is_text",
		changelog:   "## 1.0.0\n- A.\n##1.0.1\n- B.\n",
		wantVersion: "1.0.0",
		wantNotes:   "- A.\n##1.0.1\n- B.",
	},
	{
		desc:        "whitespace_only_section",
		changelog:   "## 1.0.0\n\n  \n\t\n## 0.9.0\n- A.\n",
		wantVersion: "1.0.0",
		wantNotes:   "",
	},
	{
		desc:        "no_heading",
		changelog:   "# Changelog\n\n- A.\n",
		wantVersion: "",
		wantNotes:   "",
	},
}

func TestParseChangelog(t *testing.T) {
	for _, tc := range changelogTests {
		t.Run(tc.desc, func(t *testing.T) {
			version, notes := parseChangelog(tc.changelog)
			if version != tc.wantVersion || notes != tc.wantNotes {
				t.Errorf("parseChangelog(%q) = (%q, %q), want (%q, %q)", tc.changelog, version, notes, tc.wantVersion, tc.wantNotes)
			}
		})
	}
}

// TestParseChangelogMatchesWorkflowCommands runs the release.yml commands on
// the changelogTests changelogs and checks that they read the same version and
// notes as parseChangelog.
func TestParseChangelogMatchesWorkflowCommands(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("The release workflow runs these commands on Linux.")
	}
	bash, err := exec.LookPath("bash")
	if err != nil {
		t.Skipf("bash not found: %v", err)
	}
	script := versionCommand + "\n" + notesCommand + "\n" + `printf '%s\0%s' "$version" "$notes"` + "\n"
	for _, tc := range changelogTests {
		t.Run(tc.desc, func(t *testing.T) {
			dir := t.TempDir()
			if err := os.WriteFile(filepath.Join(dir, "CHANGELOG.md"), []byte(tc.changelog), 0644); err != nil {
				t.Fatal(err)
			}
			cmd := exec.Command(bash, "-e", "-o", "pipefail", "-c", script)
			cmd.Dir = dir
			out, err := cmd.Output()
			if err != nil {
				t.Fatalf("Running the release.yml commands on %q failed: %v", tc.changelog, err)
			}
			version, notes, ok := strings.Cut(string(out), "\x00")
			if !ok {
				t.Fatalf("Running the release.yml commands on %q printed %q, want version and notes separated by NUL", tc.changelog, out)
			}
			if version != tc.wantVersion || notes != tc.wantNotes {
				t.Errorf("The release.yml commands read (%q, %q) from %q, want (%q, %q)", version, notes, tc.changelog, tc.wantVersion, tc.wantNotes)
			}
		})
	}
}

func TestReleaseFilesExist(t *testing.T) {
	// Repository files that the Release and Go Tests workflows use.
	for _, name := range []string{
		"CHANGELOG.md",
		"LICENSE",
		"go.mod",
		"update_third_party_licenses.sh",
		".github/workflows/go_tests.yml",
	} {
		if _, err := os.Stat(filepath.Join(repoRoot, filepath.FromSlash(name))); err != nil {
			t.Errorf("Release file %s: %v", name, err)
		}
	}
}

func TestLicenseScriptIsExecutable(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows has no executable file mode.")
	}
	fi, err := os.Stat(filepath.Join(repoRoot, "update_third_party_licenses.sh"))
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode().Perm()&0111 == 0 {
		t.Errorf("update_third_party_licenses.sh has mode %v, want it executable; the workflows run it as ./update_third_party_licenses.sh", fi.Mode())
	}
}

// licenseScriptResult is the outcome of runLicenseScript.
type licenseScriptResult struct {
	exitCode int
	output   string
	// goCalled reports whether the script ran the go command.
	goCalled bool
	// outParent is the parent directory of the output directory passed to the
	// script, which doesn't exist before it runs.
	outParent string
}

// runLicenseScript runs update_third_party_licenses.sh with a fake go command
// that records that it ran and fails, so the script stops at its first go
// command without building or downloading anything. If goarch is nil,
// TARGET_GOARCH is unset. If args is empty, the script gets a temporary output
// directory as its only argument; otherwise it gets args instead.
func runLicenseScript(t *testing.T, goarch *string, args ...string) licenseScriptResult {
	t.Helper()
	bash, err := exec.LookPath("bash")
	if err != nil {
		t.Skipf("bash not found: %v", err)
	}
	script, err := filepath.Abs(filepath.Join(repoRoot, "update_third_party_licenses.sh"))
	if err != nil {
		t.Fatal(err)
	}
	tmp := t.TempDir()
	bin := filepath.Join(tmp, "bin")
	if err := os.Mkdir(bin, 0755); err != nil {
		t.Fatal(err)
	}
	marker := filepath.Join(tmp, "go-called")
	fakeGo := "#!/bin/sh\necho \"$@\" >> \"$FAKE_GO_MARKER\"\nexit 1\n"
	if err := os.WriteFile(filepath.Join(bin, "go"), []byte(fakeGo), 0755); err != nil {
		t.Fatal(err)
	}
	outParent := filepath.Join(tmp, "out")
	scriptArgs := []string{script, filepath.Join(outParent, "THIRD_PARTY_LICENSES")}
	if len(args) > 0 {
		scriptArgs = append([]string{script}, args...)
	}

	var env []string
	for _, kv := range os.Environ() {
		name, _, _ := strings.Cut(kv, "=")
		switch name {
		case "TARGET_GOARCH", "PATH", "FAKE_GO_MARKER":
			continue
		}
		env = append(env, kv)
	}
	env = append(env,
		"PATH="+bin+string(os.PathListSeparator)+os.Getenv("PATH"),
		"FAKE_GO_MARKER="+marker,
	)
	if goarch != nil {
		env = append(env, "TARGET_GOARCH="+*goarch)
	}

	cmd := exec.Command(bash, scriptArgs...)
	cmd.Env = env
	cmd.Dir = tmp
	out, err := cmd.CombinedOutput()
	res := licenseScriptResult{output: string(out), outParent: outParent}
	var exitErr *exec.ExitError
	switch {
	case err == nil:
	case errors.As(err, &exitErr):
		res.exitCode = exitErr.ExitCode()
	default:
		t.Fatalf("Running update_third_party_licenses.sh: %v", err)
	}
	if _, err := os.Stat(marker); err == nil {
		res.goCalled = true
	} else if !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
	return res
}

func TestLicenseScriptRejectsInvalidTargetGoarch(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("The workflows run update_third_party_licenses.sh on Linux.")
	}
	for _, goarch := range []string{"x86_64", "386", "ARM64", "arm64 ", "arm"} {
		t.Run(goarch, func(t *testing.T) {
			res := runLicenseScript(t, &goarch)
			if res.exitCode != 2 {
				t.Errorf("TARGET_GOARCH=%q update_third_party_licenses.sh exited with %d, want 2; output:\n%s", goarch, res.exitCode, res.output)
			}
			if !strings.Contains(res.output, "TARGET_GOARCH must be amd64 or arm64") {
				t.Errorf("TARGET_GOARCH=%q update_third_party_licenses.sh printed %q, want a TARGET_GOARCH error", goarch, res.output)
			}
			if res.goCalled {
				t.Errorf("TARGET_GOARCH=%q update_third_party_licenses.sh ran go, want it to stop first", goarch)
			}
			if _, err := os.Stat(res.outParent); !errors.Is(err, os.ErrNotExist) {
				t.Errorf("TARGET_GOARCH=%q update_third_party_licenses.sh created %s (stat error: %v), want nothing created", goarch, res.outParent, err)
			}
		})
	}
}

func TestLicenseScriptAcceptsTargetGoarch(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("The workflows run update_third_party_licenses.sh on Linux.")
	}
	empty, amd64, arm64 := "", "amd64", "arm64"
	tests := []struct {
		desc   string
		goarch *string
	}{
		{desc: "unset", goarch: nil},
		{desc: "empty", goarch: &empty},
		{desc: "amd64", goarch: &amd64},
		{desc: "arm64", goarch: &arm64},
	}
	for _, tc := range tests {
		t.Run(tc.desc, func(t *testing.T) {
			res := runLicenseScript(t, tc.goarch)
			// The fake go command fails, so the script stops there with its
			// exit code.
			if res.exitCode != 1 {
				t.Errorf("update_third_party_licenses.sh with TARGET_GOARCH %s exited with %d, want 1 from the fake go; output:\n%s", tc.desc, res.exitCode, res.output)
			}
			if !res.goCalled {
				t.Errorf("update_third_party_licenses.sh with TARGET_GOARCH %s did not run go; output:\n%s", tc.desc, res.output)
			}
			entries, err := os.ReadDir(res.outParent)
			if err != nil {
				t.Fatalf("Reading the output parent directory: %v", err)
			}
			for _, e := range entries {
				t.Errorf("update_third_party_licenses.sh with TARGET_GOARCH %s left %s in the output parent directory after failing, want it empty", tc.desc, e.Name())
			}
		})
	}
}

func TestLicenseScriptRejectsBadArguments(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("The workflows run update_third_party_licenses.sh on Linux.")
	}
	amd64 := "amd64"
	for _, args := range [][]string{{"-h"}, {"a", "b"}} {
		res := runLicenseScript(t, &amd64, args...)
		if res.exitCode != 2 || res.goCalled {
			t.Errorf("update_third_party_licenses.sh %q exited with %d (go called: %t), want 2 without running go; output:\n%s", args, res.exitCode, res.goCalled, res.output)
		}
	}
}
