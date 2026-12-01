//go:build ignore

// genlocales fetches winget's column-header strings from microsoft/winget-cli
// for every official locale and emits winget_locales_gen.go — a static map of
// header text → columnKind that the parser uses to recognise localised tables.
//
// Run as: go run genlocales.go
//
// Maintainer chore. Not part of normal builds. The generated file is checked
// in so wintui builds remain hermetic and offline.
package main

import (
	"encoding/json"
	"encoding/xml"
	"fmt"
	"go/format"
	"io"
	"net/http"
	"os"
	"sort"
	"strings"
	"time"
)

// Pin generation to a specific upstream commit so regeneration is deterministic
// and the generated file records exactly which winget-cli revision the headers
// came from. Bump this when you regenerate.
//
// To bump: pick a recent SHA from https://github.com/microsoft/winget-cli, set
// it here, run `go run genlocales.go`, and commit the regenerated
// winget_locales_gen.go alongside this change.
const wingetCliRef = "5c03e8b3eda726ef8eb70c7df861110c5e1061a8"

// Resource keys winget uses for column headers in `winget list`,
// `winget upgrade`, and `winget search`. Verified against the en-US source of
// truth at src/AppInstallerCLIPackage/Shared/Strings/en-us/winget.resw.
//
// Note: winget never renders Moniker as a column today (it's only a filter
// flag and a label in `winget show` detail output), so SearchMoniker is
// intentionally absent.
var headerKeys = map[string]string{
	"SearchName":      "name",
	"SearchId":        "id",
	"SearchVersion":   "version",
	"AvailableHeader": "available",
	"SearchSource":    "source",
	"SearchMatch":     "match",
}

// Resource keys winget uses for `winget show` field labels. Verified against
// src/AppInstallerCLIPackage/Shared/Strings/en-us/winget.resw. Trailing
// colons/whitespace are stripped when building wingetShowFieldLookup.
// "Installer" is the heading of the section that holds the installer type,
// URL and release date, not a field with a value of its own.
var showFieldKeys = map[string]string{
	"ShowLabelVersion":              "Version",
	"ShowLabelPublisher":            "Publisher",
	"ShowLabelPublisherUrl":         "PublisherURL",
	"ShowLabelDescription":          "Description",
	"ShowLabelPackageUrl":           "Homepage",
	"ShowLabelLicense":              "License",
	"ShowLabelCopyright":            "Copyright",
	"ShowLabelReleaseNotes":         "ReleaseNotes",
	"ShowLabelReleaseNotesUrl":      "ReleaseNotesURL",
	"ShowLabelInstallerReleaseDate": "ReleaseDate",
	"ShowLabelTags":                 "Tags",
	"ShowLabelInstaller":            "Installer",
	"ShowLabelInstallerType":        "InstallerType",
	"ShowLabelInstallerUrl":         "InstallerURL",
	"ShowLabelMoniker":              "Moniker",
}

// Locales we vendor. en-US lives in src/, the rest live in Localization/.
var locales = []string{
	"en-US",
	"de-DE",
	"es-ES",
	"fr-FR",
	"it-IT",
	"ja-JP",
	"ko-KR",
	"pt-BR",
	"ru-RU",
	"zh-CN",
	"zh-TW",
}

func resourceURL(ref, locale string) string {
	if locale == "en-US" {
		return fmt.Sprintf("https://raw.githubusercontent.com/microsoft/winget-cli/%s/src/AppInstallerCLIPackage/Shared/Strings/en-us/winget.resw", ref)
	}
	return fmt.Sprintf("https://raw.githubusercontent.com/microsoft/winget-cli/%s/Localization/Resources/%s/winget.resw", ref, locale)
}

