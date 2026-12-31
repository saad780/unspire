package main

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"
	"unicode/utf16"
)

// Proton and GameID are set only for Battle.net sessions started by
// umu-launcher, which runs Proton inside a container.
type environment struct {
	Prefix   string
	Wine     string
	Settings map[string]string
	Proton   string `json:",omitempty"`
	GameID   string `json:",omitempty"`
}

var procfs = "/proc"

func (e environment) umu() bool {
	return e.Proton != ""
}

// Wine also exports process-local socket descriptors and loader state. Only
// forward settings that can be shared by a second Windows application.
func shared(key string) bool {
	switch key {
	case "WINESERVER", "WINEDLLPATH", "WINEDLLOVERRIDES", "WINEESYNC", "WINEFSYNC",
		"WINENTSYNC", "WINEARCH", "DXVK_CONFIG_FILE", "DXVK_FILTER_DEVICE_NAME",
		"VK_ICD_FILENAMES", "VK_DRIVER_FILES", "DRI_PRIME", "__NV_PRIME_RENDER_OFFLOAD",
		"__GLX_VENDOR_LIBRARY_NAME":
		return true
	}
	return false
}

func exists(path string) bool {
	s, err := os.Stat(path)
	return err == nil && s.Mode().IsRegular()
}

func wineProgram(loader string) string {
	dir := filepath.Dir(loader)
	if strings.HasSuffix(dir, "-unix") && filepath.Base(filepath.Dir(dir)) == "wine" {
		dir = filepath.Join(dir, "../../../bin")
	}
	for _, name := range []string{"wine", "wine64"} {
		if program, err := exec.LookPath(filepath.Join(dir, name)); err == nil {
			return program
		}
	}
	return ""
}

func protonWine(proton string) string {
	for _, dir := range []string{"files", "dist"} {
		if wine := filepath.Join(proton, dir, "bin/wine"); filepath.IsAbs(wine) && exists(wine) {
			return wine
		}
	}
	return ""
}

// Chromium renames Battle.net's main thread, so the process name alone can miss it.
func battleNet(p string) bool {
	name, _ := os.ReadFile(filepath.Join(p, "comm"))
	if strings.EqualFold(strings.TrimSpace(string(name)), "battle.net.exe") {
		return true
	}
	args, _ := os.ReadFile(filepath.Join(p, "cmdline"))
	program, _, _ := bytes.Cut(args, []byte{0})
	return strings.EqualFold(string(program[bytes.LastIndexAny(program, `\/`)+1:]), "battle.net.exe")
}

var noSession = errors.New("Open Battle.net as usual, leave it running, then try again.")
var managed = errors.New("Battle.net is running through Steam or a sandboxed app. Use its Run EXE option to open the Windows installer in the same environment.")

func sameFile(a, b string) bool {
	x, err := os.Stat(a)
	y, err2 := os.Stat(b)
	return err == nil && err2 == nil && os.SameFile(x, y)
}

