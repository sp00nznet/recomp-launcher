package main

import (
	"context"
	"os"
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

// A whole update: the finished step runs again, the save and the settings the
// game's files would overwrite or delete survive, and nothing else comes back.
func TestUpdateRebuildsAndKeepsThePlayersFiles(t *testing.T) {
	root := t.TempDir()
	a := &App{lines: []string{""}}
	a.m.Repo, a.m.Play = "x/game-recomp", "* (recomp).*"
	a.st.Root, a.st.Game, a.st.Built = root, t.TempDir(), "v1"
	dir := a.repoDir()
	os.MkdirAll(filepath.Join(dir, ".git"), 0o755) // nothing to download
	day := time.Now().Add(-24 * time.Hour).Truncate(time.Second)
	script, name, launcher := `[ "$1" = --force ] || [ ! -e build/g.exe ] || exit 0
case x in --force) ;; esac
rm -rf game; mkdir -p game build; echo new > build/g.exe; echo shipped > game/save.dat; echo shipped > game/new.ini
echo new > work/functions.json
`, "setup.sh", "Game (recomp).sh"
	a.m.Setup = map[string][]string{"default": {"bash", "setup.sh"}}
	if windows {
		script, name, launcher = `param([switch]$Force)
if (-not $Force -and (Test-Path build/g.exe)) { exit 0 }
Remove-Item -Recurse -Force game; mkdir game, build -Force | Out-Null
'new' > build/g.exe; 'shipped' > game/save.dat; 'shipped' > game/new.ini; 'new' > work/functions.json
`, "setup.ps1", "Game (recomp).cmd"
		a.m.Setup["default"] = []string{"powershell", "-NoProfile", "-ExecutionPolicy", "Bypass", "-File", "setup.ps1"}
	}
	logs := filepath.Join(root, "logs")
	put(t, filepath.Join(logs, "game-recomp-"+day.Format(logTime)+".log"), "recomp installer: x/game-recomp at v1, a/b\n", day.Add(time.Hour))
	put(t, filepath.Join(dir, name), script, day)
	put(t, filepath.Join(dir, launcher), "", day.Add(time.Hour))
	put(t, filepath.Join(dir, "work", "functions.json"), "old", day.Add(30*time.Minute))
	played := day.Add(3 * time.Hour)
	put(t, filepath.Join(dir, "game", "save.dat"), "level 9", played)
	put(t, filepath.Join(dir, "game", "save2.dat"), "level 3", played)
	put(t, filepath.Join(dir, "build", "g.exe"), "compiled by hand", played)
	a.findLaunchers()

	past := pastRuns(logs, "game-recomp")
	if len(past) != 1 || past[0].commit != "v1" {
		t.Fatalf("past runs %+v", past)
	}
	j := job{ctx: context.Background(), root: root, dir: dir, game: a.st.Game, argv: a.setupCommand(),
		redo: a.redo(past), past: past, left: day.Add(time.Hour), start: time.Now()}
	if code := a.runBuild(j, nil); code != 0 {
		t.Fatalf("exit %d (%s): %q", code, a.reason, a.lines)
	}
	for f, want := range map[string]string{"build/g.exe": "new", "work/functions.json": "new", "game/new.ini": "shipped",
		"game/save.dat": "level 9", "game/save2.dat": "level 3"} {
		b, _ := os.ReadFile(filepath.Join(dir, f))
		if got := strings.TrimSpace(strings.NewReplacer("\x00", "", "\xff\xfe", "").Replace(string(b))); got != want {
			t.Errorf("%s: %q, want %q", f, got, want)
		}
	}
	if st, err := os.Stat(filepath.Join(dir, "game", "save.dat")); err != nil || !st.ModTime().Equal(played) {
		t.Errorf("the save's date is now %v", st.ModTime())
	}
	if isDir(filepath.Join(root, "kept")) {
		t.Error("the copies were left behind")
	}

	// the copy inside the build can't be its own source
	j.game = filepath.Join(dir, "game")
	j.argv = a.setupCommand()
	if code := a.runBuild(j, nil); code != -1 || !strings.Contains(a.reason, "it came from") {
		t.Errorf("exit %d (%s)", code, a.reason)
	}
}
