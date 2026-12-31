// The portable installer contains a Windows setup program and a small copy of
// this launcher. Only the launcher needs to stay on disk after setup.
package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
)

var installer, launcher, icon, goLicense []byte
var check = flag.Bool("check", false, "show the detected environment without making changes")

func dialog(message, action string) bool {
	fmt.Fprintln(os.Stderr, message)
	if os.Getenv("DISPLAY") == "" && os.Getenv("WAYLAND_DISPLAY") == "" {
		return false
	}
	var cmd *exec.Cmd
	if _, err := exec.LookPath("zenity"); err == nil {
		kind := "--error"
		if action != "" {
			kind = "--question"
		}
		args := []string{kind, "--width=390", "--title=PsiLink", "--no-markup", "--text=" + message}
		if action != "" {
			args = append(args, "--ok-label="+action, "--cancel-label=Cancel")
		}
		cmd = exec.Command("zenity", args...)
	} else if _, err := exec.LookPath("kdialog"); err == nil {
		args := []string{"--title", "PsiLink", "--error", message}
		if action != "" {
			args = []string{"--title", "PsiLink", "--yes-label", action, "--no-label", "Cancel", "--yesno", message}
		}
		cmd = exec.Command("kdialog", args...)
	} else if _, err := exec.LookPath("xmessage"); err == nil {
		buttons := "OK:0"
		if action != "" {
			buttons = action + ":0,Cancel:1"
		}
		cmd = exec.Command("xmessage", "-center", "-title", "PsiLink", "-buttons", buttons, message)
	} else {
		// Minimal desktops may only support notifications. Opening the installer
		// explicitly starts setup when a single usable session is present.
		if action == "Install" || action == "Save installer" {
			return true
		}
		_ = exec.Command("notify-send", "PsiLink", message).Run()
		return false
	}
	return cmd.Run() == nil
}

func installing() func() {
	cmd := exec.Command("zenity", "--progress", "--pulsate", "--no-cancel", "--auto-close", "--title=PsiLink", "--text=Installing PsiLink…")
	input, err := cmd.StdinPipe()
	if err == nil && cmd.Start() == nil {
		return func() {
			fmt.Fprintln(input, "100")
			input.Close()
			_ = cmd.Wait()
		}
	}
	_ = exec.Command("notify-send", "PsiLink", "Installing PsiLink…").Run()
	return func() {}
}

func dataHome() string {
	if dir := os.Getenv("XDG_DATA_HOME"); filepath.IsAbs(dir) {
		return dir
	}
	return filepath.Join(os.Getenv("HOME"), ".local/share")
}

func writeFile(path string, contents []byte, mode os.FileMode) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0755); err != nil {
		return err
	}
	file, err := os.CreateTemp(dir, ".unspire-*")
	if err != nil {
		return err
	}
	defer os.Remove(file.Name())
	_, err = file.Write(contents)
	if closeErr := file.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	if err = os.Chmod(file.Name(), mode); err != nil {
		return err
	}
	return os.Rename(file.Name(), path)
}

