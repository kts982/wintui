package main

import (
	"fmt"
	"math"
	"strings"
	"time"

	"charm.land/bubbles/v2/help"
	"charm.land/bubbles/v2/key"
	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/harmonica"

	tea "charm.land/bubbletea/v2"
)

// ── Screen identifiers ─────────────────────────────────────────────

type screenID int

const (
	screenMenu screenID = iota // kept for compat, maps to tab 0
	screenWorkspace
	screenCleanup
	screenHealthcheck
	screenSettings
	screenHistory
)

// ── Tab definitions ────────────────────────────────────────────────

type tabDef struct {
	label string
	id    screenID
}

var tabs = []tabDef{
	{"Packages", screenWorkspace},
	{"Cleanup", screenCleanup},
	{"Health", screenHealthcheck},
	{"History", screenHistory},
	{"Settings", screenSettings},
}

// ── Shared messages ────────────────────────────────────────────────

type switchScreenMsg screenID

type streamMsg string

type streamProgressMsg int // percent 0-100

type streamDoneMsg struct {
	err       error
	retryArgs []string
}

type packageDataChangedMsg struct {
	origin screenID
}

// screenBlurMsg is dispatched to a screen when the user switches away from
// its tab. Screens use it to cancel transient work (in-flight scans, async
// fetches) without losing accumulated state.
type screenBlurMsg struct{}

// screenFocusMsg is the blur counterpart: dispatched to an already-created
// screen when its tab becomes active again (first activation goes through
// init instead). Screens whose data can change while they're hidden use it
// to refresh — the History tab reloads history.json here so records written
// by a concurrent CLI run appear. Screens that don't care ignore it.
type screenFocusMsg struct{}

type screenCmdMsg struct {
	target screenID
	msg    tea.Msg
}

// ── Screen interface ───────────────────────────────────────────────

type screen interface {
	init() tea.Cmd
	update(msg tea.Msg) (screen, tea.Cmd)
	view(width, height int) string
	helpKeys() []key.Binding // keybindings for the help bar
}

type globalShortcutBlocker interface {
	blocksGlobalShortcuts() bool
}

// consoleCloseMsg replaces bubbletea's InterruptMsg, which ends the program
// at once and with an error. In raw mode a typed Ctrl+C is a key press, so an
// interrupt always comes from another program: typically an installer that
// asks the programs in this console to close.
type consoleCloseMsg struct{}

func deferConsoleClose(_ tea.Model, msg tea.Msg) tea.Msg {
	if _, ok := msg.(tea.InterruptMsg); ok {
		return consoleCloseMsg{}
	}
	return msg
}

// consoleCloseRefuser is implemented by screens with work that such a request
// must not cut short.
type consoleCloseRefuser interface {
	refusesConsoleClose() bool
}

type fullHelpProvider interface {
	fullHelpKeys() [][]key.Binding
}

// themeAware is implemented by screens (and sub-components) that hold
// styles inside model state — spinners, text inputs, viewport borders,
// progress bars. setActiveTheme only refreshes package-level state, so
// these need an explicit retheme pass.
//
// applyTheme returns the updated value because screens are stored in
// app.screens as interface values backed by value receivers; pointer
// mutation would not survive.
type themeAware interface {
	applyTheme() screen
}

// themeChangedMsg signals that the active theme/palette has changed
// and every live screen should re-derive its model-held styles.
// Dispatched by the Settings screen after a theme cycle, and by the
// app itself after a tea.BackgroundColorMsg flips the light/dark
// variant. wrapScreenCmd has a passthrough case so it isn't routed
// back to the originating screen.
type themeChangedMsg struct{}

// settingsReloadedMsg signals that settings.json was re-read into memory
// because another process changed it (reloadSettingsIfChangedOnDisk). App
// scope like themeChangedMsg: the theme is re-applied and every screen sees
// it, so the Settings screen can reset its unsaved-edits baseline.
type settingsReloadedMsg struct{}

// emitSettingsReloaded is the tea.Cmd a screen returns after a reload.
func emitSettingsReloaded() tea.Msg { return settingsReloadedMsg{} }

// ── ASCII art header ───────────────────────────────────────────────

