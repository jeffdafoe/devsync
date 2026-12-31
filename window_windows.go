package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"unsafe"

	"golang.org/x/sys/windows"
)

var (
	procCallNextHookEx      = user32.NewProc("CallNextHookEx")
	procCallWindowProcW     = user32.NewProc("CallWindowProcW")
	procGetMonitorInfoW     = user32.NewProc("GetMonitorInfoW")
	procGetWindowPlacement  = user32.NewProc("GetWindowPlacement")
	procGetWindowRect       = user32.NewProc("GetWindowRect")
	procIsIconic            = user32.NewProc("IsIconic")
	procMonitorFromRect     = user32.NewProc("MonitorFromRect")
	procMonitorFromWindow   = user32.NewProc("MonitorFromWindow")
	procSetWindowLongPtrW   = user32.NewProc("SetWindowLongPtrW")
	procSetWindowsHookExW   = user32.NewProc("SetWindowsHookExW")
	procShowWindow          = user32.NewProc("ShowWindow")
	procUnhookWindowsHookEx = user32.NewProc("UnhookWindowsHookEx")
)

const (
	hcbtCreateWnd         = 3
	monitorDefaultNearest = 2
	swShowMinimized       = 2
	swShowMaximized       = 3
	whCBT                 = 5
	wmClose               = 0x0010
	wmEndSession          = 0x0016
	wpfRestoreToMaximized = 2

	// The class name go-webview2 gives its window.
	webviewClass = "webview"

	// How much of the title bar must be on a monitor, so that the window can
	// be seen and dragged.
	titleBarHeight  = 32
	titleBarVisible = 100

	minWindowWidth  = 200
	minWindowHeight = 100

	// Windows keeps screen coordinates within 16 bits.
	maxCoordinate = 1 << 15
)

// windowPlace is where the window was, in screen coordinates. A maximized
// window keeps the place that it returns to when it is no longer maximized.
type windowPlace struct {
	X         int32 `json:"x"`
	Y         int32 `json:"y"`
	Width     int32 `json:"width"`
	Height    int32 `json:"height"`
	Maximized bool  `json:"maximized"`
	// Work is the work area of the monitor at that time. When it is another
	// one at the next start, the place may not fit any more.
	Work windows.Rect `json:"work"`
}

// placeFile gives each devsync.json its own file, because two copies of
// devsync with different configs can run at the same time.
func placeFile(configPath string) string {
	sum := sha256.Sum256([]byte(strings.ToLower(configPath)))
	return filepath.Join(os.Getenv("LOCALAPPDATA"), "devsync", "window-"+hex.EncodeToString(sum[:8])+".json")
}

// loadPlace returns nil when there is no usable place: the first start, or a
// damaged file. The window then opens in the default place.
func loadPlace(file string) *windowPlace {
	raw, err := os.ReadFile(file)
	if err != nil {
		return nil
	}
	p := &windowPlace{}
	if json.Unmarshal(raw, p) != nil || p.Width < minWindowWidth || p.Height < minWindowHeight {
		return nil
	}
	for _, v := range []int32{p.X, p.Y, p.Width, p.Height} {
		if v < -maxCoordinate || v > maxCoordinate {
			return nil
		}
	}
	return p
}

func savePlace(file string, hwnd uintptr) error {
	p, err := readPlace(hwnd)
	if err != nil {
		return err
	}
	raw, err := json.Marshal(p)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
		return err
	}
	// Windows can end the process during a shutdown. A new file that then
	// replaces the old one leaves the last good place when that happens.
	if err := os.WriteFile(file+".new", raw, 0o644); err != nil {
		return err
	}
	return os.Rename(file+".new", file)
}

// windowPlacement is WINDOWPLACEMENT.
type windowPlacement struct {
	length  uint32
	flags   uint32
	showCmd uint32
	minPos  [2]int32
	maxPos  [2]int32
	normal  windows.Rect
}

