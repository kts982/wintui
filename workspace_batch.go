package main

import (
	"context"
	"fmt"
	"time"

	tea "charm.land/bubbletea/v2"
)

const launchAutoUpdateCountdownSeconds = 5

func autoUpdateCountdownTick() tea.Cmd {
	return tea.Tick(time.Second, func(time.Time) tea.Msg {
		return autoUpdateCountdownTickMsg{}
	})
}

func (s workspaceScreen) init() tea.Cmd {
	// Phase A: try in-memory cache (tab switches within a session).
	inst, instOK := cache.getInstalled()
	upgr, upgrOK := cache.getUpgradeable()
	if instOK && upgrOK {
		return func() tea.Msg {
			return workspaceDataMsg{installed: inst, upgradeable: upgr}
		}
	}

	// Phase B: try disk cache (app restart within 24h).
	diskInst, diskUpgr, savedAt, diskOK := cache.loadFromDisk()
	if diskOK {
		return func() tea.Msg {
			return workspaceDataMsg{
				installed:   diskInst,
				upgradeable: diskUpgr,
				fromDisk:    true,
				savedAt:     savedAt,
			}
		}
	}

	// Phase C: cold start — show spinner, fetch from winget.
	return tea.Batch(s.spinner.Tick, s.fetchPackages())
}

// fetchPackages runs winget list then winget upgrade sequentially. Concurrent
// invocations of those subcommands race on a winget-internal lock and one of
// them returns 0x8a150001 with empty output ~50% of the time, which masked the
// real upgrade results and blocked the disk cache from saving (saveToDiskLocked
// requires both lists populated). Sequential is ~1s slower on cold start but
// reliable — and after the first scan the disk cache covers restart latency
// for 24h.
func (s workspaceScreen) fetchPackages() tea.Cmd {
	return func() tea.Msg {
		instPkgs, instErr := getInstalledCtx(s.ctx)
		if instErr != nil {
			return workspaceDataMsg{err: instErr}
		}
		upgrPkgs, upgrErr := getUpgradeableCtx(s.ctx)

		cache.setInstalled(instPkgs)
		if upgrErr == nil {
			cache.setUpgradeable(upgrPkgs)
		}
		return workspaceDataMsg{
			installed:   instPkgs,
			upgradeable: upgrPkgs,
			err:         upgrErr,
		}
	}
}

// startBackgroundRefresh runs a full refresh in the background, returning backgroundRefreshMsg.
func (s workspaceScreen) startBackgroundRefresh() tea.Cmd {
	ctx := s.refreshCtx
	return func() tea.Msg {
		instPkgs, instErr := getInstalledCtx(ctx)
		if instErr != nil {
			return backgroundRefreshMsg{err: instErr}
		}
		upgrPkgs, upgrErr := getUpgradeableCtx(ctx)

		cache.setInstalled(instPkgs)
		if upgrErr == nil {
			cache.setUpgradeable(upgrPkgs)
		}
		return backgroundRefreshMsg{
			installed:   instPkgs,
			upgradeable: upgrPkgs,
			err:         upgrErr,
		}
	}
}

// buildItems merges installed and upgradeable into a grouped list.
// Returns the items and the number of upgrades held by policy.
func buildItems(installed, upgradeable []Package) ([]workspaceItem, int) {
	visible, hiddenCount := selectUpgrades(upgradeable, appSettings)
	upgradeMap := make(map[string]Package, len(visible))
	for _, pkg := range visible {
		upgradeMap[packageSourceKey(pkg.ID, pkg.Source)] = pkg
	}

	var updates []workspaceItem
	var rest []workspaceItem
	seen := make(map[string]bool, len(installed))

	for _, pkg := range installed {
		k := packageSourceKey(pkg.ID, pkg.Source)
		seen[k] = true
		if upPkg, ok := upgradeMap[k]; ok {
			merged := pkg
			merged.Available = upPkg.Available
			updates = append(updates, workspaceItem{
				pkg:         merged,
				upgradeable: true,
				installed:   pkg.Version,
				available:   upPkg.Available,
			})
		} else {
			rest = append(rest, workspaceItem{
				pkg:       pkg,
				installed: pkg.Version,
			})
		}
	}

	// Include upgradeable packages not in installed list (edge case).
	for _, pkg := range visible {
		k := packageSourceKey(pkg.ID, pkg.Source)
		if !seen[k] {
			updates = append(updates, workspaceItem{
				pkg:         pkg,
				upgradeable: true,
				installed:   pkg.Version,
				available:   pkg.Available,
			})
		}
	}

	// Updates first, then installed.
	return append(updates, rest...), hiddenCount
}

