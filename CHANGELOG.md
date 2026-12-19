<!--
The Release workflow (.github/workflows/release.yml) reads this file:
- The first "## X.Y.Z" heading is the version it releases, tagged vX.Y.Z.
  A version with a pre-release suffix, such as 1.2.0-rc1, is published as a
  pre-release.
- Everything between that heading and the next "## " heading becomes the
  release notes, and must not be empty. "### " subheadings stay in the notes.
Add a new section at the top for each release.
-->

# Changelog

## 1.1.0

-   Release builds: each GitHub release now includes portable zips of
    `cabbie.exe` for Windows x64 and ARM64 with their licence notices, a
    `SHA256SUMS` file, and a signed build provenance attestation for every file.
    See "Release builds" in README.md.
-   Add the `-version` flag, which prints the Cabbie version and exits.
-   Security: Cabbie creates `C:\ProgramData\Cabbie` with a protected DACL and
    only loads enforcement files from it whose owner and permissions restrict
    writes to `SYSTEM` and `Administrators`. Symbolic links, junctions,
    hard-linked files and empty `.json` files are skipped, and legacy
    unprotected directories owned by a trusted principal are tightened on
    startup. When an enforcement file is rejected, valid `required` and `hidden`
    entries still apply but no update is unhidden, and if driver exclusions
    cannot be loaded, driver-only installs fail while mixed runs skip drivers.
-   Add `cabbie hide --unhide` and the `unhide` and `unhide-UpdateID`
    enforcement keys to make hidden updates visible again. If an update is both
    hidden and unhidden, hiding wins, even when the two entries use different
    identifiers (KB or Update ID).
-   Clear stale reboot timers when no reboot is required, drop timers set before
    the last boot, and clear the timer before the reboot notification to avoid
    duplicate countdowns.
-   Docs: Clarify which Update ID enforcement files expect, and point the README
    release badge at this repository.

## 1.0.6

-   Fix update caching and COM invocation errors, and show installation
    progress, choosing progress bar characters based on console UTF-8 support.
-   Log detailed Windows Update Client error codes when an installation fails.
-   Set a reboot time when a driver or firmware update requires a reboot without
    a KB number.
-   Add `wsus` subcommand flags to set WSUS servers when Windows Update is
    unreachable, and the `-verbose` flag for console logging.
