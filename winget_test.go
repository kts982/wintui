package main

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func loadWingetFixture(t *testing.T, name string) string {
	t.Helper()

	path := filepath.Join("testdata", "winget", name)
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read fixture %s: %v", name, err)
	}
	return string(data)
}

func mustParseWingetTable(t *testing.T, output string, kind tableKind) []Package {
	t.Helper()
	pkgs, err := parseWingetTable(output, kind)
	if err != nil {
		t.Fatalf("parseWingetTable(%s) error: %v", tableKindName(kind), err)
	}
	return pkgs
}

func TestParseWingetTableFixtures(t *testing.T) {
	t.Run("search with match and source columns", func(t *testing.T) {
		got := mustParseWingetTable(t, strings.ReplaceAll(loadWingetFixture(t, "search_match_source.txt"), "\n", "\r\n"), tableSearch)
		want := []Package{
			{Name: "Firefox Developer Edition", ID: "Mozilla.Firefox.DeveloperEdition", Version: "138.0b3", Source: "winget"},
			{Name: "Firefox Beta", ID: "Mozilla.Firefox.Beta", Version: "137.0b9", Source: "winget"},
			{Name: "Mozilla Firefox", ID: "9NZVDKPMR9RD", Version: "Unknown", Source: "msstore"},
		}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("parseWingetTable(search) = %#v, want %#v", got, want)
		}
	})

	t.Run("installed list with mixed sources and raw identities", func(t *testing.T) {
		got := mustParseWingetTable(t, loadWingetFixture(t, "installed_mixed_sources.txt"), tableList)
		want := []Package{
			{Name: "Notepad++", ID: "Notepad++.Notepad++", Version: "8.6.4", Source: "winget"},
			{Name: "Notepad++", ID: "MSIX\\NotepadPlusPlus_1.0.0.0_neutral__gabc1234", Version: "1.0.0.0", idTruncated: true},
			{Name: "Microsoft To Do", ID: "9NBLGGH5R558", Version: "Unknown", Source: "msstore"},
			{Name: "Contoso Legacy Tool", ID: "{11111111-2222-3333-4444-555555555555}", Version: "2.4.1"},
		}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("parseWingetTable(installed mixed) = %#v, want %#v", got, want)
		}
	})

	t.Run("installed list without source column", func(t *testing.T) {
		got := mustParseWingetTable(t, loadWingetFixture(t, "installed_no_source.txt"), tableList)
		want := []Package{
			{Name: "Legacy Control Panel", ID: "{AAAAAAAA-BBBB-CCCC-DDDD-EEEEEEEEEEEE}", Version: "10.0"},
			{Name: "Notepad++", ID: "MSIX\\NotepadPlusPlus_1.0.0.0_neutral__gabc1234", Version: "1.0.0.0", idTruncated: true},
		}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("parseWingetTable(installed no source) = %#v, want %#v", got, want)
		}
	})

	t.Run("upgrade list with available versions", func(t *testing.T) {
		got := mustParseWingetTable(t, loadWingetFixture(t, "upgrade_available_source.txt"), tableUpgrade)
		want := []Package{
			{Name: "Microsoft PowerToys", ID: "Microsoft.PowerToys", Version: "0.77.1", Available: "0.78.0", Source: "winget"},
			{Name: "Claude", ID: "Anthropic.Claude", Version: "0.8.2", Available: "0.8.3", Source: "winget"},
			{Name: "Store App", ID: "9WZDNCRFJ3PT", Version: "Unknown", Available: "5.0.0", Source: "msstore"},
		}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("parseWingetTable(upgrade) = %#v, want %#v", got, want)
		}
	})

	// Regression: the row's Id ends in U+2026 because winget truncated it at
	// the console width. Without flagging it, the parsed ID lands as
	// "Microsoft.VisualStudio.2022.BuildTo." and a follow-up
	// `winget upgrade --id ... --exact` fails with 0x8a150014. The parser
	// must strip the ellipsis and set idTruncated so the resolver substitutes
	// the full ID before any --exact call goes out.
	t.Run("upgrade list with ellipsis-truncated id", func(t *testing.T) {
		got := mustParseWingetTable(t, loadWingetFixture(t, "upgrade_truncated_id.txt"), tableUpgrade)
		want := []Package{
			{Name: "Visual Studio Build Tools 2022", ID: "Microsoft.VisualStudio.2022.BuildTo", Version: "17.14.30", Available: "17.14.31", Source: "winget", idTruncated: true},
			{Name: "Microsoft Edge", ID: "Microsoft.Edge", Version: "140.0.1", Available: "141.0.0", Source: "winget"},
		}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("parseWingetTable(truncated) = %#v, want %#v", got, want)
		}
	})

	// When narrow data values let winget pad the table with single-space
	// gaps between Version/Available/Source, the splitHeaderCells 2+ space
	// rule used to merge those three headers into one cell ("Version
	// Available Source") and the parser surfaced a "3-column upgrade table
	// is not a known shape" error. The dictionary now subdivides such cells
	// when each whitespace-separated token is itself a known header.
	t.Run("upgrade list with narrow columns", func(t *testing.T) {
		got := mustParseWingetTable(t, loadWingetFixture(t, "upgrade_narrow_columns.txt"), tableUpgrade)
		want := []Package{
			{Name: "WireGuard", ID: "WireGuard.WireGuard", Version: "1.0.1", Available: "1.1", Source: "winget"},
		}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("parseWingetTable(narrow) = %#v, want %#v", got, want)
		}
	})
}

