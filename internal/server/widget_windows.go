package server

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"time"

	"github.com/sshh12/coding-agent-proxies/internal/paths"
	"golang.org/x/sys/windows"
)

func localWidget() *widgetControl {
	exe := filepath.Join(paths.BinDir(), "AIUsageWidget.exe")
	if info, err := os.Stat(exe); err != nil || !info.Mode().IsRegular() {
		return nil
	}
	return &widgetControl{running: widgetRunning, set: func(on bool) error {
		if !on {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			return exec.CommandContext(ctx, exe, "--disable").Run()
		}
		if running, err := widgetRunning(); running || err != nil {
			return err
		}
		cmd := exec.Command(exe)
		if err := cmd.Start(); err != nil {
			return err
		}
		defer cmd.Process.Release()
		// Wait for the widget to initialize before reporting success to the dashboard.
		for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); {
			time.Sleep(50 * time.Millisecond)
			if running, err := widgetRunning(); running || err != nil {
				return err
			}
		}
		return errors.New("widget did not start")
	}}
}

// SingleInstance owns this event for the life of the tray icon, including
// when its panel is hidden. Test instances (--data) use a different name.
func widgetRunning() (bool, error) {
	name, _ := windows.UTF16PtrFromString(`Local\AIUsageWidget.exit`)
	h, err := windows.OpenEvent(windows.SYNCHRONIZE, false, name)
	if errors.Is(err, windows.ERROR_FILE_NOT_FOUND) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	windows.CloseHandle(h)
	return true, nil
}
