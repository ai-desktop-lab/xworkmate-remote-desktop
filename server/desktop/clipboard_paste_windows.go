//go:build windows

package desktop

import (
	"fmt"
	"syscall"
	"unicode/utf16"
	"unsafe"
)

const (
	cfUnicodeText = 13
	gmemMoveable  = 0x0002
)

var (
	kernel32Clip     = syscall.NewLazyDLL("kernel32.dll")
	procGlobalAlloc  = kernel32Clip.NewProc("GlobalAlloc")
	procGlobalLock   = kernel32Clip.NewProc("GlobalLock")
	procGlobalUnlock = kernel32Clip.NewProc("GlobalUnlock")
	procGlobalFree   = kernel32Clip.NewProc("GlobalFree")

	user32Clip            = syscall.NewLazyDLL("user32.dll")
	procOpenClipboard     = user32Clip.NewProc("OpenClipboard")
	procCloseClipboard    = user32Clip.NewProc("CloseClipboard")
	procEmptyClipboard    = user32Clip.NewProc("EmptyClipboard")
	procSetClipboardData  = user32Clip.NewProc("SetClipboardData")
)

func setClipboardText(text string) error {
	utf16Text := utf16.Encode([]rune(text + "\x00"))
	byteLen := uintptr(len(utf16Text) * 2)

	hMem, _, err := procGlobalAlloc.Call(gmemMoveable, byteLen)
	if hMem == 0 {
		return fmt.Errorf("GlobalAlloc: %w", err)
	}
	ptr, _, err := procGlobalLock.Call(hMem)
	if ptr == 0 {
		procGlobalFree.Call(hMem)
		return fmt.Errorf("GlobalLock: %w", err)
	}
	dst := unsafe.Slice((*uint16)(unsafe.Pointer(ptr)), len(utf16Text))
	copy(dst, utf16Text)
	procGlobalUnlock.Call(hMem)

	r, _, err := procOpenClipboard.Call(0)
	if r == 0 {
		procGlobalFree.Call(hMem)
		return fmt.Errorf("OpenClipboard: %w", err)
	}
	defer procCloseClipboard.Call()

	procEmptyClipboard.Call()
	r, _, err = procSetClipboardData.Call(cfUnicodeText, hMem)
	if r == 0 {
		procGlobalFree.Call(hMem)
		return fmt.Errorf("SetClipboardData: %w", err)
	}
	return nil
}
