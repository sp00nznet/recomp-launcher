// Recomp installer: one game's. Here's my game, press Build, here's my recomp.
//
// Each game repo builds this with its own game/launcher.json (CI:
// .github/workflows/installer.yml). It fetches the repo and its toolkit,
// runs the repo's own setup script on a pseudo terminal (package term), turns
// the script's "[n/N] step" lines into a progress bar and the launchers it
// leaves into Play buttons. Nothing from any game is bundled or downloaded:
// the build is made from the player's copy.
package main

import (
	"bytes"
	"context"
	"embed"
	"encoding/base64"
	"encoding/json"
	"flag"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/hajimehoshi/ebiten/v2"
	"github.com/hajimehoshi/ebiten/v2/inpututil"
	"github.com/hajimehoshi/ebiten/v2/text/v2"
	"github.com/hajimehoshi/ebiten/v2/vector"
	"golang.org/x/image/font/gofont/gobold"
	"golang.org/x/image/font/gofont/gomono"
	"golang.org/x/image/font/gofont/goregular"

	"github.com/sp00nznet/recomp-launcher/term"
)

// LW, LH: the window, in device-independent pixels.
const LW, LH = 900, 580

//go:embed game
var gameFS embed.FS

// commit is the game repo's commit this installer fetches (-ldflags "-X main.commit=<sha>").
var commit = "main"

// version is the game release this installer is (its tag, v0.1.0-alpha.3),
// or the short commit for a build off a branch (-ldflags "-X main.version=...").
var version = "dev"

var windows = runtime.GOOS == "windows"

var (
	bg     = rgb(0x10131a)
	panel  = rgb(0x1a1f2b)
	edge   = rgb(0x2a3142)
	ink    = rgb(0xe8eaf0)
	dim    = rgb(0x9aa3b5)
	good   = rgb(0x4cc38a)
	warn   = rgb(0xe5b450)
	bad    = rgb(0xff6b6b)
	stepRe = regexp.MustCompile(`^\[(\d+)/(\d+)\]\s*(.+)$`)
)

func rgb(v uint32) color.RGBA { return color.RGBA{uint8(v >> 16), uint8(v >> 8), uint8(v), 255} }

type screen int

const (
	scStart screen = iota
	scWork
	scDone
	scFail
	scChoose // pick-your-own (manifest choices): what to build
	scPick   // the all-games launcher: which game
)

// state is what the player chose and built, kept in the OS's config folder.
type state struct {
	Root   string   `json:"root"`   // the game's repo and its toolkit go in here
	Game   string   `json:"game"`   // the game's folder
	Built  string   `json:"built"`  // the commit last built
	Picked []string `json:"picked"` // the choices ticked, when the manifest has them
}

type hit struct {
	r  image.Rectangle
	fn func()
}

type App struct {
	m       manifest
	st      state
	stPath  string
	accent  color.RGBA
	scr     screen
	found   string // where the game was found, for the start screen
	msg     string // a line under the buttons
	details bool

	k     float64 // device pixels per logical pixel
	faces map[[2]int]*text.GoTextFace
	srcs  [3]*text.GoTextFaceSource

	frame          int
	hits, nextHits []hit
	hover          bool
	clip           image.Rectangle // while drawing a scrolled list: the part of it that shows

	mu        sync.Mutex // the job goroutine writes these
	lines     []string   // the log; the last is the line being written
	step      int
	steps     int
	stepText  string
	start     time.Time
	proc      *term.Proc         // the setup, once it is running
	stop      context.CancelFunc // stops the build's downloads
	running   bool               // a build's goroutine hasn't finished, cancelled or not
	cancelled bool
	redoing   bool // the build redoes finished steps (update.go)
	reason    string
	logPath   string
	newTag    string // a newer release than version, and its page
	newURL    string
	later     []func()
	launchers []string

	shots    string // --shots: render each screen to a PNG there and quit
	shotN    int
	quitting bool
	closing  bool // the window was closed during a build, which is being stopped

	games   []entry // the all-games launcher's list; nil in a game's own installer
	isBuilt []bool
	plat    string  // the platform tab picked; "" is every game
	scroll  float64 // how far down the list of games is scrolled
	picking int     // counts the games picked: only the last one's launcher.json is loaded
}

// job is what a build needs, taken when it starts: the player may pick
// another folder or game while a cancelled one is still winding down.
type job struct {
	ctx   context.Context
	root  string // the sources go in here
	dir   string // the game's repo, where the setup runs
	game  string // the player's copy
	srcs  []source
	argv  []string  // the setup command, filled in
	redo  bool      // finished steps have to be done again
	past  []run     // the setup's earlier runs here
	hand  time.Time // when a run by hand, with no log, wrote its launchers
	start time.Time
}

func main() {
	shots := flag.String("shots", "", "render each screen into this folder as a PNG, then quit")
	now := flag.Bool("build", false, "start building at once (the game found or chosen before)")
	allFlag := flag.Bool("all", all == "true", "the all-games launcher: open on the list of games")
	flag.Parse()
	defer guard()
	note("start %s %s (%s)", os.Args[0], version, commit)
	a, err := newApp(*allFlag)
	if err != nil {
		fatal(err)
	}
	a.shots = *shots
	if *now {
		a.build()
	}
	if strings.HasPrefix(version, "v") && a.shots == "" && a.games == nil { // a branch build is newer than any release
		go func() {
			defer guard()
			tag, url := latest(a.m.Repo, version)
			a.mu.Lock()
			a.newTag, a.newURL = tag, url
			a.mu.Unlock()
		}()
	}
	if a.games == nil { // the all-games launcher's is the list's (toPicker)
		ebiten.SetWindowTitle(a.m.Title + " — recomp installer " + version)
	}
	ebiten.SetWindowSize(LW, LH)
	ebiten.SetWindowClosingHandled(true)
	ebiten.SetTPS(30)
	if err := ebiten.RunGame(a); err != nil && err != ebiten.Termination {
		fatal(err)
	}
}

