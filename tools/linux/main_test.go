package main

import (
	"encoding/binary"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"sort"
	"strings"
	"testing"
	"unicode/utf16"
)

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func fixture(t *testing.T, dir string) environment {
	env := environment{
		Prefix: filepath.Join(dir, "Battle net"),
		Wine:   filepath.Join(dir, "Wine runner/bin/wine"),
	}
	must(t, os.MkdirAll(filepath.Join(env.Prefix, "drive_c"), 0755))
	must(t, writeFile(filepath.Join(env.Prefix, "system.reg"), []byte("WINE REGISTRY Version 2\n#arch=win64\n"), 0600))
	must(t, writeFile(env.Wine, []byte("#!/bin/sh\nexit 1\n"), 0755))
	return env
}

func session(t *testing.T, proc, pid, layout string, e environment, extra string) {
	loader := filepath.Join(filepath.Dir(filepath.Dir(e.Wine)), layout, "wine-preloader")
	must(t, writeFile(loader, nil, 0755))
	p := filepath.Join(proc, pid)
	must(t, writeFile(filepath.Join(p, "comm"), []byte("Battle.net.exe\n"), 0600))
	must(t, os.Symlink(loader, filepath.Join(p, "exe")))
	must(t, os.Symlink("/", filepath.Join(p, "root")))
	must(t, writeFile(filepath.Join(p, "environ"), []byte("WINEPREFIX="+e.Prefix+"\x00"+extra), 0600))
}

func TestDiscover(t *testing.T) {
	proc := t.TempDir()
	e := fixture(t, t.TempDir())
	if _, err := discover(proc); !errors.Is(err, noSession) {
		t.Fatal(err)
	}
	for pid, layout := range map[string]string{"1": "bin", "2": "lib/wine/x86_64-unix", "3": "lib/wine/i386-unix"} {
		session(t, proc, pid, layout, e, "WINEESYNC=1\x00WINESERVERSOCKET=3\x00OTHER=secret")
	}
	got, err := discover(proc)
	must(t, err)
	e.Settings = map[string]string{"WINEESYNC": "1"}
	if !reflect.DeepEqual(got, e) {
		t.Fatal(got)
	}
	must(t, writeFile(filepath.Join(proc, "3/comm"), []byte("CrBrowserMain\n"), 0600))
	must(t, writeFile(filepath.Join(proc, "3/cmdline"), []byte("C:\\Program Files (x86)\\Battle.net\\Battle.net.exe\x00--flag\x00"), 0600))
	must(t, writeFile(filepath.Join(proc, "5/comm"), []byte("CrBrowserMain\n"), 0600))
	must(t, writeFile(filepath.Join(proc, "5/cmdline"), []byte("C:\\Other\\Launcher.exe\x00"), 0600))
	if got, err = discover(proc); err != nil || !reflect.DeepEqual(got, e) {
		t.Fatal(got, err)
	}
	session(t, proc, "4", "bin", fixture(t, t.TempDir()), "")
	if _, err := discover(proc); err == nil || !strings.Contains(err.Error(), "Multiple") {
		t.Fatal(err)
	}
}

func TestManagedRunners(t *testing.T) {
	for _, marker := range []string{"FLATPAK_ID=org.example", "STEAM_COMPAT_DATA_PATH=/games", "SteamAppId=10"} {
		proc := t.TempDir()
		session(t, proc, "1", "bin", fixture(t, t.TempDir()), marker)
		if _, err := discover(proc); !errors.Is(err, managed) {
			t.Fatal(err)
		}
	}
}

