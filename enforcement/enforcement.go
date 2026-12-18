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

//go:build windows

// Package enforcement implements filesystem watching for configured required updates.
package enforcement

import (
	"bytes"
	"golang.org/x/net/context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/google/cabbie/cablib"
	"github.com/google/deck/backends/eventlog"
	"github.com/google/deck"
	"gopkg.in/fsnotify.v1"
	"golang.org/x/sys/windows"
)

var (
	errFileType    = errors.New("file is not json")
	errInvalidFile = errors.New("file path is invalid")
	errParsing     = errors.New("could not parse file content")

	enforceDir string

	loadedHashesMu sync.Mutex
	loadedHashes   = make(map[string][32]byte)
)

func init() {
	pd, err := windows.KnownFolderPath(windows.FOLDERID_ProgramData, windows.KF_FLAG_DEFAULT)
	if err != nil || pd == "" {
		if env := os.Getenv("ProgramData"); env != "" && filepath.IsAbs(env) {
			pd = env
		} else {
			pd = `C:\ProgramData`
		}
	}
	enforceDir = filepath.Join(pd, "Cabbie")
}

// Enforcements track any externally configured update enforcements.
type Enforcements struct {
	Required        []string        `json:"required"`
	ExcludedDrivers []DriverExclude `json:"excluded-drivers"`
	Hidden          []string        `json:"hidden"`
	HiddenUpdateID  []string        `json:"hidden-UpdateID"`
	Unhide          []string        `json:"unhide"`
	UnhideUpdateID  []string        `json:"unhide-UpdateID"`
	Conflicts       []string        `json:"-"`
}

// DriverExclude specifies criteria to exclude certain driver updates.
// A driver update is ignored by Cabbie if it matches all criteria.
type DriverExclude struct {
	DriverClass   string `json:"driver-class"`
	DriverDateVer string `json:"driver-date-version"`
}

func (e *Enforcements) merge(src Enforcements) {
	e.Required = append(e.Required, src.Required...)
	e.Hidden = append(e.Hidden, src.Hidden...)
	e.ExcludedDrivers = append(e.ExcludedDrivers, src.ExcludedDrivers...)
	e.HiddenUpdateID = append(e.HiddenUpdateID, src.HiddenUpdateID...)
	e.Unhide = append(e.Unhide, src.Unhide...)
	e.UnhideUpdateID = append(e.UnhideUpdateID, src.UnhideUpdateID...)
}

func clearLoadedHashes() {
	loadedHashesMu.Lock()
	clear(loadedHashes)
	loadedHashesMu.Unlock()
}

func deleteLoadedHash(key string) {
	loadedHashesMu.Lock()
	delete(loadedHashes, key)
	loadedHashesMu.Unlock()
}

func enforcementsFromDir(hDir windows.Handle, fileName, path string, trusted []*windows.SID) (Enforcements, error) {
	var e Enforcements
	if !strings.EqualFold(filepath.Ext(fileName), ".json") {
		return e, fmt.Errorf("%w: %q", errFileType, path)
	}

	data, err := secureReadFileInDir(hDir, fileName, trusted)
	if err != nil {
		if errors.Is(err, windows.ERROR_FILE_NOT_FOUND) || errors.Is(err, windows.ERROR_PATH_NOT_FOUND) || os.IsNotExist(err) {
			return e, fmt.Errorf("%w: %q", errInvalidFile, path)
		}
		return e, err
	}

	key := strings.ToLower(filepath.Clean(path))
	if len(bytes.TrimSpace(data)) == 0 {
		deleteLoadedHash(key)
		return e, nil
	}

	if err := json.Unmarshal(data, &e); err != nil {
		deleteLoadedHash(key)
		return e, fmt.Errorf("%w for %q: %v", errParsing, path, err)
	}

	sum := sha256.Sum256(data)
	loadedHashesMu.Lock()
	prev, ok := loadedHashes[key]
	if !ok || prev != sum {
		loadedHashes[key] = sum
		loadedHashesMu.Unlock()
		deck.InfofA("Loaded enforcement file %q (sha256=%x).", path, sum).With(eventlog.EventID(cablib.EvtEnforcementChange)).Go()
	} else {
		loadedHashesMu.Unlock()
	}
	return e, nil
}

// Get attempts to return all known external enforcements.
func Get() (Enforcements, error) {
	var ret Enforcements
	trusted := trustedSIDs()

	hDir, err := openSecureDir(enforceDir, false, trusted)
	if err != nil {
		clearLoadedHashes()
		if errors.Is(err, os.ErrNotExist) {
			return ret, nil
		}
		deck.ErrorfA("Enforcement directory is not secure: %v", err).With(eventlog.EventID(cablib.EvtErrEnforcement)).Go()
		return ret, fmt.Errorf("enforcement directory is not secure: %w", err)
	}
	defer windows.CloseHandle(hDir)

	files, err := os.ReadDir(enforceDir)
	if err != nil {
		return ret, err
	}

	activeFiles := make(map[string]bool)
	var fileErr error
	for _, f := range files {
		if f.Type().IsDir() {
			continue
		}
		p := filepath.Join(enforceDir, f.Name())
		key := strings.ToLower(filepath.Clean(p))

		e, err := enforcementsFromDir(hDir, f.Name(), p, trusted)
		if err != nil {
			if errors.Is(err, errFileType) {
				continue
			}
			deleteLoadedHash(key)
			deck.ErrorfA("Rejected enforcement file %q: %v", p, err).With(eventlog.EventID(cablib.EvtErrEnforcement)).Go()
			fileErr = errors.Join(fileErr, err)
			continue
		}
		activeFiles[key] = true
		ret.merge(e)
	}

	loadedHashesMu.Lock()
	for k := range loadedHashes {
		if !activeFiles[k] {
			delete(loadedHashes, k)
		}
	}
	loadedHashesMu.Unlock()

	ret.dedupe()
	ret.reconcile()
	return ret, fileErr
}