func TestPickResolvedID(t *testing.T) {
	truncated := Package{Name: "Visual Studio Build Tools 2022", ID: "Microsoft.VisualStudio.2022.BuildTo", Source: "winget", idTruncated: true}

	t.Run("single matching candidate substitutes full ID", func(t *testing.T) {
		got, ok := pickResolvedID(truncated, []Package{
			{Name: "Visual Studio Build Tools 2022", ID: "Microsoft.VisualStudio.2022.BuildTools", Source: "winget"},
		})
		if !ok {
			t.Fatal("ok = false, want true")
		}
		if got.ID != "Microsoft.VisualStudio.2022.BuildTools" || got.idTruncated {
			t.Fatalf("got = %#v, want full ID with idTruncated cleared", got)
		}
	})

	t.Run("no candidates leaves package unchanged", func(t *testing.T) {
		got, ok := pickResolvedID(truncated, nil)
		if ok || got.ID != truncated.ID || !got.idTruncated {
			t.Fatalf("got = %#v ok=%v, want unchanged + ok=false", got, ok)
		}
	})

	t.Run("non-prefix candidates are ignored", func(t *testing.T) {
		got, ok := pickResolvedID(truncated, []Package{
			{Name: "Other", ID: "Microsoft.NotMatching", Source: "winget"},
		})
		if ok {
			t.Fatalf("got = %#v, want ok=false (no prefix match)", got)
		}
	})

	t.Run("still-truncated candidates are ignored", func(t *testing.T) {
		got, ok := pickResolvedID(truncated, []Package{
			{Name: "Visual Studio Build Tools 2022", ID: "Microsoft.VisualStudio.2022.BuildTo", Source: "winget", idTruncated: true},
		})
		if ok {
			t.Fatalf("got = %#v, want ok=false (recursive truncation)", got)
		}
	})

	t.Run("multiple matches disambiguated by intact Name", func(t *testing.T) {
		got, ok := pickResolvedID(truncated, []Package{
			{Name: "Visual Studio Build Tools 2022 Workload", ID: "Microsoft.VisualStudio.2022.BuildTools.Workload", Source: "winget"},
			{Name: "Visual Studio Build Tools 2022", ID: "Microsoft.VisualStudio.2022.BuildTools", Source: "winget"},
		})
		if !ok || got.ID != "Microsoft.VisualStudio.2022.BuildTools" {
			t.Fatalf("got = %#v ok=%v, want exact-name match", got, ok)
		}
	})

	t.Run("multiple matches with truncated Name give up", func(t *testing.T) {
		amb := truncated
		amb.nameTruncated = true
		got, ok := pickResolvedID(amb, []Package{
			{Name: "A", ID: "Microsoft.VisualStudio.2022.BuildToolsA", Source: "winget"},
			{Name: "B", ID: "Microsoft.VisualStudio.2022.BuildToolsB", Source: "winget"},
		})
		if ok {
			t.Fatalf("got = %#v, want ok=false (refuse to guess)", got)
		}
	})
}

func TestShouldResolveTruncatedPackageIDSkipsRawIdentities(t *testing.T) {
	cases := []Package{
		{ID: `MSIX\Microsoft.GetHelp_10.2409.41132.0_x64__8wekyb3d8bbwe`, idTruncated: true},
		{ID: `{11111111-2222-3333-4444-555555555555}`, idTruncated: true},
		{ID: `Microsoft.GetHelp_8wekyb3d8bbwe`, idTruncated: true},
	}
	for _, pkg := range cases {
		if shouldResolveTruncatedPackageID(pkg) {
			t.Fatalf("shouldResolveTruncatedPackageID(%q) = true, want false", pkg.ID)
		}
	}
}

func TestShouldResolveTruncatedPackageIDAllowsCanonicalIDs(t *testing.T) {
	pkg := Package{ID: "Microsoft.VisualStudio.2022.BuildTo", Source: "winget", idTruncated: true}
	if !shouldResolveTruncatedPackageID(pkg) {
		t.Fatal("canonical winget ID should be eligible for truncated-ID resolution")
	}
}

