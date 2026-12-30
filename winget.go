package main

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"strconv"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"
)

// Package holds parsed package info from winget output.
type Package struct {
	Name      string `json:"name"`
	ID        string `json:"id"`
	Version   string `json:"version"`
	Available string `json:"available,omitempty"`
	Source    string `json:"source,omitempty"`

	// idTruncated/nameTruncated record that the corresponding column in
	// winget's table output ended in a Unicode horizontal ellipsis (U+2026)
	// because the value didn't fit the console width. Consumers must not
	// pass a truncated ID to `winget --id ... --exact` — it will fail with
	// 0x8a150014. resolveTruncatedPackage substitutes the full ID lazily,
	// at the action gate, so refresh-time listings don't pay the per-row
	// re-query cost.
	idTruncated   bool
	nameTruncated bool
}

// FilterValue satisfies the bubbles list.Item interface (used for filtering).
func (p Package) FilterValue() string { return p.Name + " " + p.ID }

func (p Package) Title() string { return p.Name }

func (p Package) Description() string {
	if p.Available != "" {
		return fmt.Sprintf("%s  %s → %s", p.ID, p.Version, p.Available)
	}
	return fmt.Sprintf("%s  %s", p.ID, p.Version)
}

func packageSourceKey(id, source string) string {
	return id + "\x1f" + source
}

// ── winget command execution ───────────────────────────────────────

// runWingetCtx runs a winget command with a cancellable context.
func runWingetCtx(ctx context.Context, args ...string) (string, error) {
	return runWingetWithModeCtx(ctx, true, args...)
}

// runWingetActionCtx runs mutating winget commands. These should allow
// installer/UI elevation behavior when required by the package.
func runWingetActionCtx(ctx context.Context, args ...string) (string, error) {
	return runWingetWithModeCtx(ctx, false, args...)
}