func newApp(allGames bool) (*App, error) {
	a := &App{lines: []string{""}, faces: map[[2]int]*text.GoTextFace{}, accent: rgb(0xd0342c)}
	var err error
	for i, ttf := range [][]byte{goregular.TTF, gobold.TTF, gomono.TTF} {
		if a.srcs[i], err = text.NewGoTextFaceSource(bytes.NewReader(ttf)); err != nil {
			return nil, err
		}
	}
	os.Setenv("RECOMP_LAUNCHER", "1") // the scripts' "Press Enter to close" waits for no one here
	if runtime.GOOS == "darwin" {     // an app opened from Finder has no shell's PATH: Homebrew isn't on it
		os.Setenv("PATH", "/opt/homebrew/bin:/usr/local/bin:"+os.Getenv("PATH"))
	}
	if allGames {
		if a.games, err = loadCatalog(); err != nil {
			return nil, fmt.Errorf("catalog.json: %w", err)
		}
		a.isBuilt = make([]bool, len(a.games))
		a.toPicker()
		return a, nil
	}
	b, err := gameFS.ReadFile("game/launcher.json")
	if err != nil {
		return nil, err
	}
	m, err := loadManifest(b)
	if err != nil {
		return nil, fmt.Errorf("launcher.json: %w", err)
	}
	a.load(m)
	return a, nil
}

// load makes the installer m's: its colour, where it was built, the game's folder.
func (a *App) load(m manifest) {
	a.m, a.scr, a.st = m, scStart, state{}
	if v, err := strconv.ParseUint(strings.TrimPrefix(m.Accent, "#"), 16, 32); err == nil {
		a.accent = rgb(uint32(v))
	}
	d, err := os.UserConfigDir()
	if err != nil {
		d = home()
	}
	a.stPath = filepath.Join(d, "recomp-launcher", m.name()+".json")
	a.st.Root = filepath.Join(home(), "recomp")
	if b, err := os.ReadFile(a.stPath); err == nil {
		json.Unmarshal(b, &a.st)
	}
	switch {
	case m.isGame(a.st.Game):
		a.found = "The folder you chose before"
	case m.isGame(filepath.Join(a.repoDir(), "game")):
		a.st.Game, a.found = linked(filepath.Join(a.repoDir(), "game")), "Already in the build folder"
	default:
		a.st.Game, a.found = m.findGame()
	}
	a.findLaunchers()
	if len(a.launchers) > 0 {
		a.scr = scDone
	}
	if k := (keeping{a.st.Root, a.repoDir()}).unfinished(); len(k) > 0 {
		a.msg = "An update was stopped halfway. Build again to get your saves back (they are in the kept folder)."
	}
}

func (a *App) repoDir() string { return filepath.Join(a.st.Root, a.m.name()) }

func (a *App) save() {
	os.MkdirAll(filepath.Dir(a.stPath), 0o755)
	b, _ := json.MarshalIndent(a.st, "", "  ")
	os.WriteFile(a.stPath, b, 0o644)
}

// findLaunchers: what the setup left in the repo's root to play with.
func (a *App) findLaunchers() {
	a.launchers = nil
	exts := map[string]bool{".sh": true, ".command": true}
	if windows {
		exts = map[string]bool{".cmd": true, ".lnk": true, ".bat": true}
	}
	for _, p := range glob(a.repoDir(), a.m.Play) {
		if exts[strings.ToLower(filepath.Ext(p))] {
			a.launchers = append(a.launchers, p)
		}
	}
	sort.Strings(a.launchers)
}

// ------------------------------------------------------------------ the build

func (a *App) build() {
	if !a.m.isGame(a.st.Game) {
		return
	}
	a.mu.Lock()
	running := a.running
	a.mu.Unlock()
	if running { // cancelled, and its setup not stopped yet: two in one folder would trip over each other
		a.msg = "The last build is still stopping. Try again in a moment."
		return
	}
	if ownCopy(a.repoDir(), a.st.Game) { // a link there leads to the player's own folder
		a.st.Game = linked(a.st.Game)
	}
	a.save()
	ctx, stop := context.WithCancel(context.Background())
	j := job{ctx: ctx, root: a.st.Root, dir: a.repoDir(), game: a.st.Game, argv: a.setupCommand(),
		srcs: append([]source{{a.m.Repo, commit, a.m.name()}}, a.m.Sources...)}
	a.findLaunchers()
	logs := filepath.Join(a.st.Root, "logs")
	j.past = pastRuns(logs, a.m.name())
	j.redo = a.redo(j.past)
	for _, p := range a.launchers {
		if st, err := os.Stat(p); err == nil && !(times{past: j.past}).inRun(st.ModTime()) && st.ModTime().After(j.hand) {
			j.hand = st.ModTime().Add(time.Minute)
		}
	}
	a.mu.Lock()
	a.redoing = j.redo
	a.scr, a.msg, a.details = scWork, "", false
	a.lines, a.step, a.steps, a.stepText, a.reason = []string{""}, 0, 0, "Getting the recomp's source", ""
	a.start = time.Now()
	j.start = a.start
	a.running, a.cancelled, a.stop = true, false, stop
	a.mu.Unlock()

	os.MkdirAll(logs, 0o755)
	a.logPath = filepath.Join(logs, a.m.name()+"-"+a.start.Format(logTime)+".log")
	logf, err := os.Create(a.logPath)
	if err != nil {
		a.logPath = "" // no "Open the log" for one that isn't there
	} else {
		fmt.Fprintf(logf, "recomp installer: %s at %s, %s/%s\ngame: %s\nbuilding in: %s\n",
			a.m.Repo, commit, runtime.GOOS, runtime.GOARCH, a.st.Game, j.dir)
	}
	go func() {
		defer guard()
		a.finish(a.runBuild(j, logf), logf)
	}()
}

