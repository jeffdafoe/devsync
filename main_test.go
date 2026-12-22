package main

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/jchv/go-webview2/webviewloader"
	"golang.org/x/sys/windows"
)

// A DLL in the current folder must not load by name once restrictDLLSearch has
// run. go-webview2 looks for WebView2Loader.dll that way before it uses its
// built-in copy.
//
// restrictDLLSearch holds for the rest of the test process. No other test
// loads a DLL from outside System32.
func TestRestrictDLLSearch(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	// Two names, because Windows returns a DLL that is already loaded without
	// a search. Any valid DLL works; this one comes with go-webview2.
	const before, after = "devsync-planted-1", "devsync-planted-2"
	for _, name := range []string{before, after, "WebView2Loader"} {
		if err := os.WriteFile(filepath.Join(dir, name+".dll"), webviewloader.WebView2Loader, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	// load unloads the DLL again, or TempDir could not delete the file.
	load := func(name string) error {
		h, err := windows.LoadLibrary(name)
		if err == nil {
			windows.FreeLibrary(h)
		}
		return err
	}

	// Without this the test would also pass if the files could never load.
	if err := load(before); err != nil {
		t.Fatalf("the planted DLL does not load before the restriction, so the test proves nothing: %v", err)
	}
	if err := restrictDLLSearch(); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{after, "WebView2Loader"} {
		if err := load(name); !errors.Is(err, windows.ERROR_MOD_NOT_FOUND) {
			t.Errorf("%s in the current folder: got %v, want ERROR_MOD_NOT_FOUND", name, err)
		}
	}
	if err := load(filepath.Join(dir, after+".dll")); err != nil {
		t.Errorf("a DLL named by its full path must still load: %v", err)
	}
}
