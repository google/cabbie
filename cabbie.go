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
// +build windows

// The cabbie binary is used to manage and report Windows updates.
package main

import (
	"errors"
	"fmt"
	"golang.org/x/net/context"
	"net/http"
	_ "net/http/pprof"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/sys/windows"

	"flag"
	"github.com/google/aukera/client"
	"github.com/google/cabbie/cablib"
	"github.com/google/cabbie/enforcement"
	"github.com/google/cabbie/metrics"
	"github.com/google/cabbie/notification"
	"github.com/google/cabbie/servicemgr"
	"github.com/google/deck"
	"github.com/google/deck/backends/eventlog"
	"github.com/google/deck/backends/logger"
	"github.com/google/subcommands"
	"github.com/scjalliance/comshim"
	"golang.org/x/sys/windows/registry"
	"golang.org/x/sys/windows/svc"
	"golang.org/x/sys/windows/svc/debug"
)

// version is the Cabbie release version, set at link time with
// -ldflags "-X main.version=<version>".
var version = "dev"

// versionString returns the stamped version, or "dev" if none was stamped.
func versionString() string {
	if v := strings.TrimSpace(version); v != "" {
		return v
	}
	return "dev"
}

// registerVersionFlag adds the -version flag to fs. Some build environments
// link libraries that already register a boolean -version flag on the default
// flag set, so the flag is only added when no flag of that name exists;
// isVersionRequested reads either one.
func registerVersionFlag(fs *flag.FlagSet) {
	if fs.Lookup("version") == nil {
		fs.Bool("version", false, "Print the Cabbie version and exit")
	}
}

// isVersionRequested reports whether -version was set to true on fs.
func isVersionRequested(fs *flag.FlagSet) bool {
	f := fs.Lookup("version")
	if f == nil {
		return false
	}
	b, err := strconv.ParseBool(f.Value.String())
	return err == nil && b
}

var (
	runInDebug        = flag.Bool("debug", false, "Run in debug mode")
	verbose           = flag.Bool("verbose", false, "Enable verbose (stdout) logging")
	runNormalPriority = flag.Bool("normalpriority", false, "If specified cabbie runs at normal priority rather than lowering the process priority")
	config            = new(Settings)
	categoryDefaults  = []string{"Critical Updates", "Definition Updates", "Security Updates"}
	rebootEvent       = make(chan bool, 10)
	rebootActive      = false

	excludedDrivers driverExcludes

	// Metrics
	virusUpdateSuccess         = new(metrics.Bool)
	listUpdateSuccess          = new(metrics.Bool)
	driverUpdateSuccess        = new(metrics.Bool)
	updateInstallSuccess       = new(metrics.Bool)
	rebootRequired             = new(metrics.Bool)
	deviceIsPatched            = new(metrics.Bool)
	requiredUpdateCount        = new(metrics.Int)
	enforcedUpdateCount        = new(metrics.Int)
	enforcementWatcherFailures = new(metrics.Int)
	installHResult             = new(metrics.String)
	searchHResult              = new(metrics.String)

	eventID = eventlog.EventID
)

// Settings contains configurable options.
type Settings struct {
	WSUSServers, RequiredCategories                                                                                       []string
	InstallDrivers, InstallVirusDefs, EnableThirdParty, RebootDelay, Deadline, EnableNotifications, InstallMonthlyPatches uint64

	// Aukera Integration
	AukeraEnabled uint64
	AukeraPort    uint64
	AukeraName    string

	// Microsoft Active Hours Integration (Requires Aukera Enabled)
	ActiveHoursEnabled uint64

	PprofPort uint64

	ScriptTimeout time.Duration
}

type tickers struct {
	Default, Aukera, List, Virus, Driver, Enforcement *time.Ticker
}

type driverExcludes struct {
	mutex sync.Mutex
	e     []enforcement.DriverExclude
}

func (d *driverExcludes) set(v []enforcement.DriverExclude) {
	d.mutex.Lock()
	defer d.mutex.Unlock()
	d.e = v
}

