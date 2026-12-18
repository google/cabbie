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

//go:build windows

package enforcement

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"

	"golang.org/x/sys/windows"
)

func testAdminSDDL(t *testing.T, dir string) string {
	t.Helper()
	tu, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		t.Fatalf("GetTokenUser failed: %v", err)
	}
	sdDir, err := windows.GetNamedSecurityInfo(dir, windows.SE_FILE_OBJECT, windows.OWNER_SECURITY_INFORMATION)
	if err != nil {
		t.Fatalf("GetNamedSecurityInfo failed: %v", err)
	}
	dirOwner, _, err := sdDir.Owner()
	if err != nil {
		t.Fatalf("Owner() failed: %v", err)
	}
	dirOwnerCopy, err := dirOwner.Copy()
	runtime.KeepAlive(sdDir)
	if err != nil {
		t.Fatalf("Copy() failed: %v", err)
	}

	sddl := fmt.Sprintf("D:P(A;OICI;FA;;;BA)(A;OICI;FA;;;SY)(A;OICI;FA;;;%s)", tu.User.Sid.String())
	if !tu.User.Sid.Equals(dirOwnerCopy) {
		sddl += fmt.Sprintf("(A;OICI;FA;;;%s)", dirOwnerCopy.String())
	}
	return sddl + "(A;OICI;FRFX;;;BU)"
}

func setDACL(t *testing.T, path, sddl string, protected bool) {
	t.Helper()
	sd, err := windows.SecurityDescriptorFromString(sddl)
	if err != nil {
		t.Fatalf("SecurityDescriptorFromString(%q) failed: %v", sddl, err)
	}
	dacl, _, err := sd.DACL()
	if err != nil {
		runtime.KeepAlive(sd)
		t.Fatalf("DACL() failed: %v", err)
	}
	secInfo := windows.SECURITY_INFORMATION(windows.DACL_SECURITY_INFORMATION)
	if protected {
		secInfo |= windows.PROTECTED_DACL_SECURITY_INFORMATION
	} else {
		secInfo |= windows.UNPROTECTED_DACL_SECURITY_INFORMATION
	}
	err = windows.SetNamedSecurityInfo(path, windows.SE_FILE_OBJECT, secInfo, nil, nil, dacl, nil)
	runtime.KeepAlive(sd)
	if err != nil {
		t.Fatalf("SetNamedSecurityInfo(%q) failed: %v", path, err)
	}
}

func setProtectedDACL(t *testing.T, path, sddl string) {
	t.Helper()
	setDACL(t, path, sddl, true)
}

func testTrustedSIDs(t *testing.T) []*windows.SID {
	t.Helper()
	trusted := defaultTrustedSIDs()
	tu, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		t.Fatalf("GetTokenUser failed: %v", err)
	}
	trusted = append(trusted, tu.User.Sid)

	sdDir, err := windows.GetNamedSecurityInfo(t.TempDir(), windows.SE_FILE_OBJECT, windows.OWNER_SECURITY_INFORMATION)
	if err != nil {
		t.Fatalf("GetNamedSecurityInfo failed: %v", err)
	}
	dirOwner, _, err := sdDir.Owner()
	if err != nil {
		t.Fatalf("Owner() failed: %v", err)
	}
	dirOwnerCopy, err := dirOwner.Copy()
	runtime.KeepAlive(sdDir)
	if err != nil {
		t.Fatalf("Copy() failed: %v", err)
	}
	return append(trusted, dirOwnerCopy)
}