// go generics are super new. The following two funcs should be merged
// into one generic one after the dust has settled.

func uniqueStrings(list []string) []string {
	u := make([]string, 0)
	m := make(map[string]bool)
	for _, v := range list {
		if !m[v] {
			m[v] = true
			u = append(u, v)
		}
	}
	return u
}

func uniqueDriverExclude(list []DriverExclude) []DriverExclude {
	u := make([]DriverExclude, 0)
	m := make(map[DriverExclude]bool)
	for _, v := range list {
		if !m[v] {
			m[v] = true
			u = append(u, v)
		}
	}
	return u
}

func (e *Enforcements) dedupe() {
	e.Required = uniqueStrings(e.Required)
	e.Hidden = uniqueStrings(e.Hidden)
	e.HiddenUpdateID = uniqueStrings(e.HiddenUpdateID)
	e.Unhide = uniqueStrings(e.Unhide)
	e.UnhideUpdateID = uniqueStrings(e.UnhideUpdateID)
	e.ExcludedDrivers = uniqueDriverExclude(e.ExcludedDrivers)
}

func normalizeKB(kb string) string {
	return strings.ReplaceAll(strings.ToLower(kb), "kb", "")
}

// reconcile resolves entries that are requested to be both hidden and
// unhidden. If in both, hiding wins and we log it.
func (e *Enforcements) reconcile() {
	hidden := make(map[string]bool, len(e.Hidden))
	for _, kb := range e.Hidden {
		hidden[normalizeKB(kb)] = true
	}
	hiddenID := make(map[string]bool, len(e.HiddenUpdateID))
	for _, id := range e.HiddenUpdateID {
		hiddenID[strings.ToLower(id)] = true
	}

	unhide := make([]string, 0, len(e.Unhide))
	for _, kb := range e.Unhide {
		if hidden[normalizeKB(kb)] {
			e.Conflicts = append(e.Conflicts, kb)
			continue
		}
		unhide = append(unhide, kb)
	}
	e.Unhide = unhide

	unhideID := make([]string, 0, len(e.UnhideUpdateID))
	for _, id := range e.UnhideUpdateID {
		if hiddenID[strings.ToLower(id)] {
			e.Conflicts = append(e.Conflicts, id)
			continue
		}
		unhideID = append(unhideID, id)
	}
	e.UnhideUpdateID = unhideID
}

func watchContext(ctx context.Context, file chan<- string, ready chan<- struct{}) error {
	fsw, err := fsnotify.NewWatcher()
	if err != nil {
		return fmt.Errorf("enforce: error creating filesystem watcher: %w", err)
	}
	defer fsw.Close()

	hDir, err := openSecureDir(enforceDir, true, trustedSIDs())
	if err != nil {
		return fmt.Errorf("enforce: enforcement directory is not secure: %w", err)
	}
	err = fsw.Add(enforceDir)
	windows.CloseHandle(hDir)
	if err != nil {
		return fmt.Errorf("enforce: error adding %q to filesystem watcher: %w", enforceDir, err)
	}
	if ready != nil {
		close(ready)
	}

	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case evt, ok := <-fsw.Events:
			if !ok {
				return errors.New("enforce: filesystem watcher events channel closed")
			}
			if evt.Op&(fsnotify.Write|fsnotify.Create|fsnotify.Remove|fsnotify.Rename) != 0 &&
				strings.EqualFold(filepath.Ext(evt.Name), ".json") {
				select {
				case file <- evt.Name:
				case <-ctx.Done():
					return ctx.Err()
				}
			}
		case err, ok := <-fsw.Errors:
			if !ok {
				return errors.New("enforce: filesystem watcher errors channel closed")
			}
			if errors.Is(err, fsnotify.ErrEventOverflow) {
				deck.WarningfA("Enforcement filesystem watcher queue overflow; continuing: %v", err).With(eventlog.EventID(cablib.EvtErrEnforcement)).Go()
				continue
			}
			return fmt.Errorf("enforce: filesystem watcher error: %w", err)
		}
	}
}

// Watcher runs a filesystem watcher for required updates. This is meant to install required updates as soon as they are configured.
// All configured required updates are read on a schedule (see cabbie.go t.Enforcement ticker usage) to ensure required
// updates are installed even if a filesystem event is missed.
func Watcher(file chan<- string) error {
	return watchContext(context.Background(), file, nil)
}
