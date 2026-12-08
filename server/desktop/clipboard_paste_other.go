//go:build !windows && !linux

package desktop

func setClipboardText(text string) error {
	return nil
}
