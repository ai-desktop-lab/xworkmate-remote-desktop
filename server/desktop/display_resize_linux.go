//go:build linux

package desktop

import (
	"fmt"
	"os/exec"
)

func setDisplayResolution(width, height int) error {
	if width < 640 || height < 360 || width > 7680 || height > 4320 {
		return fmt.Errorf("invalid resolution %dx%d", width, height)
	}
	// Ensure even dimensions for video encoders.
	width &^= 1
	height &^= 1
	cmd := exec.Command("xrandr", "--fb", fmt.Sprintf("%dx%d", width, height))
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("xrandr --fb %dx%d: %w (%s)", width, height, err, string(out))
	}
	return nil
}
