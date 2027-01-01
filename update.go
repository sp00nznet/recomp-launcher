package main

import (
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

// Updating a finished build. A setup script skips the steps whose output is
// there, so after an update it would skip them all and leave the old program.
// Its force flag redoes them, but that also copies the game's files again,
// over the player's saves and settings if the game saves beside itself: those
// are set aside first and put back after.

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
// that are finished belong to another version.
func (a *App) redo(past []run) bool {
	if len(a.launchers) > 0 {
		// with choices, building the same version again is how one more is added
		return a.st.Built != commit || len(a.m.Choices) == 0
	}
	return len(past) > 0 && past[len(past)-1].commit != commit
}

// run is one earlier run of the setup, from its log.
type run struct {
	commit   string
	from, to time.Time
}

const logTime = "20060102-150405"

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
		r := run{from: from, to: info.ModTime()}
		if f, err := os.Open(filepath.Join(logs, e.Name())); err == nil {
			b := make([]byte, 400)
			n, _ := io.ReadFull(f, b)
			f.Close()
			line, _, _ := strings.Cut(string(b[:n]), "\n")
			if _, v, ok := strings.Cut(line, " at "); ok {
				r.commit, _, _ = strings.Cut(v, ",")
			}
		}
		rs = append(rs, r)
	}
	return rs
}

// playersFiles are the files under dir written since the first build and not
// by a setup run: saves, settings, scores. left is when the setup last wrote
// its launchers, which covers a setup run by hand.
func playersFiles(dir string, past []run, left time.Time) []string {
	var rel []string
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
		t := info.ModTime()
		if !t.After(left.Add(time.Minute)) {
			return nil
		}
		for _, r := range past {
			if !t.Before(r.from) && !t.After(r.to.Add(time.Minute)) {
				return nil
			}
		}
		if r, err := filepath.Rel(dir, p); err == nil {
			rel = append(rel, r)
		}
		return nil
	})
	return rel
}

func copyFile(from, to string) error {
	info, err := os.Stat(from)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(to), 0o755); err != nil {
		return err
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
	return os.Chtimes(to, info.ModTime(), info.ModTime()) // still the player's at the next update
}

// setAside copies files from dir into keep.
func setAside(dir, keep string, files []string) error {
	for _, f := range files {
		if err := copyFile(filepath.Join(dir, f), filepath.Join(keep, f)); err != nil {
			return err
		}
	}
	return nil
}

// putBack copies them back and removes keep, or leaves it if one can't be.
// What is in the source or a build folder comes back only if it is gone: a
// program the player compiled there by hand must not replace the new one.
func putBack(dir, keep string, files []string) error {
	for _, f := range files {
		top, _, _ := strings.Cut(filepath.ToSlash(f), "/")
		if (top == "src" || strings.HasPrefix(top, "build")) && fileExists(filepath.Join(dir, f)) {
			continue
		}
		if err := copyFile(filepath.Join(keep, f), filepath.Join(dir, f)); err != nil {
			return fmt.Errorf("%w (your files are in %s)", err, keep)
		}
	}
	err := os.RemoveAll(keep)
	os.Remove(filepath.Dir(keep)) // when it was the only one
	return err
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