// Only read the environment of Battle.net processes owned by this user.
// Compare both files through the process root before trusting container paths.
func discover(proc string) (environment, error) {
	var found environment
	processes, _ := filepath.Glob(filepath.Join(proc, "[0-9]*"))
	for _, p := range processes {
		info, err := os.Stat(p)
		if err != nil || info.Sys().(*syscall.Stat_t).Uid != uint32(os.Getuid()) {
			continue
		}
		if !battleNet(p) {
			continue
		}
		loader, err := os.Readlink(filepath.Join(p, "exe"))
		if err != nil || !filepath.IsAbs(loader) {
			continue
		}
		switch filepath.Base(loader) {
		case "wine", "wine64", "wine-preloader", "wine64-preloader":
		default:
			continue
		}
		data, err := os.ReadFile(filepath.Join(p, "environ"))
		if err != nil {
			continue
		}
		env := environment{Settings: map[string]string{}}
		home, _ := os.UserHomeDir()
		vars := map[string]string{}
		for _, entry := range bytes.Split(data, []byte{0}) {
			key, value, _ := strings.Cut(string(entry), "=")
			switch key {
			case "FLATPAK_ID", "STEAM_COMPAT_DATA_PATH", "SteamAppId", "PROTONPATH", "GAMEID":
				vars[key] = value
			case "HOME":
				home = value
			case "WINEPREFIX":
				env.Prefix = value
			default:
				if shared(key) {
					env.Settings[key] = value
				}
			}
		}
		// umu-launcher sets Steam's variables too, but unlike Steam it names the
		// Proton build and game, which is enough to start programs in the prefix.
		if vars["FLATPAK_ID"] == "" && filepath.IsAbs(vars["PROTONPATH"]) && vars["GAMEID"] != "" {
			// The container's files are not readable through the process root, and
			// Proton's own Wine settings only apply inside it.
			prefix, err := filepath.EvalSymlinks(env.Prefix)
			if err != nil || !filepath.IsAbs(env.Prefix) {
				return environment{}, managed
			}
			env = environment{Prefix: prefix, Proton: vars["PROTONPATH"], GameID: vars["GAMEID"]}
			env.Wine = protonWine(env.Proton)
		} else {
			if vars["FLATPAK_ID"] != "" || vars["STEAM_COMPAT_DATA_PATH"] != "" || vars["SteamAppId"] != "" {
				return environment{}, managed
			}
			if env.Prefix == "" {
				env.Prefix = filepath.Join(home, ".wine")
			}
			if !filepath.IsAbs(env.Prefix) || exists(filepath.Join(p, "root/.flatpak-info")) ||
				!sameFile(env.Prefix, filepath.Join(p, "root", env.Prefix)) || !sameFile(loader, filepath.Join(p, "exe")) {
				return environment{}, managed
			}
			env.Wine = wineProgram(loader)
		}
		if err := env.validate(); err != nil {
			return environment{}, err
		}
		if found.Prefix != "" && (!sameFile(found.Prefix, env.Prefix) || found.Wine != env.Wine && !sameFile(found.Wine, env.Wine)) {
			return environment{}, errors.New("Multiple Battle.net installations are open. Leave only the one you use for StarCraft running, then try again.")
		}
		found = env
	}
	if found.Prefix == "" {
		return environment{}, noSession
	}
	return found, nil
}

// A wineserver can only read the memory of processes in its own user
// namespace, and PsiLink needs that to start StarCraft. Each umu-run makes a
// new namespace, so find the server that already owns the prefix, if any.
func (e environment) session() (pid, wine string, env []string) {
	processes, _ := filepath.Glob(filepath.Join(procfs, "[0-9]*"))
	for _, p := range processes {
		info, err := os.Stat(p)
		if err != nil || info.Sys().(*syscall.Stat_t).Uid != uint32(os.Getuid()) {
			continue
		}
		name, _ := os.ReadFile(filepath.Join(p, "comm"))
		data, err := os.ReadFile(filepath.Join(p, "environ"))
		if err != nil || strings.TrimSpace(string(name)) != "wineserver" {
			continue
		}
		var prefix, proton string
		env = nil
		for _, entry := range bytes.Split(data, []byte{0}) {
			key, value, _ := strings.Cut(string(entry), "=")
			switch key {
			case "", "WINESERVERSOCKET", "WINELOADERNOEXEC", "WINEPRELOADRESERVE", "WINELOADER":
				continue
			case "WINEPREFIX":
				prefix = value
			case "PROTONPATH":
				proton = value
			}
			env = append(env, string(entry))
		}
		if wine = protonWine(proton); wine != "" && sameFile(prefix, e.Prefix) {
			return filepath.Base(p), wine, env
		}
	}
	return "", "", nil
}

func (e environment) validate() error {
	if e.umu() {
		_, wine, _ := e.session()
		if _, err := exec.LookPath("umu-run"); err != nil && wine == "" {
			return errors.New("umu-run is missing. Open Battle.net as usual, leave it running, then try again.")
		}
	} else if !filepath.IsAbs(e.Wine) || syscall.Access(e.Wine, 1) != nil || !exists(e.Wine) {
		return errors.New("The Wine runner is missing. Open Battle.net and run PsiLink setup again.")
	}
	drive, err := os.Stat(filepath.Join(e.Prefix, "drive_c"))
	registry, regErr := os.Open(filepath.Join(e.Prefix, "system.reg"))
	if regErr != nil {
		return fmt.Errorf("Cannot find the Battle.net environment in %s.", e.Prefix)
	}
	defer registry.Close()
	if !filepath.IsAbs(e.Prefix) || err != nil || !drive.IsDir() {
		return errors.New("Missing Wine drive. Run setup with Battle.net open.")
	}
	var header [1024]byte
	n, err := registry.Read(header[:])
	if err != nil || !bytes.Contains(header[:n], []byte("#arch=win64")) {
		return errors.New("PsiLink needs a 64-bit Wine environment.")
	}
	return nil
}

