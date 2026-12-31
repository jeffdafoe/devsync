package main

import (
	_ "embed"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unsafe"

	"github.com/jchv/go-webview2"
	"golang.org/x/sys/windows"
)

//go:embed ui.html
var pageHTML string

// Kept for the life of the process; Windows frees it on exit.
var instanceMutex windows.Handle

func main() {
	if err := restrictDLLSearch(); err != nil {
		showWarning("devsync", "Cannot limit where Windows looks for DLLs: "+err.Error())
		return
	}
	exe, err := os.Executable()
	if err != nil {
		showWarning("devsync", err.Error())
		return
	}
	configPath := filepath.Join(filepath.Dir(exe), "devsync.json")
	cfg, problem, err := loadConfig(configPath)
	if err != nil {
		showWarning("devsync – config error", err.Error()+"\n\nFix "+configPath+" and start devsync again.")
		return
	}
	// Setup mode: the config cannot run a sync yet (first run, or a value
	// that no longer works). The window shows only Settings, and nothing
	// connects or watches until a save restarts devsync.
	setup := problem != nil
	title := "devsync – " + cfg.Host
	if setup {
		title = "devsync – setup"
	} else {
		// After a settings save, the old process is still exiting when the
		// new one starts, so wait for its lock instead of refusing to start.
		restarted := len(os.Args) > 1 && os.Args[1] == "--restart"
		if !singleInstance(cfg, restarted) {
			showWarning("devsync", "devsync is already running for "+cfg.LocalDir+".")
			return
		}
	}

	placePath := placeFile(configPath)
	place := loadPlace(placePath)
	var w webview2.WebView
	openAt(place, webviewClass, func() {
		w = webview2.NewWithOptions(webview2.WebViewOptions{
			AutoFocus: true,
			DataPath:  filepath.Join(os.Getenv("LOCALAPPDATA"), "devsync"),
			// The size and Center are for a start without a saved place.
			WindowOptions: webview2.WindowOptions{
				Title:  title,
				Width:  760,
				Height: 580,
				Center: true,
				// Resource ID from winres/devsync.rc.
				IconId: 1,
			},
		})
	})
	if w == nil {
		showWarning("devsync", "Cannot open the window. The WebView2 runtime is missing or failed to start.")
		return
	}
	defer w.Destroy()

	app := newApp(cfg)
	app.hwnd = uintptr(w.Window())
	if place != nil && place.Maximized {
		maximizeWindow(app.hwnd)
	}
	savePlaceOnClose(placePath, app.hwnd)
	ui := &ui{w: w, app: app, exe: exe, configPath: configPath, placePath: placePath, setup: setup}
	ui.upd = &updater{exe: exe, log: app.addLog}
	if setup && !errors.Is(problem, errNoConfig) {
		ui.problem = problem.Error()
	}
	ui.bind()
	w.SetHtml(pageHTML)
	if !setup {
		app.start()
		if cfg.CheckUpdates {
			go ui.upd.run()
		}
		go ui.pushLoop()
	}
	w.Run()
}

// restrictDLLSearch makes Windows look only in System32 for a DLL that is
// loaded by name. It must run before the window opens: go-webview2 first tries
// to load WebView2Loader.dll by name and uses its built-in copy only when that
// fails. Without this, Windows would also look in the exe's folder, the current
// folder and PATH, and run a WebView2Loader.dll that someone put there.
//
// It holds for the whole process and cannot be undone. A DLL loaded by its
// full path, as the WebView2 runtime is, still loads.
func restrictDLLSearch() error {
	return windows.SetDefaultDllDirectories(windows.LOAD_LIBRARY_SEARCH_SYSTEM32)
}

