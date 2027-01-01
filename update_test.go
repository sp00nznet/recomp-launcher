package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func put(t *testing.T, p, body string, mod time.Time) {
	t.Helper()
	os.MkdirAll(filepath.Dir(p), 0o755)
	if err := os.WriteFile(p, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
	os.Chtimes(p, mod, mod)
}

// The flag comes from the script that will read it, through a Setup.cmd too;
// a script without one gets none.
func TestForceFlagIsTheScriptsOwn(t *testing.T) {
	dir := t.TempDir()
	for name, body := range map[string]string{
		"tools/setup.ps1": "param([switch]$Force, [switch]$Yes)",
		"tools/plain.ps1": "param([switch]$Yes)\nNew-Item -Force x",
		"setup.sh":        "case $1 in\n --yes) ;;\n --force) FORCE=1 ;;\nesac",
		"plain.sh":        "git checkout --force",
		"tools/setup.py":  "ap.add_argument(\"--force\")",
		"Setup.cmd":       "@echo off\r\n%PY% tools\\setup.py %*\r\n",
		"deaf.cmd":        "@echo off\r\n%PY% tools\\setup.py --yes\r\n",
	} {
		put(t, filepath.Join(dir, name), body, time.Now())
	}
	for argv, want := range map[string]string{
		`powershell -File tools\setup.ps1 -Yes -Game C:\x`: "-Force",
		`powershell -File tools/plain.ps1 -Yes`:            "",
		`bash setup.sh --yes`:                              "--force",
		`bash plain.sh --yes`:                              "",
		`cmd /c Setup.cmd --yes`:                           "--force",
		`cmd /c deaf.cmd --yes`:                            "",
		`make all`:                                         "",
	} {
		if got := forceFlag(dir, strings.Fields(argv)); got != want {
			t.Errorf("%s: %q, want %q", argv, got, want)
		}
	}
}

func TestRedoOnlyWhatIsStale(t *testing.T) {
	old, now := []run{{commit: "v1"}}, []run{{commit: commit}}
	for _, c := range []struct {
		name            string
		launcher, built string
		choices         int
		past            []run
		want            bool
	}{
		{"first build", "", "", 0, nil, false},
		{"first build stopped halfway", "", "", 0, now, false},
		{"stopped halfway, then a newer installer", "", "", 0, old, true},
		{"update", "x", "v1", 0, old, true},
		{"rebuild", "x", commit, 0, now, true},
		{"one more console", "x", commit, 2, now, false},
		{"update with consoles", "x", "v1", 2, old, true},
	} {
		a := &App{}
		if c.launcher != "" {
			a.launchers = []string{c.launcher}
		}
		a.st.Built, a.m.Choices = c.built, make([]choice, c.choices)
		if got := a.redo(c.past); got != c.want {
			t.Errorf("%s: %v", c.name, got)
		}
	}
}

// An App with one game to build in a new folder. Its setup copies the "game"
// over what is there, after deleting the folder, and hangs when told to.
func testBuild(t *testing.T) (a *App, dir string) {
	t.Helper()
	root := t.TempDir()
	a = &App{lines: []string{""}, stPath: filepath.Join(root, "state.json")}
	a.m.Repo, a.m.Play = "x/game-recomp", "* (recomp).*"
	a.st.Root, a.st.Game = root, t.TempDir()
	dir = a.repoDir()
	os.MkdirAll(filepath.Join(dir, ".git"), 0o755) // nothing to download
	os.MkdirAll(filepath.Join(dir, "work"), 0o755)
	put(t, filepath.Join(a.st.Game, "shipped.dat"), "shipped", time.Now().AddDate(-20, 0, 0))
	script, name := `[ "$1" = --force ] || [ ! -e build/g.exe ] || exit 0
case x in --force) ;; esac
rm -rf game; mkdir -p game build; cp -p "$GAME/shipped.dat" game/save.dat; cp -p "$GAME/shipped.dat" game/new.ini
[ ! -e hang ] || { touch hung; sleep 60; }
cat version > build/g.exe; cat version > work/functions.json; touch "Game (recomp).sh"
`, "setup.sh"
	a.m.Setup = map[string][]string{"default": {"bash", "setup.sh"}}
	if windows {
		script, name = `param([switch]$Force)
if (-not $Force -and (Test-Path build/g.exe)) { exit 0 }
if (Test-Path game) { Remove-Item -Recurse -Force game }; mkdir game, build -Force | Out-Null
copy $env:GAME/shipped.dat game/save.dat; copy $env:GAME/shipped.dat game/new.ini
if (Test-Path hang) { 'x' > hung; sleep 60 }
copy version build/g.exe; copy version work/functions.json; (gi build/g.exe).LastWriteTime = Get-Date; (gi work/functions.json).LastWriteTime = Get-Date
'x' > 'Game (recomp).cmd'
`, "setup.ps1"
		a.m.Setup["default"] = []string{"powershell", "-NoProfile", "-ExecutionPolicy", "Bypass", "-File", "setup.ps1"}
	}
	t.Setenv("GAME", a.st.Game)
	put(t, filepath.Join(dir, name), script, time.Now())
	was := commit
	t.Cleanup(func() { commit = was })
	return a, dir
}

func (a *App) busy() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.running
}

