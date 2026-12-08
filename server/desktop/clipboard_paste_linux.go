//go:build linux

package desktop

import (
	"fmt"
	"os/exec"
	"strings"
)

func setClipboardText(text string) error {
	cmd := exec.Command("xclip", "-selection", "clipboard")
	cmd.Stdin = strings.NewReader(text)
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("xclip: %w (%s)", err, string(out))
	}
	return nil
}
