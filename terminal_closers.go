package main

import (
	"slices"
	"strings"
)

// Upgrading the program that hosts the terminal can take WinTUI down with it.
// Windows Installer's Restart Manager asks every process that holds the
// package's files to close; for console programs that request is a Ctrl+C sent
// to the whole console, WinTUI included (seen 2026-12-09 with the PowerShell
// MSI). Replacing Windows Terminal can close the window outright. Such
// packages therefore run last, when there is nothing left to lose.

const (
	closesNothing  = iota
	closesShell    // PowerShell: its windows, or a Ctrl+C to their consoles
	closesTerminal // Windows Terminal: the window itself, so after the shells
)

func terminalCloserRank(pkgID string) int {
	switch strings.ToLower(strings.TrimSpace(pkgID)) {
	case "microsoft.powershell", "microsoft.powershell.preview":
		return closesShell
	case "microsoft.windowsterminal", "microsoft.windowsterminal.preview":
		return closesTerminal
	}
	return closesNothing
}

// terminalCloserWarning is the line shown before such a package runs, or "".
func terminalCloserWarning(pkgID string) string {
	switch terminalCloserRank(pkgID) {
	case closesShell:
		return "PowerShell runs last: its installer may close open PowerShell windows, possibly this one."
	case closesTerminal:
		return "Windows Terminal runs last: its installer may close open terminal windows, possibly this one."
	}
	return ""
}

// terminalClosersLast returns a copy of items with the terminal closers moved
// to the end; everything else keeps its order.
func terminalClosersLast[T any](items []T, pkgID func(T) string) []T {
	out := slices.Clone(items)
	slices.SortStableFunc(out, func(a, b T) int {
		return terminalCloserRank(pkgID(a)) - terminalCloserRank(pkgID(b))
	})
	return out
}