func runWingetWithModeCtx(ctx context.Context, nonInteractive bool, args ...string) (string, error) {
	allArgs := make([]string, 0, len(args)+2)
	allArgs = append(allArgs, args...)
	if nonInteractive {
		allArgs = append(allArgs, "--disable-interactivity")
	}
	allArgs = append(allArgs, "--accept-source-agreements")
	wingetExe, err := wingetExePath()
	if err != nil {
		return "", err
	}
	cmd := exec.CommandContext(ctx, wingetExe, allArgs...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err = cmd.Run()
	out := stdout.String()
	if err != nil {
		if ctx.Err() != nil {
			return "", fmt.Errorf("cancelled")
		}
		return out, friendlyWingetError(err, strings.TrimSpace(stderr.String()), out)
	}
	return out, nil
}

// ── High-level query operations (read-only, no package agreements) ─

func getUpgradeableCtx(ctx context.Context) ([]Package, error) {
	// Don't pass --source here: it removes the Available column from output.
	args := []string{"upgrade"}
	if currentSettings().IncludeUnknown {
		args = append(args, "--include-unknown")
	}
	out, err := runWingetCtx(ctx, args...)
	if err != nil && len(out) == 0 {
		return nil, err
	}
	return parseWingetTable(out, tableUpgrade)
}

func getInstalledCtx(ctx context.Context) ([]Package, error) {
	// --include-unknown is only valid for `winget upgrade`; passing it to
	// `winget list` makes winget exit non-zero with a usage error, which
	// surfaces as an empty installed list in the TUI.
	//
	// No --count: winget returns the full inventory by default, and the flag
	// caps at 1000 — passing it silently truncated >1000-package machines.
	args := []string{"list"}
	out, err := runWingetCtx(ctx, args...)
	if err != nil && len(out) == 0 {
		return nil, err
	}
	return parseWingetTable(out, tableList)
}

func searchPackagesCtx(ctx context.Context, query string) ([]Package, error) {
	args := []string{"search", query, "--count", "100"}
	args = append(args, currentSettings().BuildListArgs()...)
	out, err := runWingetCtx(ctx, args...)
	if err != nil && len(out) == 0 {
		return nil, err
	}
	return parseWingetTable(out, tableSearch)
}

// lookupSinglePackageCtx fetches the installed state of a single package by ID.
// Used for incremental cache updates after install/upgrade/uninstall.
func lookupSinglePackageCtx(ctx context.Context, pkg Package) ([]Package, error) {
	resolved, err := resolveTruncatedPackage(ctx, pkg)
	if err != nil {
		return nil, err
	}
	args := []string{"list", "--id", resolved.ID, "--exact"}
	if resolved.Source != "" {
		args = append(args, "--source", resolved.Source)
	}
	out, err := runWingetCtx(ctx, args...)
	if err != nil && len(out) == 0 {
		return nil, err
	}
	return parseWingetTable(out, tableList)
}

// ── High-level action operations (mutating, need package agreements) ─

// formatWingetCommand renders an argv slice as a displayable shell command.
// Arguments containing whitespace are quoted so the preview is copy-pasteable.
func formatWingetCommand(args []string) string {
	parts := make([]string, 0, len(args)+1)
	parts = append(parts, "winget")
	for _, a := range args {
		if a == "" {
			parts = append(parts, `""`)
			continue
		}
		if strings.ContainsAny(a, " \t\"") {
			parts = append(parts, `"`+strings.ReplaceAll(a, `"`, `\"`)+`"`)
		} else {
			parts = append(parts, a)
		}
	}
	return strings.Join(parts, " ")
}

func installCommandArgs(id, source, version string) []string {
	settings := currentSettings()
	args := []string{"install", "--id", id, "--exact", "--accept-package-agreements"}
	args = appendVersionArg(args, version)
	args = append(args, settings.effectiveSettings(id, source).BuildInstallArgs()...)
	return appendPreferredSourceArg(args, source, settings.Source)
}

func upgradeCommandArgs(id, source, version string) []string {
	settings := currentSettings()
	args := []string{"upgrade", "--id", id, "--exact", "--accept-package-agreements"}
	args = appendVersionArg(args, version)
	args = append(args, settings.effectiveSettings(id, source).BuildInstallArgs()...)
	return appendPreferredSourceArg(args, source, settings.Source)
}

func uninstallLookupArgs(pkg Package) []string {
	switch {
	case strings.HasPrefix(pkg.ID, "{") && strings.HasSuffix(pkg.ID, "}"):
		return []string{"--product-code", pkg.ID}
	case isNonCanonical(pkg.ID):
		if strings.TrimSpace(pkg.Name) != "" {
			return []string{"--name", pkg.Name}
		}
		return []string{"--id", pkg.ID}
	case pkg.Source == "winget" || pkg.Source == "msstore":
		return []string{"--id", pkg.ID}
	case looksLikeStoreProductID(pkg.ID):
		return []string{"--id", pkg.ID}
	case strings.Contains(pkg.ID, "."):
		return []string{"--id", pkg.ID}
	case strings.TrimSpace(pkg.Name) != "":
		return []string{"--name", pkg.Name}
	default:
		return []string{"--id", pkg.ID}
	}
}

func uninstallCommandArgs(pkg Package, includePurge, allVersions bool) []string {
	args := []string{"uninstall"}
	args = append(args, uninstallLookupArgs(pkg)...)
	args = append(args, "--exact")
	if allVersions {
		args = append(args, "--all-versions")
	}
	return append(args, currentSettings().BuildUninstallArgs(includePurge)...)
}

func installPackageSourceCtx(ctx context.Context, pkg Package, version string) (string, error) {
	resolved, err := resolveTruncatedPackage(ctx, pkg)
	if err != nil {
		return "", err
	}
	// Import never starts elevation, but an elevated WinTUI would install a
	// user-scope package as administrator.
	if err := elevationRefusalCheck(currentSettings(), retryOpInstall, resolved.ID, resolved.Source); err != nil {
		return "", err
	}
	args := installCommandArgs(resolved.ID, resolved.Source, version)
	return runWingetActionCtx(ctx, args...)
}

func shouldRetryUninstallWithoutPurge(err error, output string) bool {
	if err == nil || !currentSettings().PurgeOnUninstall {
		return false
	}
	if _, refused := asElevationRefusal(err); refused {
		return false
	}
	lower := strings.ToLower(err.Error() + "\n" + output)
	patterns := []string{
		"no applicable installer",
		"package not found",
		"0x8a150002",
		"0x8a150011",
	}
	for _, pattern := range patterns {
		if strings.Contains(lower, pattern) {
			return true
		}
	}
	return false
}

func showPackageCtx(ctx context.Context, pkg Package, version string) (PackageDetail, error) {
	resolved, err := resolveTruncatedPackage(ctx, pkg)
	if err != nil {
		return PackageDetail{}, err
	}
	args := []string{"show", "--id", resolved.ID, "--exact"}
	args = appendVersionArg(args, version)
	if resolved.Source == "winget" || resolved.Source == "msstore" {
		args = append(args, "--source", resolved.Source)
	}
	out, err := runWingetCtx(ctx, args...)
	if err != nil && len(out) == 0 {
		return PackageDetail{}, err
	}
	detail := parseWingetShow(out)
	if detail.ID == "" {
		detail.ID = resolved.ID
	}
	if detail.Source == "" {
		detail.Source = resolved.Source
	}
	return detail, nil
}

func showPackageVersionsCtx(ctx context.Context, pkg Package) ([]string, error) {
	resolved, err := resolveTruncatedPackage(ctx, pkg)
	if err != nil {
		return nil, err
	}
	args := []string{"show", "--id", resolved.ID, "--exact", "--versions"}
	if resolved.Source == "winget" || resolved.Source == "msstore" {
		args = append(args, "--source", resolved.Source)
	}
	out, err := runWingetCtx(ctx, args...)
	if err != nil && len(out) == 0 {
		return nil, err
	}
	return parseWingetVersions(out), nil
}

// ── Error translation ──────────────────────────────────────────────

// wingetErrorCodes maps known winget exit/installer codes to friendly
// descriptions. An ordered slice, not a map: when output mentions several
// known codes the FIRST entry here wins, so the mapping is deterministic.
// Specific winget hex codes come before the generic MSI decimal codes. The
// winget codes follow winget-cli's doc/windows/package-manager/winget/
// returnCodes.md; winget's own exit code is matched before any code its
// output mentions (see friendlyWingetError).
var wingetErrorCodes = []struct{ code, desc string }{
	{"0x8a150019", "this action requires administrator privileges"},
	// Worded so requiresElevation's text patterns ("run as admin") miss it:
	// this one means elevation must NOT be retried.
	{"0x8a150056", "the installer refuses to run elevated (run it without elevation)"},
	{"0x8a15007d", "winget refuses this as administrator for a package in your user scope (run WinTUI non-elevated; for a portable package, run 'wintui fix --portable' first)"},
	{"0x8a150014", "no installed package found matching input criteria"},
	{"0x8a150016", "more than one package matches"},
	{"0x8a150010", "no installer applies to this system"},
	{"0x8a15008e", "the new version uses a different install technology than the installed one (uninstall the package, then install the new version)"},
	{"0x8a15002b", "no applicable update found"},
	{"0x8a150101", "the application is running (close it and retry)"},
	{"0x8a150103", "a file is in use (close the application and retry)"},
	{"0x8a150102", "another installation is in progress (try again later)"},
	{"0x8a15010c", "the installer was cancelled (for example, its own UAC prompt was declined)"},
	{"0x8a15010d", "another version of this application is already installed"},
	{"0x8a150061", "the package is already installed"},
	{"0x8a150052", "portable package install failed (a running copy can block it; close the app and retry)"},
	{"0x8a150066", "one or more versions failed to uninstall (close the app and retry)"},
	{"0x8a150030", "the package's uninstall command failed"},
	{"0x8a150011", "the installer's hash does not match the manifest"},
	{"0x8a150002", "invalid command-line arguments"},
	{"0x8a150006", "the installer could not be started"},
	{"0x8a15000e", "the MSIX file is a bundle, not a package"},
	{"0x8a150015", "no winget sources are configured"},
	{"0x8a150003", "the winget command failed"},
	{"0x8a15002c", "some packages failed to upgrade"},
	{"0x80073d28", "installer requires administrator privileges (try running as admin)"},
	{"0x80073cf3", "package install failed (conflicting package)"},
	{"0x80073d02", "installation blocked by a running process"},
	{"0x80072efd", "network connection failed while reaching the package source (check VPN/proxy/firewall)"},
	{"0x80072ee2", "network request timed out (check VPN/proxy/firewall)"},
	{"3221226525", "installer was terminated (close the app before upgrading)"},
	{"1603", "installer failed with a fatal error"},
	{"1618", "another installation is already in progress"},
	{"1638", "another version of this product is already installed"},
	{"3010", "installer completed and a restart is required"},
	{"1641", "installer initiated a restart"},
}

// friendlyWingetError translates raw winget exit codes into human-readable messages.
// winget's own exit code (its mapped result) is matched first; only when the
// table does not know it do codes mentioned in its output count, such as the
// installer's exit code.
func friendlyWingetError(err error, stderr, stdout string) error {
	msg := err.Error()

	hex, dec := exitStatusCode(msg)
	code, desc := matchKnownWingetErrorCode(hex + "\n" + dec)
	if code == "" {
		code, desc = matchKnownWingetErrorCode(strings.Join([]string{msg, stderr, stdout}, "\n"))
	}
	if code != "" {
		msg = fmt.Sprintf("%s (%s)", desc, code)
	} else if hex != "" {
		msg = "exit status " + hex
	}

	// Check stdout for admin-related errors when the top-level code is generic.
	if strings.Contains(msg, "some packages failed") &&
		strings.Contains(stdout, "administrator privileges") {
		msg = "some packages require administrator privileges (try running as admin)"
	}

	if stderr != "" {
		return fmt.Errorf("%s: %s", msg, stderr)
	}
	return fmt.Errorf("%s", msg)
}

// exitStatusCode parses Go's "exit status N" for a failed winget run. winget
// exits with an HRESULT, which Go reports as an unsigned decimal
// (0x8A150019 is "exit status 2316632089"), so hex is its 0x form when N is
// one ("" otherwise) and dec is N as written.
func exitStatusCode(msg string) (hex, dec string) {
	rest, ok := strings.CutPrefix(msg, "exit status ")
	if !ok {
		return "", ""
	}
	n, err := strconv.ParseUint(rest, 10, 32)
	if err != nil {
		return "", ""
	}
	if n >= 0x80000000 {
		hex = fmt.Sprintf("0x%08x", n)
	}
	return hex, rest
}

func matchKnownWingetErrorCode(text string) (string, string) {
	lower := strings.ToLower(text)
	for _, entry := range wingetErrorCodes {
		if containsCodeToken(lower, entry.code) {
			return entry.code, entry.desc
		}
	}
	return "", ""
}

// containsCodeToken reports whether text contains code bounded by
// non-alphanumeric characters, so "1603" doesn't match inside "31603" or
// "0x8a150002" inside a longer hex literal. text must already be lowercased.
func containsCodeToken(text, code string) bool {
	for start := 0; ; {
		idx := strings.Index(text[start:], code)
		if idx < 0 {
			return false
		}
		idx += start
		end := idx + len(code)
		if (idx == 0 || !isCodeChar(text[idx-1])) && (end == len(text) || !isCodeChar(text[end])) {
			return true
		}
		start = idx + 1
	}
}

func isCodeChar(c byte) bool {
	return c == '_' || ('0' <= c && c <= '9') || ('a' <= c && c <= 'z') || ('A' <= c && c <= 'Z')
}

// isProcessInUseError reports whether a winget error/output indicates the
// package action was blocked because a related process is currently running.
// The standard fix is for the user to close the app and retry.
func isProcessInUseError(err error, output string) bool {
	if err == nil {
		return false
	}
	lower := strings.ToLower(err.Error() + "\n" + output)
	patterns := []string{
		"0x80073d02",             // installation blocked by a running process
		"0x8a150101",             // the application is running
		"0x8a150103",             // a file is in use
		"0x8a150052",             // portable install failed (a running copy blocks it)
		"0x8a150066",             // one or more versions failed to uninstall
		"process was terminated", // 0x8a150006
		"is in use",
		"being used by another process",
		"close the running app",
		"close the app",
		"3221226525", // installer terminated
	}
	for _, p := range patterns {
		if strings.Contains(lower, p) {
			return true
		}
	}
	return false
}

// requiresElevation reports whether a winget error/output indicates the action
// needs an elevated terminal rather than a different package failure.
func requiresElevation(err error, output string) bool {
	if err == nil {
		return false
	}
	lower := strings.ToLower(err.Error() + "\n" + output)
	patterns := []string{
		"administrator privileges",
		"run as admin",
		"requires elevation",
		"must be run as administrator",
		"0x8a150019", // winget: command requires admin (0x8a150056 is the opposite)
		"0x80073d28", // MSIX: packaged service requires admin privileges
	}
	for _, pattern := range patterns {
		if strings.Contains(lower, pattern) {
			return true
		}
	}
	return false
}

// likelyBenefitsFromElevation reports whether retrying elevated is worth offering
// even when the failure is not a confirmed admin-only winget error.
func likelyBenefitsFromElevation(err error, output string) bool {
	if err == nil {
		return false
	}
	if requiresElevation(err, output) {
		return true
	}
	lower := strings.ToLower(err.Error() + "\n" + output)
	return strings.Contains(lower, "1603") || strings.Contains(lower, "0x80070643")
}

func appendPreferredSourceArg(args []string, source, defaultSource string) []string {
	if source != "winget" && source != "msstore" {
		source = defaultSource
	}
	if source == "winget" || source == "msstore" {
		return append(args, "--source", source)
	}
	return args
}

// ── Output cleaning ────────────────────────────────────────────────

// cleanWingetOutput strips progress spinner chars, carriage returns,
// and noisy lines from winget command output for display.
func cleanWingetOutput(output string) string {
	var clean []string
	for _, line := range splitWingetOutputLines(output) {
		if cleaned, ok := cleanWingetOutputLine(line); ok {
			clean = append(clean, cleaned)
		}
	}
	return strings.Join(clean, "\n")
}

func streamWingetOutputLines(output string) []string {
	var lines []string
	for _, line := range splitWingetOutputLines(output) {
		if cleaned, ok := cleanWingetStreamLine(line); ok {
			if len(lines) == 0 || lines[len(lines)-1] != cleaned {
				lines = append(lines, cleaned)
			}
		}
	}
	return lines
}

// progressSentinelPrefix marks a stream message carrying a percent update
// rather than a normal text line. Awaiters detect and route these to a
// progressUpdateMsg. The prefix uses a NUL byte so it cannot collide with
// real winget output.
const progressSentinelPrefix = "\x00WT_PROGRESS\x00"

func progressLineSentinel(percent int) string {
	return fmt.Sprintf("%s%d", progressSentinelPrefix, percent)
}

// parseProgressSentinel reports whether a stream line is a progress update
// and extracts the percent.
func parseProgressSentinel(line string) (int, bool) {
	if !strings.HasPrefix(line, progressSentinelPrefix) {
		return 0, false
	}
	raw := strings.TrimPrefix(line, progressSentinelPrefix)
	n, err := strconv.Atoi(raw)
	if err != nil || n < 0 || n > 100 {
		return 0, false
	}
	return n, true
}

// extractProgressPercent attempts to pull a percentage from a winget
// progress bar line like `██████████▒▒▒▒▒  65%` or `  50% (12.5 MB / 25 MB)`.
// Returns (percent, true) if the line looks like a progress update.
func extractProgressPercent(line string) (int, bool) {
	trimmed := strings.TrimSpace(line)
	if trimmed == "" {
		return 0, false
	}
	// Only treat as progress if the line actually contains a bar or looks
	// like a winget progress line (avoids matching "100% legal").
	hasBar := strings.Contains(trimmed, "██") || strings.Contains(trimmed, "▒▒")
	idx := strings.Index(trimmed, "%")
	if idx < 0 {
		return 0, false
	}
	end := idx
	start := end
	for start > 0 {
		c := trimmed[start-1]
		if c < '0' || c > '9' {
			break
		}
		start--
	}
	if start == end {
		return 0, false
	}
	n, err := strconv.Atoi(trimmed[start:end])
	if err != nil || n < 0 || n > 100 {
		return 0, false
	}
	if !hasBar {
		return 0, false
	}
	return n, true
}

// splitCRorLF is a bufio.Scanner split function that terminates tokens on
// either '\r' or '\n'. Winget uses '\r' to update progress bars in place,
// which the default scanner would buffer until a '\n' arrives.
func splitCRorLF(data []byte, atEOF bool) (advance int, token []byte, err error) {
	if atEOF && len(data) == 0 {
		return 0, nil, nil
	}
	for i, b := range data {
		if b == '\r' || b == '\n' {
			// Skip combined CRLF by advancing one extra byte.
			advance := i + 1
			if b == '\r' && i+1 < len(data) && data[i+1] == '\n' {
				advance++
			}
			return advance, data[:i], nil
		}
	}
	if atEOF {
		return len(data), data, nil
	}
	return 0, nil, nil
}

func splitWingetOutputLines(output string) []string {
	output = strings.ReplaceAll(output, "\r\n", "\n")
	return strings.FieldsFunc(output, func(r rune) bool { return r == '\r' || r == '\n' })
}

func cleanWingetOutputLine(line string) (string, bool) {
	return filterWingetOutputLine(line, []string{
		"██", "▒▒",
		"This application is licensed",
		"Microsoft is not responsible",
		"nor does it grant any licenses",
		"A newer version was found, but the install technology",
		"Successfully verified installer hash",
		"Starting package install",
		"Starting package upgrade",
		"Starting package uninstall",
		"Downloading",
	})
}

func cleanWingetStreamLine(line string) (string, bool) {
	return filterWingetOutputLine(line, []string{
		"██", "▒▒",
		"This application is licensed",
		"Microsoft is not responsible",
		"nor does it grant any licenses",
		"Successfully verified installer hash",
		"Starting package install",
		"Starting package upgrade",
		"Starting package uninstall",
	})
}

func filterWingetOutputLine(line string, noisePatterns []string) (string, bool) {
	trimmed := strings.TrimSpace(line)
	if trimmed == "" || trimmed == "/" || trimmed == "\\" ||
		trimmed == "-" || trimmed == "|" {
		return "", false
	}
	if strings.Trim(trimmed, "-") == "" {
		return "", false
	}
	for _, p := range noisePatterns {
		if strings.Contains(trimmed, p) {
			return "", false
		}
	}
	return trimmed, true
}

func normalizeActionStreamLine(action retryOp, line string) string {
	trimmed := strings.TrimSpace(line)
	lower := strings.ToLower(trimmed)
	const prefix = " failed with exit code:"

	var label string
	switch {
	case strings.HasPrefix(lower, "install"+prefix):
		label = "install"
	case strings.HasPrefix(lower, "upgrade"+prefix):
		label = "upgrade"
	case strings.HasPrefix(lower, "uninstall"+prefix):
		label = "uninstall"
	default:
		switch action {
		case retryOpUpgrade:
			switch lower {
			case "successfully uninstalled":
				return "Removed previous version"
			case "successfully installed":
				return "Installed updated version"
			}
		}
		return line
	}

	suffix := trimmed[len(label):]
	switch action {
	case retryOpInstall:
		return "Install" + suffix
	case retryOpUpgrade:
		return "Upgrade" + suffix
	case retryOpUninstall:
		return "Uninstall" + suffix
	default:
		return line
	}
}

// ── Package detail ─────────────────────────────────────────────────

// PackageDetail holds extended info from `winget show`.
type PackageDetail struct {
	Name            string
	ID              string
	Source          string
	Version         string
	Publisher       string
	PublisherURL    string
	Description     string
	Homepage        string
	License         string
	Copyright       string
	ReleaseNotes    string
	ReleaseNotesURL string
	ReleaseDate     string
	Tags            string
	InstallerType   string
	InstallerURL    string
	Moniker         string
}

func appendVersionArg(args []string, version string) []string {
	version = strings.TrimSpace(version)
	if version == "" {
		return args
	}
	return append(args, "--version", version)
}

func parseWingetShowHeader(line string) (name, id string, ok bool) {
	trimmed := strings.TrimSpace(line)
	for _, word := range wingetFoundWords {
		rest, matched := strings.CutPrefix(trimmed, word)
		if !matched || rest == "" {
			continue
		}
		if rest[0] != ' ' && !strings.HasPrefix(rest, "\u3000") {
			continue
		}
		lb := strings.LastIndex(rest, "[")
		rb := strings.LastIndex(rest, "]")
		if lb >= 0 && rb > lb {
			return strings.TrimSpace(rest[:lb]), strings.TrimSpace(rest[lb+1 : rb]), true
		}
	}
	return "", "", false
}

func splitWingetShowKeyValue(line string) (key, val string, ok bool) {
	asciiIdx := strings.IndexByte(line, ':')
	fullIdx := strings.Index(line, "：")
	switch {
	case asciiIdx < 0 && fullIdx < 0:
		return "", "", false
	case asciiIdx >= 0 && (fullIdx < 0 || asciiIdx < fullIdx):
		return strings.TrimSpace(line[:asciiIdx]), strings.TrimSpace(line[asciiIdx+1:]), true
	default:
		return strings.TrimSpace(line[:fullIdx]), strings.TrimSpace(line[fullIdx+len("："):]), true
	}
}

// showLineIndented reports whether a `winget show` line belongs to the field
// above it. winget indents by two spaces both the lines of a multi-line value
// (release notes, tags) and the fields of the Installer section.
func showLineIndented(line string) bool {
	return strings.HasPrefix(line, "  ")
}

// showBlock returns the trimmed lines indented under lines[i], and the index
// of the last line it took. A blank line stays in the block when another
// indented line follows it: release notes have paragraphs, and winget prints
// the blank line between them as the bare indent. Otherwise it ends the block.
func showBlock(lines []string, i int) (block []string, last int) {
	last = i
	for j := i + 1; j < len(lines); j++ {
		if strings.TrimSpace(lines[j]) == "" {
			continue
		}
		if !showLineIndented(lines[j]) {
			break
		}
		for k := last + 1; k <= j; k++ {
			block = append(block, strings.TrimSpace(lines[k]))
		}
		last = j
	}
	return block, last
}

// parseShowInstallerSection reads the fields winget prints under the
// "Installer:" heading. Only the three the detail view uses are taken.
func parseShowInstallerSection(d *PackageDetail, block []string) {
	for _, line := range block {
		key, val, ok := splitWingetShowKeyValue(line)
		if !ok {
			continue
		}
		switch wingetShowFieldLookup[key] {
		case "InstallerType":
			d.InstallerType = val
		case "InstallerURL":
			d.InstallerURL = val
		case "ReleaseDate":
			d.ReleaseDate = val
		}
	}
}

func parseWingetShow(output string) PackageDetail {
	var d PackageDetail

	output = strings.ReplaceAll(output, "\r\n", "\n")
	raw := strings.FieldsFunc(output, func(r rune) bool { return r == '\r' })
	output = strings.Join(raw, "")
	lines := strings.Split(output, "\n")

	// Parse localised "Found Name [ID]" header.
	for _, line := range lines {
		if name, id, ok := parseWingetShowHeader(line); ok {
			d.Name = name
			d.ID = id
			break
		}
	}

	// Parse key: value pairs, handling multi-line indented values and
	// localised field labels (including full-width colons in CJK locales).
	for i := 0; i < len(lines); i++ {
		// An indented line is part of the value above it, never a field of
		// its own: a release-notes line such as "  Version: 2.0 adds ..."
		// must not overwrite the package version.
		if showLineIndented(lines[i]) {
			continue
		}
		key, val, ok := splitWingetShowKeyValue(lines[i])
		if !ok {
			continue
		}

		block, last := showBlock(lines, i)
		i = last

		field := wingetShowFieldLookup[key]
		if field == "Installer" {
			parseShowInstallerSection(&d, block)
			continue
		}
		for _, line := range block {
			if val != "" {
				val += "\n"
			}
			val += line
		}

		switch field {
		case "Version":
			d.Version = val
		case "Publisher":
			d.Publisher = val
		case "PublisherURL":
			d.PublisherURL = val
		case "Description":
			d.Description = val
		case "Homepage":
			d.Homepage = val
		case "License":
			d.License = val
		case "Copyright":
			d.Copyright = val
		case "ReleaseNotes":
			d.ReleaseNotes = val
		case "ReleaseNotesURL":
			d.ReleaseNotesURL = val
		case "ReleaseDate":
			d.ReleaseDate = val
		case "Tags":
			d.Tags = val
		case "InstallerType":
			d.InstallerType = val
		case "InstallerURL":
			d.InstallerURL = val
		case "Moniker":
			d.Moniker = val
		}
	}

	return d
}

func parseWingetVersions(output string) []string {
	lines := splitWingetOutputLines(output)
	var versions []string
	inVersions := false
	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "Found ") || trimmed == "Version" {
			continue
		}
		if strings.Trim(trimmed, "-") == "" {
			inVersions = true
			continue
		}
		if !inVersions {
			continue
		}
		versions = append(versions, trimmed)
	}
	return versions
}

