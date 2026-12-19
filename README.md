# Cabbie

[![Go Tests](https://github.com/google/cabbie/workflows/Go%20Tests/badge.svg)](https://github.com/google/cabbie/actions?query=workflow%3A%22Go+Tests%22)
[![Release](https://github.com/google/cabbie/actions/workflows/release.yml/badge.svg)](https://github.com/google/cabbie/actions/workflows/release.yml)

## Overview

Cabbie is a standalone Go binary that utilizes the Windows Update Agent API to
search, download, and install Windows Updates. Cabbie can be configured to
connect to the public Windows Updates or to a local WSUS server.

The cabbie client has multiple flags, subcommands and subcommand arguments. For
an up-to-date list type `cabbie help` which will list command help.

Similarly, `cabbie flags` will show available flags.

## Getting Started

Pre-compiled binaries for Windows x64 and ARM64 are available as
[release assets](https://github.com/google/cabbie/releases): download
`cabbie-VERSION-windows-x64.zip` or `cabbie-VERSION-windows-arm64.zip` and
extract `cabbie.exe`. See [Release builds](#release-builds) for how to verify
them. `cabbie.exe -version` prints the version.

Building Cabbie manually:

1.  Install [Go](https://go.dev/dl/) and clone the repository.
1.  From the repository root, run `go build -o cabbie.exe .` on Windows, or
    cross-compile with `GOOS=windows GOARCH=amd64 go build -o cabbie.exe .` (use
    `GOARCH=arm64` for ARM64).

## Release builds

The Release workflow (`.github/workflows/release.yml`) runs when a `v*` tag is
pushed, or when started by hand on the default branch, in which case it creates
the tag at the commit it ran on. The version comes from the first `## X.Y.Z`
heading in `CHANGELOG.md`, and the text under that heading becomes the release
notes. The tag must be `v` followed by that version (`v1.1.0` for `## 1.1.0`),
and a version with a pre-release suffix, such as `1.2.0-rc1`, is published as a
pre-release. For major version 2 and above, the module path in `go.mod` must end
with `/vN` matching the major version; otherwise the workflow stops before
building anything. After the tests pass on Linux and Windows and each build has
run on a fresh Windows x64 and ARM64 machine, it publishes:

*   `cabbie-VERSION-windows-x64.zip` and `cabbie-VERSION-windows-arm64.zip`:
    `cabbie.exe` with `LICENSE.txt` and the licence notices of its dependencies
    in `THIRD_PARTY_LICENSES`.
*   `SHA256SUMS`: SHA-256 checksums of the zips.

Each of these files also has a signed build provenance attestation, which shows
that it was built by the Release workflow of this repository and from which
commit. To check a downloaded file, use the GitHub CLI:

```
gh attestation verify cabbie-VERSION-windows-x64.zip -R google/cabbie
```

The release is created as a draft, its files are uploaded, and then it is
published. The workflow refuses to publish if the tag points to a different
commit, and it never replaces the files of a published release; to fix a
release, publish a new version.

## Configuration Options

These options can be configured using the registry key at
`HKLM:\SOFTWARE\Google\Cabbie`

Setting               | Registry Type | Default Setting                                      | Description
--------------------- | ------------- | ---------------------------------------------------- | -----------
--------------------- | ------------- | ------------------                                   | ------------------
WSUSServers           | REG_MULTI_SZ  | nil                                                  | List of WSUS servers to connect to instead of Microsoft updates.
RequiredCategories    | REG_MULTI_SZ  | Critical Updates Definition Updates Security Updates | List of Update categories that an update must contain at least one of to be automatically installed.
InstallDrivers        | REG_DWORD     | 0                                                    | Allow Cabbie to install available drivers. (Previously `UpdateDrivers`)
InstallVirusDefs      | REG_DWORD     | 1                                                    | Allow Cabbie to install updated virus definitions every 30 minutes. (Previously `UpdateVirusDef`)
EnableThirdParty      | REG_DWORD     | 0                                                    | Allow Cabbie to check for third party software updates such off MSFT Office and Adobe.
RebootDelay           | REG_DWORD     | 21600                                                | Time in seconds for Cabbie to wait before force rebooting a machine to finalize update installation.
Deadline              | REG_DWORD     | 14                                                   | Number of days before Cabbie will force install an available update that matches the required categories. Set to "0" to disable this option.
EnableNotifications   | REG_DWORD     | 1                                                    | If enabled Cabbie will send a notification when new required updates are available to be installed. (Previously `NotifyAvailable`)
AukeraEnabled         | REG_DWORD     | 0                                                    | Enable Cabbie to use the open source Aukera maintenance window manager.
AukeraPort            | REG_DWORD     | 9119                                                 | LocalHost port to check against for Aukera maintenance windows.
AukeraName            | REG_SZ        | Cabbie                                               | Aukera maintenance window label to query for to determine if a maintenance window is currently open.
ActiveHoursEnabled    | REG_DWORD     | 0                                                    | Enable Cabbie to follow Microsoft Active Hours; requires Aukera enabled.
ScriptTimeout         | REG_DWORD     | 10                                                   | Pre/Post Update script timeout in minutes.

### Pre/Post Update script execution

Cabbie has the ability to run predefined scripts before and after each Windows
update install session. Each script is executed with a configurable timeout
(default 10 minutes) and will be automatically stopped if the timeout is
reached.

The scripts will need to be PowerShell scripts named `PreUpdate.ps1` and/or
`PostUpdate.ps1` located in the Cabbie root directory (`C:\Program
Files\Google\Cabbie`).

**PreUpdate.ps1**: This script will be executed once before the fist update in
the collection is download and installed.

**PostUpdate.ps1**: This script will be executed after the last update in the
collection is installed.

## Command-line Usage

`cabbie.exe <flags> <subcommand> <subcommand args>`

### List

Queries Microsoft for Windows Updates that are available to the device.

`cabbie list`

### Install

Searches, downloads, and installs updates from Microsoft or a configured local
WSUS.

Install all required updates (Default: security and critical updates):

`cabbie install`

Update available drivers:

`cabbie install -drivers`

Update virus definitions:

`cabbie install -virus_def`

Install specific update KBs:

`cabbie install -kbs="1234513,98765432"`

Install all applicable updates:

`cabbie install -all`

### History

Retrieves the recorded history of installed updates.

`cabbie history`

### Hide

Hides or unhides an update from installation. Updates can be selected by KB
article ID (`--kbs`), by Update ID (`--update-ids`), or both.

Hide a KB:

`cabbie hide --kbs="1234513"`

Hide an update by its Update ID:

`cabbie hide --update-ids="1234ccd5-1234-456f-78gh-ij2911553881"`

Make an update available for install:

`cabbie hide --unhide --kbs="1234513"`

`cabbie hide --unhide --update-ids="1234ccd5-1234-456f-78gh-ij2911553881"`

### Reboot

Manage the pending reboot state of the machine.

Clear pending reboots:

`cabbie reboot --clear`

Initiate reboot after some time in seconds:

`cabbie reboot --time 600`

Check if there is a pending reboot and display the time:

`cabbie reboot --check`

### Service

Manage the installation status of the Cabbie service.

Install Cabbie service:

`cabbie service --install`

Uninstall Cabbie service:

`cabbie service --uninstall`

### Wsus

Initializes the wsus server configuration and restarts the windows update
service. If `--wsus_servers` flag is provided, Cabbie will check for
connectivity to Windows Update endpoints. If it fails to connect, or if
`--force` is true, it will write the provided list of servers to the
`WsusServers` value in `HKLM:\SOFTWARE\Google\Cabbie` before initializing WSUS
configuration and restarting the Windows Update service.

`cabbie wsus [--wsus_servers=<server1>,<server2>] [--force]`

Example:

`cabbie wsus --wsus_servers=server1.google.com,server2.google.com`

`cabbie wsus`

## Service Usage

Cabbie can run as a Windows Service to enable constant update and reboot
management.

The basic steps to install the Cabbie service:

1.  Build `cabbie.exe` as described in [Getting Started](#getting-started), or
    download it from a release.
2.  Copy the built `cabbie.exe` binary to the folder `C:\Program
    Files\Google\Cabbie`.
3.  From that folder, run `.\cabbie.exe service --install`

Cabbie service will now run as a service on that machine and check for updates
using the configuration options above.

## Enforcement Files

Cabbie enforcement files allow administrators to enforce specific update
policies on a per-device basis. Enforcement files use JSON format, and can be
written and maintained using any configuration management stack. Enforcements
are particularly useful when deploying Cabbie as a service.

To create an enforcement, place a json file (ending in .json) under the Cabbie
ProgramData directory (C:\ProgramData\Cabbie).

Cabbie creates `C:\ProgramData\Cabbie` automatically with a protected DACL
restricting write access to `NT AUTHORITY\SYSTEM` and `BUILTIN\Administrators`
while granting read access to `BUILTIN\Users`. Both the directory and every
`.json` file inside it must be owned by `SYSTEM`, `Administrators`, or
`TrustedInstaller`, must not be symbolic links, junctions, or hard-linked files,
and must not grant write, delete, or permission-change rights to
non-administrative accounts. Cabbie skips and logs any directory or file that
fails these checks, ignores empty `.json` files, and on startup tightens legacy
unprotected directories owned by trusted principals in place. When upgrading an
older standalone installation that previously allowed non-administrative local
writes under `C:\ProgramData\Cabbie`, recreating `C:\ProgramData\Cabbie` (or
removing any non-administrative `.json` files) from an elevated administrator
prompt is required; otherwise rejected `.json` files keep update unhiding paused
and cause driver-only installs to fail (or mixed update runs to skip driver
updates) until removed.

Required updates can be designated as a list of zero or more KB article strings
under the `required` key. To hide an update from cabbie, place the KB article
string under the `hidden` key or use the client-side Windows Update Agent (WUA)
`UpdateID` GUID under the `hidden-UpdateID` key.

> **Note:** The `UpdateID` used in `hidden-UpdateID` must be the client-side WUA
> `IUpdateIdentity.UpdateID` evaluated on the host (which can be found via
> `cabbie list --ids`, `cabbie history`, or Windows Event ID 41 `updateGuid` in
> `Microsoft-Windows-WindowsUpdateClient/Operational`). Do **not** use the
> `updateid` GUID parameter from Microsoft Update Catalog URLs
> (`catalog.update.microsoft.com/ScopedViewInline.aspx?updateid=...`), as that
> represents a server-side package container GUID that does not match the
> client-side `UpdateID`.

Removing an update from the `hidden` or `hidden-UpdateID` keys does not make it
visible again, because Cabbie has no record of why an update was hidden and will
not undo hides performed by an administrator or another tool. To make a
previously hidden update visible again, place the KB article string under the
`unhide` key or the Update ID under the `unhide-UpdateID` key. Unhidden updates
become eligible for installation during the next update cycle.

Enforcements are aggregated across every json file in the enforcement directory.
If the same update is listed as both hidden and unhidden, hiding wins and the
conflict is logged. This holds even when the two entries use different
identifiers, such as hiding an update by KB ID and unhiding it by Update ID.

Example:

```json
{
  "required": [
    "123456"
  ],
  "hidden": [
    "456789"
  ],
  "hidden-UpdateID": [
    "1234ccd5-1234-456f-78gh-ij2911553881"
  ],
  "unhide": [
    "789012"
  ],
  "unhide-UpdateID": [
    "5678ccd5-1234-456f-78gh-ij2911553882"
  ]
}
```

## Using a Maintenance Window

You can define a maintenance window for Cabbie to follow by installing and
configuring the [aukera service](https://github.com/google/aukera). Once
configured, update the Cabbie registry options to `AukeraEnabled= 1` and restart
the Cabbie service.

### Example Aukera Config

```json
{
  "Windows": [
    {
      "Name": "Default Cabbie maintenance Window",
      "Format": 1,
      "Schedule": "0 40 10 * * THU",
      "Duration": "6h",
      "Starts": null,
      "Expires": null,
      "Labels": ["cabbie"]
    }
  ]
}
```

</details>

## Disclaimer

Cabbie is maintained by a small team at Google. Support for this repo is treated
as best effort, and issues will be responded to as engineering time permits.

This is not an official Google product.