func (d *driverExcludes) get() []enforcement.DriverExclude {
	d.mutex.Lock()
	defer d.mutex.Unlock()
	return append([]enforcement.DriverExclude(nil), d.e...)
}

func initTickers() tickers {
	return tickers{
		Default:     time.NewTicker(24 * time.Hour),
		Aukera:      time.NewTicker(5 * time.Minute),
		List:        time.NewTicker(2 * time.Hour),
		Virus:       time.NewTicker(30 * time.Minute),
		Driver:      time.NewTicker(72 * time.Hour),
		Enforcement: time.NewTicker(6 * time.Hour),
	}
}

func (t *tickers) stop() {
	t.Default.Stop()
	t.Aukera.Stop()
	t.List.Stop()
	t.Virus.Stop()
	t.Driver.Stop()
	t.Enforcement.Stop()
}

func newSettings() *Settings {
	// Set non-Zero defaults.
	return &Settings{
		AukeraName:            cablib.SvcName,
		RequiredCategories:    categoryDefaults,
		InstallVirusDefs:      1,
		InstallMonthlyPatches: 1,
		RebootDelay:           21600,
		Deadline:              14,
		EnableNotifications:   1,
		AukeraPort:            9119,
		ScriptTimeout:         10 * time.Minute,
	}
}

func (s *Settings) regLoad(path string) error {
	k, err := registry.OpenKey(registry.LOCAL_MACHINE, path, registry.QUERY_VALUE)
	if err != nil {
		return err
	}
	defer k.Close()

	if m, _, err := k.GetStringsValue("WsusServers"); err == nil {
		s.WSUSServers = m
	}

	if a, _, err := k.GetStringValue("AukeraName"); err == nil {
		s.AukeraName = a
	} else {
		deck.InfofA(
			"AukeraName not found in registry, using default Name:\n%v", s.AukeraName).With(eventID(cablib.EvtErrConfig)).Go()
	}

	if m, _, err := k.GetStringsValue("RequiredCategories"); err == nil {
		s.RequiredCategories = m
	} else {
		deck.InfofA("RequiredCategories not found in registry, using default categories:\n%v", s.RequiredCategories).With(eventID(cablib.EvtErrConfig)).Go()
	}

	if i, _, err := k.GetIntegerValue("EnableThirdParty"); err == nil {
		s.EnableThirdParty = i
	}
	if i, _, err := k.GetIntegerValue("InstallDrivers"); err == nil {
		s.InstallDrivers = i
	} else if i, _, err := k.GetIntegerValue("UpdateDrivers"); err == nil {
		s.InstallDrivers = i
		deck.WarningfA("Registry setting 'UpdateDrivers' is deprecated and will be removed in a future version. Please use 'InstallDrivers' instead.").With(eventID(cablib.EvtErrConfig)).Go()
	}
	if i, _, err := k.GetIntegerValue("InstallVirusDefs"); err == nil {
		s.InstallVirusDefs = i
	} else if i, _, err := k.GetIntegerValue("UpdateVirusDef"); err == nil {
		s.InstallVirusDefs = i
		deck.WarningfA("Registry setting 'UpdateVirusDef' is deprecated and will be removed in a future version. Please use 'InstallVirusDefs' instead.").With(eventID(cablib.EvtErrConfig)).Go()
	}
	if i, _, err := k.GetIntegerValue("RebootDelay"); err == nil {
		s.RebootDelay = i
	}
	if i, _, err := k.GetIntegerValue("Deadline"); err == nil {
		s.Deadline = i
	}
	if i, _, err := k.GetIntegerValue("EnableNotifications"); err == nil {
		s.EnableNotifications = i
	} else if i, _, err := k.GetIntegerValue("NotifyAvailable"); err == nil {
		s.EnableNotifications = i
		deck.WarningfA("Registry setting 'NotifyAvailable' is deprecated and will be removed in a future version. Please use 'EnableNotifications' instead.").With(eventID(cablib.EvtErrConfig)).Go()
	}
	if i, _, err := k.GetIntegerValue("AukeraEnabled"); err == nil {
		s.AukeraEnabled = i
	}
	if i, _, err := k.GetIntegerValue("AukeraPort"); err == nil {
		s.AukeraPort = i
	}
	if i, _, err := k.GetIntegerValue("PprofPort"); err == nil {
		s.PprofPort = i
	}
	if i, _, err := k.GetIntegerValue("ActiveHoursEnabled"); err == nil {
		s.ActiveHoursEnabled = i
	}
	if i, _, err := k.GetIntegerValue("ScriptTimeout"); err == nil {
		s.ScriptTimeout = time.Duration(i) * time.Minute
	}
	if i, _, err := k.GetIntegerValue("InstallMonthlyPatches"); err == nil {
		s.InstallMonthlyPatches = i
	}

	return nil
}

