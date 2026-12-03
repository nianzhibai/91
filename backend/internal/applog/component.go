package applog

import (
	"cmp"
	"slices"
	"strings"
)

// Canonical application log components. Keep this set small and aligned with
// operator-facing domains; record finer distinctions in `stage` or structured
// attributes (such as `provider`, `asset`, or `execution`).
const (
	ComponentDrive    = "drive"
	ComponentScan     = "scan"
	ComponentMedia    = "media"
	ComponentCrawler  = "crawler"
	ComponentTelegram = "telegram"
	ComponentUpload   = "upload"
	ComponentCatalog  = "catalog"
	ComponentNightly  = "nightly"
	ComponentBackup   = "backup"
	ComponentAPI      = "api"
	ComponentServer   = "server"
)

// CanonicalComponents defines the stable display order of built-in components.
var CanonicalComponents = []string{
	ComponentDrive,
	ComponentScan,
	ComponentMedia,
	ComponentCrawler,
	ComponentTelegram,
	ComponentUpload,
	ComponentCatalog,
	ComponentNightly,
	ComponentBackup,
	ComponentAPI,
	ComponentServer,
}

var canonicalComponentOrder = func() map[string]int {
	order := make(map[string]int, len(CanonicalComponents))
	for i, name := range CanonicalComponents {
		order[name] = i
	}
	return order
}()

// legacyComponentAliases maps historical fine-grained component names emitted
// before consolidation onto their canonical domain component.
var legacyComponentAliases = map[string]string{
	// drive
	"dirtree":     ComponentDrive,
	"tasks":       ComponentDrive,
	"googledrive": ComponentDrive,
	"guangyapan":  ComponentDrive,
	"onedrive":    ComponentDrive,
	"p115":        ComponentDrive,
	"p123":        ComponentDrive,
	"pikpak":      ComponentDrive,
	"wopan":       ComponentDrive,
	// scan
	"scanner":      ComponentScan,
	"skip-cleanup": ComponentScan,
	// media
	"media-metadata":        ComponentMedia,
	"generation":            ComponentMedia,
	"generation-retry":      ComponentMedia,
	"preview":               ComponentMedia,
	"preview-maintenance":   ComponentMedia,
	"thumb":                 ComponentMedia,
	"thumbnail-maintenance": ComponentMedia,
	"asset-reconciliation":  ComponentMedia,
	"fingerprint":           ComponentMedia,
	// crawler
	"scriptcrawler":             ComponentCrawler,
	"scriptcrawler:script":      ComponentCrawler,
	"scriptcrawler-maintenance": ComponentCrawler,
	"crawlerupload":             ComponentCrawler,
	// telegram
	"telegram-upload": ComponentTelegram,
	// upload
	"remote-upload": ComponentUpload,
	"local-upload":  ComponentUpload,
	// catalog
	"catalog-maintenance":     ComponentCatalog,
	"storage":                 ComponentCatalog,
	"dedupe-maintenance":      ComponentCatalog,
	"duplicate-review":        ComponentCatalog,
	"blacklist-source-delete": ComponentCatalog,
	"migrate":                 ComponentCatalog,
	"deleted-video-assets":    ComponentCatalog,
	"tag-retag":               ComponentCatalog,
	// nightly
	"scan-all": ComponentNightly,
	// backup
	"backup-transfer": ComponentBackup,
	"restore":         ComponentBackup,
	// api
	"auth":   ComponentAPI,
	"http":   ComponentAPI,
	"shorts": ComponentAPI,
	// server
	"config":   ComponentServer,
	"logging":  ComponentServer,
	"frontend": ComponentServer,
	"theme":    ComponentServer,
	"startup":  ComponentServer,
}

// IsCanonicalComponent reports whether name is one of the built-in canonical components.
func IsCanonicalComponent(name string) bool {
	_, ok := canonicalComponentOrder[name]
	return ok
}

// CanonicalComponent resolves a raw component identifier to its canonical name.
// Unknown non-empty identifiers are preserved trimmed.
func CanonicalComponent(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	lower := strings.ToLower(trimmed)
	if IsCanonicalComponent(lower) {
		return lower
	}
	if mapped, ok := legacyComponentAliases[lower]; ok {
		return mapped
	}
	return trimmed
}

// NormalizeQueryComponents resolves aliases and drops empty/duplicate values
// once per query or subscription so matching hot paths avoid repeated lookups.
func NormalizeQueryComponents(raw []string) []string {
	if len(raw) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(raw))
	out := make([]string, 0, len(raw))
	for _, item := range raw {
		comp := CanonicalComponent(item)
		if comp == "" {
			continue
		}
		key := strings.ToLower(comp)
		if _, dup := seen[key]; dup {
			continue
		}
		seen[key] = struct{}{}
		out = append(out, comp)
	}
	return out
}

// SortComponents sorts component names in canonical domain order, placing any
// custom/unknown components after them alphabetically.
func SortComponents(components []string) {
	slices.SortFunc(components, func(a, b string) int {
		orderA, okA := canonicalComponentOrder[a]
		orderB, okB := canonicalComponentOrder[b]
		switch {
		case okA && okB:
			return cmp.Compare(orderA, orderB)
		case okA:
			return -1
		case okB:
			return 1
		default:
			return cmp.Compare(a, b)
		}
	})
}