// ── winget table parser ───────────────────────────────────────────────────────────────
//
// parseWingetTable lives in winget_table.go. It is schema-aware
// (list/upgrade/search), display-cell aware (handles CJK headers), and
// matches localised column headers via a vendored dictionary in
// winget_locales_gen.go.

// resolveTruncatedPackage substitutes the full ID for a package whose Id
// column was truncated by winget at the console width. winget renders the
// trailing characters as "…" (U+2026); without recovery, downstream calls of
// the form `winget --id <truncated> --exact` fail with 0x8a150014.
//
// Resolution is lazy: callers invoke this just before issuing a winget action
// that uses --id ... --exact, so refresh-time listings don't pay the per-row
// re-query cost. Returns the original package unchanged when idTruncated is
// false or the ID is non-canonical (MSIX/GUID/store identities can't be
// resolved this way and need a different lookup strategy).
//
// Recovery strategy: re-query winget with the truncated value as a non-exact
// --id prefix. The result set is small enough that columns auto-size to fit,
// returning the full ID. When the prefix matches more than one row, the Name
// (if intact) disambiguates.
func resolveTruncatedPackage(ctx context.Context, pkg Package) (Package, error) {
	if !pkg.idTruncated || pkg.ID == "" {
		return pkg, nil
	}
	if !shouldResolveTruncatedPackageID(pkg) {
		return pkg, nil
	}
	resolved, ok := resolvePackageID(ctx, pkg, "list")
	if !ok {
		return pkg, fmt.Errorf("could not recover full package ID for %q (winget truncated the listing)", pkg.ID)
	}
	return resolved, nil
}