// Type winSvc implements svc.Handler.
type winSvc struct{}

func startService(isDebug bool) error {
	deck.InfofA("Starting %s service.", cablib.SvcName).With(eventID(cablib.EvtServiceStarting)).Go()
	run := svc.Run
	if isDebug {
		run = debug.Run
	}
	if err := run(cablib.SvcName, winSvc{}); err != nil {
		return fmt.Errorf("%s service failed. %v", cablib.SvcName, err)
	}
	deck.InfofA("%s service stopped.", cablib.SvcName).With(eventID(cablib.EvtServiceStopped)).Go()
	return nil
}

func initMetrics() error {
	var err error

	// bool metrics
	virusUpdateSuccess, err = metrics.NewBool(cablib.MetricRoot+"virusUpdateSuccess", cablib.MetricSvc)
	if err != nil {
		return fmt.Errorf("unable to initialize virusUpdateSuccess metric: %v", err)
	}
	listUpdateSuccess, err = metrics.NewBool(cablib.MetricRoot+"listUpdateSuccess", cablib.MetricSvc)
	if err != nil {
		return fmt.Errorf("unable to initialize listUpdateSuccess metric: %v", err)
	}
	driverUpdateSuccess, err = metrics.NewBool(cablib.MetricRoot+"driverUpdateSuccess", cablib.MetricSvc)
	if err != nil {
		return fmt.Errorf("unable to initialize driverUpdateSuccess metric: %v", err)
	}
	updateInstallSuccess, err = metrics.NewBool(cablib.MetricRoot+"updateInstallSuccess", cablib.MetricSvc)
	if err != nil {
		return fmt.Errorf("unable to initialize updateInstallSuccess metric: %v", err)
	}
	rebootRequired, err = metrics.NewBool(cablib.MetricRoot+"rebootRequired", cablib.MetricSvc)
	if err != nil {
		return fmt.Errorf("unable to initialize rebootRequired metric: %v", err)
	}
	deviceIsPatched, err = metrics.NewBool(cablib.MetricRoot+"deviceIsPatched", cablib.MetricSvc)
	if err != nil {
		return fmt.Errorf("unable to initialize deviceIsPatched metric: %v", err)
	}

	// integer metrics
	requiredUpdateCount, err = metrics.NewInt(cablib.MetricRoot+"requiredUpdateCount", cablib.MetricSvc)
	if err != nil {
		return fmt.Errorf("unable to initialize requiredUpdateCount metric: %v", err)
	}
	enforcedUpdateCount, err = metrics.NewInt(cablib.MetricRoot+"enforcedUpdateCount", cablib.MetricSvc)
	if err != nil {
		return fmt.Errorf("unable to initialize enforcedUpdateCount metric: %v", err)
	}
	enforcementWatcherFailures, err = metrics.NewCounter(cablib.MetricRoot+"enforcementWatcherFailures", cablib.MetricSvc)
	if err != nil {
		return fmt.Errorf("unable to create enforcementWatcherFailures metric: %v", err)
	}

	// string metrics
	installHResult, err = metrics.NewString(cablib.MetricRoot+"installHResult", cablib.MetricSvc)
	if err != nil {
		return fmt.Errorf("unable to initialize installHResult metric: %v", err)
	}
	searchHResult, err = metrics.NewString(cablib.MetricRoot+"searchHResult", cablib.MetricSvc)
	if err != nil {
		return fmt.Errorf("unable to initialize searchHResult metric: %v", err)
	}

	return nil
}

