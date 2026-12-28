// Package paths keeps a worker's sources inside its media roots: a request
// names a file by its path, and nothing but a regular file under one of the
// roots (after symbolic links) is opened.
//
// With several roots, each can be a volume on a server of its own, which is
// there or not and answers or not apart from the others: a call on a root has
// a time limit, at most a few of one root's are out at once, and a file of a
// root that is not there or does not answer is ErrAway. With one root there is
// no other storage to keep it from: it has to be there, and its files are
// asked for with none of this.
package paths

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/zaentrum/live-worker/api"
	"github.com/zaentrum/live-worker/internal/names"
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

// ErrBusy is a call that was not made: as many of the root's as may be out
// were, and none came back in time. It says nothing about the root.
var ErrBusy = errors.New("too many calls of the media root at once")

// ErrOutside is a path that is not a file under a root.
var ErrOutside = errors.New("not a file under the media roots")

// Roots are the folders sources may be read from.
type Roots struct {
	roots []*root
	rest  *root // the files under no root by their name
	// open is os.Open (tests: an open that hangs, and the opens counted).
	open func(string) (*os.File, error)
	// check is names.Table.Check without a mark (tests: the roots it is asked
	// about, and one of them that hangs).
	check func(t names.Table, name string, roots []string) (string, error)

	mu     sync.Mutex // limit, before, and each root's real, looking, since, wrong and late
	limit  time.Duration
	before func(path string)
}

// root is one media root.
type root struct {
	name  string        // as configured, clean
	slots chan struct{} // the calls out: at most mostHeld

	real    string        // resolved; "" while it was never there
	looking chan struct{} // closed when the look under way ends; nil: none
	since   time.Time     // when the look under way began
	wrong   error         // the last look found no folder
	late    int           // calls out past the limit
}

func newRoot(name string) *root { return &root{name: name, slots: make(chan struct{}, mostHeld)} }

// New is the roots named. One root alone has to be a folder that is there, and
// is resolved now. Of several the storage is asked nothing: a root is looked
// for by Look, or by the first file asked of it.
func New(roots []string) (*Roots, error) {
	if len(roots) == 0 {
		return nil, errors.New("no media roots")
	}
	r := &Roots{rest: newRoot(""), limit: Limit, open: os.Open,
		check: func(t names.Table, name string, roots []string) (string, error) {
			return t.Check(name, roots, nil) // no mark: this worker knows no storage
		}}
	for _, name := range roots {
		if !filepath.IsAbs(name) {
			return nil, fmt.Errorf("media root %q is not absolute", name)
		}
		r.roots = append(r.roots, newRoot(filepath.Clean(name)))
	}
	if !r.Several() {
		res, err := r.folder(r.roots[0].name)
		if err != nil {
			return nil, err
		}
		r.roots[0].real = res
	}
	return r, nil
}

// Several says whether there is more than one root.
func (r *Roots) Several() bool { return len(r.roots) > 1 }

// SetLimit sets the limit (tests).
func (r *Roots) SetLimit(d time.Duration) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.limit = d
}

// SetBefore has f run before each file system call on a root's files (tests: a
// storage that hangs, and the calls counted).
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

// at is called before each file system call on path.
func (r *Roots) at(path string) {
	if _, before := r.settings(); before != nil {
		before(path)
	}
}

var errNoFolder = errors.New("is no folder")

// folder is the root name resolved, when it is a folder.
func (r *Roots) folder(name string) (string, error) {
	r.at(name)
	res, err := filepath.EvalSymlinks(name)
	if err != nil {
		return "", fmt.Errorf("media root %q: %w", name, err)
	}
	r.at(res)
	st, err := os.Stat(res)
	if err != nil {
		return "", fmt.Errorf("media root %q: %w", name, err)
	}
	if !st.IsDir() {
		return "", fmt.Errorf("media root %q %w", name, errNoFolder)
	}
	return res, nil
}

// file is p resolved, when it is a regular file.
func (r *Roots) file(p string) (string, error) {
	r.at(p)
	res, err := filepath.EvalSymlinks(p)
	if err != nil {
		return "", err
	}
	r.at(res)
	st, err := os.Stat(res)
	if err != nil {
		return "", err
	}
	if !st.Mode().IsRegular() {
		return "", fmt.Errorf("%w: %w: %q is no regular file", api.ErrBadRequest, ErrOutside, p)
	}
	return res, nil
}