func readPlace(hwnd uintptr) (*windowPlace, error) {
	var wp windowPlacement
	wp.length = uint32(unsafe.Sizeof(wp))
	if r, _, err := procGetWindowPlacement.Call(hwnd, uintptr(unsafe.Pointer(&wp))); r == 0 {
		return nil, err
	}
	if wp.showCmd != swShowMinimized && wp.showCmd != swShowMaximized {
		// Not wp.normal: for a window snapped to a side of the screen, that is
		// the place from before the snap, which can be on another monitor.
		var rc windows.Rect
		if r, _, err := procGetWindowRect.Call(hwnd, uintptr(unsafe.Pointer(&rc))); r == 0 {
			return nil, err
		}
		return placeFromRect(rc).withWork()
	}

	mon, _, _ := procMonitorFromWindow.Call(hwnd, monitorDefaultNearest)
	info, err := getMonitorInfo(mon)
	if err != nil {
		return nil, err
	}
	p := placeFromRect(wp.normal)
	// Microsoft documents flags as always zero here, but Windows 11 does set
	// this one for a window that was minimized from maximized.
	p.Maximized = wp.showCmd == swShowMaximized || wp.flags&wpfRestoreToMaximized != 0
	// WINDOWPLACEMENT counts from the work area, which starts lower or further
	// right than the monitor when a taskbar is at its top or left.
	p.X += info.work.Left - info.monitor.Left
	p.Y += info.work.Top - info.monitor.Top
	// Windows maximizes on the monitor that holds most of this place, so that
	// must be the monitor that the window is on now.
	if from := monitorOf(p.rect()); from != mon {
		if old, err := getMonitorInfo(from); err == nil {
			p.X += info.work.Left - old.work.Left
			p.Y += info.work.Top - old.work.Top
		}
		p.fit(info.work)
	}
	return p.withWork()
}

func placeFromRect(rc windows.Rect) *windowPlace {
	return &windowPlace{X: rc.Left, Y: rc.Top, Width: rc.Right - rc.Left, Height: rc.Bottom - rc.Top}
}

func (p *windowPlace) rect() windows.Rect {
	return windows.Rect{Left: p.X, Top: p.Y, Right: p.X + p.Width, Bottom: p.Y + p.Height}
}

func (p *windowPlace) titleBar() windows.Rect {
	rc := p.rect()
	rc.Bottom = rc.Top + titleBarHeight
	return rc
}

func (p *windowPlace) withWork() (*windowPlace, error) {
	info, err := getMonitorInfo(monitorOf(p.titleBar()))
	if err != nil {
		return nil, err
	}
	p.Work = info.work
	return p, nil
}

// monitorInfo is MONITORINFO. work is the monitor without the taskbar.
type monitorInfo struct {
	size    uint32
	monitor windows.Rect
	work    windows.Rect
	flags   uint32
}

func getMonitorInfo(mon uintptr) (*monitorInfo, error) {
	info := &monitorInfo{}
	info.size = uint32(unsafe.Sizeof(*info))
	if r, _, _ := procGetMonitorInfoW.Call(mon, uintptr(unsafe.Pointer(info))); r == 0 {
		return nil, errors.New("cannot read the monitor")
	}
	return info, nil
}

// monitorOf returns the monitor that holds the largest part of rc, or the
// nearest one when no monitor holds any.
func monitorOf(rc windows.Rect) uintptr {
	mon, _, _ := procMonitorFromRect.Call(uintptr(unsafe.Pointer(&rc)), monitorDefaultNearest)
	return mon
}