func shouldResolveTruncatedPackageID(pkg Package) bool {
	return !isNonCanonical(pkg.ID)
}

const truncatedIDResolveTimeout = 3 * time.Second

func resolvePackageID(ctx context.Context, pkg Package, resolverCmd string) (Package, bool) {
	args := []string{resolverCmd, "--id", pkg.ID}
	if pkg.Source != "" {
		args = append(args, "--source", pkg.Source)
	}
	resolveCtx, cancel := context.WithTimeout(ctx, truncatedIDResolveTimeout)
	defer cancel()
	out, err := runWingetCtx(resolveCtx, args...)
	if err != nil && len(out) == 0 {
		return pkg, false
	}
	kind := tableList
	if resolverCmd == "search" {
		kind = tableSearch
	}
	candidates, parseErr := parseWingetTable(out, kind)
	if parseErr != nil {
		return pkg, false
	}
	return pickResolvedID(pkg, candidates)
}

// pickResolvedID selects the candidate whose full ID should replace the
// truncated value on pkg. Returns (pkg, false) when there's no usable match
// rather than guessing — a wrong --id would still fail under --exact, just
// with a misleading symptom.
func pickResolvedID(pkg Package, candidates []Package) (Package, bool) {
	var matches []Package
	for _, c := range candidates {
		if c.idTruncated || !strings.HasPrefix(c.ID, pkg.ID) {
			continue
		}
		matches = append(matches, c)
	}
	switch len(matches) {
	case 0:
		return pkg, false
	case 1:
		pkg.ID = matches[0].ID
		pkg.idTruncated = false
		return pkg, true
	default:
		if pkg.Name == "" || pkg.nameTruncated {
			return pkg, false
		}
		for _, m := range matches {
			if m.Name == pkg.Name {
				pkg.ID = m.ID
				pkg.idTruncated = false
				return pkg, true
			}
		}
		return pkg, false
	}
}

