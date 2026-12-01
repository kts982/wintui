package main

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sys/windows"
)

const (
	selfUpdateHelperPrefix = "wintui-self-update-"
	selfUpdateScriptPrefix = "handoff-"
	selfUpdateLogName      = "wintui-self-update.log"
	selfUpdateManifestName = "rehearsal-manifest.txt"

	startupSelfUpdateCheckTimeout = 8 * time.Second
)

var (
	// selfPackageID is a var rather than a const so canary rehearsal builds can
	// override it with ldflags without changing production code paths.
	selfPackageID = "kts982.WinTUI"

	currentExecutablePath = os.Executable
	evalSymlinksPath      = filepath.EvalSymlinks
	userCacheDirPath      = os.UserCacheDir
	startSelfUpdateHost   = startSelfUpdateScriptHost
	runSelfUpdateCheckCtx = runWingetCtx

	// hideWingetChildWindow, when true, hides the console window spawned by
	// child processes (winget.exe). This is used by the elevated helper which
	// streams output back to the TUI instead of owning a visible console.
	hideWingetChildWindow bool
)

// applyHiddenChildWindow configures a command to run without a visible
// console window. Called by runWingetStreamCtx when hideWingetChildWindow
// is set.
func applyHiddenChildWindow(cmd *exec.Cmd) {
	if !hideWingetChildWindow {
		return
	}
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	cmd.SysProcAttr.CreationFlags |= windows.CREATE_NO_WINDOW
	cmd.SysProcAttr.HideWindow = true
}

func isSelfPackageID(id string) bool {
	return strings.EqualFold(strings.TrimSpace(id), selfPackageID)
}

func isSelfUpgradeBatchItem(item batchItem) bool {
	return item.action == retryOpUpgrade && isSelfPackageID(item.item.pkg.ID) && isRunningInstalledWinTUI()
}

func startSelfUpgradeHandoff(source, version string) error {
	if !isRunningInstalledWinTUI() {
		return fmt.Errorf("self-upgrade requires the installed WinTUI binary")
	}

	wingetArgs := selfUpgradeCommandArgs(source, version)
	script, err := buildSelfUpdateScript(os.Getpid(), wingetArgs)
	if err != nil {
		return err
	}

	cmd, err := newInlinePowerShellCmd(selfUpdateWindowStyle, script)
	if err != nil {
		return err
	}
	// Log the winget command before launch: if the inline host dies before the
	// script's own "winget start" log line, this is the only record of what
	// was attempted (the pre-v2.11.2 script file used to serve that role).
	appendSelfUpdateLogf("launching inline handoff: winget %s", strings.Join(wingetArgs, " "))
	if err := startSelfUpdateHost(cmd); err != nil {
		return err
	}
	clearSelfUpgradeManifestOverride()
	return nil
}

func maybeStartStartupSelfUpdate() (bool, error) {
	if !appSettings.AutoSelfUpdate || !isRunningInstalledWinTUI() {
		return false, nil
	}

	pkg, ok := startupSelfUpdateAvailable()
	if !ok {
		return false, nil
	}

	source := pkg.Source
	if strings.TrimSpace(source) == "" {
		source = "winget"
	}
	appendSelfUpdateLogf("startup self-update available: %s %s -> %s", pkg.ID, pkg.Version, pkg.Available)
	if err := startSelfUpgradeHandoff(source, ""); err != nil {
		return false, err
	}
	return true, nil
}

func startupSelfUpdateAvailable() (Package, bool) {
	ctx, cancel := context.WithTimeout(context.Background(), startupSelfUpdateCheckTimeout)
	defer cancel()

	out, err := runSelfUpdateCheckCtx(ctx, "list", "--upgrade-available", "--id", selfPackageID, "--exact", "--source", "winget")
	if err != nil && strings.TrimSpace(out) == "" {
		appendSelfUpdateLogf("startup self-update check skipped: %v", err)
		return Package{}, false
	}

	// `winget list --upgrade-available` returns the same Available column as
	// `winget upgrade`, so parse it as an upgrade table.
	pkgs, parseErr := parseWingetTable(out, tableUpgrade)
	if parseErr != nil {
		appendSelfUpdateLogf("startup self-update parse skipped: %v", parseErr)
		return Package{}, false
	}
	for _, pkg := range pkgs {
		if isSelfPackageID(pkg.ID) && strings.TrimSpace(pkg.Available) != "" {
			return pkg, true
		}
	}
	return Package{}, false
}

