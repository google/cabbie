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
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"unsafe"

	"github.com/google/cabbie/cablib"
	"github.com/google/deck"
	"github.com/google/deck/backends/eventlog"
	"golang.org/x/sys/windows"
)

var openDirMu sync.Mutex

const (
	adminOnlySDDL   = "D:P(A;OICI;FA;;;BA)(A;OICI;FA;;;SY)(A;OICI;FRFX;;;BU)"
	fileDeleteChild = 0x00000040
)

var (
	errInsecureDir  = errors.New("enforcement directory is insecure")
	errInsecureFile = errors.New("enforcement file is insecure")

	maxEnforcementFileBytes uint32 = 10 * 1024 * 1024

	trustedSIDs = defaultTrustedSIDs

	defaultTrustedOnce sync.Once
	defaultTrusted     []*windows.SID
)

func defaultTrustedSIDs() []*windows.SID {
	defaultTrustedOnce.Do(func() {
		add := func(sid *windows.SID, err error, name string) {
			if err != nil {
				deck.ErrorfA("Failed to resolve %s SID: %v", name, err).With(eventlog.EventID(cablib.EvtErrEnforcement)).Go()
				return
			}
			defaultTrusted = append(defaultTrusted, sid)
		}
		sid, err := windows.CreateWellKnownSid(windows.WinLocalSystemSid)
		add(sid, err, "SYSTEM")
		sid, err = windows.CreateWellKnownSid(windows.WinBuiltinAdministratorsSid)
		add(sid, err, "Administrators")
		sid, err = windows.StringToSid("S-1-5-80-956008885-3418522649-1831038044-1853292631-2271478464")
		add(sid, err, "TrustedInstaller")
	})
	return append([]*windows.SID(nil), defaultTrusted...)
}

func checkDirHandle(h windows.Handle) (windows.ByHandleFileInformation, error) {
	var info windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(h, &info); err != nil {
		return info, fmt.Errorf("GetFileInformationByHandle failed: %w", err)
	}
	if info.FileAttributes&windows.FILE_ATTRIBUTE_DIRECTORY == 0 {
		return info, fmt.Errorf("%w: not a directory", errInsecureDir)
	}
	if info.FileAttributes&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0 {
		return info, fmt.Errorf("%w: is a reparse point", errInsecureDir)
	}
	return info, nil
}

func openDirHandle(path16 *uint16, access uint32) (windows.Handle, error) {
	return windows.CreateFile(
		path16,
		access,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE,
		nil,
		windows.OPEN_EXISTING,
		windows.FILE_FLAG_BACKUP_SEMANTICS|windows.FILE_FLAG_OPEN_REPARSE_POINT,
		0,
	)
}

