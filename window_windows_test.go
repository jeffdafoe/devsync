package main

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"unsafe"

	"golang.org/x/sys/windows"
)

func TestPlaceFit(t *testing.T) {
	// The second monitor is left of the primary one and lower, with the
	// taskbar at the bottom.
	primary := windows.Rect{Left: 0, Top: 0, Right: 1920, Bottom: 1040}
	left := windows.Rect{Left: -1920, Top: 200, Right: 0, Bottom: 1240}
	small := windows.Rect{Left: 0, Top: 0, Right: 1280, Bottom: 680}
	// Each place was saved with the work area saved, and opens with work.
	cases := []struct {
		name        string
		in          windowPlace
		saved, work windows.Rect
		want        windowPlace
	}{
		{"inside", windowPlace{X: -1500, Y: 300, Width: 760, Height: 580}, left, left, windowPlace{X: -1500, Y: 300, Width: 760, Height: 580}},
		{"snapped to the left edge", windowPlace{X: -1927, Y: 200, Width: 974, Height: 1047}, left, left, windowPlace{X: -1927, Y: 200, Width: 974, Height: 1047}},
		{"hangs over the right edge", windowPlace{X: 1700, Y: 100, Width: 760, Height: 580}, primary, primary, windowPlace{X: 1700, Y: 100, Width: 760, Height: 580}},
		{"title bar above the screen", windowPlace{X: 300, Y: -200, Width: 760, Height: 580}, primary, primary, windowPlace{X: 300, Y: 0, Width: 760, Height: 580}},
		{"too little of the title bar", windowPlace{X: 1880, Y: 100, Width: 760, Height: 580}, primary, primary, windowPlace{X: 1160, Y: 100, Width: 760, Height: 580}},
		{"monitor on the left is gone", windowPlace{X: -1500, Y: 300, Width: 760, Height: 580}, left, primary, windowPlace{X: 0, Y: 300, Width: 760, Height: 580}},
		{"lower resolution, inside", windowPlace{X: 100, Y: 50, Width: 760, Height: 580}, primary, small, windowPlace{X: 100, Y: 50, Width: 760, Height: 580}},
		{"lower resolution, close button off the screen", windowPlace{X: 1100, Y: 100, Width: 760, Height: 580}, primary, small, windowPlace{X: 520, Y: 100, Width: 760, Height: 580}},
		{"lower resolution, larger than the monitor", windowPlace{X: 0, Y: 0, Width: 1900, Height: 1000, Maximized: true}, primary, small, windowPlace{X: 0, Y: 0, Width: 1280, Height: 680, Maximized: true}},
	}
	for _, c := range cases {
		got := c.in
		got.Work, c.want.Work = c.saved, c.saved
		got.fit(c.work)
		if got != c.want {
			t.Errorf("%s: got %+v, want %+v", c.name, got, c.want)
		}
	}
}

func TestLoadPlaceRejectsUnusableFiles(t *testing.T) {
	file := filepath.Join(t.TempDir(), "window.json")
	if p := loadPlace(file); p != nil {
		t.Errorf("no file: got %+v", p)
	}
	for _, raw := range []string{"", "{", `{"x":10,"y":10}`, `{"x":10,"y":10,"width":760,"height":0}`, `{"x":99999999999,"y":0,"width":760,"height":580}`, `{"x":2147483647,"y":0,"width":760,"height":580}`} {
		if err := os.WriteFile(file, []byte(raw), 0o644); err != nil {
			t.Fatal(err)
		}
		if p := loadPlace(file); p != nil {
			t.Errorf("%q: got %+v", raw, p)
		}
	}
}

func TestPlaceFileIsPerConfig(t *testing.T) {
	a := placeFile(`C:\one\devsync.json`)
	if a == placeFile(`C:\two\devsync.json`) {
		t.Error("two configs share a file")
	}
	if a != placeFile(`c:\ONE\devsync.json`) {
		t.Error("the same path in another case has its own file")
	}
}

// Opens a real window, never shown, in a saved place and closes it again.
func TestWindowReopensWhereItClosed(t *testing.T) {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()

	// A class that Windows has, so that the test need not register one.
	const class = "Static"
	const overlappedWindow = 0xCF0000
	className, _ := windows.UTF16PtrFromString(class)
	open := func(p *windowPlace) uintptr {
		t.Helper()
		var hwnd uintptr
		openAt(p, class, func() {
			hwnd, _, _ = user32.NewProc("CreateWindowExW").Call(0, uintptr(unsafe.Pointer(className)), 0,
				overlappedWindow, 10, 20, 400, 300, 0, 0, 0, 0)
		})
		if hwnd == 0 {
			t.Fatal("cannot create a window")
		}
		return hwnd
	}
	send := user32.NewProc("SendMessageW")
	file := filepath.Join(t.TempDir(), "devsync", "window.json")

	// The work area depends on the machine.
	same := func(p *windowPlace, want windowPlace) bool {
		if p == nil || p.Work == (windows.Rect{}) {
			return false
		}
		want.Work = p.Work
		return *p == want
	}

	hwnd := open(nil)
	if p, err := readPlace(hwnd); err != nil || !same(p, windowPlace{X: 10, Y: 20, Width: 400, Height: 300}) {
		t.Fatalf("without a saved place: %+v, %v", p, err)
	}
	user32.NewProc("DestroyWindow").Call(hwnd)

	want := windowPlace{X: 130, Y: 140, Width: 520, Height: 410}
	in := want
	hwnd = open(&in)
	if p, err := readPlace(hwnd); err != nil || !same(p, want) {
		t.Fatalf("with a saved place: %+v, %v", p, err)
	}
	savePlaceOnClose(file, hwnd)
	// wParam 0: another program stopped the shutdown.
	send.Call(hwnd, wmEndSession, 0, 0)
	if p := loadPlace(file); p != nil {
		t.Errorf("saved after a shutdown that was stopped: %+v", p)
	}
	send.Call(hwnd, wmClose, 0, 0)
	if p := loadPlace(file); !same(p, want) {
		t.Errorf("after close: got %+v, want %+v", p, want)
	}
	if r, _, _ := user32.NewProc("IsWindow").Call(hwnd); r != 0 {
		t.Error("the window's own procedure did not get WM_CLOSE")
	}

	// The next start, from the file.
	hwnd = open(loadPlace(file))
	if p, err := readPlace(hwnd); err != nil || !same(p, want) {
		t.Errorf("reopened from the file: %+v, %v", p, err)
	}

	// A folder with the new file's name makes the write fail.
	if err := os.Mkdir(file+".new", 0o755); err != nil {
		t.Fatal(err)
	}
	user32.NewProc("MoveWindow").Call(hwnd, 50, 60, 420, 310, 0)
	if err := savePlace(file, hwnd); err == nil {
		t.Error("the save did not fail")
	}
	if p := loadPlace(file); !same(p, want) {
		t.Errorf("a failed save changed the file: %+v", p)
	}
	if err := os.Remove(file + ".new"); err != nil {
		t.Fatal(err)
	}
	if err := savePlace(file, hwnd); err != nil {
		t.Error(err)
	}
	if p := loadPlace(file); !same(p, windowPlace{X: 50, Y: 60, Width: 420, Height: 310}) {
		t.Errorf("the save did not replace the file: %+v", p)
	}
	user32.NewProc("DestroyWindow").Call(hwnd)
}