var asciiLogo = []string{
	`██╗    ██╗ ██╗ ███╗   ██╗ ████████╗ ██╗   ██╗ ██╗`,
	`██║    ██║ ██║ ████╗  ██║ ╚══██╔══╝ ██║   ██║ ██║`,
	`██║ █╗ ██║ ██║ ██╔██╗ ██║    ██║    ██║   ██║ ██║`,
	`██║███╗██║ ██║ ██║╚██╗██║    ██║    ██║   ██║ ██║`,
	`╚███╔███╔╝ ██║ ██║ ╚████║    ██║    ╚██████╔╝ ██║`,
	` ╚══╝╚══╝  ╚═╝ ╚═╝  ╚═══╝    ╚═╝     ╚═════╝  ╚═╝`,
}

// ── App model ──────────────────────────────────────────────────────

type logoTickMsg struct{}

// logoRow holds a spring-animated color offset for one logo line.
type logoRow struct {
	pos float64 // current color offset (fractional index into gradient)
	vel float64 // current velocity
}

type startRetryMsg struct {
	req retryRequest
}

type app struct {
	activeTab       int
	screens         map[screenID]screen
	help            help.Model
	width           int
	height          int
	quitting        bool
	showFullHelp    bool
	logoRows        []logoRow
	logoSpring      harmonica.Spring
	logoTime        float64 // accumulated time for wave target
	logoTickRunning bool
	retryReq        *retryRequest
	// bgIsDark mirrors the detected terminal background. Default true
	// because the overwhelming majority of terminals are dark and our
	// theme assumes dark on first frame. Updated when a
	// tea.BackgroundColorMsg arrives.
	bgIsDark bool
}

func newApp(retryReq *retryRequest) app {
	h := help.New()
	restyleHelp(&h)

	rows := make([]logoRow, len(asciiLogo))
	for i := range rows {
		rows[i].pos = float64(i) // start each row at a different offset
	}

	a := app{
		activeTab:  0,
		screens:    make(map[screenID]screen),
		help:       h,
		width:      80,
		height:     24,
		logoRows:   rows,
		logoSpring: harmonica.NewSpring(harmonica.FPS(15), 2.0, 0.8),
		retryReq:   retryReq,
		bgIsDark:   true,
	}
	if retryReq != nil {
		a.activeTab = tabForRetry(*retryReq)
	}
	a.screens[tabs[a.activeTab].id] = createScreen(tabs[a.activeTab].id)
	return a
}

// restyleHelp paints all six help slots from the active palette.
// Earlier versions only set ShortKey/ShortDesc/ShortSeparator and
// left the full-help slots at bubbles' defaults. Called from newApp
// and after every theme change.
func restyleHelp(h *help.Model) {
	keyStyle := lipgloss.NewStyle().Foreground(accent)
	descStyle := lipgloss.NewStyle().Foreground(dim)
	sepStyle := lipgloss.NewStyle().Foreground(dim)

	h.Styles.ShortKey = keyStyle
	h.Styles.ShortDesc = descStyle
	h.Styles.ShortSeparator = sepStyle
	h.Styles.FullKey = keyStyle
	h.Styles.FullDesc = descStyle
	h.Styles.FullSeparator = sepStyle
	h.Styles.Ellipsis = sepStyle
}

// rethemeScreens walks the screens map and lets every screen that
// implements themeAware swap in a refreshed value. Called after
// setActiveTheme so model-held styles (spinners, text inputs,
// viewports, progress bars) follow the package-level rebind.
func (a app) rethemeScreens() app {
	for id, s := range a.screens {
		if ta, ok := s.(themeAware); ok {
			a.screens[id] = ta.applyTheme()
		}
	}
	return a
}

func logoTick() tea.Cmd {
	return tea.Tick(66*time.Millisecond, func(time.Time) tea.Msg { // ~15 FPS
		return logoTickMsg{}
	})
}

func (a app) Init() tea.Cmd {
	cmds := []tea.Cmd{
		a.wrapScreenCmd(a.currentScreenID(), a.activeScreen().init()),
		// tea.RequestBackgroundColor is itself a tea.Cmd (signature
		// func() tea.Msg), so reference it without parens. The reply
		// arrives asynchronously; the first frames render with the
		// assumed-dark default until it lands.
		tea.RequestBackgroundColor,
	}
	if !a.useCompactHeader() {
		cmds = append(cmds, logoTick())
	}
	if a.retryReq != nil {
		req := *a.retryReq
		cmds = append(cmds, func() tea.Msg { return startRetryMsg{req: req} })
	}
	return tea.Batch(cmds...)
}

