package config

import (
	"bytes"
	"errors"
	"os"
	"strconv"
	"strings"
	"testing"
)

func TestParseStartupClampsLegacyLogMaxTotalSize(t *testing.T) {
	tests := []struct {
		name     string
		source   string
		wantMB   int
		wantMig  LogMaxTotalSizeMigration
		wantFail bool
	}{
		{
			name:   "omitted uses default without migration",
			source: "{}\n",
			wantMB: 30,
		},
		{
			name:   "zero uses default without migration",
			source: "logging:\n  max_total_size_mb: 0\n",
			wantMB: 30,
		},
		{
			name:    "legacy lower bound 1 clamps to 30",
			source:  "logging:\n  max_total_size_mb: 1\n",
			wantMB:  30,
			wantMig: LogMaxTotalSizeMigration{Migrated: true, PreviousMB: 1, CurrentMB: 30},
		},
		{
			name:    "legacy 29 clamps to 30",
			source:  "logging:\n  max_total_size_mb: 29\n",
			wantMB:  30,
			wantMig: LogMaxTotalSizeMigration{Migrated: true, PreviousMB: 29, CurrentMB: 30},
		},
		{
			name:   "in-range 30 untouched",
			source: "logging:\n  max_total_size_mb: 30\n",
			wantMB: 30,
		},
		{
			name:   "in-range 500 untouched",
			source: "logging:\n  max_total_size_mb: 500\n",
			wantMB: 500,
		},
		{
			name:    "legacy 501 clamps to 500",
			source:  "logging:\n  max_total_size_mb: 501\n",
			wantMB:  500,
			wantMig: LogMaxTotalSizeMigration{Migrated: true, PreviousMB: 501, CurrentMB: 500},
		},
		{
			name:    "legacy upper bound 10240 clamps to 500",
			source:  "logging:\n  max_total_size_mb: 10240\n",
			wantMB:  500,
			wantMig: LogMaxTotalSizeMigration{Migrated: true, PreviousMB: 10240, CurrentMB: 500},
		},
		{
			name:     "negative still rejected",
			source:   "logging:\n  max_total_size_mb: -1\n",
			wantFail: true,
		},
		{
			name:     "above legacy max still rejected",
			source:   "logging:\n  max_total_size_mb: 10241\n",
			wantFail: true,
		},
		{
			name:     "non-integer still rejected",
			source:   "logging:\n  max_total_size_mb: \"large\"\n",
			wantFail: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			cfg, mig, err := ParseStartup([]byte(tc.source))
			if tc.wantFail {
				if err == nil {
					t.Fatalf("ParseStartup(%q) succeeded, want error", tc.source)
				}
				return
			}
			if err != nil {
				t.Fatalf("ParseStartup(%q) failed: %v", tc.source, err)
			}
			if cfg.Logging.MaxTotalSizeMB != tc.wantMB {
				t.Fatalf("MaxTotalSizeMB = %d, want %d", cfg.Logging.MaxTotalSizeMB, tc.wantMB)
			}
			if mig != tc.wantMig {
				t.Fatalf("migration = %+v, want %+v", mig, tc.wantMig)
			}
		})
	}
}

