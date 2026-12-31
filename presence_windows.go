package main

import (
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

var (
	user32                           = windows.NewLazySystemDLL("user32.dll")
	procGetLastInputInfo             = user32.NewProc("GetLastInputInfo")
	procGetTickCount                 = windows.NewLazySystemDLL("kernel32.dll").NewProc("GetTickCount")
	procSHQueryUserNotificationState = windows.NewLazySystemDLL("shell32.dll").NewProc("SHQueryUserNotificationState")
)

// quietState reports whether Windows itself would hold back a notification:
// a full-screen game or video, a presentation, or a locked screen
// (QUERY_USER_NOTIFICATION_STATE; 5 is "accepts notifications").
func quietState(state int32) bool { return state >= 1 && state <= 4 }

// someoneAtPC reports whether the mouse, keyboard or the like was used within
// the given time and nothing full-screen is running.
func someoneAtPC(within time.Duration) bool {
	info := struct{ size, tick uint32 }{size: 8}
	if ok, _, _ := procGetLastInputInfo.Call(uintptr(unsafe.Pointer(&info))); ok == 0 {
		return false
	}
	now, _, _ := procGetTickCount.Call()
	// Both count milliseconds in 32 bits; the difference survives the wrap.
	if time.Duration(uint32(now)-info.tick)*time.Millisecond > within {
		return false
	}
	var state int32
	hr, _, _ := procSHQueryUserNotificationState.Call(uintptr(unsafe.Pointer(&state)))
	return hr == 0 && !quietState(state)
}