// runVersion builds v as the button does, and leaves time for the clock: what
// comes after it is written after the run.
func runVersion(t *testing.T, a *App, v string) {
	t.Helper()
	commit = v
	put(t, filepath.Join(a.repoDir(), "version"), v, time.Now())
	a.build()
	for a.busy() {
		time.Sleep(20 * time.Millisecond)
	}
	for _, fn := range a.later {
		fn()
	}
	a.later = nil
	time.Sleep(3 * time.Second)
	if a.scr != scDone {
		t.Fatalf("%s: %s %q", v, a.reason, a.lines)
	}
}

func want(t *testing.T, dir string, files map[string]string) {
	t.Helper()
	for f, want := range files {
		if b, _ := os.ReadFile(filepath.Join(dir, f)); string(b) != want {
			t.Errorf("%s: %q, want %q", f, b, want)
		}
	}
}

// Whole updates, one after another: every step runs again, and what the player
// wrote or brought in survives all of them, touched in between or not.
func TestUpdatesKeepThePlayersFiles(t *testing.T) {
	a, dir := testBuild(t)
	runVersion(t, a, "v1")
	now, old := time.Now(), time.Now().AddDate(-25, 0, 0).Truncate(time.Second)
	put(t, filepath.Join(dir, "game", "save.dat"), "level 9", now)
	put(t, filepath.Join(dir, "game", "save2.dat"), "level 3", now)
	put(t, filepath.Join(dir, "game", "city.sc2"), "a city of 2001", old)
	put(t, filepath.Join(dir, "build", "g.exe"), "compiled by hand", now)
	time.Sleep(3 * time.Second)
	for _, v := range []string{"v2", "v3", "v4"} {
		runVersion(t, a, v)
		want(t, dir, map[string]string{"build/g.exe": v, "work/functions.json": v, "game/new.ini": "shipped",
			"game/save.dat": "level 9", "game/save2.dat": "level 3", "game/city.sc2": "a city of 2001"})
		if t.Failed() {
			t.Fatalf("after %s", v)
		}
	}
	if st, err := os.Stat(filepath.Join(dir, "game", "city.sc2")); err != nil || !st.ModTime().Equal(old) {
		t.Errorf("the city's date is now %v", st.ModTime())
	}
	aside, _ := os.ReadDir(filepath.Join(a.st.Root, "kept"))
	if len(aside) != 1 { // v2's: the program compiled by hand
		t.Fatalf("aside: %v", aside)
	}
	want(t, filepath.Join(a.st.Root, "kept", aside[0].Name()), map[string]string{"maybe/build/g.exe": "compiled by hand"})

	// the copy inside the build can't be its own source
	a.st.Game = filepath.Join(dir, "game")
	commit = "v5"
	a.build()
	for a.busy() {
		time.Sleep(20 * time.Millisecond)
	}
	if !strings.Contains(a.reason, "it came from") {
		t.Errorf("reason %q", a.reason)
	}
}

// The installer is killed in the middle of an update, and the next one puts
// the files back, unless the player has played on meanwhile.
func TestStoppedDeadPutsTheFilesBackNextTime(t *testing.T) {
	a, dir := testBuild(t)
	runVersion(t, a, "v1")
	put(t, filepath.Join(dir, "game", "save.dat"), "level 9", time.Now())
	put(t, filepath.Join(dir, "game", "save2.dat"), "level 3", time.Now())
	time.Sleep(3 * time.Second)

	// what runBuild does up to there, without its end
	start := time.Now()
	k := keeping{a.st.Root, dir}
	past := pastRuns(filepath.Join(a.st.Root, "logs"), "game-recomp")
	mine, maybe := playersFiles(dir, times{past: append(past, run{from: start, to: start})}, nil)
	keep, err := k.setAside(mine, maybe)
	if err != nil || len(mine) != 2 || len(maybe) != 0 {
		t.Fatal(mine, maybe, err)
	}
	os.WriteFile(filepath.Join(a.st.Root, "logs", "game-recomp-"+start.Format(logTime)+".log"),
		[]byte("recomp installer: x/game-recomp at v2, a/b\n"+redoing+"\n"), 0o644)
	put(t, filepath.Join(dir, "game", "save.dat"), "shipped", time.Now())
	os.Remove(filepath.Join(dir, "game", "save2.dat"))
	os.MkdirAll(filepath.Join(a.st.Root, "kept", "game-recomp-20200101-000000.part", "mine"), 0o755) // cut short too: not for use
	if got := k.unfinished(); len(got) != 1 || got[0] != keep {
		t.Fatal(got)
	}
	time.Sleep(1100 * time.Millisecond)
	runVersion(t, a, "v2")
	want(t, dir, map[string]string{"build/g.exe": "v2", "game/save.dat": "level 9", "game/save2.dat": "level 3"})
	if got := k.unfinished(); len(got) != 0 {
		t.Error("left", got)
	}

	// played on: the newer one stays, the older one is not thrown away
	keep = k.folder(time.Now().Format(logTime))
	put(t, filepath.Join(keep, "mine", "game", "save.dat"), "level 2", time.Now())
	aside, err := k.putBack(keep, func(os.FileInfo) bool { return true })
	if err != nil {
		t.Fatal(err)
	}
	want(t, dir, map[string]string{"game/save.dat": "level 9"})
	want(t, aside, map[string]string{"mine/game/save.dat": "level 2"})
}

