//go:build !windows && !linux

package desktop

func setDisplayResolution(width, height int) error {
	return nil
}