// umu-launcher runs Battle.net in a container: the process is renamed, carries
// Steam's variables, and its root is not readable from outside.
func umuSession(t *testing.T, proc string, e environment) string {
	proton := filepath.Join(filepath.Dir(e.Prefix), "GE-Proton")
	loader := filepath.Join(proton, "files/lib/wine/i386-unix/wine-preloader")
	must(t, writeFile(loader, nil, 0755))
	must(t, writeFile(filepath.Join(proton, "files/bin/wine"), nil, 0755))
	must(t, os.Symlink(".", filepath.Join(e.Prefix, "pfx")))
	environ := "WINEPREFIX=" + e.Prefix + "/pfx/\x00PROTONPATH=" + proton +
		"\x00GAMEID=umu-battlenet\x00STEAM_COMPAT_DATA_PATH=" + e.Prefix + "\x00SteamAppId=battlenet\x00WINEDLLOVERRIDES=dxgi=n\x00"
	p := filepath.Join(proc, "7")
	must(t, writeFile(filepath.Join(p, "comm"), []byte("CrBrowserMain\n"), 0600))
	must(t, writeFile(filepath.Join(p, "cmdline"), []byte("C:\\Program Files (x86)\\Battle.net\\Battle.net.exe\x00"), 0600))
	must(t, os.Symlink(loader, filepath.Join(p, "exe")))
	must(t, writeFile(filepath.Join(p, "environ"), []byte(environ), 0600))
	p = filepath.Join(proc, "8")
	must(t, writeFile(filepath.Join(p, "comm"), []byte("wineserver\n"), 0600))
	must(t, writeFile(filepath.Join(p, "environ"), []byte(environ+"WINESERVERSOCKET=3\x00WINELOADER=/wine\x00"), 0600))
	must(t, os.MkdirAll(filepath.Join(p, "ns"), 0755))
	must(t, os.MkdirAll(filepath.Join(proc, "self/ns"), 0755))
	must(t, os.Symlink("user:[2]", filepath.Join(p, "ns/user")))
	must(t, os.Symlink("user:[1]", filepath.Join(proc, "self/ns/user")))
	return proton
}

func TestUmu(t *testing.T) {
	proc := t.TempDir()
	procfs = proc
	t.Cleanup(func() { procfs = "/proc" })
	e := fixture(t, t.TempDir())
	proton := umuSession(t, proc, e)
	bin := t.TempDir()
	t.Setenv("PATH", bin)
	t.Setenv("WINEDLLOVERRIDES", "")
	want := environment{Prefix: e.Prefix, Wine: filepath.Join(proton, "files/bin/wine"), Proton: proton, GameID: "umu-battlenet"}
	got, err := discover(proc)
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Fatal(got, err)
	}

	// Battle.net owns the prefix from another container, so join it.
	cmd := got.command("app.exe", "--lan")
	if !reflect.DeepEqual(cmd.Args, []string{"nsenter", "-t", "8", "-U", "-m", "--preserve-credentials", "--", want.Wine, "app.exe", "--lan"}) {
		t.Fatal(cmd.Args)
	}
	if !reflect.DeepEqual(cmd.Env, []string{"WINEPREFIX=" + e.Prefix + "/pfx/", "PROTONPATH=" + proton, "GAMEID=umu-battlenet",
		"STEAM_COMPAT_DATA_PATH=" + e.Prefix, "SteamAppId=battlenet", "WINEDLLOVERRIDES=dxgi=n", "WINEDLLOVERRIDES=dxgi=n;winemenubuilder.exe="}) {
		t.Fatal(cmd.Env)
	}
	must(t, os.Remove(filepath.Join(proc, "8/ns/user")))
	must(t, os.Symlink("user:[1]", filepath.Join(proc, "8/ns/user")))
	if cmd = got.command("app.exe"); !reflect.DeepEqual(cmd.Args, []string{want.Wine, "app.exe"}) {
		t.Fatal(cmd.Args)
	}

	// The saved launcher starts its own session once Battle.net has closed.
	state, err := json.Marshal(got)
	must(t, err)
	home := t.TempDir()
	must(t, writeFile(filepath.Join(home, "unspire/wine.json"), state, 0600))
	must(t, os.RemoveAll(filepath.Join(proc, "8")))
	if _, err = saved(home); err == nil || !strings.Contains(err.Error(), "umu-run") {
		t.Fatal(err)
	}
	must(t, writeFile(filepath.Join(bin, "umu-run"), []byte("#!/bin/sh\n"), 0755))
	menu, err := saved(home)
	if err != nil || !reflect.DeepEqual(menu, want) {
		t.Fatal(menu, err)
	}
	cmd = menu.command("app.exe")
	if !reflect.DeepEqual(cmd.Args, []string{"umu-run", "app.exe"}) {
		t.Fatal(cmd.Args)
	}
	var values []string
	for _, kv := range cmd.Environ() {
		switch key, _, _ := strings.Cut(kv, "="); key {
		case "WINEPREFIX", "PROTONPATH", "GAMEID", "PROTON_VERB", "WINEDLLOVERRIDES":
			values = append(values, kv)
		}
	}
	sort.Strings(values)
	if !reflect.DeepEqual(values, []string{"GAMEID=umu-battlenet", "PROTONPATH=" + proton, "PROTON_VERB=runinprefix",
		"WINEDLLOVERRIDES=winemenubuilder.exe=", "WINEPREFIX=" + e.Prefix}) {
		t.Fatal(values)
	}
	must(t, os.RemoveAll(proton))
	if !slices.Contains(menu.command("app.exe").Env, "PROTONPATH=GE-Proton") {
		t.Fatal("kept a removed Proton build")
	}

	// A native Wine environment is saved without the umu fields.
	if state, err = json.Marshal(e); err != nil || strings.Contains(string(state), "Proton") {
		t.Fatal(string(state), err)
	}
}

