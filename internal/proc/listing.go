package proc

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"
)

// A command that isn't installed was looked for with a stat of every
// name it could have (11 PATHEXT extensions on Windows) in every folder
// of PATH and of findDirs: hundreds of stats a command, and the Library
// and Agents pages ask for about a hundred agents' commands. The answers
// are kept (looked), but every one of them is asked again when any of
// those folders changes, and at the app's start, so the first change on
// the Library page after a start, or after some folder on PATH changed
// while it sat idle, took 5–8s on a Windows machine with 11 agents and an
// antivirus that slows each stat (#1624, Hipple). Each folder's listing is
// read once instead and kept while its modification time is unchanged: a
// command none of them has a name for isn't there, without a stat of its
// own; one that may be is looked for as before.

// listingRead is how many folders were read, and execLookPath what looks
// for a command that may be there; the tests count both.
var (
	listingRead  int
	execLookPath = exec.LookPath
)

var listings struct {
	sync.Mutex
	m map[string]*listing
}

type listing struct {
	mod     time.Time
	checked time.Time
	pass    int  // the Steady pass that read it, 0 outside one
	racy    bool // the folder changed within lookSettle when read
	// names are the folder's entries, lower-cased, each also as it is up
	// to each dot in it: claude.exe is there as "claude" and "claude.exe"
	names map[string]bool
}

// searchDirs says whether a readable folder lists name, and the folders
// whose listings can't say. Those are looked in alone when no readable
// folder has it, so one unreadable PATH folder doesn't make every lookup
// scan every folder.
func searchDirs(name string, dirs []string) (present bool, unknown []string) {
	if name == "" || strings.ContainsAny(name, `/\:`) {
		return true, nil
	}
	key := strings.ToLower(name)
	pass := steadyPass()
	for _, d := range dirs {
		if d == "" {
			continue
		}
		dir := d
		if !filepath.IsAbs(dir) {
			abs, err := filepath.Abs(dir)
			if err != nil {
				unknown = append(unknown, d)
				continue
			}
			dir = abs
		}
		names, ok := listed(dir, pass)
		if !ok {
			unknown = append(unknown, d)
			continue
		}
		if names[key] {
			return true, nil
		}
	}
	return false, unknown
}

// mayBeIn is whether name could be a program in one of dirs: false only
// when every folder was read and none has an entry name could be (name,
// or name and an extension, in any case). A folder that can't be read
// may have it.
func mayBeIn(name string, dirs []string) bool {
	present, unknown := searchDirs(name, dirs)
	return present || len(unknown) > 0
}

// listed is the names in dir, read again when its modification time
// changed (checked once a lookWindow); false when it can't be read. A
// folder changed within lookSettle is read and not kept outside a Steady
// pass: what is installed in the same clock tick leaves its time as it was
// (lookStamp). A pass keeps the listing it read for its every look, but
// never one read before it: a tool installed just before the pass is found.
func listed(dir string, pass int) (map[string]bool, bool) {
	now := lookNow()
	listings.Lock()
	l := listings.m[dir]
	if l != nil {
		if pass != 0 && l.pass == pass {
			listings.Unlock()
			return l.names, true
		}
		if pass == 0 && !l.racy && now.Sub(l.checked) < lookWindow() {
			listings.Unlock()
			return l.names, true
		}
	}
	listings.Unlock()
	st, err := os.Stat(dir)
	if errors.Is(err, os.ErrNotExist) {
		// nothing is in a folder that isn't there
		listings.Lock()
		if listings.m == nil {
			listings.m = map[string]*listing{}
		}
		listings.m[dir] = &listing{checked: now, pass: pass}
		listings.Unlock()
		return nil, true
	}
	if err != nil || !st.IsDir() {
		return nil, false
	}
	if l != nil && l.names != nil && l.mod.Equal(st.ModTime()) && !l.racy {
		listings.Lock()
		l.checked = now
		l.pass = pass
		listings.Unlock()
		return l.names, true
	}
	es, err := os.ReadDir(dir)
	if err != nil {
		return nil, false
	}
	names := make(map[string]bool, len(es))
	for _, e := range es {
		n := strings.ToLower(e.Name())
		names[n] = true
		for i := 1; i < len(n); i++ {
			if n[i] == '.' {
				names[n[:i]] = true
			}
		}
	}
	racy := now.Sub(st.ModTime()) >= 0 && now.Sub(st.ModTime()) < lookSettle
	listings.Lock()
	listingRead++
	if racy && pass == 0 {
		delete(listings.m, dir)
	} else {
		if listings.m == nil {
			listings.m = map[string]*listing{}
		}
		listings.m[dir] = &listing{mod: st.ModTime(), checked: now, pass: pass, racy: racy, names: names}
	}
	listings.Unlock()
	return names, true
}

// pathDirs are the folders exec.LookPath looks in: PATH's (an empty
// entry the current folder, but on Windows), and on Windows the current
// folder first unless NoDefaultCurrentDirectoryInExePath is set.
func pathDirs() []string {
	dirs := filepath.SplitList(os.Getenv("PATH"))
	if runtime.GOOS != "windows" {
		// an empty entry is the current folder there
		for i, d := range dirs {
			if d == "" {
				dirs[i] = "."
			}
		}
	} else {
		if _, off := os.LookupEnv("NoDefaultCurrentDirectoryInExePath"); !off {
			dirs = append([]string{"."}, dirs...)
		}
	}
	return dirs
}

// lookPath is exec.LookPath, with a command no folder of PATH has a name
// for answered as not found without looking.
// A folder of PATH that doesn't answer (reach.go) is left out: the
// command is looked for in the others, each as a path.
func lookPath(name string) (string, error) {
	dirs := pathDirs()
	hung := hungDirs(dirs)
	if hung != nil {
		dirs = slices.DeleteFunc(slices.Clone(dirs), func(d string) bool { return hung[d] })
	}
	present, unknown := searchDirs(name, dirs)
	if !present && len(unknown) == 0 {
		return "", &exec.Error{Name: name, Err: exec.ErrNotFound}
	}
	if present {
		if hung != nil && !strings.ContainsAny(name, `/\`) {
			return lookIn(name, dirs)
		}
		p, err := execLookPath(name)
		if err == nil && notTool(name, p) && !strings.ContainsAny(name, `/\`) {
			// another app's program of the same name (Claude Desktop's
			// claude.exe): the tool may be in a folder after it
			return lookIn(name, dirs)
		}
		return p, err
	}
	// Only folders whose listings couldn't say may hold it: stat the
	// command's own names there, not every PATH folder again.
	return lookIn(name, unknown)
}

// forgetListings drops the folders read.
func forgetListings() {
	listings.Lock()
	listings.m = nil
	listings.Unlock()
}