func TestResolveTruncatedPackageNoOpPaths(t *testing.T) {
	// Lazy resolution must not shell out for inputs that don't need it.
	// These cases are critical: the action-time gate calls
	// resolveTruncatedPackage on every package, and a winget exec on rows
	// that don't need resolving would re-introduce the per-row latency we
	// just removed from refresh.
	t.Run("non-truncated package returns unchanged without winget call", func(t *testing.T) {
		pkg := Package{ID: "Mozilla.Firefox", Source: "winget"}
		got, err := resolveTruncatedPackage(context.Background(), pkg)
		if err != nil {
			t.Fatalf("err = %v, want nil for non-truncated", err)
		}
		if !reflect.DeepEqual(got, pkg) {
			t.Fatalf("got = %#v, want unchanged %#v", got, pkg)
		}
	})

	t.Run("non-canonical truncated ID returns unchanged without winget call", func(t *testing.T) {
		pkg := Package{ID: `MSIX\Microsoft.GetHelp_10.2409.41132.0_x64__8wekyb3d8bbwe`, idTruncated: true}
		got, err := resolveTruncatedPackage(context.Background(), pkg)
		if err != nil {
			t.Fatalf("err = %v, want nil for non-canonical (resolver can't help)", err)
		}
		if !reflect.DeepEqual(got, pkg) {
			t.Fatalf("got = %#v, want unchanged %#v", got, pkg)
		}
	})

	t.Run("empty ID returns unchanged", func(t *testing.T) {
		pkg := Package{idTruncated: true}
		got, err := resolveTruncatedPackage(context.Background(), pkg)
		if err != nil {
			t.Fatalf("err = %v, want nil for empty ID", err)
		}
		if !reflect.DeepEqual(got, pkg) {
			t.Fatalf("got = %#v, want unchanged %#v", got, pkg)
		}
	})
}

func TestParseWingetShowFixture(t *testing.T) {
	got := parseWingetShow(strings.ReplaceAll(loadWingetFixture(t, "show_firefox.txt"), "\n", "\r\n"))
	want := PackageDetail{
		Name:            "Mozilla Firefox",
		ID:              "Mozilla.Firefox",
		Version:         "138.0.1",
		Publisher:       "Mozilla",
		PublisherURL:    "https://www.mozilla.org",
		Description:     "Fast, private browsing for everyone.",
		Homepage:        "https://www.mozilla.org/firefox/",
		License:         "MPL-2.0",
		ReleaseNotes:    "Fixed a startup crash on some systems.\nImproved browser performance and memory usage.",
		ReleaseNotesURL: "https://www.mozilla.org/firefox/releases/",
		ReleaseDate:     "2026-03-20",
		Tags:            "browser\nfirefox",
		InstallerType:   "wix",
		InstallerURL:    "https://download.mozilla.org/?product=firefox-latest",
		Moniker:         "firefox",
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("parseWingetShow() = %#v, want %#v", got, want)
	}
}

func TestIsProcessInUseError(t *testing.T) {
	cases := []struct {
		name   string
		err    error
		output string
		want   bool
	}{
		{"0x80073d02", assertErr("exit status 0x80073d02"), "", true},
		{"0x8a150052", assertErr("exit status 0x8a150052"), "", true},
		{"0x8a150066 multi uninstall", assertErr("exit status 0x8a150066"), "", true},
		{"in use phrase", assertErr("install failed"), "The file is in use by another process.", true},
		{"clean error", assertErr("network error"), "", false},
		{"nil error", nil, "anything", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := isProcessInUseError(tc.err, tc.output)
			if got != tc.want {
				t.Fatalf("isProcessInUseError(%v, %q) = %v, want %v", tc.err, tc.output, got, tc.want)
			}
		})
	}
}

func TestExtractProgressPercent(t *testing.T) {
	cases := []struct {
		name string
		line string
		want int
		ok   bool
	}{
		{"bar with percent", "  ████████████████▒▒▒▒▒▒  65%", 65, true},
		{"bar with percent and bytes", "  ██████  50% (12.5 MB / 25 MB)", 50, true},
		{"no bar", "This application is licensed 100% by its owner.", 0, false},
		{"empty", "", 0, false},
		{"no percent", "██████████▒▒▒▒▒▒", 0, false},
		{"full bar", "████████████████████  100%", 100, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := extractProgressPercent(tc.line)
			if ok != tc.ok {
				t.Fatalf("ok = %v, want %v", ok, tc.ok)
			}
			if ok && got != tc.want {
				t.Fatalf("percent = %d, want %d", got, tc.want)
			}
		})
	}
}

