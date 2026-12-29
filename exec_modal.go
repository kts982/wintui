package main

import (
	"fmt"
	"strings"

	"charm.land/bubbles/v2/key"
	"charm.land/bubbles/v2/spinner"
	"charm.land/lipgloss/v2"
)

// execModalPhase tracks the current phase of the execution modal.
type execModalPhase int

const (
	execPhaseCountdown execModalPhase = iota // auto-update countdown before execution
	execPhaseReview                          // user reviews selected packages
	execPhaseRunning                         // batch is executing
	execPhaseComplete                        // all done, showing results
)

// execModal manages the multi-phase execution modal overlay.
// Review → Running → Complete, all within one modal.
type execModal struct {
	phase            execModalPhase
	action           retryOp // retryOpUpgrade, retryOpUninstall, etc.
	items            []batchItem
	itemMap          map[string]*batchItem
	idx              int // currently running item index
	spinner          spinner.Model
	forceElevated    bool // true when retrying via Ctrl+E
	showCommands     bool // review phase: expand per-item winget command preview
	scroll           int  // body scroll offset when content exceeds modal height
	countdown        int  // countdown seconds before an automatic batch starts
	selfAutoDeferred bool // WinTUI self-package was excluded from this auto batch
	cancelled        bool // the batch was cancelled with esc while running
	historyID        string
}

// saveHistory records the batch as it stands: its progress while items are
// still running or queued, its result once none are. Every save of one batch
// replaces the one before it.
func (m *execModal) saveHistory(selectedVersions map[string]string, cancelled bool) {
	if len(m.items) == 0 {
		return
	}
	if m.historyID == "" {
		m.historyID = newBatchID()
	}
	rec := buildTUIHistoryRecord(m.items, historyTriggerTUI, selectedVersions)
	if !cancelled {
		for i, bi := range m.items {
			switch bi.status {
			case batchRunning:
				rec.Items[i] = inFlightHistoryItem(rec.Items[i])
			case batchQueued:
				rec.Items[i] = queuedHistoryItem(rec.Items[i])
			}
		}
	}
	rec.ID = m.historyID
	_, _ = historyRecordFn(rec)
}

// terminalCloserLines warns about the items that may close the terminal.
func (m execModal) terminalCloserLines() []string {
	var lines []string
	for _, bi := range m.items {
		if bi.action == retryOpInstall {
			continue
		}
		if w := terminalCloserWarning(bi.item.pkg.ID); w != "" {
			lines = append(lines, "", warnStyle.Render(w))
		}
	}
	return lines
}

func newExecModal(action retryOp, items []batchItem) execModal {
	sp := spinner.New()
	sp.Spinner = spinner.Dot
	sp.Style = lipgloss.NewStyle().Foreground(accent)

	m := execModal{
		phase:   execPhaseReview,
		action:  action,
		items:   items,
		itemMap: make(map[string]*batchItem, len(items)),
		spinner: sp,
	}
	for i := range items {
		m.itemMap[items[i].item.key()] = &m.items[i]
	}
	return m
}

// applyTheme refreshes the spinner style from the active palette.
// Pointer receiver because workspaceScreen holds *execModal.
func (m *execModal) applyTheme() {
	if m == nil {
		return
	}
	m.spinner.Style = lipgloss.NewStyle().Foreground(accent)
}

func (m execModal) actionTitle() string {
	if m.action == retryOpApply {
		return "Apply"
	}
	s := string(m.action)
	return strings.ToUpper(s[:1]) + s[1:]
}

func (m execModal) actionVerb() string {
	switch m.action {
	case retryOpApply:
		return "Applying"
	case retryOpUpgrade:
		return "Upgrading"
	case retryOpUninstall:
		return "Uninstalling"
	default:
		return m.actionTitle() + "ing"
	}
}

func actionTitle(op retryOp) string {
	label := string(op)
	if label == "" {
		return "Apply"
	}
	return strings.ToUpper(label[:1]) + label[1:]
}