func TestRejectMissingAnd32BitPrefixes(t *testing.T) {
	e := fixture(t, t.TempDir())
	reg := filepath.Join(e.Prefix, "system.reg")
	must(t, e.validate())
	must(t, writeFile(reg, []byte("#arch=win32\n"), 0600))
	if err := e.validate(); err == nil || !strings.Contains(err.Error(), "64-bit") {
		t.Fatal(err)
	}
	must(t, os.Remove(reg))
	if err := e.validate(); err == nil {
		t.Fatal("accepted missing prefix")
	}
}

func TestFailedSetup(t *testing.T) {
	home := t.TempDir()
	e := fixture(t, t.TempDir())
	if _, err := install(home, e); err == nil {
		t.Fatal("accepted failed installer")
	}
	files, err := os.ReadDir(filepath.Join(home, "unspire"))
	must(t, err)
	if len(files) != 0 {
		t.Fatal(files)
	}
}

func TestInstallAndRelaunch(t *testing.T) {
	e := fixture(t, t.TempDir())
	e.Settings = map[string]string{"WINEESYNC": "1"}
	home := filepath.Join(t.TempDir(), "User data")
	t.Setenv("WINEPREFIX", "/wrong")
	t.Setenv("WINEESYNC", "0")
	installer, launcher, icon = []byte("windows"), []byte("linux"), []byte("icon")
	t.Cleanup(func() { installer, launcher, icon = nil, nil, nil })
	local := "C:\\users\\안녕 world\\AppData\\Local"
	exe := local + "\\Programs\\PsiLink\\PsiLink.exe"
	profile := utf16.Encode([]rune("LocalAppData=" + local + "\r\n"))
	data := make([]byte, 2*len(profile))
	for i, unit := range profile {
		binary.LittleEndian.PutUint16(data[2*i:], unit)
	}
	must(t, writeFile(filepath.Join(e.Prefix, "profile"), data, 0600))
	must(t, writeFile(e.Wine, []byte(`#!/bin/sh
set -eu
cd "$WINEPREFIX"
test "$WINEESYNC" = 1
case "$1" in
  *.exe)
    if [ "$1" = cmd.exe ]; then
      test "$5" = "set LOCALAPPDATA"
      cat profile
    elif [ "$2" = /S ]; then
      test "$(cat "$1")" = windows
      mkdir -p "dosdevices/c:/users/안녕 world/AppData/Local/Programs/PsiLink"
      touch "dosdevices/c:/users/안녕 world/AppData/Local/Programs/PsiLink/PsiLink.exe"
    else
      printf '%s\n' "$@" >args
    fi ;;
  *) exit 1 ;;
esac
`), 0755))
	for range 2 {
		path, err := install(home, e)
		must(t, err)
		if path != exe {
			t.Fatal(path)
		}
	}
	menu, err := saved(home)
	must(t, err)
	if !reflect.DeepEqual(menu, e) {
		t.Fatal(menu)
	}
	path, err := menu.installedPath()
	must(t, err)
	must(t, menu.command(path, "--lan").Run())
	args, err := os.ReadFile(filepath.Join(e.Prefix, "args"))
	must(t, err)
	if string(args) != exe+"\n--lan\n" {
		t.Fatal(string(args))
	}
	// A previously installed launcher invokes Unspire.exe even after an in-app upgrade.
	base := filepath.Join(e.Prefix, "dosdevices/c:/users/안녕 world/AppData/Local/Programs")
	must(t, os.Rename(filepath.Join(base, "PsiLink"), filepath.Join(base, "Unspire")))
	legacy := filepath.Join(base, "Unspire", "Unspire.exe")
	current := filepath.Join(base, "Unspire", "PsiLink.exe")
	must(t, os.Link(current, legacy))
	for _, name := range []string{"PsiLink.exe", "Unspire.exe"} {
		got, err := menu.installedPath()
		must(t, err)
		if got != local+"\\Programs\\Unspire\\"+name {
			t.Fatal(got)
		}
		must(t, os.Remove(filepath.Join(base, "Unspire", name)))
	}
	for file, mode := range map[string]os.FileMode{"wine.json": 0600, "unspire": 0755} {
		info, err := os.Stat(filepath.Join(home, "unspire", file))
		must(t, err)
		if info.Mode().Perm() != mode {
			t.Fatal(info)
		}
	}
	entry := filepath.Join(home, "applications/org.unspire.Launcher.desktop")
	desktop, err := os.ReadFile(entry)
	must(t, err)
	if !strings.Contains(string(desktop), "Name=PsiLink\n") {
		t.Fatal(string(desktop))
	}
	if validator, err := exec.LookPath("desktop-file-validate"); err == nil {
		if out, err := exec.Command(validator, entry).CombinedOutput(); err != nil {
			t.Fatalf("%v: %s", err, out)
		}
	}
}