func (s workspaceScreen) maybeStartLaunchAutoUpdate(upgradeable []Package) (workspaceScreen, tea.Cmd) {
	if s.launchAutoChecked {
		return s, nil
	}
	s.launchAutoChecked = true
	if s.modal != nil {
		return s, nil
	}

	plan := planUpgrades(upgradeable, appSettings)
	if len(plan.Auto) == 0 {
		return s, nil
	}

	// The launch-time WinTUI auto-update setting handles unattended self
	// updates before the TUI starts. Per-package Auto still defers the running
	// binary so the regular package auto-update batch never closes the app
	// unexpectedly while applying other updates.
	items := make([]batchItem, 0, len(plan.Auto))
	for _, pkg := range plan.Auto {
		if isSelfPackageID(pkg.ID) && isRunningInstalledWinTUI() {
			s.selfAutoDeferred = true
			continue
		}
		item := workspaceItem{
			pkg:         pkg,
			upgradeable: true,
			installed:   pkg.Version,
			available:   pkg.Available,
		}
		items = append(items, newBatchItem(retryOpUpgrade, item))
	}
	if len(items) == 0 {
		return s, nil
	}
	for i := range items {
		items[i].command = s.batchItemCommandPreview(items[i])
	}
	items = sortBatchItems(items)

	m := newExecModal(retryOpUpgrade, items)
	m.phase = execPhaseCountdown
	m.countdown = launchAutoUpdateCountdownSeconds
	m.selfAutoDeferred = s.selfAutoDeferred
	s.modal = &m
	s.state = workspaceConfirm
	return s, autoUpdateCountdownTick()
}

func (s *workspaceScreen) rebuildItemsFromCache() {
	installed := cache.getInstalledRaw()
	upgradeable := cache.getUpgradeableRaw()
	if installed == nil && upgradeable == nil {
		return
	}
	var cursorKey string
	if s.cursor >= 0 && s.cursor < len(s.items) {
		cursorKey = s.items[s.cursor].key()
	}
	s.items, s.hiddenUpgrades = buildItems(installed, upgradeable)
	s.cursor = 0
	for i, item := range s.items {
		if item.key() == cursorKey {
			s.cursor = i
			break
		}
	}
}

func (s *workspaceScreen) rebuildItemsAfterPolicyChange() {
	installed := cache.getInstalledRaw()
	upgradeable := cache.getUpgradeableRaw()
	if installed == nil && upgradeable == nil {
		for _, item := range s.items {
			pkg := item.pkg
			if item.installed != "" {
				pkg.Version = item.installed
			}
			pkg.Available = ""
			installed = append(installed, pkg)
			if item.upgradeable {
				up := item.pkg
				up.Version = item.installed
				up.Available = item.available
				upgradeable = append(upgradeable, up)
			}
		}
	}
	var cursorKey string
	if s.cursor >= 0 && s.cursor < len(s.items) {
		cursorKey = s.items[s.cursor].key()
	}
	s.items, s.hiddenUpgrades = buildItems(installed, upgradeable)
	s.cursor = 0
	for i, item := range s.items {
		if item.key() == cursorKey {
			s.cursor = i
			break
		}
	}
	if len(s.items) == 0 {
		s.state = workspaceEmpty
	} else if s.state == workspaceEmpty {
		s.state = workspaceReady
	}
}

