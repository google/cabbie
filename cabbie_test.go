// Copyright 2019 Google LLC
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

package main

import (
	"errors"
	"golang.org/x/net/context"
	"strings"
	"testing"
	"time"

	"flag"
	"github.com/google/cabbie/cablib"
	"github.com/google/cabbie/enforcement"
	"github.com/google/go-cmp/cmp"
	"golang.org/x/sys/windows/registry"
)

const (
	testPath = `SOFTWARE\Cabbie_MainTest`
)

func createTestKeys() error {
	k, _, err := registry.CreateKey(registry.LOCAL_MACHINE, testPath, registry.ALL_ACCESS)
	if err != nil {
		return err
	}
	return k.Close()
}

func cleanupTestKey() error {
	return registry.DeleteKey(registry.LOCAL_MACHINE, testPath)
}

func TestRegLoadKeyMissing(t *testing.T) {
	// Setup
	cleanupTestKey()
	expected := newSettings()
	testconfig := newSettings()
	// End Setup
	if err := testconfig.regLoad(testPath); err != registry.ErrNotExist {
		t.Error(err)
	}
	if !(cmp.Equal(testconfig, expected)) {
		t.Errorf("testconfig.regload(%s) = %v, want %v", testPath, testconfig, expected)
	}
}

func TestRegLoadKeyEmpty(t *testing.T) {
	// Setup
	if err := createTestKeys(); err != nil {
		t.Fatal(err)
	}
	defer cleanupTestKey()
	expected := newSettings()
	testconfig := newSettings()
	// End Setup
	if err := testconfig.regLoad(testPath); err != nil {
		t.Error(err)
	}
	if !(cmp.Equal(testconfig, expected)) {
		t.Errorf("testconfig.regLoad(%s) = %v, want %v", testPath, testconfig, expected)
	}
}

func TestRegLoadRequiredCategories(t *testing.T) {
	// Setup
	rc := []string{"Bar", "Foo"}
	if err := createTestKeys(); err != nil {
		t.Fatal(err)
	}
	k, _, err := registry.CreateKey(registry.LOCAL_MACHINE, testPath, registry.SET_VALUE)
	if err != nil {
		t.Fatal(err)
	}
	if err := k.SetStringsValue("RequiredCategories", rc); err != nil {
		t.Fatal(err)
	}
	k.Close()
	defer cleanupTestKey()

	expected := newSettings()
	expected.RequiredCategories = rc
	testconfig := newSettings()
	// End Setup
	if err := testconfig.regLoad(testPath); err != nil {
		t.Error(err)
	}
	if !(cmp.Equal(testconfig, expected)) {
		t.Errorf("testconfig.regLoad(%s) = %v, want %v", testPath, testconfig, expected)
	}
}

func TestSetRebootMetricClearsStaleRebootTime(t *testing.T) {
	origRegPath := cablib.RegPath
	origRebootRequired := cablib.RebootRequired
	defer func() {
		cablib.RegPath = origRegPath
		cablib.RebootRequired = origRebootRequired
	}()

	cablib.RegPath = testPath
	cablib.RebootRequired = func() (bool, error) { return false, nil }

	if err := createTestKeys(); err != nil {
		t.Fatal(err)
	}
	defer cleanupTestKey()

	if err := cablib.SetRebootTime(time.Now().Add(2 * time.Hour)); err != nil {
		t.Fatal(err)
	}

	setRebootMetric()

	rt, err := cablib.RebootTime()
	if err != nil {
		t.Errorf("cablib.RebootTime() error = %v", err)
	}
	if !rt.IsZero() {
		t.Errorf("cablib.RebootTime() = %v, want zero time after setRebootMetric with RebootRequired=false", rt)
	}
}

func TestEnforce(t *testing.T) {
	for _, tc := range []struct {
		name        string
		getErr      error
		installErr  error
		hideErr     error
		wantErr     bool
		wantUnhide  bool
		wantHideIDs int
	}{
		{
			name:        "partial error applies required and hidden without unhiding",
			getErr:      errors.New("insecure file"),
			wantErr:     true,
			wantUnhide:  false,
			wantHideIDs: 1,
		},
		{
			name:        "clean read runs unhide and aggregates hide error",
			hideErr:     errors.New("hide failed"),
			wantErr:     true,
			wantUnhide:  true,
			wantHideIDs: 1,
		},
		{
			name:        "install error returns error and still hides updates",
			installErr:  errors.New("install failed"),
			wantErr:     true,
			wantUnhide:  true,
			wantHideIDs: 1,
		},
		{
			name:        "clean read succeeds",
			wantErr:     false,
			wantUnhide:  true,
			wantHideIDs: 1,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var installed, hidden string
			var hideIDs int
			var unhideCalled bool

			err := enforcer{
				get: func() (enforcement.Enforcements, error) {
					return enforcement.Enforcements{
						Required:       []string{"4018073"},
						Hidden:         []string{"5000001"},
						HiddenUpdateID: []string{"22222222-2222-2222-2222-222222222222"},
						Unhide:         []string{"9999999"},
						UnhideUpdateID: []string{"11111111-1111-1111-1111-111111111111"},
					}, tc.getErr
				},
				install: func(_ context.Context, kbs string) error {
					installed = kbs
					return tc.installErr
				},
				hide: func(kbs KBSet) error {
					hidden = strings.Join(kbs.kbSlice, ",")
					return tc.hideErr
				},
				hideID: func(ids []string) error {
					hideIDs = len(ids)
					return nil
				},
				unhide: func(_, _ updateSet) error {
					unhideCalled = true
					return nil
				},
			}.run(context.Background())

			if (err != nil) != tc.wantErr {
				t.Fatalf("enforcer.run() error = %v, wantErr %v", err, tc.wantErr)
			}
			if installed != "4018073" {
				t.Errorf("installed = %q, want 4018073", installed)
			}
			if hidden != "5000001" {
				t.Errorf("hidden = %q, want 5000001", hidden)
			}
			if hideIDs != tc.wantHideIDs {
				t.Errorf("hideIDs = %d, want %d", hideIDs, tc.wantHideIDs)
			}
			if unhideCalled != tc.wantUnhide {
				t.Errorf("unhideCalled = %v, want %v", unhideCalled, tc.wantUnhide)
			}
		})
	}
}

