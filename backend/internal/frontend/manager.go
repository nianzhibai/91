package frontend

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/nianzhibai/91/backend/internal/atomicfile"
	"github.com/nianzhibai/91/backend/internal/filelock"
	"golang.org/x/mod/semver"
)

type Release struct {
	Manifest
	Repository  string `json:"repository,omitempty"`
	SHA256      string `json:"sha256"`
	ContentHash string `json:"contentHash"`
	InstalledAt string `json:"installedAt"`
}

type Selection struct {
	Active   string  `json:"active"` // Empty selects the default bundled frontend.
	Previous *string `json:"previous,omitempty"`
}

type Status struct {
	Selection
	Builtin   *Manifest `json:"builtin,omitempty"`
	Installed []Release `json:"installed"`
}

type cachedSelection struct {
	valid     bool
	exists    bool
	info      os.FileInfo
	selection Selection
}

type Manager struct {
	root       string
	builtin    string // Site served when no release is selected.
	bundle     string // Shipped bundle, when the builtin directory is one.
	apiVersion string

	cacheMu           sync.RWMutex
	selectionCache    cachedSelection
	validatedDirs     map[string]string
	builtinIDChecked  bool
	builtinManifestID string
}

// InstallOptions describes the expected archive identity. All supplied
// constraints are checked in staging before the release becomes visible.
type InstallOptions struct {
	SHA256     string
	Name       string
	Version    string // Manifest version, without the release tag's v prefix.
	Repository string
}

func New(dataDirectory, builtinDirectory, apiVersion string) (*Manager, error) {
	m := &Manager{root: filepath.Join(dataDirectory, "frontends"), builtin: builtinDirectory, apiVersion: apiVersion}
	index, ok, err := readBundleIndex(builtinDirectory)
	if err != nil {
		return nil, err
	}
	if ok {
		m.bundle = builtinDirectory
		m.builtin = filepath.Join(builtinDirectory, "releases", index.Default, "site")
	}
	if err := os.MkdirAll(filepath.Join(m.root, "releases"), 0755); err != nil {
		return nil, err
	}
	return m, nil
}

func (m *Manager) withLock(fn func() error) error {
	file, err := os.OpenFile(filepath.Join(m.root, "install.lock"), os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return err
	}
	defer file.Close()
	if err := filelock.TryLock(file); err != nil {
		return fmt.Errorf("another frontend operation is running: %w", err)
	}
	defer filelock.Unlock(file)
	return fn()
}

func writeJSONFile(name string, value any) error {
	data, err := json.MarshalIndent(value, "", "  ")
	if err != nil {
		return err
	}
	file, err := os.CreateTemp(filepath.Dir(name), ".frontend-*")
	if err != nil {
		return err
	}
	defer os.Remove(file.Name())
	if _, err := file.Write(data); err != nil {
		file.Close()
		return err
	}
	if err := file.Sync(); err != nil {
		file.Close()
		return err
	}
	if err := file.Close(); err != nil {
		return err
	}
	if err := os.Rename(file.Name(), name); err != nil {
		return err
	}
	return atomicfile.SyncDirectory(filepath.Dir(name))
}

func (m *Manager) invalidateSelectionCache() {
	m.cacheMu.Lock()
	m.selectionCache = cachedSelection{}
	m.cacheMu.Unlock()
}

func (m *Manager) selection() (Selection, error) {
	selPath := filepath.Join(m.root, "selection.json")
	info, statErr := os.Stat(selPath)
	if errors.Is(statErr, os.ErrNotExist) {
		m.cacheMu.Lock()
		m.selectionCache = cachedSelection{valid: true, exists: false}
		m.cacheMu.Unlock()
		return Selection{}, nil
	}
	if statErr != nil {
		return Selection{}, statErr
	}

	m.cacheMu.RLock()
	cached := m.selectionCache
	m.cacheMu.RUnlock()
	if cached.valid && cached.exists && cached.info != nil &&
		os.SameFile(cached.info, info) &&
		cached.info.Size() == info.Size() &&
		cached.info.ModTime().Equal(info.ModTime()) {
		return cached.selection, nil
	}

	var selection Selection
	data, err := os.ReadFile(selPath)
	if errors.Is(err, os.ErrNotExist) {
		return selection, nil
	}
	if err != nil {
		return selection, err
	}
	if err := json.Unmarshal(data, &selection); err != nil {
		return selection, err
	}
	if selection.Active != "" && !validID(selection.Active) || selection.Previous != nil && *selection.Previous != "" && !validID(*selection.Previous) {
		return selection, errors.New("invalid frontend selection")
	}
	m.cacheMu.Lock()
	m.selectionCache = cachedSelection{
		valid:     true,
		exists:    true,
		info:      info,
		selection: selection,
	}
	m.cacheMu.Unlock()
	return selection, nil
}