func setRebootMetric() {
	rbr, err := cablib.RebootRequired()
	if err != nil {
		deck.ErrorA(err).With(eventID(cablib.EvtErrMetricReport)).Go()
		return
	}

	if err := rebootRequired.Set(rbr); err != nil {
		deck.ErrorA(err).With(eventID(cablib.EvtErrMetricReport)).Go()
	}

	if rbr {
		rebootEvent <- rbr
	}
	if !rbr {
		if err := cablib.ClearRebootTime(); err != nil && !errors.Is(err, registry.ErrNotExist) {
			deck.ErrorfA("Error clearing stale reboot time: %v", err).With(eventID(cablib.EvtErrPowerMgmt)).Go()
		}
	}
}

type enforcer struct {
	get     func() (enforcement.Enforcements, error)
	install func(context.Context, string) error
	hide    func(KBSet) error
	hideID  func([]string) error
	unhide  func(updateSet, updateSet) error
}

func (e enforcer) run(ctx context.Context) error {
	updates, err := e.get()
	var failures error
	if err != nil {
		failures = errors.Join(failures, fmt.Errorf("error retrieving required updates: %v", err))
	}
	if mErr := enforcedUpdateCount.Set(int64(len(updates.Required))); mErr != nil {
		deck.ErrorfA("Error posting metric:\n%v", mErr).With(eventID(cablib.EvtErrMetricReport)).Go()
	}
	if len(updates.Required) > 0 {
		if iErr := e.install(ctx, strings.Join(updates.Required, ",")); iErr != nil {
			instErr := fmt.Errorf("error enforcing required updates: %v", iErr)
			failures = errors.Join(failures, instErr)
			deck.ErrorA(instErr).With(eventID(cablib.EvtErrInstallFailure)).Go()
		}
	}
	if len(updates.Conflicts) > 0 {
		deck.ErrorfA("Ignoring unhide enforcement for updates that are also explicitly hidden: %v", updates.Conflicts).With(eventID(cablib.EvtErrEnforcement)).Go()
	}
	if len(updates.Unhide) > 0 || len(updates.UnhideUpdateID) > 0 {
		if err != nil {
			deck.WarningfA("Skipping unhide enforcement due to enforcement read errors: %v", err).With(eventID(cablib.EvtErrEnforcement)).Go()
		} else {
			want := updateSet{kbs: NewKBSetFromSlice(updates.Unhide), uuids: updates.UnhideUpdateID}
			hidden := updateSet{kbs: NewKBSetFromSlice(updates.Hidden), uuids: updates.HiddenUpdateID}
			if uErr := e.unhide(want, hidden); uErr != nil {
				unhideErr := fmt.Errorf("error unhiding updates: %v", uErr)
				failures = errors.Join(failures, unhideErr)
				deck.ErrorA(unhideErr).With(eventID(cablib.EvtErrUnhide)).Go()
			}
		}
	}
	if len(updates.Hidden) > 0 {
		if hErr := e.hide(NewKBSetFromSlice(updates.Hidden)); hErr != nil {
			hideErr := fmt.Errorf("error hiding updates: %v", hErr)
			failures = errors.Join(failures, hideErr)
			deck.ErrorA(hideErr).With(eventID(cablib.EvtErrHide)).Go()
		}
	}
	if len(updates.HiddenUpdateID) > 0 {
		if hErr := e.hideID(updates.HiddenUpdateID); hErr != nil {
			hideErr := fmt.Errorf("error hiding updates by update ID: %v", hErr)
			failures = errors.Join(failures, hideErr)
			deck.ErrorA(hideErr).With(eventID(cablib.EvtErrHide)).Go()
		}
	}
	return failures
}

func enforce() error {
	return enforcer{
		get: enforcement.Get,
		install: func(ctx context.Context, kbs string) error {
			return (&installCmd{kbs: kbs}).installUpdates(ctx)
		},
		hide:   hide,
		hideID: hideByUpdateID,
		unhide: unhide,
	}.run(context.Background())
}

func initDriverExclusion() error {
	return initDriverExclusionWith(enforcement.Get)
}

