package oidcauth

import (
	"errors"
	"net/url"
	"os"
	"os/exec"
	"runtime"
)

// OpenBrowser opens url in the person's default browser: `open` on macOS,
// rundll32 on Windows, xdg-open elsewhere. The URL is an argument, never
// shell text. It refuses anything but http(s), and it does not try at all
// on a Linux host with no display, where only the printed link helps.
func OpenBrowser(raw string) error {
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") {
		return errors.New("oidcauth: refusing to open a non-http URL")
	}

	var cmd *exec.Cmd
	switch runtime.GOOS {
	case "darwin":
		cmd = exec.Command("open", raw)
	case "windows":
		cmd = exec.Command("rundll32", "url.dll,FileProtocolHandler", raw)
	default:
		if os.Getenv("DISPLAY") == "" && os.Getenv("WAYLAND_DISPLAY") == "" {
			return errors.New("oidcauth: no display")
		}

		cmd = exec.Command("xdg-open", raw)
	}

	if err := cmd.Start(); err != nil {
		return err
	}

	go cmd.Wait() // reap it; the browser outlives the opener
	return nil
}
