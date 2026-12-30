# WinTUI v2.12.2 Release Notes

**Batches that survive.** Upgrading PowerShell from a PowerShell window could
end WinTUI in the middle of a batch: the rest never ran, and history had no
record of it. Those packages now run last, history is saved as the batch goes,
and the TUI no longer lets an installer close it while it is working. This
release also makes the detail panel and release notes work on non-English
Windows, and corrects misleading error messages. The Win32 / syscall symbol
set is identical to v2.12.1.

## Batches and the terminal

The PowerShell installer sends Ctrl+C to every program in a console that hosts
PowerShell, and WinTUI took it as a request to quit
("Program was killed: program was interrupted").

- PowerShell and Windows Terminal, including their previews, run last in every
  upgrade batch: in the TUI and with `--all`, `--auto` and `--id`. WinTUI warns
  before it starts them.
- History is saved before each package, for upgrades in the TUI and the CLI
  and for imports. If WinTUI is closed mid-batch, history shows what finished,
  which package was running and what never started.
- The TUI ignores a request from another program to close the console while a
  batch, import or cleanup runs. When idle it exits without an error.
- The CLI cannot tell such a request from a Ctrl+C you typed, so it still
  stops. With these packages last, the rest of the batch is already done.

## Details and release notes

- The detail panel, `wintui notes` and `wintui check --notes` came back empty
  on a non-English Windows. WinTUI now reads winget's labels in the 11
  languages it already knew for package tables.
- Release notes no longer stop at the first blank line, and the detail panel
  shows the installer type and release date.
- Loading package details stops after 30 seconds, or as soon as the panel
  closes or shows another package.

## Clearer winget errors

- `0x8A15008E` (different install technology) claimed that the package manages
  its own updates. It now gives winget's own advice: uninstall the package,
  then install the new version.
- `0x8A15007D` (refused as administrator) no longer speaks only of
  uninstalling: winget 1.30 also returns it for some portable installs and
  upgrades. The message points to `wintui fix --portable`.
- `0x80072EE2` (network timeout) and `0x8A150016` (more than one package
  matches) have a message instead of a bare code.

## Other fixes

- Clicking a tab works on its whole box.
- The History tab keeps its frame closed while the list scrolls.
- The TUI no longer freezes for a moment when it shows its first toast, and
  the logo animation stops while the compact header hides it.
- `wintui doctor` reads the saved scan instead of always reporting "no cached
  scan yet", warns when the config folder is not writable, and checks the same
  winget that WinTUI runs.
- Self-update stops if the running WinTUI has not exited after two minutes,
  instead of upgrading a file that is still locked.
- Cancelled winget runs are cleaned up properly, and the elevated helper's
  pipe closes to new connections once the helper has connected.

## Dependencies

- Go 1.26.12, including the 1.26.11 and 1.26.12 security releases;
  govulncheck reports no vulnerabilities.
- bubbletea 2.2.0, lipgloss 2.1.1, bubbles 2.2.2, x/sys 0.50.0; CI actions
  refreshed.