func TestProgressSentinelRoundTrip(t *testing.T) {
	for _, pct := range []int{0, 1, 50, 99, 100} {
		line := progressLineSentinel(pct)
		got, ok := parseProgressSentinel(line)
		if !ok {
			t.Fatalf("parseProgressSentinel(%q) ok = false, want true", line)
		}
		if got != pct {
			t.Fatalf("parseProgressSentinel(%q) = %d, want %d", line, got, pct)
		}
	}
	// Non-sentinel lines should not parse.
	if _, ok := parseProgressSentinel("Downloading foo"); ok {
		t.Fatal("parseProgressSentinel on plain text returned ok = true")
	}
}

func TestCleanWingetOutputFixture(t *testing.T) {
	got := cleanWingetOutput(strings.ReplaceAll(loadWingetFixture(t, "clean_upgrade_output.txt"), "\n", "\r\n"))
	want := "Installer failed with exit code: 1603\nSee log: C:\\Temp\\winget.log"
	if got != want {
		t.Fatalf("cleanWingetOutput() = %q, want %q", got, want)
	}
}

func TestParseWingetVersions(t *testing.T) {
	raw := strings.Join([]string{
		"",
		"   - ",
		"",
		"Found Notepad++ [Notepad++.Notepad++]",
		"Version",
		"-------",
		"8.9.3",
		"8.9.2",
		"8.9.1",
	}, "\r\n")

	got := parseWingetVersions(raw)
	want := []string{"8.9.3", "8.9.2", "8.9.1"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("parseWingetVersions() = %#v, want %#v", got, want)
	}
}

func TestStreamWingetOutputLinesSkipsNoiseButKeepsUsefulStatus(t *testing.T) {
	raw := strings.Join([]string{
		"\r   - \r",
		"This application is licensed to you by its owner.",
		"Microsoft is not responsible for, nor does it grant any licenses to, third-party packages.",
		"Downloading https://example.invalid/installer.exe",
		"Successfully verified installer hash",
		"Starting package install...",
		"Installer failed with exit code: 1603",
	}, "\n")

	got := streamWingetOutputLines(raw)
	want := []string{
		"Downloading https://example.invalid/installer.exe",
		"Installer failed with exit code: 1603",
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("streamWingetOutputLines() = %#v, want %#v", got, want)
	}
}

func TestFriendlyWingetErrorMapsKnownUpgradeCode(t *testing.T) {
	err := friendlyWingetError(assertErr("exit status 0x8a15002b"), "", "")
	got := err.Error()
	want := "no applicable update found (0x8a15002b)"
	if got != want {
		t.Fatalf("friendlyWingetError() = %q, want %q", got, want)
	}
}

// TestFriendlyWingetErrorReadsTheDecimalExitStatus: Go reports winget's
// HRESULT exit code as an unsigned decimal, which the hex table never matched
// (the rc1 VM build showed "exit status 2316632089"). The exit codes are the
// stream corpus's (.dev/stream-corpus meta.json exitCode, as uint32).
func TestFriendlyWingetErrorReadsTheDecimalExitStatus(t *testing.T) {
	tests := []struct {
		name, exit, stdout, want string
	}{
		{"requires admin", "exit status 2316632089", "", "this action requires administrator privileges (0x8a150019)"},
		// Notepad++ upgrade: the installer said 1602, winget mapped it.
		{"winget's code beats the installer's", "exit status 2316632332", "Installer failed with exit code: 1602",
			"the installer was cancelled (for example, its own UAC prompt was declined) (0x8a15010c)"},
		// Pandoc upgrade: 0x8A150030 plus an installer 1603 in the output.
		{"installer code stays in the output", "exit status 2316632112", "Installer failed with exit code: 1603",
			"the package's uninstall command failed (0x8a150030)"},
		{"unknown HRESULT shown in hex", "exit status 2316632200", "", "exit status 0x8a150088"},
		{"small exit code untouched", "exit status 1", "", "exit status 1"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := friendlyWingetError(assertErr(tt.exit), "", tt.stdout).Error(); got != tt.want {
				t.Fatalf("friendlyWingetError() = %q, want %q", got, tt.want)
			}
		})
	}
}

// TestElevationClassifiersFollowWingetsCodes: 0x8A150019 is winget's
// "command requires admin"; 0x8A150056 is the opposite ("the installer
// cannot be run from an administrator context") and must never trigger an
// elevated retry — not by code, and not through its friendly text.
func TestElevationClassifiersFollowWingetsCodes(t *testing.T) {
	requiresAdmin := friendlyWingetError(assertErr("exit status 2316632089"), "", "")
	if !requiresElevation(requiresAdmin, "") {
		t.Errorf("requiresElevation(%q) = false", requiresAdmin)
	}
	prohibits := friendlyWingetError(assertErr("exit status 2316632150"), "", "The installer cannot be run from an administrator context.")
	if !strings.Contains(prohibits.Error(), "0x8a150056") {
		t.Fatalf("0x8A150056 maps to %q", prohibits)
	}
	if requiresElevation(prohibits, "The installer cannot be run from an administrator context.") ||
		likelyBenefitsFromElevation(prohibits, "") {
		t.Errorf("%q is treated as an elevation candidate", prohibits)
	}
	inUse := friendlyWingetError(assertErr("exit status 2316632321"), "", "")
	if !isProcessInUseError(inUse, "") {
		t.Errorf("isProcessInUseError(%q) = false", inUse)
	}
}