func (e environment) command(args ...string) *exec.Cmd {
	var cmd *exec.Cmd
	if !e.umu() {
		cmd = exec.Command(e.Wine, args...)
		cmd.Env = append(os.Environ(), "WINEPREFIX="+e.Prefix)
		for k, v := range e.Settings {
			if shared(k) {
				cmd.Env = append(cmd.Env, k+"="+v)
			}
		}
	} else if pid, wine, env := e.session(); pid != "" {
		theirs, err := os.Readlink(filepath.Join(procfs, pid, "ns/user"))
		ours, err2 := os.Readlink(filepath.Join(procfs, "self/ns/user"))
		if err == nil && err2 == nil && theirs == ours {
			cmd = exec.Command(wine, args...)
		} else {
			cmd = exec.Command("nsenter", append([]string{"-t", pid, "-U", "-m", "--preserve-credentials", "--", wine}, args...)...)
		}
		cmd.Env = env
	} else {
		// Without a running session, umu-run starts one. A Proton build that
		// has since been removed is replaced by the latest GE-Proton.
		proton := e.Proton
		if protonWine(proton) == "" {
			proton = "GE-Proton"
		}
		cmd = exec.Command("umu-run", args...)
		cmd.Env = append(os.Environ(), "WINEPREFIX="+e.Prefix, "PROTONPATH="+proton, "GAMEID="+e.GameID, "PROTON_VERB=runinprefix")
	}
	// Wine's automatic shortcut calls the system wine executable, which can
	// open the prefix with the wrong runner. Use the saved launcher instead.
	var overrides string
	for _, entry := range cmd.Env {
		if value, ok := strings.CutPrefix(entry, "WINEDLLOVERRIDES="); ok {
			overrides = value
		}
	}
	if !strings.Contains(strings.ToLower(overrides), "winemenubuilder") {
		if overrides != "" {
			overrides += ";"
		}
		cmd.Env = append(cmd.Env, "WINEDLLOVERRIDES="+overrides+"winemenubuilder.exe=")
	}
	cmd.Stderr = os.Stderr
	return cmd
}

func (e environment) installedPath() (string, error) {
	// The Windows user name can differ from the Linux login. Use Unicode and
	// keep user-controlled paths out of cmd's command language.
	cmd := e.command("cmd.exe", "/d", "/u", "/c", "set LOCALAPPDATA")
	cmd.WaitDelay = 3 * time.Second
	out, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("Could not read the Wine profile: %w", err)
	}
	units := make([]uint16, len(out)/2)
	for i := range units {
		units[i] = binary.LittleEndian.Uint16(out[2*i:])
	}
	for _, line := range strings.Split(string(utf16.Decode(units)), "\n") {
		name, value, _ := strings.Cut(strings.TrimSuffix(line, "\r"), "=")
		if !strings.EqualFold(name, "LOCALAPPDATA") || len(value) < 3 || value[1:3] != `:\` {
			continue
		}
		// Upgrades keep the original directory so saved shortcuts keep working.
		for _, rel := range []string{`PsiLink\PsiLink.exe`, `Unspire\PsiLink.exe`, `Unspire\Unspire.exe`} {
			exe := value + `\Programs\` + rel
			path := filepath.Join(e.Prefix, "dosdevices", strings.ToLower(exe[:2]), strings.ReplaceAll(exe[3:], `\`, "/"))
			if exists(path) {
				return exe, nil
			}
		}
	}
	return "", errors.New("PsiLink was not found in this Wine profile. Open Battle.net and run setup again.")
}