func renderActionTag(op retryOp) string {
	return lipgloss.NewStyle().Foreground(dim).Render("[" + actionTitle(op) + "]")
}

func (m execModal) pendingRestartCount() int {
	n := 0
	for _, bi := range m.items {
		if bi.status == batchPendingRestart {
			n++
		}
	}
	return n
}

func (m execModal) skippedCount() int {
	n := 0
	for _, bi := range m.items {
		if bi.status == batchSkipped {
			n++
		}
	}
	return n
}

func (m execModal) hasPendingSelfUpgrade() bool {
	return m.pendingRestartCount() > 0
}

func (m execModal) pendingSelfUpgradeItem() (batchItem, bool) {
	for _, bi := range m.items {
		if bi.status == batchPendingRestart {
			return bi, true
		}
	}
	return batchItem{}, false
}

// view renders the modal centered in the content area (below chrome).
func (m execModal) view(width, height int) string {
	maxW := min(width-8, 80)
	innerW := max(maxW-6, 20) // border(2) + padding(4)
	// Height budget breakdown:
	//   height = visual margin(2) + box chrome(4) + content rows
	//   where box chrome = border(top+bottom=2) + padding(top+bottom=2)
	//   and the 2-row visual margin keeps lipgloss.Place from clipping the
	//   bottom border against whatever the parent draws below us.
	maxContent := max(height-6, 5) // content rows we can fit (header+body+footer)

	var title string
	var body []string
	var actions string

	switch m.phase {
	case execPhaseCountdown:
		title, body, actions = m.viewCountdown()
	case execPhaseReview:
		title, body, actions = m.viewReview()
	case execPhaseRunning:
		title, body, actions = m.viewRunning()
	case execPhaseComplete:
		title, body, actions = m.viewComplete()
	}

	// Fixed header: title + separator.
	header := []string{
		sectionTitleStyle.Render(title),
		helpStyle.Render(strings.Repeat("─", innerW)),
	}

	// Fixed footer: blank line + actions (always visible).
	var footer []string
	if actions != "" {
		footer = []string{"", actions}
	}

	// Pre-wrap body lines to the inner width so our sliding window operates
	// on final rendered rows, not pre-wrap logical lines. Otherwise a single
	// wide command string can silently turn into 2–3 rows and push the
	// footer off-screen.
	wrappedBody := wrapModalLines(body, innerW)

	// Remaining space goes to the scrollable body.
	availableBody := maxContent - len(header) - len(footer)
	if availableBody < 1 {
		availableBody = 1
	}

	bodyWindow, scrollInfo := windowBody(wrappedBody, m.scroll, availableBody)
	if scrollInfo != "" && len(footer) >= 1 {
		// Append a compact scroll hint to the actions line so the user
		// knows there's more content and how to reach it.
		footer[len(footer)-1] = scrollInfo + "  •  " + footer[len(footer)-1]
	}

	lines := append([]string{}, header...)
	lines = append(lines, bodyWindow...)
	lines = append(lines, footer...)

	content := strings.Join(lines, "\n")

	// Render in a bordered box. We deliberately don't set MaxHeight —
	// lipgloss clips the bottom border when MaxHeight matches the natural
	// rendered size, so the budget above (availableBody + 2-row visual
	// margin) is what keeps the box within `height`.
	style := lipgloss.NewStyle().
		Width(maxW).
		Border(lipgloss.RoundedBorder()).
		BorderForeground(accent).
		Padding(1, 2)

	rendered := style.Render(content)

	// Center in the content area.
	return lipgloss.Place(width, height, lipgloss.Center, lipgloss.Center, rendered)
}