func (a app) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		a.width = msg.Width
		a.height = msg.Height
		if !a.useCompactHeader() && !a.logoTickRunning {
			a.logoTickRunning = true
			next, screenCmd := a.updateScreen(a.currentScreenID(), msg)
			return next, tea.Batch(screenCmd, logoTick())
		}

	case consoleCloseMsg:
		if r, ok := a.activeScreen().(consoleCloseRefuser); ok && r.refusesConsoleClose() {
			return a, nil
		}
		a.quitting = true
		return a, tea.Quit

	case tea.KeyPressMsg:
		blockGlobalShortcuts := false
		if blocker, ok := a.activeScreen().(globalShortcutBlocker); ok {
			blockGlobalShortcuts = blocker.blocksGlobalShortcuts()
		}
		switch msg.String() {
		case "ctrl+c", "ctrl+q":
			a.quitting = true
			return a, tea.Quit
		case "q":
			// Don't quit if the active screen blocks shortcuts (modal, detail, executing) or has text input
			if !blockGlobalShortcuts && !a.screenHasTextInput() {
				a.quitting = true
				return a, tea.Quit
			}
		case "?":
			if !blockGlobalShortcuts && !a.screenHasTextInput() {
				a.showFullHelp = !a.showFullHelp
				return a, nil
			}
		// Number keys switch tabs
		case "tab":
			if blockGlobalShortcuts {
				break
			}
			idx := (a.activeTab + 1) % len(tabs)
			return a.switchTab(idx)
		case "shift+tab":
			if blockGlobalShortcuts {
				break
			}
			idx := (a.activeTab - 1 + len(tabs)) % len(tabs)
			return a.switchTab(idx)
		case "1", "2", "3", "4", "5", "6", "7":
			if blockGlobalShortcuts {
				break
			}
			idx := int(msg.String()[0]-'0') - 1
			if idx >= 0 && idx < len(tabs) {
				return a.switchTab(idx)
			}
		}

	case tea.MouseClickMsg:
		if msg.Button == tea.MouseLeft {
			blocked := false
			if blocker, ok := a.activeScreen().(globalShortcutBlocker); ok && blocker.blocksGlobalShortcuts() {
				blocked = true
			}
			if !blocked {
				// Check if click falls within the boxed tab bar rows.
				tabTop := strings.Count(a.renderLogo(), "\n")
				tabHeight := strings.Count(a.renderTabBar(), "\n")
				if msg.Y >= tabTop && msg.Y < tabTop+tabHeight {
					if idx := a.tabHitTest(msg.X); idx >= 0 {
						return a.switchTab(idx)
					}
				}
			}
		}
		// Forward with Y translated to content-relative rows so screens
		// don't have to know the chrome height — it varies between the
		// full and compact headers.
		msg.Y -= a.screenContentTop()
		return a.updateScreen(a.currentScreenID(), msg)

	case logoTickMsg:
		if a.useCompactHeader() {
			a.logoTickRunning = false
			return a, nil
		}
		a.logoTickRunning = true
		n := float64(len(logoGradient))
		a.logoTime += 0.05
		for i := range a.logoRows {
			// Each row targets a sine-wave offset, staggered by row index
			target := math.Mod(a.logoTime+float64(i)*1.0, n)
			a.logoRows[i].pos, a.logoRows[i].vel = a.logoSpring.Update(
				a.logoRows[i].pos, a.logoRows[i].vel, target,
			)
		}
		return a, logoTick()

	case screenCmdMsg:
		if msg.msg == nil {
			return a, nil
		}
		if switchMsg, ok := msg.msg.(switchScreenMsg); ok {
			return a.handleSwitchScreen(switchMsg)
		}
		return a.updateScreen(msg.target, msg.msg)

	case switchScreenMsg:
		return a.handleSwitchScreen(msg)

	case packageDataChangedMsg:
		return a.handlePackageDataChanged(msg)

	case tea.BackgroundColorMsg:
		dark := msg.IsDark()
		if dark == a.bgIsDark {
			return a, nil
		}
		a.bgIsDark = dark
		setActiveTheme(normalizeTheme(appSettings.Theme), a.bgIsDark)
		restyleHelp(&a.help)
		return a.rethemeScreens(), nil

	case themeChangedMsg:
		setActiveTheme(normalizeTheme(appSettings.Theme), a.bgIsDark)
		restyleHelp(&a.help)
		return a.rethemeScreens(), nil

	case settingsReloadedMsg:
		// Re-apply the (possibly changed) theme, then let every existing
		// screen react — the Settings screen resets its baseline.
		setActiveTheme(normalizeTheme(appSettings.Theme), a.bgIsDark)
		restyleHelp(&a.help)
		a = a.rethemeScreens()
		var cmds []tea.Cmd
		for id, sc := range a.screens {
			next, cmd := sc.update(msg)
			a.screens[id] = next
			cmds = append(cmds, a.wrapScreenCmd(id, cmd))
		}
		return a, tea.Batch(cmds...)
	}

	return a.updateScreen(a.currentScreenID(), msg)
}

