package main

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"
	"unsafe"

	"charm.land/bubbles/v2/key"
	"charm.land/bubbles/v2/spinner"
	"charm.land/lipgloss/v2"

	tea "charm.land/bubbletea/v2"
)

// ── Health check data ──────────────────────────────────────────────

type healthReport struct {
	Checks []healthCheck `json:"checks"`
}

type healthCheck struct {
	Check          string `json:"check"`
	Status         string `json:"status"` // PASS, WARN, FAIL, INFO
	Details        string `json:"details"`
	Recommendation string `json:"recommendation,omitempty"`
}

// ── Run all checks ─────────────────────────────────────────────────

// runHealthcheck is the slim TUI Health-tab default — readiness only,
// all rows read from cached data or cheap syscalls.
func runHealthcheck() (healthReport, error) {
	return runDoctorReport(false, false), nil
}

// runDoctorReport is the shared engine behind both the TUI Health tab and
// `wintui doctor`. The slim 7-row default always runs; full=true re-adds
// the verbose system-diagnostics rows (RAM, Defender, internet ping, extra
// drives, OS/uptime, PATH, Windows PowerShell). devTools=true appends the
// developer-tools detection group.
func runDoctorReport(full, devTools bool) healthReport {
	checks := []healthCheck{
		checkWinTUI(),
		checkWingetTool(),
		checkSources(),
		checkUpdates(),
		checkPrivileges(),
		checkSystemDrive(),
		checkSettingsSummary(),
		checkThemeSummary(),
		checkWingetMCP(),
		checkStateDirs(),
	}
	if full {
		checks = append(checks, checkHostInfo(), checkUptime(), checkRAM())
		checks = append(checks, checkExtraDrives()...)
		checks = append(checks, checkDefender(), checkInternet(), checkPathLength(), checkWindowsPowerShell())
	}
	if devTools {
		checks = append(checks, checkDevTools()...)
	}
	return healthReport{Checks: checks}
}

// ── Check implementations ─────────────────────────────────────────

var (
	configDirWriteableFn = isConfigDirWriteable
	doctorWingetPathFn   = resolveWingetPath
)

func checkWinTUI() healthCheck {
	exePath, _ := currentExecutablePath()
	mode := "dev build"
	if exePath != "" && pathLooksLikeInstalledWinTUI(exePath) {
		mode = "installed"
	}
	writeable := configDirWriteableFn()
	configState := "config writeable"
	status := "PASS"
	rec := ""
	if !writeable {
		configState = "config NOT writeable"
		status = "WARN"
		rec = "Check permissions on the WinTUI config directory (%APPDATA%\\wintui) so settings and history can be saved."
	}
	versionLabel := "v" + version
	if version == "dev" {
		versionLabel = "dev"
	}
	return healthCheck{
		Check:          "WinTUI",
		Status:         status,
		Details:        fmt.Sprintf("%s · %s · %s", versionLabel, mode, configState),
		Recommendation: rec,
	}
}

func checkWingetTool() healthCheck {
	path, err := doctorWingetPathFn()
	if err != nil {
		details := "Not found"
		rec := "Install App Installer from Microsoft Store."
		if strings.Contains(err.Error(), "refusing winget") {
			details = err.Error()
			rec = "Remove the untrusted winget binary from PATH so WindowsApps winget is resolved."
		}
		return healthCheck{
			Check:          "winget",
			Status:         "FAIL",
			Details:        details,
			Recommendation: rec,
		}
	}
	rawOut, runErr := cmdOutputErr(path, "--version")
	ver := strings.TrimSpace(rawOut)
	if i := strings.IndexByte(ver, '\n'); i > 0 {
		ver = strings.TrimSpace(ver[:i])
	}
	if runErr != nil {
		// Shim exists on PATH but cannot execute — broken WindowsApps
		// app-execution alias, missing App Installer registration, etc.
		// Surfacing this as FAIL is the whole point of having the check.
		detail := "winget --version failed: " + runErr.Error()
		if ver != "" {
			detail += " · output: " + ver
		}
		return healthCheck{
			Check:          "winget",
			Status:         "FAIL",
			Details:        detail,
			Recommendation: "Reinstall App Installer from Microsoft Store, or check the WindowsApps execution alias for winget.",
		}
	}
	if ver == "" {
		ver = "detected"
	}
	return healthCheck{Check: "winget", Status: "PASS", Details: ver}
}

