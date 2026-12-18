// Copyright 2021 Google LLC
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

//go:build windows

package enforcement

import (
	"golang.org/x/net/context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"
	"unsafe"

	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"
	"golang.org/x/sys/windows"
)

var (
	testData         = "testdata/"
	procReplaceFileW = windows.NewLazySystemDLL("kernel32.dll").NewProc("ReplaceFileW")
)

func replaceFileW(replaced, replacement string) error {
	r16, err := windows.UTF16PtrFromString(replaced)
	if err != nil {
		return err
	}
	s16, err := windows.UTF16PtrFromString(replacement)
	if err != nil {
		return err
	}
	r0, _, callErr := procReplaceFileW.Call(
		uintptr(unsafe.Pointer(r16)),
		uintptr(unsafe.Pointer(s16)),
		0, 0, 0, 0,
	)
	if r0 == 0 {
		return callErr
	}
	return nil
}

func TestDedupe(t *testing.T) {
	tests := []struct {
		desc string
		in   Enforcements
		want Enforcements
	}{
		{
			"no dups",
			Enforcements{Required: []string{"4018073", "67891011"}},
			Enforcements{Required: []string{"4018073", "67891011"}},
		},
		{
			"no dups and empty",
			Enforcements{Required: []string{}},
			Enforcements{Required: []string{}},
		},
		{
			"with dup requireds",
			Enforcements{Required: []string{"4018073", "67891011", "4018073", "4018073"}},
			Enforcements{Required: []string{"4018073", "67891011"}},
		},
		{
			"with dup hidden",
			Enforcements{Hidden: []string{"4018073", "67891011", "4018073", "4018073"}},
			Enforcements{Hidden: []string{"4018073", "67891011"}},
		},
		{
			"with dup unhide",
			Enforcements{Unhide: []string{"4018073", "67891011", "4018073", "4018073"}},
			Enforcements{Unhide: []string{"4018073", "67891011"}},
		},
		{
			"with dup unhide update ids",
			Enforcements{UnhideUpdateID: []string{"8870bdb3", "245bd515", "8870bdb3"}},
			Enforcements{UnhideUpdateID: []string{"8870bdb3", "245bd515"}},
		},
		{
			"with dup excluded drivers",
			Enforcements{ExcludedDrivers: []DriverExclude{
				{DriverClass: "Dupe"},
				{DriverClass: "Unique"},
				{DriverDateVer: "2020-01-01"},
				{DriverClass: "Dupe"},
				{DriverDateVer: "2020-01-01"},
				{DriverClass: "Dupe", DriverDateVer: "2020-01-01"},
				{DriverClass: "Dupe", DriverDateVer: "2020-01-01"},
			}},
			Enforcements{ExcludedDrivers: []DriverExclude{
				{DriverClass: "Dupe"},
				{DriverClass: "Unique"},
				{DriverDateVer: "2020-01-01"},
				{DriverClass: "Dupe", DriverDateVer: "2020-01-01"},
			}},
		},
	}
	for _, tt := range tests {
		t.Run(tt.desc, func(t *testing.T) {
			tt.in.dedupe()
			if diff := cmp.Diff(tt.in, tt.want, cmpopts.EquateEmpty()); diff != "" {
				t.Errorf("enforcements(%s) returned unexpected diff (-want +got):\n%s", tt.desc, diff)
			}
		})
	}
}

