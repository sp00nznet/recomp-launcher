package main

import (
	"bytes"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/sp00nznet/recomp-launcher/term"
)

// Updating a finished build. A setup script skips the steps whose output is
// there, so after an update it would skip them all and leave the old program.
// Its force flag redoes them, but that also copies the game's files again,
// over the player's saves and settings if the game saves beside itself: those
// are set aside first and put back after, by the next build if this one is
// stopped in between. Nothing of the player's may be lost without a word: what
// can't be told apart is kept aside, never dropped.

var (
	psForce = regexp.MustCompile(`(?i)\[switch\]\s*\$Force\b`)
	shForce = regexp.MustCompile(`--force\)|["']--force["']`) // a case arm, or argparse's name
	cmdNext = regexp.MustCompile(`(?i)[\w.\\/-]+\.(?:ps1|py)\b`)
)

// forceFlag is the flag that makes argv's setup script redo finished steps,
// read from the script itself (argv's file in dir, or the one a .cmd there
// runs); "" when it has none, for an unknown flag would stop it.
func forceFlag(dir string, argv []string) string {
	for _, a := range argv {
		ext := strings.ToLower(filepath.Ext(a))
		if ext != ".ps1" && ext != ".sh" && ext != ".py" && ext != ".cmd" && ext != ".bat" {
			continue
		}
		b, err := os.ReadFile(filepath.Join(dir, filepath.FromSlash(strings.ReplaceAll(a, `\`, "/"))))
		if err != nil {
			continue // an argument that only looks like a script: the game's folder, say
		}
		if ext == ".cmd" || ext == ".bat" {
			if !strings.Contains(string(b), "%*") { // it passes nothing on
				return ""
			}
			next := cmdNext.FindString(string(b))
			if next == "" {
				return ""
			}
			return forceFlag(dir, []string{next})
		}
		switch {
		case ext == ".ps1" && psForce.Match(b):
			return "-Force"
		case ext != ".ps1" && shForce.Match(b):
			return "--force"
		}
		return ""
	}
	return ""
}

// redo: the build about to start has to do finished steps again. Either one is
// finished (it's an update, or the player asked for a rebuild), or the steps
// that are finished belong to another version, or redoing them was cut short.
func (a *App) redo(past []run) bool {
	if len(past) > 0 && past[len(past)-1].half {
		return true
	}
	if len(a.launchers) > 0 {
		// with choices, building the same version again is how one more is added
		return a.st.Built != commit || len(a.m.Choices) == 0
	}
	return len(past) > 0 && past[len(past)-1].commit != commit
}

// run is one earlier run of the setup, from its log. to is a little late.
type run struct {
	commit   string
	from, to time.Time
	half     bool // it was redoing finished steps, and didn't get to the end
	moved    bool // the log is a copy: the folder was copied or unpacked since
}

const (
	logTime = "20060102-150405"
	redoing = "Redoing every step" // in the log of a run that got the flag
)

// pastRuns reads them from the logs build leaves, oldest first.
func pastRuns(logs, name string) []run {
	var rs []run
	ents, _ := os.ReadDir(logs) // sorted by name, so by time
	for _, e := range ents {
		s, ok := strings.CutPrefix(strings.TrimSuffix(e.Name(), ".log"), name+"-")
		from, err := time.ParseInLocation(logTime, s, time.Local)
		info, err2 := e.Info()
		if !ok || err != nil || err2 != nil {
			continue
		}
		r := run{from: from, to: info.ModTime().Add(time.Minute)} // stopped dead: it may have worked on, silently
		if b, err := os.ReadFile(filepath.Join(logs, e.Name())); err == nil {
			line, _, _ := bytes.Cut(b, []byte("\n"))
			if _, v, ok := strings.Cut(string(line), " at "); ok {
				r.commit, _, _ = strings.Cut(v, ",")
			}
			_, exit, ended := bytes.Cut(b, []byte("\n== exit code "))
			if ended {
				r.to = info.ModTime().Add(2 * time.Second)
			}
			r.half = bytes.Contains(b, []byte("\n"+redoing)) && !bytes.HasPrefix(exit, []byte("0 "))
		}
		c := arrived(info)
		r.moved = c.Before(r.from) || c.After(r.to)
		rs = append(rs, r)
	}
	return rs
}

// times tells whose a file is from when it was written and when it got here.
type times struct {
	past []run     // the setup's runs, this one too; never empty
	hand time.Time // when a setup run by hand, which has no log, wrote its launchers
}

type owner int

const (
	setups owner = iota
	players
	unsure
)

func (w times) inRun(t time.Time) bool {
	for _, r := range w.past {
		if !t.Before(r.from) && !t.After(r.to) {
			return true
		}
	}
	return false
}

func (w times) owner(written, arrived time.Time) owner {
	first := w.past[0]
	wrote, brought := w.inRun(written), w.inRun(arrived)
	switch {
	case wrote && brought:
		return setups
	case wrote: // copied in later; or an older file the setup wrote over, or the whole folder copied
		if arrived.After(written) && !first.moved {
			return players
		}
		return unsure
	case brought && written.Before(first.from):
		return setups // the game's own file, with its date
	case !w.hand.IsZero() && !written.After(w.hand) && !arrived.After(w.hand):
		return unsure
	}
	return players
}

// playersFiles are the player's files under dir (saves, settings, scores), and
// those that may be: known are the ones put back before, whatever their dates.
func playersFiles(dir string, w times, known map[string]bool) (mine, maybe []string) {
	source := map[string]bool{} // git's own, in a checkout: the setup may have updated them
	if isDir(filepath.Join(dir, ".git")) {
		b, _ := term.Command("git", "-C", dir, "ls-files", "-z").Output()
		for _, f := range strings.Split(string(b), "\x00") {
			source[f] = true
		}
	}
	filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if d.IsDir() {
			if n := d.Name(); n == ".git" || n == "__pycache__" || n == ".venv" {
				return filepath.SkipDir
			}
			return nil
		}
		info, err := d.Info()
		if err != nil || !info.Mode().IsRegular() { // a link's target is not ours to copy
			return nil
		}
		f, err := filepath.Rel(dir, p)
		if err != nil || source[filepath.ToSlash(f)] {
			return nil
		}
		o := w.owner(info.ModTime(), arrived(info))
		if known[filepath.ToSlash(f)] {
			o = players
		}
		// a program the player compiled by hand must not replace the new one
		top, _, _ := strings.Cut(filepath.ToSlash(f), "/")
		if o == players && (top == "src" || strings.HasPrefix(top, "build")) {
			o = unsure
		}
		switch o {
		case players:
			mine = append(mine, f)
		case unsure:
			maybe = append(maybe, f)
		}
		return nil
	})
	return mine, maybe
}

func copyFile(from, to string) error {
	info, err := os.Stat(from)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(to), 0o755); err != nil {
		return err
	}
	if st, err := os.Stat(to); err == nil { // a file off a disc is read-only
		os.Chmod(to, st.Mode().Perm()|0o200)
	}
	in, err := os.Open(from)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(to, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, info.Mode().Perm()|0o200)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		return err
	}
	if err := out.Close(); err != nil {
		return err
	}
	return os.Chtimes(to, info.ModTime(), info.ModTime())
}

func sameFile(a, b string) bool {
	x, err := os.Open(a)
	if err != nil {
		return false
	}
	defer x.Close()
	y, err := os.Open(b)
	if err != nil {
		return false
	}
	defer y.Close()
	p, q := make([]byte, 1<<16), make([]byte, 1<<16)
	for {
		n, err := io.ReadFull(x, p)
		m, _ := io.ReadFull(y, q)
		if !bytes.Equal(p[:n], q[:m]) {
			return false
		}
		if err != nil {
			return err == io.EOF || err == io.ErrUnexpectedEOF
		}
	}
}

// keeping is where a build's set-aside files are: <root>/kept/<repo>-<time>,
// with mine/ and maybe/ in it. Beside the logs is the list of all ever put back.
type keeping struct{ root, dir string }

func (k keeping) folder(suffix string) string {
	return filepath.Join(k.root, "kept", filepath.Base(k.dir)+"-"+suffix)
}

func (k keeping) list() string {
	return filepath.Join(k.root, "logs", filepath.Base(k.dir)+"-players-files.txt")
}

func (k keeping) known() map[string]bool {
	m := map[string]bool{}
	b, _ := os.ReadFile(k.list())
	for _, f := range strings.Split(string(b), "\n") {
		m[f] = f != ""
	}
	return m
}

// unfinished are the folders a build that was stopped dead left, oldest first.
func (k keeping) unfinished() []string {
	var dirs []string
	ents, _ := os.ReadDir(filepath.Join(k.root, "kept")) // sorted by name, so by time
	for _, e := range ents {
		when, ok := strings.CutPrefix(e.Name(), filepath.Base(k.dir)+"-")
		if _, err := time.Parse(logTime, when); ok && err == nil {
			dirs = append(dirs, filepath.Join(k.root, "kept", e.Name()))
		}
	}
	return dirs
}

// setAside copies the files into a new folder, which gets its name when they
// are all there: until then dir still has them.
func (k keeping) setAside(mine, maybe []string) (string, error) {
	keep := k.folder(time.Now().Format(logTime))
	part := keep + ".part"
	for sub, files := range map[string][]string{"mine": mine, "maybe": maybe} {
		for _, f := range files {
			if err := copyFile(filepath.Join(k.dir, f), filepath.Join(part, sub, f)); err != nil {
				os.RemoveAll(part)
				return "", err
			}
		}
	}
	if len(mine)+len(maybe) == 0 {
		return keep, nil
	}
	return keep, os.Rename(part, keep)
}

// putBack moves them back. Those that may be the player's come back only where
// the setup left nothing. played, when it is not nil, tells of a file written
// since they were set aside, which is not replaced either. What is not put back
// and differs stays: aside is its folder, "" when nothing did.
func (k keeping) putBack(keep string, played func(fs.FileInfo) bool) (aside string, err error) {
	if !isDir(keep) {
		return "", nil
	}
	left := 0
	for _, sub := range []string{"mine", "maybe"} {
		from := filepath.Join(keep, sub)
		err := filepath.WalkDir(from, func(p string, d fs.DirEntry, err error) error {
			if os.IsNotExist(err) && p == from {
				return nil
			}
			if err != nil || d.IsDir() {
				return err
			}
			f, err := filepath.Rel(from, p)
			if err != nil {
				return err
			}
			to := filepath.Join(k.dir, f)
			if st, err := os.Lstat(to); err == nil && (sub == "maybe" || played != nil && played(st)) {
				if !sameFile(p, to) {
					left++
					return nil
				}
			} else {
				if err := k.note(f); err != nil {
					return err
				}
				if err := copyFile(p, to); err != nil {
					return err
				}
			}
			return os.Remove(p)
		})
		if err != nil {
			return "", fmt.Errorf("%w (your files are in %s)", err, keep)
		}
	}
	if left > 0 {
		aside = keep + "-not-used"
		err = os.Rename(keep, aside)
	}
	prune(filepath.Join(k.root, "kept"))
	return aside, err
}

// note adds f to the list: its dates can't tell the next update whose it is.
func (k keeping) note(f string) error {
	f = filepath.ToSlash(f)
	if k.known()[f] {
		return nil
	}
	os.MkdirAll(filepath.Dir(k.list()), 0o755)
	l, err := os.OpenFile(k.list(), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	_, err = l.WriteString(f + "\n")
	if err2 := l.Close(); err == nil {
		err = err2
	}
	return err
}

// prune removes dir's empty folders, and dir when it has nothing else.
func prune(dir string) {
	ents, _ := os.ReadDir(dir)
	for _, e := range ents {
		if e.IsDir() {
			prune(filepath.Join(dir, e.Name()))
		}
	}
	os.Remove(dir) // fails when it isn't empty
}

// ownCopy: game is a real folder inside the build, which redoing the steps replaces.
func ownCopy(dir, game string) bool {
	r, err := filepath.Rel(dir, game)
	return err == nil && r != ".." && !strings.HasPrefix(r, ".."+string(os.PathSeparator))
}

// linked is where p points when it is a link or a junction, else p.
func linked(p string) string {
	if t, err := os.Readlink(p); err == nil && filepath.IsAbs(t) {
		return t
	}
	return p
}