func checkSources() healthCheck {
	source := currentSettings().Source
	if source == "" {
		source = "all"
	}
	upgAt := cache.getUpgradeableSavedAt()
	if upgAt.IsZero() {
		return healthCheck{
			Check:   "Sources",
			Status:  "INFO",
			Details: fmt.Sprintf("%s · no cached scan yet", source),
		}
	}
	return healthCheck{
		Check:   "Sources",
		Status:  "PASS",
		Details: fmt.Sprintf("%s · last winget scan %s ago", source, humanDuration(time.Since(upgAt))),
	}
}

func checkUpdates() healthCheck {
	upgradeable := cache.getUpgradeableRaw()
	upgAt := cache.getUpgradeableSavedAt()
	if upgradeable == nil || upgAt.IsZero() {
		return healthCheck{
			Check:   "Updates",
			Status:  "INFO",
			Details: "no cached upgrade scan yet",
		}
	}
	plan := planUpgrades(upgradeable, currentSettings())
	return healthCheck{
		Check:  "Updates",
		Status: "PASS",
		Details: fmt.Sprintf("%d visible · %d auto · %d held · cached %s ago",
			len(plan.Visible), len(plan.Auto), len(plan.Held), humanDuration(time.Since(upgAt))),
	}
}

func checkPrivileges() healthCheck {
	role := "Standard User"
	if isElevated() {
		role = "Administrator"
	}
	autoElev := "off"
	if currentSettings().AutoElevate {
		autoElev = "on"
	}
	details := fmt.Sprintf("%s · Auto Elevate %s", role, autoElev)
	// Unelevated only: the prediction reads the linked token, which an
	// elevated process may not have.
	if !isElevated() && globalElevator.separateAccount() {
		details += " · elevation runs as a different account (per-user packages stay unelevated)"
	}
	return healthCheck{
		Check:   "Privileges",
		Status:  "PASS",
		Details: details,
	}
}

