package extension

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"

	sdk "github.com/yetone/magpie/pkg/extension"
)

func packagedExecutableTestManifest(version, executable string) sdk.Manifest {
	return sdk.Manifest{
		Schema:  sdk.ManifestSchema,
		ID:      "fixture.packaged-exec",
		Version: version,
		Runtime: "exec",
		Entry:   "bin/worker",
		Contract: sdk.Contract{
			Version:      sdk.APIVersion{Major: 1, Minor: sdk.AgentLaunchExecutableAPIMinor},
			Capabilities: []sdk.Capability{sdk.AgentWiring},
		},
		Agents: []sdk.AgentDescriptor{{
			ID:     "packaged-agent",
			Name:   "Packaged agent",
			Bin:    "packaged-agent",
			Launch: &sdk.AgentLaunch{Executable: executable},
		}},
	}
}

func TestCatalogRequiresDeclaredPackagedAgentExecutable(t *testing.T) {
	catalog := NewCatalog(filepath.Join(t.TempDir(), "catalog"))

	missing := t.TempDir()
	catalogTestWriteManifest(t, missing, packagedExecutableTestManifest("1.0.0", "bin/launcher"))
	catalogTestWrite(t, filepath.Join(missing, "bin", "worker"), []byte("worker"), 0o755)
	if _, err := catalog.Install(t.Context(), missing, catalogTestCheck); err == nil {
		t.Fatal("catalog installed package missing its declared agent executable")
	}

	if runtime.GOOS != "windows" {
		nonExec := t.TempDir()
		catalogTestWriteManifest(t, nonExec, packagedExecutableTestManifest("1.0.0", "bin/launcher"))
		catalogTestWrite(t, filepath.Join(nonExec, "bin", "worker"), []byte("worker"), 0o755)
		catalogTestWrite(t, filepath.Join(nonExec, "bin", "launcher"), []byte("#!/bin/sh\nexit 0\n"), 0o644)
		if _, err := catalog.Install(t.Context(), nonExec, catalogTestCheck); err == nil {
			t.Fatal("catalog installed non-executable packaged agent launcher")
		}
	}
}