func initDriverExclusionWith(getFn func() (enforcement.Enforcements, error)) error {
	updates, err := getFn()
	if err != nil {
		return fmt.Errorf("error retrieving required updates: %w", err)
	}
	excludedDrivers.set(updates.ExcludedDrivers)
	return nil
}

func runMainLoop() error {
	ctx := context.Background()
	if err := notification.CleanNotifications(cablib.SvcName); err != nil {
		deck.ErrorfA("Error clearing old notifications:\n%v", err).With(eventID(cablib.EvtErrNotifications)).Go()
	}

	if config.EnableThirdParty == 1 {
		if err := enableThirdPartyUpdates(); err != nil {
			deck.ErrorfA("Error configuring third party updates:\n%v", err).With(eventID(cablib.EvtErrMisc)).Go()
		}
	}

	setRebootMetric()

	// Initialize service tickers.
	t := initTickers()
	defer t.stop()

	// Run filesystem watcher for required updates configuration.
	enforcedFile := make(chan string)
	go func() {
		for {
			if err := enforcement.Watcher(enforcedFile); err != nil {
				deck.ErrorfA("failed to initialize enforcement config watcher; relying on default enforcement schedule: %v", err).With(eventID(cablib.EvtErrEnforcement)).Go()
			}
			if err := enforcementWatcherFailures.Increment(); err != nil {
				deck.ErrorfA("unable to increment enforcementWatcherFailures metric: %v", err).With(eventID(cablib.EvtErrMetricReport)).Go()
			}
			time.Sleep(15 * time.Minute)
		}
	}()

	if config.AukeraEnabled == 1 {
		deck.InfoA("Host configured to use Aukera. Ignoring default timer.").With(eventID(cablib.EvtMisc)).Go()
		t.Default.Stop()
	} else {
		deck.InfoA("Using default update interval.").With(eventID(cablib.EvtMisc)).Go()
		t.Aukera.Stop()
	}

	if config.InstallVirusDefs == 0 {
		t.Virus.Stop()
	}

	if config.InstallDrivers == 0 {
		t.Driver.Stop()
	}

	for {
		select {
		case <-t.Default.C:
			i := installCmd{Interactive: false}
			err := i.installUpdates(ctx)
			if err != nil {
				deck.ErrorfA("Error installing system updates:\n%v", err).With(eventID(cablib.EvtErrInstallFailure)).Go()
			}
			if e := updateInstallSuccess.Set(err == nil); e != nil {
				deck.ErrorfA("Error posting metric:\n%v", e).With(eventID(cablib.EvtErrMetricReport)).Go()
			}
			setRebootMetric()
		case <-t.Aukera.C:
			s, err := client.Label(int(config.AukeraPort), config.AukeraName)
			if err != nil {
				deck.ErrorfA("Error getting maintenance window %q with error:\n%v", config.AukeraName, err).With(eventID(cablib.EvtErrMaintWindow)).Go()
				break
			}
			if *runInDebug {
				fmt.Printf("Cabbie maintenance window schedule:\n%+v", s)
			}
			if len(s) == 0 {
				deck.ErrorfA("Aukera maintenance window label %q not found, skipping update check...", config.AukeraName).With(eventID(cablib.EvtErrMaintWindow)).Go()
				break
			}
			if config.ActiveHoursEnabled == 1 {
				deck.InfofA("Active Hours enabled: checking for active_hours schedule.").With(eventID(cablib.EvtMisc)).Go()
				ah, err := client.Label(int(config.AukeraPort), `active_hours`)
				if err != nil {
					deck.ErrorfA("Error getting maintenance window %q with error:\n%v", `active_hours`, err).With(eventID(cablib.EvtErrMaintWindow)).Go()
					break
				}
				if len(ah) == 0 {
					deck.ErrorfA("Aukera maintenance window label %q not found, skipping update check...", `active_hours`).With(eventID(cablib.EvtErrMaintWindow)).Go()
					break
				}
				trimmedOpen := ah[0].Opens.Add(time.Hour)
				trimmedClose := ah[0].Closes.Add(-time.Hour)
				now := time.Now()
				today := time.Now().Day()
				maintOpenDay := s[0].Opens.Day()
				maintCloseDay := s[0].Closes.Day()
				deck.InfofA("Active Hours schedule found:\nNow: %v\nTrimmed Active Hours Open Time: %v\nTrimmed Active Hours Close Time: %v\nToday: %v\nMaintenance Open Day: %v\nMaintenance Close Day: %v\n", now, trimmedOpen, trimmedClose, today, maintOpenDay, maintCloseDay).With(eventID(cablib.EvtMisc)).Go()
				// We're trimming the leading and trailing hours from the active hours window.
				// As long as the current time is within the trimmed window and the current day is
				// within the standard `cabbie` maintenance window, we'll install updates.
				if trimmedOpen.Before(now) && trimmedClose.After(now) && ((today >= maintOpenDay) && (today <= maintCloseDay)) {
					deck.InfofA("Active Hours + Maintenance window open: Starting installation process.").With(eventID(cablib.EvtInstall)).Go()
					i := installCmd{Interactive: false}
					err := i.installUpdates(ctx)
					if err != nil {
						deck.ErrorfA("Error installing system updates:\n%v", err).With(eventID(cablib.EvtErrInstallFailure)).Go()
					}
					if e := updateInstallSuccess.Set(err == nil); e != nil {
						deck.ErrorfA("Error posting updateInstallSuccess metric:\n%v", e).With(eventID(cablib.EvtErrMetricReport)).Go()
					}
					setRebootMetric()
				}
			} else {
				deck.InfofA("Active Hours disabled: using standard maintenance window schedule.").With(eventID(cablib.EvtMisc)).Go()
				// If we're a server, or we don't have an active hours window, we'll install updates
				// as long as the standard `cabbie` maintenance window is open.
				if s[0].State == "open" {
					deck.InfofA("Maintenance window open: Starting installation process.").With(eventID(cablib.EvtInstall)).Go()
					i := installCmd{Interactive: false}
					err := i.installUpdates(ctx)
					if err != nil {
						deck.ErrorfA("Error installing system updates:\n%v", err).With(eventID(cablib.EvtErrInstallFailure)).Go()
					}
					if e := updateInstallSuccess.Set(err == nil); e != nil {
						deck.ErrorfA("Error posting updateInstallSuccess metric:\n%v", e).With(eventID(cablib.EvtErrMetricReport)).Go()
					}
					setRebootMetric()
				}
			}
		case <-t.List.C:
			requiredUpdates, optionalUpdates, err := listUpdates(false, false)
			if e := listUpdateSuccess.Set(err == nil); e != nil {
				deck.ErrorfA("Error posting listUpdateSuccess metric:\n%v", e).With(eventID(cablib.EvtErrMetricReport)).Go()
			}
			if err != nil {
				deck.ErrorfA("Error getting the list of updates:\n%v", err).With(eventID(cablib.EvtErrQueryFailure)).Go()
				break
			}
			if err := requiredUpdateCount.Set(int64(len(requiredUpdates))); err != nil {
				deck.ErrorfA("Error posting requiredUpdateCount metric:\n%v", err).With(eventID(cablib.EvtErrMetricReport)).Go()
			}

			if len(requiredUpdates) == 0 {
				deck.InfoA("No required updates needed to install.").With(eventID(cablib.EvtNoUpdates)).Go()
				break
			}

			deck.InfofA("Found %d required updates.\nRequired updates:\n%s\nOptional updates:\n%s",
				len(requiredUpdates),
				strings.Join(requiredUpdates, "\n\n"),
				strings.Join(optionalUpdates, "\n\n"),
			).With(eventID(cablib.EvtUpdatesFound)).Go()

			if config.EnableNotifications == 1 {
				if err := notification.NewAvailableUpdateMessage().Push(); err != nil {
					deck.ErrorfA("Failed to create notification:\n%v", err).With(eventID(cablib.EvtErrNotifications)).Go()
				}
			}

			if config.Deadline != 0 {
				i := installCmd{Interactive: false, deadlineOnly: true}
				if err := i.installUpdates(ctx); err != nil {
					deck.ErrorfA("Error installing system updates:\n%v", err).With(eventID(cablib.EvtErrInstallFailure)).Go()
				}
			}
		case <-t.Virus.C:
			i := installCmd{Interactive: false, virusDef: true}
			err := i.installUpdates(ctx)
			if e := virusUpdateSuccess.Set(err == nil); e != nil {
				deck.ErrorfA("Error posting virusUpdateSuccess metric:\n%v", e).With(eventID(cablib.EvtErrMetricReport)).Go()
			}
			if err != nil {
				deck.ErrorfA("Error installing virus definitions:\n%v", err).With(eventID(cablib.EvtErrInstallFailure)).Go()
				break
			}
		case <-t.Driver.C:
			i := installCmd{Interactive: false, drivers: true}
			err := i.installUpdates(ctx)
			if e := driverUpdateSuccess.Set(err == nil); e != nil {
				deck.ErrorfA("Error posting driverUpdateSuccess metric:\n%v", e).With(eventID(cablib.EvtErrMetricReport)).Go()
			}
			if err != nil {
				deck.ErrorfA("Error installing drivers:\n%v", err).With(eventID(cablib.EvtErrInstallFailure)).Go()
			}
			setRebootMetric()
		case file := <-enforcedFile:
			deck.InfofA("Enforcement triggered by change in file %q.", file).With(eventID(cablib.EvtEnforcementChange)).Go()
			if err := enforce(); err != nil {
				deck.ErrorfA("Error enforcing one or more updates:\n%v", err).With(eventID(cablib.EvtErrInstallFailure)).Go()
			}
		case <-t.Enforcement.C:
			if err := enforce(); err != nil {
				deck.ErrorfA("Error enforcing one or more updates:\n%v", err).With(eventID(cablib.EvtErrInstallFailure)).Go()
			}
		case <-rebootEvent:
			go func() {
				if !(rebootActive) {
					rebootActive = true
					deck.InfoA("Reboot initiated...").With(eventID(cablib.EvtReboot)).Go()
					t, err := cablib.RebootTime()
					if err != nil {
						deck.ErrorfA("Error getting reboot time: %v", err).With(eventID(cablib.EvtErrPowerMgmt)).Go()
						return
					}
					if t.IsZero() {
						deck.InfoA("Zero time returned, no reboot defined.").With(eventID(cablib.EvtMisc)).Go()
						return
					}
					deck.InfofA("Reboot time is %s", t.String()).With(eventID(cablib.EvtMisc)).Go()
					if err := cablib.SystemReboot(t); err != nil {
						deck.ErrorfA("SystemReboot() error:\n%v", err).With(eventID(cablib.EvtErrPowerMgmt)).Go()
					}
					rebootActive = false
				}
			}()
		}
	}
}

