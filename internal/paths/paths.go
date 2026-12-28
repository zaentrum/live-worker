// Package paths keeps a worker's sources inside its media roots: a request
// names a file by its path, and nothing but a regular file under one of the
// roots (after symbolic links) is opened.
//
// A root can be a volume on a server of its own, which is there or not and
// answers or not apart from the others: every call here has a time limit, at
// most a few of one root's calls are waited on at once, and a file of a root
// that is not there or does not answer is ErrAway.
package paths

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/zaentrum/live-worker/api"
)

const (
	// Limit is how long a call on a root's files is waited for.
	Limit = 10 * time.Second
	// mostHeld is how many of one root's calls are out at once: those a root
	// that hangs keeps for good.
	mostHeld = 16
)

// ErrAway is a file of a root that is not there, or did not answer in time.
var ErrAway = errors.New(api.ClassStorage)

// ErrOutside is a path that is not a file under a root.
var ErrOutside = errors.New("not a file under the media roots")

// openFile is os.Open; a test stands in an open that hangs.
var openFile = os.Open

// Roots are the folders sources may be read from.
type Roots struct {
	roots []*root
	rest  *root // the files under no root by their name

	mu     sync.Mutex // limit, before, and each root's real and looking
	limit  time.Duration
	before func(path string)
}

// root is one media root.
type root struct {
	name  string        // as configured, clean
	slots chan struct{} // the calls out: at most mostHeld

	real    string        // resolved; "" while it was never there
	looking chan struct{} // closed when the look under way ends; nil: none
	wrong   error         // the last look found no folder
	late    int           // calls out past the limit
}

func newRoot(name string) *root { return &root{name: name, slots: make(chan struct{}, mostHeld)} }

// New is the roots named. It asks the storage nothing: a root is looked for
// by Look, or by the first file asked of it.
func New(roots []string) (*Roots, error) {
	if len(roots) == 0 {
		return nil, errors.New("no media roots")
	}
	r := &Roots{rest: newRoot(""), limit: Limit}
	for _, name := range roots {
		if !filepath.IsAbs(name) {
			return nil, fmt.Errorf("media root %q is not absolute", name)
		}
		r.roots = append(r.roots, newRoot(filepath.Clean(name)))
	}
	return r, nil
}

// SetLimit sets the limit (tests).
func (r *Roots) SetLimit(d time.Duration) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.limit = d
}

// SetBefore has f run inside each call on a root's files (tests: a storage
// that hangs).
func (r *Roots) SetBefore(f func(path string)) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.before = f
}

func (r *Roots) settings() (time.Duration, func(string)) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.limit, r.before
}

// Look looks for every root that was not there yet, each with the limit and
// all at once. It is an error for one to be something else than a folder;
// one that is not there, or does not answer, is looked for again later.
func (r *Roots) Look() error {
	errs := make([]error, len(r.roots))
	var wg sync.WaitGroup
	for i, o := range r.roots {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := r.find(o); errors.Is(err, errNoFolder) {
				errs[i] = err
			}
		}()
	}
	wg.Wait()
	return errors.Join(errs...)
}

var errNoFolder = errors.New("is no folder")