// wrapModalLines wraps each logical body line to width and flattens the
// result so the sliding window in view() operates on final visual rows.
// Blank entries stay blank (one row). Trailing/leading whitespace on
// already-short lines is preserved so indented command previews still
// look indented.
func wrapModalLines(lines []string, width int) []string {
	if width < 1 {
		width = 1
	}
	wrapper := lipgloss.NewStyle().Width(width).MaxWidth(width)
	out := make([]string, 0, len(lines))
	for _, line := range lines {
		if line == "" {
			out = append(out, "")
			continue
		}
		out = append(out, strings.Split(wrapper.Render(line), "\n")...)
	}
	return out
}

// windowBody returns a slice of body lines starting at scroll, fitting within
// window rows, plus a short scroll hint ("↑↓ N/total" style) when the body
// overflows. scroll is clamped to valid range. Returns ("", "") when the body
// fits entirely.
func windowBody(body []string, scroll, window int) ([]string, string) {
	total := len(body)
	if total <= window {
		return body, ""
	}
	maxScroll := total - window
	if scroll > maxScroll {
		scroll = maxScroll
	}
	if scroll < 0 {
		scroll = 0
	}
	end := scroll + window
	hint := helpStyle.Render(fmt.Sprintf("↑↓ scroll %d-%d/%d", scroll+1, end, total))
	return body[scroll:end], hint
}

// maxScroll returns the largest valid scroll offset for the current body.
// Used by the key handler to clamp ↓/PgDn movements. Must mirror the
// layout math in view() so scroll keys stop where the last line lands.
func (m execModal) maxScroll(width, height int) int {
	maxW := min(width-8, 80)
	innerW := max(maxW-6, 20)
	maxContent := max(height-6, 5)

	var body []string
	var actions string
	switch m.phase {
	case execPhaseReview:
		_, body, actions = m.viewReview()
	case execPhaseRunning:
		_, body, actions = m.viewRunning()
	case execPhaseComplete:
		_, body, actions = m.viewComplete()
	}

	headerLines := 2
	footerLines := 0
	if actions != "" {
		footerLines = 2
	}
	availableBody := maxContent - headerLines - footerLines
	if availableBody < 1 {
		availableBody = 1
	}
	wrapped := wrapModalLines(body, innerW)
	if len(wrapped) <= availableBody {
		return 0
	}
	return len(wrapped) - availableBody
}

func (m execModal) viewCountdown() (string, []string, string) {
	title := fmt.Sprintf("Auto Upgrade in %ds", max(m.countdown, 0))
	if m.countdown <= 0 {
		title = "Starting Auto Upgrade"
	}
	body := []string{
		fmt.Sprintf("  %d package(s) marked Auto", len(m.items)),
		"",
	}
	for _, bi := range m.items {
		body = append(body, "  "+checkbox(true)+" "+bi.item.pkg.Name+"  "+helpStyle.Render(bi.item.pkg.ID))
	}
	if m.selfAutoDeferred {
		body = append(body, "")
		body = append(body, "  "+helpStyle.Render("WinTUI is also marked Auto — apply it manually from the Updates list."))
	}
	body = append(body, m.terminalCloserLines()...)
	actions := lipgloss.NewStyle().Bold(true).Foreground(accent).Render("enter") + " start now" +
		"  •  " + lipgloss.NewStyle().Bold(true).Foreground(accent).Render("esc") + " cancel"
	return title, body, actions
}