func openSecureDir(dir string, createIfMissing bool, trusted []*windows.SID) (windows.Handle, error) {
	openDirMu.Lock()
	defer openDirMu.Unlock()

	dir = filepath.Clean(dir)
	// Lexical check only: require a non-root drive-absolute path (e.g. C:\X).
	if len(dir) < 4 || dir[1] != ':' || dir[2] != '\\' || !((dir[0] >= 'A' && dir[0] <= 'Z') || (dir[0] >= 'a' && dir[0] <= 'z')) {
		return 0, fmt.Errorf("invalid drive-absolute directory path: %q", dir)
	}

	path16, err := windows.UTF16PtrFromString(dir)
	if err != nil {
		return 0, err
	}

	h, err := openDirHandle(path16, windows.READ_CONTROL|windows.FILE_READ_ATTRIBUTES)
	if err != nil {
		if errors.Is(err, windows.ERROR_ACCESS_DENIED) {
			return 0, fmt.Errorf("%w: %w", errInsecureDir, err)
		}
		if !errors.Is(err, windows.ERROR_FILE_NOT_FOUND) && !errors.Is(err, windows.ERROR_PATH_NOT_FOUND) && !os.IsNotExist(err) {
			return 0, fmt.Errorf("failed to open directory: %w", err)
		}
		if !createIfMissing {
			return 0, os.ErrNotExist
		}
		sd, err := windows.SecurityDescriptorFromString(adminOnlySDDL)
		if err != nil {
			return 0, fmt.Errorf("failed to parse SDDL: %w", err)
		}
		sa := &windows.SecurityAttributes{
			Length:             uint32(unsafe.Sizeof(windows.SecurityAttributes{})),
			SecurityDescriptor: sd,
		}
		err = windows.CreateDirectory(path16, sa)
		runtime.KeepAlive(sd)
		if err != nil && !errors.Is(err, windows.ERROR_ALREADY_EXISTS) {
			return 0, fmt.Errorf("CreateDirectory failed: %w", err)
		}
		h, err = openDirHandle(path16, windows.READ_CONTROL|windows.FILE_READ_ATTRIBUTES)
		if err != nil {
			return 0, fmt.Errorf("failed to open directory after creation attempt: %w", err)
		}
	}

	info, err := checkDirHandle(h)
	if err != nil {
		windows.CloseHandle(h)
		return 0, err
	}

	sd, err := windows.GetSecurityInfo(h, windows.SE_FILE_OBJECT, windows.OWNER_SECURITY_INFORMATION|windows.DACL_SECURITY_INFORMATION)
	if err != nil {
		windows.CloseHandle(h)
		return 0, fmt.Errorf("GetSecurityInfo failed: %w", err)
	}
	owner, _, err := sd.Owner()
	if err != nil {
		runtime.KeepAlive(sd)
		windows.CloseHandle(h)
		return 0, fmt.Errorf("sd.Owner() failed: %w", err)
	}
	control, _, err := sd.Control()
	if err != nil {
		runtime.KeepAlive(sd)
		windows.CloseHandle(h)
		return 0, fmt.Errorf("sd.Control() failed: %w", err)
	}

	secErr := verifySecurityDescriptor(sd, trusted, true)
	canTighten := createIfMissing && control&windows.SE_DACL_PROTECTED == 0 && isTrustedSID(owner, trusted)
	runtime.KeepAlive(sd)
	if secErr == nil {
		return h, nil
	}
	if !canTighten {
		windows.CloseHandle(h)
		return 0, fmt.Errorf("%w: %v", errInsecureDir, secErr)
	}
	return tightenDirDACL(h, path16, dir, &info, trusted)
}

func tightenDirDACL(h windows.Handle, path16 *uint16, dir string, info *windows.ByHandleFileInformation, trusted []*windows.SID) (windows.Handle, error) {
	hWrite, err := openDirHandle(path16, windows.WRITE_DAC|windows.READ_CONTROL|windows.FILE_READ_ATTRIBUTES)
	if err != nil {
		windows.CloseHandle(h)
		return 0, fmt.Errorf("%w: failed to open directory for DACL tightening: %w", errInsecureDir, err)
	}
	infoWrite, err := checkDirHandle(hWrite)
	if err != nil {
		windows.CloseHandle(hWrite)
		windows.CloseHandle(h)
		return 0, fmt.Errorf("%w: directory changed during DACL tightening: %v", errInsecureDir, err)
	}
	if info.VolumeSerialNumber != infoWrite.VolumeSerialNumber || info.FileIndexHigh != infoWrite.FileIndexHigh || info.FileIndexLow != infoWrite.FileIndexLow {
		windows.CloseHandle(hWrite)
		windows.CloseHandle(h)
		return 0, fmt.Errorf("%w: directory identity changed during DACL tightening", errInsecureDir)
	}
	windows.CloseHandle(h)
	h = hWrite

	sdOwner, err := windows.GetSecurityInfo(h, windows.SE_FILE_OBJECT, windows.OWNER_SECURITY_INFORMATION)
	if err != nil {
		windows.CloseHandle(h)
		return 0, fmt.Errorf("%w: GetSecurityInfo failed: %w", errInsecureDir, err)
	}
	owner, _, err := sdOwner.Owner()
	if err != nil || !isTrustedSID(owner, trusted) {
		runtime.KeepAlive(sdOwner)
		windows.CloseHandle(h)
		return 0, fmt.Errorf("%w: directory owner is untrusted", errInsecureDir)
	}
	runtime.KeepAlive(sdOwner)

	newSD, err := windows.SecurityDescriptorFromString(adminOnlySDDL)
	if err != nil {
		windows.CloseHandle(h)
		return 0, fmt.Errorf("%w: SecurityDescriptorFromString failed: %w", errInsecureDir, err)
	}
	err = windows.SetKernelObjectSecurity(h, windows.DACL_SECURITY_INFORMATION|windows.PROTECTED_DACL_SECURITY_INFORMATION, newSD)
	runtime.KeepAlive(newSD)
	if err != nil {
		windows.CloseHandle(h)
		return 0, fmt.Errorf("%w: failed to tighten DACL on trusted directory: %w", errInsecureDir, err)
	}
	if err := verifyHandleSecurity(h, trusted, true); err != nil {
		windows.CloseHandle(h)
		return 0, fmt.Errorf("%w: directory remained insecure after DACL tightening: %w", errInsecureDir, err)
	}
	deck.WarningfA("Tightened directory %q DACL in-place", dir).With(eventlog.EventID(cablib.EvtErrEnforcement)).Go()
	return h, nil
}