// Stop, and closing the window, which does the same and waits for its end.
func TestStoppedUpdateKeepsTheFiles(t *testing.T) {
	a, dir := testBuild(t)
	runVersion(t, a, "v1")
	put(t, filepath.Join(dir, "game", "save.dat"), "level 9", time.Now())
	put(t, filepath.Join(dir, "hang"), "", time.Now())
	time.Sleep(3 * time.Second)
	commit = "v2"
	a.build()
	for i := 0; !fileExists(filepath.Join(dir, "hung")); i++ {
		if i > 1000 {
			t.Fatalf("no start: %q", a.lines)
		}
		time.Sleep(20 * time.Millisecond)
	}
	a.cancel()
	for a.busy() {
		time.Sleep(20 * time.Millisecond)
	}
	want(t, dir, map[string]string{"game/save.dat": "level 9"})
	past := pastRuns(filepath.Join(a.st.Root, "logs"), "game-recomp")
	if a.launchers = nil; !a.redo(past) {
		t.Error("the next build would skip what the stopped one left half done")
	}
}

// In a git checkout the source is git's: the setup may pull, and the old
// files must not come back over the new.
func TestACheckoutsSourceIsNotThePlayers(t *testing.T) {
	dir := t.TempDir()
	put(t, filepath.Join(dir, "tools", "setup.ps1"), "", time.Now())
	for _, args := range []string{"init -q", "add ."} {
		if out, err := exec.Command("git", append([]string{"-C", dir}, strings.Fields(args)...)...).CombinedOutput(); err != nil {
			t.Skipf("%v: %s", err, out)
		}
	}
	put(t, filepath.Join(dir, "save.dat"), "", time.Now())
	run1 := run{from: time.Now().Add(-2 * time.Hour), to: time.Now().Add(-time.Hour)}
	mine, maybe := playersFiles(dir, times{past: []run{run1}}, nil)
	if len(mine) != 1 || mine[0] != "save.dat" || len(maybe) != 0 {
		t.Error(mine, maybe)
	}
}

func TestWhoseFile(t *testing.T) {
	day := func(d float64) time.Time { return time.Unix(1e9, 0).Add(time.Duration(d * 24 * float64(time.Hour))) }
	// runs on day 10 and day 20, and one by hand that ended on day 15
	w := times{past: []run{{from: day(10), to: day(10.1)}, {from: day(20), to: day(20.1)}}, hand: day(15)}
	moved := times{past: []run{{from: day(10), to: day(10.1), moved: true}}}
	for _, c := range []struct {
		name             string
		w                times
		written, arrived float64
		want             owner
	}{
		{"made by the setup", w, 10.05, 10.05, setups},
		{"the game's, copied with its date", w, 1, 10.05, setups},
		{"made by one run, written by the next", w, 20.05, 10.05, setups},
		{"saved over the game's", w, 17, 10.05, players},
		{"a new save", w, 17, 17, players},
		{"an old file copied in", w, 1, 17, players},
		{"saved elsewhere during a run, copied in", w, 20.05, 25, players},
		{"by the run by hand, or a save before it", w, 14, 14, unsure},
		{"the run by hand over the last one's", w, 15, 10.05, unsure},
		{"the whole folder copied: a save", moved, 12, 30, players},
		{"the whole folder copied: the setup's", moved, 10.05, 30, unsure},
	} {
		if got := c.w.owner(day(c.written), day(c.arrived)); got != c.want {
			t.Errorf("%s: %v, want %v", c.name, got, c.want)
		}
	}
}