func (m execModal) viewReview() (string, []string, string) {
	title := fmt.Sprintf("%s %d package(s)", m.actionTitle(), len(m.items))
	if m.action == retryOpApply {
		title = fmt.Sprintf("Apply %d change(s)", len(m.items))
	}
	var body []string
	for _, bi := range m.items {
		line := "  " + checkbox(true) + " " + bi.item.pkg.Name + "  " + helpStyle.Render(bi.item.pkg.ID)
		if m.action == retryOpApply {
			line += "  " + renderActionTag(bi.action)
		}
		body = append(body, line)
		if m.showCommands && bi.command != "" {
			body = append(body, "      "+helpStyle.Render(bi.command))
		}
	}
	if m.action == retryOpUninstall {
		body = append(body, "")
		body = append(body, warnStyle.Render("This will remove the selected packages."))
	} else if m.action == retryOpApply {
		for _, bi := range m.items {
			if bi.action == retryOpUninstall {
				body = append(body, "")
				body = append(body, warnStyle.Render("Uninstall actions are included in this batch."))
				break
			}
		}
	}
	body = append(body, m.terminalCloserLines()...)
	verb := string(m.action)
	if m.action == retryOpApply {
		verb = "apply"
	}
	toggleLabel := "show commands"
	if m.showCommands {
		toggleLabel = "hide commands"
	}
	actions := lipgloss.NewStyle().Bold(true).Foreground(accent).Render("enter") + " " + verb +
		"  •  " + lipgloss.NewStyle().Bold(true).Foreground(accent).Render("?") + " " + toggleLabel +
		"  •  " + lipgloss.NewStyle().Bold(true).Foreground(accent).Render("esc") + " cancel"
	return title, body, actions
}

// renderInlineProgress returns a compact "[████░░░░░░] 42%" style bar for
// use alongside a batch item during execution.
func renderInlineProgress(percent int) string {
	const barWidth = 20
	if percent < 0 {
		percent = 0
	}
	if percent > 100 {
		percent = 100
	}
	filled := percent * barWidth / 100
	bar := strings.Repeat("█", filled) + strings.Repeat("░", barWidth-filled)
	return lipgloss.NewStyle().Foreground(accent).Render(bar) +
		" " + helpStyle.Render(fmt.Sprintf("%d%%", percent))
}

func (m execModal) viewRunning() (string, []string, string) {
	completed, _, total := batchCounters(m.items)
	title := fmt.Sprintf("%s %d/%d", m.actionVerb(), completed, total)

	var body []string
	for _, bi := range m.items {
		icon := bi.statusIcon(m.spinner)
		line := "  " + icon + " " + bi.item.pkg.Name
		if m.action == retryOpApply {
			line += "  " + renderActionTag(bi.action)
		}
		if bi.status == batchRunning {
			line += "  " + bi.liveStatus()
		} else if text := bi.statusText(); text != "" {
			line += "  " + text
		}
		body = append(body, line)
	}

	actions := lipgloss.NewStyle().Bold(true).Foreground(accent).Render("esc") + " cancel"
	return title, body, actions
}