// Execute starts the internal goroutine and waits for service signals from Windows.
func (m winSvc) Execute(args []string, r <-chan svc.ChangeRequest, changes chan<- svc.Status) (ssec bool, errno uint32) {

	const cmdsAccepted = svc.AcceptStop | svc.AcceptShutdown
	errch := make(chan error)

	changes <- svc.Status{State: svc.StartPending}
	go func() {
		errch <- runMainLoop()
	}()
	deck.InfoA("Service started.").With(eventID(cablib.EvtServiceStarted)).Go()
	changes <- svc.Status{State: svc.Running, Accepts: cmdsAccepted}

loop:
	for {
		select {
		// Watch for the cabbie goroutine to fail for some reason.
		case err := <-errch:
			deck.ErrorfA("Cabbie goroutine has failed: %v", err).With(eventID(cablib.EvtErrService)).Go()
			break loop
		// Watch for service signals.
		case c := <-r:
			switch c.Cmd {
			case svc.Interrogate:
				changes <- c.CurrentStatus
			case svc.Stop, svc.Shutdown:
				break loop
			default:
				deck.ErrorfA("Unexpected control request #%d", c).With(eventID(cablib.EvtErrService)).Go()
			}
		}
	}
	changes <- svc.Status{State: svc.StopPending}
	return ssec, errno
}