func (m *Manager) Status() (Status, error) {
	selection, err := m.selection()
	if err != nil {
		return Status{}, err
	}
	status := Status{Selection: selection, Installed: []Release{}}
	if manifest, err := readManifest(m.builtin, m.apiVersion); err == nil {
		status.Builtin = &manifest
	}
	entries, err := os.ReadDir(filepath.Join(m.root, "releases"))
	if err != nil {
		return status, err
	}
	for _, entry := range entries {
		if !entry.IsDir() || !validID(entry.Name()) {
			continue
		}
		var release Release
		data, err := os.ReadFile(filepath.Join(m.root, "releases", entry.Name(), "release.json"))
		if err != nil {
			return status, err
		}
		if err := json.Unmarshal(data, &release); err != nil {
			return status, err
		}
		status.Installed = append(status.Installed, release)
	}
	return status, nil
}

func (m *Manager) directory(id string) (string, error) {
	return m.resolveDirectory(id, false)
}

func (m *Manager) resolveDirectory(id string, verifyManifest bool) (string, error) {
	if id == "" {
		if m.builtin == "" {
			return "", errors.New("bundled frontend is unavailable")
		}
		if info, err := os.Stat(filepath.Join(m.builtin, "index.html")); err != nil || !info.Mode().IsRegular() {
			return "", errors.New("bundled frontend index.html is unavailable")
		}
		return m.builtin, nil
	}
	if !validID(id) {
		return "", errors.New("invalid frontend identifier")
	}
	directory := filepath.Join(m.root, "releases", id, "site")

	if !verifyManifest {
		// Installed release directories are immutable once stored; avoid re-reading
		// frontend.json on every static asset request while still verifying that
		// index.html remains present so missing-file recovery still triggers.
		m.cacheMu.RLock()
		cachedDir, ok := m.validatedDirs[id]
		m.cacheMu.RUnlock()
		if ok && cachedDir == directory {
			if info, err := os.Stat(filepath.Join(directory, "index.html")); err == nil && info.Mode().IsRegular() {
				return directory, nil
			}
			m.cacheMu.Lock()
			delete(m.validatedDirs, id)
			m.cacheMu.Unlock()
		}
	}

	manifest, err := readManifest(directory, m.apiVersion)
	if err != nil {
		m.cacheMu.Lock()
		delete(m.validatedDirs, id)
		m.cacheMu.Unlock()
		return "", err
	}
	if manifest.ID() != id {
		m.cacheMu.Lock()
		delete(m.validatedDirs, id)
		m.cacheMu.Unlock()
		return "", errors.New("frontend identity mismatch")
	}
	m.cacheMu.Lock()
	if m.validatedDirs == nil {
		m.validatedDirs = make(map[string]string)
	}
	m.validatedDirs[id] = directory
	m.cacheMu.Unlock()
	return directory, nil
}

func (m *Manager) ActiveDirectory() (string, error) {
	selection, err := m.selection()
	if err != nil {
		return "", err
	}
	return m.directory(selection.Active)
}

// AssetDirectory resolves retained immutable releases, including the bundled
// version. Old tabs can finish loading their chunks after a frontend switch.
func (m *Manager) AssetDirectory(name, version string) (string, error) {
	id := name + "@" + version
	if !validID(id) {
		return "", os.ErrNotExist
	}
	if dir, err := m.directory(id); err == nil {
		return dir, nil
	}
	m.cacheMu.RLock()
	checked := m.builtinIDChecked
	builtinID := m.builtinManifestID
	m.cacheMu.RUnlock()
	if !checked {
		if manifest, err := readManifest(m.builtin, m.apiVersion); err == nil {
			builtinID = manifest.ID()
			m.cacheMu.Lock()
			m.builtinIDChecked = true
			m.builtinManifestID = builtinID
			m.cacheMu.Unlock()
		}
	}
	if builtinID == id {
		return m.builtin, nil
	}
	return "", os.ErrNotExist
}