// upgradeSelf drives `wintui upgrade --self`: an explicit, user-initiated
// self-upgrade from the CLI. Unlike maybeStartStartupSelfUpdate it does NOT
// gate on appSettings.AutoSelfUpdate (the user asked for it directly), but it
// still requires the winget-installed binary — the PowerShell handoff replaces
// the running exe, which only works for a managed install. A dev/portable build
// gets a clear message and exit 0.
//
// On success the handoff is spawned and this process must exit so winget can
// replace the binary, mirroring the startup self-update flow.
func upgradeSelf(out io.Writer) error {
	if !isRunningInstalledWinTUI() {
		fmt.Fprintf(out, "WinTUI self-upgrade is only available for the winget-installed build.\n"+
			"This looks like a dev or portable build — run `winget upgrade %s` if you installed it another way.\n", selfPackageID)
		return nil
	}

	pkg, ok := startupSelfUpdateAvailable()
	if !ok {
		fmt.Fprintln(out, "WinTUI is already up to date.")
		return nil
	}

	source := pkg.Source
	if strings.TrimSpace(source) == "" {
		source = "winget"
	}
	fmt.Fprintf(out, "WinTUI %s → %s available.\n", pkg.Version, pkg.Available)
	if err := startSelfUpgradeHandoff(source, ""); err != nil {
		return fmt.Errorf("could not start self-upgrade handoff: %w", err)
	}
	// The process exits after the handoff, so the outcome isn't observable here —
	// record it as pending; the handoff completes the upgrade after restart.
	_, _ = historyRecordFn(newHistoryRecord(historyTriggerCLISelf, []historyItem{{
		ID:          selfPackageID,
		Name:        "WinTUI",
		Source:      source,
		Action:      historyActionUpgrade,
		FromVersion: pkg.Version,
		ToVersion:   pkg.Available,
		Status:      historyStatusPending,
		Notes:       "self-upgrade handoff started; completes after restart",
	}}))
	fmt.Fprintf(out, "Closing now so winget can upgrade %s.\nStart wintui again after the upgrade completes.\nLog: %s\n",
		selfPackageID, selfUpdateLogPath())
	return nil
}

func runUpgradeSelf() error {
	return upgradeSelf(os.Stdout)
}

func powerShellHostArgs(script string) []string {
	return inlinePowerShellHostArgs(selfUpdateWindowStyle, script)
}

func buildSelfUpdateScript(parentPID int, wingetArgs []string) (string, error) {
	// Fail closed: the handoff replaces the running binary with elevated
	// winget, so it must resolve to the same validated absolute path the TUI
	// uses — never fall back to a bare name that PowerShell would re-resolve
	// off PATH (that would undo the absolute-path hardening at the most
	// sensitive moment).
	wingetExe, err := selfUpdateWingetResolver()
	if err != nil {
		return "", fmt.Errorf("cannot start self-upgrade: %w; reinstall winget (App Installer) from the Microsoft Store or repair its WindowsApps execution alias", err)
	}
	return renderSelfUpdateScript(parentPID, wingetExe, wingetArgs), nil
}

// selfUpdateWingetResolver is the seam tests override so the handoff path can
// be exercised without winget installed. Production resolves and validates
// winget's absolute path.
var selfUpdateWingetResolver = wingetExePath

