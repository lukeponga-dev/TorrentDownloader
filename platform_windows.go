//go:build windows

package main

import (
	"os"
	"os/exec"
	"syscall"
	"unsafe"
)

func openBrowser(url string) error {
	return exec.Command("rundll32", "url.dll,FileProtocolHandler", url).Start()
}

func openFolder(path string) error {
	// explorer.exe returns a non-zero exit code even on success, so just start it.
	return exec.Command("explorer.exe", path).Start()
}

var (
	user32         = syscall.NewLazyDLL("user32.dll")
	procMessageBox = user32.NewProc("MessageBoxW")
)

// fatal shows a message box (the Windows build has no console) and exits.
func fatal(msg string) {
	title, _ := syscall.UTF16PtrFromString("Torrent Downloader")
	text, _ := syscall.UTF16PtrFromString(msg)
	procMessageBox.Call(0, uintptr(unsafe.Pointer(text)), uintptr(unsafe.Pointer(title)), 0x10)
	os.Exit(1)
}