func isTrustedSID(sid *windows.SID, trusted []*windows.SID) bool {
	if sid == nil {
		return false
	}
	for _, t := range trusted {
		if sid.Equals(t) {
			return true
		}
	}
	return false
}

func verifyHandleSecurity(h windows.Handle, trusted []*windows.SID, requireProtected bool) error {
	sd, err := windows.GetSecurityInfo(h, windows.SE_FILE_OBJECT, windows.OWNER_SECURITY_INFORMATION|windows.DACL_SECURITY_INFORMATION)
	if err != nil {
		return err
	}
	return verifySecurityDescriptor(sd, trusted, requireProtected)
}

func verifySecurityDescriptor(sd *windows.SECURITY_DESCRIPTOR, trusted []*windows.SID, requireProtected bool) error {
	defer runtime.KeepAlive(sd)

	owner, _, err := sd.Owner()
	if err != nil {
		return fmt.Errorf("failed to extract owner: %w", err)
	}
	if !isTrustedSID(owner, trusted) {
		return errors.New("untrusted owner")
	}

	control, _, err := sd.Control()
	if err != nil {
		return fmt.Errorf("failed to get SD control: %w", err)
	}
	if control&windows.SE_DACL_PRESENT == 0 {
		return errors.New("NULL DACL")
	}
	if requireProtected && control&windows.SE_DACL_PROTECTED == 0 {
		return errors.New("unprotected DACL")
	}

	dacl, _, err := sd.DACL()
	if err != nil {
		return fmt.Errorf("failed to extract DACL: %w", err)
	}
	if dacl == nil {
		return errors.New("NULL DACL")
	}
	if dacl.AceCount == 0 {
		return errors.New("empty DACL")
	}

	const dangerousAccessMask = windows.FILE_WRITE_DATA | windows.FILE_APPEND_DATA |
		windows.FILE_WRITE_EA | windows.FILE_WRITE_ATTRIBUTES |
		windows.DELETE | windows.WRITE_DAC | windows.WRITE_OWNER |
		windows.GENERIC_WRITE | windows.GENERIC_ALL | windows.MAXIMUM_ALLOWED |
		fileDeleteChild | windows.ACCESS_SYSTEM_SECURITY

	hasTrustedRead := false
	for i := uint32(0); i < uint32(dacl.AceCount); i++ {
		var ace *windows.ACCESS_ALLOWED_ACE
		if err := windows.GetAce(dacl, i, &ace); err != nil {
			return err
		}
		switch ace.Header.AceType {
		case windows.ACCESS_ALLOWED_ACE_TYPE:
			sid := (*windows.SID)(unsafe.Pointer(&ace.SidStart))
			if !isTrustedSID(sid, trusted) {
				if ace.Mask&dangerousAccessMask != 0 {
					return errors.New("dangerous access granted to untrusted SID")
				}
			} else if ace.Header.AceFlags&windows.INHERIT_ONLY_ACE == 0 &&
				ace.Mask&(windows.FILE_READ_DATA|windows.GENERIC_READ|windows.GENERIC_ALL) != 0 {
				hasTrustedRead = true
			}
		case windows.ACCESS_DENIED_ACE_TYPE:
		default:
			return fmt.Errorf("unsupported ACE type %d", ace.Header.AceType)
		}
	}
	if !hasTrustedRead {
		return errors.New("DACL grants no effective read access to trusted principals")
	}
	return nil
}