// setupCommand: the setup for this OS, with the game's folder and the choices in it.
func (a *App) setupCommand() []string {
	argv := append([]string(nil), perOS(a.m.Setup)...)
	for i := range argv {
		argv[i] = strings.ReplaceAll(argv[i], "{game}", a.st.Game)
		argv[i] = strings.ReplaceAll(argv[i], "{choices}", strings.Join(a.m.picked(a.st.Picked), ","))
	}
	return argv
}

func (a *App) runBuild(j job, logf *os.File) (code int) {
	if len(j.argv) == 0 { // said before the downloads, not after them
		a.setReason("This installer has no setup command for " + runtime.GOOS + ".")
		return -1
	}
	defer heartbeat(logf)()
	k := keeping{j.root, j.dir}
	w := times{past: append(append([]run(nil), j.past...), run{from: j.start, to: time.Now()}), hand: j.hand}
	for _, keep := range k.unfinished() {
		a.out("Putting back what a build that was stopped had set aside\n", logf)
		if !a.putBack(k, keep, func(st fs.FileInfo) bool { return w.owner(st.ModTime(), arrived(st)) == players }, logf) {
			return -1
		}
	}
	for _, s := range j.srcs {
		a.out(fmt.Sprintf("Downloading %s (%s)\n", s.Repo, s.Ref), logf)
		if err := fetch(j.ctx, s.Repo, s.Ref, filepath.Join(j.root, s.Dir)); err != nil {
			if j.ctx.Err() != nil { // cancelled
				return -2
			}
			a.out(err.Error()+"\n", logf)
			a.setReason("Could not download " + s.Repo + ". Check the internet connection and try again.")
			return -1
		}
	}
	if f := forceFlag(j.dir, j.argv); j.redo && f != "" {
		if ownCopy(j.dir, j.game) {
			a.setReason("An update copies the game again, and " + j.game + " is the copy it replaces. Go back and choose the folder or disc it came from.")
			return -1
		}
		w.past[len(w.past)-1].to = time.Now() // what was just downloaded isn't the player's
		mine, maybe := playersFiles(j.dir, w, k.known())
		keep, err := k.setAside(mine, maybe)
		if err != nil {
			a.out(err.Error()+"\n", logf)
			a.setReason("Could not set your saves and settings aside before the update: " + err.Error())
			return -1
		}
		a.out(fmt.Sprintf("\n"+redoing+"; %d files written since the last build are kept\n", len(mine)), logf)
		defer func() {
			if !a.putBack(k, keep, nil, logf) {
				code = -1
			}
		}()
		j.argv = append(j.argv, f)
	}
	a.out("\n> "+strings.Join(j.argv, " ")+"\n", logf)
	p, err := term.Start(j.dir, j.argv[0], j.argv[1:]...)
	if err != nil {
		a.out(err.Error()+"\n", logf)
		a.setReason("Could not start the setup: " + err.Error())
		return -1
	}
	a.mu.Lock()
	a.proc = p
	cancelled := a.cancelled
	a.mu.Unlock()
	if cancelled { // while it was starting: cancel had no process to stop yet
		p.Kill()
	}
	var c term.Cleaner
	buf := make([]byte, 4096)
	for {
		n, err := p.Read(buf)
		if n > 0 {
			a.out(c.Clean(buf[:n]), logf)
		}
		if err != nil {
			break
		}
	}
	a.out(c.Flush(), logf)
	return p.Wait()
}

func (a *App) putBack(k keeping, keep string, played func(fs.FileInfo) bool, logf *os.File) bool {
	aside, err := k.putBack(keep, played)
	if err != nil {
		a.out("Could not put your files back: "+err.Error()+"\n", logf)
		a.setReason("Your saves and settings could not be put back: " + err.Error())
		return false
	}
	if aside != "" {
		a.out("Files that may be yours, older than or unlike the ones there now, are in "+aside+"\n", logf)
		a.ui(func() { a.msg = "Some older files were not put back: they are in the kept folder, beside the build." })
	}
	return true
}

// heartbeat keeps the log's date at now while a step is silent: when the
// installer is killed, that is how the next one knows until when it ran.
func heartbeat(logf *os.File) (stop func()) {
	done := make(chan struct{})
	if logf != nil {
		go func() {
			for t := time.NewTicker(10 * time.Second); ; {
				select {
				case <-done:
					t.Stop()
					return
				case now := <-t.C:
					os.Chtimes(logf.Name(), now, now)
				}
			}
		}()
	}
	return func() { close(done) }
}

// out adds output to the log: \n ends a line (a "[n/N] step" one moves the
// bar), a lone \r redraws one.
func (a *App) out(s string, logf *os.File) {
	if logf != nil {
		logf.WriteString(strings.ReplaceAll(s, "\r", "\n"))
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	last := len(a.lines) - 1
	for _, r := range s {
		switch r {
		case '\n':
			if m := stepRe.FindStringSubmatch(strings.TrimSpace(a.lines[last])); m != nil {
				a.step, _ = strconv.Atoi(m[1])
				a.steps, _ = strconv.Atoi(m[2])
				a.stepText = m[3]
			}
			a.lines = append(a.lines, "")
			last++
		case '\r':
			a.lines[last] = ""
		case '\t':
			a.lines[last] += "    "
		default:
			a.lines[last] += string(r)
		}
	}
	if len(a.lines) > 5000 {
		a.lines = a.lines[len(a.lines)-5000:]
	}
}

func (a *App) setReason(s string) {
	a.mu.Lock()
	a.reason = s
	a.mu.Unlock()
}

// ui runs fn on the UI's thread at the next update: how a goroutine changes the screen.
func (a *App) ui(fn func()) {
	a.mu.Lock()
	a.later = append(a.later, fn)
	a.mu.Unlock()
}

// finish: the launchers it left and a zero exit code are success; otherwise
// the scripts' own "Setup stopped: <why>" is the reason shown.
func (a *App) finish(code int, logf *os.File) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.proc, a.running = nil, false
	a.stop() // its context's, once it's done with
	if a.cancelled {
		code, a.reason = -2, "stopped by the player"
	}
	a.later = append(a.later, func() {
		a.findLaunchers()
		if code == 0 && len(a.launchers) > 0 {
			a.st.Built = commit
			a.save()
			a.scr = scDone
		} else if code != -2 {
			a.scr = scFail
		}
	})
	if a.reason == "" {
		for i := len(a.lines) - 1; i >= 0; i-- {
			if _, why, ok := strings.Cut(a.lines[i], "Setup stopped:"); ok {
				a.reason = strings.TrimSpace(why)
				break
			}
		}
	}
	if a.reason == "" && code != 0 {
		a.reason = fmt.Sprintf("The setup ended with exit code %d.", code)
	}
	if r, n := utf8.DecodeRuneInString(a.reason); n > 0 { // a rune, not a byte: "échec" isn't cut in two
		a.reason = string(unicode.ToUpper(r)) + a.reason[n:]
	}
	if logf != nil {
		fmt.Fprintf(logf, "\n== exit code %d after %s\n", code, time.Since(a.start).Truncate(time.Second))
		note("setup exit %d: %s (its output: %s)", code, a.reason, logf.Name())
		logf.Close()
	} else {
		note("setup exit %d: %s", code, a.reason)
	}
}