func (m *Manager) Activate(id string) error {
	defer m.invalidateSelectionCache()
	return m.withLock(func() error {
		if _, err := m.resolveDirectory(id, true); err != nil {
			return err
		}
		selection, err := m.selection()
		if err != nil {
			if id == "" {
				return writeJSONFile(filepath.Join(m.root, "selection.json"), Selection{})
			}
			return err
		}
		if selection.Active == id {
			return nil
		}
		previous := selection.Active
		return writeJSONFile(filepath.Join(m.root, "selection.json"), Selection{Active: id, Previous: &previous})
	})
}

func (m *Manager) Rollback() error {
	defer m.invalidateSelectionCache()
	return m.withLock(func() error {
		selection, err := m.selection()
		if err != nil {
			return err
		}
		if selection.Previous == nil {
			return errors.New("no previous frontend is available")
		}
		if _, err := m.resolveDirectory(*selection.Previous, true); err != nil {
			return err
		}
		previous := selection.Active
		return writeJSONFile(filepath.Join(m.root, "selection.json"), Selection{Active: *selection.Previous, Previous: &previous})
	})
}

func (m *Manager) Install(reader io.Reader, options InstallOptions) (Release, error) {
	var release Release
	err := m.withLock(func() error {
		staging, err := os.MkdirTemp(m.root, ".install-*")
		if err != nil {
			return err
		}
		defer os.RemoveAll(staging)
		archive, err := os.CreateTemp(staging, "archive-*")
		if err != nil {
			return err
		}
		defer archive.Close()
		hash := sha256.New()
		n, err := io.Copy(io.MultiWriter(archive, hash), io.LimitReader(reader, MaxArchiveBytes+1))
		if err != nil {
			return err
		}
		if n > MaxArchiveBytes {
			return errors.New("frontend archive exceeds download limit")
		}
		digest := hex.EncodeToString(hash.Sum(nil))
		if options.SHA256 != "" && !strings.EqualFold(options.SHA256, digest) {
			return errors.New("frontend archive SHA-256 mismatch")
		}
		if _, err := archive.Seek(0, 0); err != nil {
			return err
		}
		site := filepath.Join(staging, "site")
		if err := os.Mkdir(site, 0755); err != nil {
			return err
		}
		if err := unpack(archive, site); err != nil {
			return err
		}
		if err := archive.Close(); err != nil {
			return err
		}
		if err := os.Remove(archive.Name()); err != nil {
			return err
		}
		manifest, err := readManifest(site, m.apiVersion)
		if err != nil {
			return err
		}
		if options.Name != "" && manifest.Name != options.Name {
			return fmt.Errorf("frontend manifest name %q does not match expected %q", manifest.Name, options.Name)
		}
		if options.Version != "" && manifest.Version != options.Version {
			return fmt.Errorf("frontend manifest version %q does not match expected %q", manifest.Version, options.Version)
		}
		contentHash, err := treeDigest(site)
		if err != nil {
			return err
		}
		release = Release{Manifest: manifest, Repository: options.Repository, SHA256: digest, ContentHash: contentHash, InstalledAt: time.Now().UTC().Format(time.RFC3339)}
		_, err = m.store(staging, release)
		return err
	})
	return release, err
}

func (m *Manager) store(staging string, release Release) (bool, error) {
	target := filepath.Join(m.root, "releases", release.ID())
	if data, err := os.ReadFile(filepath.Join(target, "release.json")); err == nil {
		var existing Release
		if json.Unmarshal(data, &existing) != nil || existing.ContentHash != release.ContentHash {
			return false, errors.New("frontend version already exists with different content; publish a new version")
		}
		// An identical bundled/local copy may acquire its source when installed
		// from GitHub. Retaining the builtin must not erase a known source.
		if release.Repository != "" && release.Repository != existing.Repository {
			existing.Repository = release.Repository
			existing.SHA256 = release.SHA256
			return false, writeJSONFile(filepath.Join(target, "release.json"), existing)
		}
		return false, nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return false, err
	}
	if err := writeJSONFile(filepath.Join(staging, "release.json"), release); err != nil {
		return false, err
	}
	if err := os.Rename(staging, target); err != nil {
		return false, err
	}
	return true, atomicfile.SyncDirectory(filepath.Dir(target))
}