func (m execModal) viewComplete() (string, []string, string) {
	completed, failed, _ := batchCounters(m.items)
	pending := m.pendingRestartCount()
	skipped := m.skippedCount()
	succeeded := completed - failed - skipped

	var title string
	if m.cancelled {
		title = fmt.Sprintf("%s Cancelled", m.actionTitle())
	} else if skipped > 0 && skipped == len(m.items) {
		// Nothing ran (every item refused by its elevation rules).
		title = fmt.Sprintf("%s Skipped", m.actionTitle())
	} else if failed == 0 {
		title = fmt.Sprintf("%s Complete", m.actionTitle())
	} else {
		title = fmt.Sprintf("%s Results", m.actionTitle())
	}

	var body []string

	// Summary line.
	if pending > 0 && failed == 0 {
		body = append(body, warnStyle.Render(fmt.Sprintf("%d completed, %d pending restart", succeeded-pending, pending)))
	} else if pending > 0 {
		body = append(body, warnStyle.Render(fmt.Sprintf("%d completed, %d failed, %d pending restart", succeeded-pending, failed, pending)))
	} else if failed == 0 && skipped == 0 {
		body = append(body, successStyle.Render(fmt.Sprintf("All %d packages succeeded.", succeeded)))
	} else if failed == 0 {
		body = append(body, warnStyle.Render(fmt.Sprintf("%d succeeded, %d skipped", succeeded, skipped)))
	} else {
		summary := fmt.Sprintf("%d succeeded, %d failed", succeeded, failed)
		if skipped > 0 {
			summary += fmt.Sprintf(", %d skipped", skipped)
		}
		body = append(body, warnStyle.Render(summary))
	}
	body = append(body, "")

	// Per-package results with compact log summary.
	for _, bi := range m.items {
		icon := bi.statusIcon(m.spinner)
		line := "  " + icon + " " + lipgloss.NewStyle().Bold(true).Render(bi.item.pkg.Name)
		if m.action == retryOpApply {
			line += "  " + renderActionTag(bi.action)
		}
		if bi.status == batchPendingRestart {
			line += "  " + warnStyle.Render("finish upgrade, then start wintui again")
		} else if bi.status == batchSkipped {
			line += "  " + bi.statusText()
		} else if bi.err != nil {
			line += "  " + errorStyle.Render(bi.err.Error())
		} else {
			line += "  " + successStyle.Render("done")
		}
		body = append(body, line)

		if bi.status == batchFailed && bi.blockedByProc {
			body = append(body, "    "+warnStyle.Render("Close the running application and press ctrl+e to retry."))
		}
		if bi.status == batchFailed && bi.noRetryReason != "" && !isElevated() {
			body = append(body, "    "+warnStyle.Render("Not elevated: "+bi.noRetryReason+"."))
		}

		// Show key log lines for this package (compact).
		for _, logLine := range extractKeyLogLines(bi.output) {
			body = append(body, "    "+helpStyle.Render(logLine))
		}
	}

	actions := lipgloss.NewStyle().Bold(true).Foreground(accent).Render("enter") + " close"
	if pending > 0 {
		actions = lipgloss.NewStyle().Bold(true).Foreground(accent).Render("enter") + " finish upgrade  •  " +
			lipgloss.NewStyle().Bold(true).Foreground(accent).Render("esc") + " close"
	}

	// Offer retry via ctrl+e when any failed items could benefit — either
	// elevation candidates or items blocked by a running process (user closes
	// the app manually then retries).
	offerRetry := false
	label := "retry elevated"
	if !appSettings.AutoElevate && !isElevated() && m.hasElevationCandidates() {
		offerRetry = true
	}
	if m.hasBlockedByProcess() {
		offerRetry = true
		if !m.hasElevationCandidates() {
			label = "retry"
		}
	}
	if offerRetry {
		actions = lipgloss.NewStyle().Bold(true).Foreground(accent).Render("ctrl+e") + " " + label + "  •  " + actions
	}

	return title, body, actions
}

// hasElevationCandidates returns true if any failed items could benefit from
// elevation and their rules allow it.
func (m execModal) hasElevationCandidates() bool {
	for _, bi := range m.items {
		if isElevationCandidate(bi) {
			return true
		}
	}
	return false
}

// isElevationCandidate reports whether bi failed in a way elevation may fix,
// and its rules allow an elevated retry.
func isElevationCandidate(bi batchItem) bool {
	return bi.status == batchFailed && bi.err != nil &&
		likelyBenefitsFromElevation(bi.err, bi.output) && bi.noRetryReason == ""
}

// markFailed records a failed run: the error, whether a running process
// blocked it and, for a failure elevation may fix, whether the package's
// rules allow an elevated retry — read here once, not on every render.
func (b *batchItem) markFailed(err error) {
	b.status = batchFailed
	b.err = err
	b.blockedByProc = isProcessInUseError(err, b.output)
	if likelyBenefitsFromElevation(err, b.output) {
		b.noRetryReason = elevationRetryBlockReason(*b)
	}
}

// elevationRetryBlockReason reports why bi must not be retried elevated — a
// user-scope or elevate=false rule, a portable install, or a helper that runs
// as another account — or "" when it may be.
func elevationRetryBlockReason(bi batchItem) string {
	pkg := bi.item.pkg
	return forcedElevationBlockReason(currentSettings(), bi.action, pkg.ID, pkg.Source)
}