// Look looks for every root that was not there yet, each with the limit and
// all at once. It is an error for one to be something else than a folder;
// one that is not there, or does not answer, is looked for again later.
func (r *Roots) Look() error { return r.lookAll(context.Background()) }

func (r *Roots) lookAll(ctx context.Context) error {
	errs := make([]error, len(r.roots))
	var wg sync.WaitGroup
	for i, o := range r.roots {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := r.find(ctx, o); errors.Is(err, errNoFolder) {
				errs[i] = err
			}
		}()
	}
	wg.Wait()
	return errors.Join(errs...)
}

// find is the root o resolved, looked for now when it was not there before:
// one look at a time, which whoever needs the root waits for until it has
// been out for the limit. Its error is ErrAway for one not there or not
// answering in time, errNoFolder for one that is no folder, or ctx's.
func (r *Roots) find(ctx context.Context, o *root) (string, error) {
	r.mu.Lock()
	if o.real != "" {
		defer r.mu.Unlock()
		return o.real, nil
	}
	if o.looking == nil {
		o.looking, o.since = make(chan struct{}), time.Now()
		go r.look(o, o.looking)
	}
	looking, left := o.looking, r.limit-time.Since(o.since)
	r.mu.Unlock()
	t := time.NewTimer(left)
	defer t.Stop()
	answered := false
	select {
	case <-looking:
		answered = true
	case <-t.C:
	case <-ctx.Done():
		return "", ctx.Err()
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
func (r *Roots) look(o *root, looking chan struct{}) {
	res, err := r.folder(o.name)
	r.mu.Lock()
	defer r.mu.Unlock()
	o.wrong = nil
	switch {
	case errors.Is(err, errNoFolder):
		o.wrong = err
	case err == nil:
		o.real = res
	}
	o.looking = nil
	close(looking)
}

// ask runs call, a call on the storage of o's file at path, once one of the
// root's mostHeld places is free: ErrBusy when none is in time. From then on
// it is waited for no longer than the limit (ErrAway) or than ctx. A call given
// up goes on, and keeps its place, until the storage answers it; with mostHeld
// of them past the limit the next is ErrAway at once.
func (r *Roots) ask(ctx context.Context, o *root, path string, call func() (string, error)) (string, error) {
	limit, _ := r.settings()
	failed := func(err error) (string, error) { return "", &fs.PathError{Op: "read", Path: path, Err: err} }
	r.mu.Lock()
	full := o.late >= mostHeld
	r.mu.Unlock()
	if full {
		return failed(ErrAway)
	}
	wait := time.NewTimer(limit)
	defer wait.Stop()
	select {
	case o.slots <- struct{}{}:
	case <-wait.C:
		return failed(ErrBusy)
	case <-ctx.Done():
		return failed(ErrBusy)
	}
	type answer struct {
		v   string
		err error
	}
	answered := make(chan answer, 1)
	var late, back bool // under r.mu
	overdue := func() {
		r.mu.Lock()
		defer r.mu.Unlock()
		if !back && !late {
			late = true
			o.late++
		}
	}
	timer := time.AfterFunc(limit, overdue) // counted also when nobody waits any more
	go func() {
		v, err := call()
		r.mu.Lock()
		back = true
		if late {
			o.late--
		}
		r.mu.Unlock()
		timer.Stop()
		<-o.slots
		answered <- answer{v, err}
	}()
	t := time.NewTimer(limit)
	defer t.Stop()
	select {
	case a := <-answered:
		return a.v, a.err
	case <-t.C:
		overdue()
		return failed(ErrAway)
	case <-ctx.Done():
		return failed(ctx.Err())
	}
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

// known says whether the resolved name res lies under a root that was found.
func (r *Roots) known(res string) bool {
	for _, dir := range r.List() {
		if under(res, dir) {
			return true
		}
	}
	return false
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
// ErrOutside for one that is not, or the stat's error for one that is missing.
//
// With several roots it also opens the file, so that a root that hangs is
// found before anything else waits for it, and asks only the root p lies
// under, no longer than ctx: ErrAway for one that is not there or does not
// answer, ErrBusy when it could not be asked in time, ctx's error when ctx
// ends first. With one root ctx is not looked at.
func (r *Roots) Check(ctx context.Context, p string) (string, error) {
	if err := api.CheckPath(p); err != nil {
		return "", err
	}
	outside := func() (string, error) { return "", fmt.Errorf("%w: %w: %q", api.ErrBadRequest, ErrOutside, p) }
	if !r.Several() {
		res, err := r.file(p)
		if err != nil {
			return "", err
		}
		if !r.known(res) {
			return outside()
		}
		return res, nil
	}
	o := r.owner(p)
	if o == nil {
		o = r.rest // under no root by its name: a link may still lead into one
	} else if _, err := r.find(ctx, o); err != nil {
		if ctx.Err() == nil {
			err = ErrAway
		}
		return "", &fs.PathError{Op: "stat", Path: p, Err: err}
	}
	call := func() (string, error) {
		res, err := r.file(p)
		if err != nil || !r.known(res) {
			return res, err // nothing outside the roots is opened
		}
		// An open asks the server, where a stat may be answered from what the
		// client keeps: a root that hangs is found here. What else an open
		// says is for whoever reads the file.
		r.at(res)
		if f, err := r.open(res); err == nil {
			_ = f.Close()
		}
		return res, nil
	}
	res, err := r.ask(ctx, o, p, call)
	if err == nil && !r.known(res) {
		// It may lead into a root this process has not looked for yet.
		_ = r.lookAll(ctx)
		if r.known(res) {
			res, err = r.ask(ctx, o, p, call)
		}
	}
	if errors.Is(err, fs.ErrNotExist) && o != r.rest {
		// A file is only missing where its root is there.
		if _, rootErr := r.ask(ctx, o, p, func() (string, error) {
			r.at(o.name)
			_, err := os.Stat(o.name)
			return "", err
		}); rootErr != nil {
			if errors.Is(rootErr, ErrBusy) || ctx.Err() != nil {
				return "", rootErr
			}
			return "", &fs.PathError{Op: "stat", Path: p, Err: ErrAway}
		}
	}
	if err != nil {
		return "", err
	}
	if !r.known(res) {
		return outside()
	}
	return res, nil
}

// Named is Check's error err for the file called name, whose path here is p,
// with what the rule for names knows before it says anything about the file
// (names.Table.Check): a volume that is not mounted here, or whose folder is
// not there, is that volume's *names.Error. A root that does not answer is
// ErrAway, one that could not be asked ErrBusy. Every other case stays err. It
// asks the storage, within the limit and ctx, so it is for a check that failed.
func (r *Roots) Named(ctx context.Context, t names.Table, name, p string, err error) error {
	if errors.Is(err, ErrAway) || errors.Is(err, ErrBusy) || ctx.Err() != nil {
		return err
	}
	o := r.owner(p)
	lying := []string{} // never nil: nil is every place of the table
	every := make([]string, len(r.roots))
	for i, root := range r.roots {
		every[i] = root.name
		if root == o {
			lying = append(lying, root.name)
		}
	}
	if o == nil {
		o = r.rest
	}
	ask := func(of *root, roots []string) error {
		_, said := r.ask(ctx, of, p, func() (string, error) {
			r.at(p)
			return r.check(t, name, roots)
		})
		return said
	}
	// The rule follows every root it is given, so it is given the one p lies
	// under: one that does not answer then holds up nothing on another. All of
	// them only for a path that leads out of that one, counted for no root.
	said := ask(o, lying)
	var fault *names.Error
	if errors.As(said, &fault) && fault.Answer == names.Outside && len(lying) < len(every) {
		said = ask(r.rest, every)
	}
	switch {
	case errors.As(said, &fault):
		if fault.Answer == names.NotMounted || fault.Answer == names.StorageAway {
			return fault
		}
	case errors.Is(said, ErrAway), errors.Is(said, ErrBusy), errors.Is(said, ctx.Err()) && ctx.Err() != nil:
		return said
	}
	return err
}

// Away asks the root of the file at p once, with the limit, whether it does
// not answer. With one root nothing is asked: it is never away.
func (r *Roots) Away(p string) bool {
	if !r.Several() {
		return false
	}
	_, err := r.Check(context.Background(), p)
	return errors.Is(err, ErrAway)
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