// -- Streaming command execution ------------------------------------

func awaitStream(args []string, outChan <-chan string, errChan <-chan error) tea.Cmd {
	return func() tea.Msg {
		line, ok := <-outChan
		if !ok {
			return streamDoneMsg{
				err:       <-errChan,
				retryArgs: args,
			}
		}
		if pct, isProgress := parseProgressSentinel(line); isProgress {
			return streamProgressMsg(pct)
		}
		return streamMsg(line)
	}
}

func sendStreamLine(ctx context.Context, out chan<- string, line string) bool {
	select {
	case out <- line:
		return true
	case <-ctx.Done():
		return false
	}
}

func runWingetStreamCtx(ctx context.Context, nonInteractive bool, args ...string) (<-chan string, <-chan error) {
	if ctx == nil {
		panic("runWingetStreamCtx: ctx is nil! args: " + strings.Join(args, " "))
	}
	outChan := make(chan string)
	errChan := make(chan error, 1)

	go func() {
		defer close(outChan)
		defer close(errChan)

		allArgs := make([]string, 0, len(args)+2)
		allArgs = append(allArgs, args...)
		if nonInteractive {
			allArgs = append(allArgs, "--disable-interactivity")
		}
		allArgs = append(allArgs, "--accept-source-agreements")
		wingetExe, pathErr := wingetExePath()
		if pathErr != nil {
			errChan <- pathErr
			return
		}
		cmd := exec.CommandContext(ctx, wingetExe, allArgs...)
		applyHiddenChildWindow(cmd)

		stdout, err := cmd.StdoutPipe()
		if err != nil {
			errChan <- err
			return
		}
		cmd.Stderr = cmd.Stdout

		if err := cmd.Start(); err != nil {
			errChan <- err
			return
		}
		// Always reap the child process, also when scanning stops early.
		// This runs before the channels close, so it must not block for
		// good. After a cancellation the context has killed winget and Wait
		// returns. After a read error winget is still running with nobody
		// reading its output, and would block on a full pipe for ever:
		// drain the pipe so it can finish, then reap it.
		waited := false
		defer func() {
			if waited {
				return
			}
			if ctx.Err() == nil {
				_, _ = io.Copy(io.Discard, stdout)
			}
			_ = cmd.Wait()
		}()

		var rawOutput strings.Builder
		scanner := bufio.NewScanner(stdout)
		scanner.Buffer(make([]byte, 0, 64*1024), 1024*1024)
		scanner.Split(splitCRorLF)
		for scanner.Scan() {
			rawLine := scanner.Text()
			rawOutput.WriteString(rawLine)
			rawOutput.WriteByte('\n')

			// Emit progress update first (before filtering the line out).
			if pct, ok := extractProgressPercent(rawLine); ok {
				if !sendStreamLine(ctx, outChan, progressLineSentinel(pct)) {
					errChan <- fmt.Errorf("cancelled")
					return
				}
			}

			lines := streamWingetOutputLines(rawLine)
			for _, line := range lines {
				if !sendStreamLine(ctx, outChan, line) {
					errChan <- fmt.Errorf("cancelled")
					return
				}
			}
		}
		if scanErr := scanner.Err(); scanErr != nil {
			if ctx.Err() != nil {
				errChan <- fmt.Errorf("cancelled")
			} else {
				errChan <- scanErr
			}
			return
		}

		waited = true
		waitErr := cmd.Wait()
		if ctx.Err() != nil {
			errChan <- fmt.Errorf("cancelled")
			return
		}
		if waitErr != nil {
			errChan <- friendlyWingetError(waitErr, "", rawOutput.String())
			return
		}
		errChan <- nil
	}()

	return outChan, errChan
}

