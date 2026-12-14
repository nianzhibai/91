package localpath

import (
	"os"
	"path/filepath"
	"testing"
)

func TestResolveAndWithinBoundaries(t *testing.T) {
	base := t.TempDir()
	if got, err := Resolve(base, "./data/previews"); err != nil || got != filepath.Join(base, "data", "previews") {
		t.Fatalf("Resolve(relative) = %q, %v", got, err)
	}
	abs := filepath.Join(t.TempDir(), "previews")
	if got, err := Resolve("/ignored", abs); err != nil || got != abs {
		t.Fatalf("Resolve(abs) = %q, %v", got, err)
	}

	workingDir, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	root := filepath.Join(t.TempDir(), "previews")
	candidate := filepath.Join(root, "nested", "video.mp4")
	relativeRoot, err := filepath.Rel(workingDir, root)
	if err != nil {
		t.Fatal(err)
	}
	if got, ok := Within(relativeRoot, candidate); !ok || got != candidate {
		t.Fatalf("Within(rel, abs) = %q, %v; want %q, true", got, ok, candidate)
	}
	sibling := filepath.Join(filepath.Dir(root), "previews-private", "secret.mp4")
	if got, ok := Within(root, sibling); ok {
		t.Fatalf("Within(sibling) = %q, true; want rejection", got)
	}
	if got, ok := RelativeWithin(root, candidate); !ok || got != filepath.Join("nested", "video.mp4") {
		t.Fatalf("RelativeWithin() = %q, %v", got, ok)
	}
}

func TestManagedReferencesFollowRootAndRejectEscapes(t *testing.T) {
	for _, root := range []string{filepath.Join(t.TempDir(), "previews"), filepath.Join(t.TempDir(), "moved previews")} {
		for _, reference := range []string{"video.mp4", "nested/video.mp4"} {
			got, ok := Managed(root, reference)
			if !ok || got != filepath.Join(root, reference) {
				t.Fatalf("Managed(%q, %q) = %q, %v", root, reference, got, ok)
			}
			relative, ok := ManagedRelative(root, got)
			if !ok || relative != reference {
				t.Fatalf("ManagedRelative(%q, %q) = %q, %v", root, got, relative, ok)
			}
		}
		for _, reference := range []string{"", ".", "..", "../private.mp4", "nested/../../private.mp4", filepath.Join(root+"-private", "secret.mp4")} {
			if path, ok := Managed(root, reference); ok {
				t.Fatalf("accepted escaping reference %q as %q", reference, path)
			}
		}
	}
}