// RetainBuiltin preserves shipped frontends before later application upgrades
// replace the bundled directory. When an application upgrade ships a newer
// version of an active bundled frontend, the selection advances to it once
// while keeping the previous version available for rollback.
func (m *Manager) RetainBuiltin() error {
	if m.bundle != "" {
		added, err := m.retainBundle()
		if err != nil || len(added) == 0 {
			return err
		}
		return m.advanceBuiltinSelection(added)
	}
	if m.builtin == "" {
		return nil
	}
	if _, err := os.Stat(filepath.Join(m.builtin, "frontend.json")); errors.Is(err, os.ErrNotExist) {
		return nil // A custom site without a manifest is served but not versioned.
	}
	release, added, err := m.retain(m.builtin, Release{})
	if err != nil || !added {
		return err
	}
	return m.advanceBuiltinSelection([]Release{release})
}

// advanceBuiltinSelection upgrades an active builtin frontend when a newly
// shipped release with the same name has a higher version. Already-retained
// releases are not passed here, so a later manual rollback stays in effect
// across restarts until a newer application release arrives.
func (m *Manager) advanceBuiltinSelection(added []Release) error {
	defer m.invalidateSelectionCache()
	return m.withLock(func() error {
		selection, err := m.selection()
		if err != nil || selection.Active == "" {
			return nil
		}
		activeName, activeVersion, ok := strings.Cut(selection.Active, "@")
		if !ok {
			return nil
		}
		var best Release
		found := false
		for _, release := range added {
			if release.Name != activeName || semver.Compare("v"+release.Version, "v"+activeVersion) <= 0 {
				continue
			}
			if !found || semver.Compare("v"+release.Version, "v"+best.Version) > 0 {
				best, found = release, true
			}
		}
		if !found {
			return nil
		}
		if _, err := m.directory(best.ID()); err != nil {
			return nil
		}
		previous := selection.Active
		return writeJSONFile(filepath.Join(m.root, "selection.json"), Selection{Active: best.ID(), Previous: &previous})
	})
}

// retain stores a shipped site. Metadata from a bundle must match its files.
func (m *Manager) retain(site string, release Release) (Release, bool, error) {
	manifest, err := readManifest(site, m.apiVersion)
	if err != nil {
		return Release{}, false, err
	}
	if release.Name != "" && release.Manifest != manifest {
		return Release{}, false, errors.New("release metadata does not match frontend.json")
	}
	release.Manifest = manifest
	var added bool
	err = m.withLock(func() error {
		contentHash, err := treeDigest(site)
		if err != nil {
			return err
		}
		if release.ContentHash != "" && release.ContentHash != contentHash {
			return errors.New("files do not match the recorded content hash")
		}
		release.ContentHash = contentHash
		release.InstalledAt = time.Now().UTC().Format(time.RFC3339)
		staging, err := os.MkdirTemp(m.root, ".builtin-*")
		if err != nil {
			return err
		}
		defer os.RemoveAll(staging)
		if err := copyTree(site, filepath.Join(staging, "site")); err != nil {
			return err
		}
		added, err = m.store(staging, release)
		return err
	})
	return release, added, err
}

// installedFrom returns the newest installed release from repository that this
// server can still serve.
func (m *Manager) installedFrom(repository string) (Release, bool, error) {
	status, err := m.Status()
	if err != nil {
		return Release{}, false, err
	}
	var newest Release
	found := false
	for _, release := range status.Installed {
		if !sameRepository(release.Repository, repository) {
			continue
		}
		if _, err := m.directory(release.ID()); err != nil {
			continue
		}
		if !found || semver.Compare("v"+release.Version, "v"+newest.Version) > 0 {
			newest, found = release, true
		}
	}
	return newest, found, nil
}