func TestInitDriverExclusionPreservesPriorOnError(t *testing.T) {
	t.Cleanup(func() { excludedDrivers.set(nil) })

	if err := initDriverExclusionWith(func() (enforcement.Enforcements, error) {
		return enforcement.Enforcements{ExcludedDrivers: []enforcement.DriverExclude{{DriverClass: "existing"}}}, nil
	}); err != nil {
		t.Fatalf("initial initDriverExclusionWith failed: %v", err)
	}

	if err := initDriverExclusionWith(func() (enforcement.Enforcements, error) {
		return enforcement.Enforcements{}, errors.New("insecure dir")
	}); err == nil {
		t.Fatal("initDriverExclusionWith() expected error, got nil")
	}

	got := excludedDrivers.get()
	if len(got) != 1 || got[0].DriverClass != "existing" {
		t.Errorf("excludedDrivers = %v, want preserved [{DriverClass: existing}]", got)
	}
}

func TestVersionString(t *testing.T) {
	tests := []struct {
		desc    string
		version string
		want    string
	}{
		{desc: "unstamped", version: "dev", want: "dev"},
		{desc: "stamped", version: "1.1.0", want: "1.1.0"},
		{desc: "prerelease", version: "1.2.0-rc1", want: "1.2.0-rc1"},
		{desc: "surrounding_space", version: " 1.1.0\n", want: "1.1.0"},
		{desc: "empty", version: "", want: "dev"},
		{desc: "whitespace", version: " \t\r\n", want: "dev"},
	}
	orig := version
	t.Cleanup(func() { version = orig })
	for _, tc := range tests {
		t.Run(tc.desc, func(t *testing.T) {
			version = tc.version
			if got := versionString(); got != tc.want {
				t.Errorf("versionString() with version %q = %q, want %q", tc.version, got, tc.want)
			}
		})
	}
}

func TestRegisterVersionFlag(t *testing.T) {
	fs := flag.NewFlagSet("cabbie", flag.ContinueOnError)
	registerVersionFlag(fs)
	f := fs.Lookup("version")
	if f == nil {
		t.Fatal("registerVersionFlag(fs) did not register -version")
	}
	if got := f.DefValue; got != "false" {
		t.Errorf("registerVersionFlag(fs) registered -version with default %q, want %q", got, "false")
	}
}

func TestIsVersionRequested(t *testing.T) {
	tests := []struct {
		desc string
		// preregister registers a boolean -version first, as some linked
		// libraries do; registerVersionFlag must reuse it without panicking.
		preregister bool
		args        []string
		want        bool
	}{
		{desc: "unset", want: false},
		{desc: "single_dash", args: []string{"-version"}, want: true},
		{desc: "double_dash", args: []string{"--version"}, want: true},
		{desc: "explicit_true", args: []string{"--version=true"}, want: true},
		{desc: "explicit_false", args: []string{"--version=false"}, want: false},
		{desc: "other_flag", args: []string{"-debug"}, want: false},
		{desc: "after_subcommand", args: []string{"list", "-version"}, want: false},
		{desc: "preregistered_unset", preregister: true, want: false},
		{desc: "preregistered_set", preregister: true, args: []string{"-version"}, want: true},
		{desc: "preregistered_explicit_false", preregister: true, args: []string{"--version=false"}, want: false},
	}
	for _, tc := range tests {
		t.Run(tc.desc, func(t *testing.T) {
			fs := flag.NewFlagSet("cabbie", flag.ContinueOnError)
			fs.Bool("debug", false, "Run in debug mode")
			if tc.preregister {
				fs.Bool("version", false, "Print version and build info and exit")
			}
			registerVersionFlag(fs)
			if err := fs.Parse(tc.args); err != nil {
				t.Fatalf("fs.Parse(%q) failed: %v", tc.args, err)
			}
			if got := isVersionRequested(fs); got != tc.want {
				t.Errorf("isVersionRequested(fs) after parsing %q (preregister %t) = %t, want %t", tc.args, tc.preregister, got, tc.want)
			}
		})
	}
}

func TestIsVersionRequestedNoFlag(t *testing.T) {
	fs := flag.NewFlagSet("cabbie", flag.ContinueOnError)
	if isVersionRequested(fs) {
		t.Error("isVersionRequested(fs) without a -version flag = true, want false")
	}
}

func TestIsVersionRequestedNonBoolFlag(t *testing.T) {
	fs := flag.NewFlagSet("cabbie", flag.ContinueOnError)
	fs.String("version", "", "A non-boolean flag of the same name")
	if err := fs.Parse([]string{"-version=1.2.3"}); err != nil {
		t.Fatalf("fs.Parse(-version=1.2.3) failed: %v", err)
	}
	if isVersionRequested(fs) {
		t.Error("isVersionRequested(fs) with a string -version of \"1.2.3\" = true, want false")
	}
}