func (a app) switchTab(idx int) (app, tea.Cmd) {
	if idx == a.activeTab {
		return a, nil
	}
	// Notify the outgoing screen so it can cancel transient work (e.g. the
	// cleanup tab cancels in-flight scans on blur). The blur cmd is batched
	// with the new screen's setup so both run on the same tick.
	var blurCmd tea.Cmd
	prevID := tabs[a.activeTab].id
	if prevS, ok := a.screens[prevID]; ok {
		var s screen
		s, blurCmd = prevS.update(screenBlurMsg{})
		a.screens[prevID] = s
		blurCmd = a.wrapScreenCmd(prevID, blurCmd)
	}
	a.activeTab = idx
	a.showFullHelp = false
	id := tabs[idx].id
	if s, ok := a.screens[id]; ok {
		var sizeCmd tea.Cmd
		s, sizeCmd = a.applyCurrentSize(id, s)
		var focusCmd tea.Cmd
		s, focusCmd = s.update(screenFocusMsg{})
		a.screens[id] = s
		return a, tea.Batch(blurCmd, sizeCmd, a.wrapScreenCmd(id, focusCmd))
	}
	s := createScreen(id)
	var sizeCmd tea.Cmd
	s, sizeCmd = a.applyCurrentSize(id, s)
	a.screens[id] = s
	return a, tea.Batch(blurCmd, sizeCmd, a.wrapScreenCmd(id, s.init()))
}

// screenContentTop returns the absolute terminal row where the active
// screen's content begins. Everything above it is chrome: the (full or
// compact) logo, the tab bar, and the separator line — exactly the prefix
// View() renders before the screen content.
func (a app) screenContentTop() int {
	return strings.Count(a.renderLogo()+a.renderTabBar()+"\n", "\n")
}

func (a app) View() tea.View {
	if a.quitting {
		// Stay on the alt screen for the final frame and let the renderer's
		// close leave it. A frame that switches screens makes bubbletea push
		// the kitty keyboard flags again and query them (CSI ? u); during
		// shutdown nothing reads the reply, so terminals that answer it
		// (Windows Terminal 1.25+) leak "[?1u" into the shell prompt.
		v := tea.NewView("")
		v.AltScreen = true
		return v
	}

	logo := a.renderLogo()
	tabBar := a.renderTabBar()

	var helpBar string
	if blocker, ok := a.activeScreen().(globalShortcutBlocker); !ok || !blocker.blocksGlobalShortcuts() {
		a.help.SetWidth(a.width - 4)
		if a.showFullHelp {
			if fp, ok := a.activeScreen().(fullHelpProvider); ok {
				helpBar = "  " + a.help.FullHelpView(fp.fullHelpKeys())
			}
		}
		if helpBar == "" {
			if short := a.help.ShortHelpView(a.activeScreen().helpKeys()); strings.TrimSpace(short) != "" {
				helpBar = "  " + short
			}
		}
	}

	chrome := logo + tabBar + "\n"
	chromeHeight := lipgloss.Height(chrome)
	helpHeight := lipgloss.Height(helpBar)
	contentHeight := a.height - chromeHeight - helpHeight - 1
	if contentHeight < 1 {
		contentHeight = 1
	}

	content := a.activeScreen().view(a.width, contentHeight)

	// Assemble: chrome + content + help at bottom
	rendered := chrome + content
	if helpBar != "" {
		rendered += "\n" + helpBar
	}
	renderedHeight := lipgloss.Height(rendered)
	if renderedHeight < a.height {
		// Insert padding before help bar to push it to the bottom
		pad := a.height - renderedHeight
		rendered = chrome + content
		if helpBar != "" {
			rendered += strings.Repeat("\n", pad+1) + helpBar
		} else {
			rendered += strings.Repeat("\n", pad)
		}
	}

	v := tea.NewView(rendered)
	v.AltScreen = true
	v.MouseMode = tea.MouseModeCellMotion
	v.WindowTitle = "WinTUI"

	// Optional terminal background tinting via OSC 11. Only paint when
	// the user explicitly opted in AND the active palette ships a
	// Background. The default theme intentionally doesn't, so toggling
	// the setting with no theme picked is a graceful no-op.
	if normalizeThemeBackground(appSettings.ThemeBackground) == ThemeBackgroundTheme {
		if activePalette.Background != nil {
			v.BackgroundColor = activePalette.Background
		}
		if activePalette.Foreground != nil {
			v.ForegroundColor = activePalette.Foreground
		}
	}

	return v
}