func renderSelfUpdateScript(parentPID int, wingetExe string, wingetArgs []string) string {
	var b strings.Builder

	fmt.Fprintf(&b, "$ParentPid = %d\n", parentPID)
	fmt.Fprintf(&b, "$LogPath = %s\n", quotePowerShellLiteral(selfUpdateLogPath()))
	fmt.Fprintf(&b, "$CachePath = %s\n", quotePowerShellLiteral(diskCachePath()))
	fmt.Fprintf(&b, "$WingetExe = %s\n", quotePowerShellLiteral(wingetExe))
	b.WriteString("$WingetArgs = @(\n")
	for i, arg := range wingetArgs {
		suffix := ","
		if i == len(wingetArgs)-1 {
			suffix = ""
		}
		fmt.Fprintf(&b, "  %s%s\n", quotePowerShellLiteral(arg), suffix)
	}
	b.WriteString(")\n")
	b.WriteString(`
$ErrorActionPreference = 'Stop'

function Write-Log([string]$Message) {
  $timestamp = Get-Date -Format o
  Add-Content -Path $LogPath -Value "$timestamp $Message"
}

Write-Log ("handoff start parent={0}" -f $ParentPid)

if ($ParentPid -gt 0) {
  $parentProc = Get-Process -Id $ParentPid -ErrorAction SilentlyContinue
  if ($null -eq $parentProc) {
    Write-Log "parent already exited"
  } else {
    try {
      Wait-Process -Id $ParentPid -Timeout 120 -ErrorAction Stop
    } catch {
      if ($null -eq (Get-Process -Id $ParentPid -ErrorAction SilentlyContinue)) {
        Write-Log "parent already exited"
      } else {
        Write-Log ("wait for parent timed out or failed: {0}" -f $_.Exception.Message)
        exit 1
      }
    }
  }
}

try {
  Write-Log ("winget start: {0}" -f ($WingetArgs -join ' '))
  & $WingetExe @WingetArgs
  $wingetExit = $LASTEXITCODE
  if ($wingetExit -ne 0) {
    throw "winget exited with code $wingetExit"
  }
  Write-Log "winget self-upgrade completed"
  if (Test-Path -LiteralPath $CachePath) {
    Remove-Item -LiteralPath $CachePath -Force -ErrorAction SilentlyContinue
    Write-Log "cache cleared after upgrade"
  }
  Write-Log "manual relaunch required: start wintui again"
} catch {
  Write-Log ("winget self-upgrade failed: {0}" -f $_.Exception.Message)
}
`)
	return b.String()
}

func quotePowerShellLiteral(value string) string {
	return "'" + strings.ReplaceAll(value, "'", "''") + "'"
}

func startSelfUpdateScriptHost(cmd *exec.Cmd) error {
	configureSelfUpdateScriptHost(cmd)
	return cmd.Start()
}

func configureSelfUpdateScriptHost(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{
		CreationFlags: windows.CREATE_NEW_CONSOLE,
	}
}

func cleanupStaleSelfUpdateHelpers() {
	cleanupStaleSelfUpdateExeHelpers()
	cleanupStaleSelfUpdateScripts()
	cleanupStaleSelfUpdateManifestOverride()
}

func cleanupStaleSelfUpdateExeHelpers() {
	pattern := filepath.Join(os.TempDir(), selfUpdateHelperPrefix+"*.exe")
	matches, err := filepath.Glob(pattern)
	if err != nil {
		return
	}

	currentExe, _ := currentExecutablePath()
	for _, path := range matches {
		if strings.EqualFold(path, currentExe) {
			continue
		}
		_ = os.Remove(path)
	}
}

func cleanupStaleSelfUpdateScripts() {
	// Legacy cleanup for script-file handoffs created by WinTUI versions before
	// v2.11.2. Keep this for at least two releases after the inline transition.
	baseDir, err := userCacheDirPath()
	if err != nil || strings.TrimSpace(baseDir) == "" {
		return
	}
	dir := filepath.Join(baseDir, "wintui", "self-update")
	if _, err := os.Stat(dir); err != nil {
		return
	}
	pattern := filepath.Join(dir, selfUpdateScriptPrefix+"*.ps1")
	matches, err := filepath.Glob(pattern)
	if err != nil {
		return
	}
	for _, path := range matches {
		_ = os.Remove(path)
	}
}

func cleanupStaleSelfUpdateManifestOverride() {
	path := selfUpdateManifestOverridePath()
	info, err := os.Stat(path)
	if err != nil || info.IsDir() {
		return
	}
	if time.Since(info.ModTime()) > 24*time.Hour || loadSelfUpgradeManifestOverride() == "" {
		_ = os.Remove(path)
	}
}

