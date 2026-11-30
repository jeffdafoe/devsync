package main

import (
	"fmt"
	"runtime"
	"unsafe"

	"golang.org/x/sys/windows"
)

var procSHFileOperationW = windows.NewLazySystemDLL("shell32.dll").NewProc("SHFileOperationW")

const (
	foDelete           = 3
	fofNoConfirmation  = 0x0010
	fofAllowUndo       = 0x0040
	fofNoErrorUI       = 0x0400
	fofWantNukeWarning = 0x4000
)

// shFileOpStruct is SHFILEOPSTRUCTW. shellapi.h packs it to 1 byte only on
// 32-bit Windows; on 64-bit it has natural alignment, as Go lays it out.
type shFileOpStruct struct {
	hwnd                  uintptr
	wFunc                 uint32
	pFrom                 *uint16
	pTo                   *uint16
	fFlags                uint16
	fAnyOperationsAborted int32
	hNameMappings         uintptr
	progressTitle         *uint16
}

// recycle moves paths to the Recycle Bin in one shell call. When a path
// cannot go to the bin (too big, or a drive without one), Windows asks
// before it deletes it for good (FOF_WANTNUKEWARNING overrides
// FOF_NOCONFIRMATION for that case). aborted is true when someone said no.
func recycle(owner uintptr, paths []string) (aborted bool, err error) {
	if len(paths) == 0 {
		return false, nil
	}
	// The shell can show a progress or warning dialog, which needs one
	// thread with COM for the whole call.
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	if cerr := windows.CoInitializeEx(0, windows.COINIT_APARTMENTTHREADED); cerr == nil || cerr == windows.Errno(windows.S_FALSE) {
		defer windows.CoUninitialize()
	}

	// pFrom is a list of paths, each ending in NUL, with one more NUL after
	// the last.
	var from []uint16
	for _, p := range paths {
		u, err := windows.UTF16FromString(p)
		if err != nil {
			return false, err
		}
		from = append(from, u...)
	}
	from = append(from, 0)

	op := shFileOpStruct{
		hwnd:   owner,
		wFunc:  foDelete,
		pFrom:  &from[0],
		fFlags: fofAllowUndo | fofNoConfirmation | fofNoErrorUI | fofWantNukeWarning,
	}
	r, _, _ := procSHFileOperationW.Call(uintptr(unsafe.Pointer(&op)))
	runtime.KeepAlive(from)
	aborted = op.fAnyOperationsAborted != 0
	if r != 0 {
		return aborted, fmt.Errorf("the shell could not delete (code 0x%X)", r)
	}
	return aborted, nil
}