func TestReconcile(t *testing.T) {
	tests := []struct {
		desc string
		in   Enforcements
		want Enforcements
	}{
		{
			"no conflicts",
			Enforcements{
				Hidden:         []string{"4018073"},
				HiddenUpdateID: []string{"8870bdb3-95f9-43d9-9ba4-1f0e7cf13db2"},
				Unhide:         []string{"67891011"},
				UnhideUpdateID: []string{"245bd515-7b95-496e-acac-344881833263"},
			},
			Enforcements{
				Hidden:         []string{"4018073"},
				HiddenUpdateID: []string{"8870bdb3-95f9-43d9-9ba4-1f0e7cf13db2"},
				Unhide:         []string{"67891011"},
				UnhideUpdateID: []string{"245bd515-7b95-496e-acac-344881833263"},
			},
		},
		{
			"hidden wins over unhide",
			Enforcements{
				Hidden: []string{"4018073"},
				Unhide: []string{"4018073", "67891011"},
			},
			Enforcements{
				Hidden:    []string{"4018073"},
				Unhide:    []string{"67891011"},
				Conflicts: []string{"4018073"},
			},
		},
		{
			"kb prefix is normalized",
			Enforcements{
				Hidden: []string{"KB4018073"},
				Unhide: []string{"4018073"},
			},
			Enforcements{
				Hidden:    []string{"KB4018073"},
				Conflicts: []string{"4018073"},
			},
		},
		{
			"hidden wins over unhide update id",
			Enforcements{
				HiddenUpdateID: []string{"8870BDB3-95F9-43D9-9BA4-1F0E7CF13DB2"},
				UnhideUpdateID: []string{"8870bdb3-95f9-43d9-9ba4-1f0e7cf13db2"},
			},
			Enforcements{
				HiddenUpdateID: []string{"8870BDB3-95F9-43D9-9BA4-1F0E7CF13DB2"},
				Conflicts:      []string{"8870bdb3-95f9-43d9-9ba4-1f0e7cf13db2"},
			},
		},
		{
			"unhide by update id is unaffected by a hidden kb",
			Enforcements{
				Hidden:         []string{"4018073"},
				UnhideUpdateID: []string{"8870bdb3-95f9-43d9-9ba4-1f0e7cf13db2"},
			},
			Enforcements{
				Hidden:         []string{"4018073"},
				UnhideUpdateID: []string{"8870bdb3-95f9-43d9-9ba4-1f0e7cf13db2"},
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.desc, func(t *testing.T) {
			tt.in.reconcile()
			if diff := cmp.Diff(tt.want, tt.in, cmpopts.EquateEmpty()); diff != "" {
				t.Errorf("reconcile(%s) returned unexpected diff (-want +got):\n%s", tt.desc, diff)
			}
		})
	}
}

func setupTestDir(t *testing.T, files map[string]string) string {
	t.Helper()
	testDir := filepath.Join(t.TempDir(), "Cabbie")

	origDir := enforceDir
	enforceDir = testDir
	origSIDs := trustedSIDs
	trustedSIDs = func() []*windows.SID { return testTrustedSIDs(t) }
	clearLoadedHashes()
	t.Cleanup(func() {
		windows.SetNamedSecurityInfo(testDir, windows.SE_FILE_OBJECT, windows.DACL_SECURITY_INFORMATION|windows.UNPROTECTED_DACL_SECURITY_INFORMATION, nil, nil, nil, nil)
		enforceDir = origDir
		trustedSIDs = origSIDs
		clearLoadedHashes()
	})

	if err := os.MkdirAll(enforceDir, 0755); err != nil {
		t.Fatalf("MkdirAll failed: %v", err)
	}
	sddl := testAdminSDDL(t, enforceDir)
	setProtectedDACL(t, enforceDir, sddl)

	for fName, content := range files {
		p := filepath.Join(enforceDir, fName)
		if err := os.WriteFile(p, []byte(content), 0644); err != nil {
			t.Fatalf("WriteFile failed: %v", err)
		}
		setProtectedDACL(t, p, sddl)
	}
	return sddl
}

func TestEnforcements(t *testing.T) {
	tests := []struct {
		name    string
		fixture string
		content string
		file    string
		wantErr error
		want    Enforcements
	}{
		{"required", "required.json", "", "required.json", nil, Enforcements{Required: []string{"4018073", "67891011"}}},
		{"hidden", "hidden.json", "", "hidden.json", nil, Enforcements{Hidden: []string{"4018073", "67891011"}}},
		{
			"unhide", "unhide.json", "", "unhide.json", nil,
			Enforcements{
				Unhide:         []string{"4018073", "67891011"},
				UnhideUpdateID: []string{"8870bdb3-95f9-43d9-9ba4-1f0e7cf13db2", "245bd515-7b95-496e-acac-344881833263"},
			},
		},
		{
			"excluded-drivers", "excluded-drivers.json", "", "excluded-drivers.json", nil,
			Enforcements{ExcludedDrivers: []DriverExclude{
				{DriverClass: "UnitTest"},
				{DriverDateVer: "1999-12-31"},
				{DriverClass: "OtherSnacks", DriverDateVer: "1888-12-31"},
			}},
		},
		{"invalid json", "invalid.json", "", "invalid.json", errParsing, Enforcements{}},
		{"missing file", "missing.json", "", "missing.json", errInvalidFile, Enforcements{}},
		{"wrong filetype", "", "{}", "wrong-filetype.txt", errFileType, Enforcements{}},
		{"empty json", "", "", "empty.json", nil, Enforcements{}},
		{"uppercase json", "required.json", "", "UPPER.JSON", nil, Enforcements{Required: []string{"4018073", "67891011"}}},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			files := map[string]string{}
			if tc.fixture != "missing.json" {
				content := tc.content
				if tc.fixture != "" {
					b, err := os.ReadFile(filepath.Join(testData, tc.fixture))
					if err != nil {
						t.Fatalf("ReadFile(%s) failed: %v", tc.fixture, err)
					}
					content = string(b)
				}
				files[tc.file] = content
			}
			setupTestDir(t, files)

			hDir, err := openSecureDir(enforceDir, false, trustedSIDs())
			if err != nil {
				t.Fatalf("openSecureDir failed: %v", err)
			}
			defer windows.CloseHandle(hDir)

			got, err := enforcementsFromDir(hDir, tc.file, filepath.Join(enforceDir, tc.file), trustedSIDs())
			if tc.wantErr != nil {
				if !errors.Is(err, tc.wantErr) {
					t.Errorf("enforcementsFromDir() error = %v, want %v", err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Errorf("enforcementsFromDir() unexpected error: %v", err)
			}
			if diff := cmp.Diff(tc.want, got, cmpopts.EquateEmpty()); diff != "" {
				t.Errorf("enforcementsFromDir() mismatch (-want +got):\n%s", diff)
			}
		})
	}

	t.Run("Get_returns_partial_valid_policies_and_error_on_insecure_file", func(t *testing.T) {
		sddl := setupTestDir(t, map[string]string{
			"1.json": `{"required":["KB1"]}`,
			"2.json": `{"required":["KB2"]}`,
		})
		insecurePath := filepath.Join(enforceDir, "insecure.json")
		if err := os.WriteFile(insecurePath, []byte(`{"required":["KB3"]}`), 0644); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			windows.SetNamedSecurityInfo(insecurePath, windows.SE_FILE_OBJECT, windows.DACL_SECURITY_INFORMATION|windows.UNPROTECTED_DACL_SECURITY_INFORMATION, nil, nil, nil, nil)
		})
		setProtectedDACL(t, insecurePath, sddl+"(A;OICI;WD;;;BU)")

		got, err := Get()
		if !errors.Is(err, errInsecureFile) {
			t.Fatalf("Get() error = %v, want errInsecureFile", err)
		}
		want := Enforcements{Required: []string{"KB1", "KB2"}}
		if diff := cmp.Diff(want, got, cmpopts.EquateEmpty()); diff != "" {
			t.Errorf("Get() mismatch (-want +got):\n%s", diff)
		}
	})

	t.Run("Get rejects insecure dir", func(t *testing.T) {
		setupTestDir(t, map[string]string{"1.json": `{"required":["KB1"]}`})
		guestSID, err := windows.CreateWellKnownSid(windows.WinBuiltinGuestsSid)
		if err != nil {
			t.Fatal(err)
		}
		trustedSIDs = func() []*windows.SID { return []*windows.SID{guestSID} }

		got, err := Get()
		if !errors.Is(err, errInsecureDir) {
			t.Errorf("Get() error = %v, want errInsecureDir", err)
		}
		if len(got.Required) != 0 {
			t.Errorf("Get() Required = %v, want empty", got.Required)
		}
	})

	t.Run("0-byte truncation resets hash without error", func(t *testing.T) {
		setupTestDir(t, map[string]string{"trunc.json": `{"required":["KB1"]}`})
		got, err := Get()
		if err != nil || len(got.Required) != 1 || got.Required[0] != "KB1" {
			t.Fatalf("Get() initial = (%v, %v), want Required=[KB1]", got, err)
		}
		if err := os.WriteFile(filepath.Join(enforceDir, "trunc.json"), nil, 0644); err != nil {
			t.Fatal(err)
		}
		got2, err := Get()
		if err != nil {
			t.Fatalf("Get() after truncate error = %v, want nil", err)
		}
		if len(got2.Required) != 0 {
			t.Errorf("Get() after truncate = %v, want empty", got2)
		}
		loadedHashesMu.Lock()
		n := len(loadedHashes)
		loadedHashesMu.Unlock()
		if n != 0 {
			t.Errorf("loadedHashes count = %d, want 0", n)
		}
	})
}