// find is the root o resolved, looked for now when it was not there before:
// one look at a time, which whoever needs the root waits for. Its error is
// ErrAway for one not there or not answering in time, errNoFolder for one that
// is no folder.
func (r *Roots) find(o *root) (string, error) {
	limit, before := r.settings()
	r.mu.Lock()
	if o.real != "" {
		defer r.mu.Unlock()
		return o.real, nil
	}
	looking := o.looking
	if looking == nil {
		looking = make(chan struct{})
		o.looking = looking
		go r.look(o, looking, before)
	}
	r.mu.Unlock()
	t := time.NewTimer(limit)
	defer t.Stop()
	answered := false
	select {
	case <-looking:
		answered = true
	case <-t.C:
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	switch {
	case o.real != "":
		return o.real, nil
	case answered && o.wrong != nil:
		return "", o.wrong
	}
	return "", ErrAway
}

// look asks the storage for the root o, for as long as it takes: an answer
// after the limit counts too.
func (r *Roots) look(o *root, looking chan struct{}, before func(string)) {
	if before != nil {
		before(o.name)
	}
	res, err := filepath.EvalSymlinks(o.name)
	var st fs.FileInfo
	if err == nil {
		st, err = os.Stat(res)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	o.wrong = nil
	switch {
	case err != nil:
	case !st.IsDir():
		o.wrong = fmt.Errorf("media root %q %w", o.name, errNoFolder)
	default:
		o.real = res
	}
	o.looking = nil
	close(looking)
}

// ask runs call, a call on the storage of o's file at path: waited for no
// longer than the limit, and not made while mostHeld of the root's are out.
// A call given up goes on until the storage answers it.
func (r *Roots) ask(o *root, path string, call func() (string, error)) (string, error) {
	limit, before := r.settings()
	away := &fs.PathError{Op: "read", Path: path, Err: ErrAway}
	r.mu.Lock()
	full := o.late >= mostHeld
	r.mu.Unlock()
	if full {
		return "", away
	}
	t := time.NewTimer(limit)
	defer t.Stop()
	select {
	case o.slots <- struct{}{}:
	case <-t.C:
		return "", away
	}
	type answer struct {
		v   string
		err error
	}
	answered := make(chan answer, 1)
	var late, back bool // under r.mu
	go func() {
		if before != nil {
			before(path)
		}
		v, err := call()
		r.mu.Lock()
		back = true
		if late {
			o.late--
		}
		r.mu.Unlock()
		<-o.slots
		answered <- answer{v, err}
	}()
	select {
	case a := <-answered:
		return a.v, a.err
	case <-t.C:
	}
	r.mu.Lock()
	if !back {
		late = true
		o.late++
	}
	r.mu.Unlock()
	return "", away
}

// owner is the root p lies under by its name, as configured or resolved.
func (r *Roots) owner(p string) *root {
	r.mu.Lock()
	defer r.mu.Unlock()
	var owner *root
	longest := 0
	for _, o := range r.roots {
		for _, dir := range []string{o.name, o.real} {
			if len(dir) > longest && under(p, dir) {
				owner, longest = o, len(dir)
			}
		}
	}
	return owner
}

func under(p, dir string) bool {
	return dir != "" && strings.HasPrefix(p, strings.TrimSuffix(dir, string(filepath.Separator))+string(filepath.Separator))
}

// Split reads a list of roots separated by the OS list separator (":").
func Split(s string) []string {
	var out []string
	for _, p := range filepath.SplitList(s) {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}

// Check is p resolved, when it is a plain absolute path (api.CheckPath) to a
// regular file under one of the roots; an error wraps api.ErrBadRequest and
// ErrOutside for one that is not, ErrAway for one whose root is not there or
// does not answer, or the stat's error for one that is missing. Only the root
// p lies under is asked.
func (r *Roots) Check(p string) (string, error) {
	if err := api.CheckPath(p); err != nil {
		return "", err
	}
	o := r.owner(p)
	if o == nil {
		// Under no root by its name: a link may still lead into one, which
		// takes each root resolved.
		_ = r.Look()
		if o = r.owner(p); o == nil {
			o = r.rest
		}
	}
	if o != r.rest {
		if _, err := r.find(o); err != nil {
			return "", &fs.PathError{Op: "stat", Path: p, Err: ErrAway}
		}
	}
	res, err := r.ask(o, p, func() (string, error) {
		res, err := filepath.EvalSymlinks(p)
		if err != nil {
			return "", err
		}
		st, err := os.Stat(res)
		if err != nil {
			return "", err
		}
		if !st.Mode().IsRegular() {
			return "", fmt.Errorf("%w: %w: %q is no regular file", api.ErrBadRequest, ErrOutside, p)
		}
		// An open asks the server, where a stat may be answered from what the
		// client keeps: a root that hangs is found here, before a worker
		// process is taken for the file. What else an open says is for whoever
		// reads the file.
		if f, err := openFile(res); err == nil {
			_ = f.Close()
		}
		return res, nil
	})
	if errors.Is(err, fs.ErrNotExist) && o != r.rest {
		// A file is only missing where its root is there.
		if _, rootErr := r.ask(o, p, func() (string, error) {
			_, err := os.Stat(o.name)
			return "", err
		}); rootErr != nil {
			return "", &fs.PathError{Op: "stat", Path: p, Err: ErrAway}
		}
	}
	if err != nil {
		return "", err
	}
	for _, dir := range r.List() {
		if under(res, dir) {
			return res, nil
		}
	}
	return "", fmt.Errorf("%w: %w: %q", api.ErrBadRequest, ErrOutside, p)
}

// Reach opens the file at p and closes it again, with the limit: an open asks
// the server, where a stat or a read may be answered from what is kept. Its
// error is ErrAway when the root does not answer.
func (r *Roots) Reach(p string) error {
	o := r.owner(p)
	if o == nil {
		o = r.rest
	}
	_, err := r.ask(o, p, func() (string, error) {
		f, err := os.Open(p)
		if err == nil {
			err = f.Close()
		}
		return "", err
	})
	return err
}

// Guard watches the root of the file at p while something else reads it, and
// calls away once should it no longer answer: a read that only takes long is
// let go on. It returns when done is closed.
func (r *Roots) Guard(done <-chan struct{}, p string, away func()) {
	limit, _ := r.settings()
	t := time.NewTimer(limit / 10)
	defer t.Stop()
	for {
		select {
		case <-done:
			return
		case <-t.C:
		}
		if errors.Is(r.Reach(p), ErrAway) {
			away()
			return
		}
		limit, _ = r.settings()
		t.Reset(limit / 2)
	}
}

// List is the roots that were found, resolved.
func (r *Roots) List() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []string
	for _, o := range r.roots {
		if o.real != "" {
			out = append(out, o.real)
		}
	}
	return out
}

// Missing is the roots that were not found yet, as configured.
func (r *Roots) Missing() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []string
	for _, o := range r.roots {
		if o.real == "" {
			out = append(out, o.name)
		}
	}
	return out
}