func TestFriendlyWingetErrorMapsInstallerExitCode(t *testing.T) {
	err := friendlyWingetError(assertErr("exit status 1"), "", "Installer failed with exit code: 1603")
	got := err.Error()
	want := "installer failed with a fatal error (1603)"
	if got != want {
		t.Fatalf("friendlyWingetError() = %q, want %q", got, want)
	}
}

func TestFriendlyWingetErrorMapsSelfUpgradeCodes(t *testing.T) {
	err := friendlyWingetError(assertErr("exit status 1"), "", "0x8a150052")
	got := err.Error()
	want := "portable package install failed (a running copy can block it; close the app and retry) (0x8a150052)"
	if got != want {
		t.Fatalf("friendlyWingetError() = %q, want %q", got, want)
	}

	err = friendlyWingetError(assertErr("exit status 1"), "", "0x8a150003")
	got = err.Error()
	want = "the winget command failed (0x8a150003)"
	if got != want {
		t.Fatalf("friendlyWingetError() = %q, want %q", got, want)
	}
}

func TestFriendlyWingetErrorMultiCodeOutputIsDeterministic(t *testing.T) {
	// Output mentioning several known codes must map to the highest-priority
	// (first) table entry every run — the old map-based lookup iterated in
	// random order.
	for range 20 {
		err := friendlyWingetError(
			assertErr("exit status 1"),
			"",
			"Installer failed with exit code: 1603\nupgrade failed: 0x8a15002c",
		)
		got := err.Error()
		want := "some packages failed to upgrade (0x8a15002c)"
		if got != want {
			t.Fatalf("friendlyWingetError() = %q, want %q", got, want)
		}
	}
}

func TestMatchKnownWingetErrorCodeRequiresTokenBoundaries(t *testing.T) {
	if code, _ := matchKnownWingetErrorCode("installer wrote 31603 bytes"); code != "" {
		t.Fatalf("matched %q inside a longer number, want no match", code)
	}
	if code, _ := matchKnownWingetErrorCode("hash 0x8a150002f mismatch"); code != "" {
		t.Fatalf("matched %q inside a longer hex literal, want no match", code)
	}
	if code, _ := matchKnownWingetErrorCode("exit code: 1603."); code != "1603" {
		t.Fatalf("code = %q, want 1603 for a properly bounded token", code)
	}
}

func TestFriendlyWingetErrorMapsConnectivityCode(t *testing.T) {
	err := friendlyWingetError(
		assertErr("exit status 0x80072efd"),
		"An unexpected error occurred while executing the command:\nInternetOpenUrl() failed.",
		"",
	)
	got := err.Error()
	want := "network connection failed while reaching the package source (check VPN/proxy/firewall) (0x80072efd): An unexpected error occurred while executing the command:\nInternetOpenUrl() failed."
	if got != want {
		t.Fatalf("friendlyWingetError() = %q, want %q", got, want)
	}
}

// The advice in these messages must not read as "needs administrator" or
// "close the app": either would offer a retry that cannot help.
func TestFriendlyWingetErrorAdviceForRefusedUpgrades(t *testing.T) {
	cases := []struct {
		status, code, advice string
	}{
		{"exit status 2316632189", "0x8a15007d", "wintui fix --portable"},
		{"exit status 2316632206", "0x8a15008e", "uninstall the package, then install the new version"},
		{"exit status 2316632086", "0x8a150016", "more than one package matches"},
		{"exit status 2147954402", "0x80072ee2", "timed out"},
	}
	for _, c := range cases {
		err := friendlyWingetError(assertErr(c.status), "", "")
		if got := err.Error(); !strings.Contains(got, c.advice) || !strings.Contains(got, "("+c.code+")") {
			t.Errorf("friendlyWingetError(%s) = %q, want %q and code %s", c.status, got, c.advice, c.code)
		}
		if requiresElevation(err, "") || likelyBenefitsFromElevation(err, "") {
			t.Errorf("%s offers an elevated retry", c.code)
		}
		if isProcessInUseError(err, "") {
			t.Errorf("%s reads as a running process", c.code)
		}
	}
}