// ── Logo rendering ─────────────────────────────────────────────────

func (a app) useCompactHeader() bool {
	return a.height < 32 || a.width < 110
}

func (a app) adminBadge() string {
	if isElevated() {
		return lipgloss.NewStyle().Foreground(success).Render("● admin")
	}
	return lipgloss.NewStyle().Foreground(warning).Render("● user")
}

func (a app) renderLogo() string {
	badge := a.adminBadge()

	if a.useCompactHeader() {
		title := lipgloss.NewStyle().Foreground(accent).Bold(true).Render("WinTUI")
		subtitle := lipgloss.NewStyle().Foreground(dim).Italic(true).Render("Windows Package Manager")
		left := "  " + title + "  " + subtitle
		return left + "  " + badge + "\n"
	}

	n := len(logoGradient)
	var lines []string
	for i, line := range asciiLogo {
		idx := int(math.Round(a.logoRows[i].pos))
		idx = ((idx % n) + n) % n
		color := logoGradient[idx]
		styled := lipgloss.NewStyle().Foreground(color).Bold(true).Render(line)
		lines = append(lines, "  "+styled)
	}
	subtitle := lipgloss.NewStyle().Foreground(dim).Italic(true).Render("  Windows Package Manager")
	// Align badge with the end of the ASCII logo (~52 chars).
	logoWidth := len([]rune(asciiLogo[0])) + 2 // +2 for indent
	gap := max(logoWidth-lipgloss.Width(subtitle)-lipgloss.Width(badge), 2)
	subtitle += strings.Repeat(" ", gap) + badge
	lines = append(lines, subtitle)
	return strings.Join(lines, "\n") + "\n"
}

// ── Tab bar rendering ──────────────────────────────────────────────
//
// tabBoxActive/tabBoxInactive live in theme.go alongside the rest of
// the cached styles so the theme rebuild path owns the entire cache.

func (a app) tabLabel(i int) string {
	t := tabs[i]
	label := fmt.Sprintf("%d %s", i+1, t.label)
	// Add upgrade count badge to Packages tab.
	if t.id == screenWorkspace {
		if ws, ok := a.screens[screenWorkspace].(workspaceScreen); ok {
			if n := ws.upgradeCount(); n > 0 {
				label += fmt.Sprintf(" (%d↑)", n)
			}
		}
	}
	return label
}

func (a app) tabBoxStyle(i int) lipgloss.Style {
	if i == a.activeTab {
		return tabBoxActive
	}
	return tabBoxInactive
}

func (a app) renderTabBar() string {
	parts := make([]string, len(tabs))
	for i := range tabs {
		parts[i] = a.tabBoxStyle(i).Render(a.tabLabel(i))
	}
	bar := lipgloss.JoinHorizontal(lipgloss.Bottom, parts...)
	return lipgloss.NewStyle().PaddingLeft(1).Render(bar) + "\n"
}

// tabHitTest returns the tab index at x position, or -1.
func (a app) tabHitTest(x int) int {
	pos := 1 // matches renderTabBar's PaddingLeft(1)
	for i := range tabs {
		tabWidth := lipgloss.Width(a.tabBoxStyle(i).Render(a.tabLabel(i)))
		if x >= pos && x < pos+tabWidth {
			return i
		}
		pos += tabWidth
	}
	return -1
}