func TestManagerAgentExecutablePathAndVerifiedResolution(t *testing.T) {
	root := filepath.Join(t.TempDir(), "extensions")
	manager := NewManager(root)
	t.Cleanup(func() { _ = manager.Close(t.Context()) })

	source := t.TempDir()
	manifest := packagedExecutableTestManifest("1.0.0", "bin/launcher")
	catalogTestWriteManifest(t, source, manifest)
	catalogTestWrite(t, filepath.Join(source, "bin", "worker"), []byte("worker"), 0o755)
	catalogTestWrite(t, filepath.Join(source, "bin", "launcher"), []byte("#!/bin/sh\nexit 0\n"), 0o755)

	entry, err := manager.catalog.Install(t.Context(), source, catalogTestCheck)
	if err != nil {
		t.Fatal(err)
	}
	active, err := manager.ActiveModule(t.Context(), manifest.ID)
	if err != nil {
		t.Fatal(err)
	}
	desc := manifest.Agents[0]
	want := filepath.Join(root, filepath.FromSlash(entry.Directory), filepath.FromSlash("bin/launcher"))
	if got, err := manager.AgentExecutablePath(t.Context(), active, desc); err != nil || got != want {
		t.Fatalf("AgentExecutablePath = (%q, %v), want (%q, nil)", got, err, want)
	}
	if got, err := manager.AgentExecutable(t.Context(), active, desc); err != nil || got != want {
		t.Fatalf("AgentExecutable = (%q, %v), want (%q, nil)", got, err, want)
	}

	altered := desc.Clone()
	altered.Launch.Executable = "bin/worker"
	if _, err := manager.AgentExecutablePath(t.Context(), active, altered); err == nil {
		t.Fatal("AgentExecutablePath accepted mismatched descriptor")
	}
	if _, err := manager.AgentExecutable(t.Context(), active, altered); err == nil {
		t.Fatal("AgentExecutable accepted mismatched descriptor")
	}

	// Cheap discovery stays inventory-backed while full verification fails closed on tamper.
	if err := os.WriteFile(want, []byte("#!/bin/sh\necho tampered\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	if got, err := manager.AgentExecutablePath(t.Context(), active, desc); err != nil || got != want {
		t.Fatalf("AgentExecutablePath hashed package on disk: (%q, %v)", got, err)
	}
	if _, err := manager.AgentExecutable(t.Context(), active, desc); err == nil {
		t.Fatal("AgentExecutable accepted tampered executable bytes")
	}
	if err := os.WriteFile(want, []byte("#!/bin/sh\nexit 0\n"), 0o700); err != nil {
		t.Fatal(err)
	}

	if runtime.GOOS != "windows" {
		if err := os.Chmod(want, 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := manager.AgentExecutable(t.Context(), active, desc); err == nil {
			t.Fatal("AgentExecutable accepted non-executable file mode")
		}
		if err := os.Chmod(want, 0o700); err != nil {
			t.Fatal(err)
		}
	}

	// Disable, re-enable, and revision upgrades invalidate stale ownership on both paths.
	if err := manager.catalog.SetEnabled(t.Context(), manifest.ID, false); err != nil {
		t.Fatal(err)
	}
	if _, err := manager.AgentExecutablePath(t.Context(), active, desc); err == nil {
		t.Fatal("AgentExecutablePath accepted disabled module")
	}
	if _, err := manager.AgentExecutable(t.Context(), active, desc); err == nil {
		t.Fatal("AgentExecutable accepted disabled module")
	}
	if err := manager.catalog.SetEnabled(t.Context(), manifest.ID, true); err != nil {
		t.Fatal(err)
	}
	if _, err := manager.AgentExecutablePath(t.Context(), active, desc); err == nil {
		t.Fatal("AgentExecutablePath accepted stale enable generation")
	}
	if _, err := manager.AgentExecutable(t.Context(), active, desc); err == nil {
		t.Fatal("AgentExecutable accepted stale enable generation")
	}
	refreshed, err := manager.ActiveModule(t.Context(), manifest.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := manager.AgentExecutable(t.Context(), refreshed, desc); err != nil || got != want {
		t.Fatalf("AgentExecutable after re-enable = (%q, %v), want (%q, nil)", got, err, want)
	}

	nextSource := t.TempDir()
	nextManifest := packagedExecutableTestManifest("1.1.0", "bin/launcher")
	catalogTestWriteManifest(t, nextSource, nextManifest)
	catalogTestWrite(t, filepath.Join(nextSource, "bin", "worker"), []byte("worker-v2"), 0o755)
	catalogTestWrite(t, filepath.Join(nextSource, "bin", "launcher"), []byte("#!/bin/sh\nexit 0\n# v2\n"), 0o755)
	nextEntry, err := manager.catalog.Install(t.Context(), nextSource, catalogTestCheck)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := manager.AgentExecutablePath(t.Context(), refreshed, desc); err == nil {
		t.Fatal("AgentExecutablePath accepted superseded package revision")
	}
	if _, err := manager.AgentExecutable(t.Context(), refreshed, desc); err == nil {
		t.Fatal("AgentExecutable accepted superseded package revision")
	}
	nextActive, err := manager.ActiveModule(t.Context(), manifest.ID)
	if err != nil {
		t.Fatal(err)
	}
	nextWant := filepath.Join(root, filepath.FromSlash(nextEntry.Directory), filepath.FromSlash("bin/launcher"))
	if got, err := manager.AgentExecutable(t.Context(), nextActive, desc); err != nil || got != nextWant {
		t.Fatalf("AgentExecutable on upgraded revision = (%q, %v), want (%q, nil)", got, err, nextWant)
	}
}
