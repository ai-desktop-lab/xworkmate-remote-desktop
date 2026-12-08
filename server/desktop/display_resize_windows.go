//go:build windows

package desktop

import (
	"fmt"
	"math"
	"syscall"
	"unsafe"
)

const (
	dmPelsWidth  = 0x00080000
	dmPelsHeight = 0x00100000
	cdsUpdateReg = 0x00000001
	dispSuccess  = 0
)

type devModeW struct {
	dmDeviceName       [32]uint16
	dmSpecVersion      uint16
	dmDriverVersion    uint16
	dmSize             uint16
	dmDriverExtra      uint16
	dmFields           uint32
	dmPositionX        int32
	dmPositionY        int32
	dmDisplayOrient    uint32
	dmDisplayFixedOut  uint32
	dmColor            int16
	dmDuplex           int16
	dmYResolution      int16
	dmTTOption         int16
	dmCollate          int16
	dmFormName         [32]uint16
	dmLogPixels        uint16
	dmBitsPerPel       uint32
	dmPelsWidth        uint32
	dmPelsHeight       uint32
	dmDisplayFlags     uint32
	dmDisplayFrequency uint32
	dmICMMethod        uint32
	dmICMIntent        uint32
	dmMediaType        uint32
	dmDitherType       uint32
	dmReserved1        uint32
	dmReserved2        uint32
	dmPanningWidth     uint32
	dmPanningHeight    uint32
}

var (
	user32Display            = syscall.NewLazyDLL("user32.dll")
	procEnumDisplaySettingsW = user32Display.NewProc("EnumDisplaySettingsW")
	procChangeDisplaySetW    = user32Display.NewProc("ChangeDisplaySettingsW")
)

func setDisplayResolution(width, height int) error {
	if width < 640 || height < 360 || width > 7680 || height > 4320 {
		return fmt.Errorf("invalid resolution %dx%d", width, height)
	}

	var best devModeW
	bestScore := math.MaxFloat64
	found := false

	for i := uint32(0); ; i++ {
		var dm devModeW
		dm.dmSize = uint16(unsafe.Sizeof(dm))
		ret, _, _ := procEnumDisplaySettingsW.Call(0, uintptr(i), uintptr(unsafe.Pointer(&dm)))
		if ret == 0 {
			break
		}
		if dm.dmBitsPerPel != 32 {
			continue
		}
		dw := float64(int(dm.dmPelsWidth) - width)
		dh := float64(int(dm.dmPelsHeight) - height)
		score := dw*dw + dh*dh
		if score < bestScore {
			bestScore = score
			best = dm
			found = true
			if score == 0 {
				break
			}
		}
	}

	if !found {
		return fmt.Errorf("no supported 32-bit display mode found")
	}

	best.dmFields = dmPelsWidth | dmPelsHeight
	ret, _, _ := procChangeDisplaySetW.Call(uintptr(unsafe.Pointer(&best)), cdsUpdateReg)
	if int32(ret) != dispSuccess {
		return fmt.Errorf("ChangeDisplaySettingsW(%dx%d) failed with code %d", best.dmPelsWidth, best.dmPelsHeight, int32(ret))
	}
	return nil
}