func TestMigrateLegacyLogMaxTotalSizeRewritesFilePreservingCommentsAndPermissions(t *testing.T) {
	for _, tc := range []struct {
		name     string
		previous int
		want     int
	}{
		{name: "clamp up", previous: 15, want: 30},
		{name: "clamp down", previous: 1024, want: 500},
	} {
		t.Run(tc.name, func(t *testing.T) {
			source := strings.ReplaceAll(`# top comment
server:
  listen: "127.0.0.1:9999"
logging:
  level: debug
  # keep this comment
  max_file_size_mb: 5
  max_total_size_mb: __OLD__ # inline comment
  retention_days: 7
`, "__OLD__", strconv.Itoa(tc.previous))
			manager, path := newManagerForTest(t, source)

			// NewManager must remain read-only until migration runs explicitly.
			beforeMigration, err := os.ReadFile(path)
			if err != nil || string(beforeMigration) != source {
				t.Fatalf("NewManager mutated disk prematurely")
			}
			if got := manager.LiveSettings().LogMaxTotalSizeMB; got != tc.want {
				t.Fatalf("LiveSettings().LogMaxTotalSizeMB = %d, want %d", got, tc.want)
			}

			mig, err := manager.MigrateLegacyLogMaxTotalSize()
			if err != nil {
				t.Fatalf("MigrateLegacyLogMaxTotalSize failed: %v", err)
			}
			wantMig := LogMaxTotalSizeMigration{Migrated: true, PreviousMB: tc.previous, CurrentMB: tc.want}
			if mig != wantMig {
				t.Fatalf("migration = %+v, want %+v", mig, wantMig)
			}

			written, version, err := manager.ReadYAML()
			if err != nil {
				t.Fatal(err)
			}
			if manager.observedVersion != version {
				t.Fatalf("manager observedVersion did not follow migrated file")
			}
			cfg, err := Parse(written)
			if err != nil {
				t.Fatalf("strict Parse after migration failed: %v\n%s", err, written)
			}
			if cfg.Logging.MaxTotalSizeMB != tc.want || cfg.Logging.Level != "debug" ||
				cfg.Logging.EffectiveRetentionDays() != 7 || cfg.Server.Listen != "127.0.0.1:9999" {
				t.Fatalf("migrated config = %+v", cfg)
			}
			for _, comment := range []string{"# top comment", "# keep this comment", "# inline comment"} {
				if !strings.Contains(string(written), comment) {
					t.Fatalf("lost comment %q in:\n%s", comment, written)
				}
			}
			info, err := os.Stat(path)
			if err != nil || info.Mode().Perm() != 0o640 {
				t.Fatalf("file permissions changed: info=%v err=%v", info, err)
			}

			again, err := manager.MigrateLegacyLogMaxTotalSize()
			if err != nil || again.Migrated {
				t.Fatalf("second migration = %+v, err=%v", again, err)
			}
			afterSecond, err := os.ReadFile(path)
			if err != nil || !bytes.Equal(written, afterSecond) {
				t.Fatalf("second migration modified file")
			}
		})
	}
}

func TestMigrateLegacyLogMaxTotalSizeHandlesAliasesAndMergeKeys(t *testing.T) {
	cases := []struct {
		name   string
		source string
	}{
		{
			name: "value alias",
			source: `limit: &limit 1024
logging:
  level: debug
  max_total_size_mb: *limit
`,
		},
		{
			name: "section alias",
			source: `log_defaults: &log_defaults
  level: debug
  max_total_size_mb: 1024
logging: *log_defaults
`,
		},
		{
			name: "section merge key",
			source: `log_defaults: &log_defaults
  level: debug
  max_total_size_mb: 1024
logging:
  <<: *log_defaults
`,
		},
		{
			name: "root merge key",
			source: `defaults: &defaults
  logging:
    level: debug
    max_total_size_mb: 1024
<<: *defaults
`,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			manager, path := newManagerForTest(t, tc.source)
			mig, err := manager.MigrateLegacyLogMaxTotalSize()
			if err != nil {
				t.Fatalf("MigrateLegacyLogMaxTotalSize failed: %v", err)
			}
			if !mig.Migrated || mig.PreviousMB != 1024 || mig.CurrentMB != 500 {
				t.Fatalf("migration = %+v", mig)
			}
			written, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			cfg, err := Parse(written)
			if err != nil {
				t.Fatalf("strict Parse failed: %v\n%s", err, written)
			}
			if cfg.Logging.MaxTotalSizeMB != 500 || cfg.Logging.Level != "debug" {
				t.Fatalf("migrated logging = %+v", cfg.Logging)
			}
		})
	}
}