func selfUpdateStateDir() string {
	baseDir, err := userCacheDirPath()
	if err != nil || strings.TrimSpace(baseDir) == "" {
		baseDir = os.TempDir()
	}
	dir := filepath.Join(baseDir, "wintui", "self-update")
	recordStateDirResult("self-update dir", os.MkdirAll(dir, 0755))
	return dir
}

func selfUpdateLogPath() string {
	return filepath.Join(selfUpdateStateDir(), selfUpdateLogName)
}

func selfUpdateManifestOverridePath() string {
	return filepath.Join(selfUpdateStateDir(), selfUpdateManifestName)
}

func appendSelfUpdateLogf(format string, args ...any) {
	f, err := os.OpenFile(selfUpdateLogPath(), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0644)
	if err != nil {
		return
	}
	defer f.Close()
	_, _ = fmt.Fprintf(f, "%s %s\n", time.Now().Format(time.RFC3339), fmt.Sprintf(format, args...))
}

func selfUpgradeCommandArgs(source, version string) []string {
	if manifestPath := loadSelfUpgradeManifestOverride(); manifestPath != "" {
		return selfUpgradeManifestArgs(manifestPath)
	}

	args := upgradeCommandArgs(selfPackageID, source, version)
	if !containsArg(args, "--accept-source-agreements") {
		args = append(args, "--accept-source-agreements")
	}
	if !containsArg(args, "--force") {
		args = append(args, "--force")
	}
	return args
}

func selfUpgradeManifestArgs(manifestPath string) []string {
	args := []string{
		"upgrade",
		"--manifest", manifestPath,
		"--accept-package-agreements",
		"--disable-interactivity",
	}
	if !containsArg(args, "--force") {
		args = append(args, "--force")
	}
	return args
}

func loadSelfUpgradeManifestOverride() string {
	if !rehearsalMode {
		return ""
	}
	data, err := os.ReadFile(selfUpdateManifestOverridePath())
	if err != nil {
		return ""
	}

	manifestPath := strings.TrimSpace(string(data))
	if manifestPath == "" {
		return ""
	}
	if !filepath.IsAbs(manifestPath) {
		if absPath, err := filepath.Abs(manifestPath); err == nil {
			manifestPath = absPath
		}
	}
	if _, err := os.Stat(manifestPath); err != nil {
		return ""
	}
	return manifestPath
}

func clearSelfUpgradeManifestOverride() {
	_ = os.Remove(selfUpdateManifestOverridePath())
}

func containsArg(args []string, target string) bool {
	return slices.Contains(args, target)
}

func isRunningInstalledWinTUI() bool {
	exePath, err := currentExecutablePath()
	if err != nil || strings.TrimSpace(exePath) == "" {
		return false
	}

	candidates := []string{exePath}
	if resolved, err := evalSymlinksPath(exePath); err == nil && !strings.EqualFold(resolved, exePath) {
		candidates = append(candidates, resolved)
	}

	return slices.ContainsFunc(candidates, pathLooksLikeInstalledWinTUI)
}

func pathLooksLikeInstalledWinTUI(path string) bool {
	clean := strings.ToLower(filepath.Clean(path))
	if filepath.Base(clean) != "wintui.exe" {
		return false
	}

	linksPatterns := []string{
		strings.ToLower(filepath.Join("microsoft", "winget", "links", "wintui.exe")),
		strings.ToLower(filepath.Join("winget", "links", "wintui.exe")),
	}
	for _, pattern := range linksPatterns {
		if strings.HasSuffix(clean, pattern) {
			return true
		}
	}

	packagePatterns := []string{
		strings.ToLower(filepath.Join("microsoft", "winget", "packages", selfPackageID+"_")),
		strings.ToLower(filepath.Join("winget", "packages", selfPackageID+"_")),
	}
	for _, pattern := range packagePatterns {
		if strings.Contains(clean, pattern) {
			return true
		}
	}

	return false
}