func TestVerifySecurityDescriptor(t *testing.T) {
	trusted := testTrustedSIDs(t)

	tests := []struct {
		name             string
		sddl             string
		requireProtected bool
		wantErr          bool
	}{
		{name: "Protected_admin_only_ACL_with_Users_read_execute", sddl: "O:SYG:SYD:P(A;OICI;FA;;;BA)(A;OICI;FA;;;SY)(A;OICI;FRFX;;;BU)", requireProtected: true, wantErr: false},
		{name: "Inherited_file_DACL_from_protected_directory", sddl: "O:SYG:SYD:AI(A;ID;FA;;;BA)(A;ID;FA;;;SY)(A;ID;0x1200a9;;;BU)", requireProtected: false, wantErr: false},
		{name: "Untrusted_owner", sddl: "O:BUG:SYD:P(A;OICI;FA;;;BA)(A;OICI;FA;;;SY)(A;OICI;FRFX;;;BU)", requireProtected: true, wantErr: true},
		{name: "NULL_DACL", sddl: "O:BAG:BAD:NO_ACCESS_CONTROL", requireProtected: false, wantErr: true},
		{name: "Empty_DACL", sddl: "O:SYG:SYD:P", requireProtected: true, wantErr: true},
		{name: "Inherit_only_trusted_ACE_with_no_effective_read", sddl: "O:SYG:SYD:P(A;OICIIO;FA;;;SY)", requireProtected: true, wantErr: true},
		{name: "Unprotected_DACL_when_requireProtected=true", sddl: "O:BAG:BAD:(A;OICI;FA;;;BA)", requireProtected: true, wantErr: true},
		{name: "BUILTIN\\Users_write_data", sddl: "O:SYG:SYD:P(A;OICI;FA;;;BA)(A;OICI;FA;;;SY)(A;OICI;0x2;;;BU)", requireProtected: true, wantErr: true},
		{name: "BUILTIN\\Users_delete_child", sddl: "O:SYG:SYD:P(A;OICI;FA;;;BA)(A;OICI;FA;;;SY)(A;OICI;0x40;;;BU)", requireProtected: true, wantErr: true},
		{name: "BUILTIN\\Users_write_DAC", sddl: "O:SYG:SYD:P(A;OICI;FA;;;BA)(A;OICI;FA;;;SY)(A;OICI;WD;;;BU)", requireProtected: true, wantErr: true},
		{name: "CREATOR_OWNER_FA", sddl: "O:SYG:SYD:P(A;OICI;FA;;;BA)(A;OICI;FA;;;SY)(A;OICI;FA;;;CO)", requireProtected: true, wantErr: true},
		{name: "Object_ACE", sddl: "O:SYG:SYD:P(OA;;FA;00000000-0000-0000-0000-000000000000;;BA)", requireProtected: true, wantErr: true},
		{name: "Callback_ACE", sddl: "O:SYG:SYD:P(XA;;FA;;;BA;(Member_of {SID(BA)}))", requireProtected: true, wantErr: true},
		{name: "ACCESS_DENIED_ACE_ignored", sddl: "O:SYG:SYD:P(D;;WD;;;BU)(A;OICI;FA;;;BA)(A;OICI;FA;;;SY)(A;OICI;FRFX;;;BU)", requireProtected: true, wantErr: false},
		{name: "Untrusted_inherit_only_write_ACE", sddl: "O:SYG:SYD:P(A;OICI;FA;;;BA)(A;OICI;FA;;;SY)(A;OICIIO;0x2;;;BU)", requireProtected: true, wantErr: true},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			sd, err := windows.SecurityDescriptorFromString(tc.sddl)
			if err != nil {
				t.Fatalf("SecurityDescriptorFromString failed: %v", err)
			}
			err = verifySecurityDescriptor(sd, trusted, tc.requireProtected)
			if (err != nil) != tc.wantErr {
				t.Errorf("verifySecurityDescriptor() error = %v, wantErr %v", err, tc.wantErr)
			}
		})
	}
}