func TestGetOplockDoesNotBlock(t *testing.T) {
	setupTestDir(t, map[string]string{"valid.json": `{"required":["123"]}`})

	path16, err := windows.UTF16PtrFromString(filepath.Join(enforceDir, "valid.json"))
	if err != nil {
		t.Fatal(err)
	}
	hLock, err := windows.CreateFile(
		path16,
		windows.FILE_READ_ATTRIBUTES|windows.GENERIC_READ,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE,
		nil,
		windows.OPEN_EXISTING,
		windows.FILE_FLAG_OVERLAPPED,
		0,
	)
	if err != nil {
		t.Fatalf("CreateFile lock failed: %v", err)
	}

	ol := new(windows.Overlapped)
	ev, err := windows.CreateEvent(nil, 1, 0, nil)
	if err != nil {
		windows.CloseHandle(hLock)
		t.Fatalf("CreateEvent failed: %v", err)
	}
	ol.HEvent = ev
	t.Cleanup(func() {
		windows.CloseHandle(ev)
		runtime.KeepAlive(ol)
	})
	t.Cleanup(func() {
		windows.CloseHandle(hLock)
	})

	var ret uint32
	err = windows.DeviceIoControl(hLock, 0x00090008, nil, 0, nil, 0, &ret, ol)
	if err != nil && err != windows.ERROR_IO_PENDING {
		t.Fatalf("DeviceIoControl FSCTL_REQUEST_BATCH_OPLOCK failed: %v", err)
	}

	done := make(chan error, 1)
	go func() {
		_, err := Get()
		done <- err
	}()

	select {
	case <-time.After(3 * time.Second):
		t.Fatal("Get() hung on oplock")
	case err := <-done:
		if !errors.Is(err, windows.STATUS_OPLOCK_BREAK_IN_PROGRESS) {
			t.Errorf("Get() oplock error = %v, want STATUS_OPLOCK_BREAK_IN_PROGRESS", err)
		}
	}
}