// upfrontHelperAllowed reports whether a silent action may go straight to the
// elevated helper. When elevation runs as another account (Administrator
// protection, over-the-shoulder UAC) only explicit machine scope may: that
// account cannot see the user's per-user installs, and whatever per-user
// state it installs lands in its own profile, invisible to the user.
func upfrontHelperAllowed(eff Settings, separate bool) bool {
	return !separate || eff.Scope == ScopeMachine
}

// retryHelperAllowed reports whether an action that failed with a confirmed
// requires-admin error may retry through the helper. Such failures are
// machine-scope by nature (their ARP entries live in HKLM, visible to both
// accounts), so only explicit user scope stays off another account's helper.
func retryHelperAllowed(eff Settings, separate bool) bool {
	return !separate || eff.Scope != ScopeUser
}

// actionWingetStream is the non-elevated runner behind the smart action
// route: the seam tests replace to assert routing without spawning winget.
var actionWingetStream = runWingetStreamCtx

// runActionSmartStreamCtxFor runs a winget action with the auto-elevation
// routes, with eff — the package's effective settings — deciding them.
func runActionSmartStreamCtxFor(ctx context.Context, eff Settings, args ...string) (<-chan string, <-chan error) {
	// When silent mode + auto-elevate are both on and we're not already
	// elevated, run everything through the elevated helper upfront.
	// This avoids UAC popups from installers that elevate themselves
	// (e.g. MSI packages with ElevationRequirement: elevatesSelf).
	var note string
	if eff.InstallMode == ModeSilent && eff.AutoElevate && !isElevated() {
		allowed := func(separate bool) bool { return upfrontHelperAllowed(eff, separate) }
		out, errCh, initErr := globalElevator.runCommandElevatedIf(ctx, allowed, args...)
		if initErr == nil {
			return out, errCh
		}
		// Helper failed to start, or elevation runs as another account
		// this action must not use — run without elevation, and say so.
		note = fallbackNote(ctx, initErr)
	}
	return runWithElevationRetry(ctx, eff, note, args...)
}

