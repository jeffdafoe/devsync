package main

import (
	"errors"
	"path/filepath"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

type fsEvent struct {
	rel     string // slash separated, relative to the watched root
	created bool   // added or renamed into place; a new folder needs a tree sync
	removed bool   // deleted or renamed away
}

// watchTree watches root and all subfolders with one ReadDirectoryChangesW
// handle. A per-folder watch (fsnotify) needs thousands of handles for this
// tree. When the kernel buffer overflows, changes are lost, so the caller gets
// an overflow signal and runs a full sync.
func watchTree(root string, events chan<- fsEvent, overflow chan<- struct{}, report func(error)) {
	const mask = windows.FILE_NOTIFY_CHANGE_FILE_NAME |
		windows.FILE_NOTIFY_CHANGE_DIR_NAME |
		windows.FILE_NOTIFY_CHANGE_SIZE |
		windows.FILE_NOTIFY_CHANGE_LAST_WRITE

	// The buffer must be DWORD aligned, so back it with uint64 values.
	backing := make([]uint64, 256*1024/8)
	buf := unsafe.Slice((*byte)(unsafe.Pointer(&backing[0])), len(backing)*8)

	for {
		handle, err := openDir(root)
		if err != nil {
			report(err)
			time.Sleep(5 * time.Second)
			continue
		}
		for {
			var n uint32
			err := windows.ReadDirectoryChanges(handle, &buf[0], uint32(len(buf)), true, mask, &n, nil, 0)
			if errors.Is(err, windows.ERROR_NOTIFY_ENUM_DIR) || (err == nil && n == 0) {
				signal(overflow)
				continue
			}
			if err != nil {
				report(err)
				break
			}
			parseEvents(buf[:n], events)
		}
		windows.CloseHandle(handle)
		time.Sleep(5 * time.Second)
		// Changes made while the watch was down are not known.
		signal(overflow)
	}
}

func openDir(root string) (windows.Handle, error) {
	p, err := windows.UTF16PtrFromString(root)
	if err != nil {
		return 0, err
	}
	return windows.CreateFile(p,
		windows.FILE_LIST_DIRECTORY,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE,
		nil,
		windows.OPEN_EXISTING,
		windows.FILE_FLAG_BACKUP_SEMANTICS,
		0)
}

func parseEvents(buf []byte, events chan<- fsEvent) {
	var offset uint32
	for {
		info := (*windows.FileNotifyInformation)(unsafe.Pointer(&buf[offset]))
		name := windows.UTF16ToString(unsafe.Slice(&info.FileName, info.FileNameLength/2))
		switch info.Action {
		case windows.FILE_ACTION_ADDED, windows.FILE_ACTION_RENAMED_NEW_NAME:
			events <- fsEvent{rel: filepath.ToSlash(name), created: true}
		case windows.FILE_ACTION_MODIFIED:
			events <- fsEvent{rel: filepath.ToSlash(name)}
		case windows.FILE_ACTION_REMOVED, windows.FILE_ACTION_RENAMED_OLD_NAME:
			events <- fsEvent{rel: filepath.ToSlash(name), removed: true}
		}
		if info.NextEntryOffset == 0 {
			return
		}
		offset += info.NextEntryOffset
	}
}

func signal(ch chan<- struct{}) {
	select {
	case ch <- struct{}{}:
	default:
	}
}