// hasBlockedByProcess returns true if any failed items were blocked because a
// related process is running.
func (m execModal) hasBlockedByProcess() bool {
	for _, bi := range m.items {
		if bi.status == batchFailed && bi.blockedByProc {
			return true
		}
	}
	return false
}

// elevationCandidateItems returns the failed items eligible for retry —
// either elevation candidates or those blocked by a running process.
func (m execModal) elevationCandidateItems() []batchItem {
	var items []batchItem
	for _, bi := range m.items {
		if bi.status != batchFailed || bi.err == nil {
			continue
		}
		if isElevationCandidate(bi) || bi.blockedByProc {
			items = append(items, batchItem{
				action:      bi.action,
				item:        bi.item,
				status:      batchQueued,
				allVersions: bi.allVersions,
			})
		}
	}
	return items
}

// extractKeyLogLines picks the most informative lines from a package's output.
func extractKeyLogLines(output string) []string {
	if output == "" {
		return nil
	}
	var result []string
	keepNext := false
	for _, line := range strings.Split(output, "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" {
			continue
		}
		// Skip section headers.
		if strings.HasPrefix(trimmed, "==") {
			continue
		}
		// Keep informative lines.
		lower := strings.ToLower(trimmed)
		if keepNext {
			result = append(result, trimmed)
			keepNext = false
			continue
		}
		if strings.Contains(lower, "open powershell as administrator") {
			result = append(result, trimmed)
			keepNext = true
			continue
		}
		// WinTUI's own elevation notes, whatever their wording.
		if strings.HasPrefix(trimmed, runningUnelevatedPrefix) || trimmed == elevateRuleSkippedNote {
			result = append(result, trimmed)
			continue
		}
		if strings.Contains(lower, "successfully") ||
			strings.Contains(lower, "failed") ||
			strings.Contains(lower, "error") ||
			strings.Contains(lower, "no installed package") ||
			strings.Contains(lower, "requires") {
			result = append(result, trimmed)
		}
	}
	return result
}

func (m execModal) helpKeys() []key.Binding {
	switch m.phase {
	case execPhaseCountdown:
		return []key.Binding{
			key.NewBinding(key.WithKeys("enter"), key.WithHelp("enter", "start now")),
			key.NewBinding(key.WithKeys("esc"), key.WithHelp("esc", "cancel")),
		}
	case execPhaseReview:
		toggleHelp := "show commands"
		if m.showCommands {
			toggleHelp = "hide commands"
		}
		return []key.Binding{
			key.NewBinding(key.WithKeys("enter"), key.WithHelp("enter", string(m.action))),
			key.NewBinding(key.WithKeys("?"), key.WithHelp("?", toggleHelp)),
			key.NewBinding(key.WithKeys("esc"), key.WithHelp("esc", "cancel")),
		}
	case execPhaseRunning:
		return []key.Binding{
			key.NewBinding(key.WithKeys("esc"), key.WithHelp("esc", "cancel")),
		}
	case execPhaseComplete:
		bindings := []key.Binding{}
		offerRetry := false
		label := "retry elevated"
		if !appSettings.AutoElevate && !isElevated() && m.hasElevationCandidates() {
			offerRetry = true
		}
		if m.hasBlockedByProcess() {
			offerRetry = true
			if !m.hasElevationCandidates() {
				label = "retry"
			}
		}
		if offerRetry {
			bindings = append(bindings, key.NewBinding(key.WithKeys("ctrl+e"), key.WithHelp("ctrl+e", label)))
		}
		enterDesc := "close"
		if m.hasPendingSelfUpgrade() {
			enterDesc = "finish upgrade"
			bindings = append(bindings, key.NewBinding(key.WithKeys("esc"), key.WithHelp("esc", "close")))
		}
		bindings = append(bindings, key.NewBinding(key.WithKeys("enter"), key.WithHelp("enter", enterDesc)))
		return bindings
	}
	return nil
}