// fallbackNote is the line saying an action runs without elevation because
// the upfront helper failed — "" after a cancel, and "" when the route was
// refused because elevation runs as another account: that is routing, not a
// failure (the action still retries elevated on a requires-admin error, and
// doctor says how this PC elevates), and a line on every action is noise.
func fallbackNote(ctx context.Context, initErr error) string {
	if ctx.Err() != nil || errors.Is(initErr, errHelperOtherAccount) {
		return ""
	}
	return noteElevation(ctx, runningUnelevatedPrefix+initErr.Error())
}

// runningUnelevatedPrefix starts fallbackNote's line; the results modal keys
// on it to always show the note.
const runningUnelevatedPrefix = "Running without elevation: "

// runWithElevationRetry runs a winget action without elevation and, when it
// fails for lack of admin rights and eff allows it, retries it through the
// helper. A non-empty note is the first output line.
func runWithElevationRetry(ctx context.Context, eff Settings, note string, args ...string) (<-chan string, <-chan error) {
	// Try running normally (non-elevated)
	outChan, errChan := actionWingetStream(ctx, false, args...)

	// Create a proxy channel so we can switch to elevated if needed
	proxyOut := make(chan string)
	proxyErr := make(chan error, 1)

	go func() {
		defer close(proxyOut)
		defer close(proxyErr)

		if note != "" {
			if !sendStreamLine(ctx, proxyOut, note) {
				proxyErr <- fmt.Errorf("cancelled")
				return
			}
		}
		var lines []string
		for line := range outChan {
			lines = append(lines, line)
			if !sendStreamLine(ctx, proxyOut, line) {
				proxyErr <- fmt.Errorf("cancelled")
				return
			}
		}

		err := <-errChan
		allowed := func(separate bool) bool { return retryHelperAllowed(eff, separate) }
		if err != nil && requiresElevation(err, strings.Join(lines, "\n")) && !isElevated() && eff.AutoElevate &&
			allowed(globalElevator.separateAccount()) {
			if !sendStreamLine(ctx, proxyOut, "Elevation required. Requesting...") {
				proxyErr <- fmt.Errorf("cancelled")
				return
			}
			eOut, eErr, initErr := globalElevator.runCommandElevatedIf(ctx, allowed, args...)
			if initErr != nil {
				_ = sendStreamLine(ctx, proxyOut, noteElevation(ctx, fmt.Sprintf("Automatic elevation failed: %v", initErr)))
				proxyErr <- err
				return
			}
			for line := range eOut {
				if !sendStreamLine(ctx, proxyOut, line) {
					proxyErr <- fmt.Errorf("cancelled")
					return
				}
			}
			proxyErr <- <-eErr
			return
		}
		proxyErr <- err
	}()

	return proxyOut, proxyErr
}

// elevateRuleSkippedNote explains why a per-package elevate=true rule did not
// elevate: the helper would run as another account.
const elevateRuleSkippedNote = "Not elevating despite elevate=true: elevation here runs as a different account; set scope=machine on this rule to elevate."

// runActionStreamForPackage runs one install/upgrade/uninstall with the
// package's rules deciding elevation: a user-scope package (rule, setting or
// portable install) or an elevate=false rule never starts elevation, and is
// refused outright when WinTUI itself runs elevated and the package is
// user-scope; an elevate=true rule elevates upfront.
func runActionStreamForPackage(ctx context.Context, action retryOp, pkgID, source string, args ...string) (<-chan string, <-chan error) {
	settings := currentSettings()
	if err := elevationRefusalCheck(settings, action, pkgID, source); err != nil {
		return closedStringChan(), errChanWith(err)
	}
	if noElevationReason(settings, action, pkgID, source) != "" {
		return actionWingetStream(ctx, false, args...)
	}
	eff := settings.effectiveSettings(pkgID, source)
	if elev := settings.packageElevateOverride(pkgID, source); elev != nil && *elev && !isElevated() {
		// elevate=true means "me, with admin rights". When elevation runs as
		// another account that only holds for machine scope; anything else
		// would land in that account's profile, so the action runs as the
		// user and says why.
		allowed := func(separate bool) bool { return upfrontHelperAllowed(eff, separate) }
		out, errCh, initErr := globalElevator.runCommandElevatedIf(ctx, allowed, args...)
		if initErr == nil {
			return out, errCh
		}
		var note string
		if errors.Is(initErr, errHelperOtherAccount) {
			note = noteElevation(ctx, elevateRuleSkippedNote)
		} else {
			note = fallbackNote(ctx, initErr)
		}
		return runWithElevationRetry(ctx, eff, note, args...)
	}
	return runActionSmartStreamCtxFor(ctx, eff, args...)
}

// runForcedElevated runs an explicit elevated retry (Ctrl+E) through the
// helper unless forcedElevationBlockReason refuses it. A refusal comes back on
// the error channel, so the batch records it as skipped.
func runForcedElevated(ctx context.Context, action retryOp, pkgID, source string, args ...string) (<-chan string, <-chan error, error) {
	settings := currentSettings()
	if reason := forcedElevationBlockReason(settings, action, pkgID, source); reason != "" {
		return closedStringChan(), errChanWith(refuseForcedElevation(reason)), nil
	}
	eff := settings.effectiveSettings(pkgID, source)
	allowed := func(separate bool) bool { return retryHelperAllowed(eff, separate) }
	out, errCh, initErr := globalElevator.runCommandElevatedIf(ctx, allowed, args...)
	if errors.Is(initErr, errHelperOtherAccount) {
		return closedStringChan(), errChanWith(refuseForcedElevation(otherAccountReason)), nil
	}
	return out, errCh, initErr
}

