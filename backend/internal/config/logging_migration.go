package config

import (
	"bytes"
	"errors"
	"fmt"
	"os"

	"gopkg.in/yaml.v3"
)

const (
	// Historical releases accepted logging.max_total_size_mb in [1, 10240]
	// (with 0 selecting the default). Startup migration clamps only values that
	// were valid under that schema and continues rejecting values that were
	// never legal (negative numbers or > 10240).
	legacyMinLogMaxTotalSizeMB = 1
	legacyMaxLogMaxTotalSizeMB = 10240
)

// LogMaxTotalSizeMigration reports whether a legacy logging.max_total_size_mb
// value outside [MinLogMaxTotalSizeMB, MaxLogMaxTotalSizeMB] was clamped.
type LogMaxTotalSizeMigration struct {
	Migrated   bool
	PreviousMB int
	CurrentMB  int
}

func clampLegacyLogMaxTotalSize(mb int) (int, bool) {
	if mb >= legacyMinLogMaxTotalSizeMB && mb < MinLogMaxTotalSizeMB {
		return MinLogMaxTotalSizeMB, true
	}
	if mb > MaxLogMaxTotalSizeMB && mb <= legacyMaxLogMaxTotalSizeMB {
		return MaxLogMaxTotalSizeMB, true
	}
	return mb, false
}

// ParseStartup validates YAML for startup and read-only maintenance commands,
// clamping previously legal logging.max_total_size_mb values in memory without
// modifying disk. Live API saves and reloads continue to use strict Parse.
func ParseStartup(data []byte) (*Config, LogMaxTotalSizeMigration, error) {
	return parseConfig(data, true)
}

// LoadStartup reads path (initializing it from config.example.yaml if absent,
// like Load) and parses it with ParseStartup so legacy log size limits do not
// block startup before config migrations run.
func LoadStartup(path string) (*Config, LogMaxTotalSizeMigration, error) {
	b, err := readOrInitConfigFile(path)
	if err != nil {
		return nil, LogMaxTotalSizeMigration{}, err
	}
	return ParseStartup(b)
}

// MigrateLegacyLogMaxTotalSize atomically clamps a previously legal but now
// out-of-range logging.max_total_size_mb value on disk and updates the manager
// snapshot so subsequent migrations, strict Parse, and the admin panel accept
// the upgraded configuration.
func (m *Manager) MigrateLegacyLogMaxTotalSize() (LogMaxTotalSizeMigration, error) {
	if m == nil {
		return LogMaxTotalSizeMigration{}, errors.New("configuration manager is unavailable")
	}
	m.updateMu.Lock()
	defer m.updateMu.Unlock()

	data, err := os.ReadFile(m.path)
	if err != nil {
		return LogMaxTotalSizeMigration{}, fmt.Errorf("read config for log size migration: %w", err)
	}
	_, migration, err := ParseStartup(data)
	if err != nil {
		return LogMaxTotalSizeMigration{}, err
	}
	if !migration.Migrated {
		return LogMaxTotalSizeMigration{}, nil
	}

	var root yaml.Node
	if err := yaml.Unmarshal(data, &root); err != nil {
		return LogMaxTotalSizeMigration{}, fmt.Errorf("parse config for log size migration: %w", err)
	}
	document := ensureDocumentMapping(&root)
	if loggingNode, exists := mappingValue(document, "logging"); exists {
		if loggingNode.Kind == yaml.AliasNode {
			head, line, foot := loggingNode.HeadComment, loggingNode.LineComment, loggingNode.FootComment
			*loggingNode = *copyConfigValue(loggingNode)
			loggingNode.HeadComment, loggingNode.LineComment, loggingNode.FootComment = head, line, foot
		}
		setIntValue(loggingNode, "max_total_size_mb", migration.CurrentMB)
	} else {
		// logging came from a root merge key (<<: *defaults). Copy the resolved
		// section before overriding max_total_size_mb so sibling logging fields
		// inherited through the merge key are preserved.
		var values map[string]yaml.Node
		if err := yaml.Unmarshal(data, &values); err != nil {
			return LogMaxTotalSizeMigration{}, fmt.Errorf("resolve merged logging config: %w", err)
		}
		var loggingNode *yaml.Node
		if inherited, ok := values["logging"]; ok {
			cloned := copyConfigValue(&inherited)
			if cloned.Kind == yaml.MappingNode {
				loggingNode = cloned
			}
		}
		if loggingNode == nil {
			loggingNode = &yaml.Node{Kind: yaml.MappingNode}
		}
		setIntValue(loggingNode, "max_total_size_mb", migration.CurrentMB)
		document.Content = append(document.Content,
			&yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: "logging"},
			loggingNode,
		)
	}

	var out bytes.Buffer
	encoder := yaml.NewEncoder(&out)
	encoder.SetIndent(2)
	if err := encoder.Encode(&root); err != nil {
		_ = encoder.Close()
		return LogMaxTotalSizeMigration{}, fmt.Errorf("encode migrated config: %w", err)
	}
	if err := encoder.Close(); err != nil {
		return LogMaxTotalSizeMigration{}, fmt.Errorf("encode migrated config: %w", err)
	}
	updated := out.Bytes()
	parsed, err := Parse(updated)
	if err != nil {
		return LogMaxTotalSizeMigration{}, fmt.Errorf("validate migrated config: %w", err)
	}
	mode := configFileMode(m.path)
	if err := writeFileAtomically(m.path, updated, mode); err != nil {
		return LogMaxTotalSizeMigration{}, err
	}
	if _, err := m.publishLocked(parsed, configVersion(updated)); err != nil {
		if restoreErr := writeFileAtomically(m.path, data, mode); restoreErr != nil {
			err = errors.Join(err, fmt.Errorf("restore config after log size migration apply failure: %w", restoreErr))
		}
		return LogMaxTotalSizeMigration{}, fmt.Errorf("apply migrated log size configuration: %w", err)
	}
	return migration, nil
}