// commitForRef resolves a branch name to its current commit SHA so the
// generated file pins a specific revision. Skipped when ref already looks like
// a SHA.
func commitForRef(ref string) (string, error) {
	if len(ref) >= 7 && len(ref) <= 40 && isHex(ref) {
		return ref, nil
	}
	url := fmt.Sprintf("https://api.github.com/repos/microsoft/winget-cli/commits/%s", ref)
	resp, err := http.Get(url)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return "", fmt.Errorf("github api %s: %s", url, resp.Status)
	}
	var body struct {
		SHA string `json:"sha"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		return "", fmt.Errorf("decode commit response: %w", err)
	}
	if body.SHA == "" {
		return "", fmt.Errorf("empty SHA from %s", url)
	}
	return body.SHA, nil
}

func isHex(s string) bool {
	for _, r := range s {
		if !((r >= '0' && r <= '9') || (r >= 'a' && r <= 'f') || (r >= 'A' && r <= 'F')) {
			return false
		}
	}
	return true
}

type resw struct {
	Data []struct {
		Name  string `xml:"name,attr"`
		Value string `xml:"value"`
	} `xml:"data"`
}

type localeStrings struct {
	headers    map[string]string
	showFields map[string]string
	foundWord  string
}

func fetchLocaleStrings(url string) (localeStrings, error) {
	resp, err := http.Get(url)
	if err != nil {
		return localeStrings{}, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return localeStrings{}, fmt.Errorf("%s: %s", url, resp.Status)
	}
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return localeStrings{}, err
	}
	var r resw
	if err := xml.Unmarshal(body, &r); err != nil {
		return localeStrings{}, fmt.Errorf("parse resw: %w", err)
	}
	out := localeStrings{
		headers:    make(map[string]string),
		showFields: make(map[string]string),
	}
	for _, d := range r.Data {
		if kind, ok := headerKeys[d.Name]; ok {
			val := strings.TrimSpace(d.Value)
			if val != "" {
				out.headers[kind] = val
			}
		}
		if field, ok := showFieldKeys[d.Name]; ok {
			val := strings.TrimSpace(strings.TrimRight(strings.TrimSpace(d.Value), ":："))
			if val != "" {
				out.showFields[field] = val
			}
		}
		if d.Name == "ReportIdentityFound" {
			if val := strings.TrimSpace(d.Value); val != "" {
				out.foundWord = val
			}
		}
	}
	return out, nil
}

func main() {
	sha, err := commitForRef(wingetCliRef)
	if err != nil {
		fmt.Fprintf(os.Stderr, "resolve ref %q: %v\n", wingetCliRef, err)
		os.Exit(1)
	}
	fmt.Fprintf(os.Stderr, "Generating from microsoft/winget-cli@%s\n", sha)

	type entry struct {
		locale string
		data   localeStrings
	}
	results := make([]entry, 0, len(locales))
	for _, loc := range locales {
		url := resourceURL(sha, loc)
		fmt.Fprintf(os.Stderr, "  fetch %s ... ", loc)
		ls, err := fetchLocaleStrings(url)
		if err != nil {
			fmt.Fprintf(os.Stderr, "ERROR: %v\n", err)
			os.Exit(1)
		}
		fmt.Fprintf(os.Stderr, "%d header(s), %d show label(s)\n", len(ls.headers), len(ls.showFields))
		results = append(results, entry{locale: loc, data: ls})
	}

	var b strings.Builder
	fmt.Fprintf(&b, "// Code generated by genlocales.go; DO NOT EDIT.\n")
	fmt.Fprintf(&b, "// Source: github.com/microsoft/winget-cli@%s\n", sha)
	fmt.Fprintf(&b, "// Regenerated: %s\n", time.Now().UTC().Format("2006-01-02"))
	fmt.Fprintf(&b, "//\n")
	fmt.Fprintf(&b, "// To regenerate: go run genlocales.go\n\n")
	fmt.Fprintf(&b, "package main\n\n")

	fmt.Fprintf(&b, "// wingetLocaleSourceSHA records the upstream winget-cli commit the\n")
	fmt.Fprintf(&b, "// header dictionary was generated from. Surfaced via wintui doctor.\n")
	fmt.Fprintf(&b, "const wingetLocaleSourceSHA = %q\n\n", sha)

	// Build flat lookup: header text → columnKind. The locale field on each
	// entry is purely a comment hint in the generated file ("first locale we
	// saw this header in"); it is NOT a reliable locale identifier because
	// many headers are shared across locales (e.g. "Id" appears in en-US,
	// it-IT, fr-FR, …) and only the first observation wins. A future
	// per-locale diagnostic would need a richer schema:
	// header → {kind, locales[]}, or a separate locale → headers map.
	type lookupEntry struct {
		text   string
		kind   string
		locale string // first-seen locale, comment-only
	}
	var entries []lookupEntry
	seenPerKind := map[string]map[string]struct{}{}
	for _, r := range results {
		for kind, text := range r.data.headers {
			if seenPerKind[kind] == nil {
				seenPerKind[kind] = map[string]struct{}{}
			}
			if _, dup := seenPerKind[kind][text]; dup {
				continue
			}
			seenPerKind[kind][text] = struct{}{}
			entries = append(entries, lookupEntry{text: text, kind: kind, locale: r.locale})
		}
	}
	sort.Slice(entries, func(i, j int) bool {
		if entries[i].kind != entries[j].kind {
			return entries[i].kind < entries[j].kind
		}
		return entries[i].text < entries[j].text
	})

	fmt.Fprintf(&b, "// wingetHeaderLookup maps a localised column-header word to its semantic\n")
	fmt.Fprintf(&b, "// columnKind. Built from %d official winget locales.\n", len(results))
	fmt.Fprintf(&b, "var wingetHeaderLookup = map[string]columnKind{\n")
	for _, e := range entries {
		fmt.Fprintf(&b, "\t%q: col%s, // %s\n", e.text, capitalize(e.kind), e.locale)
	}
	fmt.Fprintf(&b, "}\n\n")

	var showEntries []lookupEntry
	seenShowText := map[string]string{}
	for _, r := range results {
		for field, text := range r.data.showFields {
			if prev, dup := seenShowText[text]; dup {
				if prev != field {
					fmt.Fprintf(os.Stderr, "WARNING: show label %q maps to both %s and %s\n", text, prev, field)
				}
				continue
			}
			seenShowText[text] = field
			showEntries = append(showEntries, lookupEntry{text: text, kind: field, locale: r.locale})
		}
	}
	sort.Slice(showEntries, func(i, j int) bool {
		if showEntries[i].kind != showEntries[j].kind {
			return showEntries[i].kind < showEntries[j].kind
		}
		return showEntries[i].text < showEntries[j].text
	})

	fmt.Fprintf(&b, "// wingetShowFieldLookup maps a localised `winget show` field label\n")
	fmt.Fprintf(&b, "// (without trailing colon) to its canonical PackageDetail field name.\n")
	fmt.Fprintf(&b, "var wingetShowFieldLookup = map[string]string{\n")
	for _, e := range showEntries {
		fmt.Fprintf(&b, "\t%q: %q, // %s\n", e.text, e.kind, e.locale)
	}
	fmt.Fprintf(&b, "}\n\n")

	var foundEntries []lookupEntry
	seenFound := map[string]struct{}{}
	for _, r := range results {
		if r.data.foundWord == "" {
			continue
		}
		if _, dup := seenFound[r.data.foundWord]; dup {
			continue
		}
		seenFound[r.data.foundWord] = struct{}{}
		foundEntries = append(foundEntries, lookupEntry{text: r.data.foundWord, locale: r.locale})
	}
	sort.Slice(foundEntries, func(i, j int) bool { return foundEntries[i].text < foundEntries[j].text })
	fmt.Fprintf(&b, "// wingetFoundWords lists the localised \"Found\" prefix word used in\n")
	fmt.Fprintf(&b, "// `winget show` header lines (e.g. \"Found Mozilla Firefox [Mozilla.Firefox]\").\n")
	fmt.Fprintf(&b, "var wingetFoundWords = []string{\n")
	for _, e := range foundEntries {
		fmt.Fprintf(&b, "\t%q, // %s\n", e.text, e.locale)
	}
	fmt.Fprintf(&b, "}\n\n")

	fmt.Fprintf(&b, "// wingetLocaleCoverage lists the locales the dictionary was generated\n")
	fmt.Fprintf(&b, "// against. Used by wintui doctor for diagnostics.\n")
	fmt.Fprintf(&b, "var wingetLocaleCoverage = []string{\n")
	for _, r := range results {
		fmt.Fprintf(&b, "\t%q,\n", r.locale)
	}
	fmt.Fprintf(&b, "}\n")

	formatted, err := format.Source([]byte(b.String()))
	if err != nil {
		fmt.Fprintf(os.Stderr, "format: %v\n", err)
		os.Exit(1)
	}
	if err := os.WriteFile("winget_locales_gen.go", formatted, 0644); err != nil {
		fmt.Fprintf(os.Stderr, "write: %v\n", err)
		os.Exit(1)
	}
	fmt.Fprintf(os.Stderr, "Wrote winget_locales_gen.go with %d header entries, %d show labels, and %d found words from %d locales.\n",
		len(entries), len(showEntries), len(foundEntries), len(results))
}

func capitalize(s string) string {
	if s == "" {
		return s
	}
	return strings.ToUpper(s[:1]) + s[1:]
}