func singleInstance(cfg *Config, wait bool) bool {
	name, _ := windows.UTF16PtrFromString(`Local\devsync-` + strings.NewReplacer(`\`, "_", ":", "_").Replace(strings.ToLower(cfg.LocalDir)))
	deadline := time.Now().Add(10 * time.Second)
	for {
		h, err := windows.CreateMutex(nil, false, name)
		if err != windows.ERROR_ALREADY_EXISTS {
			instanceMutex = h
			return true
		}
		windows.CloseHandle(h)
		if !wait || time.Now().After(deadline) {
			return false
		}
		time.Sleep(200 * time.Millisecond)
	}
}

func showWarning(title, text string) {
	// MessageBox runs a modal loop on the calling thread.
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	t, _ := windows.UTF16PtrFromString(text)
	c, _ := windows.UTF16PtrFromString(title)
	windows.MessageBox(0, t, c, windows.MB_OK|windows.MB_ICONWARNING|windows.MB_TOPMOST|windows.MB_SETFOREGROUND)
}

var (
	user32           = windows.NewLazySystemDLL("user32.dll")
	procFindWindowW  = user32.NewProc("FindWindowW")
	procPostMessageW = user32.NewProc("PostMessageW")
)

// closeWarning closes the showWarning box that has this title. #32770 is the
// dialog class; a box with only OK takes WM_CLOSE as OK, so showWarning returns.
func closeWarning(title string) {
	class, _ := windows.UTF16PtrFromString("#32770")
	c, _ := windows.UTF16PtrFromString(title)
	h, _, _ := procFindWindowW.Call(uintptr(unsafe.Pointer(class)), uintptr(unsafe.Pointer(c)))
	if h != 0 {
		procPostMessageW.Call(h, wmClose, 0, 0)
	}
}

type ui struct {
	w          webview2.WebView
	app        *App
	upd        *updater
	exe        string
	configPath string
	placePath  string
	// setup is true when the window shows only Settings; problem is what is
	// wrong with the config file, or "" on the first run.
	setup   bool
	problem string

	mu      sync.Mutex
	ready   bool
	sentSeq int
}

type settingsPayload struct {
	Config     *Config  `json:"config"`
	Folders    []string `json:"folders"`
	ConfigPath string   `json:"configPath"`
	Setup      bool     `json:"setup"`
	Problem    string   `json:"problem"`
	Version    string   `json:"version"`
}

// Bound functions run on the UI thread, so they do only quick work.
func (u *ui) bind() {
	u.w.Bind("devsyncReady", func() {
		u.mu.Lock()
		u.ready = true
		u.sentSeq = 0
		u.mu.Unlock()
	})
	u.w.Bind("devsyncPause", func(paused bool) {
		go u.app.setPaused(paused)
	})
	u.w.Bind("devsyncFullSync", func() {
		go u.app.requestFullSync()
	})
	u.w.Bind("devsyncReconnect", func() {
		u.app.reconnectNow()
	})
	u.w.Bind("devsyncErrors", func() []logEntry {
		return u.app.errorList()
	})
	u.w.Bind("devsyncClearErrors", func() {
		u.app.clearErrors()
	})
	u.w.Bind("devsyncReviewList", func() []string {
		return u.app.reviewList()
	})
	u.w.Bind("devsyncApproveDeletes", func() {
		go u.app.approveDeletes()
	})
	u.w.Bind("devsyncDiscardDeletes", func() {
		go u.app.discardDeletes()
	})
	u.w.Bind("devsyncGetSettings", func() settingsPayload {
		return settingsPayload{
			Config:     u.app.cfg,
			Folders:    topFolders(u.app.cfg),
			ConfigPath: u.configPath,
			Setup:      u.setup,
			Problem:    u.problem,
			Version:    Version,
		}
	})
	u.w.Bind("devsyncSaveSettings", u.saveSettings)
	// The download takes seconds, so it runs off the UI thread. The page
	// follows it through the update status in each snapshot.
	u.w.Bind("devsyncInstallUpdate", func() {
		go func() {
			if err := u.upd.install(); err != nil {
				return
			}
			if err := u.restart(); err != nil {
				u.upd.restartFailed(err)
			}
		}()
	})

	// Folder lists and the transfer plan wait for the server, so they run off
	// the UI thread and answer through devsyncReply.
	u.w.Bind("devsyncListLocal", func(id int, dir, name string) {
		go func() {
			res, err := u.app.listLocal(dir, name)
			u.reply(id, res, err)
		}()
	})
	u.w.Bind("devsyncListRemote", func(id int, dir, name string) {
		go func() {
			res, err := u.app.listRemote(dir, name)
			u.reply(id, res, err)
		}()
	})
	u.w.Bind("devsyncPlanTransfer", func(id int, req transferRequest) {
		go func() {
			res, err := u.app.planTransfer(req)
			u.reply(id, res, err)
		}()
	})
	u.w.Bind("devsyncStartTransfer", func(id int, overwrite bool) string {
		if err := u.app.startTransfer(id, overwrite); err != nil {
			return err.Error()
		}
		return ""
	})
	u.w.Bind("devsyncCancelTransfer", func() {
		u.app.cancelTransfer()
	})
	u.w.Bind("devsyncPlanDelete", func(id int, req deleteRequest) {
		go func() {
			res, err := u.app.planDelete(req)
			u.reply(id, res, err)
		}()
	})
	u.w.Bind("devsyncMakeDir", func(id int, remote bool, dir, name string) {
		go func() {
			u.reply(id, nil, u.app.makeDir(remote, dir, name))
		}()
	})
	u.w.Bind("devsyncRename", func(id int, remote bool, dir, oldName, newName string) {
		go func() {
			u.reply(id, nil, u.app.renameItem(remote, dir, oldName, newName))
		}()
	})
	u.w.Bind("devsyncStartDelete", func(id int) string {
		if err := u.app.startDelete(id); err != nil {
			return err.Error()
		}
		return ""
	})
}

// reply resolves the page's promise for call id.
func (u *ui) reply(id int, res any, err error) {
	data, merr := json.Marshal(res)
	if err == nil && merr != nil {
		err = merr
	}
	msg := ""
	if err != nil {
		msg = err.Error()
		data = []byte("null")
	}
	quoted, _ := json.Marshal(msg)
	js := "window.devsyncReply(" + strconv.Itoa(id) + "," + string(data) + "," + string(quoted) + ")"
	u.w.Dispatch(func() {
		u.w.Eval(js)
	})
}

// saveSettings checks and writes the config, then restarts devsync to apply
// it. It returns an error message for the form, or "" on success.
func (u *ui) saveSettings(raw string) string {
	cfg := defaultConfig()
	if err := json.Unmarshal([]byte(raw), cfg); err != nil {
		return err.Error()
	}
	if err := normalizeConfig(cfg); err != nil {
		return err.Error()
	}
	if err := saveConfig(u.configPath, cfg); err != nil {
		return "Cannot write " + u.configPath + ": " + err.Error()
	}
	if err := u.restart(); err != nil {
		return "Saved, but cannot restart devsync: " + err.Error() + ". Close and start it again."
	}
	return ""
}

// restart starts a new devsync process and closes this one. The new process
// waits for this one's instance lock (--restart).
func (u *ui) restart() error {
	// Before the start, so that the new process finds the file. Terminate
	// below ends the loop without a WM_CLOSE. When the save fails, the new
	// window opens where the last one closed, which is no reason to stop.
	_ = savePlace(u.placePath, u.app.hwnd)
	if err := exec.Command(u.exe, "--restart").Start(); err != nil {
		return err
	}
	// Let a pending promise resolve in the page before the window closes.
	go func() {
		time.Sleep(300 * time.Millisecond)
		// Terminate is PostQuitMessage, which posts to the queue of the
		// thread that calls it. Called from this goroutine it would reach a
		// thread with no window, the UI loop would never end, and the new
		// process would give up waiting for the instance lock. Dispatch
		// runs it on the UI thread.
		u.w.Dispatch(func() {
			u.w.Terminate()
		})
	}()
	return nil
}

// topFolders lists the local top-level folders for the delete checklist,
// plus listed folders that main no longer has (they may still exist on the
// server).
func topFolders(cfg *Config) []string {
	seen := map[string]bool{}
	var out []string
	entries, _ := os.ReadDir(cfg.LocalDir)
	for _, e := range entries {
		if e.IsDir() && !strings.EqualFold(e.Name(), ".git") {
			seen[strings.ToLower(e.Name())] = true
			out = append(out, e.Name())
		}
	}
	for _, d := range cfg.DeleteDirs {
		if !seen[strings.ToLower(d)] {
			seen[strings.ToLower(d)] = true
			out = append(out, d)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		return strings.ToLower(out[i]) < strings.ToLower(out[j])
	})
	return out
}

func (u *ui) pushLoop() {
	ticker := time.NewTicker(250 * time.Millisecond)
	defer ticker.Stop()
	for range ticker.C {
		u.mu.Lock()
		ready := u.ready
		since := u.sentSeq
		u.mu.Unlock()
		if !ready {
			continue
		}
		snap := u.app.snapshot(since)
		snap.Update = u.upd.snapshot()
		if n := len(snap.Log); n > 0 {
			u.mu.Lock()
			u.sentSeq = snap.Log[n-1].Seq
			u.mu.Unlock()
		}
		data, err := json.Marshal(snap)
		if err != nil {
			continue
		}
		js := "window.devsyncUpdate(" + string(data) + ")"
		u.w.Dispatch(func() {
			u.w.Eval(js)
		})
	}
}