func (a *App) cancel() {
	a.mu.Lock()
	p, stop := a.proc, a.stop
	a.cancelled = true
	a.scr, a.msg = scStart, "Stopped. Build again to carry on: finished steps are kept."
	if a.redoing {
		a.msg = "Stopped. The update starts over when you build again."
	}
	a.mu.Unlock()
	if stop != nil {
		stop() // a download under way
	}
	if p != nil {
		go p.Kill() // taskkill, where there's no job, takes a moment: not on the UI's thread
	}
}

// ------------------------------------------------------------------ actions

func (a *App) chooseGame() {
	a.pickFolder("The folder "+a.m.Game.Name+" is installed in", func(p string) {
		if !a.m.isGame(p) {
			a.msg = "That folder has no " + a.m.filesText() + ". Pick the one the game is installed in."
			return
		}
		a.st.Game, a.found, a.msg = p, "Chosen by you", ""
	})
}

func (a *App) chooseRoot() {
	a.pickFolder("Where to build it", func(p string) { a.st.Root = p; a.findLaunchers() })
}

// pickFolder asks the OS for a folder, then runs then(path) on the UI's thread.
func (a *App) pickFolder(title string, then func(string)) {
	var cmd *exec.Cmd
	switch runtime.GOOS {
	case "windows":
		// owned by a topmost form, so it opens in front of the installer, not behind it;
		// the path in base64, as PowerShell writes to a pipe in the OEM code page (C:\Jogos\Coleção)
		cmd = term.Command("powershell", "-NoProfile", "-STA", "-Command",
			"Add-Type -AssemblyName System.Windows.Forms; $d = New-Object System.Windows.Forms.FolderBrowserDialog; "+
				"$d.Description = $env:PICK_TITLE; $top = New-Object System.Windows.Forms.Form -Property @{TopMost = $true}; "+
				"if ($d.ShowDialog($top) -eq 'OK') { [Convert]::ToBase64String([Text.Encoding]::UTF8.GetBytes($d.SelectedPath)) }")
		cmd.Env = append(os.Environ(), "PICK_TITLE="+title)
	case "darwin": // the prompt as an argument, so a " in the game's name can't break the script
		cmd = exec.Command("osascript", "-e", "on run argv", "-e",
			"POSIX path of (choose folder with prompt (item 1 of argv))", "-e", "end run", title)
	default:
		if _, err := exec.LookPath("zenity"); err == nil {
			cmd = exec.Command("zenity", "--file-selection", "--directory", "--title="+title)
		} else if _, err := exec.LookPath("kdialog"); err == nil {
			cmd = exec.Command("kdialog", "--getexistingdirectory", home(), "--title", title)
		} else {
			a.msg = "No folder picker here: install zenity or kdialog."
			return
		}
	}
	go func() {
		defer guard()
		out, err := cmd.Output()
		p := strings.TrimSpace(string(out))
		if windows {
			b, _ := base64.StdEncoding.DecodeString(p)
			p = string(b)
		}
		if err == nil && p != "" {
			p = filepath.Clean(p) // without a trailing slash, but a drive's root keeps its: E:\, not E:
			a.ui(func() { then(p) })
		}
	}()
}

func (a *App) play(p string) {
	if windows { // a .cmd or .lnk, the way a double-click opens it
		go func() {
			defer guard()
			if err := shellOpen(p, filepath.Dir(p)); err != nil {
				a.ui(func() { a.msg = "Could not start it: " + err.Error() })
			}
		}()
		return
	}
	cmd := exec.Command("/bin/sh", p)
	cmd.Dir = filepath.Dir(p)
	if err := cmd.Start(); err != nil {
		a.msg = "Could not start it: " + err.Error()
		return
	}
	go cmd.Wait()
}

// desktop puts a shortcut to each launcher on the desktop (Windows) or in the
// applications menu and on the desktop (Linux).
func (a *App) desktop() {
	if windows {
		cmd := term.Command("powershell", "-NoProfile", "-Command",
			"$d = [Environment]::GetFolderPath('Desktop'); foreach ($t in $env:TARGETS -split '[|]') { "+
				"$s = (New-Object -ComObject WScript.Shell).CreateShortcut((Join-Path $d ([IO.Path]::GetFileNameWithoutExtension($t) + '.lnk'))); "+
				"$s.TargetPath = $t; $s.WorkingDirectory = Split-Path $t; $s.Save() }")
		cmd.Env = append(os.Environ(), "TARGETS="+strings.Join(a.launchers, "|"))
		if err := cmd.Run(); err != nil {
			a.msg = "Could not make the shortcuts: " + err.Error()
			return
		}
		a.msg = "The shortcuts are on your desktop."
		return
	}
	dirs := []string{filepath.Join(home(), ".local", "share", "applications")}
	if out, err := exec.Command("xdg-user-dir", "DESKTOP").Output(); err == nil && isDir(strings.TrimSpace(string(out))) {
		dirs = append(dirs, strings.TrimSpace(string(out)))
	}
	for _, p := range a.launchers {
		name := strings.TrimSuffix(filepath.Base(p), filepath.Ext(p))
		entry := fmt.Sprintf("[Desktop Entry]\nType=Application\nName=%s\nExec=%s\nPath=%s\nTerminal=false\n",
			name, desktopExec(p), filepath.Dir(p))
		for _, d := range dirs {
			os.MkdirAll(d, 0o755)
			if err := os.WriteFile(filepath.Join(d, a.m.name()+"-"+slug(name)+".desktop"), []byte(entry), 0o755); err != nil {
				a.msg = "Could not make the shortcuts: " + err.Error()
				return
			}
		}
	}
	a.msg = "The shortcuts are in your applications menu and on the desktop."
}