func TestMigrateLegacyLogMaxTotalSizeDoesNotTouchValidOrInvalidFiles(t *testing.T) {
	t.Run("valid untouched", func(t *testing.T) {
		for _, source := range []string{
			"{}\n",
			"logging:\n  max_total_size_mb: 0\n",
			"logging:\n  max_total_size_mb: 30\n",
			"logging:\n  max_total_size_mb: 500\n",
		} {
			manager, path := newManagerForTest(t, source)
			mig, err := manager.MigrateLegacyLogMaxTotalSize()
			if err != nil || mig.Migrated {
				t.Fatalf("source=%q mig=%+v err=%v", source, mig, err)
			}
			got, _ := os.ReadFile(path)
			if string(got) != source {
				t.Fatalf("valid file modified: got %q, want %q", got, source)
			}
		}
	})

	t.Run("invalid untouched", func(t *testing.T) {
		for _, source := range []string{
			"logging:\n  max_total_size_mb: -1\n",
			"logging:\n  max_total_size_mb: 10241\n",
			"logging:\n  max_total_size_mb: 1024\n  retention_days: -1\n",
		} {
			manager, path := newManagerForTest(t, "{}\n")
			if err := os.WriteFile(path, []byte(source), 0o600); err != nil {
				t.Fatal(err)
			}
			mig, err := manager.MigrateLegacyLogMaxTotalSize()
			if err == nil || mig.Migrated {
				t.Fatalf("source=%q succeeded: mig=%+v err=%v", source, mig, err)
			}
			got, _ := os.ReadFile(path)
			if string(got) != source {
				t.Fatalf("invalid file modified: got %q, want %q", got, source)
			}
		}
	})
}

func TestMigrateLegacyLogMaxTotalSizeRollsBackWhenLiveApplyFails(t *testing.T) {
	manager, path := newManagerForTest(t, "logging:\n  max_total_size_mb: 64\n")
	if err := manager.SetApply(func(settings LiveSettings) error {
		if settings.LogMaxTotalSizeMB == 500 {
			return errors.New("apply rejected")
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	original := []byte("logging:\n  max_total_size_mb: 1024\n")
	if err := os.WriteFile(path, original, 0o640); err != nil {
		t.Fatal(err)
	}
	mig, err := manager.MigrateLegacyLogMaxTotalSize()
	if err == nil || mig.Migrated {
		t.Fatalf("migration = %+v err=%v, want apply error", mig, err)
	}
	got, _ := os.ReadFile(path)
	if !bytes.Equal(got, original) || manager.LiveSettings().LogMaxTotalSizeMB != 64 {
		t.Fatalf("failed apply did not restore file and snapshot: %s", got)
	}
}

func TestManagerStillRejectsLegacyLogMaxTotalSizeOnSaveReloadAndSyncTemplate(t *testing.T) {
	manager, path := newManagerForTest(t, "logging:\n  max_total_size_mb: 64\n")
	for _, source := range []string{
		"logging:\n  max_total_size_mb: 29\n",
		"logging:\n  max_total_size_mb: 501\n",
	} {
		if _, err := manager.ReplaceYAML([]byte(source), ""); err == nil {
			t.Fatalf("ReplaceYAML(%q) succeeded, want validation error", source)
		}
		if err := os.WriteFile(path, []byte(source), 0o640); err != nil {
			t.Fatal(err)
		}
		if changed, err := manager.Reload(); err == nil || changed {
			t.Fatalf("Reload(%q) changed=%v err=%v, want validation error", source, changed, err)
		}
		if changed, err := manager.SyncTemplate(); err == nil || changed {
			t.Fatalf("SyncTemplate(%q) changed=%v err=%v, want validation error", source, changed, err)
		}
		if got := manager.LiveSettings().LogMaxTotalSizeMB; got != 64 {
			t.Fatalf("LiveSettings().LogMaxTotalSizeMB = %d, want 64", got)
		}
	}
}