// resetAndReload creates a fresh context and reloads package data.
func (s *workspaceScreen) resetAndReload() (workspaceScreen, tea.Cmd) {
	// An explicit refresh is the natural "re-read everything" gesture: pick
	// up settings.json changes another process (a CLI command) made since
	// this TUI loaded it, so the rebuilt list honours new rules and policies
	// without a restart. Skipped while the Settings tab has unsaved edits.
	reloaded := reloadSettingsIfChangedOnDisk()
	if s.cancel != nil {
		s.cancel()
	}
	if s.refreshCancel != nil {
		s.refreshCancel()
	}
	ctx, cancel := context.WithCancel(context.Background())
	refreshCtx, refreshCancel := context.WithCancel(context.Background())
	s.ctx = ctx
	s.cancel = cancel
	s.refreshCtx = refreshCtx
	s.refreshCancel = refreshCancel
	s.modal = nil
	s.state = workspaceLoading
	s.items = nil
	s.cursor = 0
	s.err = nil
	s.refreshing = false
	s.cacheAge = time.Time{}
	s.launchAutoChecked = false
	s.selfAutoDeferred = false
	s.exec.reset()
	cache.invalidate()
	cache.deleteDiskCache()
	cmd := s.init()
	if reloaded {
		cmd = tea.Batch(cmd, emitSettingsReloaded)
	}
	return *s, cmd
}

// applyIncrementalUpdate patches the item list in-place after a single package action.
func (s *workspaceScreen) applyIncrementalUpdate(msg incrementalUpdateMsg) {
	key := packageSourceKey(msg.pkg.ID, msg.pkg.Source)

	switch msg.action {
	case retryOpInstall:
		if len(msg.result) > 0 {
			pkg := msg.result[0]
			newItem := workspaceItem{pkg: pkg, installed: pkg.Version}
			if pkg.Available != "" {
				newItem.upgradeable = true
				newItem.available = pkg.Available
			}
			s.items = append(s.items, newItem)
		}
	case retryOpUpgrade:
		for i, item := range s.items {
			if item.key() != key {
				continue
			}
			updated := item
			if len(msg.result) > 0 {
				updated.pkg.Version = msg.result[0].Version
				updated.installed = msg.result[0].Version
			}
			updated.upgradeable = false
			updated.available = ""
			updated.pkg.Available = ""
			// Move the just-upgraded item to the end of s.items so it doesn't
			// sit at the top of the Installed section just because it was at
			// the top of Updates a moment ago. The eventual background refresh
			// re-sorts to winget's natural order.
			s.items = append(append(s.items[:i:i], s.items[i+1:]...), updated)
			break
		}
	case retryOpUninstall:
		if len(msg.result) == 0 {
			// Confirmed removed — filter out.
			newItems := make([]workspaceItem, 0, len(s.items))
			for _, item := range s.items {
				if item.key() != key {
					newItems = append(newItems, item)
				}
			}
			s.items = newItems
			if s.cursor >= len(s.items) {
				s.cursor = max(len(s.items)-1, 0)
			}
		}
	}

	// Sync in-memory + disk cache from current items.
	var installed, upgradeable []Package
	for _, item := range s.items {
		installed = append(installed, item.pkg)
		if item.upgradeable {
			upgradeable = append(upgradeable, item.pkg)
		}
	}
	cache.setInstalled(installed)
	cache.setUpgradeable(upgradeable)
}

// dismissModalAndRefresh closes the completion modal and starts a background refresh.
func (s *workspaceScreen) dismissModalAndRefresh() (workspaceScreen, tea.Cmd) {
	s.modal = nil
	s.state = workspaceReady
	// Land on the top of the displayed list — top upgrade if any remain,
	// otherwise top installed. applyIncrementalUpdate has already moved any
	// just-upgraded items out of the top section.
	s.cursor = 0
	if len(s.items) == 0 {
		s.state = workspaceEmpty
	}
	// Start a background refresh for eventual consistency.
	if s.refreshCancel != nil {
		s.refreshCancel()
	}
	refreshCtx, refreshCancel := context.WithCancel(context.Background())
	s.refreshCtx = refreshCtx
	s.refreshCancel = refreshCancel
	s.refreshing = true
	return *s, s.startBackgroundRefresh()
}