func TestLikelyBenefitsFromElevationTreats1603AsSoftRetryCandidate(t *testing.T) {
	err := assertErr("installer failed with a fatal error (1603)")
	if !likelyBenefitsFromElevation(err, "Uninstall failed with exit code: 1603") {
		t.Fatal("likelyBenefitsFromElevation() = false, want true for 1603")
	}
	if requiresElevation(err, "Uninstall failed with exit code: 1603") {
		t.Fatal("requiresElevation() = true, did not want hard elevation requirement for 1603")
	}
}

func TestNormalizeActionStreamLineUsesUserActionContext(t *testing.T) {
	got := normalizeActionStreamLine(retryOpUpgrade, "Uninstall failed with exit code: 1603")
	want := "Upgrade failed with exit code: 1603"
	if got != want {
		t.Fatalf("normalizeActionStreamLine() = %q, want %q", got, want)
	}

	got = normalizeActionStreamLine(retryOpInstall, "Upgrade failed with exit code: 1603")
	want = "Install failed with exit code: 1603"
	if got != want {
		t.Fatalf("normalizeActionStreamLine() = %q, want %q", got, want)
	}

	got = normalizeActionStreamLine(retryOpUpgrade, "Successfully uninstalled")
	want = "Removed previous version"
	if got != want {
		t.Fatalf("normalizeActionStreamLine() = %q, want %q", got, want)
	}

	got = normalizeActionStreamLine(retryOpUpgrade, "Successfully installed")
	want = "Installed updated version"
	if got != want {
		t.Fatalf("normalizeActionStreamLine() = %q, want %q", got, want)
	}
}

type fixedErr string

func (e fixedErr) Error() string { return string(e) }

func assertErr(msg string) error { return fixedErr(msg) }

// forceNotElevated overrides isElevated to return false for the duration
// of the test, restoring the original afterwards. This is needed because CI
// runners are typically elevated, which causes retryInfo() to short-circuit.
func forceNotElevated(t *testing.T) {
	t.Helper()
	orig := isElevated
	isElevated = func() bool { return false }
	t.Cleanup(func() { isElevated = orig })
}

func TestActionCommandArgs(t *testing.T) {
	original := appSettings
	defer func() { appSettings = original }()

	t.Run("install uses explicit package source", func(t *testing.T) {
		appSettings = DefaultSettings()
		got := installCommandArgs("Git.Git", "winget", "")
		want := []string{"install", "--id", "Git.Git", "--exact", "--accept-package-agreements", "--source", "winget"}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("installCommandArgs() = %#v, want %#v", got, want)
		}
	})

	t.Run("install falls back to configured default source only", func(t *testing.T) {
		appSettings = DefaultSettings()
		appSettings.Source = "msstore"
		appSettings.IncludeUnknown = true
		got := installCommandArgs("Contoso.App", "", "")
		want := []string{"install", "--id", "Contoso.App", "--exact", "--accept-package-agreements", "--source", "msstore"}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("installCommandArgs() = %#v, want %#v", got, want)
		}
	})

	t.Run("install includes explicit version when selected", func(t *testing.T) {
		appSettings = DefaultSettings()
		got := installCommandArgs("Notepad++.Notepad++", "winget", "8.9.2")
		want := []string{
			"install", "--id", "Notepad++.Notepad++", "--exact",
			"--accept-package-agreements", "--version", "8.9.2", "--source", "winget",
		}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("installCommandArgs() = %#v, want %#v", got, want)
		}
	})

	t.Run("upgrade uses explicit package source", func(t *testing.T) {
		appSettings = DefaultSettings()
		got := upgradeCommandArgs("GitHub.cli", "winget", "")
		want := []string{"upgrade", "--id", "GitHub.cli", "--exact", "--accept-package-agreements", "--source", "winget"}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("upgradeCommandArgs() = %#v, want %#v", got, want)
		}
	})

	t.Run("upgrade includes explicit version when selected", func(t *testing.T) {
		appSettings = DefaultSettings()
		got := upgradeCommandArgs("Neovim.Neovim", "winget", "0.11.5")
		want := []string{
			"upgrade", "--id", "Neovim.Neovim", "--exact",
			"--accept-package-agreements", "--version", "0.11.5", "--source", "winget",
		}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("upgradeCommandArgs() = %#v, want %#v", got, want)
		}
	})

	t.Run("uninstall never forces source", func(t *testing.T) {
		appSettings = DefaultSettings()
		appSettings.Source = "winget"
		got := uninstallCommandArgs(Package{ID: "Notepad++.Notepad++", Source: "winget"}, false, false)
		want := []string{"uninstall", "--id", "Notepad++.Notepad++", "--exact"}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("uninstallCommandArgs() = %#v, want %#v", got, want)
		}
	})

	t.Run("uninstall includes purge only when requested", func(t *testing.T) {
		appSettings = DefaultSettings()
		appSettings.PurgeOnUninstall = true
		got := uninstallCommandArgs(Package{ID: "Contoso.Portable", Source: "winget"}, true, false)
		want := []string{"uninstall", "--id", "Contoso.Portable", "--exact", "--purge"}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("uninstallCommandArgs() = %#v, want %#v", got, want)
		}
	})

	t.Run("uninstall retry without purge drops purge flag", func(t *testing.T) {
		appSettings = DefaultSettings()
		appSettings.PurgeOnUninstall = true
		got := uninstallCommandArgs(Package{ID: "Mozilla.Firefox", Source: "winget"}, false, false)
		want := []string{"uninstall", "--id", "Mozilla.Firefox", "--exact"}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("uninstallCommandArgs() = %#v, want %#v", got, want)
		}
	})

	t.Run("uninstall respects silent mode", func(t *testing.T) {
		appSettings = DefaultSettings()
		appSettings.InstallMode = "silent"
		got := uninstallCommandArgs(Package{ID: "Mozilla.Firefox", Source: "winget"}, false, false)
		want := []string{"uninstall", "--id", "Mozilla.Firefox", "--exact", "--silent"}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("uninstallCommandArgs() = %#v, want %#v", got, want)
		}
	})

	t.Run("uninstall all-versions flag", func(t *testing.T) {
		appSettings = DefaultSettings()
		got := uninstallCommandArgs(Package{ID: "Perplexity.Comet", Source: "winget"}, false, true)
		want := []string{"uninstall", "--id", "Perplexity.Comet", "--exact", "--all-versions"}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("uninstallCommandArgs() = %#v, want %#v", got, want)
		}
	})
}
func TestAutoElevateHints(t *testing.T) {
	err := errors.New("winget error")
	if !requiresElevation(err, "0x8a150019") {
		t.Errorf("expected 0x8a150019 to require elevation")
	}
	if requiresElevation(err, "0x8a150056") {
		t.Errorf("expected 0x8a150056 (installer prohibits elevation) to NOT require elevation")
	}
	if requiresElevation(err, "1603") {
		t.Errorf("expected 1603 to NOT strictly require elevation")
	}
	if !likelyBenefitsFromElevation(err, "1603") {
		t.Errorf("expected 1603 to likely benefit from elevation")
	}
}