// screenHasTextInput returns true if the active screen has a text input field.
func (a app) screenHasTextInput() bool {
	switch s := a.activeScreen().(type) {
	case workspaceScreen:
		return s.searchActive || s.filter.active
	default:
		return false
	}
}

func (a app) currentScreenID() screenID {
	return tabs[a.activeTab].id
}

func (a app) activeScreen() screen {
	return a.screens[a.currentScreenID()]
}

func (a app) handleSwitchScreen(msg switchScreenMsg) (app, tea.Cmd) {
	for i, t := range tabs {
		if t.id == screenID(msg) {
			return a.switchTab(i)
		}
	}

	id := screenID(msg)
	if _, ok := a.screens[id]; ok {
		s := a.screens[id]
		var sizeCmd tea.Cmd
		s, sizeCmd = a.applyCurrentSize(id, s)
		a.screens[id] = s
		return a, sizeCmd
	}
	s := createScreen(id)
	var sizeCmd tea.Cmd
	s, sizeCmd = a.applyCurrentSize(id, s)
	a.screens[id] = s
	return a, tea.Batch(sizeCmd, a.wrapScreenCmd(id, s.init()))
}

func (a app) handlePackageDataChanged(msg packageDataChangedMsg) (app, tea.Cmd) {
	var cmds []tea.Cmd
	for _, id := range packageRefreshOrder(msg.origin) {
		if id == msg.origin {
			continue
		}
		s := createScreen(id)
		var sizeCmd tea.Cmd
		s, sizeCmd = a.applyCurrentSize(id, s)
		a.screens[id] = s
		cmds = append(cmds, sizeCmd, a.wrapScreenCmd(id, s.init()))
	}
	return a, tea.Sequence(cmds...)
}

func packageRefreshOrder(_ screenID) []screenID {
	return []screenID{screenWorkspace}
}

func (a app) updateScreen(id screenID, msg tea.Msg) (app, tea.Cmd) {
	s, ok := a.screens[id]
	var preCmd tea.Cmd
	if !ok {
		s = createScreen(id)
		s, preCmd = a.applyCurrentSize(id, s)
		a.screens[id] = s
	}

	next, cmd := s.update(msg)
	a.screens[id] = next
	return a, tea.Batch(preCmd, a.wrapScreenCmd(id, cmd))
}

func (a app) applyCurrentSize(id screenID, s screen) (screen, tea.Cmd) {
	if a.width <= 0 || a.height <= 0 {
		return s, nil
	}
	next, cmd := s.update(tea.WindowSizeMsg{Width: a.width, Height: a.height})
	return next, a.wrapScreenCmd(id, cmd)
}

func (a app) wrapScreenCmd(id screenID, cmd tea.Cmd) tea.Cmd {
	if cmd == nil {
		return nil
	}

	return func() tea.Msg {
		msg := cmd()
		switch msg := msg.(type) {
		case nil:
			return nil
		case tea.BatchMsg:
			wrapped := make(tea.BatchMsg, 0, len(msg))
			for _, sub := range msg {
				if sub == nil {
					continue
				}
				wrapped = append(wrapped, a.wrapScreenCmd(id, sub))
			}
			if len(wrapped) == 0 {
				return nil
			}
			return wrapped
		case screenCmdMsg:
			return msg
		case switchScreenMsg:
			return msg
		case packageDataChangedMsg:
			return msg
		case themeChangedMsg, settingsReloadedMsg:
			// App-scope messages; without this passthrough a screen's
			// emission would get wrapped into a screenCmdMsg and routed
			// right back to itself.
			return msg
		case tea.QuitMsg:
			return msg
		default:
			return screenCmdMsg{target: id, msg: msg}
		}
	}
}

// ── Helpers ────────────────────────────────────────────────────────

func createScreen(id screenID) screen {
	switch id {
	case screenWorkspace:
		return newWorkspaceScreen()
	case screenCleanup:
		return newCleanupScreen()
	case screenHealthcheck:
		return newHealthcheckScreen()
	case screenHistory:
		return newHistoryScreen()
	case screenSettings:
		return newSettingsScreen()
	default:
		return newWorkspaceScreen()
	}
}