func TestWatcherRejectsInsecure(t *testing.T) {
	origDir := enforceDir
	enforceDir = filepath.Join(t.TempDir(), "InsecureDir")
	if err := os.Mkdir(enforceDir, 0755); err != nil {
		t.Fatal(err)
	}
	guestSID, err := windows.CreateWellKnownSid(windows.WinBuiltinGuestsSid)
	if err != nil {
		t.Fatal(err)
	}
	origSIDs := trustedSIDs
	trustedSIDs = func() []*windows.SID { return []*windows.SID{guestSID} }
	t.Cleanup(func() {
		enforceDir = origDir
		trustedSIDs = origSIDs
	})

	if err := Watcher(make(chan string)); !errors.Is(err, errInsecureDir) {
		t.Errorf("Watcher() error = %v, want errInsecureDir", err)
	}
}

func TestWatchContextDeliversJSONOnly(t *testing.T) {
	sddl := setupTestDir(t, nil)

	ch := make(chan string, 4)
	ready := make(chan struct{})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	errCh := make(chan error, 1)
	go func() {
		errCh <- watchContext(ctx, ch, ready)
	}()
	<-ready

	pTmp := filepath.Join(enforceDir, "enforcement.json.tmp")
	if err := os.WriteFile(pTmp, []byte("{}"), 0644); err != nil {
		t.Fatal(err)
	}
	setProtectedDACL(t, pTmp, sddl)

	select {
	case f := <-ch:
		t.Fatalf("watchContext delivered non-json file %q", f)
	case <-time.After(300 * time.Millisecond):
	}

	pJSON := filepath.Join(enforceDir, "enforcement.json")
	if err := os.WriteFile(pJSON, []byte("{}"), 0644); err != nil {
		t.Fatal(err)
	}
	setProtectedDACL(t, pJSON, sddl)

	select {
	case f := <-ch:
		if filepath.Base(f) != "enforcement.json" {
			t.Errorf("watchContext delivered %q, want enforcement.json", f)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("watchContext did not deliver enforcement.json")
	}

	// Drain any extra write/attribute events from initial creation before ReplaceFileW.
	for len(ch) > 0 {
		<-ch
	}
	if err := replaceFileW(pJSON, pTmp); err != nil {
		t.Fatalf("replaceFileW failed: %v", err)
	}
	select {
	case f := <-ch:
		if filepath.Base(f) != "enforcement.json" {
			t.Errorf("watchContext after ReplaceFileW delivered %q, want enforcement.json", f)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("watchContext did not deliver enforcement.json after ReplaceFileW")
	}

	cancel()
	if err := <-errCh; !errors.Is(err, context.Canceled) {
		t.Errorf("watchContext error = %v, want context.Canceled", err)
	}
}