// desktopExec quotes p for a .desktop file's Exec: " ` $ \ escaped with a \,
// that \ doubled again by the file's own string escaping, and % doubled (a
// field code otherwise), as the Desktop Entry spec has it.
func desktopExec(p string) string {
	return `"` + strings.NewReplacer(`\`, `\\\\`, `"`, `\\"`, "`", "\\\\`", `$`, `\\$`, `%`, `%%`).Replace(p) + `"`
}

func open(path string) {
	var cmd *exec.Cmd
	switch runtime.GOOS {
	case "windows":
		go shellOpen(path, "")
		return
	case "darwin":
		cmd = exec.Command("open", path)
	default:
		cmd = exec.Command("xdg-open", path)
	}
	if cmd.Start() == nil {
		go cmd.Wait()
	}
}

// ------------------------------------------------------------------ update

func (a *App) Layout(ow, oh int) (int, int) {
	a.k = ebiten.Monitor().DeviceScaleFactor()
	return int(float64(ow) * a.k), int(float64(oh) * a.k)
}

// Update and Draw run on Ebitengine's game goroutine, not main's: each has
// its own guard, or a panic in them would vanish without a log.
func (a *App) Update() error {
	defer guard()
	a.frame++
	if ebiten.IsWindowBeingClosed() || a.quitting {
		a.mu.Lock()
		running := a.running
		a.mu.Unlock()
		if !running || a.closing { // a second click doesn't wait
			return ebiten.Termination
		}
		a.cancel()
		a.closing, a.msg = true, "Stopping the setup and putting your files back..."
	}
	a.mu.Lock()
	later := a.later
	if a.closing && !a.running {
		a.mu.Unlock()
		return ebiten.Termination
	}
	a.later = nil
	a.mu.Unlock()
	for _, fn := range later {
		fn()
	}
	if a.shots != "" {
		a.shotScene()
	}
	if a.scr == scPick {
		_, dy := ebiten.Wheel()
		a.scroll -= dy * 38 // a row a notch; drawPick keeps it in the list
	}
	a.hits = a.nextHits
	if inpututil.IsMouseButtonJustPressed(ebiten.MouseButtonLeft) {
		x, y := ebiten.CursorPosition()
		p := image.Pt(int(float64(x)/a.k), int(float64(y)/a.k))
		for _, h := range a.hits {
			if p.In(h.r) {
				h.fn()
				break
			}
		}
	}
	if a.hover {
		ebiten.SetCursorShape(ebiten.CursorShapePointer)
	} else {
		ebiten.SetCursorShape(ebiten.CursorShapeDefault)
	}
	return nil
}

// ------------------------------------------------------------------ draw

const (
	regular = iota
	bold
	mono
)

func (a *App) face(size float64, kind int) *text.GoTextFace {
	key := [2]int{int(size * a.k * 4), kind}
	f, ok := a.faces[key]
	if !ok {
		f = &text.GoTextFace{Source: a.srcs[kind], Size: size * a.k}
		a.faces[key] = f
	}
	return f
}

func (a *App) text(dst *ebiten.Image, s string, x, y, size float64, kind int, c color.Color) {
	op := &text.DrawOptions{}
	op.GeoM.Translate(x*a.k, y*a.k)
	op.ColorScale.ScaleWithColor(c)
	text.Draw(dst, s, a.face(size, kind), op)
}

func (a *App) width(s string, size float64, kind int) float64 {
	w, _ := text.Measure(s, a.face(size, kind), 0)
	return w / a.k
}

// wrap breaks s into lines no wider than w.
func (a *App) wrap(s string, size float64, kind int, w float64) []string {
	var out []string
	for _, para := range strings.Split(s, "\n") {
		line := ""
		for _, word := range strings.Fields(para) {
			if line != "" && a.width(line+" "+word, size, kind) > w {
				out = append(out, line)
				line = word
			} else if line == "" {
				line = word
			} else {
				line += " " + word
			}
		}
		out = append(out, line)
	}
	return out
}

// fit cuts s in the middle (a path: its start and its end matter) to w,
// keeping as much of it as fits.
func (a *App) fit(s string, size float64, kind int, w float64) string {
	r := []rune(s)
	if len(r) <= 4 || a.width(s, size, kind) <= w {
		return s
	}
	// cut keeps n runes of s; halving finds the most that fit, at least a few
	cut := func(n int) string { return string(r[:(n+1)/2]) + " … " + string(r[len(r)-n/2:]) }
	lo, hi := 4, len(r)-1
	for lo < hi {
		if mid := (lo + hi + 1) / 2; a.width(cut(mid), size, kind) <= w {
			lo = mid
		} else {
			hi = mid - 1
		}
	}
	return cut(lo)
}

func (a *App) rect(dst *ebiten.Image, x, y, w, h float64, c color.Color) {
	vector.DrawFilledRect(dst, float32(x*a.k), float32(y*a.k), float32(w*a.k), float32(h*a.k), c, true)
}

func (a *App) round(dst *ebiten.Image, x, y, w, h, r float64, c color.Color) {
	r = min(r, h/2, w/2)
	a.rect(dst, x+r, y, w-2*r, h, c)
	a.rect(dst, x, y+r, w, h-2*r, c)
	for _, p := range [][2]float64{{x + r, y + r}, {x + w - r, y + r}, {x + r, y + h - r}, {x + w - r, y + h - r}} {
		vector.DrawFilledCircle(dst, float32(p[0]*a.k), float32(p[1]*a.k), float32(r*a.k), c, true)
	}
}

func (a *App) dot(dst *ebiten.Image, x, y float64, c color.Color) {
	vector.DrawFilledCircle(dst, float32(x*a.k), float32(y*a.k), float32(5*a.k), c, true)
}

func lighten(c color.RGBA, d int) color.RGBA {
	f := func(v uint8) uint8 { return uint8(min(255, max(0, int(v)+d))) }
	return color.RGBA{f(c.R), f(c.G), f(c.B), 255}
}

// button draws one and registers its click; primary ones are in the accent colour.
func (a *App) button(dst *ebiten.Image, x, y, w, h float64, label string, primary, on bool, fn func()) {
	c, fg := edge, ink
	if primary {
		c, fg = a.accent, rgb(0xffffff)
	}
	r := image.Rect(int(x), int(y), int(x+w), int(y+h))
	if !a.clip.Empty() {
		r = r.Intersect(a.clip) // scrolled under the list's edge: only what shows is clickable
	}
	cx, cy := ebiten.CursorPosition()
	over := image.Pt(int(float64(cx)/a.k), int(float64(cy)/a.k)).In(r)
	switch {
	case !on:
		c, fg = panel, dim
	case over:
		c = lighten(c, 24)
		a.hover = true
	}
	a.round(dst, x, y, w, h, 8, c)
	size := 15.0
	if h >= 50 {
		size = 18
	}
	kind := regular
	if primary {
		kind = bold
	}
	a.text(dst, label, x+(w-a.width(label, size, kind))/2, y+(h-size*1.25)/2, size, kind, fg)
	if on && !r.Empty() {
		a.nextHits = append(a.nextHits, hit{r, fn})
	}
}

func (a *App) Draw(dst *ebiten.Image) {
	defer guard()
	a.nextHits, a.hover = nil, false
	dst.Fill(bg)
	a.rect(dst, 0, 0, LW, 96, rgb(0x0b0e14))
	a.rect(dst, 0, 92, LW, 4, a.accent)
	title := a.m.Title
	if title == "" {
		title = "sp00nznet recomps"
	}
	a.text(dst, title, 36, 20, 28, bold, ink)
	a.text(dst, "Recompiled for your computer, from your own copy of the game", 36, 58, 15, regular, dim)

	a.text(dst, version, LW-36-a.width(version, 13, mono), 26, 13, mono, dim)
	a.mu.Lock()
	if a.newTag != "" {
		l := a.newTag + " is out: download"
		w := a.width(l, 15, regular) + 32
		a.button(dst, LW-36-w, 50, w, 30, l, false, true, func() { open(a.newURL) })
	}
	if a.games != nil && a.scr != scPick && a.scr != scWork {
		a.button(dst, LW-36-130, 50, 130, 30, "All games", false, true, a.toPicker)
	}
	switch a.scr {
	case scStart:
		a.drawStart(dst)
	case scWork:
		a.drawWork(dst)
	case scDone:
		a.drawDone(dst)
	case scFail:
		a.drawFail(dst)
	case scChoose:
		a.drawChoose(dst)
	case scPick:
		a.drawPick(dst)
	}
	a.mu.Unlock()
	if a.msg != "" {
		a.text(dst, a.fit(a.msg, 14, regular, LW-72), 36, 548, 14, regular, warn)
	}
	if a.shots != "" && a.frame%8 == 7 {
		a.saveShot(dst)
	}
}

func (a *App) card(dst *ebiten.Image, y, h float64, label string) {
	a.round(dst, 36, y, LW-72, h, 10, panel)
	a.text(dst, label, 56, y+16, 12, bold, dim)
}

func (a *App) drawStart(dst *ebiten.Image) {
	a.card(dst, 120, 120, "YOUR GAME")
	if a.m.isGame(a.st.Game) {
		a.dot(dst, 62, 167, good)
		a.text(dst, a.found, 76, 156, 17, bold, ink)
		a.text(dst, a.fit(a.st.Game, 13, mono, 600), 56, 190, 13, mono, dim)
	} else {
		a.dot(dst, 62, 167, warn)
		a.text(dst, a.m.Game.Name+" was not found yet", 76, 156, 17, bold, ink)
		a.text(dst, "Choose the folder it is installed in: the one with "+a.m.filesText()+".", 56, 190, 14, regular, dim)
	}
	if g := a.m.Game.Get; strings.HasPrefix(g, "https://") && !a.m.isGame(a.st.Game) {
		a.button(dst, LW-56-170, 136, 170, 40, "Choose folder…", false, true, a.chooseGame)
		a.button(dst, LW-56-170, 184, 170, 40, "Where to get it…", false, true, func() { open(g) })
	} else {
		a.button(dst, LW-56-170, 162, 170, 40, "Choose folder…", false, true, a.chooseGame)
	}

	a.card(dst, 256, 100, "WHERE TO BUILD IT")
	a.text(dst, a.fit(a.repoDir(), 13, mono, 600), 56, 296, 13, mono, ink)
	a.text(dst, "The build stays here; your game folder is not changed.", 56, 320, 14, regular, dim)
	a.button(dst, LW-56-170, 288, 170, 40, "Change…", false, true, a.chooseRoot)

	y := 376.0
	for _, l := range a.wrap(perOS(a.m.Note), 15, regular, LW-72) {
		a.text(dst, l, 36, y, 15, regular, dim)
		y += 22
	}
	a.text(dst, "Nothing from the game is downloaded or shared.", 36, 506, 13, regular, dim)
	if len(a.m.Choices) > 0 {
		a.button(dst, LW-36-230, 478, 230, 54, "Choose what to build", true, a.m.isGame(a.st.Game), func() { a.scr = scChoose })
	} else {
		a.button(dst, LW-36-230, 478, 230, 54, "Build my recomp", true, a.m.isGame(a.st.Game), a.build)
	}
}

// drawChoose: a box per choice, three to a row. Only what's ticked is built,
// so only its toolchain is downloaded.
func (a *App) drawChoose(dst *ebiten.Image) {
	a.text(dst, "What to build", 36, 116, 24, bold, ink)
	a.text(dst, "Tick what you want. Each downloads its own toolchain the first time, so fewer is faster.", 36, 150, 14, regular, dim)
	const cols, cw, ch = 3, 266.0, 56.0
	for i, c := range a.m.Choices {
		x, y := 36+float64(i%cols)*(cw+11), 180+float64(i/cols)*(ch+8)
		on := slices.Contains(a.st.Picked, c.ID)
		r := image.Rect(int(x), int(y), int(x+cw), int(y+ch))
		cx, cy := ebiten.CursorPosition()
		bgc := panel
		if image.Pt(int(float64(cx)/a.k), int(float64(cy)/a.k)).In(r) {
			bgc, a.hover = lighten(panel, 12), true
		}
		a.round(dst, x, y, cw, ch, 8, bgc)
		bx, by := x+14, y+(ch-22)/2
		if on {
			a.round(dst, bx, by, 22, 22, 5, a.accent)
			k := float32(a.k)
			vector.StrokeLine(dst, float32(bx+5)*k, float32(by+11)*k, float32(bx+10)*k, float32(by+16)*k, 2.5*k, rgb(0xffffff), true)
			vector.StrokeLine(dst, float32(bx+10)*k, float32(by+16)*k, float32(bx+17)*k, float32(by+6)*k, 2.5*k, rgb(0xffffff), true)
		} else {
			a.round(dst, bx, by, 22, 22, 5, edge)
		}
		ty := y + 10
		if c.Note == "" {
			ty = y + (ch-16*1.25)/2
		}
		a.text(dst, a.fit(c.Label, 16, bold, cw-60), x+48, ty, 16, bold, ink)
		if c.Note != "" {
			a.text(dst, a.fit(c.Note, 12, regular, cw-60), x+48, y+32, 12, regular, dim)
		}
		id := c.ID
		a.nextHits = append(a.nextHits, hit{r, func() { a.toggle(id) }})
	}
	n := len(a.m.picked(a.st.Picked))
	a.button(dst, 36, 518, 160, 40, "Back", false, true, func() { a.scr = scStart })
	all := "Select all"
	if n == len(a.m.Choices) {
		all = "Select none"
	}
	a.button(dst, 208, 518, 160, 40, all, false, true, func() {
		a.st.Picked = nil
		if all == "Select all" {
			for _, c := range a.m.Choices {
				a.st.Picked = append(a.st.Picked, c.ID)
			}
		}
	})
	label := "Build"
	if n > 0 {
		label = fmt.Sprintf("Build %d", n)
	}
	a.button(dst, LW-36-200, 510, 200, 54, label, true, n > 0, a.build)
}

func (a *App) toggle(id string) {
	if i := slices.Index(a.st.Picked, id); i >= 0 {
		a.st.Picked = slices.Delete(a.st.Picked, i, i+1)
	} else {
		a.st.Picked = append(a.st.Picked, id)
	}
}

func (a *App) drawWork(dst *ebiten.Image) {
	a.text(dst, "Building your recomp", 36, 120, 24, bold, ink)
	label := a.stepText
	if a.steps > 0 {
		label = fmt.Sprintf("Step %d of %d:  %s", a.step, a.steps, a.stepText)
	}
	a.text(dst, a.fit(label, 16, regular, LW-72), 36, 162, 16, regular, ink)

	// the bar: the steps done, and a sweep so it is plainly alive inside a long one
	frac := 0.02
	if a.steps > 0 {
		frac = min(1, max(frac, float64(a.step-1)/float64(a.steps))) // a script's [12/11] doesn't overflow it
	}
	bw := float64(LW - 72)
	done, sw := bw*frac, min(60, bw*frac)
	a.round(dst, 36, 196, bw, 14, 7, panel)
	a.round(dst, 36, 196, done, 14, 7, a.accent)
	sweep := float64(a.frame%90) / 90
	a.round(dst, 36+(done-sw)*sweep, 196, sw, 14, 7, lighten(a.accent, 50)) // inside the part done

	el := time.Since(a.start).Truncate(time.Second)
	a.text(dst, fmt.Sprintf("%s so far. The first build is long; you can leave it running.", el), 36, 222, 14, regular, dim)

	if a.details {
		a.round(dst, 36, 256, LW-72, 250, 8, rgb(0x0a0c11))
		n := 14
		start := max(0, len(a.lines)-n)
		for i, l := range a.lines[start:] {
			a.text(dst, a.fit(l, 12, mono, LW-104), 52, 268+float64(i)*16.5, 12, mono, dim)
		}
	}
	lbl := "Show details"
	if a.details {
		lbl = "Hide details"
	}
	a.button(dst, 36, 518, 160, 40, lbl, false, true, func() { a.details = !a.details })
	a.button(dst, LW-36-160, 518, 160, 40, "Cancel", false, true, a.cancel)
}

// player's label for a launcher: "Yuri's Revenge (recomp).cmd" plays Yuri's Revenge.
func playLabel(p string) string {
	n := strings.TrimSuffix(filepath.Base(p), filepath.Ext(p))
	return "Play " + strings.TrimSpace(strings.TrimSuffix(n, "(recomp)"))
}

func (a *App) drawDone(dst *ebiten.Image) {
	a.text(dst, "Ready to play", 36, 120, 24, bold, ink)
	a.text(dst, a.fit("Built in "+a.repoDir(), 14, regular, LW-72), 36, 156, 14, regular, dim)
	for i, p := range a.launchers {
		a.button(dst, 36, 196+float64(i)*72, 420, 58, playLabel(p), true, true, func() { a.play(p) })
	}
	x, y := LW-36-250.0, 196.0
	if runtime.GOOS != "darwin" {
		a.button(dst, x, y, 250, 42, "Add shortcuts to the desktop", false, true, a.desktop)
		y += 54
	}
	a.button(dst, x, y, 250, 42, "Open the build folder", false, true, func() { open(a.repoDir()) })
	y += 54
	rebuild := "Rebuild"
	if a.st.Built != "" && a.st.Built != commit {
		rebuild = "Update to this version"
	}
	a.button(dst, x, y, 250, 42, rebuild, false, true, func() { a.scr = scStart }) // Start leads to the choices again
	a.text(dst, "In the game: F11 is fullscreen, F12 changes the scaling.", 36, 506, 14, regular, dim)
}

func (a *App) drawFail(dst *ebiten.Image) {
	a.text(dst, "The build stopped", 36, 120, 24, bold, bad)
	y := 160.0
	for _, l := range a.wrap(a.reason, 16, regular, LW-72) {
		a.text(dst, l, 36, y, 16, regular, ink)
		y += 24
	}
	// the script's last words: what to install, say
	var tail []string
	for i := len(a.lines) - 1; i >= 0 && len(tail) < 12; i-- {
		if l := strings.TrimRight(a.lines[i], " "); strings.TrimSpace(l) != "" {
			tail = append([]string{l}, tail...)
		}
	}
	top := max(y+8, 220)
	a.round(dst, 36, top, LW-72, 506-top, 8, rgb(0x0a0c11))
	for i, l := range tail {
		if ly := top + 12 + float64(i)*16.5; ly < 490 {
			a.text(dst, a.fit(l, 12, mono, LW-104), 52, ly, 12, mono, dim)
		}
	}
	a.button(dst, 36, 518, 160, 40, "Back", false, true, func() { a.scr = scStart })
	a.button(dst, 208, 518, 160, 40, "Open the log", false, a.logPath != "", func() { open(a.logPath) })
	a.button(dst, LW-36-200, 518, 200, 40, "Try again", true, true, a.build)
}

// ------------------------------------------------------------------ --shots

// shotScene sets up the scene for the next picture: every screen, with made-up output.
func (a *App) shotScene() {
	if a.frame%8 != 1 {
		return
	}
	if a.scr == scPick { // the all-games list is its one picture
		a.quitting = a.shotN > 0
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	a.start = time.Now().Add(-754 * time.Second)
	a.lines = []string{"[2/11] Copying your copy of Red Alert 2 into game\\", "  Already in game\\ (skipping).", "",
		"[3/11] Yuri's Revenge: analysing gamemd.exe (seconds)", "  Already done (skipping).", "",
		"[4/11] Yuri's Revenge: finding every function (about 15 minutes, once)", "  Disassembling..."}
	a.step, a.steps, a.stepText = 4, 11, "Yuri's Revenge: finding every function (about 15 minutes, once)"
	a.msg = ""
	switch a.shotN {
	case 0: // a made-up install, so it shows as found
		d := filepath.Join(os.TempDir(), "SteamLibrary", "steamapps", "common", a.m.Game.Steam)
		os.MkdirAll(d, 0o755)
		for _, f := range a.m.Game.Files {
			f, _, _ = strings.Cut(f, "|") // the first alternative is enough
			os.WriteFile(filepath.Join(d, strings.NewReplacer("*", "game", "?", "x").Replace(f)), nil, 0o644)
		}
		a.scr, a.st.Game, a.found = scStart, d, "Found in your Steam library"
	case 1:
		a.scr, a.st.Game = scStart, ""
	case 2:
		a.scr, a.details = scWork, false
	case 3:
		a.scr, a.details = scWork, true
	case 4:
		a.scr = scDone
		a.launchers = []string{filepath.Join(a.repoDir(), "Yuri's Revenge (recomp).cmd"), filepath.Join(a.repoDir(), "Red Alert 2 (recomp).cmd")}
	case 6:
		if len(a.m.Choices) == 0 {
			a.quitting = true
			return
		}
		a.scr, a.st.Picked = scChoose, nil
		for i, c := range a.m.Choices {
			if i%4 == 0 {
				a.st.Picked = append(a.st.Picked, c.ID)
			}
		}
	case 5:
		a.scr, a.logPath = scFail, "x"
		a.reason = "the Visual Studio Build Tools did not install. Install them with 'Desktop development with C++', then run Setup.cmd again."
		a.lines = append(a.lines, "", "[1/11] Checking the tools the pipeline needs", "  Python: py -3",
			"  Visual Studio 2022 with the C++ tools is not installed.",
			"  Install the Visual Studio 2022 Build Tools with the C++ workload now (winget, about 3 GB, asks for admin)? yes", "",
			"Setup stopped: the Visual Studio Build Tools did not install. Install them with 'Desktop development with C++', then run Setup.cmd again.")
	default:
		a.quitting = true
	}
}

func (a *App) saveShot(dst *ebiten.Image) {
	b := dst.Bounds()
	img := image.NewRGBA(b)
	dst.ReadPixels(img.Pix)
	os.MkdirAll(a.shots, 0o755)
	if f, err := os.Create(filepath.Join(a.shots, fmt.Sprintf("screen-%d.png", a.shotN))); err == nil {
		png.Encode(f, img)
		f.Close()
	}
	a.shotN++
}

// ------------------------------------------------------------------ small

func home() string {
	if h, err := os.UserHomeDir(); err == nil {
		return h
	}
	return "."
}

func isDir(p string) bool      { st, err := os.Stat(p); return err == nil && st.IsDir() }
func fileExists(p string) bool { st, err := os.Stat(p); return err == nil && !st.IsDir() }

func slug(s string) string {
	return strings.Trim(regexp.MustCompile(`[^a-z0-9]+`).ReplaceAllString(strings.ToLower(s), "-"), "-")
}