func TestOpenSecureDir(t *testing.T) {
	d := t.TempDir()
	trusted := testTrustedSIDs(t)
	guestSID, err := windows.CreateWellKnownSid(windows.WinBuiltinGuestsSid)
	if err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		name            string
		createIfMissing bool
		populate        bool
		wantErr         error
	}{
		{"empty unprotected dir tightened when createIfMissing=true", true, false, nil},
		{"populated unprotected dir tightened when createIfMissing=true", true, true, nil},
		{"unprotected dir fails closed when createIfMissing=false", false, false, errInsecureDir},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := filepath.Join(d, tc.name)
			if err := os.Mkdir(dir, 0755); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				windows.SetNamedSecurityInfo(dir, windows.SE_FILE_OBJECT, windows.DACL_SECURITY_INFORMATION|windows.UNPROTECTED_DACL_SECURITY_INFORMATION, nil, nil, nil, nil)
				if tc.populate {
					windows.SetNamedSecurityInfo(filepath.Join(dir, "existing.json"), windows.SE_FILE_OBJECT, windows.DACL_SECURITY_INFORMATION|windows.UNPROTECTED_DACL_SECURITY_INFORMATION, nil, nil, nil, nil)
				}
			})
			if tc.populate {
				setDACL(t, dir, strings.Replace(testAdminSDDL(t, dir), "D:P", "D:", 1), false)
				if err := os.WriteFile(filepath.Join(dir, "existing.json"), []byte("{}"), 0644); err != nil {
					t.Fatal(err)
				}
			}

			path16, err := windows.UTF16PtrFromString(dir)
			if err != nil {
				t.Fatal(err)
			}
			hOld, err := openDirHandle(path16, windows.READ_CONTROL|windows.FILE_READ_ATTRIBUTES)
			if err != nil {
				t.Fatal(err)
			}
			defer windows.CloseHandle(hOld)

			hNew, err := openSecureDir(dir, tc.createIfMissing, trusted)
			if tc.wantErr != nil {
				if !errors.Is(err, tc.wantErr) {
					t.Fatalf("openSecureDir() error = %v, want %v", err, tc.wantErr)
				}
				if hNew != 0 && hNew != windows.InvalidHandle {
					windows.CloseHandle(hNew)
				}
				if err := verifyHandleSecurity(hOld, trusted, true); err == nil {
					t.Error("expected unprotected dir DACL to remain unmutated when createIfMissing=false")
				}
				return
			}
			if err != nil {
				t.Fatalf("openSecureDir() failed: %v", err)
			}
			defer windows.CloseHandle(hNew)

			if err := verifyHandleSecurity(hNew, trusted, true); err != nil {
				t.Errorf("verifyHandleSecurity failed: %v", err)
			}
			if tc.populate {
				if _, err := secureReadFileInDir(hNew, "existing.json", trusted); err != nil {
					t.Errorf("secureReadFileInDir(existing.json) after tightening failed: %v", err)
				}
				if _, err := secureReadFileInDir(hNew, "existing.json", []*windows.SID{guestSID}); !errors.Is(err, errInsecureFile) {
					t.Errorf("secureReadFileInDir(existing.json, guestSID) error = %v, want errInsecureFile", err)
				}
			}
		})
	}

	t.Run("tightening_does_not_launder_pre_existing_insecure_children", func(t *testing.T) {
		dir := filepath.Join(d, "non_laundering")
		if err := os.Mkdir(dir, 0755); err != nil {
			t.Fatal(err)
		}
		tamperedPath := filepath.Join(dir, "tampered.json")
		t.Cleanup(func() {
			windows.SetNamedSecurityInfo(dir, windows.SE_FILE_OBJECT, windows.DACL_SECURITY_INFORMATION|windows.UNPROTECTED_DACL_SECURITY_INFORMATION, nil, nil, nil, nil)
			windows.SetNamedSecurityInfo(tamperedPath, windows.SE_FILE_OBJECT, windows.DACL_SECURITY_INFORMATION|windows.UNPROTECTED_DACL_SECURITY_INFORMATION, nil, nil, nil, nil)
		})

		unprotectedInsecureSDDL := strings.Replace(testAdminSDDL(t, dir), "D:P", "D:", 1) + "(A;OICI;0x2;;;BU)"
		setDACL(t, dir, unprotectedInsecureSDDL, false)
		if err := os.WriteFile(tamperedPath, []byte("{}"), 0644); err != nil {
			t.Fatal(err)
		}

		hNew, err := openSecureDir(dir, true, trusted)
		if err != nil {
			t.Fatalf("openSecureDir() failed: %v", err)
		}
		defer windows.CloseHandle(hNew)

		if _, err := secureReadFileInDir(hNew, "tampered.json", trusted); !errors.Is(err, errInsecureFile) || !strings.Contains(err.Error(), "dangerous access") {
			t.Errorf("secureReadFileInDir(tampered.json) error = %v, want errInsecureFile containing \"dangerous access\"", err)
		}
	})

	t.Run("concurrent tightening serialized", func(t *testing.T) {
		dir := filepath.Join(d, "concurrent")
		if err := os.Mkdir(dir, 0755); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			windows.SetNamedSecurityInfo(dir, windows.SE_FILE_OBJECT, windows.DACL_SECURITY_INFORMATION|windows.UNPROTECTED_DACL_SECURITY_INFORMATION, nil, nil, nil, nil)
		})
		var wg sync.WaitGroup
		for i := 0; i < 8; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				h, err := openSecureDir(dir, true, trusted)
				if err != nil {
					t.Errorf("concurrent openSecureDir failed: %v", err)
				}
				if h != 0 && h != windows.InvalidHandle {
					windows.CloseHandle(h)
				}
			}()
		}
		wg.Wait()
	})

	dirPath := filepath.Join(d, "Cabbie")
	if h, err := openSecureDir(dirPath, false, trusted); !errors.Is(err, os.ErrNotExist) {
		if h != 0 && h != windows.InvalidHandle {
			windows.CloseHandle(h)
		}
		t.Errorf("openSecureDir(missing, false) error = %v, want ErrNotExist", err)
	}
	h, err := openSecureDir(dirPath, true, trusted)
	if err != nil {
		t.Fatalf("openSecureDir(missing, true) failed: %v", err)
	}
	t.Cleanup(func() {
		windows.SetNamedSecurityInfo(dirPath, windows.SE_FILE_OBJECT, windows.DACL_SECURITY_INFORMATION|windows.UNPROTECTED_DACL_SECURITY_INFORMATION, nil, nil, nil, nil)
	})
	if err := verifyHandleSecurity(h, trusted, true); err != nil {
		t.Errorf("created dir security invalid: %v", err)
	}
	windows.CloseHandle(h)
	if h2, err := openSecureDir(dirPath, true, trusted); err != nil {
		t.Errorf("openSecureDir idempotency failed: %v", err)
	} else {
		windows.CloseHandle(h2)
	}

	untrustedDir := filepath.Join(d, "Untrusted")
	if err := os.Mkdir(untrustedDir, 0755); err != nil {
		t.Fatal(err)
	}
	for _, createIfMissing := range []bool{false, true} {
		if h, err := openSecureDir(untrustedDir, createIfMissing, []*windows.SID{guestSID}); !errors.Is(err, errInsecureDir) {
			if h != 0 && h != windows.InvalidHandle {
				windows.CloseHandle(h)
			}
			t.Errorf("openSecureDir(untrusted, createIfMissing=%v) error = %v, want errInsecureDir", createIfMissing, err)
		}
	}
	untrusted16, err := windows.UTF16PtrFromString(untrustedDir)
	if err != nil {
		t.Fatal(err)
	}
	hUntrusted, err := openDirHandle(untrusted16, windows.READ_CONTROL|windows.FILE_READ_ATTRIBUTES)
	if err != nil {
		t.Fatal(err)
	}
	defer windows.CloseHandle(hUntrusted)
	if err := verifyHandleSecurity(hUntrusted, trusted, true); err == nil {
		t.Error("expected untrustedDir DACL to remain unmutated when createIfMissing=true")
	}

	protectedInsecureDir := filepath.Join(d, "ProtectedInsecure")
	if err := os.Mkdir(protectedInsecureDir, 0755); err != nil {
		t.Fatal(err)
	}
	setProtectedDACL(t, protectedInsecureDir, testAdminSDDL(t, protectedInsecureDir)+"(A;OICI;0x2;;;BU)")
	if h, err := openSecureDir(protectedInsecureDir, true, trusted); !errors.Is(err, errInsecureDir) {
		if h != 0 && h != windows.InvalidHandle {
			windows.CloseHandle(h)
		}
		t.Errorf("openSecureDir(protectedInsecure, true) error = %v, want errInsecureDir", err)
	}

	targetDir := filepath.Join(d, "Target")
	if err := os.Mkdir(targetDir, 0755); err != nil {
		t.Fatal(err)
	}
	junctionDir := filepath.Join(d, "Junction")
	if err := exec.Command("cmd", "/c", "mklink", "/J", junctionDir, targetDir).Run(); err != nil {
		t.Fatalf("mklink failed: %v", err)
	}
	if h, err := openSecureDir(junctionDir, false, trusted); !errors.Is(err, errInsecureDir) {
		if h != 0 && h != windows.InvalidHandle {
			windows.CloseHandle(h)
		}
		t.Errorf("openSecureDir(junction) error = %v, want errInsecureDir", err)
	}

	t.Run("invalid_paths", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			dir  string
		}{
			{name: "empty", dir: ""},
			{name: "relative", dir: `relative\Cabbie`},
			{name: "drive_relative", dir: "C:Cabbie"},
			{name: "volume_root", dir: `C:\`},
			{name: "clean_to_root", dir: `C:\foo\..`},
			{name: "rooted_no_drive", dir: `\ProgramData\Cabbie`},
			{name: "non_letter_drive", dir: `1:\Cabbie`},
			{name: "unc_path", dir: `\\server\share\Cabbie`},
			{name: "extended_device_path", dir: `\\?\C:\ProgramData\Cabbie`},
			{name: "local_device_path", dir: `\\.\C:\ProgramData\Cabbie`},
			{name: "nt_device_path", dir: `\??\C:\ProgramData\Cabbie`},
		} {
			t.Run(tc.name, func(t *testing.T) {
				h, err := openSecureDir(tc.dir, false, trusted)
				if h != 0 && h != windows.InvalidHandle {
					windows.CloseHandle(h)
				}
				if err == nil || !strings.Contains(err.Error(), "invalid drive-absolute directory path") {
					t.Errorf("openSecureDir(%q) error = %v, want containing %q", tc.dir, err, "invalid drive-absolute directory path")
				}
			})
		}
	})
}

func TestSecureReadFile(t *testing.T) {
	d := t.TempDir()
	trusted := testTrustedSIDs(t)
	sddl := testAdminSDDL(t, d)
	setProtectedDACL(t, d, sddl)

	hDir, err := openSecureDir(d, false, trusted)
	if err != nil {
		t.Fatalf("openSecureDir failed: %v", err)
	}
	defer windows.CloseHandle(hDir)

	validPath := filepath.Join(d, "valid.json")
	if err := os.WriteFile(validPath, []byte("{}"), 0644); err != nil {
		t.Fatal(err)
	}
	setProtectedDACL(t, validPath, sddl)

	insecurePath := filepath.Join(d, "insecure.json")
	if err := os.WriteFile(insecurePath, []byte("{}"), 0644); err != nil {
		t.Fatal(err)
	}
	setProtectedDACL(t, insecurePath, sddl+"(A;OICI;0x2;;;BU)")

	hardlinkSrc := filepath.Join(d, "hardlinkSrc.json")
	if err := os.WriteFile(hardlinkSrc, []byte("{}"), 0644); err != nil {
		t.Fatal(err)
	}
	setProtectedDACL(t, hardlinkSrc, sddl)
	hardlinkDst := filepath.Join(d, "hardlink.json")
	if err := os.Link(hardlinkSrc, hardlinkDst); err != nil {
		t.Fatal(err)
	}

	if err := os.Mkdir(filepath.Join(d, "subdir"), 0755); err != nil {
		t.Fatal(err)
	}

	guestSID, err := windows.CreateWellKnownSid(windows.WinBuiltinGuestsSid)
	if err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		name     string
		handle   windows.Handle
		fileName string
		sids     []*windows.SID
		maxBytes uint32
		wantErr  error
		wantMsg  string
	}{
		{name: "valid", handle: hDir, fileName: "valid.json", sids: trusted, maxBytes: 1024},
		{name: "invalid_handle", handle: 0, fileName: "valid.json", sids: trusted, maxBytes: 1024, wantMsg: "invalid directory handle"},
		{name: "empty_filename", handle: hDir, fileName: "", sids: trusted, maxBytes: 1024, wantMsg: `invalid relative filename: ""`},
		{name: "dot_filename", handle: hDir, fileName: ".", sids: trusted, maxBytes: 1024, wantMsg: `invalid relative filename: "."`},
		{name: "dotdot_filename", handle: hDir, fileName: "..", sids: trusted, maxBytes: 1024, wantMsg: `invalid relative filename: ".."`},
		{name: "traversal_filename", handle: hDir, fileName: "../valid.json", sids: trusted, maxBytes: 1024, wantMsg: `invalid relative filename: "../valid.json"`},
		{name: "backslash_filename", handle: hDir, fileName: `sub\valid.json`, sids: trusted, maxBytes: 1024, wantMsg: `invalid relative filename: "sub\\valid.json"`},
		{name: "alternate_data_stream", handle: hDir, fileName: "valid.json:stream", sids: trusted, maxBytes: 1024, wantMsg: `invalid relative filename: "valid.json:stream"`},
		{name: "subdirectory", handle: hDir, fileName: "subdir", sids: trusted, maxBytes: 1024, wantMsg: "is a directory"},
		{name: "hard_link", handle: hDir, fileName: "hardlink.json", sids: trusted, maxBytes: 1024, wantErr: errInsecureFile},
		{name: "untrusted_owner", handle: hDir, fileName: "valid.json", sids: []*windows.SID{guestSID}, maxBytes: 1024, wantErr: errInsecureFile},
		{name: "insecure_DACL", handle: hDir, fileName: "insecure.json", sids: trusted, maxBytes: 1024, wantErr: errInsecureFile},
		{name: "missing", handle: hDir, fileName: "missing.json", sids: trusted, maxBytes: 1024, wantErr: windows.ERROR_FILE_NOT_FOUND},
		{name: "size_cap", handle: hDir, fileName: "valid.json", sids: trusted, maxBytes: 1, wantMsg: "file is too large"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			oldMax := maxEnforcementFileBytes
			maxEnforcementFileBytes = tc.maxBytes
			t.Cleanup(func() { maxEnforcementFileBytes = oldMax })

			data, err := secureReadFileInDir(tc.handle, tc.fileName, tc.sids)
			switch {
			case tc.wantErr != nil:
				if !errors.Is(err, tc.wantErr) {
					t.Errorf("secureReadFileInDir() error = %v, want %v", err, tc.wantErr)
				}
			case tc.wantMsg != "":
				if err == nil || err.Error() != tc.wantMsg {
					t.Errorf("secureReadFileInDir() error = %v, want %q", err, tc.wantMsg)
				}
			case err != nil:
				t.Errorf("secureReadFileInDir() unexpected error = %v", err)
			default:
				if string(data) != "{}" {
					t.Errorf("secureReadFileInDir() data = %q, want %q", data, "{}")
				}
			}
		})
	}
}
