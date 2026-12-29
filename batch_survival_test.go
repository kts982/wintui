package main

import (
	"context"
	"io"
	"path/filepath"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"
)

// realHistoryFile points the history write-points at a real file in a temp dir.
func realHistoryFile(t *testing.T) func() historyEnvelope {
	t.Helper()
	path := filepath.Join(t.TempDir(), historyFileName)
	orig := historyRecordFn
	historyRecordFn = func(rec historyRecord) (string, error) { return recordHistoryTo(path, rec) }
	t.Cleanup(func() { historyRecordFn = orig })
	return func() historyEnvelope {
		env, err := loadHistoryFrom(path)
		if err != nil {
			t.Fatalf("loadHistoryFrom: %v", err)
		}
		return env
	}
}

func statuses(rec historyRecord) string {
	var parts []string
	for _, it := range rec.Items {
		parts = append(parts, it.ID+"="+it.Status)
	}
	return strings.Join(parts, " ")
}

func upgradeItem(id string) batchItem {
	return newBatchItem(retryOpUpgrade, workspaceItem{pkg: Package{ID: id, Name: id, Source: "winget"}, installed: "1", available: "2"})
}

func TestRecordHistorySameIDReplaces(t *testing.T) {
	load := realHistoryFile(t)
	saveHistoryRecord("one", historyTriggerCLIAll, []historyItem{{ID: "A", Status: historyStatusPending}})
	saveHistoryRecord("two", historyTriggerCLIAll, []historyItem{{ID: "B", Status: historyStatusOK}})
	saveHistoryRecord("one", historyTriggerCLIAll, []historyItem{{ID: "A", Status: historyStatusOK}})

	env := load()
	if len(env.Records) != 2 {
		t.Fatalf("records = %d, want 2", len(env.Records))
	}
	if last := env.Records[1]; last.ID != "one" || last.Summary.OK != 1 || last.Summary.Pending != 0 {
		t.Errorf("last record = %+v, want the final version of batch one", last)
	}
}

