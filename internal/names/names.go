// Copied as it is from zaentrum/schemas, files/v1/go/names.go, at commit 61af528.

// Package names turns a file's name into a path of this container, and back. Between the
// platform's services a file is named by its volume and the path from the volume's top,
// "media:/movies/3f/3f0c…/versions/91ab…/original.mkv", and each service has a mount table
// of its own, MEDIA_VOLUMES.
//
// The rule: zaentrum/zaentrum, spec/catalog/library.md, "How a file is named".
// How this file applies it, and its examples: zaentrum/schemas, files/v1.
//
// A service copies this file, files/v1/go/names.go of zaentrum/schemas, as it is, and names
// the commit it took it from in a line above the package clause's comment.
package names

import (
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"unicode/utf8"
)

// Answer is why a name or a path gave no result.
type Answer string

const (
	Malformed   Answer = "malformed"    // not exactly a name, or not exactly a full path
	NotMounted  Answer = "not-mounted"  // the volume is not in this service's table
	StorageAway Answer = "storage-away" // the storage's mark, or the volume's folder, is not there
	Outside     Answer = "outside"      // on no volume, or it leads out of the roots
	NotThere    Answer = "not-there"    // the one answer that says something about the file
)

// Error carries an Answer. Any other error of Check is the system's own and says nothing
// about the file.
type Error struct {
	Answer Answer
	Volume string // the volume, with NotMounted and StorageAway
	Cause  error
}

func (e *Error) Error() string {
	text := string(e.Answer)
	if e.Volume != "" {
		text += ": " + e.Volume
	}
	if e.Cause != nil {
		text += ": " + e.Cause.Error()
	}
	return text
}

func (e *Error) Unwrap() error { return e.Cause }

// Media is the first volume.
const Media = "media"

var volumeName = regexp.MustCompile(`^[a-z][a-z0-9-]{0,29}$`)

// Table is a service's mount table: each volume and the folder it is mounted at in this
// container. No place lies inside another.
type Table struct {
	places map[string]string
	others string // the default table only: the folder that holds every further volume
}

// ParseTable reads a value of MEDIA_VOLUMES, such as
// "media=/var/lib/katalog,fast=/var/lib/katalog-volumes/fast". Nothing is trimmed.
func ParseTable(value string) (Table, error) {
	places := map[string]string{}
	for _, entry := range strings.Split(value, ",") {
		volume, place, found := strings.Cut(entry, "=")
		if !found {
			return Table{}, fmt.Errorf("MEDIA_VOLUMES: %q is not volume=place", entry)
		}
		if _, twice := places[volume]; twice {
			return Table{}, fmt.Errorf("MEDIA_VOLUMES: the volume %q is named twice", volume)
		}
		places[volume] = place
	}
	return NewTable(places)
}

// NewTable is the table of these places. katalog-manager's table without MEDIA_VOLUMES is
// media at /var/lib/katalog and what LIBRARY_VOLUMES names.
func NewTable(places map[string]string) (Table, error) {
	if len(places) == 0 {
		return Table{}, errors.New("mount table: no volume")
	}
	for volume, place := range places {
		if !volumeName.MatchString(volume) {
			return Table{}, fmt.Errorf("mount table: %q is no volume's name", volume)
		}
		if !readable(place) || !exact(place) || strings.TrimRight(place, " \t\r\n") != place {
			return Table{}, fmt.Errorf("mount table: volume %s: %q is not an exact full path", volume, place)
		}
		for other, at := range places {
			if other != volume && within(at, place) {
				return Table{}, fmt.Errorf("mount table: the place of %s lies in the place of %s", volume, other)
			}
		}
	}
	return Table{places: maps.Clone(places)}, nil
}

// DefaultTable is the table of a service other than katalog-manager that has no
// MEDIA_VOLUMES: media at /var/lib/katalog, every further volume at
// /var/lib/katalog-volumes/<name>.
func DefaultTable() Table {
	return Table{places: map[string]string{Media: "/var/lib/katalog"}, others: "/var/lib/katalog-volumes"}
}

// Place is where the volume is mounted here.
func (t Table) Place(volume string) (string, bool) {
	if place, ok := t.places[volume]; ok {
		return place, true
	}
	if t.others != "" && volumeName.MatchString(volume) {
		return t.others + "/" + volume, true
	}
	return "", false
}

// Places are the volumes the table lists, each with its place. The further volumes of the
// default table are not listed.
func (t Table) Places() map[string]string { return maps.Clone(t.places) }

// IsName tells a name from a full path: a full path begins with "/", anything else has to
// be a name.
func IsName(value string) (bool, error) {
	if strings.HasPrefix(value, "/") {
		return false, nil
	}
	_, _, err := split(value)
	return err == nil, err
}

// Path is where the file of the name lies in this container, by the text alone.
func (t Table) Path(name string) (string, error) {
	volume, rest, err := split(name)
	if err != nil {
		return "", err
	}
	place, ok := t.Place(volume)
	if !ok {
		return "", &Error{Answer: NotMounted, Volume: volume}
	}
	if rest == "" {
		return place, nil
	}
	// split lets no "." and no ".." through, so Clean changes nothing: it shows a scanner of
	// the code that a name can't lead above its volume.
	return place + filepath.Clean("/"+rest), nil
}