func enableThirdPartyUpdates() error {
	m, err := servicemgr.InitMgrService()
	if err != nil {
		return fmt.Errorf("failed to initialize Windows update service manager: %v", err)
	}
	defer m.Close()

	r, err := m.QueryServiceRegistration(servicemgr.MicrosoftUpdate)
	if err != nil {
		return fmt.Errorf("failed to query third party service registration status: %v", err)
	}

	if r {
		return nil
	}

	return m.AddService(servicemgr.MicrosoftUpdate)
}

// Lower the priority of the Cabbie process to IDLE_PRIORITY_CLASS in the OS scheduler and begin
// background processing to limit user impact see:
// https://learn.microsoft.com/en-us/windows/win32/api/processthreadsapi/nf-processthreadsapi-setpriorityclass
func lowerProcessPriority() error {
	return windows.SetPriorityClass(windows.CurrentProcess(), windows.IDLE_PRIORITY_CLASS)
}

func main() {
	registerVersionFlag(flag.CommandLine)
	flag.Parse()

	// Answer -version before touching the Event Log, registry, services or COM,
	// so it works on any machine without administrator rights.
	if isVersionRequested(flag.CommandLine) {
		fmt.Println("Cabbie version:", versionString())
		os.Exit(0)
	}

	var err error

	if !*runNormalPriority {
		if err := lowerProcessPriority(); err != nil {
			deck.ErrorfA("Failed to lower process priority: %v", err).With(eventID(cablib.EvtErrMisc)).Go()
		}
	}

	if *runInDebug {
		deck.Add(logger.Init(os.Stdout, 0))
	} else {
		if *verbose {
			deck.Add(logger.Init(os.Stdout, 0))
		}
		evt, err := eventlog.Init(cablib.LogSrcName)
		if err != nil {
			fmt.Println(err)
			os.Exit(2)
		}
		deck.Add(evt)
	}
	defer deck.Close()

	// Load Cabbie config settings.
	config = newSettings()
	if err = config.regLoad(cablib.RegPath); err != nil {
		deck.ErrorfA("Failed to load Cabbie config, using defaults:\n%v\nError:%v", config, err).With(eventID(cablib.EvtErrConfig)).Go()
	}

	// If a profiling port is specified, start an HTTP server
	if config.PprofPort != 0 {
		go func() {
			http.ListenAndServe(fmt.Sprintf("localhost:%d", config.PprofPort), nil)
		}()
	}

	isSvc, err := svc.IsWindowsService()
	if err != nil {
		deck.ErrorfA("Failed to determine if we are running in an interactive session: %v", err).With(eventID(cablib.EvtErrMisc)).Go()
		os.Exit(2)
	}

	// Initialize metrics.
	if err := initMetrics(); err != nil {
		deck.ErrorA(err).With(eventID(cablib.EvtErrMetricReport)).Go()
	}

	comshim.Add(1)
	defer comshim.Done()

	// Running as Service.
	if isSvc && len(os.Args) == 1 {
		if err := startService(*runInDebug); err != nil {
			deck.ErrorfA("Failed to run service: %v", err).With(eventID(cablib.EvtErrService)).Go()
			os.Exit(2)
		}
		os.Exit(0)
	}

	// Running Interactively.
	ctx := context.Background()

	subcommands.Register(subcommands.HelpCommand(), "")
	subcommands.Register(subcommands.FlagsCommand(), "")
	subcommands.Register(subcommands.CommandsCommand(), "")

	subcommands.Register(&hideCmd{}, "Update management")
	subcommands.Register(&historyCmd{}, "Update management")
	subcommands.Register(&installCmd{Interactive: true}, "Update management")
	subcommands.Register(&listCmd{}, "Update management")
	subcommands.Register(&rebootCmd{}, "Reboot management")
	subcommands.Register(&serviceCmd{}, "Service registration management")
	subcommands.Register(&wsusCmd{}, "WSUS management")

	if *runInDebug {
		if err := startService(true); err != nil {
			deck.ErrorfA("Failed to run service in debug mode: %v", err).With(eventID(cablib.EvtErrService)).Go()
			os.Exit(2)
		}
	}

	os.Exit(int(subcommands.Execute(ctx)))
}
