package main

import (
	"reflect"
	"strings"
	"testing"

	"charm.land/bubbles/v2/key"
	tea "charm.land/bubbletea/v2"
)

type stubStateMsg string

type stubScreen struct {
	log []string
}

func (s stubScreen) init() tea.Cmd { return nil }

func (s stubScreen) update(msg tea.Msg) (screen, tea.Cmd) {
	switch msg := msg.(type) {
	case stubStateMsg:
		s.log = append(s.log, string(msg))
		return s, nil
	case tea.KeyPressMsg:
		switch msg.String() {
		case "b":
			return s, tea.Batch(
				func() tea.Msg { return stubStateMsg("first") },
				func() tea.Msg { return stubStateMsg("second") },
			)
		}
	}
	return s, nil
}

func (s stubScreen) view(width, height int) string { return "" }

func (s stubScreen) helpKeys() []key.Binding { return nil }

func TestBackgroundScreenCommandsStayOwnedByOriginatingScreen(t *testing.T) {
	a := app{
		activeTab: 0,
		screens: map[screenID]screen{
			screenWorkspace: stubScreen{},
			screenCleanup:   stubScreen{},
		},
	}

	var cmd tea.Cmd
	a, cmd = a.updateScreen(screenWorkspace, tea.KeyPressMsg{Code: 'b'})
	if cmd == nil {
		t.Fatal("expected command from stub screen")
	}

	msg := cmd()
	batch, ok := msg.(tea.BatchMsg)
	if !ok {
		t.Fatalf("wrapped command produced %T, want tea.BatchMsg", msg)
	}

	a.activeTab = 1 // Cleanup tab active while workspace commands continue

	for _, sub := range batch {
		model, _ := a.Update(sub())
		a = model.(app)
	}

	wsScreen, ok := a.screens[screenWorkspace].(stubScreen)
	if !ok {
		t.Fatal("workspace screen missing or wrong type")
	}
	if got, want := wsScreen.log, []string{"first", "second"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("workspace screen log = %#v, want %#v", got, want)
	}

	cleanScreen, ok := a.screens[screenCleanup].(stubScreen)
	if !ok {
		t.Fatal("cleanup screen missing or wrong type")
	}
	if len(cleanScreen.log) != 0 {
		t.Fatalf("cleanup screen unexpectedly received background updates: %#v", cleanScreen.log)
	}
}

func TestPackageDataChangedTriggersRefresh(t *testing.T) {
	a := app{
		activeTab: 1, // Cleanup
		screens: map[screenID]screen{
			screenWorkspace: stubScreen{},
			screenCleanup:   stubScreen{},
		},
	}

	_, cmd := a.Update(packageDataChangedMsg{origin: screenCleanup})
	if cmd == nil {
		t.Fatal("expected refresh command")
	}
	if _, ok := a.screens[screenWorkspace].(workspaceScreen); !ok {
		t.Fatalf("workspace screen was not recreated: %T", a.screens[screenWorkspace])
	}
}

func TestRenderLogoUsesCompactHeaderOnShortTerminals(t *testing.T) {
	a := newApp(nil)
	a.width = 100
	a.height = 24

	got := a.renderLogo()
	if !strings.Contains(got, "WinTUI") {
		t.Fatalf("renderLogo() = %q, want compact title", got)
	}
	if strings.Contains(got, asciiLogo[0]) {
		t.Fatalf("renderLogo() = %q, did not expect full ASCII logo in compact mode", got)
	}
}

func TestRenderLogoUsesFullAsciiLogoOnLargeTerminals(t *testing.T) {
	a := newApp(nil)
	a.width = 140
	a.height = 40

	got := a.renderLogo()
	if !strings.Contains(got, asciiLogo[0]) {
		t.Fatalf("renderLogo() = %q, want full ASCII logo", got)
	}
}

func TestConfirmModalBlocksGlobalTabSwitchShortcuts(t *testing.T) {
	ws := newWorkspaceScreen()
	ws.state = workspaceConfirm
	ws.modal = &execModal{phase: execPhaseReview}
	a := app{
		activeTab: 0,
		screens: map[screenID]screen{
			screenWorkspace: ws,
		},
	}

	model, _ := a.Update(tea.KeyPressMsg{Code: '2', Text: "2"})
	got := model.(app)

	if got.activeTab != 0 {
		t.Fatalf("activeTab = %d, want 0 (modal should block)", got.activeTab)
	}
}

func TestDetailOverlayBlocksGlobalTabSwitchShortcuts(t *testing.T) {
	ws := newWorkspaceScreen()
	ws.detail = detailPanel{state: detailReady}
	a := app{
		activeTab: 0,
		screens: map[screenID]screen{
			screenWorkspace: ws,
		},
	}

	model, _ := a.Update(tea.KeyPressMsg{Code: '2', Text: "2"})
	got := model.(app)

	if got.activeTab != 0 {
		t.Fatalf("activeTab = %d, want 0 (detail should block)", got.activeTab)
	}
}

func TestStartRetryMsgTriggersActionImmediately(t *testing.T) {
	req := retryRequest{
		Op: retryOpInstall,
		ID: "Test.App",
	}
	a := newApp(&req)

	cmd := a.Init()
	if cmd == nil {
		t.Fatalf("Expected Init to return a batch command, got nil")
	}
}