// Name is the name of what lies at the full path, by the text alone.
func (t Table) Name(path string) (string, error) {
	if !readable(path) || !exact(path) {
		return "", &Error{Answer: Malformed}
	}
	// No place lies inside another, so at most one holds the path: the longest there is.
	for volume, place := range t.places {
		if within(place, path) {
			return volume + ":/" + strings.TrimPrefix(path[len(place):], "/"), nil
		}
	}
	if t.others != "" && path != t.others && within(t.others, path) {
		volume, rest, _ := strings.Cut(path[len(t.others)+1:], "/")
		if _, listed := t.places[volume]; !listed && volumeName.MatchString(volume) {
			return volume + ":/" + rest, nil
		}
	}
	return "", &Error{Answer: Outside}
}

// Mark looks for the mark of the volume's storage at place, this service's own: nil where it
// is that storage's, or where the volume is no storage.
type Mark func(volume, place string) error

// Check is Path and then the disk: the volume's folder, the mark, the links, the roots and
// the file. It returns where the links lead, which is what to open; where a path is kept or
// compared, use Path's.
//
// roots are the folders this service may read, full paths; nil is the places of the table.
// mark is nil with one storage, and no mark is read. Check waits as long as the storage does.
func (t Table) Check(name string, roots []string, mark Mark) (string, error) {
	path, err := t.Path(name)
	if err != nil {
		return "", err
	}
	volume, _, _ := strings.Cut(name, ":")
	place, _ := t.Place(volume)
	info, statErr := os.Stat(place)
	noFolder := missing(statErr) || statErr == nil && !info.IsDir()
	if _, listed := t.places[volume]; noFolder && !listed {
		return "", &Error{Answer: NotMounted, Volume: volume}
	}
	if mark != nil {
		if err := mark(volume, place); err != nil {
			return "", &Error{Answer: StorageAway, Volume: volume, Cause: err}
		}
	}
	if noFolder {
		return "", &Error{Answer: StorageAway, Volume: volume, Cause: statErr}
	}
	if statErr != nil {
		return "", statErr
	}

	end, there, err := follow(path)
	if errors.Is(err, syscall.ELOOP) {
		return "", &Error{Answer: Outside, Cause: err}
	}
	if err != nil {
		return "", err
	}
	if roots == nil {
		roots = t.roots()
	}
	var failed error
	for _, root := range roots {
		if !strings.HasPrefix(root, "/") {
			continue // no folder is named: it holds nothing
		}
		at, rootThere, err := follow(root)
		if err != nil {
			failed = err
		} else if rootThere && within(at, end) {
			if !there {
				return "", &Error{Answer: NotThere}
			}
			return end, nil
		}
	}
	if failed != nil {
		return "", failed
	}
	return "", &Error{Answer: Outside}
}

// roots are the folders of the table: its places, and the folder of the further volumes.
func (t Table) roots() []string {
	var roots []string
	for _, place := range t.places {
		roots = append(roots, place)
	}
	if t.others != "" {
		roots = append(roots, t.others)
	}
	return roots
}

// follow is where a full path leads once every link of it is followed, and whether
// something is there. From the first part that is not there the rest is taken as written,
// so a link that leads nowhere still says where it leads: one that holds another
// container's path is outside, and no file that is gone.
func follow(path string) (end string, there bool, err error) {
	parts := strings.Split(path, "/")
	end = "/"
	for links := 0; len(parts) > 0; {
		next := filepath.Join(end, parts[0]) // end holds no link, so ".." is the folder above
		parts = parts[1:]
		info, err := os.Lstat(next)
		if err != nil && !missing(err) {
			return "", false, err
		}
		link := err == nil && info.Mode()&fs.ModeSymlink != 0
		// Not there: nothing by this name, or more is to follow what is no folder.
		if err != nil || !link && !info.IsDir() && len(parts) > 0 {
			return filepath.Join(append([]string{next}, parts...)...), false, nil
		}
		if !link {
			end = next
			continue
		}
		if links++; links > 40 {
			return "", false, syscall.ELOOP
		}
		target, err := os.Readlink(next)
		if err != nil {
			return "", false, err
		}
		if filepath.IsAbs(target) {
			end = "/"
		}
		parts = append(strings.Split(target, "/"), parts...)
	}
	return end, true, nil
}

// split reads a name: its volume, and the path from the volume's top without the "/" it
// begins with, "" for the top itself.
func split(name string) (volume, rest string, err error) {
	volume, rest, found := strings.Cut(name, ":")
	if !found || !volumeName.MatchString(volume) || !readable(name) || rest != "/" && !exact(rest) {
		return "", "", &Error{Answer: Malformed}
	}
	return volume, rest[1:], nil
}

// readable reports whether text can be passed on as it is: UTF-8 without a zero byte, and
// without U+FFFD, which a JSON writer or reader puts where it could not keep what was there.
func readable(text string) bool {
	return utf8.ValidString(text) && !strings.ContainsAny(text, "\x00\uFFFD")
}

// exact reports whether path is a full path with nothing to clean up: it begins with "/"
// and has no empty part, no "." and no "..", so no "/" at its end either.
func exact(path string) bool {
	rest, full := strings.CutPrefix(path, "/")
	for _, part := range strings.Split(rest, "/") {
		if part == "" || part == "." || part == ".." {
			return false
		}
	}
	return full
}

// within reports whether path is folder or lies inside it, by whole parts.
func within(folder, path string) bool {
	return path == folder || strings.HasPrefix(path, strings.TrimSuffix(folder, "/")+"/")
}

func missing(err error) bool {
	return errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENOTDIR)
}