// What is on disk while each package runs is what is left when WinTUI is
// killed at that moment. It must be one record that says what is known.
func TestCLIUpgradeSavesProgressAndRunsTerminalClosersLast(t *testing.T) {
	raw := []Package{
		{ID: "Microsoft.WindowsTerminal", Source: "winget", Version: "1", Available: "2"},
		{ID: "Microsoft.PowerShell", Source: "winget", Version: "1", Available: "2"},
		{ID: "A.Pkg", Source: "winget", Version: "1", Available: "2"},
		{ID: "B.Pkg", Source: "winget", Version: "1", Available: "2"},
	}
	want := []string{
		"A.Pkg=pending B.Pkg=skipped Microsoft.PowerShell=skipped Microsoft.WindowsTerminal=skipped",
		"A.Pkg=ok B.Pkg=pending Microsoft.PowerShell=skipped Microsoft.WindowsTerminal=skipped",
		"A.Pkg=ok B.Pkg=ok Microsoft.PowerShell=pending Microsoft.WindowsTerminal=skipped",
		"A.Pkg=ok B.Pkg=ok Microsoft.PowerShell=ok Microsoft.WindowsTerminal=pending",
	}
	runs := map[string]func(io.Writer) error{
		"all": func(out io.Writer) error {
			return upgradeAll(context.Background(), raw, DefaultSettings(), out)
		},
		"id": func(out io.Writer) error {
			ids := []string{"microsoft.windowsterminal", "Microsoft.PowerShell", "A.Pkg", "B.Pkg"}
			return upgradeIDs(context.Background(), ids, raw, DefaultSettings(), out)
		},
	}
	for name, run := range runs {
		t.Run(name, func(t *testing.T) {
			load := realHistoryFile(t)
			origStream, origExit := streamUpgradeFn, cliExitCode
			t.Cleanup(func() { streamUpgradeFn, cliExitCode = origStream, origExit })
			var got []string
			streamUpgradeFn = func(context.Context, Package, io.Writer) error {
				env := load()
				if len(env.Records) != 1 {
					t.Fatalf("records mid-batch = %d, want 1", len(env.Records))
				}
				got = append(got, statuses(env.Records[0]))
				return nil
			}
			var out strings.Builder
			if err := run(&out); err != nil {
				t.Fatal(err)
			}
			if strings.Join(got, "\n") != strings.Join(want, "\n") {
				t.Errorf("history during the run:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
			}
			env := load()
			if len(env.Records) != 1 || env.Records[0].Summary.OK != 4 || env.Records[0].Items[0].Notes != "" {
				t.Errorf("final history = %+v, want one record with 4 ok and no progress notes", env.Records)
			}
			if n := strings.Count(out.String(), "possibly this one"); n != 2 {
				t.Errorf("warnings printed = %d, want 2:\n%s", n, out.String())
			}
		})
	}
}

func TestCLIImportSavesProgress(t *testing.T) {
	load := realHistoryFile(t)
	orig := importInstallFn
	t.Cleanup(func() { importInstallFn = orig })
	var got []string
	importInstallFn = func(context.Context, Package, string) (string, error) {
		got = append(got, statuses(load().Records[0]))
		return "", nil
	}
	if err := executeImport(io.Discard, []importPkg{{ID: "A.Pkg"}, {ID: "B.Pkg"}}); err != nil {
		t.Fatal(err)
	}
	if want := "A.Pkg=pending B.Pkg=skipped|A.Pkg=ok B.Pkg=pending"; strings.Join(got, "|") != want {
		t.Errorf("history during the run = %q, want %q", strings.Join(got, "|"), want)
	}
	if env := load(); len(env.Records) != 1 || env.Records[0].Summary.OK != 2 {
		t.Errorf("final history = %+v, want one record with 2 ok", env.Records)
	}
}

func TestTUIImportSavesProgress(t *testing.T) {
	load := realHistoryFile(t)
	m := newImportModel()
	m.active = true
	m.state = importConfirm
	m.packages = []importPkg{{ID: "A.Pkg"}, {ID: "B.Pkg"}}
	m.selected = map[int]bool{0: true, 1: true}

	m, _, _ = m.update(keyMsg("y"), nil)
	if got := statuses(load().Records[0]); got != "A.Pkg=pending B.Pkg=skipped" {
		t.Errorf("during A: %q", got)
	}
	m, _, _ = m.update(singleImportInstallDoneMsg{index: 0}, nil)
	if got := statuses(load().Records[0]); got != "A.Pkg=ok B.Pkg=pending" {
		t.Errorf("during B: %q", got)
	}
	m.update(singleImportInstallDoneMsg{index: 1}, nil)
	env := load()
	if len(env.Records) != 1 || statuses(env.Records[0]) != "A.Pkg=ok B.Pkg=ok" {
		t.Errorf("final history = %+v, want one record, both ok", env.Records)
	}
}

func TestTUIBatchSavesProgress(t *testing.T) {
	load := realHistoryFile(t)
	m := newExecModal(retryOpUpgrade, []batchItem{upgradeItem("A.Pkg"), upgradeItem("B.Pkg"), upgradeItem("C.Pkg")})
	m.phase = execPhaseRunning
	var sc screen = workspaceScreen{state: workspaceExecuting, modal: &m, ctx: context.Background(), cancel: func() {}}

	sc, _ = sc.(workspaceScreen).processNextBatchItem()
	if got := statuses(load().Records[0]); got != "A.Pkg=pending B.Pkg=skipped C.Pkg=skipped" {
		t.Errorf("during A: %q", got)
	}
	sc, _ = sc.update(streamDoneMsg{})
	if got := statuses(load().Records[0]); got != "A.Pkg=ok B.Pkg=pending C.Pkg=skipped" {
		t.Errorf("during B: %q", got)
	}
	// Esc replaces the progress record; its items were cancelled, not lost.
	sc.update(keyMsg("esc"))
	env := load()
	if len(env.Records) != 1 || statuses(env.Records[0]) != "A.Pkg=ok B.Pkg=skipped C.Pkg=skipped" {
		t.Fatalf("after esc = %+v, want one record", env.Records)
	}
	if n := env.Records[0].Items[1].Notes; n != "" {
		t.Errorf("cancelled item kept a progress note: %q", n)
	}
}

func TestSortBatchItemsTerminalClosersThenSelf(t *testing.T) {
	install := newBatchItem(retryOpInstall, workspaceItem{pkg: Package{ID: "Microsoft.PowerShell.Preview"}})
	got := sortBatchItems([]batchItem{
		upgradeItem("Microsoft.WindowsTerminal"), upgradeItem("Microsoft.PowerShell"), install, upgradeItem("A.Pkg"),
	})
	var ids []string
	for _, bi := range got {
		ids = append(ids, bi.item.pkg.ID)
	}
	want := "Microsoft.PowerShell.Preview A.Pkg Microsoft.PowerShell Microsoft.WindowsTerminal"
	if strings.Join(ids, " ") != want {
		t.Errorf("order = %v, want %s", ids, want)
	}
	m := newExecModal(retryOpUpgrade, got)
	_, body, _ := m.viewReview()
	if n := strings.Count(strings.Join(body, "\n"), "possibly this one"); n != 2 {
		t.Errorf("review shows %d warnings, want 2", n)
	}
}

// Another program asking the console to close (bubbletea's InterruptMsg) must
// not end a running batch, and must end an idle WinTUI without an error.
func TestConsoleCloseRequest(t *testing.T) {
	msg := deferConsoleClose(nil, tea.InterruptMsg{})
	if _, ok := msg.(consoleCloseMsg); !ok {
		t.Fatalf("filter returned %T, want consoleCloseMsg", msg)
	}
	if other := deferConsoleClose(nil, tea.QuitMsg{}); other != (tea.QuitMsg{}) {
		t.Errorf("filter changed an unrelated message to %T", other)
	}
	withPhase := func(p execModalPhase) screen {
		m := newExecModal(retryOpUpgrade, []batchItem{upgradeItem("A.Pkg")})
		m.phase = p
		return workspaceScreen{modal: &m}
	}
	cases := []struct {
		name  string
		sc    screen
		stays bool
	}{
		{"idle", workspaceScreen{}, false},
		{"review", withPhase(execPhaseReview), false},
		{"running", withPhase(execPhaseRunning), true},
		{"results", withPhase(execPhaseComplete), true},
		{"importing", workspaceScreen{importer: importModel{active: true, state: importInstalling}}, true},
		{"cleanup idle", cleanupScreen{}, false},
		{"cleanup deleting", cleanupScreen{state: cleanupExecuting}, true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			a := newApp(nil)
			a.screens[a.currentScreenID()] = c.sc
			next, cmd := a.Update(msg)
			if quit := next.(app).quitting; quit == c.stays || (cmd != nil) == c.stays {
				t.Errorf("quitting = %v, cmd set = %v; want stays = %v", quit, cmd != nil, c.stays)
			}
		})
	}
}