func TestShortcutEscaping(t *testing.T) {
	entry, err := desktopEntry("/home/with spaces/a%f/$USER/\"launch\"")
	must(t, err)
	if !strings.Contains(string(entry), `Exec="/home/with spaces/a%%f/\\$USER/\\"launch\\"" --lan`) {
		t.Fatal(string(entry))
	}
	if _, err := desktopEntry("/home/a\nExec=other"); err == nil {
		t.Fatal("accepted multiple lines")
	}
}

func TestWineSettings(t *testing.T) {
	e := fixture(t, t.TempDir())
	t.Setenv("WINEDLLOVERRIDES", "old=")
	for input, expected := range map[string]string{
		"":                             "winemenubuilder.exe=",
		"mscoree,mshtml=":              "mscoree,mshtml=;winemenubuilder.exe=",
		"winemenubuilder.exe=;d3d11=n": "winemenubuilder.exe=;d3d11=n",
	} {
		e.Settings = map[string]string{"WINEDLLOVERRIDES": input, "UNRELATED_KEY": "secret"}
		got := e.command("app.exe").Environ()
		var values []string
		for _, kv := range got {
			if strings.HasPrefix(kv, "WINEDLLOVERRIDES=") || kv == "UNRELATED_KEY=secret" {
				values = append(values, kv)
			}
		}
		if !reflect.DeepEqual(values, []string{"WINEDLLOVERRIDES=" + expected}) {
			t.Fatal(values)
		}
	}
}