// Desktop entries have two escaping passes, and percent introduces field codes.
func desktopEntry(program string) ([]byte, error) {
	if strings.ContainsAny(program, "\r\n") {
		return nil, errors.New("Cannot create a shortcut in a path containing a line break.")
	}
	quoted := strings.NewReplacer(`\`, `\\\\`, `"`, `\\"`, "$", `\\$`, "`", "\\\\`", "%", "%%").Replace(program)
	return []byte(`[Desktop Entry]
Type=Application
Name=PsiLink
Comment=Play StarCraft on LAN or a private server
Categories=Game;StrategyGame;
StartupWMClass=psilink.exe
Icon=org.unspire.Launcher
Terminal=false
Exec="` + quoted + `"
Actions=LAN;

[Desktop Action LAN]
Name=Play on LAN
Exec="` + quoted + `" --lan
`), nil
}

func saveLauncher(home string, env environment) error {
	dir := filepath.Join(home, "unspire")
	program := filepath.Join(dir, "unspire")
	desktop, err := desktopEntry(program)
	if err != nil {
		return err
	}
	state, err := json.Marshal(env)
	if err != nil {
		return err
	}
	for _, file := range []struct {
		path     string
		contents []byte
		mode     os.FileMode
	}{
		{program, launcher, 0755},
		{filepath.Join(dir, "LICENSE-Go.txt"), goLicense, 0644},
		{filepath.Join(dir, "wine.json"), state, 0600},
		{filepath.Join(home, "icons/hicolor/scalable/apps/org.unspire.Launcher.svg"), icon, 0644},
		{filepath.Join(home, "applications/org.unspire.Launcher.desktop"), desktop, 0644},
	} {
		if err := writeFile(file.path, file.contents, file.mode); err != nil {
			return err
		}
	}
	return nil
}

func saved(home string) (environment, error) {
	var env environment
	data, err := os.ReadFile(filepath.Join(home, "unspire/wine.json"))
	if err != nil || json.Unmarshal(data, &env) != nil {
		return env, errors.New("Please run PsiLink setup again with Battle.net open.")
	}
	return env, env.validate()
}

func install(home string, env environment) (string, error) {
	// Stage in a private directory on the user's disk, outside a potentially
	// noexec or size-limited /tmp. Never execute an adjacent download by name.
	dir := filepath.Join(home, "unspire")
	if err := os.MkdirAll(dir, 0700); err != nil {
		return "", err
	}
	stage, err := os.MkdirTemp(dir, "setup-")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(stage)
	exe := filepath.Join(stage, "PsiLink-setup.exe")
	if err = os.WriteFile(exe, installer, 0600); err != nil {
		return "", err
	}
	if err = env.command(exe, "/S").Run(); err != nil {
		return "", fmt.Errorf("Setup failed (%w). Close StarCraft and PsiLink, then try again.", err)
	}
	path, err := env.installedPath()
	if err != nil {
		return "", err
	}
	return path, saveLauncher(home, env)
}

// A sandbox or Steam must start setup with its own environment and runtime.
func exportInstaller() error {
	home, err := os.UserHomeDir()
	if err != nil {
		return err
	}
	if !dialog(managed.Error()+"\n\nSave the included Windows installer to your home folder?", "Save installer") {
		return nil
	}
	file, err := os.CreateTemp(home, "PsiLink-setup-*.exe")
	if err != nil {
		return err
	}
	_, err = file.Write(installer)
	if closeErr := file.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		os.Remove(file.Name())
		return err
	}
	fmt.Println(file.Name())
	if err := exec.Command("xdg-open", home).Start(); err != nil {
		return fmt.Errorf("Open %s with Battle.net’s launcher.", file.Name())
	}
	return nil
}

func run() error {
	lan := flag.Bool("lan", false, "open LAN play")
	prefix := flag.String("prefix", "", "Battle.net Wine prefix")
	wine := flag.String("wine", "", "matching Wine executable")
	flag.Parse()

	if !*check && os.Getenv("DISPLAY") == "" && os.Getenv("WAYLAND_DISPLAY") == "" {
		return errors.New("Open PsiLink from your graphical desktop.")
	}
	home := dataHome()
	if !filepath.IsAbs(home) {
		return errors.New("Could not find the current user's home folder.")
	}
	var env environment
	var err error
	if *prefix != "" || *wine != "" {
		env = environment{Prefix: *prefix, Wine: *wine}
		err = env.validate()
	} else if len(installer) > 0 {
		for {
			env, err = discover("/proc")
			if errors.Is(err, managed) && !*check {
				return exportInstaller()
			}
			if err == nil || *check {
				break
			}
			if !dialog(err.Error(), "Try again") {
				return nil
			}
		}
	} else {
		env, err = saved(home)
	}
	if err != nil {
		return err
	}
	if *check {
		if env.umu() {
			fmt.Println(env.Prefix, env.Proton, env.GameID, "(umu-launcher)")
		} else {
			fmt.Println(env.Prefix, env.Wine)
		}
		return nil
	}

	var path string
	if len(installer) > 0 {
		if !dialog("Install PsiLink alongside StarCraft?\n\nBattle.net environment\n"+env.Prefix+"\n\nYou can open PsiLink from the applications menu after setup.", "Install") {
			return nil
		}
		done := installing()
		path, err = install(home, env)
		done()
	} else {
		path, err = env.installedPath()
	}
	if err != nil {
		return err
	}
	cmd := env.command(path)
	if *lan {
		cmd.Args = append(cmd.Args, "--lan")
	}
	return syscall.Exec(cmd.Path, cmd.Args, cmd.Environ())
}

func main() {
	if err := run(); err != nil {
		if *check {
			fmt.Fprintln(os.Stderr, err)
		} else {
			dialog(err.Error(), "")
		}
		os.Exit(1)
	}
}