func TestWrapScreenCmdPassesThroughQuitMsg(t *testing.T) {
	a := newApp(nil)

	cmd := a.wrapScreenCmd(screenWorkspace, tea.Quit)
	if cmd == nil {
		t.Fatal("expected wrapped quit command")
	}

	msg := cmd()
	if _, ok := msg.(tea.QuitMsg); !ok {
		t.Fatalf("wrapped quit command produced %T, want tea.QuitMsg", msg)
	}
}

// TestQuitViewKeepsScreenMode guards the "[?1u" prompt leak: if the final
// frame leaves the alt screen, bubbletea re-pushes and re-queries the kitty
// keyboard flags while shutting down, and the terminal's reply arrives after
// input reading stopped. The quit frame must keep the running view's screen
// mode and keyboard settings so no query is sent.
func TestQuitViewKeepsScreenMode(t *testing.T) {
	a := newApp(nil)
	a.width = 80
	a.height = 24
	running := a.View()

	a.quitting = true
	quit := a.View()
	if quit.AltScreen != running.AltScreen {
		t.Errorf("quit view AltScreen = %v, want %v (same as the running view)", quit.AltScreen, running.AltScreen)
	}
	if quit.KeyboardEnhancements != running.KeyboardEnhancements {
		t.Errorf("quit view KeyboardEnhancements = %+v, want %+v", quit.KeyboardEnhancements, running.KeyboardEnhancements)
	}
}

func TestTabHitTestMatchesRenderedBoxedTabs(t *testing.T) {
	ws := newWorkspaceScreen()
	ws.items = []workspaceItem{
		{pkg: Package{ID: "A.Pkg", Available: "2.0"}, upgradeable: true},
		{pkg: Package{ID: "B.Pkg", Available: "3.0"}, upgradeable: true},
	}
	a := newApp(nil)
	a.width = 140
	a.height = 40
	a.screens[screenWorkspace] = ws

	// Left margin column 0 is outside all tabs.
	if got := a.tabHitTest(0); got != -1 {
		t.Errorf("tabHitTest(0) = %d, want -1", got)
	}

	// Verify every tab's left, middle, and right rendered columns hit that tab.
	x := 1
	for i := range tabs {
		w := len([]rune(stripANSI(strings.Split(a.tabBoxStyle(i).Render(a.tabLabel(i)), "\n")[0])))
		for _, probe := range []int{x, x + w/2, x + w - 1} {
			if got := a.tabHitTest(probe); got != i {
				t.Errorf("tab %d (%q): tabHitTest(%d) = %d, want %d (span [%d,%d))",
					i, a.tabLabel(i), probe, got, i, x, x+w)
			}
		}
		x += w
	}
	if got := a.tabHitTest(x); got != -1 {
		t.Errorf("tabHitTest(past last tab %d) = %d, want -1", x, got)
	}

	// Clicking any of the 3 boxed tab rows (top border, label, bottom border) switches tabs.
	tabTop := strings.Count(a.renderLogo(), "\n")
	tabHeight := strings.Count(a.renderTabBar(), "\n")
	if tabHeight != 3 {
		t.Fatalf("expected 3-row boxed tab bar, got %d", tabHeight)
	}
	// Column inside the last tab (Settings).
	lastTabX := x - 2
	for rowOffset := range tabHeight {
		a.activeTab = 0
		model, _ := a.Update(tea.MouseClickMsg{
			X:      lastTabX,
			Y:      tabTop + rowOffset,
			Button: tea.MouseLeft,
		})
		got := model.(app)
		if got.activeTab != len(tabs)-1 {
			t.Errorf("click on tab row +%d (Y=%d, X=%d): activeTab = %d, want %d",
				rowOffset, tabTop+rowOffset, lastTabX, got.activeTab, len(tabs)-1)
		}
	}
}

func TestLogoTickStopsInCompactModeAndRestartsOnExpand(t *testing.T) {
	a := newApp(nil)
	// Compact dimensions (80x24): logoTickMsg stops the animation loop.
	a.logoTickRunning = true
	model, cmd := a.Update(logoTickMsg{})
	a = model.(app)
	if cmd != nil {
		t.Fatal("expected nil cmd for logoTickMsg in compact header mode")
	}
	if a.logoTickRunning {
		t.Fatal("expected logoTickRunning=false after stopping in compact mode")
	}

	// Expanding to full header restarts the ticker once.
	model, cmd = a.Update(tea.WindowSizeMsg{Width: 140, Height: 40})
	a = model.(app)
	if !a.logoTickRunning {
		t.Fatal("expected logoTickRunning=true after expanding to full header")
	}
	if cmd == nil {
		t.Fatal("expected non-nil cmd to start logo ticker on expand")
	}

	// A second resize while the ticker runs must not start another one (two
	// tick chains would run the animation at double speed).
	model, cmd = a.Update(tea.WindowSizeMsg{Width: 150, Height: 45})
	a = model.(app)
	if !a.logoTickRunning {
		t.Fatal("expected logoTickRunning to stay true across a resize in full header mode")
	}
	if cmd != nil {
		t.Fatal("expected no new ticker from a resize while one is already running")
	}

	// In full header mode every tick schedules the next one.
	for range 5 {
		model, cmd = a.Update(logoTickMsg{})
		a = model.(app)
		if cmd == nil {
			t.Fatal("expected logoTickMsg to reschedule in full header mode")
		}
	}
}
