package main

import (
	"path/filepath"
	"testing"
)

func TestWorkspaceStoreRoundTrip(t *testing.T) {
	store, err := openWorkspaceStore(filepath.Join(t.TempDir(), "nested", "workspace.json"))
	if err != nil {
		t.Fatal(err)
	}

	loaded, err := store.Load()
	if err != nil {
		t.Fatal(err)
	}
	if loaded != "" {
		t.Fatalf("expected empty first load, got %q", loaded)
	}

	const snapshot = `{"activeView":"today","emails":[]}`
	if err := store.Save(snapshot); err != nil {
		t.Fatal(err)
	}
	loaded, err = store.Load()
	if err != nil {
		t.Fatal(err)
	}
	if loaded != snapshot {
		t.Fatalf("expected %q, got %q", snapshot, loaded)
	}
}

func TestWorkspaceStoreRejectsInvalidJSON(t *testing.T) {
	store, err := openWorkspaceStore(filepath.Join(t.TempDir(), "workspace.json"))
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Save("not-json"); err == nil {
		t.Fatal("expected invalid JSON error")
	}
}