func (s workspaceScreen) schedulePendingSelfUpgrade() (screen, tea.Cmd) {
	if s.modal == nil {
		return s, nil
	}
	item, ok := s.modal.pendingSelfUpgradeItem()
	if !ok {
		return s, nil
	}

	version := s.selectedVersions[item.item.key()]
	source := item.item.pkg.Source
	return s, func() tea.Msg {
		return selfUpgradeScheduledMsg{
			err: startSelfUpgradeHandoff(source, version),
		}
	}
}

type startWorkspaceBatchMsg struct{}

func (s workspaceScreen) startBatch() (screen, tea.Cmd) {
	// Fresh context for each batch so a previous Esc cancel doesn't poison it.
	if s.cancel != nil {
		s.cancel()
	}
	ctx, cancel := context.WithCancel(context.Background())
	s.ctx = ctx
	s.cancel = cancel
	// A new batch may prompt again after an earlier failed elevation; within
	// the batch, a failure costs one prompt, not one per item.
	globalElevator.resetStartFailure()

	s.state = workspaceExecuting
	s.modal.phase = execPhaseRunning
	s.modal.idx = 0
	s.exec.reset()
	return s, tea.Batch(
		s.modal.spinner.Tick,
		func() tea.Msg { return startWorkspaceBatchMsg{} },
	)
}

func (s workspaceScreen) processNextBatchItem() (screen, tea.Cmd) {
	if s.modal.idx >= len(s.modal.items) {
		return s.finishBatch()
	}

	current := &s.modal.items[s.modal.idx]
	item := current.item
	s.exec.appendSection(fmt.Sprintf("== %s %s (%s) ==", actionTitle(current.action), item.pkg.Name, item.pkg.ID))

	if isSelfUpgradeBatchItem(*current) {
		current.status = batchPendingRestart
		current.output = "WinTUI will close now. An inline PowerShell handoff will run winget after this process exits. Start wintui again after it completes."
		s.exec.appendLine("WinTUI will close now. An inline PowerShell handoff will run winget after this process exits. Start wintui again after it completes.")
		s.modal.idx++
		return s.processNextBatchItem()
	}

	current.status = batchRunning
	current.progress = 0
	current.startedAt = time.Now()
	current.latestLine = ""

	// A Ctrl+E retry forces elevation, except for items whose rules forbid it
	// (only blocked-by-process items get here with such rules): those retry
	// on their normal route.
	itemCtx, notes := withElevationNotes(s.ctx)
	current.elevationNotes = notes
	start := batchItemStart{
		ctx:         itemCtx,
		batch:       s.ctx,
		idx:         s.modal.idx,
		action:      current.action,
		pkg:         item.pkg,
		version:     s.selectedVersions[item.key()],
		allVersions: current.allVersions,
		forced:      s.modal.forceElevated && elevationRetryBlockReason(*current) == "",
	}
	return s, tea.Batch(s.modal.spinner.Tick, func() tea.Msg { return start.run() })
}

// batchItemStart is everything needed to start one batch item's winget run.
type batchItemStart struct {
	ctx         context.Context // the item's: the batch's, carrying its elevationNotes
	batch       context.Context
	idx         int
	action      retryOp
	pkg         Package
	version     string
	allVersions bool
	forced      bool // Ctrl+E: route through the elevated helper
}

// batchItemStartedMsg carries a started item's streams back to Update.
type batchItemStartedMsg struct {
	batch   context.Context // the batch's context, to drop a stale start
	idx     int
	out     <-chan string
	errCh   <-chan error
	initErr error // the forced elevated route could not start
}