// show_firefox_nested.txt is a capture of winget 1.30.310 (`winget show --id
// Mozilla.Firefox --exact --source winget`, 2026-12-01). show_firefox.txt
// above is a hand-written sample with every field at the top level, which
// winget does not print: the installer type, URL and release date sit indented
// under "Installer:", and a blank line in the release notes is the bare indent.
func TestParseWingetShowNestedInstallerSection(t *testing.T) {
	got := parseWingetShow(strings.ReplaceAll(loadWingetFixture(t, "show_firefox_nested.txt"), "\n", "\r\n"))

	if got.Name != "Mozilla Firefox (en-US)" || got.ID != "Mozilla.Firefox" || got.Version != "160.0.1" {
		t.Fatalf("name, id, version = (%q, %q, %q)", got.Name, got.ID, got.Version)
	}
	if got.InstallerType != "nullsoft" || got.ReleaseDate != "2026-11-17" ||
		!strings.HasPrefix(got.InstallerURL, "https://download-installer.cdn.mozilla.net/pub/firefox/releases/160.0.1/") {
		t.Errorf("installer section = (type %q, date %q, url %q)", got.InstallerType, got.ReleaseDate, got.InstallerURL)
	}

	// Everything after the blank line that follows the first line used to be dropped.
	notes := strings.Split(got.ReleaseNotes, "\n")
	if len(notes) != 11 {
		t.Fatalf("ReleaseNotes has %d lines, want 11:\n%s", len(notes), got.ReleaseNotes)
	}
	if !strings.HasPrefix(notes[0], "Version 160.0.1, first offered") || notes[1] != "" || notes[2] != "Fixed" ||
		notes[10] != "- Reference link to 160.0 release notes." {
		t.Errorf("ReleaseNotes = %q", notes)
	}

	if got.ReleaseNotesURL != "https://www.firefox.com/en-US/firefox/160.0.1/releasenotes/" {
		t.Errorf("ReleaseNotesURL = %q", got.ReleaseNotesURL)
	}
	if got.Tags != "browser\ngecko\ninternet\nquantum\nspidermonkey\nweb\nweb-browser\nwebpage" {
		t.Errorf("Tags = %q", got.Tags)
	}
	if got.Publisher != "Mozilla" || got.Moniker != "firefox" || got.License != "MPL-2.0" {
		t.Errorf("publisher, moniker, license = (%q, %q, %q)", got.Publisher, got.Moniker, got.License)
	}
}