func validateFileHandle(h windows.Handle, trusted []*windows.SID) error {
	fileType, err := windows.GetFileType(h)
	if err != nil {
		return fmt.Errorf("GetFileType failed: %w", err)
	}
	if fileType != windows.FILE_TYPE_DISK {
		return errors.New("not a regular file")
	}
	var info windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(h, &info); err != nil {
		return fmt.Errorf("GetFileInformationByHandle failed: %w", err)
	}
	if info.FileAttributes&windows.FILE_ATTRIBUTE_DIRECTORY != 0 {
		return errors.New("is a directory")
	}
	if info.FileAttributes&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0 {
		return errors.New("is a reparse point")
	}
	if info.NumberOfLinks > 1 {
		return fmt.Errorf("%w: file has multiple hard links", errInsecureFile)
	}
	if info.FileSizeHigh > 0 || info.FileSizeLow > maxEnforcementFileBytes {
		return errors.New("file is too large")
	}
	if err := verifyHandleSecurity(h, trusted, false); err != nil {
		return fmt.Errorf("%w: %v", errInsecureFile, err)
	}
	return nil
}

func secureReadFileInDir(dirHandle windows.Handle, fileName string, trusted []*windows.SID) ([]byte, error) {
	if dirHandle == 0 || dirHandle == windows.InvalidHandle {
		return nil, errors.New("invalid directory handle")
	}
	if fileName == "" || fileName == "." || fileName == ".." || filepath.Base(fileName) != fileName || strings.ContainsAny(fileName, `/\:`) {
		return nil, fmt.Errorf("invalid relative filename: %q", fileName)
	}

	objName, err := windows.NewNTUnicodeString(fileName)
	if err != nil {
		return nil, err
	}
	oa := &windows.OBJECT_ATTRIBUTES{
		Length:        uint32(unsafe.Sizeof(windows.OBJECT_ATTRIBUTES{})),
		RootDirectory: dirHandle,
		ObjectName:    objName,
		Attributes:    windows.OBJ_CASE_INSENSITIVE,
	}

	var h windows.Handle
	var iosb windows.IO_STATUS_BLOCK
	err = windows.NtCreateFile(
		&h,
		windows.FILE_GENERIC_READ|windows.READ_CONTROL|windows.FILE_READ_ATTRIBUTES,
		oa,
		&iosb,
		nil,
		0,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE,
		windows.FILE_OPEN,
		windows.FILE_NON_DIRECTORY_FILE|windows.FILE_SYNCHRONOUS_IO_NONALERT|windows.FILE_OPEN_REPARSE_POINT|windows.FILE_COMPLETE_IF_OPLOCKED,
		0,
		0,
	)
	runtime.KeepAlive(objName)
	runtime.KeepAlive(oa)

	if err != nil {
		if errors.Is(err, windows.STATUS_OPLOCK_BREAK_IN_PROGRESS) {
			if h != 0 && h != windows.InvalidHandle {
				windows.CloseHandle(h)
			}
			return nil, fmt.Errorf("enforcement file is oplocked: %w", windows.STATUS_OPLOCK_BREAK_IN_PROGRESS)
		}
		var ntErr windows.NTStatus
		if errors.As(err, &ntErr) {
			if errors.Is(ntErr, windows.STATUS_OBJECT_NAME_NOT_FOUND) || errors.Is(ntErr, windows.STATUS_OBJECT_PATH_NOT_FOUND) {
				return nil, windows.ERROR_FILE_NOT_FOUND
			}
			if errors.Is(ntErr, windows.STATUS_FILE_IS_A_DIRECTORY) {
				return nil, errors.New("is a directory")
			}
			return nil, fmt.Errorf("NtCreateFile failed: %w (NTSTATUS %v)", ntErr.Errno(), ntErr)
		}
		return nil, fmt.Errorf("NtCreateFile failed: %w", err)
	}
	if h == 0 || h == windows.InvalidHandle {
		return nil, errors.New("NtCreateFile returned invalid handle")
	}

	if err := validateFileHandle(h, trusted); err != nil {
		windows.CloseHandle(h)
		return nil, err
	}

	f := os.NewFile(uintptr(h), fileName)
	defer f.Close()

	data, err := io.ReadAll(io.LimitReader(f, int64(maxEnforcementFileBytes)+1))
	if err != nil {
		return nil, fmt.Errorf("read file failed: %w", err)
	}
	if len(data) > int(maxEnforcementFileBytes) {
		return nil, errors.New("file is too large")
	}
	return data, nil
}