func installPackageStreamCtx(ctx context.Context, pkg Package, version string) ([]string, <-chan string, <-chan error) {
	resolved, err := resolveTruncatedPackage(ctx, pkg)
	if err != nil {
		return nil, closedStringChan(), errChanWith(err)
	}
	args := installCommandArgs(resolved.ID, resolved.Source, version)
	out, errCh := runActionStreamForPackage(ctx, retryOpInstall, resolved.ID, resolved.Source, args...)
	return args, out, errCh
}

func installPackageElevatedStreamCtx(ctx context.Context, pkg Package, version string) ([]string, <-chan string, <-chan error, error) {
	resolved, err := resolveTruncatedPackage(ctx, pkg)
	if err != nil {
		return nil, closedStringChan(), errChanWith(err), nil
	}
	args := installCommandArgs(resolved.ID, resolved.Source, version)
	out, errCh, initErr := runForcedElevated(ctx, retryOpInstall, resolved.ID, resolved.Source, args...)
	return args, out, errCh, initErr
}

func upgradePackageStreamCtx(ctx context.Context, pkg Package, version string) ([]string, <-chan string, <-chan error) {
	resolved, err := resolveTruncatedPackage(ctx, pkg)
	if err != nil {
		return nil, closedStringChan(), errChanWith(err)
	}
	args := upgradeCommandArgs(resolved.ID, resolved.Source, version)
	out, errCh := runActionStreamForPackage(ctx, retryOpUpgrade, resolved.ID, resolved.Source, args...)
	return args, out, errCh
}

func upgradePackageElevatedStreamCtx(ctx context.Context, pkg Package, version string) ([]string, <-chan string, <-chan error, error) {
	resolved, err := resolveTruncatedPackage(ctx, pkg)
	if err != nil {
		return nil, closedStringChan(), errChanWith(err), nil
	}
	args := upgradeCommandArgs(resolved.ID, resolved.Source, version)
	out, errCh, initErr := runForcedElevated(ctx, retryOpUpgrade, resolved.ID, resolved.Source, args...)
	return args, out, errCh, initErr
}

// closedStringChan returns an immediately-closed string channel, used by the
// stream wrappers when truncated-ID resolution fails so consumers see a clean
// EOF on stdout while reading the surfaced error from errChan.
func closedStringChan() <-chan string {
	c := make(chan string)
	close(c)
	return c
}

// errChanWith returns a buffered error channel pre-loaded with err and closed,
// so callers receive the error on a single select/range without blocking.
func errChanWith(err error) <-chan error {
	c := make(chan error, 1)
	c <- err
	close(c)
	return c
}

func uninstallPackageStreamCtx(ctx context.Context, pkg Package, allVersions bool) ([]string, <-chan string, <-chan error) {
	resolved, err := resolveTruncatedPackage(ctx, pkg)
	if err != nil {
		return nil, closedStringChan(), errChanWith(err)
	}
	pkg = resolved
	purgeOnUninstall := currentSettings().PurgeOnUninstall
	args := uninstallCommandArgs(pkg, purgeOnUninstall, allVersions)
	outChan := make(chan string)
	errChan := make(chan error, 1)

	go func() {
		defer close(outChan)
		defer close(errChan)

		runAttempt := func(includePurge bool) (string, error, bool) {
			streamOut, streamErr := runActionStreamForPackage(ctx, retryOpUninstall, pkg.ID, pkg.Source, uninstallCommandArgs(pkg, includePurge, allVersions)...)
			var lines []string
			for line := range streamOut {
				lines = append(lines, line)
				select {
				case outChan <- line:
				case <-ctx.Done():
					errChan <- fmt.Errorf("cancelled")
					return "", fmt.Errorf("cancelled"), true
				}
			}
			err := <-streamErr
			return strings.Join(lines, "\n"), err, false
		}

		output, err, aborted := runAttempt(purgeOnUninstall)
		if aborted {
			return
		}
		if shouldRetryUninstallWithoutPurge(err, output) {
			select {
			case outChan <- "Retrying without purge...":
			case <-ctx.Done():
				errChan <- fmt.Errorf("cancelled")
				return
			}
			_, err, aborted = runAttempt(false)
			if aborted {
				return
			}
		}
		errChan <- err
	}()

	return args, outChan, errChan
}

func uninstallPackageElevatedStreamCtx(ctx context.Context, pkg Package, allVersions bool) ([]string, <-chan string, <-chan error, error) {
	resolved, err := resolveTruncatedPackage(ctx, pkg)
	if err != nil {
		return nil, closedStringChan(), errChanWith(err), nil
	}
	pkg = resolved
	purgeOnUninstall := currentSettings().PurgeOnUninstall
	args := uninstallCommandArgs(pkg, purgeOnUninstall, allVersions)
	outChan := make(chan string)
	errChan := make(chan error, 1)
	go func() {
		defer close(outChan)
		defer close(errChan)

		runAttempt := func(includePurge bool) (string, error, error, bool) {
			streamOut, streamErr, initErr := runForcedElevated(ctx, retryOpUninstall, pkg.ID, pkg.Source, uninstallCommandArgs(pkg, includePurge, allVersions)...)
			if initErr != nil {
				return "", nil, initErr, false
			}
			var lines []string
			for line := range streamOut {
				lines = append(lines, line)
				if !sendStreamLine(ctx, outChan, line) {
					errChan <- fmt.Errorf("cancelled")
					return "", fmt.Errorf("cancelled"), nil, true
				}
			}
			err, ok := <-streamErr
			if !ok {
				err = nil
			}
			return strings.Join(lines, "\n"), err, nil, false
		}

		output, err, initErr, aborted := runAttempt(purgeOnUninstall)
		if aborted {
			return
		}
		if initErr != nil {
			errChan <- initErr
			return
		}
		if shouldRetryUninstallWithoutPurge(err, output) {
			if !sendStreamLine(ctx, outChan, "Retrying without purge...") {
				errChan <- fmt.Errorf("cancelled")
				return
			}
			_, err, initErr, aborted = runAttempt(false)
			if aborted {
				return
			}
			if initErr != nil {
				errChan <- initErr
				return
			}
		}
		errChan <- err
	}()

	return args, outChan, errChan, nil
}