// fit moves the window inside work, the work area of the monitor to open on,
// when that is not the one it was saved with (the monitor is gone, or has
// another resolution) or when the title bar cannot be reached. Otherwise the
// place stays exact: a window may hang over an edge, and a snapped one always
// does by a few pixels.
func (p *windowPlace) fit(work windows.Rect) {
	visible := min(p.X+p.Width, work.Right) - max(p.X, work.Left)
	if work == p.Work && visible >= titleBarVisible && p.Y >= work.Top && p.Y+titleBarHeight <= work.Bottom {
		return
	}
	p.Width = min(p.Width, work.Right-work.Left)
	p.Height = min(p.Height, work.Bottom-work.Top)
	p.X = max(work.Left, min(p.X, work.Right-p.Width))
	p.Y = max(work.Top, min(p.Y, work.Bottom-p.Height))
}

// createStruct is CREATESTRUCTW.
type createStruct struct {
	param    uintptr
	instance uintptr
	menu     uintptr
	parent   uintptr
	cy       int32
	cx       int32
	y        int32
	x        int32
	style    int32
	name     *uint16
	class    uintptr // a string, or an atom below 0x10000
	exStyle  uint32
}

// cbtCreateWnd is CBT_CREATEWNDW.
type cbtCreateWnd struct {
	create      *createStruct
	insertAfter uintptr
}

// openAt runs create, and puts the first top-level window of that class that
// it makes at p. go-webview2 takes no position, and it shows its window and
// then waits for the browser before it returns. Moving the window after that
// would show it in the wrong place first, so a hook changes the position while
// Windows creates it. When the hook fails, the window opens where create put it.
//
// create must make the window on the calling thread, and that thread must be
// locked to its goroutine. For main, go-webview2 does that.
func openAt(p *windowPlace, class string, create func()) {
	if p == nil {
		create()
		return
	}
	if info, err := getMonitorInfo(monitorOf(p.titleBar())); err == nil {
		p.fit(info.work)
	}
	done := false
	hookProc := windows.NewCallback(func(code int32, wParam, lParam uintptr) uintptr {
		if code == hcbtCreateWnd && !done {
			// Reads lParam as a pointer in the way that go vet accepts.
			cs := (*(**cbtCreateWnd)(unsafe.Pointer(&lParam))).create
			if cs.parent == 0 && isClass(cs.class, class) {
				cs.x, cs.y, cs.cx, cs.cy = p.X, p.Y, p.Width, p.Height
				done = true
			}
		}
		r, _, _ := procCallNextHookEx.Call(0, uintptr(code), wParam, lParam)
		return r
	})
	hook, _, _ := procSetWindowsHookExW.Call(whCBT, hookProc, 0, uintptr(windows.GetCurrentThreadId()))
	if hook != 0 {
		defer procUnhookWindowsHookEx.Call(hook)
	}
	create()
}

func isClass(class uintptr, want string) bool {
	if class < 0x10000 {
		return false
	}
	name := *(**uint16)(unsafe.Pointer(&class))
	return strings.EqualFold(windows.UTF16PtrToString(name), want)
}

func maximizeWindow(hwnd uintptr) {
	// Started minimized, from a shortcut that says so: leave it there.
	if r, _, _ := procIsIconic.Call(hwnd); r != 0 {
		return
	}
	procShowWindow.Call(hwnd, swShowMaximized)
}

// savePlaceOnClose saves the place when the window closes or Windows shuts
// down. After Run returns it is too late, because the window is gone.
// go-webview2 has no close event, so this puts a window procedure in front of
// the library's own. Call it on the window's thread.
func savePlaceOnClose(file string, hwnd uintptr) {
	const gwlpWndProc = ^uintptr(3) // -4
	var next uintptr
	proc := windows.NewCallback(func(hwnd, msg, wParam, lParam uintptr) uintptr {
		if msg == wmClose || (msg == wmEndSession && wParam != 0) {
			// There is no one left to tell. The next start then uses the
			// place saved before this one.
			_ = savePlace(file, hwnd)
		}
		r, _, _ := procCallWindowProcW.Call(next, hwnd, msg, wParam, lParam)
		return r
	})
	next, _, _ = procSetWindowLongPtrW.Call(hwnd, gwlpWndProc, proc)
}