// run starts the item. It runs as a tea.Cmd, off the Update goroutine:
// resolving a truncated ID runs winget, and an elevated start waits for the
// prompt and then for the helper to connect, so the TUI must keep redrawing
// and Esc must stay live meanwhile.
func (b batchItemStart) run() batchItemStartedMsg {
	msg := batchItemStartedMsg{batch: b.batch, idx: b.idx}
	switch {
	case b.forced && b.action == retryOpUpgrade:
		_, msg.out, msg.errCh, msg.initErr = upgradePackageElevatedStreamCtx(b.ctx, b.pkg, b.version)
	case b.forced && b.action == retryOpInstall:
		_, msg.out, msg.errCh, msg.initErr = installPackageElevatedStreamCtx(b.ctx, b.pkg, b.version)
	case b.forced: // uninstall
		_, msg.out, msg.errCh, msg.initErr = uninstallPackageElevatedStreamCtx(b.ctx, b.pkg, b.allVersions)
	case b.action == retryOpUpgrade:
		_, msg.out, msg.errCh = upgradePackageStreamCtx(b.ctx, b.pkg, b.version)
	case b.action == retryOpInstall:
		_, msg.out, msg.errCh = installPackageStreamCtx(b.ctx, b.pkg, b.version)
	default: // uninstall
		_, msg.out, msg.errCh = uninstallPackageStreamCtx(b.ctx, b.pkg, b.allVersions)
	}
	return msg
}

// handleBatchItemStarted wires a started item's streams into the batch, or
// records a forced elevation that could not start.
func (s workspaceScreen) handleBatchItemStarted(msg batchItemStartedMsg) (screen, tea.Cmd) {
	if s.modal == nil || s.modal.phase != execPhaseRunning || msg.batch != s.ctx || msg.idx != s.modal.idx {
		// The batch was cancelled or replaced while the item started; its
		// context is cancelled, so the run ends on its own — drain it.
		go func() { _ = drainStream(msg.out, msg.errCh) }()
		return s, nil
	}
	if msg.initErr != nil {
		current := &s.modal.items[s.modal.idx]
		current.status = batchFailed
		current.err = fmt.Errorf("elevation failed: %v", msg.initErr)
		s.modal.idx++
		return s.processNextBatchItem()
	}
	s.streamOut = msg.out
	s.streamErr = msg.errCh
	return s, awaitStream(nil, s.streamOut, s.streamErr)
}

// drainStream reads a stream to its end and returns its error, so its
// producer goroutines can exit when nobody else consumes it.
func drainStream(out <-chan string, errCh <-chan error) error {
	if out != nil {
		for range out {
		}
	}
	if errCh == nil {
		return nil
	}
	return <-errCh
}

func (s workspaceScreen) finishBatch() (screen, tea.Cmd) {
	s.modal.phase = execPhaseComplete
	s.selected = make(map[string]bool)
	if batchContainsAction(s.modal.items, retryOpInstall) {
		s.installQueue = nil
		s.installQueueMap = make(map[string]bool)
		s.searchResults = nil
		s.searchQuery = ""
	}

	// Record the batch to action history before the toast/refresh. Covers every
	// path that funnels through finishBatch: manual batch, install-from-search,
	// on-launch auto-update, and Ctrl+E elevation retry (each retry is its own
	// record). Versions are read from the batch items — no winget re-query.
	if len(s.modal.items) > 0 {
		_, _ = historyRecordFn(buildTUIHistoryRecord(s.modal.items, historyTriggerTUI, s.selectedVersions))
	}

	// Dispatch the batch-finish toast off the Update goroutine: first-time
	// shortcut creation compiles C# via PowerShell and sleeps 1.5 s to let
	// Action Center index the AUMID.
	toastItems := append([]batchItem(nil), s.modal.items...)
	cmds := []tea.Cmd{func() tea.Msg {
		notifyBatchFinish(toastItems)
		return nil
	}}

	// Emit incremental lookups for each successful item, using s.ctx so they
	// are cancelled if the user does a manual refresh (resetAndReload).
	ctx := s.ctx
	for _, bi := range s.modal.items {
		if bi.status == batchDone {
			pkg := bi.item.pkg
			act := bi.action
			cmds = append(cmds, func() tea.Msg {
				result, err := lookupSinglePackageCtx(ctx, pkg)
				return incrementalUpdateMsg{action: act, pkg: pkg, result: result, err: err}
			})
		}
	}
	return s, tea.Batch(cmds...)
}