func TestParseWingetShowNotesLinesAreNotFields(t *testing.T) {
	raw := strings.Join([]string{
		"Found Example [Example.App]",
		"Version: 1.0",
		"Release Notes:",
		"  First paragraph.",
		"  ",
		"  Version: 2.0 adds dark mode",
		"  Publisher: someone else",
		"",
		"  An indented line after an empty line still belongs to the notes.",
		"Publisher: Example Ltd",
	}, "\n")
	got := parseWingetShow(raw)

	if got.Version != "1.0" || got.Publisher != "Example Ltd" {
		t.Errorf("version, publisher = (%q, %q), want (1.0, Example Ltd): a notes line was read as a field", got.Version, got.Publisher)
	}
	want := "First paragraph.\n\nVersion: 2.0 adds dark mode\nPublisher: someone else\n\nAn indented line after an empty line still belongs to the notes."
	if got.ReleaseNotes != want {
		t.Errorf("ReleaseNotes = %q, want %q", got.ReleaseNotes, want)
	}
}

// Every vendored label for the Installer heading must open the section, and
// every vendored label for the installer type must be read inside it, with an
// ASCII or a full-width colon.
func TestParseWingetShowInstallerSectionEveryLocale(t *testing.T) {
	var sections, types []string
	for label, field := range wingetShowFieldLookup {
		switch field {
		case "Installer":
			sections = append(sections, label)
		case "InstallerType":
			types = append(types, label)
		}
	}
	if len(sections) < 2 || len(types) < 2 {
		t.Fatalf("vendored labels: %d Installer headings, %d installer types", len(sections), len(types))
	}
	for _, section := range sections {
		for _, typ := range types {
			for _, colon := range []string{":", "："} {
				raw := "Found Example [Example.App]\n" + section + colon + "\n  " + typ + colon + " portable\n"
				if got := parseWingetShow(raw); got.InstallerType != "portable" {
					t.Errorf("heading %q, label %q, colon %q: InstallerType = %q, want portable", section, typ, colon, got.InstallerType)
				}
			}
		}
	}
}

func TestParseWingetShowLocalized(t *testing.T) {
	t.Run("de-DE", func(t *testing.T) {
		raw := strings.Join([]string{
			"Gefunden Mozilla Firefox [Mozilla.Firefox]",
			"Version: 138.0.1",
			"Herausgeber: Mozilla",
			"Herausgeber-URL: https://www.mozilla.org",
			"Moniker: firefox",
			"Beschreibung: Schneller Browser.",
			"Startseite: https://www.mozilla.org/firefox/",
			"Lizenz: MPL-2.0",
			"Versionshinweise:",
			"  Fehler behoben.",
			"  ",
			"  Leistung verbessert.",
			"URL der Versionshinweise: https://www.mozilla.org/firefox/releases/",
			"Markierungen:",
			"  browser",
			"Installationsprogramm:",
			"  Installertyp: wix",
			"  Installer-URL: https://download.mozilla.org/?product=firefox-latest",
			"  Freigabedatum: 2026-03-20",
		}, "\r\n")
		got := parseWingetShow(raw)
		if got.Name != "Mozilla Firefox" || got.ID != "Mozilla.Firefox" {
			t.Fatalf("header = (%q, %q), want (Mozilla Firefox, Mozilla.Firefox)", got.Name, got.ID)
		}
		if got.Version != "138.0.1" || got.Publisher != "Mozilla" || got.Homepage != "https://www.mozilla.org/firefox/" ||
			got.ReleaseNotes != "Fehler behoben.\n\nLeistung verbessert." || got.Tags != "browser" || got.Moniker != "firefox" ||
			got.InstallerType != "wix" || got.ReleaseDate != "2026-03-20" ||
			got.InstallerURL != "https://download.mozilla.org/?product=firefox-latest" {
			t.Fatalf("de-DE parseWingetShow() = %+v", got)
		}
	})

	t.Run("ja-JP with fullwidth colons", func(t *testing.T) {
		raw := strings.Join([]string{
			"見つかりました Mozilla Firefox [Mozilla.Firefox]",
			"バージョン： 138.0.1",
			"公開元： Mozilla",
			"ホーム ページ： https://www.mozilla.org/firefox/",
			"リリース ノート：",
			"  安定性を向上。",
			"インストーラー：",
			"  インストーラーの種類： portable",
			"  リリース日： 2026-03-20",
		}, "\n")
		got := parseWingetShow(raw)
		if got.Name != "Mozilla Firefox" || got.ID != "Mozilla.Firefox" {
			t.Fatalf("header = (%q, %q), want (Mozilla Firefox, Mozilla.Firefox)", got.Name, got.ID)
		}
		if got.Version != "138.0.1" || got.Publisher != "Mozilla" || got.Homepage != "https://www.mozilla.org/firefox/" ||
			got.ReleaseNotes != "安定性を向上。" || got.InstallerType != "portable" || got.ReleaseDate != "2026-03-20" {
			t.Fatalf("ja-JP parseWingetShow() = %+v", got)
		}
	})
}