func checkSystemDrive() healthCheck {
	drive := strings.TrimSuffix(os.Getenv("SystemDrive"), `\`)
	if drive == "" {
		drive = "C:"
	}
	return checkDiskSpace(drive)
}

func checkSettingsSummary() healthCheck {
	settings := currentSettings()
	// Enum vocabulary comes from the settings registry (the same table
	// `wintui config` speaks), so "" renders as default / all here exactly as
	// it does there — no hand-rolled mapping to drift.
	check := healthCheck{
		Check:  "Settings",
		Status: "INFO",
		Details: fmt.Sprintf("Auto Elevate: %s · Self Update: %s · Action Mode: %s · Source: %s",
			onOff(settings.AutoElevate), onOff(settings.AutoSelfUpdate),
			settingCLIValue(settings, "install_mode"), settingCLIValue(settings, "source")),
	}
	if invalid := invalidStoredSettings(settings); len(invalid) > 0 {
		check.Status = "WARN"
		check.Details += " · invalid value(s) in settings.json: " + strings.Join(invalid, ", ")
		check.Recommendation = "Run \"wintui config set <key> <value>\" (or \"wintui config unset <key>\") to replace the invalid value; defaults are in effect meanwhile."
	}
	// Two-writer safety: the CLI is a routine second writer of settings.json
	// alongside a running TUI. Flag a file that changed under this process,
	// or one that did not parse, so nobody debugs "my setting didn't stick".
	if detail, rec := settingsFileWarning(); detail != "" {
		check.Status = "WARN"
		check.Details += " · " + detail
		check.Recommendation = rec
	}
	// Case-variant duplicate package rules that disagree cannot be collapsed
	// automatically; lookups still answer deterministically, but the user
	// should pick one.
	if conflicts := settings.overrideConflicts(); len(conflicts) > 0 {
		groups := make([]string, 0, len(conflicts))
		for _, g := range conflicts {
			groups = append(groups, strings.Join(g, " / "))
		}
		check.Status = "WARN"
		check.Details += " · conflicting duplicate package rules: " + strings.Join(groups, "; ")
		if check.Recommendation == "" {
			check.Recommendation = "Keep one key per package in settings.json \"packages\" (IDs are case-insensitive) and delete the others."
		}
	}
	return check
}

// checkThemeSummary reports the active palette and OSC 11 background mode as a
// neutral INFO row, so users can confirm their theme without launching the TUI.
func checkThemeSummary() healthCheck {
	settings := currentSettings()
	id := normalizeTheme(settings.Theme)
	return healthCheck{
		Check:   "Theme",
		Status:  "INFO",
		Details: fmt.Sprintf("%s · background: %s", lookupTheme(id).Label, settingCLIValue(settings, "theme_background")),
	}
}

// checkWingetMCP reports whether winget's MCP server binary
// (WindowsPackageManagerMCPServer.exe, exposed via `winget mcp`) is present, as
// a neutral INFO row. The user-facing execution alias lives under
// %LOCALAPPDATA%\Microsoft\WindowsApps\Microsoft.DesktopAppInstaller_*\ — which
// a non-elevated session CAN stat — so check that first. The package dir under
// %ProgramFiles%\WindowsApps is access-restricted (an unelevated glob there
// silently returns nothing), so it's only a fallback. Pure file-stat — no
// winget exec, no new Win32 surface.
func checkWingetMCP() healthCheck {
	var patterns []string
	if local := mcpLocalAppData(); local != "" {
		patterns = append(patterns, filepath.Join(local, "Microsoft", "WindowsApps", "Microsoft.DesktopAppInstaller_*", "WindowsPackageManagerMCPServer.exe"))
	}
	programFiles := os.Getenv("ProgramFiles")
	if programFiles == "" {
		programFiles = `C:\Program Files`
	}
	patterns = append(patterns, filepath.Join(programFiles, "WindowsApps", "Microsoft.DesktopAppInstaller_*", "WindowsPackageManagerMCPServer.exe"))

	for _, pattern := range patterns {
		matches, _ := filepath.Glob(pattern)
		// Lexically-last match is the newest package version; stat newest-down.
		for i := len(matches) - 1; i >= 0; i-- {
			if info, err := os.Stat(matches[i]); err == nil && !info.IsDir() {
				return healthCheck{
					Check:   "winget MCP",
					Status:  "INFO",
					Details: "detected (run 'winget mcp' for the client config)",
				}
			}
		}
	}
	return healthCheck{
		Check:   "winget MCP",
		Status:  "INFO",
		Details: "not found (update App Installer via the Microsoft Store)",
	}
}

// mcpLocalAppData resolves %LOCALAPPDATA% (where the winget MCP execution alias
// lives), falling back to os.UserCacheDir (which is %LocalAppData% on Windows).
func mcpLocalAppData() string {
	if local := os.Getenv("LOCALAPPDATA"); local != "" {
		return local
	}
	if dir, err := os.UserCacheDir(); err == nil {
		return dir
	}
	return ""
}

// checkStateDirs surfaces MkdirAll failures that the state-path helpers
// swallow by design (a failed dir creation otherwise shows up only as
// settings/cache silently not saving). Calling the helpers first makes the
// probe deterministic even when nothing else touched them in this process.
func checkStateDirs() healthCheck {
	_ = configPath()
	_ = diskCachePath()
	_ = selfUpdateStateDir()
	issues := stateDirErrors()
	if len(issues) == 0 {
		return healthCheck{
			Check:   "State dirs",
			Status:  "PASS",
			Details: "settings, cache, and self-update directories present",
		}
	}
	return healthCheck{
		Check:          "State dirs",
		Status:         "FAIL",
		Details:        strings.Join(issues, " · "),
		Recommendation: "Settings/cache changes are not being saved. Check permissions on the wintui config and cache directories.",
	}
}

func onOff(b bool) string {
	if b {
		return "on"
	}
	return "off"
}

// isConfigDirWriteable probes the WinTUI config directory by writing and
// removing a temp file. Used by the WinTUI readiness row.
func isConfigDirWriteable() bool {
	configDir, err := os.UserConfigDir()
	if err != nil {
		return false
	}
	dir := filepath.Join(configDir, "wintui")
	if err := os.MkdirAll(dir, 0755); err != nil {
		return false
	}
	probe, err := os.CreateTemp(dir, ".wintui-write-probe-*")
	if err != nil {
		return false
	}
	_ = probe.Close()
	_ = os.Remove(probe.Name())
	return true
}

// ── System drive disk-space check ─────────────────────────────────

func checkDiskSpace(drive string) healthCheck {
	kernel32 := syscall.NewLazyDLL("kernel32.dll")
	getDiskFreeSpaceEx := kernel32.NewProc("GetDiskFreeSpaceExW")

	root, _ := syscall.UTF16PtrFromString(drive + `\`)
	var freeBytesAvail, totalBytes, totalFreeBytes uint64
	r1, _, _ := getDiskFreeSpaceEx.Call(
		uintptr(unsafe.Pointer(root)),
		uintptr(unsafe.Pointer(&freeBytesAvail)),
		uintptr(unsafe.Pointer(&totalBytes)),
		uintptr(unsafe.Pointer(&totalFreeBytes)),
	)
	if r1 == 0 || totalBytes == 0 {
		return healthCheck{Check: "Storage", Status: "WARN", Details: drive + " · could not read disk info"}
	}
	freeGB := float64(freeBytesAvail) / (1024 * 1024 * 1024)
	totalGB := float64(totalBytes) / (1024 * 1024 * 1024)
	pctFree := (float64(freeBytesAvail) / float64(totalBytes)) * 100

	status := "PASS"
	rec := ""
	if pctFree < 5 {
		status = "FAIL"
		rec = fmt.Sprintf("Critical: only %.1f%% free on %s.", pctFree, drive)
	} else if pctFree < 15 {
		status = "WARN"
		rec = fmt.Sprintf("Low disk space on %s.", drive)
	}
	return healthCheck{
		Check:          "Storage",
		Status:         status,
		Details:        fmt.Sprintf("%s · %.0f GB free / %.0f GB (%.0f%%)", drive, freeGB, totalGB, pctFree),
		Recommendation: rec,
	}
}

// ── Utility ────────────────────────────────────────────────────────

func cmdOutput(name string, args ...string) string {
	out, _ := cmdOutputErr(name, args...)
	return out
}

// cmdOutputErr runs a command and returns the combined stdout/stderr along
// with any exec error. Use this when a non-zero exit or spawn failure should
// affect the caller's result — e.g. checkWingetTool, where a broken winget
// shim (PATH hit but execution refused) would otherwise look like a healthy
// "detected" output.
func cmdOutputErr(name string, args ...string) (string, error) {
	cmd := exec.Command(name, args...)
	var out bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &out
	err := cmd.Run()
	return out.String(), err
}

func cmdOutputTrim(name string, args ...string) string {
	return strings.TrimSpace(cmdOutput(name, args...))
}

// ── Doctor --full extras (not on the slim TUI Health tab) ─────────

func checkHostInfo() healthCheck {
	hostname, _ := os.Hostname()
	osLabel := cmdOutputTrim("cmd", "/c", "ver")
	if osLabel == "" {
		osLabel = "Windows"
	}
	return healthCheck{
		Check:   "Host",
		Status:  "INFO",
		Details: fmt.Sprintf("%s · %s", hostname, osLabel),
	}
}

func checkUptime() healthCheck {
	boot := cmdOutputTrim("powershell", "-NoProfile", "-Command",
		"(Get-CimInstance Win32_OperatingSystem).LastBootUpTime.ToString('yyyyMMddHHmmss')")
	if len(boot) < 14 {
		return healthCheck{Check: "Uptime", Status: "INFO", Details: "unknown"}
	}
	t, err := time.Parse("20060102150405", boot[:14])
	if err != nil {
		return healthCheck{Check: "Uptime", Status: "INFO", Details: "unknown"}
	}
	return healthCheck{
		Check:   "Uptime",
		Status:  "INFO",
		Details: time.Since(t).Truncate(time.Minute).String(),
	}
}

func checkRAM() healthCheck {
	type memoryStatusEx struct {
		Length               uint32
		MemoryLoad           uint32
		TotalPhys            uint64
		AvailPhys            uint64
		TotalPageFile        uint64
		AvailPageFile        uint64
		TotalVirtual         uint64
		AvailVirtual         uint64
		AvailExtendedVirtual uint64
	}
	kernel32 := syscall.NewLazyDLL("kernel32.dll")
	globalMemoryStatusEx := kernel32.NewProc("GlobalMemoryStatusEx")

	var mem memoryStatusEx
	mem.Length = uint32(unsafe.Sizeof(mem))
	r1, _, _ := globalMemoryStatusEx.Call(uintptr(unsafe.Pointer(&mem)))
	if r1 == 0 || mem.TotalPhys == 0 {
		return healthCheck{Check: "RAM", Status: "WARN", Details: "Could not determine"}
	}
	totalGB := float64(mem.TotalPhys) / (1024 * 1024 * 1024)
	freeGB := float64(mem.AvailPhys) / (1024 * 1024 * 1024)
	pctFree := (freeGB / totalGB) * 100
	status := "PASS"
	rec := ""
	if pctFree < 10 {
		status = "WARN"
		rec = "Low available memory. Close unused applications."
	}
	return healthCheck{
		Check:          "RAM",
		Status:         status,
		Details:        fmt.Sprintf("%.1f GB free / %.1f GB (%.0f%%)", freeGB, totalGB, pctFree),
		Recommendation: rec,
	}
}

// checkExtraDrives returns one disk row per fixed drive, excluding the system
// drive (which is always part of the slim default).
func checkExtraDrives() []healthCheck {
	systemDrive := strings.TrimSuffix(os.Getenv("SystemDrive"), `\`)
	if systemDrive == "" {
		systemDrive = "C:"
	}
	systemDrive = strings.ToUpper(systemDrive)
	var out []healthCheck
	for _, d := range getFixedDrives() {
		if strings.EqualFold(d, systemDrive) {
			continue
		}
		row := checkDiskSpace(d)
		row.Check = "Drive " + d
		out = append(out, row)
	}
	return out
}

func checkDefender() healthCheck {
	out := cmdOutputTrim("powershell", "-NoProfile", "-Command",
		"(Get-MpComputerStatus).RealTimeProtectionEnabled")
	switch strings.ToLower(strings.TrimSpace(out)) {
	case "true":
		return healthCheck{Check: "Defender", Status: "PASS", Details: "Real-time protection enabled"}
	case "false":
		return healthCheck{
			Check: "Defender", Status: "WARN", Details: "Real-time protection disabled",
			Recommendation: "Consider enabling Windows Defender.",
		}
	default:
		return healthCheck{Check: "Defender", Status: "WARN", Details: "Could not determine status"}
	}
}

func checkInternet() healthCheck {
	cmd := exec.Command("ping", "-n", "1", "-w", "3000", "8.8.8.8")
	if err := cmd.Run(); err != nil {
		return healthCheck{
			Check:          "Internet",
			Status:         "WARN",
			Details:        "No connectivity",
			Recommendation: "Check your network connection. winget requires internet access.",
		}
	}
	return healthCheck{Check: "Internet", Status: "PASS", Details: "Connected"}
}

func checkPathLength() healthCheck {
	pathVal := os.Getenv("PATH")
	length := len(pathVal)
	entries := len(strings.Split(pathVal, ";"))
	status := "PASS"
	rec := ""
	if length > 7000 {
		status = "WARN"
		rec = "PATH is very long. Consider cleaning up."
	}
	return healthCheck{
		Check:          "PATH",
		Status:         status,
		Details:        fmt.Sprintf("%d chars, %d entries", length, entries),
		Recommendation: rec,
	}
}

func checkWindowsPowerShell() healthCheck {
	return toolCheckInfo("powershell", "Windows PowerShell",
		"-NoProfile", "-Command", "$PSVersionTable.PSVersion.ToString()")
}

func checkDevTools() []healthCheck {
	return []healthCheck{
		toolCheck("git", "Git", false, "winget install Git.Git", "--version"),
		toolCheck("code", "VS Code", false, "winget install Microsoft.VisualStudioCode", "--version"),
		toolCheck("docker", "Docker", false, "winget install Docker.DockerDesktop", "--version"),
		toolCheck("ssh", "OpenSSH", false, "Enable OpenSSH via Windows Optional Features.", "-V"),
		toolCheck("curl", "curl", false, "", "--version"),
		toolCheck("node", "Node.js", false, "winget install OpenJS.NodeJS.LTS", "--version"),
		toolCheck("python", "Python", false, "winget install Python.Python.3.13", "--version"),
		toolCheck("go", "Go", false, "winget install GoLang.Go", "version"),
		toolCheck("rustc", "Rust", false, "Install rustup: https://rustup.rs", "--version"),
		toolCheck("java", "Java", false, "winget install Oracle.JDK.24", "--version"),
		toolCheck("dotnet", "dotnet", false, "winget install Microsoft.DotNet.SDK.9", "--version"),
		toolCheck("npm", "npm", false, "Comes with Node.js.", "--version"),
		toolCheck("pwsh", "PowerShell 7+", false, "winget install Microsoft.PowerShell", "--version"),
	}
}

func toolCheck(cmd, label string, required bool, recommendation string, versionArgs ...string) healthCheck {
	path, err := exec.LookPath(cmd)
	if err != nil {
		status := "WARN"
		if required {
			status = "FAIL"
		}
		return healthCheck{
			Check: label, Status: status, Details: "Not found",
			Recommendation: recommendation,
		}
	}
	ver := strings.TrimSpace(cmdOutput(path, versionArgs...))
	if i := strings.IndexByte(ver, '\n'); i > 0 {
		ver = strings.TrimSpace(ver[:i])
	}
	if ver == "" {
		ver = "detected"
	}
	lower := strings.ToLower(ver)
	if strings.Contains(lower, "could not") || strings.Contains(lower, "error") ||
		strings.Contains(lower, "not recognized") || strings.Contains(lower, "is not") {
		return healthCheck{
			Check: label, Status: "WARN", Details: "Found but not working properly",
			Recommendation: recommendation,
		}
	}
	return healthCheck{Check: label, Status: "PASS", Details: ver}
}

func toolCheckInfo(cmd, label string, versionArgs ...string) healthCheck {
	path, err := exec.LookPath(cmd)
	if err != nil {
		return healthCheck{Check: label, Status: "WARN", Details: "Not found"}
	}
	ver := strings.TrimSpace(cmdOutput(path, versionArgs...))
	if ver == "" {
		ver = "detected"
	}
	return healthCheck{Check: label, Status: "PASS", Details: ver}
}

func getFixedDrives() []string {
	kernel32 := syscall.NewLazyDLL("kernel32.dll")
	getLogicalDrives := kernel32.NewProc("GetLogicalDrives")
	getDriveType := kernel32.NewProc("GetDriveTypeW")

	mask, _, _ := getLogicalDrives.Call()
	var drives []string
	for i := range 26 {
		if mask&(1<<uint(i)) != 0 {
			letter := string(rune('A' + i))
			root, _ := syscall.UTF16PtrFromString(letter + `:\`)
			dt, _, _ := getDriveType.Call(uintptr(unsafe.Pointer(root)))
			if dt == 3 {
				drives = append(drives, letter+":")
			}
		}
	}
	return drives
}

// ── Healthcheck screen ─────────────────────────────────────────────

type healthcheckState int

const (
	hcLoading healthcheckState = iota
	hcReady
	hcError
)

type healthcheckScreen struct {
	state   healthcheckState
	report  healthReport
	spinner spinner.Model
	scroll  int
	err     error
	width   int
	height  int
}

type healthcheckDoneMsg struct {
	report healthReport
	err    error
}

func newHealthcheckScreen() healthcheckScreen {
	sp := spinner.New()
	sp.Spinner = spinner.Dot
	sp.Style = lipgloss.NewStyle().Foreground(accent)
	return healthcheckScreen{state: hcLoading, spinner: sp, width: 80, height: 24}
}

// applyTheme refreshes the healthcheck spinner style. Everything else
// in healthcheck.go uses inline-styled rendering that picks up the
// global palette on its own.
func (s healthcheckScreen) applyTheme() screen {
	s.spinner.Style = lipgloss.NewStyle().Foreground(accent)
	return s
}

func (s healthcheckScreen) init() tea.Cmd {
	return tea.Batch(s.spinner.Tick, func() tea.Msg {
		report, err := runHealthcheck()
		return healthcheckDoneMsg{report: report, err: err}
	})
}

func (s healthcheckScreen) reload() (healthcheckScreen, tea.Cmd) {
	s.state = hcLoading
	s.err = nil
	s.scroll = 0
	return s, tea.Batch(s.spinner.Tick, func() tea.Msg {
		report, err := runHealthcheck()
		return healthcheckDoneMsg{report: report, err: err}
	})
}

func (s healthcheckScreen) update(msg tea.Msg) (screen, tea.Cmd) {
	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		s.width = msg.Width
		s.height = msg.Height
		s = s.clampScroll()
		return s, nil

	case tea.KeyPressMsg:
		switch s.state {
		case hcReady:
			switch msg.String() {
			case "up", "k":
				if s.scroll > 0 {
					s.scroll--
				}
			case "down", "j":
				s.scroll++
				maxScr := max(s.contentLineCount()-max(s.height-6, 8), 0)
				s.scroll = min(s.scroll, maxScr)
			case "pgup":
				s.scroll -= 8
				if s.scroll < 0 {
					s.scroll = 0
				}
			case "pgdown":
				s.scroll += 8
				maxScr := max(s.contentLineCount()-max(s.height-6, 8), 0)
				s.scroll = min(s.scroll, maxScr)
			case "r":
				return s.reload()
			case "esc":
				if s.scroll > 0 {
					s.scroll = 0
				}
			}
		case hcError:
			if msg.String() == "r" {
				return s.reload()
			}
		}

	case healthcheckDoneMsg:
		if msg.err != nil {
			s.err = msg.err
			s.state = hcError
		} else {
			s.report = msg.report
			s.state = hcReady
			s = s.clampScroll()
		}
		return s, nil

	case spinner.TickMsg:
		var cmd tea.Cmd
		s.spinner, cmd = s.spinner.Update(msg)
		return s, cmd
	}
	return s, nil
}

// ── View ──────────────────────────────────────────────────────────

func (s healthcheckScreen) view(width, height int) string {
	switch s.state {
	case hcLoading:
		return fmt.Sprintf("  %s Running readiness checks...\n", s.spinner.View())
	case hcError:
		return "  " + errorStyle.Render("Error: "+s.err.Error()) + "\n\n  " +
			helpStyle.Render("Press r to retry.") + "\n"
	case hcReady:
		return s.viewReady(width, height)
	}
	return ""
}

func (s healthcheckScreen) viewReady(width, height int) string {
	panelWidth := width - 4
	innerW := max(panelWidth-2, 10)

	var rowLines []string
	for _, c := range s.report.Checks {
		rowLines = append(rowLines, renderCheckLine(c, innerW))
	}
	panel := renderTitledPanel("WinTUI Readiness", strings.Join(rowLines, "\n"), panelWidth, len(rowLines), accent)
	allLines := strings.Split(panel, "\n")

	var recs []string
	for _, c := range s.report.Checks {
		if c.Status != "PASS" && c.Status != "INFO" && c.Recommendation != "" {
			recs = appendUnique(recs, c.Recommendation)
		}
	}
	if len(recs) > 0 {
		allLines = append(allLines, "")
		allLines = append(allLines, "  "+lipgloss.NewStyle().Bold(true).Foreground(warning).Render("Recommendations"))
		for _, rec := range recs {
			allLines = append(allLines, "  "+helpStyle.Render("• "+rec))
		}
	}

	maxVisible := max(height-2, 8)
	totalLines := len(allLines)
	maxScr := max(totalLines-maxVisible, 0)
	if s.scroll > maxScr {
		s.scroll = maxScr
	}
	start := s.scroll
	end := min(start+maxVisible, totalLines)

	var b strings.Builder
	for i := start; i < end; i++ {
		b.WriteString(allLines[i] + "\n")
	}
	return b.String()
}

func (s healthcheckScreen) contentLineCount() int {
	if s.state != hcReady {
		return 0
	}
	return len(s.report.Checks) + 8
}

func (s healthcheckScreen) clampScroll() healthcheckScreen {
	if s.scroll < 0 {
		s.scroll = 0
	}
	return s
}

func (s healthcheckScreen) helpKeys() []key.Binding {
	switch s.state {
	case hcLoading:
		return nil
	case hcError:
		return []key.Binding{keyRefresh}
	case hcReady:
		return []key.Binding{keyScroll, keyRefresh}
	}
	return nil
}

func renderCheckLine(c healthCheck, width int) string {
	status := statusStyle(c.Status).Render(fmt.Sprintf("%-4s", c.Status))
	name := lipgloss.NewStyle().Bold(true).Width(12).Render(c.Check)
	maxDetail := max(width-26, 20)
	// The detail column carries real values (version, free GB, last scan
	// timestamp) — readable subtle, not chrome-dim.
	detail := subtleStyle.Render(truncate(c.Details, maxDetail))
	return fmt.Sprintf("  %s  %s  %s", status, name, detail)
}

func statusStyle(status string) lipgloss.Style {
	switch strings.ToUpper(status) {
	case "PASS":
		return lipgloss.NewStyle().Foreground(success).Bold(true)
	case "WARN":
		return lipgloss.NewStyle().Foreground(warning).Bold(true)
	case "FAIL":
		return lipgloss.NewStyle().Foreground(danger).Bold(true)
	case "INFO":
		return lipgloss.NewStyle().Foreground(dim).Bold(true)
	default:
		return lipgloss.NewStyle().Foreground(dim)
	}
}

func truncate(s string, maxLen int) string {
	if maxLen < 4 {
		maxLen = 4
	}
	if len(s) <= maxLen {
		return s
	}
	return s[:maxLen-3] + "..."
}

func appendUnique(slice []string, val string) []string {
	if slices.Contains(slice, val) {
		return slice
	}
	return append(slice, val)
}
